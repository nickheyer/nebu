package bench

import (
	"fmt"
	"math"
	"slices"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	reliabilityCodeInsufficientReps = "insufficient_repetitions"
	reliabilityCodeHighCV           = "high_cv"
	reliabilityCodeFirstRepOutlier  = "first_rep_outlier"
	reliabilityCodeOverlap          = "overlapping_distributions"

	severityInfo     = "info"
	severityWarning  = "warning"
	severityCritical = "critical"

	cvWarningThreshold  = 0.05
	cvCriticalThreshold = 0.15
	significanceAlpha   = 0.05
)

// computeSampleStats returns exact summary statistics over finite individual repetition samples.
func computeSampleStats(samples []float64) *v1.BenchmarkSampleStats {
	if len(samples) == 0 {
		return nil
	}
	sorted := finiteSamples(samples)
	n := len(sorted)
	if n == 0 {
		return nil
	}
	slices.Sort(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	mean := sum / float64(n)
	median := sortedMedian(sorted)

	var stddev, cv float64
	if n >= 2 {
		var sumSq float64
		for _, v := range sorted {
			d := v - mean
			sumSq += d * d
		}
		stddev = math.Sqrt(sumSq / float64(n-1))
		if mean > 0 {
			cv = stddev / mean
		}
	}

	return &v1.BenchmarkSampleStats{
		Count:  uint32(n),
		Mean:   mean,
		Median: median,
		Min:    sorted[0],
		Max:    sorted[n-1],
		Stddev: stddev,
		Cv:     cv,
	}
}

// statsFromAggregate builds a partial summary when a runtime reports only mean and stddev
// without per-repetition sample arrays.
func statsFromAggregate(mean, stddev float64, count uint32) *v1.BenchmarkSampleStats {
	if math.IsNaN(mean) || math.IsInf(mean, 0) || math.IsNaN(stddev) || math.IsInf(stddev, 0) {
		return nil
	}
	if stddev < 0 {
		stddev = 0
	}
	if mean <= 0 && stddev <= 0 {
		return nil
	}
	stats := &v1.BenchmarkSampleStats{
		Count:  count,
		Mean:   mean,
		Stddev: stddev,
	}
	if count == 1 && stddev == 0 {
		stats.Median = mean
		stats.Min = mean
		stats.Max = mean
	}
	if count >= 2 && mean > 0 && stddev > 0 {
		stats.Cv = stddev / mean
	}
	return stats
}

type sampleSeries struct {
	name    string
	stats   *v1.BenchmarkSampleStats
	samples []float64
}

// evaluateTrialReliability inspects a trial's repetition counts, coefficient of variation,
// and first-repetition cold-start outliers across decode, prompt, and TTFT metrics.
func evaluateTrialReliability(trial *v1.BenchmarkTrial) []*v1.BenchmarkReliabilityWarning {
	if trial == nil || trial.GetError() != "" {
		return nil
	}
	series := trialMetricSeries(trial)
	if len(series) == 0 {
		return nil
	}

	var warnings []*v1.BenchmarkReliabilityWarning
	lowRepsEmitted := false

	for _, s := range series {
		finite := finiteSamples(s.samples)
		st := s.stats
		if st == nil && len(finite) > 0 {
			st = computeSampleStats(finite)
		}

		var count uint32
		if st != nil && st.GetCount() > 0 {
			count = st.GetCount()
		} else if len(finite) > 0 {
			count = uint32(len(finite))
		}

		// Emit insufficient_repetitions at most once per trial on the primary series to avoid noise.
		if !lowRepsEmitted && count > 0 {
			if count == 1 {
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeInsufficientReps,
					Severity: severityCritical,
					Metric:   s.name,
					Message:  fmt.Sprintf("only 1 measured repetition for %s; variance and significance cannot be established (recommend >=3)", s.name),
				})
				lowRepsEmitted = true
			} else if count == 2 {
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeInsufficientReps,
					Severity: severityWarning,
					Metric:   s.name,
					Message:  fmt.Sprintf("only 2 measured repetitions for %s; statistical power is low (recommend >=3)", s.name),
				})
				lowRepsEmitted = true
			} else {
				lowRepsEmitted = true
			}
		}

		if st != nil && st.GetCv() > 0 {
			cv := st.GetCv()
			switch {
			case cv >= cvCriticalThreshold:
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeHighCV,
					Severity: severityCritical,
					Metric:   s.name,
					Message:  fmt.Sprintf("%s coefficient of variation is %.1f%% (>=15%%); measurements are highly noisy", s.name, cv*100),
				})
			case cv >= cvWarningThreshold:
				warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
					Code:     reliabilityCodeHighCV,
					Severity: severityWarning,
					Metric:   s.name,
					Message:  fmt.Sprintf("%s coefficient of variation is %.1f%% (>=5%%); results show elevated variance", s.name, cv*100),
				})
			}
		}

		if len(finite) >= 3 {
			if warn := detectFirstRepOutlier(s.name, finite); warn != nil {
				warnings = append(warnings, warn)
			}
		}
	}

	sortReliabilityWarnings(warnings)
	return warnings
}

// evaluateRunReliability summarizes per-trial reliability warnings at the run level without
// repeating identical warnings for every sweep point.
func evaluateRunReliability(trials []*v1.BenchmarkTrial) []*v1.BenchmarkReliabilityWarning {
	type bucket struct {
		code      string
		metric    string
		severity  string
		trialName []string
		sampleMsg string
	}
	buckets := map[string]*bucket{}
	for _, tr := range trials {
		if tr == nil || tr.GetError() != "" {
			continue
		}
		warns := tr.GetReliabilityWarnings()
		if len(warns) == 0 {
			warns = evaluateTrialReliability(tr)
		}
		for _, w := range warns {
			key := w.GetCode() + "|" + w.GetMetric()
			b := buckets[key]
			if b == nil {
				b = &bucket{
					code:      w.GetCode(),
					metric:    w.GetMetric(),
					severity:  w.GetSeverity(),
					sampleMsg: w.GetMessage(),
				}
				buckets[key] = b
			}
			if severityRank(w.GetSeverity()) > severityRank(b.severity) {
				b.severity = w.GetSeverity()
				b.sampleMsg = w.GetMessage()
			}
			if name := tr.GetName(); name != "" && !slices.Contains(b.trialName, name) {
				b.trialName = append(b.trialName, name)
			}
		}
	}

	out := make([]*v1.BenchmarkReliabilityWarning, 0, len(buckets))
	for _, b := range buckets {
		msg := b.sampleMsg
		if len(b.trialName) == 1 {
			msg = fmt.Sprintf("%s: %s", b.trialName[0], b.sampleMsg)
		} else if len(b.trialName) > 1 {
			shown := b.trialName
			suffix := ""
			if len(shown) > 3 {
				suffix = fmt.Sprintf(" (+%d more)", len(shown)-3)
				shown = shown[:3]
			}
			msg = fmt.Sprintf("%d trials affected (%s%s): %s", len(b.trialName), strings.Join(shown, ", "), suffix, b.sampleMsg)
		}
		out = append(out, &v1.BenchmarkReliabilityWarning{
			Code:     b.code,
			Severity: b.severity,
			Metric:   b.metric,
			Message:  msg,
		})
	}
	sortReliabilityWarnings(out)
	return out
}

// evaluateDiffReliability tests whether the difference between baseline and candidate trials
// is statistically significant via Welch's two-sample t-test and distribution overlap checks
// across all comparable throughput series (decode and prompt).
func evaluateDiffReliability(bt, ct *v1.BenchmarkTrial) (significant bool, overlapping bool, pValue float64, warnings []*v1.BenchmarkReliabilityWarning) {
	if bt == nil || ct == nil || bt.GetError() != "" || ct.GetError() != "" {
		return false, false, 1.0, nil
	}

	pairs := comparableTrialSeries(bt, ct)
	if len(pairs) == 0 {
		return false, false, 1.0, nil
	}

	var (
		anyTested  bool
		anySig     bool
		anyOverlap bool
		bestSigP   = 1.0
		minTestedP = 1.0
	)

	for _, pair := range pairs {
		tested, sig, overlap, p, warns := evaluateSeriesDiff(pair)
		warnings = append(warnings, warns...)
		if !tested {
			continue
		}
		anyTested = true
		if p < minTestedP {
			minTestedP = p
		}
		if sig {
			anySig = true
			if p < bestSigP {
				bestSigP = p
			}
		}
		if overlap {
			anyOverlap = true
		}
	}

	sortReliabilityWarnings(warnings)
	if !anyTested {
		return false, false, 1.0, warnings
	}
	if anySig {
		return true, false, bestSigP, warnings
	}
	return false, anyOverlap, minTestedP, warnings
}

type comparableMetricPair struct {
	metric      string
	baseSamples []float64
	baseStats   *v1.BenchmarkSampleStats
	candSamples []float64
	candStats   *v1.BenchmarkSampleStats
}

func evaluateSeriesDiff(pair comparableMetricPair) (tested, significant, overlapping bool, pValue float64, warnings []*v1.BenchmarkReliabilityWarning) {
	n1, m1, s1, min1, max1, hasRaw1 := seriesMoments(pair.baseSamples, pair.baseStats)
	n2, m2, s2, min2, max2, hasRaw2 := seriesMoments(pair.candSamples, pair.candStats)

	if n1 < 2 || n2 < 2 {
		warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeInsufficientReps,
			Severity: severityWarning,
			Metric:   pair.metric,
			Message:  fmt.Sprintf("insufficient repetitions for %s significance test (baseline n=%d, candidate n=%d; need >=2 each)", pair.metric, n1, n2),
		})
		return false, false, false, 1.0, warnings
	}

	// Check high CV on either side as supporting context.
	if m1 > 0 && s1/m1 >= cvWarningThreshold {
		sev := severityWarning
		if s1/m1 >= cvCriticalThreshold {
			sev = severityCritical
		}
		warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeHighCV,
			Severity: sev,
			Metric:   pair.metric,
			Message:  fmt.Sprintf("baseline %s has elevated variance (CV %.1f%%)", pair.metric, (s1/m1)*100),
		})
	}
	if m2 > 0 && s2/m2 >= cvWarningThreshold {
		sev := severityWarning
		if s2/m2 >= cvCriticalThreshold {
			sev = severityCritical
		}
		warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeHighCV,
			Severity: sev,
			Metric:   pair.metric,
			Message:  fmt.Sprintf("candidate %s has elevated variance (CV %.1f%%)", pair.metric, (s2/m2)*100),
		})
	}

	// Range overlap: exact min-max overlap when raw samples exist on both sides;
	// otherwise 95% confidence interval overlap (mean +/- 1.96 * stddev / sqrt(n)).
	var rangeOverlap bool
	if hasRaw1 && hasRaw2 {
		rangeOverlap = min1 <= max2 && min2 <= max1
	} else {
		hw1 := 1.96 * s1 / math.Sqrt(float64(n1))
		hw2 := 1.96 * s2 / math.Sqrt(float64(n2))
		rangeOverlap = (m1-hw1) <= (m2+hw2) && (m2-hw2) <= (m1+hw1)
	}

	pValue = welchTwoSidedPValue(m1, s1, n1, m2, s2, n2)
	if rangeOverlap || pValue >= significanceAlpha {
		overlapping = true
		significant = false
		reason := fmt.Sprintf("Welch t-test p=%.3f >= %.2f", pValue, significanceAlpha)
		if rangeOverlap && pValue < significanceAlpha {
			reason = fmt.Sprintf("sample ranges overlap despite p=%.3f", pValue)
		} else if rangeOverlap {
			reason = fmt.Sprintf("sample distributions overlap (Welch t-test p=%.3f)", pValue)
		}
		warnings = append(warnings, &v1.BenchmarkReliabilityWarning{
			Code:     reliabilityCodeOverlap,
			Severity: severityWarning,
			Metric:   pair.metric,
			Message:  fmt.Sprintf("%s difference is inconclusive: %s", pair.metric, reason),
		})
	} else {
		overlapping = false
		significant = true
	}

	return true, significant, overlapping, pValue, warnings
}

func trialMetricSeries(trial *v1.BenchmarkTrial) []sampleSeries {
	var out []sampleSeries
	hasDecode := trial.GetDecodeTokensPerSecond() > 0 || trial.GetDecodeStats() != nil
	hasPrompt := trial.GetPromptTokensPerSecond() > 0 || trial.GetPromptStats() != nil
	hasTTFT := trial.GetTtftMs() > 0 || trial.GetTtftStats() != nil

	if hasDecode {
		st := trial.GetDecodeStats()
		if st == nil && len(trial.GetSamplesTps()) == 0 && trial.GetDecodeTokensPerSecond() > 0 {
			st = statsFromAggregate(trial.GetDecodeTokensPerSecond(), trial.GetDecodeTpsStddev(), 1)
		}
		out = append(out, sampleSeries{
			name:    "decode",
			stats:   st,
			samples: trial.GetSamplesTps(),
		})
	}
	if hasPrompt {
		samples := trial.GetPromptSamplesTps()
		if len(samples) == 0 && !hasDecode {
			samples = trial.GetSamplesTps()
		}
		st := trial.GetPromptStats()
		if st == nil && len(samples) == 0 && trial.GetPromptTokensPerSecond() > 0 {
			st = statsFromAggregate(trial.GetPromptTokensPerSecond(), 0, 1)
		}
		out = append(out, sampleSeries{
			name:    "prompt",
			stats:   st,
			samples: samples,
		})
	}
	if hasTTFT {
		st := trial.GetTtftStats()
		if st == nil && len(trial.GetTtftSamplesMs()) == 0 && trial.GetTtftMs() > 0 {
			st = statsFromAggregate(trial.GetTtftMs(), 0, 1)
		}
		out = append(out, sampleSeries{
			name:    "ttft",
			stats:   st,
			samples: trial.GetTtftSamplesMs(),
		})
	}
	return out
}

func comparableTrialSeries(bt, ct *v1.BenchmarkTrial) []comparableMetricPair {
	var out []comparableMetricPair
	if (bt.GetDecodeTokensPerSecond() > 0 || bt.GetDecodeStats() != nil) &&
		(ct.GetDecodeTokensPerSecond() > 0 || ct.GetDecodeStats() != nil) {
		bs := bt.GetDecodeStats()
		if bs == nil && len(bt.GetSamplesTps()) == 0 && bt.GetDecodeTokensPerSecond() > 0 {
			bs = statsFromAggregate(bt.GetDecodeTokensPerSecond(), bt.GetDecodeTpsStddev(), 1)
		}
		cs := ct.GetDecodeStats()
		if cs == nil && len(ct.GetSamplesTps()) == 0 && ct.GetDecodeTokensPerSecond() > 0 {
			cs = statsFromAggregate(ct.GetDecodeTokensPerSecond(), ct.GetDecodeTpsStddev(), 1)
		}
		out = append(out, comparableMetricPair{
			metric:      "decode",
			baseSamples: bt.GetSamplesTps(),
			baseStats:   bs,
			candSamples: ct.GetSamplesTps(),
			candStats:   cs,
		})
	}
	if (bt.GetPromptTokensPerSecond() > 0 || bt.GetPromptStats() != nil) &&
		(ct.GetPromptTokensPerSecond() > 0 || ct.GetPromptStats() != nil) {
		bSamp := bt.GetPromptSamplesTps()
		if len(bSamp) == 0 && bt.GetDecodeTokensPerSecond() == 0 {
			bSamp = bt.GetSamplesTps()
		}
		cSamp := ct.GetPromptSamplesTps()
		if len(cSamp) == 0 && ct.GetDecodeTokensPerSecond() == 0 {
			cSamp = ct.GetSamplesTps()
		}
		bs := bt.GetPromptStats()
		if bs == nil && len(bSamp) == 0 && bt.GetPromptTokensPerSecond() > 0 {
			bs = statsFromAggregate(bt.GetPromptTokensPerSecond(), 0, 1)
		}
		cs := ct.GetPromptStats()
		if cs == nil && len(cSamp) == 0 && ct.GetPromptTokensPerSecond() > 0 {
			cs = statsFromAggregate(ct.GetPromptTokensPerSecond(), 0, 1)
		}
		out = append(out, comparableMetricPair{
			metric:      "prompt",
			baseSamples: bSamp,
			baseStats:   bs,
			candSamples: cSamp,
			candStats:   cs,
		})
	}
	return out
}

func seriesMoments(samples []float64, stats *v1.BenchmarkSampleStats) (n int, mean, stddev, minV, maxV float64, hasRaw bool) {
	finite := finiteSamples(samples)
	if len(finite) >= 2 {
		st := computeSampleStats(finite)
		return int(st.GetCount()), st.GetMean(), st.GetStddev(), st.GetMin(), st.GetMax(), true
	}
	if stats != nil && stats.GetCount() >= 2 {
		return int(stats.GetCount()), stats.GetMean(), stats.GetStddev(), stats.GetMin(), stats.GetMax(), false
	}
	if len(finite) == 1 {
		return 1, finite[0], 0, finite[0], finite[0], true
	}
	if stats != nil && stats.GetCount() > 0 {
		return int(stats.GetCount()), stats.GetMean(), stats.GetStddev(), stats.GetMin(), stats.GetMax(), false
	}
	return 0, 0, 0, 0, 0, false
}

func detectFirstRepOutlier(metric string, samples []float64) *v1.BenchmarkReliabilityWarning {
	if len(samples) < 3 {
		return nil
	}
	first := samples[0]
	rest := slices.Clone(samples[1:])
	slices.Sort(rest)
	restMed := sortedMedian(rest)
	if restMed <= 0 {
		return nil
	}
	devs := make([]float64, len(rest))
	for i, v := range rest {
		devs[i] = math.Abs(v - restMed)
	}
	slices.Sort(devs)
	restMAD := sortedMedian(devs)

	threshold := max(3.0*restMAD, 0.10*math.Abs(restMed))
	diff := math.Abs(first - restMed)
	if diff <= threshold {
		return nil
	}
	pctDiff := (diff / math.Abs(restMed)) * 100.0
	return &v1.BenchmarkReliabilityWarning{
		Code:     reliabilityCodeFirstRepOutlier,
		Severity: severityWarning,
		Metric:   metric,
		Message:  fmt.Sprintf("first %s repetition (%.2f) deviates %.1f%% from subsequent median (%.2f); consider adding warmup repetitions", metric, first, pctDiff, restMed),
	}
}

func finiteSamples(samples []float64) []float64 {
	if len(samples) == 0 {
		return nil
	}
	out := make([]float64, 0, len(samples))
	for _, v := range samples {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			continue
		}
		out = append(out, v)
	}
	return out
}

func sortedMedian(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	mid := n / 2
	if n%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2.0
}

func severityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case severityCritical:
		return 3
	case severityWarning:
		return 2
	case severityInfo:
		return 1
	default:
		return 0
	}
}

func sortReliabilityWarnings(warns []*v1.BenchmarkReliabilityWarning) {
	slices.SortFunc(warns, func(a, b *v1.BenchmarkReliabilityWarning) int {
		if ra, rb := severityRank(a.GetSeverity()), severityRank(b.GetSeverity()); ra != rb {
			return rb - ra // critical before warning before info
		}
		if a.GetCode() != b.GetCode() {
			return strings.Compare(a.GetCode(), b.GetCode())
		}
		if a.GetMetric() != b.GetMetric() {
			return strings.Compare(a.GetMetric(), b.GetMetric())
		}
		return strings.Compare(a.GetMessage(), b.GetMessage())
	})
}

func hasSevereReliabilityWarning(warns []*v1.BenchmarkReliabilityWarning) bool {
	for _, w := range warns {
		if severityRank(w.GetSeverity()) >= 2 {
			return true
		}
	}
	return false
}

// welchTwoSidedPValue returns the two-sided p-value of Welch's unequal-variances t-test.
func welchTwoSidedPValue(m1, s1 float64, n1 int, m2, s2 float64, n2 int) float64 {
	if n1 < 2 || n2 < 2 {
		return 1.0
	}
	if math.IsNaN(m1) || math.IsInf(m1, 0) || math.IsNaN(m2) || math.IsInf(m2, 0) ||
		math.IsNaN(s1) || math.IsInf(s1, 0) || math.IsNaN(s2) || math.IsInf(s2, 0) ||
		s1 < 0 || s2 < 0 {
		return 1.0
	}
	if s1 == 0 && s2 == 0 {
		if m1 == m2 {
			return 1.0
		}
		return 0.0
	}
	// Scale standard deviations by max(s1, s2) before squaring so extreme magnitudes
	// (e.g. 1e-100 or 1e100) do not underflow to 0 or overflow to Inf/NaN.
	sScale := max(s1, s2)
	u1 := s1 / sScale
	u2 := s2 / sScale
	v1 := (u1 * u1) / float64(n1)
	v2 := (u2 * u2) / float64(n2)
	seScaled := math.Sqrt(v1 + v2)
	if seScaled == 0 || math.IsNaN(seScaled) {
		if m1 == m2 {
			return 1.0
		}
		return 0.0
	}
	diff := math.Abs(m2 - m1)
	var diffScaled float64
	if math.IsInf(diff, 0) {
		diffScaled = math.Abs(m2/sScale - m1/sScale)
	} else {
		diffScaled = diff / sScale
	}
	if math.IsInf(diffScaled, 0) {
		return 0.0
	}
	tStat := diffScaled / seScaled
	if math.IsNaN(tStat) {
		return 1.0
	}
	vSum := v1 + v2
	num := vSum * vSum
	den := (v1*v1)/float64(n1-1) + (v2*v2)/float64(n2-1)
	if den <= 0 || math.IsNaN(den) || math.IsInf(den, 0) {
		return 1.0
	}
	df := num / den
	p := studentTTwoSidedPValue(tStat, df)
	if math.IsNaN(p) || p > 1.0 {
		return 1.0
	}
	if p < 0 {
		return 0
	}
	return p
}

// studentTTwoSidedPValue computes P(|T| >= |t|) for Student's t-distribution with df degrees of freedom.
func studentTTwoSidedPValue(tStat, df float64) float64 {
	if df <= 0 || math.IsNaN(tStat) || math.IsNaN(df) {
		return 1.0
	}
	if math.IsInf(tStat, 0) {
		return 0.0
	}
	if tStat == 0 {
		return 1.0
	}
	x := df / (df + tStat*tStat)
	return regularizedIncompleteBeta(x, df/2.0, 0.5)
}

// regularizedIncompleteBeta evaluates I_x(a, b) using the symmetry transform and Lentz's continued fraction.
func regularizedIncompleteBeta(x, a, b float64) float64 {
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	lgAB, _ := math.Lgamma(a + b)
	lgA, _ := math.Lgamma(a)
	lgB, _ := math.Lgamma(b)
	bt := math.Exp(lgAB - lgA - lgB + a*math.Log(x) + b*math.Log(1.0-x))
	if x < (a+1.0)/(a+b+2.0) {
		return bt * betacf(x, a, b) / a
	}
	return 1.0 - bt*betacf(1.0-x, b, a)/b
}

// betacf evaluates the continued fraction for the regularized incomplete beta function via modified Lentz.
func betacf(x, a, b float64) float64 {
	const (
		maxIter = 200
		eps     = 3e-12
		fpMin   = 1e-30
	)
	qab := a + b
	qap := a + 1.0
	qam := a - 1.0
	c := 1.0
	d := 1.0 - qab*x/qap
	if math.Abs(d) < fpMin {
		d = fpMin
	}
	d = 1.0 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		mf := float64(m)
		m2 := 2.0 * mf

		aa := mf * (b - mf) * x / ((qam + m2) * (a + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		h *= d * c

		aa = -(a + mf) * (qab + mf) * x / ((a + m2) * (qap + m2))
		d = 1.0 + aa*d
		if math.Abs(d) < fpMin {
			d = fpMin
		}
		c = 1.0 + aa/c
		if math.Abs(c) < fpMin {
			c = fpMin
		}
		d = 1.0 / d
		del := d * c
		h *= del
		if math.Abs(del-1.0) < eps {
			break
		}
	}
	return h
}
