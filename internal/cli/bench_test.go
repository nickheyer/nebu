package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"github.com/nickheyer/nebu/pkg/runtimes"
)

type fakeBenchService struct {
	nebuv1connect.UnimplementedBenchmarkServiceHandler
	nebuv1connect.UnimplementedTaskServiceHandler
	nebuv1connect.UnimplementedHostServiceHandler
	nebuv1connect.UnimplementedSettingsServiceHandler
	nebuv1connect.UnimplementedRuntimeServiceHandler
	nebuv1connect.UnimplementedEstimateServiceHandler

	mu       sync.Mutex
	runReqs  []*v1.RunBenchmarkRequest
	listReqs []*v1.ListBenchmarksRequest
	cmpReqs  []*v1.CompareBenchmarksRequest
	delReqs  []string
	runs     map[string]*v1.BenchmarkRun
	order    []string
	cmpResp  *v1.BenchmarkComparison
	profile  *v1.HostProfile
	installs []*v1.Install
	inspect  *v1.InspectResponse
}

func (f *fakeBenchService) RunBenchmark(_ context.Context, req *connect.Request[v1.RunBenchmarkRequest]) (*connect.Response[v1.RunBenchmarkResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runReqs = append(f.runReqs, proto.Clone(req.Msg).(*v1.RunBenchmarkRequest))
	kind := v1.BenchmarkKind_BENCHMARK_KIND_ONLINE
	if req.Msg.GetOffline() != nil {
		kind = v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE
	}
	id := "bench-new"
	run := f.runs[id]
	if run == nil {
		run = &v1.BenchmarkRun{
			Id:    id,
			Name:  req.Msg.GetName(),
			Kind:  kind,
			State: v1.BenchmarkState_BENCHMARK_STATE_RUNNING,
		}
	}
	return connect.NewResponse(&v1.RunBenchmarkResponse{
		Benchmark: run,
		Task:      &v1.Task{Id: "task-bench-1", Title: "benchmark " + run.GetName()},
	}), nil
}

func (f *fakeBenchService) WatchTask(_ context.Context, req *connect.Request[v1.WatchTaskRequest], stream *connect.ServerStream[v1.WatchTaskResponse]) error {
	return stream.Send(&v1.WatchTaskResponse{
		Task: &v1.Task{Id: req.Msg.GetId(), Title: "benchmark", State: v1.TaskState_TASK_STATE_SUCCEEDED},
	})
}

func (f *fakeBenchService) ListBenchmarks(_ context.Context, req *connect.Request[v1.ListBenchmarksRequest]) (*connect.Response[v1.ListBenchmarksResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listReqs = append(f.listReqs, proto.Clone(req.Msg).(*v1.ListBenchmarksRequest))
	var out []*v1.BenchmarkRun
	for _, id := range f.order {
		if r, ok := f.runs[id]; ok {
			out = append(out, r)
		}
	}
	return connect.NewResponse(&v1.ListBenchmarksResponse{Benchmarks: out}), nil
}

func (f *fakeBenchService) GetBenchmark(_ context.Context, req *connect.Request[v1.GetBenchmarkRequest]) (*connect.Response[v1.GetBenchmarkResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.runs[req.Msg.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("unknown benchmark"))
	}
	return connect.NewResponse(&v1.GetBenchmarkResponse{Benchmark: r}), nil
}

func (f *fakeBenchService) CompareBenchmarks(_ context.Context, req *connect.Request[v1.CompareBenchmarksRequest]) (*connect.Response[v1.CompareBenchmarksResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmpReqs = append(f.cmpReqs, proto.Clone(req.Msg).(*v1.CompareBenchmarksRequest))
	return connect.NewResponse(&v1.CompareBenchmarksResponse{Comparison: f.cmpResp}), nil
}

func (f *fakeBenchService) DeleteBenchmark(_ context.Context, req *connect.Request[v1.DeleteBenchmarkRequest]) (*connect.Response[v1.DeleteBenchmarkResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delReqs = append(f.delReqs, req.Msg.GetId())
	r, ok := f.runs[req.Msg.GetId()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("unknown benchmark"))
	}
	delete(f.runs, req.Msg.GetId())
	return connect.NewResponse(&v1.DeleteBenchmarkResponse{Benchmark: r}), nil
}

func (f *fakeBenchService) GetSettings(context.Context, *connect.Request[v1.GetSettingsRequest]) (*connect.Response[v1.GetSettingsResponse], error) {
	return connect.NewResponse(&v1.GetSettingsResponse{Settings: &v1.Settings{}}), nil
}

func (f *fakeBenchService) GetProfile(context.Context, *connect.Request[v1.GetProfileRequest]) (*connect.Response[v1.GetProfileResponse], error) {
	return connect.NewResponse(&v1.GetProfileResponse{Profile: f.profile}), nil
}

func (f *fakeBenchService) ListInstalls(context.Context, *connect.Request[v1.ListInstallsRequest]) (*connect.Response[v1.ListInstallsResponse], error) {
	return connect.NewResponse(&v1.ListInstallsResponse{Installs: f.installs}), nil
}

func (f *fakeBenchService) Inspect(context.Context, *connect.Request[v1.InspectRequest]) (*connect.Response[v1.InspectResponse], error) {
	return connect.NewResponse(f.inspect), nil
}

func startBenchFake(t *testing.T, svc *fakeBenchService) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(nebuv1connect.NewBenchmarkServiceHandler(svc))
	mux.Handle(nebuv1connect.NewTaskServiceHandler(svc))
	mux.Handle(nebuv1connect.NewHostServiceHandler(svc))
	mux.Handle(nebuv1connect.NewSettingsServiceHandler(svc))
	mux.Handle(nebuv1connect.NewRuntimeServiceHandler(svc))
	mux.Handle(nebuv1connect.NewEstimateServiceHandler(svc))
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestBenchRunAndSweepCommands(t *testing.T) {
	created := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC)
	svc := &fakeBenchService{
		runs: map[string]*v1.BenchmarkRun{
			"bench-new": {
				Id:          "bench-new",
				Name:        "online-smoke",
				Kind:        v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
				State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
				SlotId:      "slot-1",
				InstanceId:  "inst-1",
				SourceId:    "hf",
				Repo:        "org/moe",
				Group:       "Q4_K_M",
				RuntimeId:   "llamacpp",
				InstallId:   "in-1",
				BuildCommit: "abcdef1234567890",
				TaskId:      "task-bench-1",
				Tags:        []string{"smoke"},
				Params:      map[string]string{"n_ubatch": "512"},
				Online:      &v1.OnlineBenchmarkSpec{Target: "main"},
				Affinity:    &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0-1"},
				AffinityReport: &v1.AffinityReport{
					Requested:            &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0-1"},
					Achieved:             true,
					TargetNodes:          []uint32{0},
					TargetCacheDomains:   []uint32{0, 1},
					TargetCpus:           []uint32{0, 1, 2, 3},
					CpuAffinityApplied:   true,
					ObservedCpus:         "0-3",
					ObservedMemoryPolicy: "bind:0",
				},
				Summary: &v1.BenchmarkSummary{
					PromptTokensPerSecond: 2400.5,
					DecodeTokensPerSecond: 62.5,
					MsPerToken:            16.0,
					TtftMs:                42.5,
					DraftAcceptanceRate:   0.75,
					TokensPerVerifyCycle:  3.25,
					TrialsTotal:           2,
					TrialsSucceeded:       2,
				},
				Trials: []*v1.BenchmarkTrial{
					{
						Name:                  "decode-64",
						PromptTokens:          128,
						CompletionTokens:      64,
						TtftMs:                30.0,
						PromptTokensPerSecond: 2400.5,
						DecodeTokensPerSecond: 62.5,
						MsPerToken:            16.0,
						DecodeTpsStddev:       0.4,
						DraftOffered:          40,
						DraftAccepted:         30,
						DraftAcceptanceRate:   0.75,
						PointParams:           map[string]string{"n_ubatch": "512"},
					},
				},
				Hardware: &v1.BenchmarkHardwareSummary{
					GpuSampled:       true,
					GpuUtilAvgPct:    88.0,
					GpuUtilPeakPct:   95.0,
					GpuMemUtilAvgPct: 72.0,
					GpuVramPeakBytes: 16 << 30,
					GpuPowerAvgWatts: 320.5,
					PcieTxMbpsAvg:    4100.0,
					PcieRxMbpsAvg:    3900.0,
					PerfSampled:      true,
					PerfCounters:     map[string]float64{"ipc": 1.85, "cycles": 100000},
					Warnings:         []string{"sample warning"},
				},
				Measurements: []*v1.Measurement{
					{Key: "device.used", Bytes: 16 << 30},
				},
				ProfileCounters: []*v1.BenchmarkProfileCounter{
					{Category: "runtime_timings", Name: "moe_cache_hits", Value: 128, Unit: "count", Labels: map[string]string{"layer": "0"}},
				},
				CreatedAt: timestamppb.New(created),
			},
		},
	}
	url := startBenchFake(t, svc)

	// Online run waiting for completion renders summary, affinity report with cache domains, trials, hardware, and counters.
	out, errOut, code := runCLI(t, t.TempDir(), "", url,
		"bench", "run", "--slot", "main", "--direct", "--name", "online-smoke", "--tag", "smoke",
		"--system", "be brief", "--prompt", "explain caches", "--pad-tokens", "0,4096",
		"--max-tokens", "64", "--repeats", "2", "--warmup", "1", "--concurrency", "2",
		"--temperature", "0.2", "--seed", "7", "--profile-path", "/profile",
		"--sample-gpu", "--sample-perf", "--sample-interval", "250ms")
	if code != 0 {
		t.Fatalf("bench run exited %d: %s", code, errOut)
	}
	contains(t, out,
		"bench-new online-smoke ONLINE SUCCEEDED",
		"target cache domains", "0-1",
		"62.50 tok/s", "16.00 ms", "75.0%", "3.25",
		"decode-64", "62.5 +/-0.4", "30/40 (75%)",
		"avg 88.0% / peak 95.0%", "320.5 W", "4100.0 / 3900.0 MB/s", "perf ipc", "sample warning",
		"PROFILE COUNTERS", "moe_cache_hits")

	svc.mu.Lock()
	if len(svc.runReqs) != 1 {
		svc.mu.Unlock()
		t.Fatalf("runReqs = %d", len(svc.runReqs))
	}
	onlineReq := svc.runReqs[0]
	svc.mu.Unlock()

	sameMessage(t, "online request", onlineReq, &v1.RunBenchmarkRequest{
		Name: "online-smoke",
		Tags: []string{"smoke"},
		Online: &v1.OnlineBenchmarkSpec{
			Target:      "main",
			Direct:      true,
			ProfilePath: "/profile",
			Cases: []*v1.BenchmarkPromptCase{
				{Name: "decode-64", System: "be brief", Prompt: "explain caches", PadTokens: 0, MaxTokens: 64, Repeats: 2, Warmup: 1, Seed: 7, Temperature: 0.2, Concurrency: 2},
				{Name: "pad-4096", System: "be brief", Prompt: "explain caches", PadTokens: 4096, MaxTokens: 64, Repeats: 2, Warmup: 1, Seed: 7, Temperature: 0.2, Concurrency: 2},
			},
		},
		Hardware: &v1.BenchmarkHardwareOptions{SampleGpu: true, SamplePerf: true, SampleIntervalMs: 250},
	})

	// Online run with --no-wait and --json returns the RunBenchmarkResponse directly.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "--json", "bench", "run", "--route", "chat", "--no-wait")
	if code != 0 {
		t.Fatalf("bench run --no-wait --json exited %d: %s", code, errOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed["task"].(map[string]any)["id"] != "task-bench-1" {
		t.Fatalf("unexpected json output: %s (%v)", out, err)
	}

	// Online validation rejects missing or conflicting target flags.
	for _, bad := range [][]string{
		{"bench", "run"},
		{"bench", "run", "--slot", "a", "--route", "b"},
		{"bench", "run", "--slot", "a", "--pad-tokens", "notanint"},
	} {
		if _, _, c := runCLI(t, t.TempDir(), "", url, bad...); c == 0 {
			t.Fatalf("nebu %s unexpectedly succeeded", strings.Join(bad, " "))
		}
	}

	// Offline sweep with every flag maps accurately to OfflineSweepSpec + Affinity + Hardware.
	out, errOut, code = runCLI(t, t.TempDir(), "", url,
		"bench", "sweep", "org/moe", "--slot", "main", "--source", "hf", "--group", "Q4_K_M", "--runtime", "llamacpp", "--install", "in-1",
		"--name", "moe-grid", "--tag", "sweep", "--borrow-slot", "--allow-busy", "--device", "gpu0,gpu1",
		"--prompt-tokens", "512,2048", "--gen-tokens", "128", "--depth", "0,4096", "--ubatch", "256,512", "--batch", "2048",
		"--threads", "8,16", "--n-cpu-moe", "0,8", "--n-gpu-layers", "99", "--moe-cache-mib", "0,1024",
		"--flash-attn", "--cache-type-k", "q8_0", "--cache-type-v", "q8_0", "--repeats", "3",
		"--extra-arg", "--mmap", "--extra-arg", "0",
		"--cpu-policy", "gpu-local", "--memory-policy", "bind", "--numa-node", "0", "--cache-domains", "0,1", "--physical-cores", "--affinity-strict",
		"--sample-gpu", "--sample-perf", "--no-wait")
	if code != 0 {
		t.Fatalf("bench sweep exited %d: %s", code, errOut)
	}
	contains(t, out, "benchmark bench-new task task-bench-1")

	svc.mu.Lock()
	sweepReq := svc.runReqs[len(svc.runReqs)-1]
	svc.mu.Unlock()
	sameMessage(t, "offline sweep request", sweepReq, &v1.RunBenchmarkRequest{
		Name: "moe-grid",
		Tags: []string{"sweep"},
		Offline: &v1.OfflineSweepSpec{
			SourceId:     "hf",
			Repo:         "org/moe",
			Group:        "Q4_K_M",
			RuntimeId:    "llamacpp",
			InstallId:    "in-1",
			SlotId:       "main",
			BorrowSlot:   true,
			AllowBusy:    true,
			DeviceIds:    []string{"gpu0", "gpu1"},
			PromptTokens: []uint32{512, 2048},
			GenTokens:    []uint32{128},
			DepthTokens:  []uint32{0, 4096},
			Ubatches:     []uint32{256, 512},
			Batches:      []uint32{2048},
			Threads:      []uint32{8, 16},
			CpuMoeLayers: []uint32{0, 8},
			GpuLayers:    []uint32{99},
			MoeCacheMib:  []uint32{0, 1024},
			Repetitions:  3,
			FlashAttn:    true,
			CacheTypeK:   "q8_0",
			CacheTypeV:   "q8_0",
			ExtraArgs:    "--mmap 0",
			Affinity: &v1.Affinity{
				CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
				MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
				PhysicalCoresOnly: true,
				NumaNode:          "0",
				CacheDomains:      "0-1",
				Strict:            true,
			},
		},
		Hardware: &v1.BenchmarkHardwareOptions{SampleGpu: true, SamplePerf: true},
	})
}

func TestBenchListGetCompareDeleteCommands(t *testing.T) {
	created := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC)
	base := &v1.BenchmarkRun{
		Id: "b1", Name: "base", Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE, State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		SlotId: "slot-a", InstanceId: "inst-1", Repo: "org/moe", Group: "Q4_K_M", InstallId: "in-1", BuildCommit: "aaa111222333",
		Affinity:  &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0"},
		Summary:   &v1.BenchmarkSummary{DecodeTokensPerSecond: 50, MsPerToken: 20, PromptTokensPerSecond: 1000, TrialsTotal: 1, TrialsSucceeded: 1},
		Hardware:  &v1.BenchmarkHardwareSummary{GpuSampled: true, GpuVramPeakBytes: 12 << 30},
		CreatedAt: timestamppb.New(created),
	}
	cand := &v1.BenchmarkRun{
		Id: "b2", Name: "cand", Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE, State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		SlotId: "slot-a", InstanceId: "inst-2", Repo: "org/moe", Group: "Q8_0", InstallId: "in-2", BuildCommit: "bbb111222333",
		Affinity:  &v1.Affinity{CpuPolicy: v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, CacheDomains: "0-1"},
		Summary:   &v1.BenchmarkSummary{DecodeTokensPerSecond: 75, MsPerToken: 13.33, PromptTokensPerSecond: 1500, TrialsTotal: 1, TrialsSucceeded: 1},
		Hardware:  &v1.BenchmarkHardwareSummary{GpuSampled: true, GpuVramPeakBytes: 14 << 30},
		CreatedAt: timestamppb.New(created.Add(time.Minute)),
	}
	svc := &fakeBenchService{
		runs:  map[string]*v1.BenchmarkRun{"b1": base, "b2": cand},
		order: []string{"b2", "b1"},
		cmpResp: &v1.BenchmarkComparison{
			Baseline:             base,
			Candidate:            cand,
			DecodeSpeedup:        1.5,
			MsPerTokenDelta:      -6.67,
			PromptSpeedup:        1.5,
			DeviceVramDeltaBytes: 2 << 30,
			InstallChanged:       true,
			AffinityChanged:      true,
			ParamDiffs:           []*v1.ParamDiff{{Key: "n_ubatch", Baseline: "256", Candidate: "512"}},
			Trials: []*v1.BenchmarkTrialDiff{{
				Name:                "tg128",
				BaselineDecodeTps:   50,
				CandidateDecodeTps:  75,
				DecodeSpeedup:       1.5,
				BaselineMsPerToken:  20,
				CandidateMsPerToken: 13.33,
				MsPerTokenDelta:     -6.67,
				BaselinePromptTps:   1000,
				CandidatePromptTps:  1500,
				PromptSpeedup:       1.5,
				BaselineAcceptance:  0.6,
				CandidateAcceptance: 0.8,
			}},
		},
	}
	url := startBenchFake(t, svc)

	// Default `nebu bench` delegates to list.
	out, errOut, code := runCLI(t, t.TempDir(), "", url, "bench")
	if code != 0 {
		t.Fatalf("nebu bench exited %d: %s", code, errOut)
	}
	contains(t, out, "ID", "KIND", "STATE", "TARGET", "DECODE T/S", "MS/TOK", "PROMPT T/S", "PEAK VRAM", "CREATED", "b2", "b1", "org/moe:Q4_K_M", "75.0", "13.33")

	// List with client-side exact filters narrows to b1.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "list", "--instance", "inst-1", "--repo", "org/moe", "--group", "Q4_K_M", "--kind", "offline")
	if code != 0 {
		t.Fatalf("nebu bench list filtered exited %d: %s", code, errOut)
	}
	contains(t, out, "b1")
	if strings.Contains(out, "b2") {
		t.Fatalf("filtered list unexpectedly contained b2:\n%s", out)
	}

	// Get prints single run.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "get", "b1")
	if code != 0 {
		t.Fatalf("nebu bench get exited %d: %s", code, errOut)
	}
	contains(t, out, "b1 base OFFLINE SUCCEEDED", "50.00 tok/s", "ccd=0")

	// Compare prints headline speedups, VRAM delta, param diffs, affinity diffs, and trial diffs.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "compare", "b1", "b2")
	if code != 0 {
		t.Fatalf("nebu bench compare exited %d: %s", code, errOut)
	}
	contains(t, out,
		"1.50x (+50.0%)", "-6.67 ms", "+2.0 GB",
		"install changed", "affinity changed", "ccd=0", "ccd=0-1",
		"PARAM DIFFS", "n_ubatch", "256", "512",
		"TRIAL DIFFS", "tg128", "60.0% -> 80.0%")

	// Delete removes benchmark.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "delete", "b1")
	if code != 0 {
		t.Fatalf("nebu bench delete exited %d: %s", code, errOut)
	}
	contains(t, out, "removed b1")
}

func TestHostRuntimesInspectCapabilityOutput(t *testing.T) {
	svc := &fakeBenchService{
		profile: &v1.HostProfile{
			Hostname: "epyc-box",
			Os:       "linux",
			Arch:     "amd64",
			Devices: []*v1.Device{
				{
					Id:               "gpu0",
					Kind:             v1.DeviceKind_DEVICE_KIND_GPU,
					Vendor:           "nvidia",
					Name:             "RTX 5090",
					MemoryTotalBytes: 32 << 30,
					Facts: map[string]string{
						"compute_cap":    "12.0",
						"driver_version": "570.00",
						"numa_node":      "0",
						"pci_bus_id":     "0000:01:00.0",
						"pcie_gen":       "4",
						"pcie_width":     "16",
						"pcie_max_gen":   "5",
						"pcie_max_width": "16",
					},
				},
			},
			Numa: &v1.NumaTopology{
				CpuAffinityPermitted:  true,
				MemoryPolicyPermitted: true,
				Nodes: []*v1.NumaNode{{
					Id:               0,
					Cpus:             []uint32{0, 1, 2, 3, 4, 5, 6, 7},
					PhysicalCpus:     []uint32{0, 1, 2, 3},
					MemoryTotalBytes: 128 << 30,
					MemoryFreeBytes:  100 << 30,
					CacheDomains: []*v1.CacheDomain{
						{Id: 0, SizeBytes: 32 << 20, Cpus: []uint32{0, 1, 4, 5}, PhysicalCpus: []uint32{0, 1}},
						{Id: 1, SizeBytes: 32 << 20, Cpus: []uint32{2, 3, 6, 7}, PhysicalCpus: []uint32{2, 3}},
					},
				}},
			},
		},
		installs: []*v1.Install{{
			Id:        "in-llama",
			RuntimeId: "llamacpp",
			Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
			Version:   "b5500",
			Path:      "/opt/llama/bin/llama-server",
			Facts: map[string]string{
				"commit":               "deadbeef",
				runtimes.FactBench:     "/opt/llama/bin/llama-bench",
				runtimes.FactSpecTypes: "none,draft-simple,draft-mtp",
				runtimes.FactFeatures:  "CUDA,AVX2,FMA",
				"moe_cache":            "--moe-cache-mib",
			},
		}},
		inspect: &v1.InspectResponse{
			Model: &v1.Model{
				Repo:     "org/moe",
				Revision: "main",
				Commit:   "1234567",
				Artifacts: []*v1.Artifact{
					{Group: "Q4_K_M", Path: "model-Q4_K_M.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, SizeBytes: 10 << 30},
					{Group: "Q4_K_M", Path: "mtp-model-Q4_K_M.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_DRAFT, SizeBytes: 1 << 30},
				},
			},
			Descriptors: []*v1.Descriptor{{
				Group:        "Q4_K_M",
				FormatId:     "gguf",
				Architecture: "qwen3moe",
				TotalBytes:   10 << 30,
			}},
			Rows: []*v1.FitRow{{
				Group:     "Q4_K_M",
				RuntimeId: "llamacpp",
				Context:   32768,
				Plan: &v1.MemoryPlan{
					Verdict:      v1.FitVerdict_FIT_VERDICT_FITS,
					CacheBytes:   2 << 30,
					ComputeBytes: 3 << 30,
					Pools:        []*v1.PoolUsage{{PoolId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, UsedBytes: 15 << 30, CapacityBytes: 32 << 30}},
				},
				Free: &v1.MemoryPlan{Verdict: v1.FitVerdict_FIT_VERDICT_FITS},
			}},
			Warnings: []string{"compute buffers use 3.0 GB; lower n_ubatch to save VRAM"},
		},
	}
	url := startBenchFake(t, svc)

	// nebu host displays PCIe link gen/width and NUMA cache domains (count, L3 size, CPUs).
	out, errOut, code := runCLI(t, t.TempDir(), "", url, "host")
	if code != 0 {
		t.Fatalf("nebu host exited %d: %s", code, errOut)
	}
	contains(t, out, "PCIE", "Gen4 x16 (max Gen5 x16)", "CACHE DOMAINS", "2 x 32.0 MB", "0-1,4-5", "2-3,6-7")

	// nebu runtimes installs displays bench, moe_cache, spec_types, and features in CAPABILITIES.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "runtimes", "installs")
	if code != 0 {
		t.Fatalf("nebu runtimes installs exited %d: %s", code, errOut)
	}
	contains(t, out, "CAPABILITIES", "bench=llama-bench", "moe_cache", "spec_types=none,draft-simple,draft-mtp", "features=CUDA,AVX2,FMA", "commit=deadbeef")

	// nebu inspect displays compute_bytes, warnings, and optional draft parts.
	out, errOut, code = runCLI(t, t.TempDir(), "", url, "inspect", "org/moe")
	if code != 0 {
		t.Fatalf("nebu inspect exited %d: %s", code, errOut)
	}
	contains(t, out, "COMPUTE", "3.0 GB", "OPTIONAL DRAFT PARTS", "mtp-model-Q4_K_M.gguf", "lower n_ubatch")
}
