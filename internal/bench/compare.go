package bench

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// ErrInvalidField reports an unknown comparison field selection name.
var ErrInvalidField = errors.New("invalid comparison field")

// CompareOptions configures trial matching dimensions and pre-match filters for A/B comparisons.
type CompareOptions struct {
	MatchDimensions []string
	IgnoreParams    []string
	BaselineFilter  map[string]string
	CandidateFilter map[string]string
}

// CompareRuns builds a structured A/B comparison between baseline and candidate using automatic
// normalized workload and varying-dimension matching.
func CompareRuns(baseline, candidate *v1.BenchmarkRun) *v1.BenchmarkComparison {
	return CompareRunsWithOptions(baseline, candidate, CompareOptions{})
}

// CompareRunsWithOptions builds a structured A/B comparison matching trials by normalized workload
// and configuration parameters, computing headline deltas strictly over matched comparable points.
func CompareRunsWithOptions(baseline, candidate *v1.BenchmarkRun, opts CompareOptions) *v1.BenchmarkComparison {
	cmp := &v1.BenchmarkComparison{
		Baseline:        cloneRun(baseline),
		Candidate:       cloneRun(candidate),
		ParamDiffs:      diffParams(baseline.GetParams(), candidate.GetParams()),
		InstallChanged:  installChanged(baseline, candidate),
		AffinityChanged: affinityChanged(baseline, candidate),
	}

	kindMismatch := baseline.GetKind() != v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED &&
		candidate.GetKind() != v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED &&
		baseline.GetKind() != candidate.GetKind()
	if kindMismatch {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("incompatible benchmark kinds: baseline is %s while candidate is %s", baseline.GetKind(), candidate.GetKind()))
		cmp.Comparable = false
		cmp.Inconclusive = true
		return cmp
	}

	if bRepo, cRepo := strings.TrimSpace(baseline.GetRepo()), strings.TrimSpace(candidate.GetRepo()); bRepo != "" && cRepo != "" && bRepo != cRepo {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("different model repositories: baseline=%q vs candidate=%q", bRepo, cRepo))
	} else if bGrp, cGrp := strings.TrimSpace(baseline.GetGroup()), strings.TrimSpace(candidate.GetGroup()); bGrp != "" && cGrp != "" && bGrp != cGrp {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("different model weight groups: baseline=%q vs candidate=%q", bGrp, cGrp))
	}
	if bRT, cRT := strings.TrimSpace(baseline.GetRuntimeId()), strings.TrimSpace(candidate.GetRuntimeId()); bRT != "" && cRT != "" && bRT != cRT {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("different runtimes: baseline=%q vs candidate=%q", bRT, cRT))
	}

	baseItems := prepareComparableTrials(baseline, opts.BaselineFilter)
	candItems := prepareComparableTrials(candidate, opts.CandidateFilter)

	// When neither run carries per-trial records at all (summary-only records) and no filters
	// were requested, fall back to run-level summary deltas while marking the comparison inconclusive.
	if len(baseline.GetTrials()) == 0 && len(candidate.GetTrials()) == 0 {
		cmp.Inconclusive = true
		if len(opts.BaselineFilter) > 0 || len(opts.CandidateFilter) > 0 {
			cmp.Comparable = false
			cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings, "filters excluded all trials from both baseline and candidate")
			return cmp
		}
		baseSum := baseline.GetSummary()
		candSum := candidate.GetSummary()
		baseDec := baseSum.GetDecodeTokensPerSecond()
		candDec := candSum.GetDecodeTokensPerSecond()
		if baseDec > 0 && candDec > 0 {
			cmp.DecodeSpeedup = candDec / baseDec
			cmp.Comparable = true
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
			cmp.Comparable = true
		}
		if baseVRAM, okBase := deviceVRAMBytes(baseline); okBase {
			if candVRAM, okCand := deviceVRAMBytes(candidate); okCand {
				cmp.DeviceVramDeltaBytes = int64(candVRAM) - int64(baseVRAM)
			}
		}
		if cmp.Comparable {
			cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings, "runs contain no per-trial records; headline deltas fell back to run-level summaries")
		}
		return cmp
	}

	if len(baseItems) == 0 && len(candItems) == 0 {
		cmp.Comparable = false
		cmp.Inconclusive = true
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings, "filters excluded all trials from both baseline and candidate")
		return cmp
	}

	matchDims := resolveMatchDimensions(baseItems, candItems, opts.MatchDimensions, opts.IgnoreParams)
	cmp.MatchedDimensions = matchDims

	candByKey := make(map[string][]*comparableTrial, len(candItems))
	for _, ci := range candItems {
		key := trialMatchKey(ci.workload, ci.params, matchDims)
		candByKey[key] = append(candByKey[key], ci)
	}

	var matchedDiffs []*v1.BenchmarkTrialDiff
	var unmatchedBase []string
	var (
		baseDecSum, candDecSum       float64
		decPairs                     int
		baseMsSum, candMsSum         float64
		msPairs                      int
		basePromptSum, candPromptSum float64
		promptPairs                  int
		matchedBaseVRAMPeak          uint64
		matchedCandVRAMPeak          uint64
		vramPairs                    int
		sigCount                     int
		overlapCount                 int
		lowRepCount                  int
		testedCount                  int
	)

	for _, bi := range baseItems {
		key := trialMatchKey(bi.workload, bi.params, matchDims)
		queue := candByKey[key]
		if len(queue) == 0 {
			unmatchedBase = append(unmatchedBase, bi.trial.GetName())
			continue
		}
		ci := queue[0]
		candByKey[key] = queue[1:]

		bt, ct := bi.trial, ci.trial
		baseDec := bt.GetDecodeTokensPerSecond()
		candDec := ct.GetDecodeTokensPerSecond()
		baseMs := effectiveMsPerToken(bt.GetMsPerToken(), baseDec)
		candMs := effectiveMsPerToken(ct.GetMsPerToken(), candDec)
		basePrompt := bt.GetPromptTokensPerSecond()
		candPrompt := ct.GetPromptTokensPerSecond()

		diffName := bt.GetName()
		matchedParams := make(map[string]string, len(matchDims))
		if len(matchDims) > 0 {
			var suffix []string
			for _, dim := range matchDims {
				if v, ok := bi.params[dim]; ok && v != "" {
					matchedParams[dim] = v
					suffix = append(suffix, dim+"="+v)
				}
			}
			if len(suffix) > 0 {
				diffName = bi.workload + "/" + strings.Join(suffix, ",")
			} else {
				diffName = bi.workload
			}
		}

		diff := &v1.BenchmarkTrialDiff{
			Name:                diffName,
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
			BaselineVramBytes:   bt.GetHardware().GetGpuVramPeakBytes(),
			CandidateVramBytes:  ct.GetHardware().GetGpuVramPeakBytes(),
			BaselinePowerWatts:  trialPowerWatts(bt),
			CandidatePowerWatts: trialPowerWatts(ct),
		}
		if len(matchedParams) > 0 {
			diff.MatchedParams = matchedParams
		}
		if baseDec > 0 && candDec > 0 {
			diff.DecodeSpeedup = candDec / baseDec
			if bt.GetError() == "" && ct.GetError() == "" {
				baseDecSum += baseDec
				candDecSum += candDec
				decPairs++
			}
		}
		if baseMs > 0 && candMs > 0 {
			diff.MsPerTokenDelta = candMs - baseMs
			if bt.GetError() == "" && ct.GetError() == "" {
				baseMsSum += baseMs
				candMsSum += candMs
				msPairs++
			}
		}
		if basePrompt > 0 && candPrompt > 0 {
			diff.PromptSpeedup = candPrompt / basePrompt
			if bt.GetError() == "" && ct.GetError() == "" {
				basePromptSum += basePrompt
				candPromptSum += candPrompt
				promptPairs++
			}
		}
		if diff.BaselineVramBytes > 0 && diff.CandidateVramBytes > 0 {
			diff.VramDeltaBytes = int64(diff.CandidateVramBytes) - int64(diff.BaselineVramBytes)
			if diff.BaselineVramBytes > matchedBaseVRAMPeak {
				matchedBaseVRAMPeak = diff.BaselineVramBytes
			}
			if diff.CandidateVramBytes > matchedCandVRAMPeak {
				matchedCandVRAMPeak = diff.CandidateVramBytes
			}
			vramPairs++
		}

		sig, overlap, pVal, diffWarns := evaluateDiffReliability(bt, ct)
		diff.StatisticallySignificant = sig
		diff.OverlappingDistributions = overlap
		diff.PValue = pVal
		diff.ReliabilityWarnings = diffWarns
		if bt.GetError() == "" && ct.GetError() == "" && (baseDec > 0 && candDec > 0 || basePrompt > 0 && candPrompt > 0) {
			testedCount++
			if sig {
				sigCount++
			}
			if overlap {
				overlapCount++
			}
			for _, w := range diffWarns {
				if w.GetCode() == reliabilityCodeInsufficientReps {
					lowRepCount++
					break
				}
			}
		}

		matchedDiffs = append(matchedDiffs, diff)
	}

	var unmatchedCand []string
	for _, ci := range candItems {
		key := trialMatchKey(ci.workload, ci.params, matchDims)
		if rem := candByKey[key]; len(rem) > 0 {
			for i, item := range rem {
				if item == ci {
					unmatchedCand = append(unmatchedCand, ci.trial.GetName())
					candByKey[key] = append(rem[:i], rem[i+1:]...)
					break
				}
			}
		}
	}

	cmp.Trials = matchedDiffs
	cmp.MatchedTrialCount = uint32(len(matchedDiffs))
	cmp.UnmatchedBaselineTrials = unmatchedBase
	cmp.UnmatchedCandidateTrials = unmatchedCand
	cmp.Comparable = len(matchedDiffs) > 0

	if len(unmatchedBase) > 0 {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("%d baseline trial(s) had no matching candidate configuration (%s)", len(unmatchedBase), summarizeTrialList(unmatchedBase)))
	}
	if len(unmatchedCand) > 0 {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			fmt.Sprintf("%d candidate trial(s) had no matching baseline configuration (%s)", len(unmatchedCand), summarizeTrialList(unmatchedCand)))
	}

	if !cmp.Comparable {
		cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
			"no comparable trials matched between baseline and candidate; headline speedups omitted")
		cmp.Inconclusive = true
		return cmp
	}

	// Compute headline metrics strictly across matched comparable trials.
	if decPairs > 0 && baseDecSum > 0 {
		cmp.DecodeSpeedup = candDecSum / baseDecSum
	}
	if msPairs > 0 {
		cmp.MsPerTokenDelta = (candMsSum - baseMsSum) / float64(msPairs)
	}
	if promptPairs > 0 && basePromptSum > 0 {
		cmp.PromptSpeedup = candPromptSum / basePromptSum
	}

	if vramPairs > 0 {
		cmp.DeviceVramDeltaBytes = int64(matchedCandVRAMPeak) - int64(matchedBaseVRAMPeak)
	} else {
		unmatchedSweepConfigs := len(matchDims) > 0 && (len(unmatchedBase) > 0 || len(unmatchedCand) > 0)
		if !unmatchedSweepConfigs {
			if baseVRAM, okBase := deviceVRAMBytes(baseline); okBase {
				if candVRAM, okCand := deviceVRAMBytes(candidate); okCand {
					cmp.DeviceVramDeltaBytes = int64(candVRAM) - int64(baseVRAM)
				}
			}
		} else {
			cmp.CompatibilityWarnings = append(cmp.CompatibilityWarnings,
				"run-level VRAM delta omitted because unmatched sweep configurations exist without per-trial GPU VRAM telemetry")
		}
	}

	// Aggregate statistical reliability and determine whether headline differences are conclusive.
	cmp.ReliabilityWarnings = summarizeComparisonReliability(matchedDiffs, testedCount, sigCount, overlapCount, lowRepCount)
	if testedCount > 0 && sigCount == 0 {
		cmp.Inconclusive = true
	}

	return cmp
}

type comparableTrial struct {
	trial    *v1.BenchmarkTrial
	workload string
	params   map[string]string
}

func prepareComparableTrials(run *v1.BenchmarkRun, filter map[string]string) []*comparableTrial {
	if run == nil || len(run.GetTrials()) == 0 {
		return nil
	}
	normFilter := normalizeFilterMap(filter)
	out := make([]*comparableTrial, 0, len(run.GetTrials()))
	for _, tr := range run.GetTrials() {
		if tr == nil {
			continue
		}
		wk := trialWorkloadKey(run, tr)
		pm := extractTrialPointParams(run, tr)
		if !matchesTrialFilter(tr, wk, pm, normFilter) {
			continue
		}
		out = append(out, &comparableTrial{
			trial:    tr,
			workload: wk,
			params:   pm,
		})
	}
	return out
}

func normalizeFilterMap(raw map[string]string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		nk := normalizeParamKey(k)
		if nk == "" {
			continue
		}
		out[nk] = normalizeParamValue(nk, v)
	}
	return out
}

func matchesTrialFilter(tr *v1.BenchmarkTrial, workload string, params map[string]string, filter map[string]string) bool {
	if len(filter) == 0 {
		return true
	}
	for k, want := range filter {
		switch k {
		case "trial", "name":
			if strings.TrimSpace(tr.GetName()) != want {
				return false
			}
		case "workload":
			if workload != want {
				return false
			}
		default:
			if got, ok := params[k]; !ok || got != want {
				return false
			}
		}
	}
	return true
}

func resolveMatchDimensions(baseItems, candItems []*comparableTrial, explicit, ignore []string) []string {
	ignoreSet := map[string]bool{}
	for _, k := range ignore {
		if nk := normalizeParamKey(k); nk != "" {
			ignoreSet[nk] = true
		}
	}

	if len(explicit) > 0 {
		seen := map[string]bool{}
		var dims []string
		for _, k := range explicit {
			nk := normalizeParamKey(k)
			if nk == "" || ignoreSet[nk] || seen[nk] {
				continue
			}
			seen[nk] = true
			dims = append(dims, nk)
		}
		slices.Sort(dims)
		return dims
	}

	baseVals := map[string]map[string]bool{}
	candVals := map[string]map[string]bool{}
	collect := func(dst map[string]map[string]bool, items []*comparableTrial) {
		for _, it := range items {
			for k, v := range it.params {
				if ignoreSet[k] {
					continue
				}
				if dst[k] == nil {
					dst[k] = map[string]bool{}
				}
				dst[k][v] = true
			}
		}
	}
	collect(baseVals, baseItems)
	collect(candVals, candItems)

	dimSet := map[string]bool{}
	for k, vals := range baseVals {
		if len(vals) > 1 {
			dimSet[k] = true
		}
	}
	for k, vals := range candVals {
		if len(vals) > 1 {
			dimSet[k] = true
		}
	}
	// Exclude display-only "candidate" from automatic matching whenever normalized config
	// dimensions vary, so online sweeps match single online runs or differently named sweeps
	// by their actual configuration parameters. Retain "candidate" only when it is the sole
	// varying dimension.
	if dimSet["candidate"] && len(dimSet) > 1 {
		delete(dimSet, "candidate")
	}
	dims := make([]string, 0, len(dimSet))
	for k := range dimSet {
		dims = append(dims, k)
	}
	slices.Sort(dims)
	return dims
}

func trialMatchKey(workload string, params map[string]string, dims []string) string {
	if len(dims) == 0 {
		return workload
	}
	var b strings.Builder
	b.WriteString(workload)
	for _, dim := range dims {
		b.WriteByte('|')
		b.WriteString(dim)
		b.WriteByte('=')
		b.WriteString(params[dim])
	}
	return b.String()
}

// normalizeParamKey maps runtime and llama-bench parameter aliases to a canonical comparison key.
func normalizeParamKey(raw string) string {
	k := strings.ToLower(strings.TrimSpace(raw))
	switch k {
	case "n_threads", "t":
		return "threads"
	case "type_k", "ctk":
		return "cache_type_k"
	case "type_v", "ctv":
		return "cache_type_v"
	case "n_ubatch", "ub", "ubatch":
		return "ubatch"
	case "n_batch", "b", "batch":
		return "batch"
	case "n_gpu_layers", "ngl":
		return "gpu_layers"
	case "n_cpu_moe", "ncmoe":
		return "cpu_moe_layers"
	case "fa", "flash_attention":
		return "flash_attn"
	case "lm":
		return "load_mode"
	default:
		return k
	}
}

func normalizeParamValue(normKey, raw string) string {
	v := strings.TrimSpace(raw)
	switch normKey {
	case "flash_attn":
		switch strings.ToLower(v) {
		case "1", "true", "on":
			return "1"
		case "0", "false", "off":
			return "0"
		}
	case "load_mode":
		if norm, err := normalizeBenchLoadMode(v); err == nil {
			return norm
		}
	}
	return v
}

func isRunMetadataParam(normKey string) bool {
	if strings.HasPrefix(normKey, "env.") {
		return true
	}
	switch normKey {
	case "bench_binary", "weights", "devices", "extra_args",
		"repetitions", "warmup_repetitions", "warmup_duration_ms",
		"prompt_tokens", "gen_tokens", "depth_tokens":
		return true
	default:
		return false
	}
}

// extractTrialPointParams merges single-value run-level settings with per-trial point_params
// using normalized parameter keys so single-point runs match points inside multi-point sweeps.
func extractTrialPointParams(run *v1.BenchmarkRun, trial *v1.BenchmarkTrial) map[string]string {
	out := map[string]string{}

	if run != nil {
		if id := strings.TrimSpace(run.GetInstallId()); id != "" {
			out["install_id"] = id
		}
		for k, v := range run.GetParams() {
			nk := normalizeParamKey(k)
			if nk == "" || isRunMetadataParam(nk) {
				continue
			}
			// Skip multi-value sweep grid CSV strings; per-trial point_params carry the point's value.
			if strings.Contains(v, ",") {
				continue
			}
			if nv := normalizeParamValue(nk, v); nv != "" {
				out[nk] = nv
			}
		}
		if spec := run.GetOffline(); spec != nil {
			setSingleU32 := func(nk string, vals []uint32) {
				if len(vals) == 1 && out[nk] == "" {
					out[nk] = strconv.FormatUint(uint64(vals[0]), 10)
				}
			}
			setSingleU32("ubatch", spec.GetUbatches())
			setSingleU32("batch", spec.GetBatches())
			setSingleU32("threads", spec.GetThreads())
			setSingleU32("gpu_layers", spec.GetGpuLayers())
			setSingleU32("cpu_moe_layers", spec.GetCpuMoeLayers())
			setSingleU32("moe_cache_mib", spec.GetMoeCacheMib())
			if len(spec.GetLoadModes()) == 1 && out["load_mode"] == "" {
				out["load_mode"] = normalizeParamValue("load_mode", spec.GetLoadModes()[0])
			} else if spec.GetLoadMode() != "" && out["load_mode"] == "" {
				out["load_mode"] = normalizeParamValue("load_mode", spec.GetLoadMode())
			}
			if ck := strings.TrimSpace(spec.GetCacheTypeK()); ck != "" && !strings.Contains(ck, ",") && out["cache_type_k"] == "" {
				out["cache_type_k"] = ck
			}
			if cv := strings.TrimSpace(spec.GetCacheTypeV()); cv != "" && !strings.Contains(cv, ",") && out["cache_type_v"] == "" {
				out["cache_type_v"] = cv
			}
		}
	}

	if trial != nil {
		// Fallback: parse /k=v,k2=v2 suffix from trial name if point_params were not attached.
		if _, suffix, ok := strings.Cut(trial.GetName(), "/"); ok && strings.Contains(suffix, "=") {
			if baseSuffix, _, hasDup := strings.Cut(suffix, "#"); hasDup {
				suffix = baseSuffix
			}
			for _, pair := range strings.Split(suffix, ",") {
				k, v, hasEq := strings.Cut(pair, "=")
				if !hasEq {
					continue
				}
				nk := normalizeParamKey(k)
				if nk == "" {
					continue
				}
				if nv := normalizeParamValue(nk, v); nv != "" {
					out[nk] = nv
				}
			}
		}

		for k, v := range trial.GetPointParams() {
			nk := normalizeParamKey(k)
			if nk == "" || strings.HasPrefix(nk, "env.") {
				continue
			}
			if nv := normalizeParamValue(nk, v); nv != "" {
				out[nk] = nv
			}
		}
	}
	return out
}

// trialWorkloadKey derives a parameter-independent canonical workload label for matching.
func trialWorkloadKey(run *v1.BenchmarkRun, t *v1.BenchmarkTrial) string {
	if t == nil {
		return ""
	}
	kind := v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED
	if run != nil {
		kind = run.GetKind()
	}

	if kind == v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE {
		var base string
		switch {
		case t.GetPromptTokens() > 0 && t.GetCompletionTokens() == 0:
			base = fmt.Sprintf("pp%d", t.GetPromptTokens())
		case t.GetCompletionTokens() > 0 && t.GetPromptTokens() == 0:
			base = fmt.Sprintf("tg%d", t.GetCompletionTokens())
		case t.GetPromptTokens() > 0 && t.GetCompletionTokens() > 0:
			base = fmt.Sprintf("pg%d+%d", t.GetPromptTokens(), t.GetCompletionTokens())
		default:
			base = stripTrialParamSuffix(t.GetName())
		}
		if t.GetDepthTokens() > 0 && !strings.Contains(base, "@d") {
			base += fmt.Sprintf("@d%d", t.GetDepthTokens())
		}
		return base
	}

	name := strings.TrimSpace(t.GetName())
	if cand := strings.TrimSpace(t.GetPointParams()["candidate"]); cand != "" {
		if trimmed, ok := strings.CutPrefix(name, cand+"/"); ok && trimmed != "" {
			return trimmed
		}
	}
	return stripTrialParamSuffix(name)
}

func stripTrialParamSuffix(name string) string {
	name = strings.TrimSpace(name)
	if head, tail, ok := strings.Cut(name, "/"); ok && strings.Contains(tail, "=") {
		name = head
	}
	if head, tail, ok := strings.Cut(name, "#"); ok {
		if _, err := strconv.Atoi(tail); err == nil {
			name = head
		}
	}
	return name
}

func trialPowerWatts(t *v1.BenchmarkTrial) float64 {
	hw := t.GetHardware()
	if hw == nil {
		return 0
	}
	if p := hw.GetGpuPowerActiveAvgWatts(); p > 0 {
		return p
	}
	return hw.GetGpuPowerAvgWatts()
}

func summarizeTrialList(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s (+%d more)", strings.Join(names[:3], ", "), len(names)-3)
}

func summarizeComparisonReliability(
	diffs []*v1.BenchmarkTrialDiff,
	testedCount, sigCount, overlapCount, lowRepCount int,
) []*v1.BenchmarkReliabilityWarning {
	var out []*v1.BenchmarkReliabilityWarning
	if testedCount > 0 && sigCount == 0 {
		out = append(out, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeOverlap,
			Severity: severityWarning,
			Metric:   "overall",
			Message:  fmt.Sprintf("comparison is inconclusive: 0/%d matched trial(s) showed a statistically significant difference (%d overlapping, %d under-sampled)", testedCount, overlapCount, lowRepCount),
		})
	} else if overlapCount > 0 {
		out = append(out, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeOverlap,
			Severity: severityWarning,
			Metric:   "overall",
			Message:  fmt.Sprintf("%d/%d matched trial(s) had overlapping distributions or p>=0.05", overlapCount, testedCount),
		})
	}
	if lowRepCount > 0 && !(testedCount > 0 && sigCount == 0 && lowRepCount == testedCount && overlapCount == 0) {
		out = append(out, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeInsufficientReps,
			Severity: severityWarning,
			Metric:   "overall",
			Message:  fmt.Sprintf("%d/%d matched trial(s) had fewer than 2 repetitions on baseline or candidate", lowRepCount, testedCount),
		})
	}

	var highCVTrials int
	maxCVSev := severityInfo
	for _, d := range diffs {
		for _, w := range d.GetReliabilityWarnings() {
			if w.GetCode() == reliabilityCodeHighCV {
				highCVTrials++
				if severityRank(w.GetSeverity()) > severityRank(maxCVSev) {
					maxCVSev = w.GetSeverity()
				}
				break
			}
		}
	}
	if highCVTrials > 0 {
		out = append(out, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeHighCV,
			Severity: maxCVSev,
			Metric:   "overall",
			Message:  fmt.Sprintf("%d matched trial(s) had elevated variance (CV >= 5%%) on baseline or candidate", highCVTrials),
		})
	}
	sortReliabilityWarnings(out)
	return out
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

// CompactRunHeader returns a compact summary of run suitable for benchmark listings and A/B comparisons,
// dropping verbose trial tables, measurements, raw profile JSON, parameter maps, and run specs while
// retaining identity, summary metrics, hardware totals, reliability warnings, and compressed affinity metadata.
func CompactRunHeader(run *v1.BenchmarkRun) *v1.BenchmarkRun {
	if run == nil {
		return nil
	}
	out := &v1.BenchmarkRun{
		Id:             run.GetId(),
		Name:           run.GetName(),
		Kind:           run.GetKind(),
		State:          run.GetState(),
		TaskId:         run.GetTaskId(),
		SlotId:         run.GetSlotId(),
		InstanceId:     run.GetInstanceId(),
		SourceId:       run.GetSourceId(),
		Repo:           run.GetRepo(),
		Group:          run.GetGroup(),
		RuntimeId:      run.GetRuntimeId(),
		InstallId:      run.GetInstallId(),
		BuildCommit:    run.GetBuildCommit(),
		Affinity:       cloneAffinity(run.GetAffinity()),
		AffinityReport: affinity.CompactReport(run.GetAffinityReport()),
		Summary:        cloneSummary(run.GetSummary()),
		Error:          run.GetError(),
		CreatedAt:      run.GetCreatedAt(),
		StartedAt:      run.GetStartedAt(),
		FinishedAt:     run.GetFinishedAt(),
		Tags:           slices.Clone(run.GetTags()),
		Warnings:       slices.Clone(run.GetWarnings()),
	}
	for _, w := range run.GetReliabilityWarnings() {
		out.ReliabilityWarnings = append(out.ReliabilityWarnings, proto.Clone(w).(*v1.BenchmarkReliabilityWarning))
	}
	if hw := run.GetHardware(); hw != nil {
		h := proto.Clone(hw).(*v1.BenchmarkHardwareSummary)
		h.PhaseSpans = nil
		out.Hardware = h
	}
	if run.GetState() == v1.BenchmarkState_BENCHMARK_STATE_RUNNING && run.GetProgress() != nil {
		out.Progress = proto.Clone(run.GetProgress()).(*v1.BenchmarkProgress)
	}
	return out
}

// CompactComparison returns a clone of cmp with Baseline and Candidate trimmed to compact headers
// while retaining all headline speedups, deltas, param_diffs, reliability warnings, and per-trial diffs.
func CompactComparison(cmp *v1.BenchmarkComparison) *v1.BenchmarkComparison {
	if cmp == nil {
		return nil
	}
	out := proto.Clone(cmp).(*v1.BenchmarkComparison)
	out.Baseline = CompactRunHeader(out.Baseline)
	out.Candidate = CompactRunHeader(out.Candidate)
	return out
}

// SelectComparisonFields returns a copy of cmp containing only the named sections.
// Supported fields: "baseline", "candidate", "summary", "param_diffs", "trials", "compatibility", "reliability".
// Empty fields (or fields containing only blanks) returns cmp unmodified.
func SelectComparisonFields(cmp *v1.BenchmarkComparison, fields []string) (*v1.BenchmarkComparison, error) {
	if cmp == nil || len(fields) == 0 {
		return cmp, nil
	}
	want := make(map[string]bool, len(fields))
	for _, raw := range fields {
		f := strings.ToLower(strings.TrimSpace(raw))
		if f == "" {
			continue
		}
		switch f {
		case "baseline", "candidate", "summary", "param_diffs", "trials", "compatibility", "reliability":
			want[f] = true
		default:
			return nil, fmt.Errorf("%w: %q (valid: baseline, candidate, summary, param_diffs, trials, compatibility, reliability)", ErrInvalidField, raw)
		}
	}
	if len(want) == 0 {
		return cmp, nil
	}
	out := &v1.BenchmarkComparison{}
	if want["baseline"] {
		out.Baseline = cloneRun(cmp.GetBaseline())
	}
	if want["candidate"] {
		out.Candidate = cloneRun(cmp.GetCandidate())
	}
	if want["summary"] {
		out.DecodeSpeedup = cmp.GetDecodeSpeedup()
		out.MsPerTokenDelta = cmp.GetMsPerTokenDelta()
		out.PromptSpeedup = cmp.GetPromptSpeedup()
		out.DeviceVramDeltaBytes = cmp.GetDeviceVramDeltaBytes()
		out.InstallChanged = cmp.GetInstallChanged()
		out.AffinityChanged = cmp.GetAffinityChanged()
		out.Comparable = cmp.GetComparable()
		out.Inconclusive = cmp.GetInconclusive()
		out.MatchedTrialCount = cmp.GetMatchedTrialCount()
		out.MatchedDimensions = slices.Clone(cmp.GetMatchedDimensions())
		out.UnmatchedBaselineTrials = slices.Clone(cmp.GetUnmatchedBaselineTrials())
		out.UnmatchedCandidateTrials = slices.Clone(cmp.GetUnmatchedCandidateTrials())
		out.CompatibilityWarnings = slices.Clone(cmp.GetCompatibilityWarnings())
		for _, w := range cmp.GetReliabilityWarnings() {
			out.ReliabilityWarnings = append(out.ReliabilityWarnings, proto.Clone(w).(*v1.BenchmarkReliabilityWarning))
		}
	}
	if want["compatibility"] && !want["summary"] {
		out.Comparable = cmp.GetComparable()
		out.MatchedTrialCount = cmp.GetMatchedTrialCount()
		out.MatchedDimensions = slices.Clone(cmp.GetMatchedDimensions())
		out.UnmatchedBaselineTrials = slices.Clone(cmp.GetUnmatchedBaselineTrials())
		out.UnmatchedCandidateTrials = slices.Clone(cmp.GetUnmatchedCandidateTrials())
		out.CompatibilityWarnings = slices.Clone(cmp.GetCompatibilityWarnings())
	}
	if want["reliability"] && !want["summary"] {
		out.Inconclusive = cmp.GetInconclusive()
		for _, w := range cmp.GetReliabilityWarnings() {
			out.ReliabilityWarnings = append(out.ReliabilityWarnings, proto.Clone(w).(*v1.BenchmarkReliabilityWarning))
		}
	}
	if want["param_diffs"] {
		for _, d := range cmp.GetParamDiffs() {
			out.ParamDiffs = append(out.ParamDiffs, proto.Clone(d).(*v1.ParamDiff))
		}
	}
	if want["trials"] {
		for _, t := range cmp.GetTrials() {
			out.Trials = append(out.Trials, proto.Clone(t).(*v1.BenchmarkTrialDiff))
		}
	}
	return out, nil
}

func cloneAffinity(a *v1.Affinity) *v1.Affinity {
	if a == nil {
		return nil
	}
	return proto.Clone(a).(*v1.Affinity)
}

func cloneSummary(s *v1.BenchmarkSummary) *v1.BenchmarkSummary {
	if s == nil {
		return nil
	}
	return proto.Clone(s).(*v1.BenchmarkSummary)
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}
