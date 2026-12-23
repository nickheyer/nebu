package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/bench"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

type fakeBenchService struct {
	nebuv1connect.UnimplementedBenchmarkServiceHandler
	nebuv1connect.UnimplementedTaskServiceHandler
	nebuv1connect.UnimplementedHostServiceHandler
	nebuv1connect.UnimplementedSettingsServiceHandler
	nebuv1connect.UnimplementedRuntimeServiceHandler
	nebuv1connect.UnimplementedEstimateServiceHandler

	mu          sync.Mutex
	runReqs     []*v1.RunBenchmarkRequest
	previewReqs []*v1.PreviewBenchmarkRequest
	listReqs    []*v1.ListBenchmarksRequest
	cmpReqs     []*v1.CompareBenchmarksRequest
	rankReqs    []*v1.RankBenchmarksRequest
	exportReqs  []*v1.ExportBenchmarkRequest
	delReqs     []string
	runs        map[string]*v1.BenchmarkRun
	order       []string
	previewResp *v1.PreviewBenchmarkResponse
	cmpResp     *v1.BenchmarkComparison
	rankResp    *v1.RankBenchmarksResponse
	exportResp  *v1.ExportBenchmarkResponse
	telResp     *v1.GetBenchmarkTelemetryResponse
	telReqs     []*v1.GetBenchmarkTelemetryRequest
	profile     *v1.HostProfile
	installs    []*v1.Install
	inspect     *v1.InspectResponse
}

func (f *fakeBenchService) PreviewBenchmark(_ context.Context, req *connect.Request[v1.PreviewBenchmarkRequest]) (*connect.Response[v1.PreviewBenchmarkResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.previewReqs = append(f.previewReqs, proto.Clone(req.Msg).(*v1.PreviewBenchmarkRequest))
	if f.previewResp != nil {
		return connect.NewResponse(f.previewResp), nil
	}
	return connect.NewResponse(&v1.PreviewBenchmarkResponse{
		Kind:                v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Binary:              "/opt/llama-bench",
		Commands:            []string{"/opt/llama-bench -m /model.gguf -o jsonl"},
		TotalPoints:         4,
		RepetitionsPerPoint: 5,
		TotalRepetitions:    20,
		Warnings:            []string{"target GPUs are busy"},
	}), nil
}

func (f *fakeBenchService) RankBenchmarks(_ context.Context, req *connect.Request[v1.RankBenchmarksRequest]) (*connect.Response[v1.RankBenchmarksResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rankReqs = append(f.rankReqs, proto.Clone(req.Msg).(*v1.RankBenchmarksRequest))
	if f.rankResp != nil {
		return connect.NewResponse(f.rankResp), nil
	}
	return connect.NewResponse(&v1.RankBenchmarksResponse{
		Objective:      req.Msg.GetObjective(),
		TotalEvaluated: 2,
		Ranked: []*v1.RankedBenchmarkConfig{{
			Rank:            1,
			BenchmarkId:     "b1",
			BenchmarkName:   "sweep-1",
			ConfigKey:       "ubatch=512",
			Score:           110.5,
			DecodeTps:       110.5,
			PrefillTps:      1500,
			ContextCapacity: 8192,
			Reliable:        true,
			Passed:          true,
		}},
		Rejected: []*v1.RankedBenchmarkConfig{{
			BenchmarkId:   "b1",
			BenchmarkName: "sweep-1",
			ConfigKey:     "ubatch=1024",
			Violations:    []string{"max_cv 0.1200 > max_cv 0.0500"},
		}},
	}), nil
}

func (f *fakeBenchService) ExportBenchmark(_ context.Context, req *connect.Request[v1.ExportBenchmarkRequest]) (*connect.Response[v1.ExportBenchmarkResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exportReqs = append(f.exportReqs, proto.Clone(req.Msg).(*v1.ExportBenchmarkRequest))
	if f.exportResp != nil {
		return connect.NewResponse(f.exportResp), nil
	}
	if req.Msg.GetFormat() == v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP {
		return connect.NewResponse(&v1.ExportBenchmarkResponse{
			Filename:    "benchmark-b1.zip",
			ContentType: "application/zip",
			Data:        []byte("PK\x03\x04zipdata"),
			Sha256:      "deadbeef",
			SizeBytes:   11,
		}), nil
	}
	data := []byte("{\"schema_version\":\"nebu.benchmark.bundle/v1\"}\n")
	return connect.NewResponse(&v1.ExportBenchmarkResponse{
		Filename:    "benchmark-b1.json",
		ContentType: "application/json",
		Data:        data,
		Sha256:      "cafebabe",
		SizeBytes:   uint64(len(data)),
	}), nil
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

func (f *fakeBenchService) GetBenchmarkTelemetry(_ context.Context, req *connect.Request[v1.GetBenchmarkTelemetryRequest]) (*connect.Response[v1.GetBenchmarkTelemetryResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.telReqs = append(f.telReqs, proto.Clone(req.Msg).(*v1.GetBenchmarkTelemetryRequest))
	if f.telResp == nil {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("unknown benchmark"))
	}
	return connect.NewResponse(f.telResp), nil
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

func TestWave4BenchTelemetryExportAndHostDiagnostics(t *testing.T) {
	svc := &fakeBenchService{
		runs: map[string]*v1.BenchmarkRun{
			"b-tel": {
				Id: "b-tel", Name: "phase-run", Kind: v1.BenchmarkKind_BENCHMARK_KIND_ONLINE, State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
				Hardware: &v1.BenchmarkHardwareSummary{
					GpuSampled:            true,
					GpuTelemetrySource:    "nvml",
					GpuUtilAvgPct:         60,
					GpuUtilPeakPct:        95,
					PciePeakGen:           5,
					PciePeakWidth:         16,
					PcieSampled:           false,
					PcieUnavailableReason: "nvmlDeviceGetPcieThroughput returned NVML_ERROR_NOT_SUPPORTED",
					TelemetrySampleCount:  2,
					Phases: []*v1.BenchmarkPhaseHardware{
						{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, SampleCount: 1, DurationMs: 1000, GpuUtilAvgPct: 3, GpuUtilPeakPct: 3, GpuPowerAvgWatts: 55},
						{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, SampleCount: 1, DurationMs: 2000, GpuUtilAvgPct: 92, GpuUtilPeakPct: 95, GpuPowerAvgWatts: 410},
					},
				},
			},
		},
		telResp: &v1.GetBenchmarkTelemetryResponse{
			BenchmarkId:  "b-tel",
			TotalSamples: 2,
			PhaseSpans:   []*v1.BenchmarkPhaseSpan{{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, StartOffsetMs: 1000, EndOffsetMs: 3000}},
			Samples: []*v1.BenchmarkTelemetrySample{
				{
					TimestampMs: 1700000001000, OffsetMs: 1000, Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, TrialName: "decode-128",
					Gpus: []*v1.GpuTelemetrySample{{DeviceId: "gpu0", DeviceIndex: 0, GpuUtilPct: 92, MemUtilPct: 80, VramUsedBytes: 24 << 30, PowerWatts: 410, SmClockMhz: 2600, MemClockMhz: 10501, Pstate: "P0", TempC: 68, PcieGen: 5, PcieWidth: 16, PcieTxMbps: 120.5, PcieRxMbps: 240.5}},
					Cpu:  &v1.CpuTelemetrySample{UtilPct: 34.5, FreqMhz: 4100, RssBytes: 4 << 30, LocalMemoryRatio: 0.99},
				},
			},
		},
		profile: &v1.HostProfile{
			Hostname: "epyc-box", Os: "linux", Arch: "amd64",
			Devices: []*v1.Device{{
				Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30,
				Facts: map[string]string{"pcie_gen": "1", "pcie_width": "16", "pcie_max_gen": "5", "pcie_max_width": "16", "pcie_peak_gen": "5", "pcie_peak_width": "16", "pstate": "P8", "gpu_util_pct": "2"},
			}},
			Memory: &v1.MemorySubsystem{
				PopulatedDimms: 8, TotalSlots: 8, MemoryType: "DDR5", ConfiguredSpeedMts: 4800, ChannelsPerSocket: 8, Sockets: 1, EccEnabled: true, TheoreticalBandwidthGbps: 307.2, Source: "smbios",
			},
			GpuTopology: []*v1.GpuTopology{{
				DeviceId: "gpu0", PciBusId: "0000:81:00.0", NumaNode: 0, LocalCpusRange: "0-63", PcieRootComplex: "pci0000:80",
			}},
			Telemetry: &v1.TelemetryCapabilities{
				PerfAvailable: false, PerfUnavailableReason: "seccomp blocked", PerfHint: "grant CAP_PERFMON",
				NvmlAvailable: true, PcieThroughputAvailable: true,
			},
		},
	}
	url := startBenchFake(t, svc)

	// nebu bench get shows phase table and explicit PCIe unavailable reason.
	out, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "get", "b-tel")
	if code != 0 {
		t.Fatalf("bench get exited %d: %s", code, errOut)
	}
	contains(t, out, "HARDWARE PHASES", "loading", "decode", "NVML_ERROR_NOT_SUPPORTED", "Gen5 x16", "nebu bench telemetry b-tel")

	// nebu bench telemetry CSV export to file.
	csvPath := filepath.Join(t.TempDir(), "tel.csv")
	_, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "telemetry", "b-tel", "--phase", "decode", "--format", "csv", "--out", csvPath)
	if code != 0 {
		t.Fatalf("bench telemetry csv exited %d: %s", code, errOut)
	}
	csvRaw, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(csvRaw), "timestamp_ms,offset_ms,phase,trial_name,device_id", "1700000001000,1000,decode,decode-128,gpu0,0,92.00,80.00")

	// nebu bench telemetry JSON stdout.
	jsonOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "telemetry", "b-tel", "--format", "json")
	if code != 0 {
		t.Fatalf("bench telemetry json exited %d: %s", code, errOut)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil || parsed["benchmark_id"] != "b-tel" {
		t.Fatalf("invalid telemetry json: %v %s", err, jsonOut)
	}

	// nebu host shows idle PCIe power state + peak link, memory subsystem, GPU topology, and telemetry.
	hostOut, errOut, code := runCLI(t, t.TempDir(), "", url, "host")
	if code != 0 {
		t.Fatalf("host exited %d: %s", code, errOut)
	}
	contains(t, hostOut, "Gen1 x16 (max Gen5 x16, peak Gen5 x16, P8, 2%)", "MEMORY", "8/8 populated", "307.2 GB/s", "GPU TOPOLOGY", "pci0000:80", "TELEMETRY", "CAP_PERFMON")

	// CSV formula injection neutralization on free-form string cells.
	var csvBuf strings.Builder
	if err := bench.WriteTelemetryCSV(&csvBuf, []*v1.BenchmarkTelemetrySample{{
		TimestampMs: 1, OffsetMs: 0, TrialName: "=HYPERLINK(\"http://evil\")",
		Gpus: []*v1.GpuTelemetrySample{{DeviceId: "+gpu0", Pstate: "@P0"}},
	}}); err != nil {
		t.Fatal(err)
	}
	contains(t, csvBuf.String(), "'=HYPERLINK", "'+gpu0", "'@P0")

	// nebu bench compare --field summary omits zeroed bracketed absolutes when baseline/candidate are omitted.
	svc.cmpResp = &v1.BenchmarkComparison{DecodeSpeedup: 1.5, PromptSpeedup: 2.0, MsPerTokenDelta: -4.25}
	cmpOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "compare", "b1", "b2", "--field", "summary")
	if code != 0 {
		t.Fatalf("bench compare --field summary exited %d: %s", code, errOut)
	}
	contains(t, cmpOut, "1.50x (+50.0%)", "-4.25 ms", "2.00x (+100.0%)")
	if strings.Contains(cmpOut, "0.0 -> 0.0") {
		t.Fatalf("summary-only comparison should omit zeroed absolutes:\n%s", cmpOut)
	}
}

func TestWave5CLISweepFlagsAndRendering(t *testing.T) {
	created := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	svc := &fakeBenchService{
		runs: map[string]*v1.BenchmarkRun{
			"bench-w5": {
				Id:                        "bench-w5",
				Name:                      "wave5-cli",
				Kind:                      v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
				State:                     v1.BenchmarkState_BENCHMARK_STATE_FAILED,
				Error:                     "llama-bench failed",
				EffectiveWarmupStrategy:   "discard_initial_samples",
				WarmupRepetitionsExcluded: 2,
				Warnings:                  []string{"offline sweep max context capacity is smaller than production slot"},
				AffinityReport: &v1.AffinityReport{
					Achieved:               true,
					TargetNodes:            []uint32{0},
					PeakRssBytes:           16 << 30,
					PeakRssLocalRatio:      0.98,
					SteadyStateRssBytes:    12 << 30,
					SteadyStateLocalRatio:  0.99,
					MemoryNodes:            []*v1.NumaMemory{{Node: 0, Bytes: 16 << 30, AnonBytes: 16 << 30}},
					SteadyStateMemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 12 << 30, AnonBytes: 12 << 30}},
				},
				Parity: &v1.BenchmarkParityReport{
					SlotInherited: true,
					SlotName:      "prod-moe",
					Inherited:     []*v1.BenchmarkParitySetting{{Name: "load_mode", Value: "none", Source: "slot", BenchFlag: "--load-mode"}},
					Overridden:    []*v1.BenchmarkParitySetting{{Name: "flash_attn", Value: "off", Source: "override", Reason: "overridden by sweep spec"}},
					Omitted:       []*v1.BenchmarkParitySetting{{Name: "n_ctx", Value: "65536", Source: "slot", Reason: "server-only"}},
				},
				Provenance: &v1.BenchmarkProvenance{
					SlotName:          "prod-moe",
					ExecutablePath:    "/opt/llama-bench",
					ExecutableSha256:  "deadbeef01",
					RuntimeVersion:    "b5500",
					BuildVariant:      "cuda",
					BuildPatches:      []string{"moe.patch"},
					ModelRevision:     "main",
					WeightsSha256:     "cafebabe02",
					EffectiveLoadMode: "none",
					GpuDriverVersion:  "580.65.06",
					GpuNames:          []string{"RTX PRO 6000"},
					CpuModel:          "AMD EPYC",
					CpuCores:          64,
					CpuThreads:        128,
					NumaSummary:       "2 nodes",
				},
				Diagnostics: &v1.BenchmarkFailureDiagnostics{
					ExitCode:        2,
					Command:         []string{"/opt/llama-bench", "-m", "/m.gguf"},
					Stdout:          "usage: llama-bench [options]",
					Stderr:          "OOM failure",
					StdoutTruncated: true,
					StdoutBytes:     70000,
					StderrBytes:     11,
				},
				Trials: []*v1.BenchmarkTrial{{
					Name:                  "tg128/load_mode=none",
					CompletionTokens:      128,
					DepthTokens:           4096,
					ContextCapacity:       4224,
					EffectiveKvBytes:      528 << 20,
					DecodeTokensPerSecond: 60.0,
					MsPerToken:            16.67,
					SamplesTps:            []float64{58.0, 60.0, 62.0},
					DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 60.0, Median: 60.0, Min: 58.0, Max: 62.0, Stddev: 2.0, Cv: 0.0333},
					VramHeadroomBytes:     20 << 30,
					EnergyJoulesPerToken:  5.0,
					Hardware:              &v1.BenchmarkHardwareSummary{GpuSampled: true, GpuUtilActiveAvgPct: 85.0, GpuVramPeakBytes: 12 << 30, GpuPowerActiveAvgWatts: 300.0},
				}},
				CreatedAt: timestamppb.New(created),
			},
		},
	}
	url := startBenchFake(t, svc)

	// Verify all Wave 5 bench sweep flags parse and populate OfflineSweepSpec.
	_, errOut, code := runCLI(t, t.TempDir(), "", url,
		"bench", "sweep", "--slot", "prod-moe", "--inherit-slot=false",
		"--load-modes", "none,mmap", "--flash-attn-mode", "off",
		"--kv-offload", "on", "--op-offload", "off", "--repack", "off",
		"--warmup", "3", "--warmup-duration", "2s", "--no-wait",
	)
	if code != 0 {
		t.Fatalf("bench sweep Wave 5 flags exited %d: %s", code, errOut)
	}
	if len(svc.runReqs) != 1 {
		t.Fatalf("expected 1 RunBenchmark request, got %d", len(svc.runReqs))
	}
	off := svc.runReqs[0].GetOffline()
	if off.InheritSlot == nil || off.GetInheritSlot() != false {
		t.Fatalf("inherit_slot = %v, want false", off.InheritSlot)
	}
	if len(off.GetLoadModes()) != 2 || off.GetLoadModes()[0] != "none" || off.GetLoadModes()[1] != "mmap" {
		t.Fatalf("load_modes = %v", off.GetLoadModes())
	}
	if off.GetFlashAttnMode() != "off" || off.GetKvOffload() != "on" || off.GetOpOffload() != "off" || off.GetRepack() != "off" {
		t.Fatalf("tristate overrides = fa:%q kv:%q op:%q repack:%q", off.GetFlashAttnMode(), off.GetKvOffload(), off.GetOpOffload(), off.GetRepack())
	}
	if off.GetWarmupRepetitions() != 3 || off.GetWarmupDurationMs() != 2000 {
		t.Fatalf("warmup = reps:%d dur:%d", off.GetWarmupRepetitions(), off.GetWarmupDurationMs())
	}

	// Verify bench get renders all Wave 5 sections cleanly.
	out, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "get", "bench-w5")
	if code != 0 {
		t.Fatalf("bench get wave5 exited %d: %s", code, errOut)
	}
	contains(t, out,
		"discard_initial_samples", "2 reps excluded",
		"steady-state rss", "STEADY-STATE",
		"CTX CAP", "KV EST", "4224",
		"TRIAL SAMPLE DISTRIBUTIONS", "58.00, 60.00, 62.00", "3.33%",
		"TRIAL HARDWARE & RESIDENCY", "5.00 J/tok",
		"SLOT PARITY", "prod-moe", "inherited", "overridden", "omitted",
		"PROVENANCE", "deadbeef01", "cafebabe02", "580.65.06", "AMD EPYC",
		"FAILURE DIAGNOSTICS", "usage: llama-bench [options]", "OOM failure", "(truncated)",
	)

	// Unpinned baseline residency (empty TargetNodes) must omit misleading "0.0% local" percentages.
	svc.runs["bench-unpinned"] = &v1.BenchmarkRun{
		Id:    "bench-unpinned",
		Name:  "unpinned-baseline",
		Kind:  v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		AffinityReport: &v1.AffinityReport{
			Achieved:            true,
			PeakRssBytes:        16 << 30,
			SteadyStateRssBytes: 12 << 30,
			ResidencySamples:    10,
			MemoryNodes:         []*v1.NumaMemory{{Node: 0, Bytes: 16 << 30, AnonBytes: 16 << 30}},
		},
		Trials: []*v1.BenchmarkTrial{{
			Name:                  "tg128",
			DecodeTokensPerSecond: 60.0,
			AffinityReport: &v1.AffinityReport{
				Achieved:            true,
				PeakRssBytes:        16 << 30,
				SteadyStateRssBytes: 12 << 30,
			},
		}},
		CreatedAt: timestamppb.New(created),
	}
	unpinnedOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "get", "bench-unpinned")
	if code != 0 {
		t.Fatalf("bench get unpinned exited %d: %s", code, errOut)
	}
	if strings.Contains(unpinnedOut, "0.0% local") || strings.Contains(unpinnedOut, "(0.0%)") || strings.Contains(unpinnedOut, "local memory") {
		t.Fatalf("unpinned baseline output should omit 0.0%% local percentages:\n%s", unpinnedOut)
	}
	contains(t, unpinnedOut, "peak rss", "steady-state rss", "16.0 GB", "12.0 GB")
}

func TestCLIBenchWave6PreviewSweepCompareRankExport(t *testing.T) {
	svc := &fakeBenchService{
		runs: map[string]*v1.BenchmarkRun{},
		cmpResp: &v1.BenchmarkComparison{
			Baseline:                &v1.BenchmarkRun{Id: "b1", Name: "base"},
			Candidate:               &v1.BenchmarkRun{Id: "b2", Name: "cand"},
			Comparable:              true,
			Inconclusive:            false,
			MatchedTrialCount:       1,
			MatchedDimensions:       []string{"ubatch"},
			DecodeSpeedup:           1.2,
			UnmatchedBaselineTrials: []string{"tg128/n_ubatch=1024"},
			CompatibilityWarnings:   []string{"1 baseline trial had no match"},
			ReliabilityWarnings:     []*v1.BenchmarkReliabilityWarning{{Code: "high_cv", Severity: "warning", Metric: "decode", Message: "elevated variance"}},
			Trials: []*v1.BenchmarkTrialDiff{{
				Name:                     "tg128/ubatch=512",
				BaselineDecodeTps:        100,
				CandidateDecodeTps:       120,
				DecodeSpeedup:            1.2,
				StatisticallySignificant: true,
				PValue:                   0.002,
			}},
		},
	}
	url := startBenchFake(t, svc)

	// 1. bench preview (offline) + bench sweep --preview + bench run --preview.
	out, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "preview", "--slot", "coder", "--ubatch", "256,512")
	if code != 0 {
		t.Fatalf("bench preview exited %d: %s", code, errOut)
	}
	contains(t, out, "benchmark preview (OFFLINE)", "/opt/llama-bench", "target GPUs are busy")

	_, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "sweep", "--slot", "coder", "--preview")
	if code != 0 {
		t.Fatalf("bench sweep --preview exited %d: %s", code, errOut)
	}
	_, errOut, code = runCLI(t, t.TempDir(), "", url, "bench", "run", "coder", "--uncached", "--drain-first", "--verify-parity", "--abba-interleave", "--promote-winner", "--candidate", "name=fast,n_ubatch=1024", "--preview")
	if code != 0 {
		t.Fatalf("bench run --preview exited %d: %s", code, errOut)
	}
	if len(svc.previewReqs) != 3 || len(svc.runReqs) != 0 {
		t.Fatalf("expected 3 preview reqs and 0 run reqs, got preview=%d run=%d", len(svc.previewReqs), len(svc.runReqs))
	}
	onPrev := svc.previewReqs[2].GetOnline()
	if !onPrev.GetUncached() || !onPrev.GetDrainFirst() || !onPrev.GetVerifyParity() || !onPrev.GetAbbaInterleave() || !onPrev.GetPromoteWinner() || len(onPrev.GetCandidates()) != 1 || onPrev.GetCandidates()[0].GetName() != "fast" || onPrev.GetCandidates()[0].GetParams()["n_ubatch"] != "1024" {
		t.Fatalf("unexpected online preview spec: %+v", onPrev)
	}

	// 2. bench compare with match-dim, ignore-param, baseline-filter, candidate-filter.
	cmpOut, errOut, code := runCLI(t, t.TempDir(), "", url,
		"bench", "compare", "b1", "b2",
		"--match-dim", "ubatch", "--ignore-param", "threads",
		"--baseline-filter", "ubatch=512", "--candidate-filter", "ubatch=512",
	)
	if code != 0 {
		t.Fatalf("bench compare exited %d: %s", code, errOut)
	}
	if len(svc.cmpReqs) != 1 || svc.cmpReqs[0].GetBaselineFilter()["ubatch"] != "512" || len(svc.cmpReqs[0].GetMatchDimensions()) != 1 {
		t.Fatalf("unexpected compare req: %+v", svc.cmpReqs)
	}
	contains(t, cmpOut, "comparable", "matched dims", "ubatch", "yes (p=0.002)", "RELIABILITY WARNINGS")

	// 3. bench rank with constraints and weighted objective.
	rankOut, errOut, code := runCLI(t, t.TempDir(), "", url,
		"bench", "rank", "b1", "b2",
		"--objective", "weighted",
		"--min-context", "4096",
		"--min-vram-headroom", "2GiB",
		"--max-cv", "0.05",
		"--min-prefill", "500",
		"--exclude-unreliable",
		"--weight-decode", "0.7",
		"--weight-energy", "0.3",
		"--include-rejected",
	)
	if code != 0 {
		t.Fatalf("bench rank exited %d: %s", code, errOut)
	}
	if len(svc.rankReqs) != 1 || svc.rankReqs[0].GetObjective() != v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED ||
		svc.rankReqs[0].GetConstraints().GetMinVramHeadroomBytes() != (2<<30) || !svc.rankReqs[0].GetIncludeRejected() {
		t.Fatalf("unexpected rank req: %+v", svc.rankReqs)
	}
	contains(t, rankOut, "RANKED CONFIGURATIONS", "ubatch=512", "REJECTED CONFIGURATIONS", "ubatch=1024")

	// 4. bench export JSON stdout and ZIP file output.
	expJSONOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "export", "b1", "--compare", "b2", "--format", "json")
	if code != 0 {
		t.Fatalf("bench export json exited %d: %s", code, errOut)
	}
	contains(t, expJSONOut, "nebu.benchmark.bundle/v1")

	zipFile := filepath.Join(t.TempDir(), "out.zip")
	expZIPOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "export", "b1", "--format", "zip", "--no-telemetry", "-o", zipFile)
	if code != 0 {
		t.Fatalf("bench export zip exited %d: %s", code, errOut)
	}
	contains(t, expZIPOut, "exported", "deadbeef")
	rawZip, err := os.ReadFile(zipFile)
	if err != nil || string(rawZip) != "PK\x03\x04zipdata" {
		t.Fatalf("zip file = %q err=%v", string(rawZip), err)
	}
	if len(svc.exportReqs) != 2 || svc.exportReqs[1].GetIncludeTelemetry() != false {
		t.Fatalf("unexpected export reqs: %+v", svc.exportReqs)
	}

	// 5. Regression (NEB-05): bench compare shows matched-trial means instead of unmatched summary averages,
	//    and renders "-" instead of "+0.00 ms" when not comparable.
	svc.cmpResp = &v1.BenchmarkComparison{
		Baseline:          &v1.BenchmarkRun{Id: "b1", Name: "sweep2", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 75, MsPerToken: 13.33, PromptTokensPerSecond: 400}},
		Candidate:         &v1.BenchmarkRun{Id: "b2", Name: "single1", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 120, MsPerToken: 8.33, PromptTokensPerSecond: 600}},
		Comparable:        true,
		MatchedTrialCount: 1,
		DecodeSpeedup:     1.2,
		MsPerTokenDelta:   -1.67,
		Trials: []*v1.BenchmarkTrialDiff{{
			Name:                "tg128/ubatch=512",
			BaselineDecodeTps:   100,
			CandidateDecodeTps:  120,
			BaselineMsPerToken:  10.0,
			CandidateMsPerToken: 8.33,
			DecodeSpeedup:       1.2,
			MsPerTokenDelta:     -1.67,
		}},
	}
	matchedOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "compare", "b1", "b2")
	if code != 0 {
		t.Fatalf("bench compare matched exited %d: %s", code, errOut)
	}
	contains(t, matchedOut, "[100.0 -> 120.0 tok/s]")
	if strings.Contains(matchedOut, "75.0 -> 120.0") {
		t.Fatalf("bench compare printed unmatched run summary average:\n%s", matchedOut)
	}

	svc.cmpResp = &v1.BenchmarkComparison{
		Baseline:   &v1.BenchmarkRun{Id: "b1", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 75, MsPerToken: 13.33}},
		Candidate:  &v1.BenchmarkRun{Id: "b2", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 120, MsPerToken: 8.33}},
		Comparable: false,
	}
	incompatOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "compare", "b1", "b2")
	if code != 0 {
		t.Fatalf("bench compare incompatible exited %d: %s", code, errOut)
	}
	if strings.Contains(incompatOut, "+0.00 ms") || strings.Contains(incompatOut, "75.0") {
		t.Fatalf("non-comparable bench compare printed bogus headline values:\n%s", incompatOut)
	}

	// 6. Regression (NEB-28): bench export sanitizes server-supplied path traversal filenames.
	svc.exportResp = &v1.ExportBenchmarkResponse{
		Filename:    "../../etc/evil.zip",
		ContentType: "application/zip",
		Data:        []byte("PK\x03\x04safe"),
		Sha256:      "cafebabe",
		SizeBytes:   8,
	}
	workDir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })
	travOut, errOut, code := runCLI(t, t.TempDir(), "", url, "bench", "export", "b1", "--format", "zip")
	if code != 0 {
		t.Fatalf("bench export traversal test exited %d: %s", code, errOut)
	}
	contains(t, travOut, "exported evil.zip")
	if got, err := os.ReadFile(filepath.Join(workDir, "evil.zip")); err != nil || string(got) != "PK\x03\x04safe" {
		t.Fatalf("expected sanitized evil.zip in workDir, got %q err=%v", string(got), err)
	}
}
