package bench

import (
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// CompareRuns builds a structured A/B comparison between baseline and candidate.
func CompareRuns(baseline, candidate *v1.BenchmarkRun) *v1.BenchmarkComparison {
	cmp := &v1.BenchmarkComparison{
		Baseline:        cloneRun(baseline),
		Candidate:       cloneRun(candidate),
		ParamDiffs:      diffParams(baseline.GetParams(), candidate.GetParams()),
		InstallChanged:  installChanged(baseline, candidate),
		AffinityChanged: affinityChanged(baseline, candidate),
		Trials:          diffTrials(baseline.GetTrials(), candidate.GetTrials()),
	}

	baseSum := baseline.GetSummary()
	candSum := candidate.GetSummary()
	baseDec := baseSum.GetDecodeTokensPerSecond()
	candDec := candSum.GetDecodeTokensPerSecond()
	if baseDec > 0 && candDec > 0 {
		cmp.DecodeSpeedup = candDec / baseDec
	}

	baseMs := effectiveMsPerToken(baseSum.GetMsPerToken(), baseDec)
	candMs := effectiveMsPerToken(candSum.GetMsPerToken(), candDec)
	if baseMs > 0 && candMs > 0 {
		cmp.MsPerTokenDelta = candMs - baseMs
	}

	basePrompt := baseSum.GetPromptTokensPerSecond()
	candPrompt := candSum.GetPromptTokensPerSecond()
	if basePrompt > 0 && candPrompt > 0 {
		cmp.PromptSpeedup = candPrompt / basePrompt
	}

	baseVRAM, okBase := deviceVRAMBytes(baseline)
	candVRAM, okCand := deviceVRAMBytes(candidate)
	if okBase && okCand {
		cmp.DeviceVramDeltaBytes = int64(candVRAM) - int64(baseVRAM)
	}

	return cmp
}

func cloneRun(run *v1.BenchmarkRun) *v1.BenchmarkRun {
	if run == nil {
		return nil
	}
	return proto.Clone(run).(*v1.BenchmarkRun)
}

func effectiveMsPerToken(ms, decodeTPS float64) float64 {
	if ms > 0 {
		return ms
	}
	if decodeTPS > 0 {
		return 1000.0 / decodeTPS
	}
	return 0
}

// deviceVRAMBytes extracts device VRAM usage from device.used, allocation sums under device.*, or GPU sampler peak.
func deviceVRAMBytes(run *v1.BenchmarkRun) (uint64, bool) {
	if run == nil {
		return 0, false
	}
	var sum uint64
	foundAlloc := false
	for _, m := range run.GetMeasurements() {
		key := m.GetKey()
		if key == estimate.DeviceUsedKey && m.GetBytes() > 0 {
			return m.GetBytes(), true
		}
		if !strings.HasPrefix(key, "device.") {
			continue
		}
		switch key {
		case "device.total", "device.free", "device.unaccounted", "device.failed":
			continue
		}
		if m.GetBytes() > 0 {
			sum += m.GetBytes()
			foundAlloc = true
		}
	}
	if foundAlloc {
		return sum, true
	}
	if peak := run.GetHardware().GetGpuVramPeakBytes(); peak > 0 {
		return peak, true
	}
	return 0, false
}

func diffParams(base, cand map[string]string) []*v1.ParamDiff {
	keys := make([]string, 0, len(base)+len(cand))
	seen := make(map[string]bool, len(base)+len(cand))
	for k := range base {
		seen[k] = true
		keys = append(keys, k)
	}
	for k := range cand {
		if !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var diffs []*v1.ParamDiff
	for _, k := range keys {
		bv, cv := base[k], cand[k]
		if bv != cv {
			diffs = append(diffs, &v1.ParamDiff{
				Key:       k,
				Baseline:  bv,
				Candidate: cv,
			})
		}
	}
	return diffs
}

func installChanged(baseline, candidate *v1.BenchmarkRun) bool {
	return baseline.GetInstallId() != candidate.GetInstallId() ||
		baseline.GetBuildCommit() != candidate.GetBuildCommit()
}

func affinityChanged(baseline, candidate *v1.BenchmarkRun) bool {
	baseAff := affinity.Normalize(baseline.GetAffinity())
	candAff := affinity.Normalize(candidate.GetAffinity())
	return !proto.Equal(baseAff, candAff)
}

func diffTrials(baseTrials, candTrials []*v1.BenchmarkTrial) []*v1.BenchmarkTrialDiff {
	if len(baseTrials) == 0 || len(candTrials) == 0 {
		return nil
	}
	byName := make(map[string]*v1.BenchmarkTrial, len(candTrials))
	for _, ct := range candTrials {
		if ct.GetName() == "" {
			continue
		}
		if _, exists := byName[ct.GetName()]; !exists {
			byName[ct.GetName()] = ct
		}
	}
	var out []*v1.BenchmarkTrialDiff
	for _, bt := range baseTrials {
		ct, ok := byName[bt.GetName()]
		if !ok {
			continue
		}
		baseDec := bt.GetDecodeTokensPerSecond()
		candDec := ct.GetDecodeTokensPerSecond()
		baseMs := effectiveMsPerToken(bt.GetMsPerToken(), baseDec)
		candMs := effectiveMsPerToken(ct.GetMsPerToken(), candDec)
		basePrompt := bt.GetPromptTokensPerSecond()
		candPrompt := ct.GetPromptTokensPerSecond()

		diff := &v1.BenchmarkTrialDiff{
			Name:                bt.GetName(),
			BaselineDecodeTps:   baseDec,
			CandidateDecodeTps:  candDec,
			BaselineMsPerToken:  baseMs,
			CandidateMsPerToken: candMs,
			BaselinePromptTps:   basePrompt,
			CandidatePromptTps:  candPrompt,
			BaselineTtftMs:      bt.GetTtftMs(),
			CandidateTtftMs:     ct.GetTtftMs(),
			BaselineAcceptance:  bt.GetDraftAcceptanceRate(),
			CandidateAcceptance: ct.GetDraftAcceptanceRate(),
		}
		if baseDec > 0 && candDec > 0 {
			diff.DecodeSpeedup = candDec / baseDec
		}
		if baseMs > 0 && candMs > 0 {
			diff.MsPerTokenDelta = candMs - baseMs
		}
		if basePrompt > 0 && candPrompt > 0 {
			diff.PromptSpeedup = candPrompt / basePrompt
		}
		out = append(out, diff)
	}
	return out
}
