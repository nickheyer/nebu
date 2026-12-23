package bench

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	maxParityTextBytes = 64 << 10
	defaultParitySeed  = 42

	reliabilityCodeThermalClockDrift = "thermal_clock_drift"
	reliabilityCodeThermalDrift      = "thermal_drift"

	clockDriftWarningRatio  = 0.10
	clockDriftCriticalRatio = 0.20
	tempDriftWarningDeltaC  = 10.0
)

func appendCapped(b *strings.Builder, s string, remaining int) {
	if s == "" || remaining <= 0 {
		return
	}
	if len(s) > remaining {
		cut := remaining
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			return
		}
		s = s[:cut]
	}
	b.WriteString(s)
}

func normalizeParityText(s string) string {
	return strings.ReplaceAll(s, "\r\n", "\n")
}

func combineParityText(content, reasoning string) string {
	content = normalizeParityText(content)
	reasoning = normalizeParityText(reasoning)
	if reasoning == "" {
		return content
	}
	if content == "" {
		return reasoning
	}
	return content + "\n" + reasoning
}

// hashParityOutputs returns a deterministic SHA-256 hex digest over sorted case outputs.
func hashParityOutputs(outputs map[string]string) string {
	if len(outputs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(outputs))
	for k := range outputs {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	h := sha256.New()
	for _, k := range keys {
		v := normalizeParityText(outputs[k])
		fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// compareParityOutputs verifies that every case output in cand matches base, returning
// the first diverging case, rune offset, and short snippets when a mismatch is found.
func compareParityOutputs(base, cand map[string]string) (passed bool, detail string) {
	if len(base) == 0 {
		return false, "baseline produced no parity output"
	}
	keySet := make(map[string]bool, len(base)+len(cand))
	for k := range base {
		keySet[k] = true
	}
	for k := range cand {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	for _, k := range keys {
		bv, bOK := base[k]
		cv, cOK := cand[k]
		if !cOK {
			return false, fmt.Sprintf("case %s missing from candidate output", k)
		}
		if !bOK {
			return false, fmt.Sprintf("case %s missing from baseline output", k)
		}
		bv = normalizeParityText(bv)
		cv = normalizeParityText(cv)
		if bv == cv {
			continue
		}
		br := []rune(bv)
		cr := []rune(cv)
		offset := 0
		for offset < len(br) && offset < len(cr) && br[offset] == cr[offset] {
			offset++
		}
		start := max(0, offset-8)
		endB := min(len(br), offset+24)
		endC := min(len(cr), offset+24)
		return false, fmt.Sprintf("case %s diverged at offset %d: baseline=%q candidate=%q",
			k, offset, string(br[start:endB]), string(cr[start:endC]))
	}
	return true, fmt.Sprintf("matched baseline across %d case(s)", len(keys))
}

// buildCandidateSchedule returns the candidate index execution order.
// When abba is true and n >= 2, each non-baseline candidate is bracketed by baseline in ABBA order.
func buildCandidateSchedule(n int, abba bool) []int {
	if n <= 0 {
		return nil
	}
	if !abba || n < 2 {
		out := make([]int, n)
		for i := range n {
			out[i] = i
		}
		return out
	}
	out := make([]int, 0, 1+(n-1)*3)
	out = append(out, 0)
	for c := 1; c < n; c++ {
		out = append(out, c, c, 0)
	}
	return out
}

// mergeOnlineTrials appends repetition samples from src into dst and recomputes summary statistics
// so ABBA-interleaved visits evaluate as one combined trial per (candidate, case).
func mergeOnlineTrials(dst, src *v1.BenchmarkTrial) {
	if dst == nil || src == nil {
		return
	}
	if dst.GetError() != "" && src.GetError() == "" {
		proto.Reset(dst)
		proto.Merge(dst, src)
		return
	}
	if src.GetError() != "" {
		return
	}

	prevN := max(len(dst.SamplesNs), len(dst.SamplesTps), 1)
	addN := max(len(src.SamplesNs), len(src.SamplesTps), 1)
	totalN := prevN + addN

	weightedRound := func(a, b uint32) uint32 {
		return uint32(math.Round((float64(a)*float64(prevN) + float64(b)*float64(addN)) / float64(totalN)))
	}
	dst.PromptTokens = weightedRound(dst.GetPromptTokens(), src.GetPromptTokens())
	dst.CompletionTokens = weightedRound(dst.GetCompletionTokens(), src.GetCompletionTokens())
	if dst.GetCachedTokens() > 0 || src.GetCachedTokens() > 0 {
		dst.CachedTokens = uint32(math.Ceil((float64(dst.GetCachedTokens())*float64(prevN) + float64(src.GetCachedTokens())*float64(addN)) / float64(totalN)))
	}

	dst.SamplesNs = append(dst.SamplesNs, src.SamplesNs...)
	dst.SamplesTps = append(dst.SamplesTps, src.SamplesTps...)
	dst.PromptSamplesTps = append(dst.PromptSamplesTps, src.PromptSamplesTps...)
	dst.TtftSamplesMs = append(dst.TtftSamplesMs, src.TtftSamplesMs...)

	if len(dst.TtftSamplesMs) > 0 {
		dst.TtftStats = computeSampleStats(dst.TtftSamplesMs)
		dst.TtftMs = dst.TtftStats.GetMean()
	}
	if len(dst.PromptSamplesTps) > 0 {
		dst.PromptStats = computeSampleStats(dst.PromptSamplesTps)
		dst.PromptTokensPerSecond = dst.PromptStats.GetMean()
	}
	if len(dst.SamplesTps) > 0 {
		dst.DecodeStats = computeSampleStats(dst.SamplesTps)
		dst.DecodeTokensPerSecond = dst.DecodeStats.GetMean()
		dst.DecodeTpsStddev = dst.DecodeStats.GetStddev()
	}
	if dst.DecodeTokensPerSecond > 0 {
		if dst.GetPointParams()["concurrency"] == "" || dst.GetPointParams()["concurrency"] == "1" {
			dst.MsPerToken = 1000.0 / dst.DecodeTokensPerSecond
		} else if src.GetMsPerToken() > 0 {
			dst.MsPerToken = (dst.GetMsPerToken()*float64(prevN) + src.GetMsPerToken()*float64(addN)) / float64(totalN)
		}
	}

	if dst.GetDraftOffered() > 0 || src.GetDraftOffered() > 0 {
		dst.DraftOffered += src.GetDraftOffered()
		dst.DraftAccepted += src.GetDraftAccepted()
		dst.DraftAcceptanceRate = float64(dst.DraftAccepted) / float64(dst.DraftOffered)
		rounds := int64(dst.CompletionTokens)*int64(totalN) - int64(dst.DraftAccepted)
		if rounds < 1 {
			rounds = 1
		}
		dst.TokensPerVerifyCycle = 1.0 + float64(dst.DraftAccepted)/float64(rounds)
	}

	if src.GetStartedAt() != nil && (dst.GetStartedAt() == nil || src.GetStartedAt().AsTime().Before(dst.GetStartedAt().AsTime())) {
		dst.StartedAt = timestamppb.New(src.GetStartedAt().AsTime())
	}
	if src.GetFinishedAt() != nil && (dst.GetFinishedAt() == nil || src.GetFinishedAt().AsTime().After(dst.GetFinishedAt().AsTime())) {
		dst.FinishedAt = timestamppb.New(src.GetFinishedAt().AsTime())
	}
	if src.GetTraceId() != "" {
		dst.TraceId = src.GetTraceId()
	}
	if src.GetHardware() != nil || dst.GetHardware() != nil {
		dst.Hardware = mergeHardwareSummaries(dst.Hardware, src.Hardware)
		if dst.Hardware != nil && dst.GetDecodeTokensPerSecond() > 0 {
			watts := dst.Hardware.GetGpuPowerActiveAvgWatts()
			if watts <= 0 {
				watts = dst.Hardware.GetGpuPowerAvgWatts()
			}
			if watts > 0 {
				dst.EnergyJoulesPerToken = watts / dst.GetDecodeTokensPerSecond()
			} else {
				dst.EnergyJoulesPerToken = 0
			}
		}
	}
	dst.ReliabilityWarnings = evaluateTrialReliability(dst)
}

func weightedMergeFloat(v1, w1, v2, w2 float64, ok1, ok2 bool) float64 {
	var num, den float64
	if ok1 && w1 > 0 {
		num += v1 * w1
		den += w1
	}
	if ok2 && w2 > 0 {
		num += v2 * w2
		den += w2
	}
	if den == 0 {
		return 0
	}
	return num / den
}

func mergeHardwareSummaries(dst, src *v1.BenchmarkHardwareSummary) *v1.BenchmarkHardwareSummary {
	if dst == nil && src == nil {
		return nil
	}
	if dst == nil {
		return proto.Clone(src).(*v1.BenchmarkHardwareSummary)
	}
	if src == nil {
		return dst
	}

	out := proto.Clone(dst).(*v1.BenchmarkHardwareSummary)
	dGPU, sGPU := dst.GetGpuSampled(), src.GetGpuSampled()
	dTotal, sTotal := float64(dst.GetGpuSamplesTotal()), float64(src.GetGpuSamplesTotal())
	if dGPU && dTotal == 0 {
		dTotal = 1
	}
	if sGPU && sTotal == 0 {
		sTotal = 1
	}
	dAct, sAct := float64(dst.GetGpuSamplesActive()), float64(src.GetGpuSamplesActive())
	dActOK, sActOK := dst.GetGpuSamplesActive() > 0, src.GetGpuSamplesActive() > 0
	dPCIe, sPCIe := dst.GetPcieSampled(), src.GetPcieSampled()

	out.GpuSampled = dGPU || sGPU
	out.GpuSamplesTotal = dst.GetGpuSamplesTotal() + src.GetGpuSamplesTotal()
	out.GpuSamplesActive = dst.GetGpuSamplesActive() + src.GetGpuSamplesActive()
	out.GpuUtilAvgPct = weightedMergeFloat(dst.GetGpuUtilAvgPct(), dTotal, src.GetGpuUtilAvgPct(), sTotal, dGPU, sGPU)
	out.GpuUtilPeakPct = max(dst.GetGpuUtilPeakPct(), src.GetGpuUtilPeakPct())
	out.GpuMemUtilAvgPct = weightedMergeFloat(dst.GetGpuMemUtilAvgPct(), dTotal, src.GetGpuMemUtilAvgPct(), sTotal, dGPU, sGPU)
	out.GpuPowerAvgWatts = weightedMergeFloat(dst.GetGpuPowerAvgWatts(), dTotal, src.GetGpuPowerAvgWatts(), sTotal, dGPU, sGPU)
	out.GpuVramPeakBytes = max(dst.GetGpuVramPeakBytes(), src.GetGpuVramPeakBytes())
	out.GpuUtilActiveAvgPct = weightedMergeFloat(dst.GetGpuUtilActiveAvgPct(), dAct, src.GetGpuUtilActiveAvgPct(), sAct, dActOK, sActOK)
	out.GpuMemUtilActiveAvgPct = weightedMergeFloat(dst.GetGpuMemUtilActiveAvgPct(), dAct, src.GetGpuMemUtilActiveAvgPct(), sAct, dActOK, sActOK)
	out.GpuPowerActiveAvgWatts = weightedMergeFloat(dst.GetGpuPowerActiveAvgWatts(), dAct, src.GetGpuPowerActiveAvgWatts(), sAct, dActOK, sActOK)

	out.PcieSampled = dPCIe || sPCIe
	out.PcieTxMbpsAvg = weightedMergeFloat(dst.GetPcieTxMbpsAvg(), dTotal, src.GetPcieTxMbpsAvg(), sTotal, dPCIe, sPCIe)
	out.PcieRxMbpsAvg = weightedMergeFloat(dst.GetPcieRxMbpsAvg(), dTotal, src.GetPcieRxMbpsAvg(), sTotal, dPCIe, sPCIe)
	out.PcieTxMbpsActiveAvg = weightedMergeFloat(dst.GetPcieTxMbpsActiveAvg(), dAct, src.GetPcieTxMbpsActiveAvg(), sAct, dPCIe && dActOK, sPCIe && sActOK)
	out.PcieRxMbpsActiveAvg = weightedMergeFloat(dst.GetPcieRxMbpsActiveAvg(), dAct, src.GetPcieRxMbpsActiveAvg(), sAct, dPCIe && dActOK, sPCIe && sActOK)
	out.PcieTxMbpsPeak = max(dst.GetPcieTxMbpsPeak(), src.GetPcieTxMbpsPeak())
	out.PcieRxMbpsPeak = max(dst.GetPcieRxMbpsPeak(), src.GetPcieRxMbpsPeak())
	out.PciePeakGen = max(dst.GetPciePeakGen(), src.GetPciePeakGen())
	out.PciePeakWidth = max(dst.GetPciePeakWidth(), src.GetPciePeakWidth())
	if out.PcieSource == "" {
		out.PcieSource = src.GetPcieSource()
	}
	if out.GpuTelemetrySource == "" {
		out.GpuTelemetrySource = src.GetGpuTelemetrySource()
	}
	out.TelemetrySampleCount = dst.GetTelemetrySampleCount() + src.GetTelemetrySampleCount()

	if len(src.GetPerfCounters()) > 0 {
		out.PerfSampled = out.PerfSampled || src.GetPerfSampled()
		if out.PerfCounters == nil {
			out.PerfCounters = map[string]float64{}
		}
		for k, v := range src.GetPerfCounters() {
			if k == "ipc" {
				continue
			}
			out.PerfCounters[k] += v
		}
		if c := out.PerfCounters["cycles"]; c > 0 && out.PerfCounters["instructions"] > 0 {
			out.PerfCounters["ipc"] = out.PerfCounters["instructions"] / c
		}
	}
	for _, w := range src.GetWarnings() {
		if !slices.Contains(out.Warnings, w) {
			out.Warnings = append(out.Warnings, w)
		}
	}
	for _, sp := range src.GetPhaseSpans() {
		out.PhaseSpans = append(out.PhaseSpans, proto.Clone(sp).(*v1.BenchmarkPhaseSpan))
	}
	if len(src.GetPhases()) > 0 {
		byPhase := make(map[v1.BenchmarkPhase]*v1.BenchmarkPhaseHardware, len(out.Phases)+len(src.Phases))
		for _, p := range out.Phases {
			byPhase[p.GetPhase()] = p
		}
		for _, sp := range src.GetPhases() {
			dp := byPhase[sp.GetPhase()]
			if dp == nil {
				cp := proto.Clone(sp).(*v1.BenchmarkPhaseHardware)
				out.Phases = append(out.Phases, cp)
				byPhase[cp.GetPhase()] = cp
				continue
			}
			dw, sw := float64(dp.GetSampleCount()), float64(sp.GetSampleCount())
			dHas, sHas := dp.GetSampleCount() > 0, sp.GetSampleCount() > 0
			dp.SampleCount += sp.GetSampleCount()
			dp.DurationMs += sp.GetDurationMs()
			dp.GpuUtilAvgPct = weightedMergeFloat(dp.GetGpuUtilAvgPct(), dw, sp.GetGpuUtilAvgPct(), sw, dHas, sHas)
			dp.GpuUtilPeakPct = max(dp.GetGpuUtilPeakPct(), sp.GetGpuUtilPeakPct())
			dp.GpuMemUtilAvgPct = weightedMergeFloat(dp.GetGpuMemUtilAvgPct(), dw, sp.GetGpuMemUtilAvgPct(), sw, dHas, sHas)
			dp.GpuVramPeakBytes = max(dp.GetGpuVramPeakBytes(), sp.GetGpuVramPeakBytes())
			dp.GpuPowerAvgWatts = weightedMergeFloat(dp.GetGpuPowerAvgWatts(), dw, sp.GetGpuPowerAvgWatts(), sw, dHas, sHas)
			dp.PcieTxMbpsAvg = weightedMergeFloat(dp.GetPcieTxMbpsAvg(), dw, sp.GetPcieTxMbpsAvg(), sw, dHas, sHas)
			dp.PcieTxMbpsPeak = max(dp.GetPcieTxMbpsPeak(), sp.GetPcieTxMbpsPeak())
			dp.PcieRxMbpsAvg = weightedMergeFloat(dp.GetPcieRxMbpsAvg(), dw, sp.GetPcieRxMbpsAvg(), sw, dHas, sHas)
			dp.PcieRxMbpsPeak = max(dp.GetPcieRxMbpsPeak(), sp.GetPcieRxMbpsPeak())
			if len(sp.GetPerfCounters()) > 0 {
				if dp.PerfCounters == nil {
					dp.PerfCounters = map[string]float64{}
				}
				for k, v := range sp.GetPerfCounters() {
					if k == "ipc" {
						continue
					}
					dp.PerfCounters[k] += v
				}
				if c := dp.PerfCounters["cycles"]; c > 0 && dp.PerfCounters["instructions"] > 0 {
					dp.PerfCounters["ipc"] = dp.PerfCounters["instructions"] / c
				}
			}
		}
	}
	return out
}

func isActiveTelemetrySample(s *v1.BenchmarkTelemetrySample, g *v1.GpuTelemetrySample) bool {
	switch s.GetPhase() {
	case v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL,
		v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
		v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED:
		return true
	case v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING,
		v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE,
		v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP:
		return false
	default:
		return g.GetGpuUtilPct() > 0 || g.GetMemUtilPct() > 0
	}
}

// evaluateThermalDrift detects SM clock drops (>=10% warning, >=20% critical) and temperature
// rises/swings (>=10 C warning) per GPU device across telemetry samples.
func evaluateThermalDrift(samples []*v1.BenchmarkTelemetrySample) []*v1.BenchmarkReliabilityWarning {
	if len(samples) == 0 {
		return nil
	}

	// Prefer active compute samples when present so idle P8->P0 transitions do not trigger false drift.
	hasActive := false
	for _, s := range samples {
		for _, g := range s.GetGpus() {
			if (g.GetSmClockMhz() > 0 || g.GetTempC() > 0) && isActiveTelemetrySample(s, g) {
				hasActive = true
				break
			}
		}
		if hasActive {
			break
		}
	}

	type gpuBounds struct {
		smCount uint32
		minSM   uint32
		maxSM   uint32
		tCount  uint32
		minTemp float64
		maxTemp float64
	}
	byDev := map[string]*gpuBounds{}

	for _, s := range samples {
		for _, g := range s.GetGpus() {
			if g.GetSmClockMhz() == 0 && g.GetTempC() <= 0 {
				continue
			}
			if hasActive && !isActiveTelemetrySample(s, g) {
				continue
			}
			devID := g.GetDeviceId()
			if devID == "" {
				devID = fmt.Sprintf("gpu-%d", g.GetDeviceIndex())
			}
			b := byDev[devID]
			if b == nil {
				b = &gpuBounds{}
				byDev[devID] = b
			}
			if sm := g.GetSmClockMhz(); sm > 0 {
				if b.smCount == 0 || sm < b.minSM {
					b.minSM = sm
				}
				if sm > b.maxSM {
					b.maxSM = sm
				}
				b.smCount++
			}
			if temp := g.GetTempC(); temp > 0 {
				if b.tCount == 0 || temp < b.minTemp {
					b.minTemp = temp
				}
				if temp > b.maxTemp {
					b.maxTemp = temp
				}
				b.tCount++
			}
		}
	}

	var warnings []*v1.BenchmarkReliabilityWarning
	for devID, b := range byDev {
		if b.smCount >= 2 && b.maxSM > 0 {
			drop := float64(b.maxSM-b.minSM) / float64(b.maxSM)
			if drop >= clockDriftWarningRatio {
				sev := severityWarning
				if drop >= clockDriftCriticalRatio {
					sev = severityCritical
				}
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeThermalClockDrift,
					Severity: sev,
					Metric:   "gpu_sm_clock:" + devID,
					Message:  fmt.Sprintf("GPU %s SM clock dropped %.1f%% (%d -> %d MHz) across %d active samples", devID, drop*100, b.maxSM, b.minSM, b.smCount),
				})
			}
		}
		if b.tCount >= 2 {
			delta := b.maxTemp - b.minTemp
			if delta >= tempDriftWarningDeltaC {
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeThermalDrift,
					Severity: severityWarning,
					Metric:   "gpu_temp:" + devID,
					Message:  fmt.Sprintf("GPU %s temperature drifted %.1f C (%.1f -> %.1f C) across %d active samples", devID, delta, b.minTemp, b.maxTemp, b.tCount),
				})
			}
		}
	}

	sortReliabilityWarnings(warnings)
	return warnings
}

// evaluateWindowThermalDrift evaluates clock and thermal drift restricted to samples within [start, end].
func evaluateWindowThermalDrift(samples []*v1.BenchmarkTelemetrySample, start, end time.Time) []*v1.BenchmarkReliabilityWarning {
	if len(samples) == 0 {
		return nil
	}
	var startMs, endMs int64
	if !start.IsZero() {
		startMs = start.UnixMilli()
	}
	if !end.IsZero() {
		endMs = end.UnixMilli()
	}
	var filtered []*v1.BenchmarkTelemetrySample
	for _, s := range samples {
		ts := s.GetTimestampMs()
		if startMs > 0 && ts < startMs {
			continue
		}
		if endMs > 0 && ts > endMs {
			continue
		}
		filtered = append(filtered, s)
	}
	return evaluateThermalDrift(filtered)
}

func isThermalDriftWarning(w *v1.BenchmarkReliabilityWarning) bool {
	if w == nil {
		return false
	}
	return w.GetCode() == reliabilityCodeThermalClockDrift || w.GetCode() == reliabilityCodeThermalDrift
}

// mergeReliabilityWarnings merges extra warnings into base, deduplicating by (code, metric)
// and preserving the highest severity entry.
func mergeReliabilityWarnings(base, extra []*v1.BenchmarkReliabilityWarning) []*v1.BenchmarkReliabilityWarning {
	if len(extra) == 0 {
		return base
	}
	out := make([]*v1.BenchmarkReliabilityWarning, 0, len(base)+len(extra))
	idxByKey := make(map[string]int, len(base)+len(extra))
	add := func(w *v1.BenchmarkReliabilityWarning) {
		if w == nil {
			return
		}
		key := w.GetCode() + "|" + w.GetMetric()
		if idx, ok := idxByKey[key]; ok {
			if severityRank(w.GetSeverity()) > severityRank(out[idx].GetSeverity()) {
				out[idx] = w
			}
			return
		}
		idxByKey[key] = len(out)
		out = append(out, w)
	}
	for _, w := range base {
		add(w)
	}
	for _, w := range extra {
		add(w)
	}
	sortReliabilityWarnings(out)
	return out
}

// mergeRunReliability recomputes trial-derived run reliability warnings while preserving
// telemetry-derived thermal/clock drift warnings already attached to the run.
func mergeRunReliability(trials []*v1.BenchmarkTrial, existing []*v1.BenchmarkReliabilityWarning) []*v1.BenchmarkReliabilityWarning {
	var preserved []*v1.BenchmarkReliabilityWarning
	for _, w := range existing {
		if isThermalDriftWarning(w) {
			preserved = append(preserved, w)
		}
	}
	return mergeReliabilityWarnings(evaluateRunReliability(trials), preserved)
}

// applySweepParityResults compares every candidate's captured greedy outputs against baseline's
// first successful visit, updating snapshot parity fields, run.ParityHash, run.ParityVerified,
// and run.Warnings.
func applySweepParityResults(run *v1.BenchmarkRun, snaps []*v1.OnlineCandidateSnapshot, visitOutputs [][]map[string]string) {
	if run == nil || len(snaps) == 0 || len(visitOutputs) != len(snaps) {
		if run != nil {
			run.ParityVerified = false
			run.ParityHash = ""
		}
		return
	}
	var baseOutputs map[string]string
	for _, outputs := range visitOutputs[0] {
		if len(outputs) > 0 {
			baseOutputs = outputs
			break
		}
	}
	if len(baseOutputs) == 0 {
		run.ParityVerified = false
		run.ParityHash = ""
		for i, snap := range snaps {
			if snap == nil {
				continue
			}
			snap.ParityPassed = false
			if i == 0 {
				snap.ParityDetail = "baseline produced no parity output"
			} else {
				snap.ParityDetail = "baseline unavailable for parity comparison"
				if len(visitOutputs[i]) > 0 {
					snap.ParityHash = hashParityOutputs(visitOutputs[i][0])
				}
			}
		}
		return
	}

	baseHash := hashParityOutputs(baseOutputs)
	run.ParityHash = baseHash
	allMatched := true

	for i, snap := range snaps {
		if snap == nil {
			continue
		}
		if snap.GetError() != "" {
			snap.ParityPassed = false
			snap.ParityDetail = "candidate failed before parity comparison"
			allMatched = false
			continue
		}
		visits := visitOutputs[i]
		if len(visits) == 0 {
			snap.ParityPassed = false
			snap.ParityDetail = "candidate produced no parity output"
			allMatched = false
			continue
		}
		snap.ParityHash = hashParityOutputs(visits[0])
		passed := true
		detail := fmt.Sprintf("baseline reference across %d case(s)", len(baseOutputs))
		for vi, outputs := range visits {
			if i == 0 && vi == 0 {
				continue
			}
			ok, d := compareParityOutputs(baseOutputs, outputs)
			if !ok {
				passed = false
				detail = d
				break
			}
			if i > 0 {
				detail = d
			}
		}
		snap.ParityPassed = passed
		snap.ParityDetail = detail
		if !passed {
			allMatched = false
			warn := fmt.Sprintf("parity mismatch on candidate %s: %s", snap.GetName(), detail)
			if !slices.Contains(run.Warnings, warn) {
				run.Warnings = append(run.Warnings, warn)
			}
		}
	}
	run.ParityVerified = allMatched
}

// selectPromotableWinner picks the non-baseline candidate with the highest statistically
// significant decode tok/s speedup that passed error, thermal-drift, and (when enabled) parity checks.
func selectPromotableWinner(run *v1.BenchmarkRun, candidates []*v1.OnlineSweepCandidate) (winnerIdx int, reason string, ok bool) {
	if run == nil || len(candidates) < 2 {
		return -1, "promotion skipped: fewer than 2 candidates", false
	}

	snapByName := make(map[string]*v1.OnlineCandidateSnapshot, len(run.GetCandidateSnapshots()))
	for _, snap := range run.GetCandidateSnapshots() {
		if snap != nil {
			snapByName[snap.GetName()] = snap
		}
	}

	baseName := candidates[0].GetName()
	baseSnap := snapByName[baseName]
	if baseSnap == nil || baseSnap.GetError() != "" {
		return -1, "promotion skipped: baseline candidate failed", false
	}
	verifyParity := run.GetOnline().GetVerifyParity()
	if verifyParity && !baseSnap.GetParityPassed() {
		return -1, "promotion skipped: baseline parity verification failed", false
	}
	if baseSnap.GetThermalDriftDetected() {
		return -1, "promotion skipped: baseline thermal drift detected", false
	}

	trialCase := func(tr *v1.BenchmarkTrial, candName string) (string, bool) {
		if tr == nil {
			return "", false
		}
		if c := tr.GetPointParams()["candidate"]; c != "" {
			if c != candName {
				return "", false
			}
			if strings.HasPrefix(tr.GetName(), candName+"/") {
				return strings.TrimPrefix(tr.GetName(), candName+"/"), true
			}
			return tr.GetName(), true
		}
		if strings.HasPrefix(tr.GetName(), candName+"/") {
			return strings.TrimPrefix(tr.GetName(), candName+"/"), true
		}
		return "", false
	}

	baseTrials := map[string]*v1.BenchmarkTrial{}
	for _, tr := range run.GetTrials() {
		if caseName, match := trialCase(tr, baseName); match && tr.GetError() == "" {
			baseTrials[caseName] = tr
		}
	}
	if len(baseTrials) == 0 {
		return -1, "promotion skipped: baseline produced no successful trials", false
	}

	baseCaseNames := make([]string, 0, len(baseTrials))
	for caseName := range baseTrials {
		baseCaseNames = append(baseCaseNames, caseName)
	}
	slices.Sort(baseCaseNames)

	bestIdx := -1
	bestSpeedup := 1.0
	bestP := 1.0
	var rejections []string

	for i := 1; i < len(candidates); i++ {
		candName := candidates[i].GetName()
		snap := snapByName[candName]
		if snap == nil || snap.GetError() != "" {
			rejections = append(rejections, candName+": candidate failed")
			continue
		}
		if snap.GetThermalDriftDetected() {
			rejections = append(rejections, candName+": thermal drift detected")
			continue
		}
		if verifyParity && !snap.GetParityPassed() {
			rejections = append(rejections, candName+": parity mismatch")
			continue
		}

		candTrials := map[string]*v1.BenchmarkTrial{}
		for _, tr := range run.GetTrials() {
			if caseName, match := trialCase(tr, candName); match {
				candTrials[caseName] = tr
			}
		}

		var (
			matched       int
			failedCase    string
			anySigGain    bool
			anySigRegress bool
			logRatioSum   float64
			minGainP      = 1.0
		)
		for _, caseName := range baseCaseNames {
			bt := baseTrials[caseName]
			tr := candTrials[caseName]
			if tr == nil {
				continue
			}
			if tr.GetError() != "" {
				failedCase = caseName
				break
			}
			if bt.GetDecodeTokensPerSecond() <= 0 || tr.GetDecodeTokensPerSecond() <= 0 {
				continue
			}
			matched++
			ratio := tr.GetDecodeTokensPerSecond() / bt.GetDecodeTokensPerSecond()
			logRatioSum += math.Log(ratio)

			for _, pair := range comparableTrialSeries(bt, tr) {
				if pair.metric != "decode" {
					continue
				}
				tested, sig, _, p, _ := evaluateSeriesDiff(pair)
				if !tested || !sig {
					continue
				}
				if tr.GetDecodeTokensPerSecond() > bt.GetDecodeTokensPerSecond() {
					anySigGain = true
					if p < minGainP {
						minGainP = p
					}
				} else if tr.GetDecodeTokensPerSecond() < bt.GetDecodeTokensPerSecond() {
					anySigRegress = true
				}
			}
		}

		if failedCase != "" {
			rejections = append(rejections, candName+": case "+failedCase+" failed")
			continue
		}
		if matched == 0 {
			rejections = append(rejections, candName+": no matching decode trials")
			continue
		}
		if anySigRegress {
			rejections = append(rejections, candName+": significant decode regression")
			continue
		}
		geoSpeedup := math.Exp(logRatioSum / float64(matched))
		if geoSpeedup <= 1.0 {
			rejections = append(rejections, candName+": did not beat baseline decode throughput")
			continue
		}
		if !anySigGain {
			rejections = append(rejections, candName+": gain not statistically significant")
			continue
		}
		if geoSpeedup > bestSpeedup {
			bestIdx = i
			bestSpeedup = geoSpeedup
			bestP = minGainP
		}
	}

	if bestIdx < 1 {
		if len(rejections) == 0 {
			return -1, "promotion skipped: no candidate qualified", false
		}
		return -1, fmt.Sprintf("promotion skipped: no candidate qualified (%s)", strings.Join(rejections, "; ")), false
	}
	return bestIdx, fmt.Sprintf("promoted candidate %s (%.2fx decode speedup, p=%.4g)", candidates[bestIdx].GetName(), bestSpeedup, bestP), true
}
