package bench

import (
	"math"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestCompareRunsFullDiff(t *testing.T) {
	baseline := &v1.BenchmarkRun{
		Id:          "base",
		InstallId:   "inst-1",
		BuildCommit: "abc1111",
		Params: map[string]string{
			"n_ctx":     "32768",
			"n_ubatch":  "512",
			"n_cpu_moe": "12",
			"unchanged": "same",
		},
		Affinity: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
			NumaNode:     "0",
		},
		Measurements: []*v1.Measurement{
			{Key: "device.weights", Bytes: 18 << 30},
			{Key: "device.used", Bytes: 20 << 30},
		},
		Summary: &v1.BenchmarkSummary{
			DecodeTokensPerSecond: 40.0,
			MsPerToken:            25.0,
			PromptTokensPerSecond: 1000.0,
		},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "decode-128",
				DecodeTokensPerSecond: 40.0,
				MsPerToken:            25.0,
				PromptTokensPerSecond: 800.0,
				TtftMs:                120.0,
				DraftAcceptanceRate:   0.60,
			},
			{
				Name:                  "prefill-1024",
				DecodeTokensPerSecond: 30.0,
				PromptTokensPerSecond: 1200.0,
				TtftMs:                900.0,
			},
			{
				Name:                  "baseline-only",
				DecodeTokensPerSecond: 20.0,
			},
		},
	}

	candidate := &v1.BenchmarkRun{
		Id:          "cand",
		InstallId:   "inst-1",
		BuildCommit: "def2222",
		Params: map[string]string{
			"n_ctx":         "32768",
			"n_ubatch":      "1024",
			"moe_cache_mib": "2048",
			"unchanged":     "same",
		},
		Affinity: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_ALL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE,
			NumaNode:     "0-1",
		},
		Measurements: []*v1.Measurement{
			{Key: "device.used", Bytes: 22 << 30},
		},
		Summary: &v1.BenchmarkSummary{
			DecodeTokensPerSecond: 50.0,
			MsPerToken:            20.0,
			PromptTokensPerSecond: 1500.0,
		},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "prefill-1024",
				DecodeTokensPerSecond: 45.0,
				PromptTokensPerSecond: 1800.0,
				TtftMs:                600.0,
			},
			{
				Name:                  "decode-128",
				DecodeTokensPerSecond: 50.0,
				MsPerToken:            20.0,
				PromptTokensPerSecond: 1000.0,
				TtftMs:                95.0,
				DraftAcceptanceRate:   0.75,
			},
			{
				Name:                  "candidate-only",
				DecodeTokensPerSecond: 99.0,
			},
		},
	}

	cmp := CompareRuns(baseline, candidate)

	// Headline deltas are computed strictly over the 2 matched comparable trials (decode-128 & prefill-1024),
	// excluding baseline-only and candidate-only rather than comparing raw run-level aggregates.
	wantDecodeSpeedup := ((50.0 + 45.0) / 2.0) / ((40.0 + 30.0) / 2.0)
	if !almostEqual(cmp.GetDecodeSpeedup(), wantDecodeSpeedup, 1e-6) {
		t.Fatalf("decode_speedup = %v, want %v", cmp.GetDecodeSpeedup(), wantDecodeSpeedup)
	}
	wantMsDelta := ((20.0 + 1000.0/45.0) / 2.0) - ((25.0 + 1000.0/30.0) / 2.0)
	if !almostEqual(cmp.GetMsPerTokenDelta(), wantMsDelta, 1e-6) {
		t.Fatalf("ms_per_token_delta = %v, want %v", cmp.GetMsPerTokenDelta(), wantMsDelta)
	}
	wantPromptSpeedup := ((1000.0 + 1800.0) / 2.0) / ((800.0 + 1200.0) / 2.0)
	if !almostEqual(cmp.GetPromptSpeedup(), wantPromptSpeedup, 1e-6) {
		t.Fatalf("prompt_speedup = %v, want %v", cmp.GetPromptSpeedup(), wantPromptSpeedup)
	}
	if !cmp.GetComparable() || cmp.GetMatchedTrialCount() != 2 {
		t.Fatalf("comparable=%v matched=%d, want true / 2", cmp.GetComparable(), cmp.GetMatchedTrialCount())
	}
	if len(cmp.GetUnmatchedBaselineTrials()) != 1 || cmp.GetUnmatchedBaselineTrials()[0] != "baseline-only" {
		t.Fatalf("unmatched_baseline_trials = %v", cmp.GetUnmatchedBaselineTrials())
	}
	if len(cmp.GetUnmatchedCandidateTrials()) != 1 || cmp.GetUnmatchedCandidateTrials()[0] != "candidate-only" {
		t.Fatalf("unmatched_candidate_trials = %v", cmp.GetUnmatchedCandidateTrials())
	}
	if wantVRAM := int64(2 << 30); cmp.GetDeviceVramDeltaBytes() != wantVRAM {
		t.Fatalf("device_vram_delta_bytes = %d, want %d", cmp.GetDeviceVramDeltaBytes(), wantVRAM)
	}
	if !cmp.GetInstallChanged() {
		t.Fatal("expected install_changed = true when build_commit changed")
	}
	if !cmp.GetAffinityChanged() {
		t.Fatal("expected affinity_changed = true")
	}

	// ParamDiffs must be sorted lexicographically by key.
	wantDiffs := []struct{ k, b, c string }{
		{"moe_cache_mib", "", "2048"},
		{"n_cpu_moe", "12", ""},
		{"n_ubatch", "512", "1024"},
	}
	if len(cmp.GetParamDiffs()) != len(wantDiffs) {
		t.Fatalf("param_diffs = %+v, want %d items", cmp.GetParamDiffs(), len(wantDiffs))
	}
	for i, w := range wantDiffs {
		got := cmp.GetParamDiffs()[i]
		if got.GetKey() != w.k || got.GetBaseline() != w.b || got.GetCandidate() != w.c {
			t.Fatalf("param_diffs[%d] = %+v, want %+v", i, got, w)
		}
	}

	// Trials matched by name in baseline order.
	if len(cmp.GetTrials()) != 2 {
		t.Fatalf("matched trials = %d, want 2", len(cmp.GetTrials()))
	}
	t0 := cmp.GetTrials()[0]
	if t0.GetName() != "decode-128" || !almostEqual(t0.GetDecodeSpeedup(), 1.25, 1e-6) || !almostEqual(t0.GetMsPerTokenDelta(), -5.0, 1e-6) || !almostEqual(t0.GetPromptSpeedup(), 1.25, 1e-6) {
		t.Fatalf("trial[0] = %+v", t0)
	}
	if !almostEqual(t0.GetBaselineAcceptance(), 0.60, 1e-6) || !almostEqual(t0.GetCandidateAcceptance(), 0.75, 1e-6) {
		t.Fatalf("trial[0] acceptance = %v -> %v", t0.GetBaselineAcceptance(), t0.GetCandidateAcceptance())
	}
	t1 := cmp.GetTrials()[1]
	if t1.GetName() != "prefill-1024" || !almostEqual(t1.GetDecodeSpeedup(), 1.5, 1e-6) || !almostEqual(t1.GetPromptSpeedup(), 1.5, 1e-6) {
		t.Fatalf("trial[1] = %+v", t1)
	}
	// Derived ms/token when trial MsPerToken was unset.
	wantDelta := (1000.0 / 45.0) - (1000.0 / 30.0)
	if !almostEqual(t1.GetMsPerTokenDelta(), wantDelta, 1e-6) {
		t.Fatalf("trial[1] ms_per_token_delta = %v, want %v", t1.GetMsPerTokenDelta(), wantDelta)
	}
}

func TestCompareRunsFallbackVRAMAndUnchangedMetadata(t *testing.T) {
	base := &v1.BenchmarkRun{
		Id:          "b",
		InstallId:   "i1",
		BuildCommit: "c1",
		Measurements: []*v1.Measurement{
			{Key: "device.weights", Bytes: 10 << 30},
			{Key: "device.cache", Bytes: 2 << 30},
			{Key: "device.compute", Bytes: 512 << 20},
			{Key: "device.total", Bytes: 32 << 30},
			{Key: "device.free", Bytes: 19 << 30},
		},
		Summary: &v1.BenchmarkSummary{},
	}
	cand := &v1.BenchmarkRun{
		Id:          "c",
		InstallId:   "i1",
		BuildCommit: "c1",
		Affinity:    &v1.Affinity{}, // Unspecified normalizes to nil.
		Hardware: &v1.BenchmarkHardwareSummary{
			GpuSampled:       true,
			GpuVramPeakBytes: 11 << 30,
		},
		Summary: &v1.BenchmarkSummary{},
	}

	cmp := CompareRuns(base, cand)
	if cmp.GetInstallChanged() {
		t.Fatal("install_changed should be false")
	}
	if cmp.GetAffinityChanged() {
		t.Fatal("affinity_changed should be false for nil vs unspecified")
	}
	wantDelta := int64(11<<30) - int64((12<<30)+(512<<20))
	if cmp.GetDeviceVramDeltaBytes() != wantDelta {
		t.Fatalf("device_vram_delta_bytes = %d, want %d", cmp.GetDeviceVramDeltaBytes(), wantDelta)
	}
	if cmp.GetDecodeSpeedup() != 0 || cmp.GetPromptSpeedup() != 0 || cmp.GetMsPerTokenDelta() != 0 {
		t.Fatalf("zero summaries should yield zero deltas, got %+v", cmp)
	}
}
