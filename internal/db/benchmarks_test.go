package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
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

func TestBenchmarkTelemetryPersistenceFilterAndCascade(t *testing.T) {
	ctx := context.Background()
	d, err := Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	run := &v1.BenchmarkRun{
		Id:        "bench-tel-1",
		Name:      "telemetry-test",
		Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
		State:     v1.BenchmarkState_BENCHMARK_STATE_RUNNING,
		CreatedAt: timestamppb.Now(),
	}
	if err := d.PutBenchmark(ctx, run); err != nil {
		t.Fatal(err)
	}

	samples := []*v1.BenchmarkTelemetrySample{
		{
			TimestampMs: 1000, OffsetMs: 0,
			Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING,
			Gpus: []*v1.GpuTelemetrySample{
				{DeviceId: "gpu0", DeviceIndex: 0, GpuUtilPct: 5, PowerWatts: 50, Pstate: "P8"},
				{DeviceId: "gpu1", DeviceIndex: 1, GpuUtilPct: 2, PowerWatts: 40, Pstate: "P8"},
			},
		},
		{
			TimestampMs: 1500, OffsetMs: 500,
			Phase:     v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
			TrialName: "decode-128",
			Gpus: []*v1.GpuTelemetrySample{
				{DeviceId: "gpu0", DeviceIndex: 0, GpuUtilPct: 92, PowerWatts: 410, Pstate: "P0", PcieGen: 5, PcieWidth: 16},
				{DeviceId: "gpu1", DeviceIndex: 1, GpuUtilPct: 88, PowerWatts: 390, Pstate: "P0", PcieGen: 5, PcieWidth: 16},
			},
			Cpu: &v1.CpuTelemetrySample{UtilPct: 45, FreqMhz: 4200, RssBytes: 8 << 30},
		},
	}
	if err := d.PutBenchmarkTelemetry(ctx, run.GetId(), samples); err != nil {
		t.Fatal(err)
	}

	// Updating the parent benchmark record via PutBenchmark must NOT trigger ON DELETE CASCADE.
	run.State = v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED
	run.FinishedAt = timestamppb.Now()
	if err := d.PutBenchmark(ctx, run); err != nil {
		t.Fatal(err)
	}

	all, err := d.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, "")
	if err != nil || len(all) != 2 {
		t.Fatalf("ListBenchmarkTelemetry all = len %d err=%v, want 2", len(all), err)
	}
	if all[1].GetCpu().GetFreqMhz() != 4200 || all[1].GetGpus()[0].GetPowerWatts() != 410 {
		t.Fatalf("unexpected sample[1]: %+v", all[1])
	}

	decodeOnly, err := d.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, "gpu1")
	if err != nil || len(decodeOnly) != 1 || len(decodeOnly[0].GetGpus()) != 1 || decodeOnly[0].GetGpus()[0].GetDeviceId() != "gpu1" {
		t.Fatalf("ListBenchmarkTelemetry filtered = %+v err=%v", decodeOnly, err)
	}

	// Filtering by a non-existent device omits GPU-only samples (loading sample has no CPU) while retaining CPU-bearing samples.
	missDev, err := d.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, "gpu99")
	if err != nil || len(missDev) != 1 || missDev[0].GetCpu() == nil || len(missDev[0].GetGpus()) != 0 {
		t.Fatalf("ListBenchmarkTelemetry unknown device should omit GPU-only samples: %+v err=%v", missDev, err)
	}

	// Index fallback matching ("gpu0" / "0") works even when DeviceId is empty.
	if err := d.PutBenchmarkTelemetry(ctx, run.GetId(), []*v1.BenchmarkTelemetrySample{
		{TimestampMs: 2000, OffsetMs: 0, Gpus: []*v1.GpuTelemetrySample{{DeviceIndex: 0, PowerWatts: 200}}},
		{TimestampMs: 2500, OffsetMs: 500, Gpus: []*v1.GpuTelemetrySample{{DeviceIndex: 1, PowerWatts: 300}}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, filt := range []string{"0", "gpu0"} {
		got, err := d.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, filt)
		if err != nil || len(got) != 1 || len(got[0].GetGpus()) != 1 || got[0].GetGpus()[0].GetDeviceIndex() != 0 {
			t.Fatalf("ListBenchmarkTelemetry device=%q = %+v err=%v", filt, got, err)
		}
	}

	// Deleting the benchmark cascades telemetry removal.
	if _, err := d.DeleteBenchmark(ctx, run.GetId()); err != nil {
		t.Fatal(err)
	}
	afterDel, err := d.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, "")
	if err != nil || len(afterDel) != 0 {
		t.Fatalf("expected telemetry cascade-deleted, got %d samples err=%v", len(afterDel), err)
	}
}
