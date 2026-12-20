package services

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/nebu/internal/bench"
	"github.com/nickheyer/nebu/internal/gateway"
	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/events"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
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
