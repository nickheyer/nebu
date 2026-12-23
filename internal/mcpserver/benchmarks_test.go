package mcpserver

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
)

func benchNode(t *testing.T) (func(context.Context, *Deps), *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "bench.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	fill := func(ctx context.Context, d *Deps) {
		work := tasks.New(ctx, d.Log, database, d.Events)
		d.Tasks = work
		d.Benchmarks = &bench.Manager{
			DB:      database,
			Tasks:   work,
			Events:  d.Events,
			Gateway: d.Gateway,
			Log:     d.Log,
		}
	}
	return fill, database
}

func TestBenchmarkMCPToolsCRUDCompareAndLean(t *testing.T) {
	fill, database := benchNode(t)
	cs := poolSession(t, fill)

	ctx := context.Background()
	bigProfile := `{"op_timings":` + strings.Repeat("1", leanProfile+300) + `}`
	baseTime := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	seed := []*v1.BenchmarkRun{
		{
			Id:          "bench-base",
			Name:        "baseline",
			Kind:        v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			SlotId:      "slot-a",
			InstanceId:  "inst-1",
			Repo:        "org/moe",
			Group:       "Q4_K_M",
			RuntimeId:   "llamacpp",
			InstallId:   "install-1",
			BuildCommit: "aaa111",
			Params:      map[string]string{"n_ubatch": "256"},
			Affinity:    &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0"},
			AffinityReport: &v1.AffinityReport{
				Achieved:           true,
				TargetNodes:        []uint32{0},
				TargetCacheDomains: []uint32{0},
				TargetCpus:         []uint32{0, 1, 2, 3},
			},
			Summary: &v1.BenchmarkSummary{
				PromptTokensPerSecond: 1000,
				DecodeTokensPerSecond: 50,
				MsPerToken:            20,
				TrialsTotal:           1,
				TrialsSucceeded:       1,
			},
			Trials: []*v1.BenchmarkTrial{
				{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 50, MsPerToken: 20},
			},
			ProfileCounters: []*v1.BenchmarkProfileCounter{
				{Name: "moe_cache_hits", Category: "runtime_timings", Value: 42, Unit: "count"},
			},
			RawProfileJson: bigProfile,
			Hardware: &v1.BenchmarkHardwareSummary{
				GpuSampled:       true,
				GpuVramPeakBytes: 12 << 30,
				GpuUtilAvgPct:    82.5,
			},
			Measurements: []*v1.Measurement{
				{Key: "device.used", Bytes: 12 << 30, Line: "raw log line"},
			},
			CreatedAt: timestamppb.New(baseTime),
		},
		{
			Id:          "bench-cand",
			Name:        "candidate",
			Kind:        v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			SlotId:      "slot-b",
			InstanceId:  "inst-2",
			Repo:        "org/moe",
			Group:       "Q8_0",
			RuntimeId:   "llamacpp",
			InstallId:   "install-2",
			BuildCommit: "bbb222",
			Params:      map[string]string{"n_ubatch": "512"},
			Affinity:    &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0-1"},
			Summary: &v1.BenchmarkSummary{
				PromptTokensPerSecond: 1500,
				DecodeTokensPerSecond: 75,
				MsPerToken:            13.333333,
				TrialsTotal:           1,
				TrialsSucceeded:       1,
			},
			Trials: []*v1.BenchmarkTrial{
				{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 75, MsPerToken: 13.333333},
			},
			Hardware: &v1.BenchmarkHardwareSummary{
				GpuSampled:       true,
				GpuVramPeakBytes: 14 << 30,
			},
			CreatedAt: timestamppb.New(baseTime.Add(time.Minute)),
		},
	}
	for _, run := range seed {
		if err := database.PutBenchmark(ctx, run); err != nil {
			t.Fatal(err)
		}
	}

	// List all, newest first.
	listed := call(t, cs, "list_benchmarks", map[string]any{}, "")["benchmarks"].([]any)
	if len(listed) != 2 || listed[0].(map[string]any)["id"] != "bench-cand" || listed[1].(map[string]any)["id"] != "bench-base" {
		t.Fatalf("list_benchmarks = %v", listed)
	}
	// Filter by slot_id, instance_id, repo, group, kind.
	filtered := call(t, cs, "list_benchmarks", map[string]any{"slot_id": "slot-a", "instance_id": "inst-1", "repo": "org/moe", "group": "Q4_K_M", "kind": "offline"}, "")["benchmarks"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["id"] != "bench-base" {
		t.Fatalf("filtered list_benchmarks = %v", filtered)
	}
	call(t, cs, "list_benchmarks", map[string]any{"kind": "sideways"}, "online or offline")

	// Lean get_benchmark trims raw_profile_json and non-failed measurement lines while keeping counters, trials, hardware, and affinity_report.
	leanGot := call(t, cs, "get_benchmark", map[string]any{"id": "bench-base"}, "")["benchmark"].(map[string]any)
	rawLean := leanGot["raw_profile_json"].(string)
	if !strings.Contains(rawLean, "more characters") || len(rawLean) >= len(bigProfile) {
		t.Fatalf("expected clipped raw_profile_json in lean mode, got len=%d: %q", len(rawLean), rawLean)
	}
	if len(leanGot["profile_counters"].([]any)) != 1 || len(leanGot["trials"].([]any)) != 1 {
		t.Fatalf("structured fields dropped in lean mode: %v", leanGot)
	}
	if affRep := leanGot["affinity_report"].(map[string]any); len(affRep["target_cache_domains"].([]any)) != 1 {
		t.Fatalf("affinity_report target_cache_domains missing: %v", affRep)
	}
	if hw := leanGot["hardware"].(map[string]any); hw["gpu_sampled"] != true {
		t.Fatalf("hardware summary missing: %v", hw)
	}
	if ms := leanGot["measurements"].([]any)[0].(map[string]any); ms["line"] != nil {
		t.Fatalf("expected non-failed measurement line cleared in lean mode: %v", ms)
	}

	// Full get_benchmark keeps untruncated raw_profile_json.
	fullGot := call(t, cs, "get_benchmark", map[string]any{"id": "bench-base", "full": true}, "")["benchmark"].(map[string]any)
	if fullGot["raw_profile_json"] != bigProfile {
		t.Fatalf("full raw_profile_json mismatch: got len=%d want %d", len(fullGot["raw_profile_json"].(string)), len(bigProfile))
	}

	// Compare baseline vs candidate.
	cmp := call(t, cs, "compare_benchmarks", map[string]any{"baseline_id": "bench-base", "candidate_id": "bench-cand"}, "")["comparison"].(map[string]any)
	if cmp["decode_speedup"].(float64) < 1.49 || cmp["install_changed"] != true || cmp["affinity_changed"] != true {
		t.Fatalf("unexpected comparison: %v", cmp)
	}
	if diffs := cmp["param_diffs"].([]any); len(diffs) != 1 || diffs[0].(map[string]any)["key"] != "n_ubatch" {
		t.Fatalf("param_diffs = %v", diffs)
	}
	if trials := cmp["trials"].([]any); len(trials) != 1 || trials[0].(map[string]any)["name"] != "tg128" {
		t.Fatalf("trial diffs = %v", trials)
	}

	// Delete removes finished benchmark and subsequent get fails.
	deleted := call(t, cs, "delete_benchmark", map[string]any{"id": "bench-base"}, "")["benchmark"].(map[string]any)
	if deleted["id"] != "bench-base" {
		t.Fatalf("delete_benchmark = %v", deleted)
	}
	call(t, cs, "get_benchmark", map[string]any{"id": "bench-base"}, "unknown benchmark")
}

func TestRunBenchmarkMCPOnlineAndOfflineValidation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"bench-model"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":8},\"timings\":{\"prompt_n\":32,\"prompt_per_second\":800.0,\"predicted_n\":8,\"predicted_per_second\":40.0}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(upstream.Close)

	addr := strings.TrimPrefix(upstream.URL, "http://")
	_, portStr, _ := strings.Cut(addr, ":")
	port, _ := strconv.Atoi(portStr)

	fill, _ := benchNode(t)
	cs := poolSession(t, fill)

	// Validation: neither online nor offline is rejected.
	call(t, cs, "run_benchmark", map[string]any{"name": "empty"}, "online or offline")
	// Validation: invalid affinity cache_domains is rejected.
	call(t, cs, "run_benchmark", map[string]any{
		"offline": map[string]any{
			"repo":     "org/m",
			"affinity": map[string]any{"cache_domains": "not-a-list"},
		},
	}, "cache_domains")

	// Set up a route backed by upstream and run an online benchmark end to end.
	call(t, cs, "put_pool", map[string]any{
		"id":               "bench-pool",
		"model":            "bench-model",
		"target_ports":     []int{port},
		"failure_mode":     "fail-open",
		"static_endpoints": []map[string]any{{"address": addr}},
	}, "")
	call(t, cs, "put_route", map[string]any{
		"name":  "bench-route",
		"rules": []map[string]any{{"targets": []map[string]any{{"pool_id": "bench-pool", "weight": 1}}}},
	}, "")

	started := call(t, cs, "run_benchmark", map[string]any{
		"name": "online-mcp-test",
		"tags": []string{"smoke"},
		"online": map[string]any{
			"target": "bench-route",
			"cases": []map[string]any{
				{"name": "short", "prompt": "Say ok.", "max_tokens": 8, "repeats": 1, "warmup": 0},
			},
		},
	}, "")
	runID := started["benchmark"].(map[string]any)["id"].(string)
	taskID := started["task"].(map[string]any)["id"].(string)
	if runID == "" || taskID == "" {
		t.Fatalf("run_benchmark missing id or task: %v", started)
	}

	deadline := time.Now().Add(15 * time.Second)
	var final map[string]any
	for {
		final = call(t, cs, "get_benchmark", map[string]any{"id": runID}, "")["benchmark"].(map[string]any)
		if final["state"] != "BENCHMARK_STATE_RUNNING" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("online benchmark never completed: %v", final)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if final["state"] != "BENCHMARK_STATE_SUCCEEDED" {
		t.Fatalf("online benchmark state = %v, error = %v", final["state"], final["error"])
	}
	summary := final["summary"].(map[string]any)
	if summary["trials_succeeded"] != float64(1) || summary["decode_tokens_per_second"].(float64) <= 0 {
		t.Fatalf("unexpected online benchmark summary: %v", summary)
	}
}

func TestRunBenchmarkMCPOfflineRequestMapping(t *testing.T) {
	dir := t.TempDir()
	benchScript := filepath.Join(dir, "llama-bench")
	script := `#!/bin/sh
echo '[{"build_commit":"abc123","n_batch":2048,"n_ubatch":512,"n_threads":8,"n_gpu_layers":99,"n_cpu_moe":4,"moe_cache_mib":1024,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":0,"n_gen":64,"n_depth":0,"avg_ns":1000000000,"avg_ts":64.0,"stddev_ts":0.5}]'
`
	if err := os.WriteFile(benchScript, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "model.gguf")
	if err := os.WriteFile(weights, ggufFixture(), 0o644); err != nil {
		t.Fatal(err)
	}

	fill, database := benchNode(t)
	cs := poolSession(t, fill, func(ctx context.Context, d *Deps) {
		blobs, err := store.Open(filepath.Join(dir, "store"))
		if err != nil {
			t.Fatal(err)
		}
		if err := blobs.WriteManifest(&v1.StoredModel{
			SourceId: "hf",
			Repo:     "org/moe",
			Group:    "Q4_K_M",
			FormatId: "gguf",
			Path:     dir,
			Artifacts: []*v1.StoredArtifact{{
				Digest:   "sha256:abc",
				Path:     weights,
				Artifact: &v1.Artifact{Path: "model.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		instID := "inst-llama-1"
		if err := database.PutInstall(ctx, &v1.Install{
			Id:        instID,
			RuntimeId: "llamacpp",
			Kind:      v1.InstallKind_INSTALL_KIND_ADOPTED,
			Path:      filepath.Join(dir, "llama-server"),
			Dir:       dir,
			Version:   "b5000",
			Facts: map[string]string{
				runtimes.FactBench: benchScript,
			},
			CreatedAt: timestamppb.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		rts, err := runtimes.New(runtimes.All())
		if err != nil {
			t.Fatal(err)
		}
		d.Installs = &installs.Manager{DB: database, Runtimes: rts, Log: d.Log}
		d.Store = blobs
		d.Benchmarks.Installs = d.Installs
		d.Benchmarks.Store = blobs
	})

	started := call(t, cs, "run_benchmark", map[string]any{
		"name": "offline-sweep-mcp",
		"offline": map[string]any{
			"source_id":      "hf",
			"repo":           "org/moe",
			"group":          "Q4_K_M",
			"install_id":     "inst-llama-1",
			"allow_busy":     true,
			"gen_tokens":     []int{64},
			"ubatches":       []int{512},
			"batches":        []int{2048},
			"threads":        []int{8},
			"cpu_moe_layers": []int{4},
			"gpu_layers":     []int{99},
			"moe_cache_mib":  []int{1024},
			"repetitions":    1,
			"flash_attn":     true,
			"cache_type_k":   "q8_0",
			"cache_type_v":   "q8_0",
			"affinity": map[string]any{
				"cpu_policy":          "all",
				"physical_cores_only": true,
				"cache_domains":       "0",
			},
		},
	}, "")
	runID := started["benchmark"].(map[string]any)["id"].(string)
	deadline := time.Now().Add(15 * time.Second)
	var final map[string]any
	for {
		final = call(t, cs, "get_benchmark", map[string]any{"id": runID}, "")["benchmark"].(map[string]any)
		if final["state"] != "BENCHMARK_STATE_RUNNING" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("offline benchmark never completed: %v", final)
		}
		time.Sleep(15 * time.Millisecond)
	}
	if final["state"] != "BENCHMARK_STATE_SUCCEEDED" {
		t.Fatalf("offline benchmark state = %v error = %v", final["state"], final["error"])
	}
	aff := final["affinity"].(map[string]any)
	if aff["cache_domains"] != "0" || aff["physical_cores_only"] != true {
		t.Fatalf("affinity not preserved: %v", aff)
	}
	if trials := final["trials"].([]any); len(trials) != 1 || trials[0].(map[string]any)["decode_tokens_per_second"] != float64(64) {
		t.Fatalf("unexpected offline trials: %v", trials)
	}
}

func TestLeanPreservesNewCapabilityAndPerfFields(t *testing.T) {
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	n := &nebu{d: Deps{Runtimes: rts}}

	// MemoryPlan.ComputeBytes stays visible.
	fit := n.lean(&v1.FitRow{
		RuntimeId: "llamacpp",
		Plan: &v1.MemoryPlan{
			Verdict:       v1.FitVerdict_FIT_VERDICT_FITS,
			OverheadBytes: 4 << 30,
			ComputeBytes:  3 << 30,
		},
	}).(*v1.FitRow)
	if fit.GetPlan().GetComputeBytes() != 3<<30 {
		t.Fatalf("ComputeBytes dropped in lean mode: %+v", fit.GetPlan())
	}

	// HostProfile keeps NumaNode.CacheDomains and Device PCIe facts while stripping cpu flags and probes.
	prof := n.lean(&v1.HostProfile{
		Devices: []*v1.Device{{
			Id: "gpu0",
			Facts: map[string]string{
				"flags":          "avx2 avx512",
				"pcie_gen":       "4",
				"pcie_width":     "16",
				"pcie_max_gen":   "5",
				"pcie_max_width": "16",
			},
		}},
		Numa: &v1.NumaTopology{
			Nodes: []*v1.NumaNode{{
				Id: 0,
				CacheDomains: []*v1.CacheDomain{{
					Id:        0,
					SizeBytes: 32 << 20,
					Cpus:      []uint32{0, 1, 2, 3},
				}},
			}},
		},
		Probes: []*v1.ProbeResult{{ProbeId: "nvidia"}},
	}).(*v1.HostProfile)
	if len(prof.GetProbes()) != 0 {
		t.Fatalf("expected probes cleared in lean mode")
	}
	df := prof.GetDevices()[0].GetFacts()
	if _, hasFlags := df["flags"]; hasFlags {
		t.Fatalf("expected device flags stripped in lean mode")
	}
	if df["pcie_gen"] != "4" || df["pcie_width"] != "16" || df["pcie_max_gen"] != "5" || df["pcie_max_width"] != "16" {
		t.Fatalf("PCIe facts missing in lean mode: %v", df)
	}
	if doms := prof.GetNuma().GetNodes()[0].GetCacheDomains(); len(doms) != 1 || doms[0].GetSizeBytes() != 32<<20 {
		t.Fatalf("CacheDomains missing in lean mode: %v", doms)
	}

	// Install keeps bench, bench_load_mode, spec_types, features, moe_cache facts while stripping bulky bench_capabilities JSON in lean mode.
	inst := n.lean(&v1.Install{
		Id: "in1",
		Facts: map[string]string{
			runtimes.FactBench:         "/opt/llama-bench",
			runtimes.FactBenchLoadMode: "--load-mode:auto,none,mmap,dio",
			runtimes.FactBenchCaps:     `{"flags":[{"canonical":"--load-mode"}]}`,
			runtimes.FactSpecTypes:     "none,draft-mtp",
			runtimes.FactFeatures:      "CUDA,AVX2",
			"moe_cache":                "--moe-cache-mib",
		},
	}).(*v1.Install)
	if f := inst.GetFacts(); f[runtimes.FactBench] != "/opt/llama-bench" || f[runtimes.FactBenchLoadMode] != "--load-mode:auto,none,mmap,dio" || f[runtimes.FactBenchCaps] != "" || f[runtimes.FactSpecTypes] != "none,draft-mtp" || f[runtimes.FactFeatures] != "CUDA,AVX2" || f["moe_cache"] != "--moe-cache-mib" {
		t.Fatalf("install capability facts wrong in lean mode: %v", f)
	}

	// Trace keeps runtime timing fields.
	tr := n.lean(&v1.Trace{
		Id:                     "tr1",
		PromptEvalMs:           80,
		PredictMs:              2000,
		PromptTokensPerSecond:  2500,
		PredictTokensPerSecond: 50,
		PromptEvalTokens:       200,
		PredictTokens:          100,
	}).(*v1.Trace)
	if tr.GetPromptEvalMs() != 80 || tr.GetPredictMs() != 2000 || tr.GetPromptTokensPerSecond() != 2500 || tr.GetPredictTokensPerSecond() != 50 || tr.GetPromptEvalTokens() != 200 || tr.GetPredictTokens() != 100 {
		t.Fatalf("trace runtime timings missing in lean mode: %+v", tr)
	}
}

type richHostProbe struct{}

func (richHostProbe) ID() string               { return "rich" }
func (richHostProbe) Description() string      { return "rich host fixture" }
func (richHostProbe) Runs(string, string) bool { return true }
func (richHostProbe) Run(context.Context) host.Result {
	cpus := make([]uint32, 64)
	for i := range cpus {
		cpus[i] = uint32(i)
	}
	return host.Result{
		Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Devices: []*v1.Device{{
			Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090",
			MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 30 << 30,
			Facts: map[string]string{"pcie_gen": "1", "pcie_max_gen": "5", "pstate": "P8", "flags": "long-flag-list"},
		}},
		Pools: []*v1.MemoryPool{{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 32 << 30, FreeBytes: 30 << 30}},
		Numa: &v1.NumaTopology{
			AllowedNodes: []uint32{0},
			AllowedCpus:  cpus,
			Nodes: []*v1.NumaNode{{
				Id: 0, Cpus: cpus, PhysicalCpus: cpus[:32],
				CacheDomains: []*v1.CacheDomain{{Id: 0, SizeBytes: 32 << 20, Cpus: cpus[:16], PhysicalCpus: cpus[:8]}},
			}},
		},
		Memory: &v1.MemorySubsystem{
			PopulatedDimms: 8, TotalSlots: 8, MemoryType: "DDR5", ConfiguredSpeedMts: 4800,
			Dimms: []*v1.DimmInfo{{Locator: "DIMM_A1", SizeBytes: 32 << 30}},
		},
		Telemetry: &v1.TelemetryCapabilities{PerfAvailable: true, PerfBackend: "perf_event_open"},
	}
}

func TestWave4MCPCompactHostCompareAndTelemetry(t *testing.T) {
	fill, database := benchNode(t)
	cs := poolSession(t, fill, func(_ context.Context, d *Deps) {
		d.Host = host.New([]host.Probe{richHostProbe{}}, nil, time.Minute)
	})

	// 1. Default lean host_profile compresses CPU arrays, strips DIMMs and probes, keeps ranges/counts.
	leanHost := call(t, cs, "host_profile", map[string]any{}, "")["profile"].(map[string]any)
	if leanHost["probes"] != nil {
		t.Fatalf("lean host_profile should omit probes: %v", leanHost["probes"])
	}
	numaLean := leanHost["numa"].(map[string]any)
	if numaLean["allowed_cpus"] != nil || numaLean["allowed_cpus_range"] != "0-63" {
		t.Fatalf("lean host_profile numa not compressed: %v", numaLean)
	}
	memLean := leanHost["memory"].(map[string]any)
	if memLean["dimms"] != nil || memLean["populated_dimms"] != float64(8) {
		t.Fatalf("lean host_profile memory not compacted: %v", memLean)
	}

	// 2. host_profile fields selection (including explicit "probes" with full=false) & full=true.
	onlyTel := call(t, cs, "host_profile", map[string]any{"fields": []string{"telemetry"}}, "")["profile"].(map[string]any)
	if onlyTel["telemetry"] == nil || onlyTel["numa"] != nil || onlyTel["devices"] != nil {
		t.Fatalf("host_profile fields=[telemetry] unexpected: %v", onlyTel)
	}
	onlyProbes := call(t, cs, "host_profile", map[string]any{"fields": []string{"probes"}}, "")["profile"].(map[string]any)
	if probes, ok := onlyProbes["probes"].([]any); !ok || len(probes) != 1 || onlyProbes["numa"] != nil {
		t.Fatalf("host_profile fields=[probes] should preserve probes even with full=false: %v", onlyProbes)
	}
	fullHost := call(t, cs, "host_profile", map[string]any{"full": true}, "")["profile"].(map[string]any)
	if len(fullHost["memory"].(map[string]any)["dimms"].([]any)) != 1 || len(fullHost["numa"].(map[string]any)["allowed_cpus"].([]any)) != 64 {
		t.Fatalf("full host_profile missing unabridged arrays: %v", fullHost)
	}

	// 3. Seed two benchmarks + telemetry timeseries.
	ctx := context.Background()
	for _, run := range []*v1.BenchmarkRun{
		{
			Id: "cmp-a", Name: "a", State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			Params:   map[string]string{"n_ubatch": "256"},
			Summary:  &v1.BenchmarkSummary{DecodeTokensPerSecond: 50},
			Trials:   []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 50}},
			Hardware: &v1.BenchmarkHardwareSummary{PhaseSpans: []*v1.BenchmarkPhaseSpan{{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, StartOffsetMs: 0, EndOffsetMs: 5000}}},
		},
		{
			Id: "cmp-b", Name: "b", State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			Params:  map[string]string{"n_ubatch": "512"},
			Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 100},
			Trials:  []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 100}},
		},
	} {
		if err := database.PutBenchmark(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	var samples []*v1.BenchmarkTelemetrySample
	for i := range 250 {
		samples = append(samples, &v1.BenchmarkTelemetrySample{
			TimestampMs: int64(1000 + i*100),
			OffsetMs:    uint64(i * 100),
			Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
			Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: 80, PowerWatts: 350}},
		})
	}
	if err := database.PutBenchmarkTelemetry(ctx, "cmp-a", samples); err != nil {
		t.Fatal(err)
	}

	// Default compare_benchmarks compacts baseline/candidate (drops duplicated trials & params).
	leanCmp := call(t, cs, "compare_benchmarks", map[string]any{"baseline_id": "cmp-a", "candidate_id": "cmp-b"}, "")["comparison"].(map[string]any)
	if leanCmp["baseline"].(map[string]any)["trials"] != nil || leanCmp["baseline"].(map[string]any)["params"] != nil {
		t.Fatalf("lean compare_benchmarks should compact baseline: %v", leanCmp["baseline"])
	}
	if len(leanCmp["trials"].([]any)) != 1 || len(leanCmp["param_diffs"].([]any)) != 1 {
		t.Fatalf("lean compare_benchmarks lost diffs: %v", leanCmp)
	}
	// compare_benchmarks fields selection & full=true.
	selCmp := call(t, cs, "compare_benchmarks", map[string]any{"baseline_id": "cmp-a", "candidate_id": "cmp-b", "fields": []string{"summary"}}, "")["comparison"].(map[string]any)
	if selCmp["decode_speedup"] != float64(2) || selCmp["baseline"] != nil || selCmp["param_diffs"] != nil {
		t.Fatalf("compare_benchmarks fields=[summary] unexpected: %v", selCmp)
	}
	fullCmp := call(t, cs, "compare_benchmarks", map[string]any{"baseline_id": "cmp-a", "candidate_id": "cmp-b", "full": true}, "")["comparison"].(map[string]any)
	if len(fullCmp["baseline"].(map[string]any)["trials"].([]any)) != 1 {
		t.Fatalf("full compare_benchmarks missing full baseline trials: %v", fullCmp["baseline"])
	}

	// get_benchmark_telemetry defaults to 200 downsampled points, full=true returns all 250.
	leanTel := call(t, cs, "get_benchmark_telemetry", map[string]any{"id": "cmp-a", "phase": "decode"}, "")
	if leanTel["total_samples"] != float64(250) || len(leanTel["samples"].([]any)) != 200 || leanTel["downsampled"] != true {
		t.Fatalf("lean get_benchmark_telemetry unexpected: total=%v len=%d ds=%v", leanTel["total_samples"], len(leanTel["samples"].([]any)), leanTel["downsampled"])
	}
	fullTel := call(t, cs, "get_benchmark_telemetry", map[string]any{"id": "cmp-a", "full": true}, "")
	if len(fullTel["samples"].([]any)) != 250 || fullTel["downsampled"] != nil {
		t.Fatalf("full get_benchmark_telemetry unexpected: len=%d ds=%v", len(fullTel["samples"].([]any)), fullTel["downsampled"])
	}
}

func TestWave5BenchmarkMCPFieldsAndLeanClipping(t *testing.T) {
	fill, database := benchNode(t)
	cs := poolSession(t, fill)
	ctx := context.Background()

	// Verify runBenchmarkIn wires all Wave 5 OfflineSweepSpec fields cleanly.
	inheritFalse := false
	in := runBenchmarkIn{
		Name: "wave5-spec",
		Offline: &offlineSweepIn{
			SlotID:            "slot-1",
			InheritSlot:       &inheritFalse,
			LoadModes:         []string{"none", "mmap"},
			FlashAttnMode:     "off",
			KVOffload:         "on",
			OpOffload:         "off",
			Repack:            "off",
			WarmupRepetitions: 2,
			WarmupDurationMs:  5000,
		},
	}
	req, err := in.request()
	if err != nil {
		t.Fatalf("in.request: %v", err)
	}
	off := req.GetOffline()
	if off.InheritSlot == nil || off.GetInheritSlot() != false {
		t.Fatalf("inherit_slot = %v, want false", off.InheritSlot)
	}
	if len(off.GetLoadModes()) != 2 || off.GetFlashAttnMode() != "off" || off.GetKvOffload() != "on" ||
		off.GetOpOffload() != "off" || off.GetRepack() != "off" || off.GetWarmupRepetitions() != 2 || off.GetWarmupDurationMs() != 5000 {
		t.Fatalf("unexpected offline spec: %+v", off)
	}

	// Seed a Wave 5 benchmark with >20 samples and >2 KiB failure diagnostics.
	manySamples := make([]float64, 25)
	manyNs := make([]int64, 25)
	for i := range 25 {
		manySamples[i] = 50.0 + float64(i)
		manyNs[i] = int64(2_000_000_000 + i*1000)
	}
	bigStdout := "HEAD_MARKER_" + strings.Repeat("A", leanBenchDiagOutput+500) + "_STDOUT_TAIL"
	bigStderr := "EARLY_LOG_" + strings.Repeat("E", leanBenchDiagOutput+500) + "_FATAL_CUDA_OOM"

	if err := database.PutBenchmark(ctx, &v1.BenchmarkRun{
		Id:                        "bench-w5",
		Name:                      "wave5-run",
		Kind:                      v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:                     v1.BenchmarkState_BENCHMARK_STATE_FAILED,
		EffectiveWarmupStrategy:   "discard_initial_samples",
		WarmupRepetitionsExcluded: 2,
		Warnings:                  []string{"offline sweep max context capacity is below production slot"},
		Parity: &v1.BenchmarkParityReport{
			SlotInherited: true,
			SlotName:      "prod-slot",
			Inherited:     []*v1.BenchmarkParitySetting{{Name: "load_mode", Value: "none", Source: "slot", BenchFlag: "--load-mode"}},
		},
		Provenance: &v1.BenchmarkProvenance{
			ExecutablePath:   "/opt/llama-bench",
			ExecutableSha256: "abc123",
			SlotName:         "prod-slot",
		},
		Progress: &v1.BenchmarkProgress{
			CompletedPoints: 1,
			TotalPoints:     2,
			CurrentPoint:    "tg128",
		},
		Diagnostics: &v1.BenchmarkFailureDiagnostics{
			ExitCode: 2,
			Command:  []string{"/opt/llama-bench", "-m", "/m.gguf"},
			Stdout:   bigStdout,
			Stderr:   bigStderr,
		},
		Trials: []*v1.BenchmarkTrial{{
			Name:                  "tg128",
			CompletionTokens:      128,
			ContextCapacity:       4224,
			EffectiveKvBytes:      528 << 20,
			DecodeTokensPerSecond: 62.0,
			SamplesTps:            manySamples,
			SamplesNs:             manyNs,
			DecodeStats:           &v1.BenchmarkSampleStats{Count: 25, Mean: 62, Median: 62, Min: 50, Max: 74, Stddev: 7.36, Cv: 0.118},
		}},
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Lean get_benchmark clips diagnostics stdout/stderr to 2 KiB and samples to 20,
	// while keeping DecodeStats, ContextCapacity, EffectiveKvBytes, Progress, Parity, Warnings, and Provenance.
	leanRun := call(t, cs, "get_benchmark", map[string]any{"id": "bench-w5"}, "")["benchmark"].(map[string]any)
	diagLean := leanRun["diagnostics"].(map[string]any)
	leanOut := diagLean["stdout"].(string)
	leanErr := diagLean["stderr"].(string)
	if !strings.HasPrefix(leanOut, "HEAD_MARKER_") || !strings.Contains(leanOut, "more characters") {
		t.Fatalf("expected head-clipped diagnostics stdout in lean mode: %q", leanOut)
	}
	if !strings.Contains(leanErr, "earlier characters") || !strings.HasSuffix(leanErr, "_FATAL_CUDA_OOM") || strings.Contains(leanErr, "EARLY_LOG_") {
		t.Fatalf("expected tail-clipped diagnostics stderr preserving trailing error in lean mode: %q", leanErr)
	}
	trialLean := leanRun["trials"].([]any)[0].(map[string]any)
	if len(trialLean["samples_tps"].([]any)) != leanBenchSamples || len(trialLean["samples_ns"].([]any)) != leanBenchSamples {
		t.Fatalf("expected samples clipped to %d in lean mode, got tps=%d ns=%d", leanBenchSamples, len(trialLean["samples_tps"].([]any)), len(trialLean["samples_ns"].([]any)))
	}
	if trialLean["decode_stats"] == nil || trialLean["context_capacity"] != float64(4224) || trialLean["effective_kv_bytes"] == nil {
		t.Fatalf("expected decode_stats, context_capacity, effective_kv_bytes preserved in lean mode: %v", trialLean)
	}
	if leanRun["parity"] == nil || leanRun["provenance"] == nil || leanRun["progress"] == nil || len(leanRun["warnings"].([]any)) != 1 {
		t.Fatalf("expected parity, provenance, progress, warnings preserved in lean mode: %v", leanRun)
	}

	// full=true returns unclipped diagnostics and all 25 samples.
	fullRun := call(t, cs, "get_benchmark", map[string]any{"id": "bench-w5", "full": true}, "")["benchmark"].(map[string]any)
	if fullRun["diagnostics"].(map[string]any)["stdout"] != bigStdout {
		t.Fatal("full mode should return unclipped diagnostics stdout")
	}
	if len(fullRun["trials"].([]any)[0].(map[string]any)["samples_tps"].([]any)) != 25 {
		t.Fatal("full mode should return all 25 repetition samples")
	}
}

func TestMCPWave6PreviewCompareRankExportTools(t *testing.T) {
	fill, database := benchNode(t)
	cs := poolSession(t, fill)
	ctx := context.Background()

	const secretTok = "hf_MCPWave6SecretToken123456"
	if err := database.PutBenchmark(ctx, &v1.BenchmarkRun{
		Id:     "mcp-w6-a",
		Name:   "sweep-a",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:  v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params: map[string]string{"n_ubatch": "256,512", "env.HF_TOKEN": secretTok},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128/n_ubatch=256",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				DecodeTokensPerSecond: 90,
				SamplesTps:            []float64{89.5, 90.0, 90.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 90, Median: 90, Min: 89.5, Max: 90.5, Stddev: 0.5, Cv: 0.0055},
				PointParams:           map[string]string{"n_ubatch": "256"},
			},
			{
				Name:                  "tg128/n_ubatch=512",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				DecodeTokensPerSecond: 110,
				SamplesTps:            []float64{109.5, 110.0, 110.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 110, Median: 110, Min: 109.5, Max: 110.5, Stddev: 0.5, Cv: 0.0045},
				PointParams:           map[string]string{"n_ubatch": "512"},
			},
		},
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutBenchmark(ctx, &v1.BenchmarkRun{
		Id:     "mcp-w6-b",
		Name:   "single-b",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:  v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params: map[string]string{"n_ubatch": "512"},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				DecodeTokensPerSecond: 132,
				SamplesTps:            []float64{131.5, 132.0, 132.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 132, Median: 132, Min: 131.5, Max: 132.5, Stddev: 0.5, Cv: 0.0038},
			},
		},
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. preview_benchmark (online route preview).
	call(t, cs, "put_pool", map[string]any{
		"id":               "w6-pool",
		"model":            "w6-model",
		"target_ports":     []int{18080},
		"failure_mode":     "fail-open",
		"static_endpoints": []map[string]any{{"address": "127.0.0.1:18080"}},
	}, "")
	call(t, cs, "put_route", map[string]any{
		"name":  "any-route",
		"rules": []map[string]any{{"targets": []map[string]any{{"pool_id": "w6-pool", "weight": 1}}}},
	}, "")
	prev := call(t, cs, "preview_benchmark", map[string]any{
		"online": map[string]any{
			"target":   "any-route",
			"uncached": true,
			"cases":    []any{map[string]any{"name": "c1", "prompt": "hi", "repeats": 2}},
		},
	}, "")
	if prev["total_points"] != float64(1) || prev["total_repetitions"] != float64(2) {
		t.Fatalf("preview_benchmark = %v", prev)
	}

	// 2. compare_benchmarks with baseline_filter matches ubatch=512 cleanly (132/110 = 1.2x).
	cmp := call(t, cs, "compare_benchmarks", map[string]any{
		"baseline_id":     "mcp-w6-a",
		"candidate_id":    "mcp-w6-b",
		"baseline_filter": map[string]any{"ubatch": "512"},
	}, "")["comparison"].(map[string]any)
	if cmp["comparable"] != true || cmp["matched_trial_count"] != float64(1) {
		t.Fatalf("compare_benchmarks = %v", cmp)
	}

	// 3. rank_benchmarks across both runs.
	ranked := call(t, cs, "rank_benchmarks", map[string]any{
		"benchmark_ids":      []any{"mcp-w6-a", "mcp-w6-b"},
		"objective":          "decode_tps",
		"min_decode_tps":     100,
		"exclude_unreliable": true,
		"include_rejected":   true,
	}, "")
	if ranked["total_evaluated"] != float64(3) || len(ranked["ranked"].([]any)) != 2 || len(ranked["rejected"].([]any)) != 1 {
		t.Fatalf("rank_benchmarks = %v", ranked)
	}

	// 4. export_benchmark JSON defaults to omitting telemetry in MCP and returns redacted JSON directly.
	var bigTel []*v1.BenchmarkTelemetrySample
	for i := range 350 {
		bigTel = append(bigTel, &v1.BenchmarkTelemetrySample{
			TimestampMs: int64(1700000000000 + i*100),
			OffsetMs:    uint64(i * 100),
			Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
			TrialName:   "tg128/n_ubatch=512",
			Gpus: []*v1.GpuTelemetrySample{{
				DeviceId:      "GPU-00000000-0000-0000-0000-000000000000",
				GpuUtilPct:    95.5,
				VramUsedBytes: 12 << 30,
				PowerWatts:    300.0,
			}},
			Cpu: &v1.CpuTelemetrySample{UtilPct: 45.2, FreqMhz: 4200, RssBytes: 2 << 30, LocalMemoryRatio: 0.99},
		})
	}
	if err := database.PutBenchmarkTelemetry(ctx, "mcp-w6-a", bigTel); err != nil {
		t.Fatal(err)
	}

	expJSON := call(t, cs, "export_benchmark", map[string]any{
		"id":              "mcp-w6-a",
		"compare_with_id": "mcp-w6-b",
		"format":          "json",
	}, "")
	if expJSON["schema_version"] != "nebu.benchmark.bundle/v1" || expJSON["comparison"] == nil {
		t.Fatalf("export_benchmark json = %v", expJSON)
	}
	if expJSON["telemetry"] != nil {
		t.Fatalf("expected MCP export_benchmark to omit telemetry by default, got %v", expJSON["telemetry"])
	}
	if strings.Contains(fmt.Sprint(expJSON), secretTok) {
		t.Fatalf("export_benchmark json leaked secret")
	}

	// Explicit include_telemetry=true with oversized payload (>64 KiB) returns compact metadata unless full=true.
	expCapped := call(t, cs, "export_benchmark", map[string]any{
		"id":                "mcp-w6-a",
		"format":            "json",
		"include_telemetry": true,
	}, "")
	if expCapped["truncated"] != true || expCapped["sha256"] == "" || expCapped["telemetry_sample_count"] != float64(350) {
		t.Fatalf("expected capped metadata for >64 KiB export_benchmark, got %v", expCapped)
	}

	// Passing full=true returns complete inline JSON including telemetry.
	expFull := call(t, cs, "export_benchmark", map[string]any{
		"id":     "mcp-w6-a",
		"format": "json",
		"full":   true,
	}, "")
	if expFull["schema_version"] != "nebu.benchmark.bundle/v1" || expFull["telemetry"] == nil {
		t.Fatalf("expected full inline JSON with telemetry when full=true, got keys=%v", expFull)
	}

	// 5. export_benchmark ZIP lean omits base64 blob; full=true includes data_base64.
	zipLean := call(t, cs, "export_benchmark", map[string]any{
		"id":     "mcp-w6-a",
		"format": "zip",
	}, "")
	if zipLean["sha256"] == "" || zipLean["data_base64"] != nil {
		t.Fatalf("export_benchmark zip lean unexpected: %v", zipLean)
	}
	zipFull := call(t, cs, "export_benchmark", map[string]any{
		"id":     "mcp-w6-a",
		"format": "zip",
		"full":   true,
	}, "")
	if zipFull["data_base64"] == nil || zipFull["data_base64"] == "" {
		t.Fatalf("export_benchmark zip full missing data_base64: %v", zipFull)
	}
}

func TestRunBenchmarkMCPOnlineQualificationFlags(t *testing.T) {
	in := runBenchmarkIn{
		Name: "qualify-test",
		Online: &onlineBenchmarkIn{
			Target:         "slot-a",
			Direct:         true,
			Uncached:       true,
			DrainFirst:     true,
			VerifyParity:   true,
			AbbaInterleave: true,
			PromoteWinner:  true,
			Candidates: []onlineCandidateIn{
				{Name: "base", Params: map[string]string{"load_mode": "none"}},
				{Name: "chonk", Params: map[string]string{"load_mode": "none", "nemochonk_gdp3": "compact"}},
			},
		},
	}
	online, offline, _, err := in.buildSpecs()
	if err != nil {
		t.Fatalf("buildSpecs: %v", err)
	}
	if offline != nil || online == nil {
		t.Fatalf("unexpected specs: online=%v offline=%v", online, offline)
	}
	if !online.GetVerifyParity() || !online.GetAbbaInterleave() || !online.GetPromoteWinner() {
		t.Fatalf("qualification flags not mapped: verify_parity=%v abba_interleave=%v promote_winner=%v",
			online.GetVerifyParity(), online.GetAbbaInterleave(), online.GetPromoteWinner())
	}
}
