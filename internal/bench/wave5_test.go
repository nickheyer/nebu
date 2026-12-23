package bench

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
)

func boolPtr(b bool) *bool { return &b }

// NEB-04: Sample stats unit tests and end-to-end offline + online per-repetition statistics.
func TestWave5ComputeSampleStatsAndOfflineOnlineSamples(t *testing.T) {
	if s := computeSampleStats(nil); s != nil {
		t.Fatalf("expected nil stats for empty input, got %+v", s)
	}
	s1 := computeSampleStats([]float64{42.5})
	if s1.GetCount() != 1 || s1.GetMean() != 42.5 || s1.GetMedian() != 42.5 || s1.GetMin() != 42.5 || s1.GetMax() != 42.5 || s1.GetStddev() != 0 || s1.GetCv() != 0 {
		t.Fatalf("single sample stats = %+v", s1)
	}
	// Odd count: [10, 20, 30] -> mean=20, median=20, min=10, max=30, sample stddev=10, cv=0.5.
	sOdd := computeSampleStats([]float64{30, 10, 20})
	if sOdd.GetCount() != 3 || !almostEqual(sOdd.GetMean(), 20, 1e-6) || !almostEqual(sOdd.GetMedian(), 20, 1e-6) ||
		!almostEqual(sOdd.GetMin(), 10, 1e-6) || !almostEqual(sOdd.GetMax(), 30, 1e-6) ||
		!almostEqual(sOdd.GetStddev(), 10, 1e-6) || !almostEqual(sOdd.GetCv(), 0.5, 1e-6) {
		t.Fatalf("odd sample stats = %+v", sOdd)
	}
	// Even count: [10, 20, 40, 50] -> mean=30, median=30, stddev=sqrt(1000/3).
	sEven := computeSampleStats([]float64{50, 10, 40, 20})
	wantStd := math.Sqrt(1000.0 / 3.0)
	if sEven.GetCount() != 4 || !almostEqual(sEven.GetMedian(), 30, 1e-6) || !almostEqual(sEven.GetStddev(), wantStd, 1e-6) ||
		!almostEqual(sEven.GetCv(), wantStd/30.0, 1e-6) {
		t.Fatalf("even sample stats = %+v", sEven)
	}

	// Offline JSON parsing with samples_ts and samples_ns.
	raw := `[
		{"build_commit":"c1","n_prompt":512,"n_gen":0,"n_depth":0,"avg_ns":250000000,"avg_ts":2048.0,"stddev_ts":20.0,"samples_ns":[260000000,250000000,240000000],"samples_ts":[1969.23,2048.0,2133.33]},
		{"build_commit":"c1","n_prompt":0,"n_gen":128,"n_depth":0,"avg_ns":2560000000,"avg_ts":50.0,"stddev_ts":2.0,"samples_ns":[2666666667,2560000000,2461538462],"samples_ts":[48.0,50.0,52.0]}
	]`
	trials, _, err := parseLlamaBenchJSON([]byte(raw))
	if err != nil {
		t.Fatalf("parseLlamaBenchJSON: %v", err)
	}
	if len(trials) != 2 {
		t.Fatalf("got %d trials, want 2", len(trials))
	}
	pp := trials[0]
	if len(pp.GetSamplesTps()) != 3 || len(pp.GetSamplesNs()) != 3 || pp.GetPromptStats() == nil || !almostEqual(pp.GetPromptStats().GetMedian(), 2048.0, 1e-6) {
		t.Fatalf("pp samples/stats = %+v", pp)
	}
	if pp.GetTtftStats() == nil || !almostEqual(pp.GetTtftStats().GetMedian(), 250.0, 1e-6) {
		t.Fatalf("pp ttft_stats = %+v", pp.GetTtftStats())
	}
	tg := trials[1]
	if len(tg.GetSamplesTps()) != 3 || len(tg.GetSamplesNs()) != 3 || tg.GetDecodeStats() == nil {
		t.Fatalf("tg samples/stats = %+v", tg)
	}
	if !almostEqual(tg.GetDecodeStats().GetMedian(), 50.0, 1e-6) ||
		!almostEqual(tg.GetDecodeStats().GetMin(), 48.0, 1e-6) ||
		!almostEqual(tg.GetDecodeStats().GetMax(), 52.0, 1e-6) ||
		!almostEqual(tg.GetDecodeStats().GetStddev(), 2.0, 1e-6) ||
		!almostEqual(tg.GetDecodeStats().GetCv(), 0.04, 1e-6) {
		t.Fatalf("unexpected tg decode_stats: %+v", tg.GetDecodeStats())
	}

	// Online end-to-end sample stats, per-case hardware/residency, context/KV, and progress.
	ctx := context.Background()
	var reqNum int
	var reqMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		reqMu.Lock()
		reqNum++
		n := reqNum
		reqMu.Unlock()
		tps := 40.0 + float64(n)*10.0
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":64,\"completion_tokens\":32},\"timings\":{\"prompt_n\":64,\"prompt_per_second\":%f,\"predicted_n\":32,\"predicted_per_second\":%f}}\n\n", 1000.0+float64(n)*50.0, tps)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	// Verify onlineContextAndKV reads Inventory.ContextLength and measured device/host cache bytes.
	gotCap, gotKV := onlineContextAndKV(&v1.Instance{
		Inventory: &v1.RuntimeInventory{ContextLength: 32768},
		Measurements: []*v1.Measurement{
			{Key: "device.cache", Bytes: 2 << 30},
			{Key: "host.cache", Bytes: 512 << 20},
		},
	}, nil, nil)
	if gotCap != 32768 || gotKV != (2<<30)+(512<<20) {
		t.Fatalf("onlineContextAndKV(inventory+measurements) = (%d, %d), want (32768, %d)", gotCap, gotKV, (2<<30)+(512<<20))
	}
	// Configure n_ctx on the live slot and attach a llama descriptor so the end-to-end online trial resolves both.
	if _, err := h.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:     h.slot.GetId(),
		Params: map[string]string{"n_ctx": "32768"},
	}); err != nil {
		t.Fatalf("update slot n_ctx: %v", err)
	}
	storedModel, err := h.blobs.ReadManifest("hf", "org/qwen3-moe", "Q4_K_M")
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	storedModel.Descriptor_ = &v1.Descriptor{
		Kind:         v1.ModelKind_MODEL_KIND_LANGUAGE,
		Architecture: "llama",
		Params: map[string]float64{
			"n_layer":       32,
			"n_head_kv":     8,
			"head_dim":      128,
			"head_dim_v":    128,
			"context_train": 131072,
		},
	}
	if err := h.blobs.WriteManifest(storedModel); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	mgr := &Manager{
		DB:        h.db,
		Slots:     h.slots,
		Instances: h.instances,
		Installs:  h.installs,
		Store:     h.blobs,
		Host:      h.prober,
		Tasks:     h.tasks,
		Events:    h.events,
		Log:       discardLogger(),
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-3",
				MemoryPolicy: "bind:0",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 8 << 30, AnonBytes: 8 << 30}},
			}
		},
	}
	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target: h.slot.GetName(),
			Direct: true,
			Cases: []*v1.BenchmarkPromptCase{
				{Name: "c1", Prompt: "test", PadTokens: 256, MaxTokens: 32, Repeats: 3, Warmup: 0},
			},
		},
	})
	if err != nil {
		t.Fatalf("Run online: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("online task failed: %v", err)
	}
	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetTrials()) != 1 {
		t.Fatalf("got %d trials, want 1", len(got.GetTrials()))
	}
	tr := got.GetTrials()[0]
	if len(tr.GetSamplesTps()) != 3 || len(tr.GetSamplesNs()) != 3 || len(tr.GetPromptSamplesTps()) != 3 || len(tr.GetTtftSamplesMs()) != 3 {
		t.Fatalf("expected 3 per-repeat samples on online trial: %+v", tr)
	}
	if tr.GetDecodeStats() == nil || tr.GetDecodeStats().GetCount() != 3 || !almostEqual(tr.GetDecodeStats().GetMedian(), 60.0, 1e-6) {
		t.Fatalf("online decode_stats = %+v", tr.GetDecodeStats())
	}
	if tr.GetContextCapacity() != 32768 || tr.GetEffectiveKvBytes() == 0 || tr.GetDepthTokens() != 256 {
		t.Fatalf("online context/kv = cap:%d kv:%d depth:%d", tr.GetContextCapacity(), tr.GetEffectiveKvBytes(), tr.GetDepthTokens())
	}
	if tr.GetAffinityReport() == nil || tr.GetAffinityReport().GetPeakRssBytes() != (8<<30) {
		t.Fatalf("expected per-case affinity report on online trial, got %+v", tr.GetAffinityReport())
	}
	if tr.GetStartedAt() == nil || tr.GetFinishedAt() == nil {
		t.Fatal("expected started_at and finished_at on online trial")
	}
	if got.GetProvenance() == nil || got.GetProvenance().GetSlotName() != h.slot.GetName() {
		t.Fatalf("expected online provenance with slot_name, got %+v", got.GetProvenance())
	}
}

// NEB-03: inherit_slot=true/false, effectiveSlotParams auto fix, slot.Args translation,
// cpu_moe/override_tensor/PLACEMENT_HOST/tristate flash_attn_mode, and BenchmarkParityReport.
func TestWave5SlotParityInheritanceOverrideAndArgs(t *testing.T) {
	caps := runtimes.ParseBenchHelp(`usage: llama-bench [options]
  -m, --model <filename>
  -o, --output <csv|json|jsonl>
  -b, --batch-size <n>
  -ub, --ubatch-size <n>
  -t, --threads <n>
  -ngl, --n-gpu-layers <n>
  -ncmoe, --n-cpu-moe <n>
  -fa, --flash-attn <0|1>
  -ctk, --cache-type-k <t>
  -ctv, --cache-type-v <t>
  -lm, --load-mode <auto|none|mmap|mlock|mmap+mlock|dio>
  -nkvo, --no-kv-offload <0|1>
  -nopo, --no-op-offload <0|1>
  --repack <0|1>
  -ot, --override-tensor <pattern>=<type>
  --no-host
  -dev, --device <dev>
`)

	slot := &v1.Slot{
		Id:        "slot-prod",
		Name:      "prod-moe",
		RuntimeId: "llamacpp",
		Args:      `-ot "blk\.0\.ffn=CPU" --no-mmap --no-host --jinja --alias custom-name`,
		Params: map[string]string{
			"n_gpu_layers":        "auto", // Must NOT clobber liveInst's concrete 48!
			"n_cpu_moe":           "auto", // Must NOT clobber liveInst's concrete 24!
			"flash_attn":          "on",
			"kv_offload":          "off",
			"cpu_moe":             "true",
			"cuda_disable_graphs": "true",
			"n_ctx":               "65536",
			"n_parallel":          "4",
			"spec_type":           "draft-mtp",
			"cache_ram":           "8192",
			"rope_scaling":        "yarn",
			"threads_batch":       "32",
			"numa":                "isolate", // Binary caps lacks --numa -> omitted!
			"env.GGML_DEBUG":      "1",
			"env.HF_TOKEN":        "hf_topsecretvalue123456",
		},
	}
	liveInst := &v1.Instance{
		Id: "inst-live",
		Params: map[string]string{
			"n_gpu_layers": "48",
			"n_cpu_moe":    "24",
			"n_batch":      "4096",
		},
	}

	// 1. Default inherit_slot=true with explicit overrides (flash_attn_mode="off", kv_offload="on").
	spec := &v1.OfflineSweepSpec{
		SlotId:        slot.GetId(),
		FlashAttnMode: "off",
		KvOffload:     "on",
	}
	eff, parity := resolveOfflineEffectiveWithParity(spec, slot, liveInst, nil, nil, caps, "/m.gguf", nil, nil, nil)
	if parity == nil || !parity.GetSlotInherited() {
		t.Fatalf("expected slot_inherited=true, got %+v", parity)
	}
	// Solved liveInst values must survive slot "auto".
	if len(eff.gpuLayers) != 1 || eff.gpuLayers[0] != 48 {
		t.Fatalf("gpuLayers = %v, want [48] (slot auto must not clobber instance solved value)", eff.gpuLayers)
	}
	if len(eff.cpuMoeLayers) != 1 || eff.cpuMoeLayers[0] != 24 {
		t.Fatalf("cpuMoeLayers = %v, want [24]", eff.cpuMoeLayers)
	}
	if len(eff.batches) != 1 || eff.batches[0] != 4096 {
		t.Fatalf("batches = %v, want [4096]", eff.batches)
	}
	// slot.Args translated.
	if eff.loadMode != "none" || !eff.noHost || !slices.Contains(eff.overrideTensors, `blk\.0\.ffn=CPU`) {
		t.Fatalf("slot.Args translation incomplete: loadMode=%q noHost=%v ot=%v", eff.loadMode, eff.noHost, eff.overrideTensors)
	}
	// cuda_disable_graphs -> env.
	if eff.env["GGML_CUDA_DISABLE_GRAPHS"] != "1" || eff.env["GGML_DEBUG"] != "1" {
		t.Fatalf("env inheritance = %v", eff.env)
	}
	// Explicit tristate overrides took precedence.
	if eff.flashAttnMode != "off" || eff.flashAttn {
		t.Fatalf("expected flash_attn_mode=off, got mode=%q bool=%v", eff.flashAttnMode, eff.flashAttn)
	}
	if eff.kvOffload != "on" || eff.kvOffloadOff {
		t.Fatalf("expected kv_offload=on override, got %q", eff.kvOffload)
	}

	// Build args and verify -fa 0, -nkvo 0, -ot, --no-host, --load-mode none (cpu_moe is suppressed when explicit n_cpu_moe=24 is resolved).
	args, err := buildLlamaBenchArgs("/m.gguf", eff, caps)
	if err != nil {
		t.Fatalf("buildLlamaBenchArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-ngl 48", "-ncmoe 24", "-b 4096", "-fa 0", "-nkvo 0", "--load-mode none", "--no-host", `-ot blk\.0\.ffn=CPU`} {
		if !strings.Contains(joined, want) {
			t.Errorf("built args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, `-ot \.ffn_.*_exps\.=CPU`) {
		t.Errorf("built args %q should not include cpu_moe translation when explicit n_cpu_moe=24 is set", joined)
	}
	// Without explicit n_cpu_moe, cpu_moe translates cleanly into -ot \.ffn_.*_exps\.=CPU.
	effCpuMoe, _ := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: "s-cmoe"}, &v1.Slot{
		Id: "s-cmoe", Name: "cmoe", Params: map[string]string{"cpu_moe": "true"},
	}, nil, nil, nil, caps, "/m.gguf", nil, nil, nil)
	argsCpuMoe, err := buildLlamaBenchArgs("/m.gguf", effCpuMoe, caps)
	if err != nil {
		t.Fatalf("buildLlamaBenchArgs cpu_moe: %v", err)
	}
	if !strings.Contains(strings.Join(argsCpuMoe, " "), `-ot \.ffn_.*_exps\.=CPU`) {
		t.Errorf("cpu_moe args %v missing -ot translation", argsCpuMoe)
	}

	// Verify parity report classification & secret redaction.
	findByName := func(list []*v1.BenchmarkParitySetting, name string) *v1.BenchmarkParitySetting {
		for _, item := range list {
			if item.GetName() == name {
				return item
			}
		}
		return nil
	}
	if ng := findByName(parity.GetInherited(), "n_gpu_layers"); ng == nil || ng.GetSource() != "instance" || ng.GetValue() != "48" {
		t.Fatalf("expected n_gpu_layers inherited from instance, got %+v", ng)
	}
	if hf := findByName(parity.GetInherited(), "env.HF_TOKEN"); hf == nil || hf.GetValue() != redact.Placeholder {
		t.Fatalf("expected env.HF_TOKEN redacted in parity, got %+v", hf)
	}
	if findByName(parity.GetOverridden(), "flash_attn") == nil || findByName(parity.GetOverridden(), "kv_offload") == nil {
		t.Fatalf("expected flash_attn and kv_offload in parity.overridden, got %+v", parity.GetOverridden())
	}
	for _, omitName := range []string{"n_ctx", "n_parallel", "spec_type", "cache_ram", "rope_scaling", "threads_batch", "numa", "--jinja", "--alias"} {
		if findByName(parity.GetOmitted(), omitName) == nil {
			t.Errorf("expected %q in parity.omitted, got %+v", omitName, parity.GetOmitted())
		}
	}

	// 2. inherit_slot=false disables all slot param/arg/env inheritance.
	effNoInherit, parityNoInherit := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{
		SlotId:      slot.GetId(),
		InheritSlot: boolPtr(false),
	}, slot, liveInst, nil, nil, caps, "/m.gguf", nil, nil, nil)
	if parityNoInherit == nil || parityNoInherit.GetSlotInherited() {
		t.Fatalf("expected slot_inherited=false, got %+v", parityNoInherit)
	}
	if len(effNoInherit.gpuLayers) != 0 || len(effNoInherit.batches) != 0 || effNoInherit.loadMode != "" || len(effNoInherit.env) != 0 || len(effNoInherit.overrideTensors) != 0 {
		t.Fatalf("inherit_slot=false leaked slot settings: %+v", effNoInherit)
	}

	// 3. PLACEMENT_HOST sets -ngl 0 and forceHostOnly=true (hiding GPUs).
	hostSlot := &v1.Slot{Id: "slot-host", Name: "cpu-only", Placement: v1.Placement_PLACEMENT_HOST}
	effHost, parityHost := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: hostSlot.GetId()}, hostSlot, nil, nil, nil, caps, "/m.gguf", nil, nil, nil)
	if !effHost.forceHostOnly || len(effHost.gpuLayers) != 1 || effHost.gpuLayers[0] != 0 {
		t.Fatalf("PLACEMENT_HOST effective = %+v", effHost)
	}
	envOv := offlineEnvOverrides(effHost.env, []*v1.Device{{Id: "GPU-0", Vendor: "nvidia", Kind: v1.DeviceKind_DEVICE_KIND_GPU}}, false, effHost.forceHostOnly)
	if envOv["CUDA_VISIBLE_DEVICES"] != "" || envOv["ROCR_VISIBLE_DEVICES"] != "" {
		t.Fatalf("PLACEMENT_HOST should hide GPUs, got envOverrides=%v", envOv)
	}
	if findByName(parityHost.GetInherited(), "placement") == nil {
		t.Fatalf("expected placement in parity.inherited, got %+v", parityHost.GetInherited())
	}
}

// NEB-10: --help in extra_args and process failure retain bounded, redacted stdout & stderr diagnostics.
func TestWave5FailureDiagnosticsAndHelpPreservation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, weights := seedTestModel(t, dir, nil)

	// Fake binary prints --help prose containing "[options]" and secrets on stdout, plus stderr.
	helpBin := filepath.Join(dir, "llama-bench")
	helpScript := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -h, --help"
  exit 0
fi
for arg in "$@"; do
  if [ "$arg" = "--help" ] || [ "$arg" = "-h" ]; then
    echo "usage: llama-bench [options]"
    echo "  -fa, --flash-attn <0|1> [default: 0] token=sk-secret1234567890abcdef"
    echo "stderr line api_key=hf_secretvalue999999999" >&2
    exit 0
  fi
done
echo "failing stdout payload"
dd if=/dev/zero bs=1024 count=70 2>/dev/null | tr '\0' 'X'
echo ""
echo "fatal error: token=sk-crashsecret1234567890" >&2
dd if=/dev/zero bs=1024 count=70 2>/dev/null | tr '\0' 'E' >&2
exit 2
`
	if err := os.WriteFile(helpBin, []byte(helpScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.PutInstall(ctx, &v1.Install{
		Id: "inst-diag", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT,
		Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: helpBin}, CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{DB: database, Installs: &installs.Manager{DB: database}, Store: blobs, Tasks: work, Events: bus, Log: discardLogger()}

	// Case 1: --help in extra_args exits 0 with non-JSON stdout containing "[options]".
	runHelp, taskHelp, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-diag", ExtraArgs: "--help"},
	})
	if err != nil {
		t.Fatalf("Run --help: %v", err)
	}
	if _, err := work.Wait(ctx, taskHelp.GetId()); err != nil {
		t.Fatal(err)
	}
	gotHelp, err := mgr.Get(ctx, runHelp.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotHelp.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", gotHelp.GetState())
	}
	diag := gotHelp.GetDiagnostics()
	if diag == nil {
		t.Fatal("expected non-nil Diagnostics on JSON parse failure")
	}
	if diag.GetExitCode() != 0 {
		t.Fatalf("exit_code = %d, want 0", diag.GetExitCode())
	}
	if !strings.Contains(diag.GetStdout(), "usage: llama-bench [options]") {
		t.Fatalf("stdout missing preserved --help text: %q", diag.GetStdout())
	}
	if strings.Contains(diag.GetStdout(), "sk-secret1234567890abcdef") || strings.Contains(diag.GetStderr(), "hf_secretvalue999999999") {
		t.Fatalf("secrets leaked into diagnostics: stdout=%q stderr=%q", diag.GetStdout(), diag.GetStderr())
	}
	if len(diag.GetCommand()) == 0 || !slices.Contains(diag.GetCommand(), weights) {
		t.Fatalf("diagnostics command = %v", diag.GetCommand())
	}

	// Case 2: Non-zero exit code with > 64 KiB stdout & stderr -> truncated + byte counts + redacted.
	runFail, taskFail, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-diag"},
	})
	if err != nil {
		t.Fatalf("Run fail: %v", err)
	}
	if _, err := work.Wait(ctx, taskFail.GetId()); err != nil {
		t.Fatal(err)
	}
	gotFail, err := mgr.Get(ctx, runFail.GetId())
	if err != nil {
		t.Fatal(err)
	}
	diag2 := gotFail.GetDiagnostics()
	if diag2 == nil {
		t.Fatal("expected non-nil Diagnostics on process failure")
	}
	if diag2.GetExitCode() != 2 {
		t.Fatalf("exit_code = %d, want 2", diag2.GetExitCode())
	}
	if !diag2.GetStdoutTruncated() || !diag2.GetStderrTruncated() {
		t.Fatalf("expected truncated stdout and stderr, got stdout_trunc=%v stderr_trunc=%v", diag2.GetStdoutTruncated(), diag2.GetStderrTruncated())
	}
	if diag2.GetStdoutBytes() <= maxStdoutDiagBytes || diag2.GetStderrBytes() <= maxStderrKeepBytes {
		t.Fatalf("unexpected byte counts: stdout=%d stderr=%d", diag2.GetStdoutBytes(), diag2.GetStderrBytes())
	}
	if strings.Contains(diag2.GetStderr(), "sk-crashsecret1234567890") {
		t.Fatalf("secret leaked in stderr diagnostics")
	}
}

// NEB-12: Warmup strategies (native_flag, discard_initial_samples, automatic pre_run_loop fallback, duration pre_run_loop).
func TestWave5OfflineWarmupStrategies(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{DB: database, Installs: &installs.Manager{DB: database}, Store: blobs, Tasks: work, Events: bus, Log: discardLogger()}

	// 1. Native --warmup <n> flag.
	nativeDir := filepath.Join(dir, "native")
	_ = os.MkdirAll(nativeDir, 0o755)
	nativeArgsFile := filepath.Join(nativeDir, "args.txt")
	nativeBin := filepath.Join(nativeDir, "llama-bench")
	nativeScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -r, --repetitions <n>"
  echo "  --warmup <n>"
  exit 0
fi
printf '%%s\n' "$@" > %q
echo '[{"n_prompt":0,"n_gen":128,"avg_ns":2000000000,"avg_ts":64.0,"stddev_ts":0.5,"samples_ts":[63.5,64.0,64.5],"samples_ns":[2015748031,2000000000,1984496124]}]'
`, nativeArgsFile)
	_ = os.WriteFile(nativeBin, []byte(nativeScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-native", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(nativeDir, "llama-server"), Dir: nativeDir, Facts: map[string]string{runtimes.FactBench: nativeBin}, CreatedAt: timestamppb.Now()})

	run1, task1, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-native", Repetitions: 3, WarmupRepetitions: 2},
	})
	if err != nil {
		t.Fatalf("native warmup Run: %v", err)
	}
	if err := work.WaitOK(ctx, task1.GetId()); err != nil {
		t.Fatalf("native warmup task: %v", err)
	}
	got1, _ := mgr.Get(ctx, run1.GetId())
	rawNativeArgs, _ := os.ReadFile(nativeArgsFile)
	if !strings.Contains(strings.ReplaceAll(string(rawNativeArgs), "\n", " "), "--warmup 2") {
		t.Fatalf("expected --warmup 2, got %q", string(rawNativeArgs))
	}
	if got1.GetEffectiveWarmupStrategy() != warmupStrategyNative || got1.GetWarmupRepetitionsExcluded() != 2 {
		t.Fatalf("native warmup strategy=%q excluded=%d", got1.GetEffectiveWarmupStrategy(), got1.GetWarmupRepetitionsExcluded())
	}

	// 2. discard_initial_samples (no native --warmup; passes -r 5, strips first 2 cold samples [10, 12], keeps [50, 52, 54]).
	discDir := filepath.Join(dir, "discard")
	_ = os.MkdirAll(discDir, 0o755)
	discArgsFile := filepath.Join(discDir, "args.txt")
	discBin := filepath.Join(discDir, "llama-bench")
	discScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -r, --repetitions <n>"
  exit 0
fi
printf '%%s\n' "$@" > %q
echo '[{"n_prompt":0,"n_gen":128,"avg_ns":5000000000,"avg_ts":35.6,"stddev_ts":22.0,"samples_ts":[10.0,12.0,50.0,52.0,54.0],"samples_ns":[12800000000,10666666667,2560000000,2461538462,2370370370]}]'
`, discArgsFile)
	_ = os.WriteFile(discBin, []byte(discScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-discard", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(discDir, "llama-server"), Dir: discDir, Facts: map[string]string{runtimes.FactBench: discBin}, CreatedAt: timestamppb.Now()})

	run2, task2, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-discard", Repetitions: 3, WarmupRepetitions: 2},
	})
	if err != nil {
		t.Fatalf("discard warmup Run: %v", err)
	}
	if err := work.WaitOK(ctx, task2.GetId()); err != nil {
		t.Fatalf("discard warmup task: %v", err)
	}
	got2, _ := mgr.Get(ctx, run2.GetId())
	rawDiscArgs, _ := os.ReadFile(discArgsFile)
	if !strings.Contains(strings.ReplaceAll(string(rawDiscArgs), "\n", " "), "-r 5") {
		t.Fatalf("expected -r 5 (3 measured + 2 warmup), got %q", string(rawDiscArgs))
	}
	if got2.GetEffectiveWarmupStrategy() != warmupStrategyDiscard || got2.GetWarmupRepetitionsExcluded() != 2 {
		t.Fatalf("discard warmup strategy=%q excluded=%d", got2.GetEffectiveWarmupStrategy(), got2.GetWarmupRepetitionsExcluded())
	}
	tr2 := got2.GetTrials()[0]
	if len(tr2.GetSamplesTps()) != 3 || !almostEqual(tr2.GetDecodeTokensPerSecond(), 52.0, 1e-6) || !almostEqual(tr2.GetDecodeStats().GetMedian(), 52.0, 1e-6) || !almostEqual(tr2.GetDecodeStats().GetMin(), 50.0, 1e-6) {
		t.Fatalf("discarded warmup samples should leave [50,52,54] with mean=52, got trial=%+v", tr2)
	}

	// 3. Automatic fallback from discard_initial_samples to pre_run_loop when binary omits samples_ts.
	fbDir := filepath.Join(dir, "fallback")
	_ = os.MkdirAll(fbDir, 0o755)
	fbLog := filepath.Join(fbDir, "calls.log")
	fbBin := filepath.Join(fbDir, "llama-bench")
	fbScript := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -r, --repetitions <n>"
  exit 0
fi
echo "$*" >> %q
echo '[{"n_prompt":0,"n_gen":128,"avg_ns":2000000000,"avg_ts":64.0,"stddev_ts":0.5}]'
`, fbLog)
	_ = os.WriteFile(fbBin, []byte(fbScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-fb", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(fbDir, "llama-server"), Dir: fbDir, Facts: map[string]string{runtimes.FactBench: fbBin}, CreatedAt: timestamppb.Now()})

	run3, task3, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-fb", Repetitions: 3, WarmupRepetitions: 2},
	})
	if err != nil {
		t.Fatalf("fallback warmup Run: %v", err)
	}
	if err := work.WaitOK(ctx, task3.GetId()); err != nil {
		t.Fatalf("fallback warmup task: %v", err)
	}
	got3, _ := mgr.Get(ctx, run3.GetId())
	if got3.GetEffectiveWarmupStrategy() != warmupStrategyPreRun {
		t.Fatalf("fallback warmup strategy = %q, want %q", got3.GetEffectiveWarmupStrategy(), warmupStrategyPreRun)
	}
	fbCalls, _ := os.ReadFile(fbLog)
	if lines := strings.Split(strings.TrimSpace(string(fbCalls)), "\n"); len(lines) != 2 {
		t.Fatalf("expected 2 invocations (warmup then clean measured -r 3), got %d: %q", len(lines), string(fbCalls))
	}

	// 4. Duration-based pre_run_loop warmup.
	run4, task4, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-discard", Repetitions: 2, WarmupDurationMs: 120},
	})
	if err != nil {
		t.Fatalf("duration warmup Run: %v", err)
	}
	if err := work.WaitOK(ctx, task4.GetId()); err != nil {
		t.Fatalf("duration warmup task: %v", err)
	}
	got4, _ := mgr.Get(ctx, run4.GetId())
	if got4.GetEffectiveWarmupStrategy() != warmupStrategyPreRun || got4.GetWarmupDurationMsExecuted() < 120 {
		t.Fatalf("duration warmup strategy=%q dur_ms=%d", got4.GetEffectiveWarmupStrategy(), got4.GetWarmupDurationMsExecuted())
	}
}

// NEB-13 & NEB-15: Streaming JSONL live progress/ETA, per-point hardware & NUMA attribution,
// and partial completed-point persistence on failure or cancellation.
func TestWave5StreamingJSONLProgressPerPointAttributionAndPartialPersistence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)

	fakeSMI := filepath.Join(dir, "nvidia-smi")
	smiScript := `#!/bin/sh
if [ "$1" = "dmon" ]; then
  echo "# gpu   rxpci   txpci"
  echo "    0     500    1000"
  exit 0
fi
echo "80, 60, 12288, 250.0"
`
	_ = os.WriteFile(fakeSMI, []byte(smiScript), 0o755)

	// Streaming JSONL script: supports normal (3 points), fail_after_2, and slow_after_1 modes.
	streamBin := filepath.Join(dir, "llama-bench")
	streamScript := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json|jsonl>"
  echo "  -p, --n-prompt <n>"
  echo "  -n, --n-gen <n>"
  echo "  -ub, --ubatch-size <n>"
  echo "  -r, --repetitions <n>"
  exit 0
fi
sleep 0.12
echo '{"build_commit":"s1","n_ubatch":256,"n_prompt":0,"n_gen":128,"avg_ns":2560000000,"avg_ts":50.0,"stddev_ts":0.5,"samples_ts":[49.5,50.0,50.5],"samples_ns":[2585858585,2560000000,2534653465]}'
if [ "$BENCH_MODE" = "cancel_after_1" ]; then
  sleep 30
  exit 0
fi
sleep 0.12
echo '{"build_commit":"s1","n_ubatch":512,"n_prompt":0,"n_gen":128,"avg_ns":2000000000,"avg_ts":64.0,"stddev_ts":0.4,"samples_ts":[63.6,64.0,64.4],"samples_ns":[2012578616,2000000000,1987577639]}'
if [ "$BENCH_MODE" = "fail_after_2" ]; then
  echo "OOM on point 3" >&2
  exit 137
fi
sleep 0.12
echo '{"build_commit":"s1","n_ubatch":1024,"n_prompt":0,"n_gen":128,"avg_ns":1600000000,"avg_ts":80.0,"stddev_ts":0.6,"samples_ts":[79.4,80.0,80.6],"samples_ns":[1612090680,1600000000,1588089330]}'
`
	_ = os.WriteFile(streamBin, []byte(streamScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-stream", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: streamBin}, CreatedAt: timestamppb.Now()})

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 32 << 30, Facts: map[string]string{"index": "0"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 32 << 30, FreeBytes: 32 << 30},
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{
		DB:           database,
		Installs:     &installs.Manager{DB: database},
		Store:        blobs,
		Host:         prober,
		Tasks:        work,
		Events:       bus,
		Log:          discardLogger(),
		NvidiaSMIBin: fakeSMI,
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-3",
				MemoryPolicy: "default",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 4 << 30, AnonBytes: 4 << 30}},
			}
		},
	}

	// 1. Full 3-point JSONL sweep: observe live progress events & per-point hardware/NUMA attribution.
	sub := bus.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_BENCHMARK})
	var seenCompleted []uint32
	var seenMu sync.Mutex
	doneWatch := make(chan struct{})
	go func() {
		defer close(doneWatch)
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-sub.Events():
				if b := ev.GetBenchmark(); b != nil && b.GetProgress() != nil && b.GetState() == v1.BenchmarkState_BENCHMARK_STATE_RUNNING {
					seenMu.Lock()
					seenCompleted = append(seenCompleted, b.GetProgress().GetCompletedPoints())
					seenMu.Unlock()
				}
			}
		}
	}()

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId:     "hf",
			Repo:         "org/m",
			Group:        "Q4_K_M",
			InstallId:    "inst-stream",
			PromptTokens: []uint32{0},
			GenTokens:    []uint32{128},
			Ubatches:     []uint32{256, 512, 1024},
			Repetitions:  3,
		},
		Hardware: &v1.BenchmarkHardwareOptions{SampleGpu: true, SampleIntervalMs: 50},
	})
	if err != nil {
		t.Fatalf("streaming Run: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("streaming task failed: %v", err)
	}

	got, _ := mgr.Get(ctx, run.GetId())
	if len(got.GetTrials()) != 3 {
		t.Fatalf("got %d trials, want 3", len(got.GetTrials()))
	}
	for i, tr := range got.GetTrials() {
		if tr.GetHardware() == nil || !tr.GetHardware().GetGpuSampled() {
			t.Errorf("trial[%d] missing per-point hardware: %+v", i, tr.GetHardware())
		}
		if tr.GetVramHeadroomBytes() != (20<<30) {
			t.Errorf("trial[%d] vram_headroom_bytes = %d, want 20 GiB", i, tr.GetVramHeadroomBytes())
		}
		if tr.GetEnergyJoulesPerToken() <= 0 {
			t.Errorf("trial[%d] missing energy_joules_per_token", i)
		}
		if tr.GetAffinityReport() == nil || tr.GetAffinityReport().GetPeakRssBytes() != (4<<30) {
			t.Errorf("trial[%d] missing unpinned baseline NUMA residency: %+v", i, tr.GetAffinityReport())
		}
		if tr.GetStartedAt() == nil || tr.GetFinishedAt() == nil {
			t.Errorf("trial[%d] missing timestamps", i)
		}
	}
	seenMu.Lock()
	sawIntermediate := slices.Contains(seenCompleted, 1) && slices.Contains(seenCompleted, 2)
	seenMu.Unlock()
	if !sawIntermediate {
		t.Fatalf("expected live intermediate completed_points updates (1, 2), saw %v", seenCompleted)
	}

	// 2. Partial persistence on failure after 2 points.
	t.Setenv("BENCH_MODE", "fail_after_2")
	runFail, taskFail, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-stream",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256, 512, 1024},
		},
	})
	if err != nil {
		t.Fatalf("partial fail Run: %v", err)
	}
	_, _ = work.Wait(ctx, taskFail.GetId())
	gotFail, _ := mgr.Get(ctx, runFail.GetId())
	if gotFail.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", gotFail.GetState())
	}
	if len(gotFail.GetTrials()) != 2 || gotFail.GetSummary().GetTrialsSucceeded() != 2 {
		t.Fatalf("expected 2 completed partial trials persisted on failure, got trials=%d summary=%+v", len(gotFail.GetTrials()), gotFail.GetSummary())
	}
	if gotFail.GetDiagnostics() == nil || gotFail.GetDiagnostics().GetExitCode() != 137 {
		t.Fatalf("expected failure diagnostics exit 137, got %+v", gotFail.GetDiagnostics())
	}

	// 3. Partial persistence on cancellation after 1 point.
	t.Setenv("BENCH_MODE", "cancel_after_1")
	runCanc, taskCanc, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-stream",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256, 512},
		},
	})
	if err != nil {
		t.Fatalf("partial cancel Run: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := mgr.Get(ctx, runCanc.GetId())
		if len(cur.GetTrials()) >= 1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if _, err := work.Cancel(taskCanc.GetId()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, _ = work.Wait(ctx, taskCanc.GetId())
	gotCanc, _ := mgr.Get(ctx, runCanc.GetId())
	if gotCanc.GetState() != v1.BenchmarkState_BENCHMARK_STATE_CANCELLED {
		t.Fatalf("state = %v, want CANCELLED", gotCanc.GetState())
	}
	if len(gotCanc.GetTrials()) != 1 || gotCanc.GetSummary().GetTrialsSucceeded() != 1 {
		t.Fatalf("expected 1 completed partial trial persisted on cancel, got %d", len(gotCanc.GetTrials()))
	}
}

// NEB-20: Complete immutable provenance snapshot unaffected by later slot edits.
func TestWave5ImmutableProvenanceUnaffectedBySlotEdits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)

	benchBin := filepath.Join(dir, "llama-bench")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json> (default: md)"
  echo "  -lm, --load-mode <auto|none|mmap> (default: auto)"
  exit 0
fi
echo '[{"build_commit":"prov777","build_number":5500,"cpu_info":"AMD EPYC 9554","gpu_info":"NVIDIA RTX PRO 6000","backends":"CUDA","model_type":"qwen3 30B","load_mode":"none","n_threads":16,"n_prompt":0,"n_gen":128,"avg_ns":2000000000,"avg_ts":64.0,"stddev_ts":0.2}]'
`
	if err := os.WriteFile(benchBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	rawBin, _ := os.ReadFile(benchBin)
	sum := sha256.Sum256(rawBin)
	wantBinHash := hex.EncodeToString(sum[:])

	_ = database.PutBuild(ctx, &v1.Build{
		Id:        "build-42",
		RecipeId:  "llamacpp",
		RuntimeId: "llamacpp",
		Variant:   "cuda",
		Commit:    "prov777",
		Vars:      map[string]string{"GGML_CUDA": "ON", "API_TOKEN": "sk-buildsecret999999999"},
		Patches:   []string{"moe-cache.patch"},
		CreatedAt: timestamppb.Now(),
	})
	_ = database.PutInstall(ctx, &v1.Install{
		Id:        "inst-prov",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      filepath.Join(dir, "llama-server"),
		Dir:       dir,
		Version:   "b5500",
		BuildId:   "build-42",
		Facts:     map[string]string{runtimes.FactBench: benchBin, "commit": "prov777"},
		CreatedAt: timestamppb.Now(),
	})

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX PRO 6000", MemoryTotalBytes: 96 << 30, Facts: map[string]string{"index": "0", "driver_version": "580.65.06"}},
			{Id: "cpu-0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Vendor: "amd", Name: "AMD EPYC 9554", Facts: map[string]string{"cores": "64", "threads": "128"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 96 << 30, FreeBytes: 96 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 256 << 30, FreeBytes: 256 << 30},
		},
		numa: &v1.NumaTopology{
			Nodes:             []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, MemoryTotalBytes: 256 << 30}},
			TotalCpus:         128,
			TotalPhysicalCpus: 64,
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	instMgr := &installs.Manager{DB: database}
	reg := fake.NewRegistrar()
	slotMgr := &slots.Manager{
		DB:        database,
		Instances: &instances.Manager{Installs: instMgr},
		Registrar: reg,
		Routes:    reg,
		Events:    bus,
		Log:       discardLogger(),
	}
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}
	slot, err := slotMgr.Create(ctx, &v1.CreateSlotRequest{
		Name:      "original-slot-name",
		RuntimeId: "llamacpp",
		InstallId: "inst-prov",
		Params: map[string]string{
			"load_mode":      "none",
			"env.HF_TOKEN":   "hf_secretprovenance12345",
			"env.GGML_SCHED": "1",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	slot.Request = &v1.RunRequest{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M"}
	_ = database.PutSlot(ctx, slot)
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		DB:       database,
		Slots:    slotMgr,
		Installs: &installs.Manager{DB: database},
		Store:    blobs,
		Host:     prober,
		Tasks:    work,
		Events:   bus,
		Log:      discardLogger(),
	}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SlotId: slot.GetId()},
	})
	if err != nil {
		t.Fatalf("provenance Run: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("provenance task: %v", err)
	}

	// Mutate the slot after the benchmark completes.
	_, err = slotMgr.Update(ctx, &v1.UpdateSlotRequest{
		Id:     slot.GetId(),
		Name:   "renamed-slot",
		Params: map[string]string{"load_mode": "mmap"},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	prov := got.GetProvenance()
	if prov == nil {
		t.Fatal("expected non-nil Provenance")
	}
	if prov.GetSlotName() != "original-slot-name" {
		t.Fatalf("provenance slot_name = %q, want original-slot-name (must remain immutable after slot rename)", prov.GetSlotName())
	}
	if prov.GetExecutablePath() != benchBin || prov.GetExecutableSha256() != wantBinHash {
		t.Fatalf("executable provenance = (%q, %q), want (%q, %q)", prov.GetExecutablePath(), prov.GetExecutableSha256(), benchBin, wantBinHash)
	}
	if prov.GetRuntimeVersion() != "b5500" || prov.GetBuildId() != "build-42" || prov.GetBuildVariant() != "cuda" || !slices.Contains(prov.GetBuildPatches(), "moe-cache.patch") {
		t.Fatalf("build provenance = %+v", prov)
	}
	if prov.GetBuildVars()["API_TOKEN"] != redact.Placeholder || prov.GetBuildVars()["GGML_CUDA"] != "ON" {
		t.Fatalf("build_vars redaction = %v", prov.GetBuildVars())
	}
	if prov.GetModelRevision() != "main" || prov.GetModelCommit() != "modelcommit123" || prov.GetModelFormat() != "gguf" || prov.GetWeightsSha256() != "deadbeefweights" {
		t.Fatalf("model provenance = %+v", prov)
	}
	if prov.GetEffectiveLoadMode() != "none" || prov.GetEnvOverrides()["HF_TOKEN"] != redact.Placeholder || prov.GetEnvOverrides()["GGML_SCHED"] != "1" {
		t.Fatalf("env/load_mode provenance = %+v", prov)
	}
	if prov.GetGpuDriverVersion() != "580.65.06" || !slices.Contains(prov.GetGpuNames(), "RTX PRO 6000") {
		t.Fatalf("gpu provenance = driver:%q names:%v", prov.GetGpuDriverVersion(), prov.GetGpuNames())
	}
	if prov.GetCpuModel() != "AMD EPYC 9554" || prov.GetCpuCores() != 64 || prov.GetCpuThreads() != 128 || !strings.Contains(prov.GetNumaSummary(), "node0") {
		t.Fatalf("cpu/numa provenance = %+v", prov)
	}
	if prov.GetRuntimeDefaults()["backends"] != "CUDA" || prov.GetRuntimeDefaults()["cpu_info"] != "AMD EPYC 9554" {
		t.Fatalf("runtime_defaults = %v", prov.GetRuntimeDefaults())
	}
}

// NEB-21: Multi-load_modes sweep execution, per-trial load_mode stamping, and synchronous validation.
func TestWave5MultiLoadModesSweepAndValidation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)

	// Binary supporting --load-mode <auto|none|mmap|dio> that echoes back its resolved --load-mode.
	bin := filepath.Join(dir, "llama-bench")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json|jsonl>"
  echo "  -lm, --load-mode <auto|none|mmap|dio>"
  echo "  -p, --n-prompt <n>"
  echo "  -n, --n-gen <n>"
  exit 0
fi
LM="auto"
while [ $# -gt 0 ]; do
  if [ "$1" = "--load-mode" ] || [ "$1" = "-lm" ]; then
    LM="$2"
    shift 2
    continue
  fi
  shift
done
echo "{\"load_mode\":\"$LM\",\"n_prompt\":0,\"n_gen\":128,\"avg_ns\":2000000000,\"avg_ts\":64.0,\"stddev_ts\":0.1}"
`
	_ = os.WriteFile(bin, []byte(script), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-lm", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: bin}, CreatedAt: timestamppb.Now()})

	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{DB: database, Installs: &installs.Manager{DB: database}, Store: blobs, Tasks: work, Events: bus, Log: discardLogger()}

	// Reject unsupported mode in load_modes synchronously.
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-lm", LoadModes: []string{"none", "mlock"}},
	}); !errors.Is(err, ErrBenchmark) || !strings.Contains(err.Error(), "mlock") {
		t.Fatalf("expected synchronous rejection of unsupported mlock in load_modes, got %v", err)
	}

	// Valid multi-mode sweep across none, mmap, dio.
	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-lm",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128},
			LoadModes: []string{"none", "mmap", "dio"},
		},
	})
	if err != nil {
		t.Fatalf("multi load_modes Run: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("multi load_modes task: %v", err)
	}
	got, _ := mgr.Get(ctx, run.GetId())
	if len(got.GetTrials()) != 3 {
		t.Fatalf("got %d trials, want 3 (one per load_mode)", len(got.GetTrials()))
	}
	wantModes := []string{"none", "mmap", "dio"}
	for i, want := range wantModes {
		tr := got.GetTrials()[i]
		if tr.GetPointParams()["load_mode"] != want {
			t.Errorf("trial[%d] point_params[load_mode] = %q, want %q", i, tr.GetPointParams()["load_mode"], want)
		}
		if !strings.Contains(tr.GetName(), "load_mode="+want) {
			t.Errorf("trial[%d] name = %q, expected load_mode=%s", i, tr.GetName(), want)
		}
	}
}

// NEB-22: Distinct context_capacity vs depth_tokens, effective_kv_bytes estimation, and production mismatch warnings.
func TestWave5ContextCapacityEffectiveKVAndMismatchWarnings(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	desc := &v1.Descriptor{
		Architecture: "llama",
		Params: map[string]float64{
			"n_layer":       32,
			"n_head_kv":     8,
			"head_dim":      128,
			"head_dim_v":    128,
			"context_train": 131072,
		},
	}
	blobs, _ := seedTestModel(t, dir, desc)

	bin := filepath.Join(dir, "llama-bench")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -p, --n-prompt <n>"
  echo "  -n, --n-gen <n>"
  echo "  -d, --n-depth <n>"
  echo "  -ctk, --cache-type-k <t>"
  echo "  -ctv, --cache-type-v <t>"
  exit 0
fi
cat <<'JSON'
[
  {"n_prompt":512,"n_gen":0,"n_depth":0,"type_k":"f16","type_v":"f16","avg_ns":200000000,"avg_ts":2560.0,"stddev_ts":5.0},
  {"n_prompt":0,"n_gen":128,"n_depth":4096,"type_k":"f16","type_v":"f16","avg_ns":2560000000,"avg_ts":50.0,"stddev_ts":0.5}
]
JSON
`
	_ = os.WriteFile(bin, []byte(script), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-kv", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: bin}, CreatedAt: timestamppb.Now()})

	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	instMgr := &installs.Manager{DB: database}
	reg := fake.NewRegistrar()
	slotMgr := &slots.Manager{
		DB:        database,
		Instances: &instances.Manager{Installs: instMgr},
		Registrar: reg,
		Routes:    reg,
		Events:    bus,
		Log:       discardLogger(),
	}
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}
	slot, err := slotMgr.Create(ctx, &v1.CreateSlotRequest{
		Name:      "prod-64k",
		RuntimeId: "llamacpp",
		InstallId: "inst-kv",
		Params: map[string]string{
			"n_ctx":        "65536",
			"n_parallel":   "4",
			"cache_type_k": "f16",
			"cache_type_v": "f16",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	slot.Request = &v1.RunRequest{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M"}
	_ = database.PutSlot(ctx, slot)
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{DB: database, Slots: slotMgr, Installs: &installs.Manager{DB: database}, Store: blobs, Tasks: work, Events: bus, Log: discardLogger()}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SlotId:       slot.GetId(),
			PromptTokens: []uint32{512},
			GenTokens:    []uint32{128},
			DepthTokens:  []uint32{0, 4096},
		},
	})
	if err != nil {
		t.Fatalf("kv Run: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("kv task: %v", err)
	}
	got, _ := mgr.Get(ctx, run.GetId())
	if len(got.GetTrials()) != 2 {
		t.Fatalf("got %d trials, want 2", len(got.GetTrials()))
	}
	// Trial 0: pp512 @ d=0 -> context_capacity=512, depth_tokens=0.
	// KV per token = 32 layers * 8 kv_heads * (128+128) elems * 2 bytes (f16) = 131072 bytes/token = 128 KiB/token.
	// 512 tokens * 128 KiB = 64 MiB.
	tr0 := got.GetTrials()[0]
	if tr0.GetContextCapacity() != 512 || tr0.GetDepthTokens() != 0 || tr0.GetPromptTokens() != 512 {
		t.Fatalf("tr0 context/depth = cap:%d depth:%d prompt:%d", tr0.GetContextCapacity(), tr0.GetDepthTokens(), tr0.GetPromptTokens())
	}
	if tr0.GetEffectiveKvBytes() != (64<<20) {
		t.Fatalf("tr0 effective_kv_bytes = %d, want 64 MiB (%d)", tr0.GetEffectiveKvBytes(), uint64(64<<20))
	}
	// Trial 1: tg128 @ d=4096 -> context_capacity=4224, depth_tokens=4096, completion_tokens=128.
	// 4224 * 128 KiB = 528 MiB.
	tr1 := got.GetTrials()[1]
	if tr1.GetContextCapacity() != 4224 || tr1.GetDepthTokens() != 4096 || tr1.GetCompletionTokens() != 128 {
		t.Fatalf("tr1 context/depth = cap:%d depth:%d comp:%d", tr1.GetContextCapacity(), tr1.GetDepthTokens(), tr1.GetCompletionTokens())
	}
	if tr1.GetEffectiveKvBytes() != (528<<20) {
		t.Fatalf("tr1 effective_kv_bytes = %d, want 528 MiB (%d)", tr1.GetEffectiveKvBytes(), uint64(528<<20))
	}

	// Verify production mismatch warnings (context 4224 < 65536, n_parallel=4, KV footprint mismatch).
	joinedWarns := strings.Join(got.GetWarnings(), "\n")
	for _, want := range []string{"65536", "n_parallel=4", "KV cache footprint"} {
		if !strings.Contains(joinedWarns, want) {
			t.Errorf("expected warning containing %q, got warnings: %v", want, got.GetWarnings())
		}
	}
}

// Regression tests for Wave 5 review findings:
// #9 (finite/CV guards), #6 (splitOverrideTensors regex quantifiers), #10 (omitted flag redaction),
// #17 (parseSlotServerArgs edge cases), #18 (BuildPatches sanitization).
func TestWave5ReviewStatsParityAndRedactionRegressions(t *testing.T) {
	// #9: computeSampleStats filters NaN/Inf and returns nil if none remain.
	if got := computeSampleStats([]float64{math.NaN(), math.Inf(1), math.Inf(-1)}); got != nil {
		t.Fatalf("expected nil for all non-finite samples, got %+v", got)
	}
	st := computeSampleStats([]float64{math.NaN(), 10.0, math.Inf(1), 20.0})
	if st == nil || st.GetCount() != 2 || !almostEqual(st.GetMean(), 15.0, 1e-6) || !almostEqual(st.GetMedian(), 15.0, 1e-6) {
		t.Fatalf("filtered finite stats = %+v", st)
	}

	// #9: statsFromAggregate rejects non-finite values and gates Cv on count >= 2.
	if got := statsFromAggregate(math.NaN(), 1.0, 3); got != nil {
		t.Fatalf("expected nil for NaN mean, got %+v", got)
	}
	if got := statsFromAggregate(50.0, math.Inf(1), 3); got != nil {
		t.Fatalf("expected nil for Inf stddev, got %+v", got)
	}
	agg1 := statsFromAggregate(50.0, 5.0, 1)
	if agg1 == nil || agg1.GetCount() != 1 || agg1.GetCv() != 0 {
		t.Fatalf("expected Cv=0 for count=1, got %+v", agg1)
	}
	agg3 := statsFromAggregate(50.0, 5.0, 3)
	if agg3 == nil || !almostEqual(agg3.GetCv(), 0.1, 1e-6) {
		t.Fatalf("expected Cv=0.1 for count=3, got %+v", agg3)
	}
	// parseLlamaBenchJSON without samples_ts passes count=1 (never 0) to aggregate fallback.
	trials, _, err := parseLlamaBenchJSON([]byte(`[{"n_prompt":0,"n_gen":128,"avg_ns":2560000000,"avg_ts":50.0,"stddev_ts":2.0}]`))
	if err != nil || len(trials) != 1 || trials[0].GetDecodeStats().GetCount() != 1 || trials[0].GetDecodeStats().GetCv() != 0 {
		t.Fatalf("parseLlamaBenchJSON fallback stats = %+v err=%v", trials, err)
	}

	// #6: splitOverrideTensors preserves regex quantifiers {m,n} and character classes [a,b].
	ot := splitOverrideTensors(`blk\.{0,1}\.ffn=CPU,blk\.[2,3]\.ffn=CPU,blk\.(4,5)\.ffn=CPU`)
	if len(ot) != 3 || ot[0] != `blk\.{0,1}\.ffn=CPU` || ot[1] != `blk\.[2,3]\.ffn=CPU` || ot[2] != `blk\.(4,5)\.ffn=CPU` {
		t.Fatalf("splitOverrideTensors corrupted regexes: %#v", ot)
	}

	// #10: Omitted parity flags redact --api-key and -H Authorization in both parseSlotServerArgs and Sanitize.
	slot := &v1.Slot{
		Id:   "slot-sec",
		Name: "sec",
		Args: `--api-key mycustomsecretvalue -H "Authorization: Bearer supersecrettoken" --kv-offload=off --cpu-moe=off --no-host=off`,
		Params: map[string]string{
			"cpu_moe": "true",
			"no_host": "true",
		},
	}
	parsed := parseSlotServerArgs(slot, nil, "", nil, nil, nil)
	if parsed.params["kv_offload"] != "off" || parsed.params["cpu_moe"] != "false" || parsed.params["no_host"] != "false" {
		t.Fatalf("parseSlotServerArgs edge cases failed: %+v", parsed.params)
	}
	for _, om := range parsed.omitted {
		if strings.Contains(om.GetValue(), "mycustomsecretvalue") || strings.Contains(om.GetValue(), "supersecrettoken") {
			t.Fatalf("omitted flag leaked secret: %+v", om)
		}
	}
	if got := redactParityValue("--api-key", "mycustomsecretvalue"); got != redact.Placeholder {
		t.Fatalf("redactParityValue(--api-key) = %q, want %q", got, redact.Placeholder)
	}
	if got := redactParityValue("-H", "Authorization: Bearer supersecrettoken"); strings.Contains(got, "supersecrettoken") {
		t.Fatalf("redactParityValue(-H) leaked bearer token: %q", got)
	}

	// #17: cpu_moe is suppressed when explicit n_cpu_moe is resolved from slot/instance params.
	slotWithNCMoE := &v1.Slot{
		Id:   "slot-ncmoe",
		Name: "ncmoe",
		Params: map[string]string{
			"n_cpu_moe": "12",
			"cpu_moe":   "true",
		},
	}
	eff, parity := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{}, slotWithNCMoE, nil, nil, nil, nil, "", nil, nil, nil)
	if eff.cpuMoe {
		t.Fatalf("expected cpu_moe suppressed when n_cpu_moe=12 is resolved, got eff=%+v", eff)
	}
	if len(eff.cpuMoeLayers) != 1 || eff.cpuMoeLayers[0] != 12 {
		t.Fatalf("expected n_cpu_moe=[12], got %v", eff.cpuMoeLayers)
	}
	foundCpuMoeOverridden := false
	for _, ov := range parity.GetOverridden() {
		if ov.GetName() == "cpu_moe" {
			foundCpuMoeOverridden = true
		}
	}
	if !foundCpuMoeOverridden {
		t.Fatalf("expected cpu_moe in parity.Overridden when superseded by n_cpu_moe, got %+v", parity)
	}

	// #18: Sanitize redacts secrets inside Provenance.BuildPatches.
	san := Sanitize(&v1.BenchmarkRun{
		Provenance: &v1.BenchmarkProvenance{
			BuildPatches: []string{"https://user:superpass@example.com/fix.patch", "token=sk-patchsecret1234567890"},
		},
	})
	for _, p := range san.GetProvenance().GetBuildPatches() {
		if strings.Contains(p, "superpass") || strings.Contains(p, "sk-patchsecret1234567890") {
			t.Fatalf("BuildPatches leaked secret after Sanitize: %q", p)
		}
	}
}

// Regression tests for Wave 5 review findings:
// #4 (discard_initial_samples avgNS reset, index alignment, insufficient-sample fallback rollback, duration warmup accounting)
// #5 (bounded line buffers in jsonlStreamCapture and stderrCapture, in-place stderr tail ring).
func TestWave5ReviewWarmupDiscardAndBoundedCaptureRegressions(t *testing.T) {
	// #4a: When samples_ts is discarded and samples_ns is absent, clear stale avgNS so pp TtftMs recomputes from post-warmup avgTS.
	ppRow := llamaBenchRow{
		NPrompt:   512,
		NGen:      0,
		AvgNS:     5_000_000_000, // stale un-discarded average (5000 ms)
		AvgTS:     100.0,
		SamplesTS: []float64{10.0, 2000.0, 2000.0},
	}
	ppTrial := buildTrialFromBenchRow(ppRow, "", nil, nil, 2, 1)
	if !almostEqual(ppTrial.GetPromptTokensPerSecond(), 2000.0, 1e-6) {
		t.Fatalf("pp post-discard prompt t/s = %v, want 2000", ppTrial.GetPromptTokensPerSecond())
	}
	// 512 tokens / 2000 tok/s * 1000 = 256 ms (NOT 5000 ms from stale row.AvgNS).
	if !almostEqual(ppTrial.GetTtftMs(), 256.0, 1e-6) {
		t.Fatalf("pp TtftMs = %v, want 256.0 (must ignore stale un-discarded avgNS)", ppTrial.GetTtftMs())
	}

	// #4b: Index alignment when samples_ns alone is emitted with a <=0 warmup slot before slicing.
	nsOnlyRow := llamaBenchRow{
		NPrompt:   0,
		NGen:      100,
		SamplesNS: []int64{0, 2_000_000_000, 1_000_000_000}, // idx 0 is warmup (0 ns), kept: 2s (50 t/s), 1s (100 t/s)
	}
	nsTrial := buildTrialFromBenchRow(nsOnlyRow, "", nil, nil, 2, 1)
	if len(nsTrial.GetSamplesTps()) != 2 || !almostEqual(nsTrial.GetSamplesTps()[0], 50.0, 1e-6) || !almostEqual(nsTrial.GetSamplesTps()[1], 100.0, 1e-6) {
		t.Fatalf("samples_ns index alignment broken: %+v", nsTrial.GetSamplesTps())
	}

	// #5: jsonlStreamCapture caps oversized single lines (>4 MiB) and recovers cleanly on the next newline.
	var parsedRows []llamaBenchRow
	jsc := &jsonlStreamCapture{
		diagCap: &boundedCapture{limit: 128},
		rawMax:  1024,
		onRow:   func(r llamaBenchRow) { parsedRows = append(parsedRows, r) },
	}
	oversized := bytes.Repeat([]byte("A"), maxJSONLLineBytes+1024)
	_, _ = jsc.Write(oversized)
	if jsc.line.Len() != 0 || !jsc.discardLine {
		t.Fatalf("expected oversized JSONL line discarded, lineLen=%d discard=%v", jsc.line.Len(), jsc.discardLine)
	}
	_, _ = jsc.Write([]byte("\n{\"n_prompt\":0,\"n_gen\":128,\"avg_ts\":42.0}\n"))
	if len(parsedRows) != 1 || parsedRows[0].AvgTS != 42.0 {
		t.Fatalf("jsonlStreamCapture failed to recover after oversized line: %+v", parsedRows)
	}

	// #5: stderrCapture caps oversized single lines (>64 KiB), shifts kept in place, and recovers on next newline.
	var seenLines []string
	sc := &stderrCapture{
		limit:  64,
		onLine: func(s string) { seenLines = append(seenLines, s) },
	}
	_, _ = sc.Write(bytes.Repeat([]byte("B"), maxStderrLineBytes+512))
	if sc.line.Len() != 0 || !sc.discardLine {
		t.Fatalf("expected oversized stderr line discarded, lineLen=%d discard=%v", sc.line.Len(), sc.discardLine)
	}
	_, _ = sc.Write([]byte("\nfinal fatal line\n"))
	sc.flush()
	if len(seenLines) != 1 || seenLines[0] != "final fatal line" {
		t.Fatalf("stderrCapture failed to recover after oversized line: %v", seenLines)
	}
	if !sc.isTruncated() || !strings.HasSuffix(sc.tail(), "final fatal line\n") || len(sc.tail()) != 64 {
		t.Fatalf("stderrCapture tail wrong: trunc=%v len=%d tail=%q", sc.isTruncated(), len(sc.tail()), sc.tail())
	}

	if runtime.GOOS == "windows" {
		return
	}

	// #4c + #4d: Streaming discard_initial_samples rollback on insufficient samples (point 1 OK, point 2 short -> rollback without duplicate trials)
	// AND duration warmup leaves WarmupRepetitionsExcluded == 0 even when warmup_repetitions > 0.
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{DB: database, Installs: &installs.Manager{DB: database}, Store: blobs, Tasks: work, Events: bus, Log: discardLogger()}

	countFile := filepath.Join(dir, "invocations.txt")
	bin := filepath.Join(dir, "llama-bench")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json|jsonl>"
  echo "  -p, --n-prompt <n>"
  echo "  -n, --n-gen <n>"
  echo "  -ub, --ubatch-size <n>"
  echo "  -r, --repetitions <n>"
  exit 0
fi
echo run >> %q
COUNT=$(wc -l < %q)
if [ "$COUNT" -eq 1 ]; then
  # First invocation (discard_initial_samples): row 1 has 5 samples, row 2 has only 2 (<= discardWarmup=2) -> triggers fallback & rollback.
  echo '{"build_commit":"streamc1","n_ubatch":256,"n_prompt":0,"n_gen":128,"avg_ts":50.0,"samples_ts":[10,12,50,52,54]}'
  echo '{"build_commit":"streamc1","n_ubatch":512,"n_prompt":0,"n_gen":128,"avg_ts":60.0,"samples_ts":[10,12]}'
else
  # Fallback clean measured invocation.
  echo '{"build_commit":"streamc1","n_ubatch":256,"n_prompt":0,"n_gen":128,"avg_ts":55.0,"samples_ts":[54,55,56]}'
  echo '{"build_commit":"streamc1","n_ubatch":512,"n_prompt":0,"n_gen":128,"avg_ts":65.0,"samples_ts":[64,65,66]}'
fi
`, countFile, countFile)
	_ = os.WriteFile(bin, []byte(script), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-rb", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: bin}, CreatedAt: timestamppb.Now()})

	runRB, taskRB, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-rb",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256, 512},
			Repetitions: 3, WarmupRepetitions: 2,
		},
	})
	if err != nil {
		t.Fatalf("rollback Run: %v", err)
	}
	if err := work.WaitOK(ctx, taskRB.GetId()); err != nil {
		t.Fatalf("rollback task: %v", err)
	}
	gotRB, _ := mgr.Get(ctx, runRB.GetId())
	if gotRB.GetEffectiveWarmupStrategy() != warmupStrategyPreRun {
		t.Fatalf("strategy = %q, want %q", gotRB.GetEffectiveWarmupStrategy(), warmupStrategyPreRun)
	}
	if len(gotRB.GetTrials()) != 2 {
		t.Fatalf("expected exactly 2 trials after streaming rollback (no duplicates), got %d: %+v", len(gotRB.GetTrials()), gotRB.GetTrials())
	}
	if gotRB.GetTrials()[0].GetName() != "tg128/n_ubatch=256" || gotRB.GetTrials()[1].GetName() != "tg128/n_ubatch=512" {
		t.Fatalf("unexpected trial names after nameCounts rollback: %q, %q", gotRB.GetTrials()[0].GetName(), gotRB.GetTrials()[1].GetName())
	}
	if gotRB.GetBuildCommit() != "streamc1" {
		t.Fatalf("expected streamed build_commit mirrored onto run, got %q", gotRB.GetBuildCommit())
	}

	// #4d: Duration warmup (even with WarmupRepetitions also set) must NOT report WarmupRepetitionsExcluded > 0.
	runDur, taskDur, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-rb",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256},
			Repetitions: 3, WarmupRepetitions: 2, WarmupDurationMs: 20,
		},
	})
	if err != nil {
		t.Fatalf("duration Run: %v", err)
	}
	if err := work.WaitOK(ctx, taskDur.GetId()); err != nil {
		t.Fatalf("duration task: %v", err)
	}
	gotDur, _ := mgr.Get(ctx, runDur.GetId())
	if gotDur.GetEffectiveWarmupStrategy() != warmupStrategyPreRun || gotDur.GetWarmupRepetitionsExcluded() != 0 {
		t.Fatalf("duration warmup should not set WarmupRepetitionsExcluded: strategy=%q excluded=%d", gotDur.GetEffectiveWarmupStrategy(), gotDur.GetWarmupRepetitionsExcluded())
	}
}

// Regression tests for Wave 5 review findings:
// #2 + #15 (fast streaming JSONL points always get non-nil per-trial AffinityReport without cross-trial leak),
// #8 (partial-run multi-group affinity/warnings preserved on later group failure + warmup failure Diagnostics),
// #16 (PLACEMENT_HOST clears targetDevices before affinity.Resolve).
func TestWave5ReviewFastResidencyWarmupDiagPartialAffinityAndHostPlacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, _ := seedTestModel(t, dir, nil)

	// Fast zero-sleep JSONL stub to exercise findings #2 and #15.
	fastBin := filepath.Join(dir, "llama-bench-fast")
	fastScript := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json|jsonl>"
  echo "  -p, --n-prompt <n>"
  echo "  -n, --n-gen <n>"
  echo "  -ub, --ubatch-size <n>"
  echo "  --load-mode <auto|none|mmap>"
  exit 0
fi
if [ "$FAIL_ON_MMAP" = "1" ]; then
  for a in "$@"; do
    if [ "$a" = "mmap" ]; then
      echo "mmap group failed" >&2
      exit 7
    fi
  done
fi
echo '{"build_commit":"fast123","n_ubatch":256,"n_prompt":0,"n_gen":128,"load_mode":"none","avg_ts":50.0,"samples_ts":[49,50,51]}'
echo '{"build_commit":"fast123","n_ubatch":512,"n_prompt":0,"n_gen":128,"load_mode":"none","avg_ts":60.0,"samples_ts":[59,60,61]}'
`
	_ = os.WriteFile(fastBin, []byte(fastScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-fast", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: fastBin}, CreatedAt: timestamppb.Now()})

	// Failing warmup stub to exercise finding #8 (warmup failure populates run.Diagnostics).
	warmFailBin := filepath.Join(dir, "llama-bench-warmfail")
	warmFailScript := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  -m, --model <filename>"
  echo "  -o, --output <csv|json>"
  echo "  -r, --repetitions <n>"
  exit 0
fi
echo "warmup stdout detail"
echo "warmup fatal OOM token=sk-warmupsecret1234567890" >&2
exit 9
`
	_ = os.WriteFile(warmFailBin, []byte(warmFailScript), 0o755)
	_ = database.PutInstall(ctx, &v1.Install{Id: "inst-warmfail", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT, Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{runtimes.FactBench: warmFailBin}, CreatedAt: timestamppb.Now()})

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 32 << 30, Facts: map[string]string{"index": "0", "numa_node": "0"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 32 << 30, FreeBytes: 32 << 30},
		},
		numa: &v1.NumaTopology{
			Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
			AllowedNodes:          []uint32{0},
			AllowedCpus:           []uint32{0, 1, 2, 3},
			CpuAffinityPermitted:  true,
			MemoryPolicyPermitted: true,
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	instMgr := &installs.Manager{DB: database}
	reg := fake.NewRegistrar()
	slotMgr := &slots.Manager{
		DB:        database,
		Instances: &instances.Manager{Installs: instMgr},
		Registrar: reg,
		Routes:    reg,
		Events:    bus,
		Log:       discardLogger(),
	}
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}

	var rssSeq uint64
	var rssMu sync.Mutex
	mgr := &Manager{
		DB:       database,
		Slots:    slotMgr,
		Installs: instMgr,
		Store:    blobs,
		Host:     prober,
		Tasks:    work,
		Events:   bus,
		Log:      discardLogger(),
		MeasureAffinity: func(int) affinity.Observed {
			rssMu.Lock()
			rssSeq++
			sz := (2 + rssSeq) << 30
			rssMu.Unlock()
			return affinity.Observed{
				CPUs:         "0-3",
				MemoryPolicy: "default",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: sz, AnonBytes: sz}},
			}
		},
	}

	// #2 + #15: Fast zero-sleep streaming points must BOTH get non-nil per-trial AffinityReport.
	runFast, taskFast, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-fast",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256, 512},
		},
	})
	if err != nil {
		t.Fatalf("fast Run: %v", err)
	}
	if err := work.WaitOK(ctx, taskFast.GetId()); err != nil {
		t.Fatalf("fast task: %v", err)
	}
	gotFast, _ := mgr.Get(ctx, runFast.GetId())
	if len(gotFast.GetTrials()) != 2 {
		t.Fatalf("got %d trials, want 2", len(gotFast.GetTrials()))
	}
	for i, tr := range gotFast.GetTrials() {
		if tr.GetAffinityReport() == nil || tr.GetAffinityReport().GetPeakRssBytes() == 0 {
			t.Fatalf("fast trial[%d] missing per-trial AffinityReport: %+v", i, tr.GetAffinityReport())
		}
	}

	// #8a: Multi-group failure on group 2 (mmap) preserves group 1's AffinityReport and mmap warnings via defer.
	t.Setenv("FAIL_ON_MMAP", "1")
	runMulti, taskMulti, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-fast",
			PromptTokens: []uint32{0}, GenTokens: []uint32{128}, Ubatches: []uint32{256, 512},
			LoadModes: []string{"none", "mmap"},
			Affinity:  &v1.Affinity{MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND, NumaNode: "0"},
		},
	})
	if err != nil {
		t.Fatalf("multi-group Run: %v", err)
	}
	_, _ = work.Wait(ctx, taskMulti.GetId())
	gotMulti, _ := mgr.Get(ctx, runMulti.GetId())
	if gotMulti.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", gotMulti.GetState())
	}
	if gotMulti.GetAffinityReport() == nil || gotMulti.GetAffinityReport().GetPeakRssBytes() == 0 {
		t.Fatalf("expected earlier group's AffinityReport preserved on group 2 failure, got %+v", gotMulti.GetAffinityReport())
	}
	if len(gotMulti.GetTrials()) != 2 {
		t.Fatalf("expected 2 completed trials from group 1 preserved, got %d", len(gotMulti.GetTrials()))
	}

	// #8b: Warmup failure populates run.Diagnostics with exit code, command, stdout, and redacted stderr.
	runWF, taskWF, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf", Repo: "org/m", Group: "Q4_K_M", InstallId: "inst-warmfail",
			WarmupDurationMs: 50,
		},
	})
	if err != nil {
		t.Fatalf("warmfail Run: %v", err)
	}
	_, _ = work.Wait(ctx, taskWF.GetId())
	gotWF, _ := mgr.Get(ctx, runWF.GetId())
	diag := gotWF.GetDiagnostics()
	if diag == nil || diag.GetExitCode() != 9 || !strings.Contains(diag.GetStdout(), "warmup stdout detail") || !strings.Contains(diag.GetStderr(), "warmup fatal OOM") {
		t.Fatalf("expected warmup failure Diagnostics, got %+v", diag)
	}
	if strings.Contains(diag.GetStderr(), "sk-warmupsecret1234567890") {
		t.Fatalf("warmup failure Diagnostics leaked secret: %q", diag.GetStderr())
	}

	// #16: PLACEMENT_HOST clears targetDevices BEFORE affinity.Resolve so CPU_POLICY_GPU_LOCAL does not bind to GPUs.
	hostSlot, err := slotMgr.Create(ctx, &v1.CreateSlotRequest{
		Name:      "host-only-slot",
		RuntimeId: "llamacpp",
		InstallId: "inst-fast",
		Placement: v1.Placement_PLACEMENT_HOST,
		Affinity:  &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL},
	})
	if err != nil {
		t.Fatal(err)
	}
	hostSlot.Request = &v1.RunRequest{SourceId: "hf", Repo: "org/m", Group: "Q4_K_M"}
	_ = database.PutSlot(ctx, hostSlot)
	if err := slotMgr.Load(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, err = mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SlotId: hostSlot.GetId()},
	})
	if err == nil || !errors.Is(err, ErrBenchmark) {
		t.Fatalf("expected PLACEMENT_HOST + CPU_POLICY_GPU_LOCAL to reject with ErrBenchmark (no target GPUs), got %v", err)
	}
}

func seedTestModel(t *testing.T, dir string, desc *v1.Descriptor) (*store.Store, string) {
	t.Helper()
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(weights, []byte("gguf-weights-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId:    "hf",
		Repo:        "org/m",
		Revision:    "main",
		Commit:      "modelcommit123",
		Group:       "Q4_K_M",
		FormatId:    "gguf",
		Bytes:       20,
		Path:        dir,
		Descriptor_: desc,
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:deadbeefweights",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "model.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return blobs, weights
}
