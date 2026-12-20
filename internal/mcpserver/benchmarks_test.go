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

	"github.com/nickheyer/nebu/internal/bench"
	"github.com/nickheyer/nebu/internal/db"
	"github.com/nickheyer/nebu/internal/installs"
	"github.com/nickheyer/nebu/internal/tasks"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/store"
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

	// Install keeps bench, spec_types, features, moe_cache facts.
	inst := n.lean(&v1.Install{
		Id: "in1",
		Facts: map[string]string{
			runtimes.FactBench:     "/opt/llama-bench",
			runtimes.FactSpecTypes: "none,draft-mtp",
			runtimes.FactFeatures:  "CUDA,AVX2",
			"moe_cache":            "--moe-cache-mib",
		},
	}).(*v1.Install)
	if f := inst.GetFacts(); f[runtimes.FactBench] != "/opt/llama-bench" || f[runtimes.FactSpecTypes] != "none,draft-mtp" || f[runtimes.FactFeatures] != "CUDA,AVX2" || f["moe_cache"] != "--moe-cache-mib" {
		t.Fatalf("install capability facts missing in lean mode: %v", f)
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
