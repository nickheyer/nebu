package bench

import (
	"testing"
	"time"

	"github.com/nickheyer/nebu/pkg/affinity"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

func TestResidencyTrackerRetainsPeakRSSOverTeardown(t *testing.T) {
	const gib = uint64(1 << 30)
	const mib = uint64(1 << 20)

	plan := &affinity.Plan{
		Requested: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		},
		TargetNodes:  []uint32{0},
		TargetCPUs:   []uint32{0, 1, 2, 3},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  true,
	}

	// Simulate startup -> steady-state peak -> slight remote dip -> pre-exit teardown (851 MiB).
	samples := []affinity.Observed{
		{
			CPUs:         "0-3",
			MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{
				{Node: 0, Bytes: 400 * mib, AnonBytes: 350 * mib, FileBytes: 50 * mib},
				{Node: 1, Bytes: 200 * mib, AnonBytes: 0, FileBytes: 200 * mib}, // 66.7% local during early warmup (<50% peak)
			},
		},
		{
			CPUs:         "0-3",
			MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{
				{Node: 0, Bytes: 158 * gib, AnonBytes: 158 * gib},
				{Node: 1, Bytes: 2 * gib, FileBytes: 2 * gib}, // 98.75% local at 160 GiB peak
			},
		},
		{
			CPUs:         "0-3",
			MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{
				{Node: 0, Bytes: 144 * gib, AnonBytes: 144 * gib},
				{Node: 1, Bytes: 6 * gib, FileBytes: 6 * gib}, // 96.0% local at 150 GiB (>= 50% peak)
			},
		},
		{
			CPUs:         "0-3",
			MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{
				{Node: 0, Bytes: 765 * mib, AnonBytes: 764 * mib, FileBytes: 1 * mib},
				{Node: 1, Bytes: 86 * mib, FileBytes: 86 * mib}, // 89.9% local teardown tail (<50% peak)
			},
		},
	}

	idx := 0
	tracker := startResidencyTracker(plan, func(int) affinity.Observed {
		if idx < len(samples) {
			obs := samples[idx]
			idx++
			return obs
		}
		return samples[len(samples)-1]
	}, 4242, time.Hour)
	// Inject remaining samples deterministically without sleeping on the ticker.
	for idx < len(samples) {
		tracker.record(samples[idx])
		idx++
	}

	report := tracker.stopAndEvaluate(affinity.Applied{CPU: true, Memory: true})
	if report == nil {
		t.Fatal("expected non-nil AffinityReport")
	}
	if report.GetResidencySamples() != 4 {
		t.Fatalf("residency_samples = %d, want 4", report.GetResidencySamples())
	}
	wantPeak := 160 * gib
	if report.GetPeakRssBytes() != wantPeak {
		t.Fatalf("peak_rss_bytes = %d, want %d (must retain peak over 851 MiB teardown)", report.GetPeakRssBytes(), wantPeak)
	}
	wantPeakLocal := float64(158) / float64(160)
	if !almostEqual(report.GetPeakRssLocalRatio(), wantPeakLocal, 1e-6) {
		t.Fatalf("peak_rss_local_ratio = %v, want %v", report.GetPeakRssLocalRatio(), wantPeakLocal)
	}
	if !almostEqual(report.GetLocalMemoryRatio(), wantPeakLocal, 1e-6) {
		t.Fatalf("local_memory_ratio = %v, want peak ratio %v", report.GetLocalMemoryRatio(), wantPeakLocal)
	}
	if !report.GetAchieved() {
		t.Fatalf("expected achieved = true at 98.75%% peak locality, warnings = %v", report.GetWarnings())
	}
	wantMinAfterWarmup := float64(144) / float64(150)
	if !almostEqual(report.GetMinLocalRatioAfterWarmup(), wantMinAfterWarmup, 1e-6) {
		t.Fatalf("min_local_ratio_after_warmup = %v, want %v (ignoring <50%% warmup/teardown samples)", report.GetMinLocalRatioAfterWarmup(), wantMinAfterWarmup)
	}
	if len(report.GetPeakRssMemoryNodes()) != 2 || report.GetPeakRssMemoryNodes()[0].GetBytes() != 158*gib {
		t.Fatalf("unexpected peak_rss_memory_nodes: %+v", report.GetPeakRssMemoryNodes())
	}
}
