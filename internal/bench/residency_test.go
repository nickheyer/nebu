package bench

import (
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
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
	// Even-length post-warmup slice [150 GiB, 160 GiB] tie-breaks toward the later sample (160 GiB).
	if report.GetSteadyStateRssBytes() != 160*gib {
		t.Fatalf("steady_state_rss_bytes = %d, want %d", report.GetSteadyStateRssBytes(), 160*gib)
	}
}

func TestResidencySteadyStateVsPeakTransientSpike(t *testing.T) {
	const gib = uint64(1 << 30)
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

	t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	tracker := &residencyTracker{
		plan:      plan,
		targetSet: map[uint32]bool{0: true},
		done:      make(chan struct{}),
	}
	// Early ramp (<50% of peak), transient load spike (20 GiB, 70% local), steady-state (12 GiB, 99% local x3).
	tracker.recordAt(t0, affinity.Observed{
		CPUs: "0-3", MemoryPolicy: "bind:0",
		MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 1 * gib}, {Node: 1, Bytes: 1 * gib}},
	})
	tracker.recordAt(t0.Add(time.Second), affinity.Observed{
		CPUs: "0-3", MemoryPolicy: "bind:0",
		MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 14 * gib}, {Node: 1, Bytes: 6 * gib}},
	})
	for i := 2; i <= 4; i++ {
		tracker.recordAt(t0.Add(time.Duration(i)*time.Second), affinity.Observed{
			CPUs: "0-3", MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 11880 << 20}, {Node: 1, Bytes: 120 << 20}},
		})
	}

	report := tracker.stopAndEvaluate(affinity.Applied{CPU: true, Memory: true})
	if report == nil {
		t.Fatal("expected non-nil AffinityReport")
	}
	if report.GetPeakRssBytes() != 20*gib {
		t.Fatalf("peak_rss_bytes = %d, want %d", report.GetPeakRssBytes(), 20*gib)
	}
	if !almostEqual(report.GetPeakRssLocalRatio(), 0.70, 1e-6) {
		t.Fatalf("peak_rss_local_ratio = %v, want 0.70", report.GetPeakRssLocalRatio())
	}
	wantSteady := uint64(12000) << 20
	if report.GetSteadyStateRssBytes() != wantSteady {
		t.Fatalf("steady_state_rss_bytes = %d, want %d", report.GetSteadyStateRssBytes(), wantSteady)
	}
	if !almostEqual(report.GetSteadyStateLocalRatio(), 0.99, 1e-6) {
		t.Fatalf("steady_state_local_ratio = %v, want 0.99", report.GetSteadyStateLocalRatio())
	}
	if len(report.GetSteadyStateMemoryNodes()) != 2 || report.GetSteadyStateMemoryNodes()[0].GetBytes() != (11880<<20) {
		t.Fatalf("steady_state_memory_nodes = %+v", report.GetSteadyStateMemoryNodes())
	}
	if len(report.GetPeakRssMemoryNodes()) != 2 || report.GetPeakRssMemoryNodes()[0].GetBytes() != 14*gib {
		t.Fatalf("peak_rss_memory_nodes = %+v", report.GetPeakRssMemoryNodes())
	}
}

func TestResidencyUnpinnedBaselineTracking(t *testing.T) {
	const gib = uint64(1 << 30)
	obs := affinity.Observed{
		CPUs:         "0-31",
		MemoryPolicy: "default",
		MemoryNodes: []*v1.NumaMemory{
			{Node: 0, Bytes: 10 * gib, AnonBytes: 8 * gib, FileBytes: 2 * gib},
			{Node: 1, Bytes: 6 * gib, AnonBytes: 6 * gib},
		},
	}
	tracker := startResidencyTracker(nil, func(int) affinity.Observed { return obs }, 1234, time.Hour)
	if tracker == nil {
		t.Fatal("expected non-nil tracker for unpinned baseline")
	}
	tracker.record(obs)
	report := tracker.stopAndEvaluate(affinity.Applied{})
	if report == nil {
		t.Fatal("expected non-nil baseline AffinityReport")
	}
	if !report.GetAchieved() {
		t.Fatalf("baseline report achieved = false, want true (warnings=%v)", report.GetWarnings())
	}
	if report.GetPeakRssBytes() != 16*gib || report.GetSteadyStateRssBytes() != 16*gib {
		t.Fatalf("baseline peak=%d steady=%d, want 16 GiB", report.GetPeakRssBytes(), report.GetSteadyStateRssBytes())
	}
	if len(report.GetMemoryNodes()) != 2 || len(report.GetSteadyStateMemoryNodes()) != 2 {
		t.Fatalf("expected 2 NUMA nodes in baseline report: %+v", report)
	}
}

func TestResidencyPrematureTinyAndFastExitGuard(t *testing.T) {
	const mib = uint64(1 << 20)
	const gib = uint64(1 << 30)

	plan := &affinity.Plan{
		Requested: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		},
		TargetNodes:  []uint32{0},
		TargetCPUs:   []uint32{0, 1},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  true,
	}

	t.Run("tiny RSS below 64 MiB does not mark achieved false", func(t *testing.T) {
		tr := &residencyTracker{plan: plan, targetSet: map[uint32]bool{0: true}, done: make(chan struct{})}
		for range 3 {
			tr.record(affinity.Observed{
				CPUs: "0-1", MemoryPolicy: "bind:0",
				MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 4 * mib}, {Node: 1, Bytes: 6 * mib}},
			})
		}
		rep := tr.stopAndEvaluate(affinity.Applied{CPU: true, Memory: true})
		if !rep.GetAchieved() {
			t.Fatalf("expected achieved=true for tiny RSS (10 MiB < 64 MiB), got warnings=%v", rep.GetWarnings())
		}
		if len(rep.GetWarnings()) == 0 || rep.GetDetail() == "" {
			t.Fatalf("expected explanatory warning/detail for tiny RSS, got %+v", rep)
		}
	})

	t.Run("single sample fast exit does not mark achieved false", func(t *testing.T) {
		tr := &residencyTracker{plan: plan, targetSet: map[uint32]bool{0: true}, done: make(chan struct{})}
		tr.record(affinity.Observed{
			CPUs: "0-1", MemoryPolicy: "bind:0",
			MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 4 * gib}, {Node: 1, Bytes: 6 * gib}},
		})
		rep := tr.stopAndEvaluate(affinity.Applied{CPU: true, Memory: true})
		if !rep.GetAchieved() {
			t.Fatalf("expected achieved=true on single sample before steady state, got warnings=%v", rep.GetWarnings())
		}
		if len(rep.GetWarnings()) == 0 {
			t.Fatal("expected explanatory warning on single-sample early exit")
		}
	})

	t.Run("policy not applied still marks achieved false", func(t *testing.T) {
		tr := &residencyTracker{plan: plan, targetSet: map[uint32]bool{0: true}, done: make(chan struct{})}
		tr.record(affinity.Observed{
			CPUs: "0-1",
			MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 4 * mib}, {Node: 1, Bytes: 6 * mib}},
		})
		rep := tr.stopAndEvaluate(affinity.Applied{CPU: true, Memory: false})
		if rep.GetAchieved() {
			t.Fatal("expected achieved=false when memory policy was not applied")
		}
	})
}

func TestResidencySnapshotWindow(t *testing.T) {
	const gib = uint64(1 << 30)
	plan := &affinity.Plan{
		Requested:   &v1.Affinity{MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND},
		TargetNodes: []uint32{0},
		ApplyMemory: true,
	}
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	tr := &residencyTracker{plan: plan, targetSet: map[uint32]bool{0: true}, done: make(chan struct{})}

	tr.recordAt(base, affinity.Observed{MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 10 * gib}}})
	tr.recordAt(base.Add(2*time.Second), affinity.Observed{MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 20 * gib}}})
	tr.recordAt(base.Add(3*time.Second), affinity.Observed{MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 24 * gib}}})
	tr.recordAt(base.Add(10*time.Second), affinity.Observed{MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: 50 * gib}}})

	win := tr.snapshotWindow(base.Add(1*time.Second), base.Add(5*time.Second), affinity.Applied{Memory: true})
	if win == nil {
		t.Fatal("expected non-nil window snapshot")
	}
	if win.GetResidencySamples() != 2 {
		t.Fatalf("window residency_samples = %d, want 2", win.GetResidencySamples())
	}
	if win.GetPeakRssBytes() != 24*gib {
		t.Fatalf("window peak_rss_bytes = %d, want 24 GiB (must exclude 50 GiB sample outside window)", win.GetPeakRssBytes())
	}
	// Even-length post-warmup slice [20 GiB, 24 GiB] tie-breaks toward the later sample (24 GiB).
	if win.GetSteadyStateRssBytes() != 24*gib {
		t.Fatalf("window steady_state_rss_bytes = %d, want 24 GiB", win.GetSteadyStateRssBytes())
	}
}

func TestResidencySteadyStateTieBreakAndThinningPreservesPeakAndCount(t *testing.T) {
	const gib = uint64(1 << 30)
	base := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	// Even-length same-RSS slice must tie-break toward the later observation.
	steady := selectSteadyStateSample([]residencySample{
		{at: base, totalBytes: 10 * gib, localRatio: 0.70},
		{at: base.Add(time.Second), totalBytes: 10 * gib, localRatio: 0.95},
	})
	if steady.localRatio != 0.95 {
		t.Fatalf("even-length tie-break picked localRatio=%v, want 0.95 (later sample)", steady.localRatio)
	}

	// thinResidencySamples must keep the higher-RSS sample from each thinned pair.
	thinned := thinResidencySamples([]residencySample{
		{at: base, totalBytes: 4 * gib},
		{at: base.Add(1 * time.Second), totalBytes: 30 * gib}, // peak at odd index
		{at: base.Add(2 * time.Second), totalBytes: 12 * gib},
		{at: base.Add(3 * time.Second), totalBytes: 8 * gib},
		{at: base.Add(4 * time.Second), totalBytes: 6 * gib},
	})
	if len(thinned) != 3 || thinned[0].totalBytes != 30*gib || thinned[1].totalBytes != 12*gib || thinned[2].totalBytes != 6*gib {
		t.Fatalf("thinned samples did not retain pair peaks: %+v", thinned)
	}

	// Recording > maxResidencySamples preserves totalObserved in report.ResidencySamples.
	tr := &residencyTracker{done: make(chan struct{})}
	totalToRecord := maxResidencySamples + 25
	for i := range totalToRecord {
		bytes := 2 * gib
		if i == 1 {
			bytes = 40 * gib // odd-index peak that must survive thinning
		}
		tr.recordAt(base.Add(time.Duration(i)*time.Millisecond), affinity.Observed{
			MemoryNodes: []*v1.NumaMemory{{Node: 0, Bytes: bytes}},
		})
	}
	rep := tr.stopAndEvaluate(affinity.Applied{})
	if rep.GetResidencySamples() != uint32(totalToRecord) {
		t.Fatalf("residency_samples = %d, want %d", rep.GetResidencySamples(), totalToRecord)
	}
	if rep.GetPeakRssBytes() != 40*gib {
		t.Fatalf("peak_rss_bytes = %d, want 40 GiB", rep.GetPeakRssBytes())
	}
}
