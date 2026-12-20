package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestBenchmarksCRUDAndRecovery(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	t0 := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	r1 := &v1.BenchmarkRun{
		Id:          "bench-1",
		Name:        "chonk baseline",
		Kind:        v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
		State:       v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		SlotId:      "slot-chonk",
		InstallId:   "llamacpp-prod",
		Repo:        "Xylolabs/NemoChonk-Flash-422B",
		Group:       "MXFP4_MOE",
		RuntimeId:   "llamacpp",
		BuildCommit: "8f3abefc",
		Params:      map[string]string{"n_ubatch": "2048", "n_cpu_moe": "41"},
		Summary:     &v1.BenchmarkSummary{DecodeTokensPerSecond: 19.89, MsPerToken: 50.28, TrialsTotal: 1, TrialsSucceeded: 1},
		CreatedAt:   timestamppb.New(t0),
		FinishedAt:  timestamppb.New(t0.Add(time.Minute)),
	}
	r2 := &v1.BenchmarkRun{
		Id:        "bench-2",
		Name:      "chonk ubatch sweep",
		Kind:      v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:     v1.BenchmarkState_BENCHMARK_STATE_RUNNING,
		SlotId:    "slot-chonk",
		InstallId: "llamacpp-exp",
		Repo:      "Xylolabs/NemoChonk-Flash-422B",
		Group:     "MXFP4_MOE",
		RuntimeId: "llamacpp",
		CreatedAt: timestamppb.New(t0.Add(time.Hour)),
	}
	if err := d.PutBenchmark(ctx, r1); err != nil {
		t.Fatal(err)
	}
	if err := d.PutBenchmark(ctx, r2); err != nil {
		t.Fatal(err)
	}

	got, err := d.GetBenchmark(ctx, "bench-1")
	if err != nil || got.GetSummary().GetDecodeTokensPerSecond() != 19.89 || got.GetBuildCommit() != "8f3abefc" {
		t.Fatalf("get bench-1: %v %v", got, err)
	}

	all, err := d.ListBenchmarks(ctx, BenchmarkQuery{})
	if err != nil || len(all) != 2 || all[0].GetId() != "bench-2" || all[1].GetId() != "bench-1" {
		t.Fatalf("list all: %v %v", all, err)
	}
	filtered, err := d.ListBenchmarks(ctx, BenchmarkQuery{InstallID: "llamacpp-exp", Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE, Query: "ubatch"})
	if err != nil || len(filtered) != 1 || filtered[0].GetId() != "bench-2" {
		t.Fatalf("list filtered: %v %v", filtered, err)
	}

	n, err := d.FailUnfinishedBenchmarks(ctx)
	if err != nil || n != 1 {
		t.Fatalf("fail unfinished: %d %v", n, err)
	}
	recovered, err := d.GetBenchmark(ctx, "bench-2")
	if err != nil || recovered.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED || recovered.GetFinishedAt() == nil {
		t.Fatalf("recovered bench-2: %v %v", recovered, err)
	}

	deleted, err := d.DeleteBenchmark(ctx, "bench-1")
	if err != nil || !deleted {
		t.Fatalf("delete bench-1: %v %v", deleted, err)
	}
	if _, err := d.GetBenchmark(ctx, "bench-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}
