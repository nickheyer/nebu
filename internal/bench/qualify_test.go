package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestHashAndCompareParityOutputs(t *testing.T) {
	if got := hashParityOutputs(nil); got != "" {
		t.Fatalf("hashParityOutputs(nil) = %q, want empty", got)
	}
	m1 := map[string]string{"b": "beta", "a": "alpha"}
	m2 := map[string]string{"a": "alpha", "b": "beta"}
	h1 := hashParityOutputs(m1)
	h2 := hashParityOutputs(m2)
	if h1 == "" || h1 != h2 {
		t.Fatalf("hashParityOutputs not deterministic across key order: %q vs %q", h1, h2)
	}

	// Length-prefixed encoding prevents boundary collisions between keys and values.
	if hashParityOutputs(map[string]string{"a": "bc"}) == hashParityOutputs(map[string]string{"ab": "c"}) {
		t.Fatalf("hashParityOutputs collided on boundary-shifted key/value")
	}

	passed, detail := compareParityOutputs(m1, map[string]string{"a": "alpha\r\n", "b": "beta"})
	if passed {
		t.Fatalf("expected mismatch for trailing newline difference")
	}
	if !strings.Contains(detail, "case a diverged at offset 5") {
		t.Fatalf("unexpected mismatch detail: %q", detail)
	}

	passed, detail = compareParityOutputs(map[string]string{"a": "alpha\r\nline2"}, map[string]string{"a": "alpha\nline2"})
	if !passed {
		t.Fatalf("expected CRLF/LF normalized match, got %q", detail)
	}

	passed, detail = compareParityOutputs(
		map[string]string{"decode": "the quick brown fox jumps"},
		map[string]string{"decode": "the quick red fox jumps"},
	)
	if passed {
		t.Fatalf("expected divergence mismatch")
	}
	if !strings.Contains(detail, "offset 10") || !strings.Contains(detail, "brown") || !strings.Contains(detail, "red") {
		t.Fatalf("expected offset and snippets in detail, got %q", detail)
	}

	if ok, d := compareParityOutputs(map[string]string{"a": "x"}, map[string]string{}); ok || !strings.Contains(d, "missing") {
		t.Fatalf("expected missing case mismatch, got ok=%v detail=%q", ok, d)
	}
}

func TestBuildCandidateSchedule(t *testing.T) {
	cases := []struct {
		n    int
		abba bool
		want []int
	}{
		{0, true, nil},
		{1, true, []int{0}},
		{2, false, []int{0, 1}},
		{3, false, []int{0, 1, 2}},
		{2, true, []int{0, 1, 1, 0}},
		{3, true, []int{0, 1, 1, 0, 2, 2, 0}},
	}
	for _, tc := range cases {
		got := buildCandidateSchedule(tc.n, tc.abba)
		if !slices.Equal(got, tc.want) {
			t.Errorf("buildCandidateSchedule(%d, %v) = %v, want %v", tc.n, tc.abba, got, tc.want)
		}
	}
}

func TestEvaluateThermalDrift(t *testing.T) {
	makeSample := func(tsMs int64, phase v1.BenchmarkPhase, util float64, sm uint32, temp float64) *v1.BenchmarkTelemetrySample {
		return &v1.BenchmarkTelemetrySample{
			TimestampMs: tsMs,
			Phase:       phase,
			Gpus: []*v1.GpuTelemetrySample{{
				DeviceId:   "GPU-0",
				GpuUtilPct: util,
				SmClockMhz: sm,
				TempC:      temp,
			}},
		}
	}

	// Stable clocks and temperatures -> no warnings.
	stable := []*v1.BenchmarkTelemetrySample{
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 95, 1800, 68),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 96, 1770, 71),
	}
	if w := evaluateThermalDrift(stable); len(w) != 0 {
		t.Fatalf("expected no drift warnings for stable samples, got %+v", w)
	}

	// Idle LOADING low clock is ignored when active DECODE samples exist.
	withIdleLoad := []*v1.BenchmarkTelemetrySample{
		makeSample(50, v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, 0, 300, 40),
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 95, 1800, 68),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 95, 1790, 70),
	}
	if w := evaluateThermalDrift(withIdleLoad); len(w) != 0 {
		t.Fatalf("expected idle loading clock to be ignored, got %+v", w)
	}

	// 15% SM clock drop -> warning.
	drop15 := []*v1.BenchmarkTelemetrySample{
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, 0, 2000, 65),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, 0, 1700, 66),
	}
	w15 := evaluateThermalDrift(drop15)
	if len(w15) != 1 || w15[0].GetCode() != reliabilityCodeThermalClockDrift || w15[0].GetSeverity() != severityWarning {
		t.Fatalf("15%% clock drop warnings = %+v", w15)
	}

	// 25% SM clock drop -> critical.
	drop25 := []*v1.BenchmarkTelemetrySample{
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 90, 2000, 65),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 90, 1500, 70),
	}
	w25 := evaluateThermalDrift(drop25)
	if len(w25) != 1 || w25[0].GetCode() != reliabilityCodeThermalClockDrift || w25[0].GetSeverity() != severityCritical {
		t.Fatalf("25%% clock drop warnings = %+v", w25)
	}

	// 12 C temperature rise -> warning.
	temp12 := []*v1.BenchmarkTelemetrySample{
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 90, 1800, 60),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 90, 1800, 72),
	}
	wt := evaluateThermalDrift(temp12)
	if len(wt) != 1 || wt[0].GetCode() != reliabilityCodeThermalDrift || wt[0].GetSeverity() != severityWarning {
		t.Fatalf("12C temp rise warnings = %+v", wt)
	}

	// Window filtering isolates only samples in [150, 350].
	combined := append(append([]*v1.BenchmarkTelemetrySample{}, drop25...), makeSample(300, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 90, 1500, 70))
	if w := evaluateWindowThermalDrift(combined, time.UnixMilli(150), time.UnixMilli(350)); len(w) != 0 {
		t.Fatalf("expected stable filtered window, got %+v", w)
	}

	// Explicit LOADING, WARMUP, and IDLE phases are excluded even with transient util > 0 when active compute samples exist.
	withTransientIdle := []*v1.BenchmarkTelemetrySample{
		makeSample(50, v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, 20, 400, 42),
		makeSample(60, v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, 50, 900, 50),
		makeSample(70, v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, 10, 350, 41),
		makeSample(100, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 95, 1800, 68),
		makeSample(200, v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, 95, 1790, 70),
	}
	if w := evaluateThermalDrift(withTransientIdle); len(w) != 0 {
		t.Fatalf("expected LOADING/WARMUP/IDLE samples to be ignored, got %+v", w)
	}
}

func TestAppendCappedUTF8AndApplySweepParityErrors(t *testing.T) {
	var b strings.Builder
	// "hié" is 4 bytes ('é' is 2 bytes at indices 2..3); capping at 3 bytes must not split 'é'.
	appendCapped(&b, "hié!", 3)
	if !utf8.ValidString(b.String()) || b.String() != "hi" {
		t.Fatalf("appendCapped split UTF-8 rune: %q", b.String())
	}

	// When a candidate snapshot has an error, ParityVerified must be false.
	run := &v1.BenchmarkRun{}
	snaps := []*v1.OnlineCandidateSnapshot{
		{Name: "base"},
		{Name: "broken", Error: "launch failed"},
	}
	outputs := [][]map[string]string{
		{{"decode": "ok"}},
		nil,
	}
	applySweepParityResults(run, snaps, outputs)
	if run.GetParityVerified() || snaps[1].GetParityPassed() {
		t.Fatalf("expected ParityVerified=false when candidate errored, got verified=%v snaps=%+v", run.GetParityVerified(), snaps)
	}

	// Mismatched visitOutputs length fails safely without panicking.
	run2 := &v1.BenchmarkRun{ParityVerified: true, ParityHash: "stale"}
	applySweepParityResults(run2, snaps, nil)
	if run2.GetParityVerified() || run2.GetParityHash() != "" {
		t.Fatalf("expected ParityVerified=false and empty hash on length mismatch, got %+v", run2)
	}
}

func TestGenerateFillerSeededDeterministic(t *testing.T) {
	f1 := generateFillerSeeded(32, rand.New(rand.NewPCG(42, 42^0x9e3779b97f4a7c15)))
	f2 := generateFillerSeeded(32, rand.New(rand.NewPCG(42, 42^0x9e3779b97f4a7c15)))
	f3 := generateFillerSeeded(32, rand.New(rand.NewPCG(7, 7^0x9e3779b97f4a7c15)))
	if f1 != f2 {
		t.Fatalf("same seed produced different fillers:\n%q\nvs\n%q", f1, f2)
	}
	if f1 == f3 {
		t.Fatalf("different seeds unexpectedly produced identical filler: %q", f1)
	}
}

func TestMergeOnlineTrialsAndRunReliabilityPreservation(t *testing.T) {
	dst := &v1.BenchmarkTrial{
		Name:                  "cand/decode",
		PromptTokens:          100,
		CompletionTokens:      50,
		SamplesNs:             []int64{1000, 1000},
		SamplesTps:            []float64{50, 51},
		DecodeStats:           computeSampleStats([]float64{50, 51}),
		DecodeTokensPerSecond: 50.5,
		StartedAt:             timestamppb.New(time.Unix(10, 0)),
		FinishedAt:            timestamppb.New(time.Unix(12, 0)),
		PointParams:           map[string]string{"candidate": "cand"},
	}
	src := &v1.BenchmarkTrial{
		Name:                  "cand/decode",
		PromptTokens:          100,
		CompletionTokens:      50,
		SamplesNs:             []int64{950, 950},
		SamplesTps:            []float64{52, 53},
		DecodeStats:           computeSampleStats([]float64{52, 53}),
		DecodeTokensPerSecond: 52.5,
		StartedAt:             timestamppb.New(time.Unix(20, 0)),
		FinishedAt:            timestamppb.New(time.Unix(22, 0)),
		PointParams:           map[string]string{"candidate": "cand"},
		Hardware: &v1.BenchmarkHardwareSummary{
			GpuSampled:             true,
			GpuSamplesTotal:        6,
			GpuSamplesActive:       4,
			GpuUtilAvgPct:          90,
			GpuUtilPeakPct:         98,
			GpuPowerAvgWatts:       300,
			GpuPowerActiveAvgWatts: 320,
			GpuVramPeakBytes:       24 << 30,
			PcieSampled:            true,
			PcieTxMbpsAvg:          1500,
			PcieTxMbpsPeak:         2000,
			Phases: []*v1.BenchmarkPhaseHardware{{
				Phase:            v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
				SampleCount:      4,
				DurationMs:       2000,
				GpuPowerAvgWatts: 320,
			}},
		},
	}
	dst.Hardware = &v1.BenchmarkHardwareSummary{
		GpuSampled:             true,
		GpuSamplesTotal:        2,
		GpuSamplesActive:       2,
		GpuUtilAvgPct:          70,
		GpuUtilPeakPct:         80,
		GpuPowerAvgWatts:       200,
		GpuPowerActiveAvgWatts: 200,
		GpuVramPeakBytes:       20 << 30,
		PcieSampled:            true,
		PcieTxMbpsAvg:          500,
		PcieTxMbpsPeak:         900,
		Phases: []*v1.BenchmarkPhaseHardware{{
			Phase:            v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
			SampleCount:      2,
			DurationMs:       1000,
			GpuPowerAvgWatts: 200,
		}},
	}
	mergeOnlineTrials(dst, src)
	if len(dst.SamplesTps) != 4 || dst.DecodeStats.GetCount() != 4 {
		t.Fatalf("expected 4 merged samples, got %v / %+v", dst.SamplesTps, dst.DecodeStats)
	}
	if !almostEqual(dst.GetDecodeTokensPerSecond(), 51.5, 1e-9) {
		t.Fatalf("merged mean = %v, want 51.5", dst.GetDecodeTokensPerSecond())
	}
	if dst.GetStartedAt().AsTime().Unix() != 10 || dst.GetFinishedAt().AsTime().Unix() != 22 {
		t.Fatalf("unexpected merged time span: %v .. %v", dst.GetStartedAt(), dst.GetFinishedAt())
	}
	if dst.GetHardware().GetGpuSamplesTotal() != 8 || dst.GetHardware().GetGpuVramPeakBytes() != 24<<30 ||
		!almostEqual(dst.GetHardware().GetGpuPowerAvgWatts(), 275, 1e-9) ||
		!almostEqual(dst.GetHardware().GetGpuPowerActiveAvgWatts(), 280, 1e-9) ||
		!almostEqual(dst.GetHardware().GetPcieTxMbpsAvg(), 1250, 1e-9) {
		t.Fatalf("unexpected merged hardware summary: %+v", dst.GetHardware())
	}
	if !almostEqual(dst.GetEnergyJoulesPerToken(), 280.0/51.5, 1e-9) {
		t.Fatalf("merged energy = %v, want %v", dst.GetEnergyJoulesPerToken(), 280.0/51.5)
	}
	if len(dst.GetHardware().GetPhases()) != 1 || dst.GetHardware().GetPhases()[0].GetSampleCount() != 6 ||
		!almostEqual(dst.GetHardware().GetPhases()[0].GetGpuPowerAvgWatts(), 280, 1e-9) {
		t.Fatalf("unexpected merged phase hardware: %+v", dst.GetHardware().GetPhases())
	}

	thermal := []*v1.BenchmarkReliabilityWarning{{
		Code:     reliabilityCodeThermalClockDrift,
		Severity: severityWarning,
		Metric:   "gpu_sm_clock:GPU-0",
		Message:  "dropped",
	}}
	merged := mergeRunReliability([]*v1.BenchmarkTrial{dst}, thermal)
	foundThermal := false
	for _, w := range merged {
		if w.GetCode() == reliabilityCodeThermalClockDrift {
			foundThermal = true
		}
	}
	if !foundThermal {
		t.Fatalf("expected mergeRunReliability to preserve thermal warning, got %+v", merged)
	}
}

func TestSelectPromotableWinner(t *testing.T) {
	cands := []*v1.OnlineSweepCandidate{
		{Name: "base"},
		{Name: "bad-parity"},
		{Name: "drifted"},
		{Name: "noisy"},
		{Name: "winner"},
	}
	mkTrial := func(cand string, samples []float64) *v1.BenchmarkTrial {
		st := computeSampleStats(samples)
		return &v1.BenchmarkTrial{
			Name:                  cand + "/decode-128",
			PointParams:           map[string]string{"candidate": cand},
			SamplesTps:            samples,
			DecodeStats:           st,
			DecodeTokensPerSecond: st.GetMean(),
			DecodeTpsStddev:       st.GetStddev(),
		}
	}

	run := &v1.BenchmarkRun{
		Online: &v1.OnlineBenchmarkSpec{VerifyParity: true},
		CandidateSnapshots: []*v1.OnlineCandidateSnapshot{
			{Name: "base", ParityPassed: true},
			{Name: "bad-parity", ParityPassed: false},
			{Name: "drifted", ParityPassed: true, ThermalDriftDetected: true},
			{Name: "noisy", ParityPassed: true},
			{Name: "winner", ParityPassed: true},
		},
		Trials: []*v1.BenchmarkTrial{
			mkTrial("base", []float64{50.0, 50.2, 50.1, 49.9}),
			mkTrial("bad-parity", []float64{90.0, 90.1, 89.9, 90.2}),
			mkTrial("drifted", []float64{85.0, 85.1, 84.9, 85.2}),
			mkTrial("noisy", []float64{49.5, 55.0, 50.1, 56.0}),
			mkTrial("winner", []float64{65.0, 65.2, 64.9, 65.1}),
		},
	}

	idx, reason, ok := selectPromotableWinner(run, cands)
	if !ok || idx != 4 {
		t.Fatalf("selectPromotableWinner = (%d, %q, %v), want (4, _, true)", idx, reason, ok)
	}

	// Removing winner leaves only rejected candidates.
	noWinnerRun := &v1.BenchmarkRun{
		Online:             run.Online,
		CandidateSnapshots: run.CandidateSnapshots[:4],
		Trials:             run.Trials[:4],
	}
	if idx, reason, ok := selectPromotableWinner(noWinnerRun, cands[:4]); ok || idx != -1 || !strings.Contains(reason, "parity mismatch") || !strings.Contains(reason, "thermal drift") || !strings.Contains(reason, "not statistically significant") {
		t.Fatalf("expected rejection summary, got (%d, %q, %v)", idx, reason, ok)
	}

	// Baseline thermal drift blocks promotion even when a clean faster candidate exists.
	baseDriftRun := &v1.BenchmarkRun{
		Online: run.Online,
		CandidateSnapshots: []*v1.OnlineCandidateSnapshot{
			{Name: "base", ParityPassed: true, ThermalDriftDetected: true},
			{Name: "winner", ParityPassed: true},
		},
		Trials: []*v1.BenchmarkTrial{run.Trials[0], run.Trials[4]},
	}
	if idx, reason, ok := selectPromotableWinner(baseDriftRun, []*v1.OnlineSweepCandidate{{Name: "base"}, {Name: "winner"}}); ok || idx != -1 || !strings.Contains(reason, "baseline thermal drift") {
		t.Fatalf("expected baseline thermal drift rejection, got (%d, %q, %v)", idx, reason, ok)
	}

	// Failed candidate case blocks promotion even when verify_parity=false and another case was faster.
	partialFailRun := &v1.BenchmarkRun{
		Online: &v1.OnlineBenchmarkSpec{VerifyParity: false},
		CandidateSnapshots: []*v1.OnlineCandidateSnapshot{
			{Name: "base"},
			{Name: "partial"},
		},
		Trials: []*v1.BenchmarkTrial{
			mkTrial("base", []float64{50.0, 50.2, 50.1, 49.9}),
			{
				Name:                  "base/prefill-1024",
				PointParams:           map[string]string{"candidate": "base"},
				SamplesTps:            []float64{40.0, 40.2, 40.1, 39.9},
				DecodeStats:           computeSampleStats([]float64{40.0, 40.2, 40.1, 39.9}),
				DecodeTokensPerSecond: 40.05,
			},
			mkTrial("partial", []float64{65.0, 65.2, 64.9, 65.1}),
			{
				Name:        "partial/prefill-1024",
				PointParams: map[string]string{"candidate": "partial"},
				Error:       "request timeout",
			},
		},
	}
	if idx, reason, ok := selectPromotableWinner(partialFailRun, []*v1.OnlineSweepCandidate{{Name: "base"}, {Name: "partial"}}); ok || idx != -1 || !strings.Contains(reason, "case prefill-1024 failed") {
		t.Fatalf("expected failed candidate case rejection, got (%d, %q, %v)", idx, reason, ok)
	}
}

func TestOnlineSweepParityAbbaAndPromoteEndToEnd(t *testing.T) {
	ctx := context.Background()

	var (
		mu             sync.Mutex
		activeArgs     string
		seenTemps      []float64
		seenSeeds      []int
		seenPrompts    []string
		mismatchOnFast bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			Temperature float64 `json:"temperature"`
			Seed        int     `json:"seed"`
			Messages    []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)

		mu.Lock()
		args := activeArgs
		mismatch := mismatchOnFast
		seenTemps = append(seenTemps, body.Temperature)
		seenSeeds = append(seenSeeds, body.Seed)
		if len(body.Messages) > 0 {
			seenPrompts = append(seenPrompts, body.Messages[0].Content)
		}
		mu.Unlock()

		tps := 50.0
		text := "deterministic answer"
		if strings.Contains(args, "--fast") {
			tps = 75.0
			if mismatch {
				text = "divergent answer"
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":16,\"completion_tokens\":8},\"timings\":{\"prompt_n\":16,\"prompt_per_second\":800,\"predicted_n\":8,\"predicted_per_second\":%.2f}}\n\n", tps)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	hl := &hookLauncher{base: h.instances.Launcher.(*stubLauncher)}
	h.instances.Launcher = hl

	var launchOrder []string
	hl.mu.Lock()
	hl.onSpec = func(_ context.Context, spec launch.Spec) error {
		mu.Lock()
		if slices.Contains(spec.Args, "--fast") {
			activeArgs = "--fast"
			launchOrder = append(launchOrder, "fast")
		} else {
			activeArgs = "--base"
			launchOrder = append(launchOrder, "base")
		}
		mu.Unlock()
		return nil
	}
	hl.mu.Unlock()

	origSlot, err := h.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:        h.slot.GetId(),
		Name:      h.slot.GetName(),
		DeviceIds: h.slot.GetDeviceIds(),
		RuntimeId: h.slot.GetRuntimeId(),
		InstallId: h.slot.GetInstallId(),
		Params:    map[string]string{fake.ParamMaxSeqs: "4"},
		Args:      "--base",
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		DB:         h.db,
		Slots:      h.slots,
		Instances:  h.instances,
		Installs:   h.installs,
		Store:      h.blobs,
		Host:       h.prober,
		Tasks:      h.tasks,
		Events:     h.events,
		Gateway:    &fakeGateway{srv: srv},
		HTTPClient: srv.Client(),
		Log:        discardLogger(),
	}

	// 1. Passing parity + ABBA [0,1,1,0] + promote_winner promotes "fast" onto the slot.
	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "qualify-promote",
		Online: &v1.OnlineBenchmarkSpec{
			Target:         "coder",
			Direct:         true,
			DrainFirst:     true,
			VerifyParity:   true,
			AbbaInterleave: true,
			PromoteWinner:  true,
			Cases: []*v1.BenchmarkPromptCase{{
				Name:        "decode-128",
				Prompt:      "hello",
				PadTokens:   32,
				MaxTokens:   8,
				Repeats:     2,
				Warmup:      0,
				Temperature: 0.7, // must be forced to 0 under verify_parity
				Seed:        -1,  // must default to 42 under verify_parity
			}},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "base", Params: map[string]string{fake.ParamMaxSeqs: "4"}, Args: "--base"},
				{Name: "fast", Params: map[string]string{fake.ParamMaxSeqs: "8"}, Args: "--fast"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("task failed: %v", err)
	}
	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if !got.GetParityVerified() || got.GetParityHash() == "" {
		t.Fatalf("expected ParityVerified=true and hash, got verified=%v hash=%q snaps=%+v", got.GetParityVerified(), got.GetParityHash(), got.GetCandidateSnapshots())
	}
	if got.GetPromotedCandidate() != "fast" {
		t.Fatalf("expected promoted_candidate=fast, got %q warnings=%v", got.GetPromotedCandidate(), got.GetWarnings())
	}
	if len(got.GetCandidateSnapshots()) != 2 {
		t.Fatalf("expected 2 deduplicated snapshots for ABBA, got %d", len(got.GetCandidateSnapshots()))
	}
	if !got.GetCandidateSnapshots()[1].GetPromoted() || !got.GetCandidateSnapshots()[1].GetParityPassed() {
		t.Fatalf("unexpected fast snapshot: %+v", got.GetCandidateSnapshots()[1])
	}
	if len(got.GetTrials()) != 2 {
		t.Fatalf("expected 2 merged trials for ABBA, got %d", len(got.GetTrials()))
	}
	for _, tr := range got.GetTrials() {
		if len(tr.GetSamplesTps()) != 4 {
			t.Fatalf("trial %s expected 4 merged ABBA samples, got %v", tr.GetName(), tr.GetSamplesTps())
		}
	}
	mu.Lock()
	for i := range seenTemps {
		if seenTemps[i] != 0 || seenSeeds[i] != defaultParitySeed {
			mu.Unlock()
			t.Fatalf("request %d did not enforce temp=0/seed=42: temp=%v seed=%v", i, seenTemps[i], seenSeeds[i])
		}
		if strings.Contains(seenPrompts[i], "[bench-nonce:") {
			mu.Unlock()
			t.Fatalf("verify_parity request %d should not inject random nonce: %q", i, seenPrompts[i])
		}
		if i > 0 && seenPrompts[i] != seenPrompts[0] {
			mu.Unlock()
			t.Fatalf("verify_parity padded prompt differed across requests: %q vs %q", seenPrompts[0], seenPrompts[i])
		}
	}
	gotOrder := slices.Clone(launchOrder)
	seenTemps, seenSeeds, seenPrompts, launchOrder = nil, nil, nil, nil
	mu.Unlock()
	// First 4 launches are ABBA [base, fast, fast, base], 5th launch is promotion of fast.
	wantOrder := []string{"base", "fast", "fast", "base", "fast"}
	if !slices.Equal(gotOrder, wantOrder) {
		t.Fatalf("launchOrder = %v, want %v", gotOrder, wantOrder)
	}

	curSlot, curInst, err := h.slots.Get(origSlot.GetId())
	if err != nil || !slotIsLive(curSlot, curInst) || curSlot.GetArgs() != "--fast" || curSlot.GetParams()[fake.ParamMaxSeqs] != "8" {
		t.Fatalf("expected promoted slot with --fast and max_seqs=8, got args=%q params=%v inst=%v err=%v",
			curSlot.GetArgs(), curSlot.GetParams(), curInst, err)
	}

	// Reset slot to --base, then run with parity mismatch -> promotion skipped and original slot restored.
	origSlot, err = h.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:        origSlot.GetId(),
		Name:      origSlot.GetName(),
		DeviceIds: origSlot.GetDeviceIds(),
		RuntimeId: origSlot.GetRuntimeId(),
		InstallId: origSlot.GetInstallId(),
		Params:    map[string]string{fake.ParamMaxSeqs: "4"},
		Args:      "--base",
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	mismatchOnFast = true
	mu.Unlock()

	failRun, failTask, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "qualify-parity-fail",
		Online: &v1.OnlineBenchmarkSpec{
			Target:        "coder",
			Direct:        true,
			DrainFirst:    true,
			VerifyParity:  true,
			PromoteWinner: true,
			Cases: []*v1.BenchmarkPromptCase{{
				Name:      "decode-128",
				Prompt:    "hello",
				MaxTokens: 8,
				Repeats:   2,
				Warmup:    0,
			}},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "base", Params: map[string]string{fake.ParamMaxSeqs: "4"}, Args: "--base"},
				{Name: "fast", Params: map[string]string{fake.ParamMaxSeqs: "8"}, Args: "--fast"},
			},
		},
	})
	if err != nil {
		t.Fatalf("mismatch Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, failTask.GetId()); err != nil {
		t.Fatalf("mismatch task failed: %v", err)
	}
	gotFail, err := mgr.Get(ctx, failRun.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotFail.GetParityVerified() || gotFail.GetCandidateSnapshots()[1].GetParityPassed() {
		t.Fatalf("expected parity failure, got verified=%v snaps=%+v", gotFail.GetParityVerified(), gotFail.GetCandidateSnapshots())
	}
	if gotFail.GetPromotedCandidate() != "" || gotFail.GetCandidateSnapshots()[1].GetPromoted() {
		t.Fatalf("candidate with parity mismatch must not be promoted: %+v", gotFail)
	}
	if !slices.ContainsFunc(gotFail.GetWarnings(), func(w string) bool { return strings.Contains(w, "parity mismatch") }) {
		t.Fatalf("expected parity mismatch warning, got %v", gotFail.GetWarnings())
	}

	restoredSlot, restoredInst, err := h.slots.Get(origSlot.GetId())
	if err != nil || !slotIsLive(restoredSlot, restoredInst) || restoredSlot.GetArgs() != "--base" || restoredSlot.GetParams()[fake.ParamMaxSeqs] != "4" {
		t.Fatalf("expected original slot restored after rejected promotion, got args=%q params=%v inst=%v err=%v",
			restoredSlot.GetArgs(), restoredSlot.GetParams(), restoredInst, err)
	}
}
