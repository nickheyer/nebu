package services

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

type stubGateway struct {
	srv *httptest.Server
}

func (g stubGateway) Client(string) *http.Client { return g.srv.Client() }
func (g stubGateway) LocalBase() string          { return g.srv.URL }

func TestBenchmarkServiceCRUDRunCompareAndErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Unavailable when manager is nil.
	nilSvc := NewBenchmarkService(nil)
	if _, err := nilSvc.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("nil manager ListBenchmarks code = %v, want Unavailable", connect.CodeOf(err))
	}

	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(gateway.TraceHeader, "rpc-trace-1")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":20},\"timings\":{\"prompt_per_second\":500.0,\"predicted_per_second\":80.0}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer sseSrv.Close()

	database := openDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := events.New()
	work := tasks.New(ctx, log, database, bus)
	mgr := &bench.Manager{
		DB:      database,
		Tasks:   work,
		Events:  bus,
		Gateway: stubGateway{srv: sseSrv},
		Log:     log,
	}
	svc := NewBenchmarkService(mgr)

	// RunBenchmark via ConnectRPC.
	runResp, err := svc.RunBenchmark(ctx, connect.NewRequest(&v1.RunBenchmarkRequest{
		Name: "rpc-online",
		Online: &v1.OnlineBenchmarkSpec{
			Target: "my-route",
			Cases: []*v1.BenchmarkPromptCase{{
				Name:      "short",
				Prompt:    "hi",
				MaxTokens: 20,
				Repeats:   1,
				Warmup:    0,
			}},
		},
	}))
	if err != nil {
		t.Fatalf("RunBenchmark: %v", err)
	}
	runID := runResp.Msg.GetBenchmark().GetId()
	taskID := runResp.Msg.GetTask().GetId()
	if runID == "" || taskID == "" {
		t.Fatalf("RunBenchmark response missing id/task: %+v", runResp.Msg)
	}
	if err := work.WaitOK(ctx, taskID); err != nil {
		t.Fatalf("benchmark task failed: %v", err)
	}

	// GetBenchmark.
	getResp, err := svc.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: runID}))
	if err != nil {
		t.Fatalf("GetBenchmark: %v", err)
	}
	if getResp.Msg.GetBenchmark().GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
		t.Fatalf("state = %v", getResp.Msg.GetBenchmark().GetState())
	}

	// Seed a second run for List pagination and Compare.
	other := &v1.BenchmarkRun{
		Id:          "cand-run",
		Name:        "candidate",
		Kind:        v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
		State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		InstallId:   "inst-new",
		BuildCommit: "newcommit",
		Summary:     &v1.BenchmarkSummary{DecodeTokensPerSecond: 120.0, MsPerToken: 1000.0 / 120.0, PromptTokensPerSecond: 1000.0},
		Trials:      []*v1.BenchmarkTrial{{Name: "short", DecodeTokensPerSecond: 120.0, PromptTokensPerSecond: 1000.0}},
		CreatedAt:   timestamppb.New(time.Now().Add(time.Minute)),
	}
	if err := database.PutBenchmark(ctx, other); err != nil {
		t.Fatal(err)
	}

	// ListBenchmarks with cursor pagination.
	list1, err := svc.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{Limit: 1}))
	if err != nil || len(list1.Msg.GetBenchmarks()) != 1 || list1.Msg.GetBenchmarks()[0].GetId() != "cand-run" || list1.Msg.GetNextCursor() != "1" {
		t.Fatalf("list1 = %+v err=%v", list1.Msg, err)
	}
	list2, err := svc.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{Limit: 1, Cursor: list1.Msg.GetNextCursor()}))
	if err != nil || len(list2.Msg.GetBenchmarks()) != 1 || list2.Msg.GetBenchmarks()[0].GetId() != runID || list2.Msg.GetNextCursor() != "" {
		t.Fatalf("list2 = %+v err=%v", list2.Msg, err)
	}

	// CompareBenchmarks.
	cmpResp, err := svc.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:  runID,
		CandidateId: "cand-run",
	}))
	if err != nil {
		t.Fatalf("CompareBenchmarks: %v", err)
	}
	cmp := cmpResp.Msg.GetComparison()
	if cmp.GetDecodeSpeedup() != 1.5 || cmp.GetPromptSpeedup() != 2.0 || !cmp.GetInstallChanged() || len(cmp.GetTrials()) != 1 {
		t.Fatalf("comparison = %+v", cmp)
	}

	// Error code mapping checks.
	if _, err := svc.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: "does-not-exist"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetBenchmark unknown code = %v, want NotFound", connect.CodeOf(err))
	}
	if _, err := svc.RunBenchmark(ctx, connect.NewRequest(&v1.RunBenchmarkRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("RunBenchmark empty code = %v, want InvalidArgument", connect.CodeOf(err))
	}
	if _, err := svc.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{Cursor: "bad"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("ListBenchmarks bad cursor code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	// Busy delete returns FailedPrecondition.
	busyRun := &v1.BenchmarkRun{Id: "busy-run", Name: "running", State: v1.BenchmarkState_BENCHMARK_STATE_RUNNING, CreatedAt: timestamppb.Now()}
	if err := database.PutBenchmark(ctx, busyRun); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteBenchmark(ctx, connect.NewRequest(&v1.DeleteBenchmarkRequest{Id: "busy-run"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("DeleteBenchmark running code = %v, want FailedPrecondition", connect.CodeOf(err))
	}

	// DeleteBenchmark succeeds on completed run.
	delResp, err := svc.DeleteBenchmark(ctx, connect.NewRequest(&v1.DeleteBenchmarkRequest{Id: runID}))
	if err != nil || delResp.Msg.GetBenchmark().GetId() != runID {
		t.Fatalf("DeleteBenchmark = %+v err=%v", delResp, err)
	}
	if _, err := svc.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: runID})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetBenchmark after delete code = %v, want NotFound", connect.CodeOf(err))
	}
}

func TestBenchmarkServiceSanitizesSecrets(t *testing.T) {
	ctx := context.Background()
	database := openDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := &bench.Manager{DB: database, Events: events.New(), Log: log}
	svc := NewBenchmarkService(mgr)

	const (
		hfTok1    = "hf_BenchBaseSecretToken123456"
		hfTok2    = "hf_BenchCandSecretToken654321"
		extraKey  = "bench-extra-api-key"
		errSecret = "BSABenchErrorSecret1234567890"
		profTok   = "sk-profile-secret-1234567890abcd"
	)

	base := &v1.BenchmarkRun{
		Id:             "bench-base",
		Name:           "base",
		Kind:           v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:          v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Error:          "failed with " + errSecret,
		Params:         map[string]string{"env.HF_TOKEN": hfTok1, "n_ctx": "4096"},
		Offline:        &v1.OfflineSweepSpec{ExtraArgs: "--api-key " + extraKey + " --verbose"},
		RawProfileJson: `{"api_key":"` + profTok + `","max_tokens":128}`,
		Summary:        &v1.BenchmarkSummary{DecodeTokensPerSecond: 100, MsPerToken: 10},
		Trials: []*v1.BenchmarkTrial{{
			Name:        "t1",
			Error:       "Authorization: Bearer " + errSecret,
			PointParams: map[string]string{"env.API_KEY": hfTok1, "n_ubatch": "512"},
		}},
		CreatedAt: timestamppb.Now(),
	}
	cand := &v1.BenchmarkRun{
		Id:        "bench-cand",
		Name:      "cand",
		Kind:      v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:     v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params:    map[string]string{"env.HF_TOKEN": hfTok2, "n_ctx": "8192"},
		Summary:   &v1.BenchmarkSummary{DecodeTokensPerSecond: 120, MsPerToken: 8.3},
		CreatedAt: timestamppb.New(time.Now().Add(time.Second)),
	}
	if err := database.PutBenchmark(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := database.PutBenchmark(ctx, cand); err != nil {
		t.Fatal(err)
	}

	got, err := svc.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: "bench-base"}))
	if err != nil {
		t.Fatal(err)
	}
	b := got.Msg.GetBenchmark()
	if b.GetParams()["env.HF_TOKEN"] != redact.Placeholder || b.GetParams()["n_ctx"] != "4096" {
		t.Fatalf("GetBenchmark params = %v", b.GetParams())
	}
	if strings.Contains(b.GetOffline().GetExtraArgs(), extraKey) {
		t.Fatalf("GetBenchmark offline.extra_args leaked secret: %q", b.GetOffline().GetExtraArgs())
	}
	if strings.Contains(b.GetError(), errSecret) || strings.Contains(b.GetTrials()[0].GetError(), errSecret) {
		t.Fatalf("GetBenchmark error leaked secret: run=%q trial=%q", b.GetError(), b.GetTrials()[0].GetError())
	}
	if b.GetTrials()[0].GetPointParams()["env.API_KEY"] != redact.Placeholder {
		t.Fatalf("GetBenchmark trial point_params leaked secret: %v", b.GetTrials()[0].GetPointParams())
	}
	if strings.Contains(b.GetRawProfileJson(), profTok) {
		t.Fatalf("GetBenchmark raw_profile_json leaked secret: %q", b.GetRawProfileJson())
	}

	listResp, err := svc.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{}))
	if err != nil || len(listResp.Msg.GetBenchmarks()) != 2 {
		t.Fatalf("ListBenchmarks = %v err=%v", listResp, err)
	}
	for _, r := range listResp.Msg.GetBenchmarks() {
		if r.GetParams()["env.HF_TOKEN"] != redact.Placeholder {
			t.Fatalf("ListBenchmarks leaked env.HF_TOKEN on %s: %v", r.GetId(), r.GetParams())
		}
	}

	// SanitizeComparison must also scrub ParamDiffs carrying raw secret values.
	rawCmp := bench.CompareRuns(base, cand)
	sanitizedCmp := bench.SanitizeComparison(rawCmp)
	for _, d := range sanitizedCmp.GetParamDiffs() {
		if d.GetKey() == "env.HF_TOKEN" && (d.GetBaseline() != redact.Placeholder || d.GetCandidate() != redact.Placeholder) {
			t.Fatalf("SanitizeComparison leaked ParamDiff: %+v", d)
		}
	}
	cmpResp, err := svc.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:  "bench-base",
		CandidateId: "bench-cand",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cmpResp.Msg.GetComparison().GetBaseline().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		cmpResp.Msg.GetComparison().GetCandidate().GetParams()["env.HF_TOKEN"] != redact.Placeholder {
		t.Fatalf("CompareBenchmarks leaked secrets: %+v", cmpResp.Msg.GetComparison())
	}
}

type fakeHostProfileProbe struct{ res host.Result }

func (fakeHostProfileProbe) ID() string               { return "fake" }
func (fakeHostProfileProbe) Description() string      { return "fake" }
func (fakeHostProfileProbe) Runs(string, string) bool { return true }
func (p fakeHostProfileProbe) Run(context.Context) host.Result {
	return p.res
}

func TestRPCWave4TelemetryCompactAndFieldSelection(t *testing.T) {
	ctx := context.Background()
	database := openDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr := &bench.Manager{DB: database, Events: events.New(), Log: log}
	benchSvc := NewBenchmarkService(mgr)

	base := &v1.BenchmarkRun{
		Id: "b1", Name: "base", State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params:  map[string]string{"n_ubatch": "256"},
		Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 40},
		Trials:  []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 40}},
		Hardware: &v1.BenchmarkHardwareSummary{
			PhaseSpans: []*v1.BenchmarkPhaseSpan{
				{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, StartOffsetMs: 0, EndOffsetMs: 500},
				{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, StartOffsetMs: 500, EndOffsetMs: 2500},
			},
		},
		CreatedAt: timestamppb.Now(),
	}
	cand := &v1.BenchmarkRun{
		Id: "b2", Name: "cand", State: v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params:    map[string]string{"n_ubatch": "512"},
		Summary:   &v1.BenchmarkSummary{DecodeTokensPerSecond: 80},
		Trials:    []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 80}},
		CreatedAt: timestamppb.Now(),
	}
	_ = database.PutBenchmark(ctx, base)
	_ = database.PutBenchmark(ctx, cand)

	var samples []*v1.BenchmarkTelemetrySample
	for i := range 20 {
		ph := v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE
		if i < 4 {
			ph = v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING
		}
		samples = append(samples, &v1.BenchmarkTelemetrySample{
			TimestampMs: int64(1000 + i*100),
			OffsetMs:    uint64(i * 100),
			Phase:       ph,
			Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: float64(50 + i)}},
		})
	}
	if err := database.PutBenchmarkTelemetry(ctx, "b1", samples); err != nil {
		t.Fatal(err)
	}

	// GetBenchmarkTelemetry downsampling and phase filter.
	telResp, err := benchSvc.GetBenchmarkTelemetry(ctx, connect.NewRequest(&v1.GetBenchmarkTelemetryRequest{
		Id:        "b1",
		Phase:     v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
		MaxPoints: 5,
	}))
	if err != nil {
		t.Fatalf("GetBenchmarkTelemetry: %v", err)
	}
	if telResp.Msg.GetTotalSamples() != 16 || len(telResp.Msg.GetSamples()) != 5 || !telResp.Msg.GetDownsampled() || len(telResp.Msg.GetPhaseSpans()) != 1 {
		t.Fatalf("GetBenchmarkTelemetry unexpected: total=%d len=%d ds=%v spans=%d",
			telResp.Msg.GetTotalSamples(), len(telResp.Msg.GetSamples()), telResp.Msg.GetDownsampled(), len(telResp.Msg.GetPhaseSpans()))
	}
	if _, err := benchSvc.GetBenchmarkTelemetry(ctx, connect.NewRequest(&v1.GetBenchmarkTelemetryRequest{Id: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown benchmark telemetry code = %v, want NotFound", connect.CodeOf(err))
	}

	// CompareBenchmarks compact + fields + invalid field error code.
	cmpResp, err := benchSvc.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:  "b1",
		CandidateId: "b2",
		Compact:     true,
		Fields:      []string{"summary", "param_diffs"},
	}))
	if err != nil {
		t.Fatalf("CompareBenchmarks compact/fields: %v", err)
	}
	if cmpResp.Msg.GetComparison().GetDecodeSpeedup() != 2.0 || cmpResp.Msg.GetComparison().GetBaseline() != nil || len(cmpResp.Msg.GetComparison().GetParamDiffs()) != 1 {
		t.Fatalf("CompareBenchmarks compact/fields unexpected: %+v", cmpResp.Msg.GetComparison())
	}
	if _, err := benchSvc.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId: "b1", CandidateId: "b2", Fields: []string{"invalid"},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("CompareBenchmarks invalid field code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	// HostService.GetProfile compact + fields + invalid field error code.
	prober := host.New([]host.Probe{fakeHostProfileProbe{res: host.Result{
		Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Numa: &v1.NumaTopology{
			AllowedCpus: []uint32{0, 1, 2, 3},
			Nodes:       []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
		},
		Memory:    &v1.MemorySubsystem{PopulatedDimms: 2, Dimms: []*v1.DimmInfo{{Locator: "A1"}}},
		Telemetry: &v1.TelemetryCapabilities{PerfAvailable: true},
	}}}, nil, time.Minute)
	hostSvc := NewHostService(prober, nil, nil, nil)

	profResp, err := hostSvc.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{
		Compact: true,
		Fields:  []string{"numa", "memory"},
	}))
	if err != nil {
		t.Fatalf("GetProfile compact/fields: %v", err)
	}
	prof := profResp.Msg.GetProfile()
	if prof.GetNuma() == nil || len(prof.GetNuma().GetAllowedCpus()) != 0 || prof.GetNuma().GetAllowedCpusRange() != "0-3" || len(prof.GetMemory().GetDimms()) != 0 || prof.GetTelemetry() != nil {
		t.Fatalf("GetProfile compact/fields unexpected: %+v", prof)
	}
	// Explicitly requesting "probes" with compact=true must retain probes.
	probesResp, err := hostSvc.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{
		Compact: true,
		Fields:  []string{"probes"},
	}))
	if err != nil {
		t.Fatalf("GetProfile compact fields=[probes]: %v", err)
	}
	if len(probesResp.Msg.GetProfile().GetProbes()) != 1 || probesResp.Msg.GetProfile().GetNuma() != nil {
		t.Fatalf("expected probes preserved when explicitly requested with compact=true, got %+v", probesResp.Msg.GetProfile())
	}
	if _, err := hostSvc.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{Fields: []string{"bogus"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetProfile invalid field code = %v, want InvalidArgument", connect.CodeOf(err))
	}
}

func TestRPCWave6PreviewCompareRankExport(t *testing.T) {
	ctx := context.Background()
	database := openDB(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := events.New()
	work := tasks.New(ctx, log, database, bus)

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer gwSrv.Close()

	mgr := &bench.Manager{
		DB:      database,
		Tasks:   work,
		Events:  bus,
		Gateway: stubGateway{srv: gwSrv},
		Log:     log,
	}
	svc := NewBenchmarkService(mgr)

	// 1. PreviewBenchmark (online route preview + validation error code).
	prevResp, err := svc.PreviewBenchmark(ctx, connect.NewRequest(&v1.PreviewBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target:   "fast-route",
			Uncached: true,
			Cases:    []*v1.BenchmarkPromptCase{{Name: "c1", Prompt: "hi", MaxTokens: 32, Repeats: 3}},
		},
	}))
	if err != nil {
		t.Fatalf("PreviewBenchmark: %v", err)
	}
	if prevResp.Msg.GetKind() != v1.BenchmarkKind_BENCHMARK_KIND_ONLINE || prevResp.Msg.GetTotalPoints() != 1 || prevResp.Msg.GetTotalRepetitions() != 3 {
		t.Fatalf("PreviewBenchmark unexpected: %+v", prevResp.Msg)
	}
	if _, err := svc.PreviewBenchmark(ctx, connect.NewRequest(&v1.PreviewBenchmarkRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("PreviewBenchmark empty code = %v, want InvalidArgument", connect.CodeOf(err))
	}

	// Seed two runs for smart compare, ranking, and bundle export.
	base := &v1.BenchmarkRun{
		Id:     "w6-base",
		Name:   "sweep-2pt",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:  v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params: map[string]string{"n_ubatch": "256,512", "env.HF_TOKEN": "hf_RPCExportSecret123456"},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128/n_ubatch=256",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				VramHeadroomBytes:     4 << 30,
				DecodeTokensPerSecond: 80,
				SamplesTps:            []float64{79.5, 80.0, 80.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 80, Median: 80, Min: 79.5, Max: 80.5, Stddev: 0.5, Cv: 0.00625},
				PointParams:           map[string]string{"n_ubatch": "256"},
				AffinityReport:        &v1.AffinityReport{Achieved: true},
			},
			{
				Name:                  "tg128/n_ubatch=512",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				VramHeadroomBytes:     2 << 30,
				DecodeTokensPerSecond: 100,
				SamplesTps:            []float64{99.5, 100.0, 100.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 100, Median: 100, Min: 99.5, Max: 100.5, Stddev: 0.5, Cv: 0.005},
				PointParams:           map[string]string{"n_ubatch": "512"},
				AffinityReport:        &v1.AffinityReport{Achieved: true},
			},
		},
		CreatedAt: timestamppb.Now(),
	}
	cand := &v1.BenchmarkRun{
		Id:     "w6-cand",
		Name:   "single-512",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:  v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Params: map[string]string{"n_ubatch": "512"},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128",
				CompletionTokens:      128,
				ContextCapacity:       4096,
				VramHeadroomBytes:     2 << 30,
				DecodeTokensPerSecond: 120,
				SamplesTps:            []float64{119.5, 120.0, 120.5},
				DecodeStats:           &v1.BenchmarkSampleStats{Count: 3, Mean: 120, Median: 120, Min: 119.5, Max: 120.5, Stddev: 0.5, Cv: 0.00417},
			},
		},
		CreatedAt: timestamppb.Now(),
	}
	if err := database.PutBenchmark(ctx, base); err != nil {
		t.Fatal(err)
	}
	if err := database.PutBenchmark(ctx, cand); err != nil {
		t.Fatal(err)
	}

	// 2. CompareBenchmarks with baseline_filter matches ubatch=512 cleanly without unmatched trials.
	cmpResp, err := svc.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:     "w6-base",
		CandidateId:    "w6-cand",
		BaselineFilter: map[string]string{"ubatch": "512"},
	}))
	if err != nil {
		t.Fatalf("CompareBenchmarks filtered: %v", err)
	}
	cmp := cmpResp.Msg.GetComparison()
	if !cmp.GetComparable() || cmp.GetInconclusive() || cmp.GetMatchedTrialCount() != 1 || len(cmp.GetUnmatchedBaselineTrials()) != 0 {
		t.Fatalf("filtered comparison = %+v", cmp)
	}
	if cmp.GetDecodeSpeedup() < 1.19 || cmp.GetDecodeSpeedup() > 1.21 {
		t.Fatalf("decode_speedup = %v, want 1.2", cmp.GetDecodeSpeedup())
	}

	// 3. RankBenchmarks across both runs with VRAM headroom constraint.
	rankResp, err := svc.RankBenchmarks(ctx, connect.NewRequest(&v1.RankBenchmarksRequest{
		BenchmarkIds: []string{"w6-base", "w6-cand"},
		Objective:    v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS,
		Constraints: &v1.BenchmarkRankConstraints{
			MinVramHeadroomBytes: 3 << 30,
		},
		IncludeRejected: true,
	}))
	if err != nil {
		t.Fatalf("RankBenchmarks: %v", err)
	}
	if len(rankResp.Msg.GetRanked()) != 1 || rankResp.Msg.GetRanked()[0].GetConfigKey() != "ubatch=256" || len(rankResp.Msg.GetRejected()) != 2 {
		t.Fatalf("RankBenchmarks = %+v", rankResp.Msg)
	}
	if _, err := svc.RankBenchmarks(ctx, connect.NewRequest(&v1.RankBenchmarksRequest{BenchmarkIds: []string{"missing"}})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("RankBenchmarks missing code = %v, want NotFound", connect.CodeOf(err))
	}

	// 4. ExportBenchmark JSON and ZIP with redaction.
	expJSON, err := svc.ExportBenchmark(ctx, connect.NewRequest(&v1.ExportBenchmarkRequest{
		Id:            "w6-base",
		CompareWithId: "w6-cand",
		Format:        v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON,
	}))
	if err != nil {
		t.Fatalf("ExportBenchmark JSON: %v", err)
	}
	if expJSON.Msg.GetContentType() != "application/json" || expJSON.Msg.GetSha256() == "" || strings.Contains(string(expJSON.Msg.GetData()), "hf_RPCExportSecret123456") {
		t.Fatalf("ExportBenchmark JSON unexpected or leaked secret")
	}
	expZIP, err := svc.ExportBenchmark(ctx, connect.NewRequest(&v1.ExportBenchmarkRequest{
		Id:     "w6-base",
		Format: v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP,
	}))
	if err != nil {
		t.Fatalf("ExportBenchmark ZIP: %v", err)
	}
	if expZIP.Msg.GetContentType() != "application/zip" || expZIP.Msg.GetSizeBytes() == 0 {
		t.Fatalf("ExportBenchmark ZIP unexpected: %s (%d bytes)", expZIP.Msg.GetContentType(), expZIP.Msg.GetSizeBytes())
	}
	if _, err := svc.ExportBenchmark(ctx, connect.NewRequest(&v1.ExportBenchmarkRequest{Id: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ExportBenchmark missing code = %v, want NotFound", connect.CodeOf(err))
	}
}
