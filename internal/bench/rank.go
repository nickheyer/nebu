package bench

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

// Rank loads the requested benchmark runs and ranks their candidate configurations subject to
// the objective, weights, and hard constraints in req.
func (m *Manager) Rank(ctx context.Context, req *v1.RankBenchmarksRequest) (*v1.RankBenchmarksResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: request is nil", ErrBenchmark)
	}
	ids := req.GetBenchmarkIds()
	if len(ids) == 0 {
		return nil, fmt.Errorf("%w: at least one benchmark_id is required", ErrBenchmark)
	}
	if len(ids) > 64 {
		return nil, fmt.Errorf("%w: at most 64 benchmark_ids are allowed", ErrBenchmark)
	}
	seen := make(map[string]bool, len(ids))
	runs := make([]*v1.BenchmarkRun, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		run, err := m.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("%w: at least one non-empty benchmark_id is required", ErrBenchmark)
	}
	return RankRuns(runs, req)
}

// RankRuns groups sweep points within each benchmark run into candidate configurations, enforces
// all constraints, and orders passing configurations by the requested objective.
func RankRuns(runs []*v1.BenchmarkRun, req *v1.RankBenchmarksRequest) (*v1.RankBenchmarksResponse, error) {
	if req == nil {
		req = &v1.RankBenchmarksRequest{}
	}
	objective := req.GetObjective()
	if objective == v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_UNSPECIFIED {
		objective = v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS
	}
	switch objective {
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS,
		v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS,
		v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS,
		v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN,
		v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED:
	default:
		return nil, fmt.Errorf("%w: unsupported ranking objective %v", ErrBenchmark, objective)
	}

	constraints := req.GetConstraints()
	weights := effectiveRankWeights(req.GetWeights())

	var all []rankedCandidate
	for _, run := range runs {
		if run == nil {
			continue
		}
		all = append(all, buildRankedConfigsForRun(run)...)
	}

	var passed []*v1.RankedBenchmarkConfig
	var rejected []*v1.RankedBenchmarkConfig

	for _, cand := range all {
		evaluateRankConstraints(cand, objective, constraints, weights)
		cfg := cand.cfg
		cfg.Passed = len(cfg.Violations) == 0
		if cfg.Passed {
			passed = append(passed, cfg)
		} else {
			rejected = append(rejected, cfg)
		}
	}

	scoreAndSortRanked(passed, objective, weights)
	for i, cfg := range passed {
		cfg.Rank = uint32(i + 1)
	}
	if limit := int(req.GetLimit()); limit > 0 && len(passed) > limit {
		passed = passed[:limit]
	}

	slices.SortFunc(rejected, func(a, b *v1.RankedBenchmarkConfig) int {
		if c := strings.Compare(a.GetBenchmarkId(), b.GetBenchmarkId()); c != 0 {
			return c
		}
		return strings.Compare(a.GetConfigKey(), b.GetConfigKey())
	})

	resp := &v1.RankBenchmarksResponse{
		Objective:      objective,
		Ranked:         passed,
		TotalEvaluated: uint32(len(all)),
	}
	if req.GetIncludeRejected() {
		resp.Rejected = rejected
	}
	return resp, nil
}

type configGroup struct {
	key        string
	params     map[string]string
	trials     []*v1.BenchmarkTrial
	trialNames []string
}

type rankedCandidate struct {
	cfg          *v1.RankedBenchmarkConfig
	hasCV        bool
	okTrials     int
	failedTrials int
	firstErr     string
}

func buildRankedConfigsForRun(run *v1.BenchmarkRun) []rankedCandidate {
	if len(run.GetTrials()) == 0 {
		return nil
	}

	groups := map[string]*configGroup{}
	var order []string

	for _, tr := range run.GetTrials() {
		if tr == nil {
			continue
		}
		pm := extractConfigParams(run, tr)
		key := canonicalConfigKey(pm)
		g := groups[key]
		if g == nil {
			g = &configGroup{
				key:    key,
				params: pm,
			}
			groups[key] = g
			order = append(order, key)
		}
		g.trials = append(g.trials, tr)
		if name := tr.GetName(); name != "" {
			g.trialNames = append(g.trialNames, name)
		}
	}

	snapByCand := make(map[string]*v1.OnlineCandidateSnapshot, len(run.GetCandidateSnapshots()))
	for _, snap := range run.GetCandidateSnapshots() {
		if snap != nil && snap.GetName() != "" {
			snapByCand[snap.GetName()] = snap
		}
	}

	singleGroup := len(order) == 1
	runVRAM, hasRunVRAM := deviceVRAMBytes(run)

	out := make([]rankedCandidate, 0, len(order))
	for _, key := range order {
		g := groups[key]
		cand := summarizeConfigGroup(run, g, snapByCand[g.params["candidate"]], singleGroup, runVRAM, hasRunVRAM)
		out = append(out, cand)
	}
	return out
}

func extractConfigParams(run *v1.BenchmarkRun, trial *v1.BenchmarkTrial) map[string]string {
	pm := extractTrialPointParams(run, trial)
	// Strip workload-only keys so pp512 and tg128 of the same configuration merge into one config.
	for _, wk := range []string{"prompt_tokens", "gen_tokens", "depth_tokens", "pad_tokens", "max_tokens"} {
		delete(pm, wk)
	}
	return redact.Params(pm)
}

func canonicalConfigKey(params map[string]string) string {
	if len(params) == 0 {
		return "default"
	}
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+params[k])
	}
	return strings.Join(parts, ",")
}

func summarizeConfigGroup(
	run *v1.BenchmarkRun,
	g *configGroup,
	snap *v1.OnlineCandidateSnapshot,
	singleGroup bool,
	runVRAM uint64,
	hasRunVRAM bool,
) rankedCandidate {
	var (
		decSum, preSum, ttftSum, energySum float64
		decN, preN, ttftN, energyN         int
		powerSum                           float64
		powerN                             int
		maxCtx                             uint32
		peakVRAM                           uint64
		minHeadroom                        uint64
		hasHeadroom                        bool
		maxCV                              float64
		hasCV                              bool
		okTrials                           int
		failedTrials                       int
		firstErr                           string
		sawTrialAff                        bool
		trialAffOK                         = true
		reliable                           = true
	)

	for _, tr := range g.trials {
		if tr.GetError() != "" {
			failedTrials++
			reliable = false
			if firstErr == "" {
				firstErr = tr.GetError()
			}
			continue
		}
		okTrials++
		if v := tr.GetDecodeTokensPerSecond(); v > 0 {
			decSum += v
			decN++
		}
		if v := tr.GetPromptTokensPerSecond(); v > 0 {
			preSum += v
			preN++
		}
		if v := tr.GetTtftMs(); v > 0 {
			ttftSum += v
			ttftN++
		}
		if v := tr.GetEnergyJoulesPerToken(); v > 0 {
			energySum += v
			energyN++
		}
		if pwr := trialPowerWatts(tr); pwr > 0 {
			powerSum += pwr
			powerN++
		}
		if tr.GetContextCapacity() > maxCtx {
			maxCtx = tr.GetContextCapacity()
		}
		if pv := tr.GetHardware().GetGpuVramPeakBytes(); pv > peakVRAM {
			peakVRAM = pv
		}
		if hr := tr.GetVramHeadroomBytes(); hr > 0 {
			if !hasHeadroom || hr < minHeadroom {
				minHeadroom = hr
				hasHeadroom = true
			}
		}
		promptSamples := tr.GetPromptSamplesTps()
		if len(promptSamples) == 0 && tr.GetDecodeTokensPerSecond() == 0 {
			promptSamples = tr.GetSamplesTps()
		}
		for _, pair := range []struct {
			samples []float64
			stats   *v1.BenchmarkSampleStats
		}{
			{tr.GetSamplesTps(), tr.GetDecodeStats()},
			{promptSamples, tr.GetPromptStats()},
			{tr.GetTtftSamplesMs(), tr.GetTtftStats()},
		} {
			if cv, ok := trialSeriesCV(pair.samples, pair.stats); ok {
				hasCV = true
				if cv > maxCV {
					maxCV = cv
				}
			}
		}
		if rep := tr.GetAffinityReport(); rep != nil {
			sawTrialAff = true
			if !rep.GetAchieved() {
				trialAffOK = false
			}
		}
		warns := tr.GetReliabilityWarnings()
		if len(warns) == 0 {
			warns = evaluateTrialReliability(tr)
		}
		if hasSevereReliabilityWarning(warns) {
			reliable = false
		}
	}

	if okTrials == 0 {
		reliable = false
	}

	var decodeTPS, prefillTPS, ttftMs, energy float64
	if decN > 0 {
		decodeTPS = decSum / float64(decN)
	}
	if preN > 0 {
		prefillTPS = preSum / float64(preN)
	}
	if ttftN > 0 {
		ttftMs = ttftSum / float64(ttftN)
	}
	if energyN > 0 {
		energy = energySum / float64(energyN)
	} else if decodeTPS > 0 {
		var avgPwr float64
		if powerN > 0 {
			avgPwr = powerSum / float64(powerN)
		} else if singleGroup && run.GetHardware() != nil {
			avgPwr = cmp.Or(run.GetHardware().GetGpuPowerActiveAvgWatts(), run.GetHardware().GetGpuPowerAvgWatts())
		}
		if avgPwr > 0 {
			energy = avgPwr / decodeTPS
		}
	}

	if maxCtx == 0 {
		if raw := run.GetParams()["n_ctx"]; raw != "" {
			if v, ok := parsePositiveUint32(raw); ok {
				maxCtx = v
			}
		}
	}
	if peakVRAM == 0 {
		if snap != nil {
			for _, meas := range snap.GetMeasurements() {
				if meas.GetKey() == estimate.DeviceUsedKey && meas.GetBytes() > peakVRAM {
					peakVRAM = meas.GetBytes()
				}
			}
		}
		if peakVRAM == 0 && singleGroup && hasRunVRAM {
			peakVRAM = runVRAM
		}
	}

	affAchieved := false
	switch {
	case sawTrialAff:
		affAchieved = trialAffOK
	case snap != nil && snap.GetAffinityReport() != nil:
		affAchieved = snap.GetAffinityReport().GetAchieved()
	case run.GetAffinityReport() != nil:
		affAchieved = run.GetAffinityReport().GetAchieved()
	}

	cfg := &v1.RankedBenchmarkConfig{
		BenchmarkId:          run.GetId(),
		BenchmarkName:        run.GetName(),
		ConfigKey:            g.key,
		Params:               cloneStringMap(g.params),
		DecodeTps:            decodeTPS,
		PrefillTps:           prefillTPS,
		TtftMs:               ttftMs,
		EnergyJoulesPerToken: energy,
		ContextCapacity:      maxCtx,
		VramPeakBytes:        peakVRAM,
		VramHeadroomBytes:    minHeadroom,
		MaxCv:                maxCV,
		AffinityAchieved:     affAchieved,
		Reliable:             reliable,
		TrialNames:           slices.Clone(g.trialNames),
	}
	if okTrials == 0 {
		msg := "all trials failed"
		if firstErr != "" {
			msg = "all trials failed: " + firstErr
		}
		cfg.Violations = append(cfg.Violations, msg)
	}
	return rankedCandidate{
		cfg:          cfg,
		hasCV:        hasCV,
		okTrials:     okTrials,
		failedTrials: failedTrials,
		firstErr:     firstErr,
	}
}

func trialSeriesCV(samples []float64, st *v1.BenchmarkSampleStats) (float64, bool) {
	if st != nil && st.GetCount() >= 2 {
		cv := st.GetCv()
		if cv == 0 && st.GetMean() > 0 && st.GetStddev() > 0 {
			cv = st.GetStddev() / st.GetMean()
		}
		return cv, true
	}
	if finite := finiteSamples(samples); len(finite) >= 2 {
		computed := computeSampleStats(finite)
		return computed.GetCv(), true
	}
	return 0, false
}

func evaluateRankConstraints(
	cand rankedCandidate,
	objective v1.BenchmarkRankObjective,
	c *v1.BenchmarkRankConstraints,
	w rankWeights,
) {
	cfg := cand.cfg
	if c != nil {
		if c.GetMinContextCapacity() > 0 && cfg.GetContextCapacity() < c.GetMinContextCapacity() {
			cfg.Violations = append(cfg.Violations,
				fmt.Sprintf("context_capacity %d < min_context_capacity %d", cfg.GetContextCapacity(), c.GetMinContextCapacity()))
		}
		if c.GetMinVramHeadroomBytes() > 0 && cfg.GetVramHeadroomBytes() < c.GetMinVramHeadroomBytes() {
			cfg.Violations = append(cfg.Violations,
				fmt.Sprintf("vram_headroom_bytes %s < min_vram_headroom_bytes %s",
					estimate.Human(cfg.GetVramHeadroomBytes()), estimate.Human(c.GetMinVramHeadroomBytes())))
		}
		if c.GetMaxCv() > 0 {
			if !cand.hasCV {
				cfg.Violations = append(cfg.Violations,
					fmt.Sprintf("variance (CV) unavailable (need >=2 repetitions to verify max_cv <= %.4f)", c.GetMaxCv()))
			} else if cfg.GetMaxCv() > c.GetMaxCv() {
				cfg.Violations = append(cfg.Violations,
					fmt.Sprintf("max_cv %.4f > max_cv %.4f", cfg.GetMaxCv(), c.GetMaxCv()))
			}
		}
		if c.GetMinPrefillTps() > 0 && cfg.GetPrefillTps() < c.GetMinPrefillTps() {
			cfg.Violations = append(cfg.Violations,
				fmt.Sprintf("prefill_tps %.2f < min_prefill_tps %.2f", cfg.GetPrefillTps(), c.GetMinPrefillTps()))
		}
		if c.GetMinDecodeTps() > 0 && cfg.GetDecodeTps() < c.GetMinDecodeTps() {
			cfg.Violations = append(cfg.Violations,
				fmt.Sprintf("decode_tps %.2f < min_decode_tps %.2f", cfg.GetDecodeTps(), c.GetMinDecodeTps()))
		}
		if c.GetMaxTtftMs() > 0 && (cfg.GetTtftMs() <= 0 || cfg.GetTtftMs() > c.GetMaxTtftMs()) {
			if cfg.GetTtftMs() <= 0 {
				cfg.Violations = append(cfg.Violations,
					fmt.Sprintf("ttft_ms unavailable (required <= %.2f ms)", c.GetMaxTtftMs()))
			} else {
				cfg.Violations = append(cfg.Violations,
					fmt.Sprintf("ttft_ms %.2f > max_ttft_ms %.2f", cfg.GetTtftMs(), c.GetMaxTtftMs()))
			}
		}
		if c.GetRequireAffinityAchieved() && !cfg.GetAffinityAchieved() {
			cfg.Violations = append(cfg.Violations, "affinity not achieved")
		}
		if c.GetExcludeUnreliable() && !cfg.GetReliable() {
			if cand.failedTrials > 0 && cand.okTrials > 0 {
				msg := fmt.Sprintf("unreliable measurements (%d/%d trials failed", cand.failedTrials, cand.okTrials+cand.failedTrials)
				if cand.firstErr != "" {
					msg += ": " + cand.firstErr
				}
				msg += ")"
				cfg.Violations = append(cfg.Violations, msg)
			} else {
				cfg.Violations = append(cfg.Violations, "unreliable measurements (warning or critical reliability warnings)")
			}
		}
	}

	switch objective {
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS:
		if cfg.GetDecodeTps() <= 0 {
			cfg.Violations = append(cfg.Violations, "missing decode_tps for objective")
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS:
		if cfg.GetPrefillTps() <= 0 {
			cfg.Violations = append(cfg.Violations, "missing prefill_tps for objective")
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS:
		if cfg.GetTtftMs() <= 0 {
			cfg.Violations = append(cfg.Violations, "missing ttft_ms for objective")
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN:
		if cfg.GetEnergyJoulesPerToken() <= 0 {
			cfg.Violations = append(cfg.Violations, "missing energy_joules_per_token for objective")
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED:
		hasAny := (w.decode > 0 && cfg.GetDecodeTps() > 0) ||
			(w.prefill > 0 && cfg.GetPrefillTps() > 0) ||
			(w.ttft > 0 && cfg.GetTtftMs() > 0) ||
			(w.energy > 0 && cfg.GetEnergyJoulesPerToken() > 0)
		if !hasAny {
			cfg.Violations = append(cfg.Violations, "missing weighted objective metrics")
		}
	}
}

type rankWeights struct {
	decode  float64
	prefill float64
	ttft    float64
	energy  float64
	total   float64
}

func effectiveRankWeights(in *v1.BenchmarkRankWeights) rankWeights {
	w := rankWeights{}
	if in != nil {
		w.decode = max(in.GetDecodeTps(), 0)
		w.prefill = max(in.GetPrefillTps(), 0)
		w.ttft = max(in.GetTtftMs(), 0)
		w.energy = max(in.GetEnergyPerToken(), 0)
	}
	w.total = w.decode + w.prefill + w.ttft + w.energy
	if w.total == 0 {
		w.decode = 1.0
		w.total = 1.0
	}
	return w
}

func scoreAndSortRanked(items []*v1.RankedBenchmarkConfig, objective v1.BenchmarkRankObjective, w rankWeights) {
	if len(items) == 0 {
		return
	}

	lowerIsBetter := false
	switch objective {
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS:
		for _, it := range items {
			it.Score = it.GetDecodeTps()
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS:
		for _, it := range items {
			it.Score = it.GetPrefillTps()
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS:
		lowerIsBetter = true
		for _, it := range items {
			it.Score = it.GetTtftMs()
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN:
		lowerIsBetter = true
		for _, it := range items {
			it.Score = it.GetEnergyJoulesPerToken()
		}
	case v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED:
		decMin, decMax := metricBounds(items, func(c *v1.RankedBenchmarkConfig) float64 { return c.GetDecodeTps() })
		preMin, preMax := metricBounds(items, func(c *v1.RankedBenchmarkConfig) float64 { return c.GetPrefillTps() })
		ttftMin, ttftMax := metricBounds(items, func(c *v1.RankedBenchmarkConfig) float64 { return c.GetTtftMs() })
		engMin, engMax := metricBounds(items, func(c *v1.RankedBenchmarkConfig) float64 { return c.GetEnergyJoulesPerToken() })

		for _, it := range items {
			var score float64
			if w.decode > 0 {
				score += w.decode * normalizeMetric(it.GetDecodeTps(), decMin, decMax, false)
			}
			if w.prefill > 0 {
				score += w.prefill * normalizeMetric(it.GetPrefillTps(), preMin, preMax, false)
			}
			if w.ttft > 0 {
				score += w.ttft * normalizeMetric(it.GetTtftMs(), ttftMin, ttftMax, true)
			}
			if w.energy > 0 {
				score += w.energy * normalizeMetric(it.GetEnergyJoulesPerToken(), engMin, engMax, true)
			}
			it.Score = score / w.total
		}
	}

	slices.SortFunc(items, func(a, b *v1.RankedBenchmarkConfig) int {
		if diff := math.Abs(a.GetScore() - b.GetScore()); diff > 1e-12 {
			if lowerIsBetter {
				if a.GetScore() < b.GetScore() {
					return -1
				}
				return 1
			}
			if a.GetScore() > b.GetScore() {
				return -1
			}
			return 1
		}
		if c := strings.Compare(a.GetConfigKey(), b.GetConfigKey()); c != 0 {
			return c
		}
		return strings.Compare(a.GetBenchmarkId(), b.GetBenchmarkId())
	})
}

func metricBounds(items []*v1.RankedBenchmarkConfig, get func(*v1.RankedBenchmarkConfig) float64) (minVal, maxVal float64) {
	first := true
	for _, it := range items {
		v := get(it)
		if v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		if first {
			minVal, maxVal = v, v
			first = false
		} else {
			if v < minVal {
				minVal = v
			}
			if v > maxVal {
				maxVal = v
			}
		}
	}
	return minVal, maxVal
}

func normalizeMetric(val, minVal, maxVal float64, invert bool) float64 {
	if val <= 0 || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0
	}
	span := maxVal - minVal
	if span <= 1e-12 {
		return 1.0
	}
	norm := (val - minVal) / span
	if invert {
		return 1.0 - norm
	}
	return norm
}
