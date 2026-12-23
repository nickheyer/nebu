package bench

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return database
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestManagerRecoverListDeleteCompare(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	bus := events.New()
	sub := bus.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_BENCHMARK})

	m := &Manager{
		DB:     database,
		Tasks:  tasks.New(ctx, discardLogger(), database, bus),
		Events: bus,
		Log:    discardLogger(),
	}

	baseTime := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	runs := []*v1.BenchmarkRun{
		{
			Id:        "b1",
			Name:      "stale-running",
			Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
			State:     v1.BenchmarkState_BENCHMARK_STATE_RUNNING,
			SlotId:    "slot-a",
			InstallId: "inst-1",
			CreatedAt: timestamppb.New(baseTime),
		},
		{
			Id:          "b2",
			Name:        "baseline-sweep",
			Kind:        v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			SlotId:      "slot-a",
			InstallId:   "inst-1",
			BuildCommit: "aaa",
			Params:      map[string]string{"n_ubatch": "256"},
			Summary:     &v1.BenchmarkSummary{DecodeTokensPerSecond: 50, MsPerToken: 20},
			CreatedAt:   timestamppb.New(baseTime.Add(time.Minute)),
		},
		{
			Id:          "b3",
			Name:        "candidate-sweep",
			Kind:        v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			SlotId:      "slot-b",
			InstallId:   "inst-2",
			BuildCommit: "bbb",
			Params:      map[string]string{"n_ubatch": "512"},
			Summary:     &v1.BenchmarkSummary{DecodeTokensPerSecond: 75, MsPerToken: 13.333333},
			CreatedAt:   timestamppb.New(baseTime.Add(2 * time.Minute)),
		},
	}
	for _, r := range runs {
		if err := database.PutBenchmark(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	// Recover transitions b1 from RUNNING to FAILED.
	if err := m.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	b1, err := m.Get(ctx, "b1")
	if err != nil {
		t.Fatal(err)
	}
	if b1.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED || b1.GetFinishedAt() == nil {
		t.Fatalf("recovered b1 = %+v", b1)
	}

	// Get unknown returns ErrUnknownBenchmark.
	if _, err := m.Get(ctx, "missing"); !errors.Is(err, ErrUnknownBenchmark) {
		t.Fatalf("Get(missing) = %v, want ErrUnknownBenchmark", err)
	}

	// List pagination newest first: b3, b2, b1.
	page1, cursor1, err := m.List(ctx, &v1.ListBenchmarksRequest{Limit: 2})
	if err != nil || len(page1) != 2 || page1[0].GetId() != "b3" || page1[1].GetId() != "b2" || cursor1 != "2" {
		t.Fatalf("page1 = %v cursor=%q err=%v", page1, cursor1, err)
	}
	page2, cursor2, err := m.List(ctx, &v1.ListBenchmarksRequest{Cursor: cursor1, Limit: 2})
	if err != nil || len(page2) != 1 || page2[0].GetId() != "b1" || cursor2 != "" {
		t.Fatalf("page2 = %v cursor=%q err=%v", page2, cursor2, err)
	}

	// Invalid cursor fails with ErrBenchmark.
	if _, _, err := m.List(ctx, &v1.ListBenchmarksRequest{Cursor: "not-a-number"}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("invalid cursor err = %v, want ErrBenchmark", err)
	}

	// Filter by slot_id + kind.
	filtered, _, err := m.List(ctx, &v1.ListBenchmarksRequest{SlotId: "slot-a", Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE})
	if err != nil || len(filtered) != 1 || filtered[0].GetId() != "b2" {
		t.Fatalf("filtered = %v err=%v", filtered, err)
	}

	// Compare b2 vs b3.
	cmp, err := m.Compare(ctx, "b2", "b3")
	if err != nil {
		t.Fatal(err)
	}
	if !almostEqual(cmp.GetDecodeSpeedup(), 1.5, 1e-6) || !cmp.GetInstallChanged() {
		t.Fatalf("compare = %+v", cmp)
	}
	if _, err := m.Compare(ctx, "b2", "missing"); !errors.Is(err, ErrUnknownBenchmark) {
		t.Fatalf("Compare missing = %v, want ErrUnknownBenchmark", err)
	}

	// Delete refuses currently running benchmark.
	running := &v1.BenchmarkRun{Id: "b4", Name: "live", State: v1.BenchmarkState_BENCHMARK_STATE_RUNNING, CreatedAt: timestamppb.Now()}
	if err := database.PutBenchmark(ctx, running); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Delete(ctx, "b4"); !errors.Is(err, ErrBenchmarkBusy) {
		t.Fatalf("Delete(running) = %v, want ErrBenchmarkBusy", err)
	}

	// Delete succeeds on completed benchmark and publishes DELETED event.
	deleted, err := m.Delete(ctx, "b1")
	if err != nil || deleted.GetId() != "b1" {
		t.Fatalf("Delete(b1) = %v, %v", deleted, err)
	}
	select {
	case ev := <-sub.Events():
		if ev.GetKind() != v1.EventKind_EVENT_KIND_BENCHMARK || ev.GetAction() != v1.EventAction_EVENT_ACTION_DELETED || ev.GetId() != "b1" {
			t.Fatalf("unexpected delete event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DELETED benchmark event")
	}
	if _, err := m.Get(ctx, "b1"); !errors.Is(err, ErrUnknownBenchmark) {
		t.Fatalf("Get after delete = %v, want ErrUnknownBenchmark", err)
	}
}
