package bench

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// minResidencyWarnBytes avoids marking NUMA locality degraded when observed RSS is too small
	// to reflect loaded model weights or steady-state memory placement.
	minResidencyWarnBytes = 64 << 20
	// maxResidencySamples caps retained timestamped observations for long-running benchmarks.
	maxResidencySamples = 10000
)

type residencySample struct {
	at         time.Time
	totalBytes uint64
	localRatio float64
	obs        affinity.Observed
}

// residencyTracker periodically samples /proc/<pid>/numa_maps across a benchmark
// run and retains both peak-RSS and steady-state NUMA residency observations.
type residencyTracker struct {
	plan      *affinity.Plan
	targetSet map[uint32]bool
	measure   func(int) affinity.Observed
	pid       int
	interval  time.Duration

	mu            sync.Mutex
	samples       []residencySample
	totalObserved uint32
	peakObs       affinity.Observed
	peakBytes     uint64
	firstCPUs     string
	firstPolicy   string
	anyObs        affinity.Observed

	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func startResidencyTracker(plan *affinity.Plan, measure func(int) affinity.Observed, pid int, interval time.Duration) *residencyTracker {
	if measure == nil || pid <= 0 {
		return nil
	}
	if interval <= 0 {
		interval = affinityPollInterval
	}
	var targetSet map[uint32]bool
	if plan != nil {
		targetSet = make(map[uint32]bool, len(plan.TargetNodes))
		for _, id := range plan.TargetNodes {
			targetSet[id] = true
		}
	}
	t := &residencyTracker{
		plan:      plan,
		targetSet: targetSet,
		measure:   measure,
		pid:       pid,
		interval:  interval,
		done:      make(chan struct{}),
	}
	t.record(measure(pid))
	t.wg.Add(1)
	go t.loop()
	return t
}

func (t *residencyTracker) loop() {
	defer t.wg.Done()
	ticker := time.NewTicker(t.interval)
	defer ticker.Stop()
	for {
		select {
		case <-t.done:
			return
		case <-ticker.C:
			t.record(t.measure(t.pid))
		}
	}
}

func (t *residencyTracker) sampleAt(at time.Time) {
	if t == nil {
		return
	}
	t.recordAt(at, t.measure(t.pid))
}

func (t *residencyTracker) record(obs affinity.Observed) {
	t.recordAt(time.Now(), obs)
}

func (t *residencyTracker) recordAt(at time.Time, obs affinity.Observed) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if obs.CPUs != "" && t.firstCPUs == "" {
		t.firstCPUs = obs.CPUs
	}
	if obs.MemoryPolicy != "" && t.firstPolicy == "" {
		t.firstPolicy = obs.MemoryPolicy
	}
	if len(t.anyObs.MemoryNodes) == 0 && (obs.CPUs != "" || obs.MemoryPolicy != "" || len(obs.Warnings) > 0) {
		t.anyObs = cloneObserved(obs)
	}

	var totalBytes, localBytes uint64
	for _, nm := range obs.MemoryNodes {
		totalBytes += nm.GetBytes()
		if t.targetSet[nm.GetNode()] {
			localBytes += nm.GetBytes()
		}
	}
	if totalBytes == 0 {
		return
	}

	localRatio := float64(localBytes) / float64(totalBytes)
	cloned := cloneObserved(obs)
	t.totalObserved++
	if len(t.samples) >= maxResidencySamples {
		t.samples = thinResidencySamples(t.samples)
	}
	t.samples = append(t.samples, residencySample{
		at:         at,
		totalBytes: totalBytes,
		localRatio: localRatio,
		obs:        cloned,
	})
	if totalBytes > t.peakBytes {
		t.peakBytes = totalBytes
		t.peakObs = cloned
	}
}

func thinResidencySamples(in []residencySample) []residencySample {
	if len(in) < 2 {
		return in
	}
	out := make([]residencySample, 0, len(in)/2+1)
	for i := 0; i < len(in); i += 2 {
		if i+1 < len(in) && in[i+1].totalBytes > in[i].totalBytes {
			out = append(out, in[i+1])
		} else {
			out = append(out, in[i])
		}
	}
	return out
}

func (t *residencyTracker) latest() (rss uint64, localRatio float64) {
	if t == nil {
		return 0, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.samples) == 0 {
		return 0, 0
	}
	last := t.samples[len(t.samples)-1]
	return last.totalBytes, last.localRatio
}

// snapshotWindow evaluates NUMA residency using only samples observed within [since, until].
func (t *residencyTracker) snapshotWindow(since, until time.Time, applied affinity.Applied) *v1.AffinityReport {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	firstCPUs := t.firstCPUs
	firstPolicy := t.firstPolicy
	var window []residencySample
	var peakBytes uint64
	var peakObs affinity.Observed
	for _, s := range t.samples {
		if !since.IsZero() && s.at.Before(since) {
			continue
		}
		if !until.IsZero() && s.at.After(until) {
			continue
		}
		window = append(window, residencySample{
			at:         s.at,
			totalBytes: s.totalBytes,
			localRatio: s.localRatio,
			obs:        cloneObserved(s.obs),
		})
		if s.totalBytes > peakBytes {
			peakBytes = s.totalBytes
			peakObs = cloneObserved(s.obs)
		}
	}
	t.mu.Unlock()

	if len(window) == 0 {
		return nil
	}
	if peakObs.CPUs == "" {
		peakObs.CPUs = firstCPUs
	}
	if peakObs.MemoryPolicy == "" {
		peakObs.MemoryPolicy = firstPolicy
	}
	return t.evaluateSamples(applied, peakObs, peakBytes, window, uint32(len(window)))
}

// stopAndEvaluate stops polling, evaluates affinity against the peak-RSS observation,
// and attaches peak-RSS, steady-state, and post-warmup NUMA locality fields.
func (t *residencyTracker) stopAndEvaluate(applied affinity.Applied) *v1.AffinityReport {
	if t == nil {
		return nil
	}
	t.stopOnce.Do(func() {
		close(t.done)
		t.wg.Wait()
	})

	t.mu.Lock()
	obs := cloneObserved(t.anyObs)
	if t.peakBytes > 0 {
		obs = cloneObserved(t.peakObs)
	}
	if obs.CPUs == "" {
		obs.CPUs = t.firstCPUs
	}
	if obs.MemoryPolicy == "" {
		obs.MemoryPolicy = t.firstPolicy
	}
	peakBytes := t.peakBytes
	totalObserved := t.totalObserved
	samples := make([]residencySample, len(t.samples))
	for i, s := range t.samples {
		samples[i] = residencySample{
			at:         s.at,
			totalBytes: s.totalBytes,
			localRatio: s.localRatio,
			obs:        cloneObserved(s.obs),
		}
	}
	t.mu.Unlock()

	return t.evaluateSamples(applied, obs, peakBytes, samples, totalObserved)
}

func (t *residencyTracker) evaluateSamples(applied affinity.Applied, peakObs affinity.Observed, peakBytes uint64, samples []residencySample, observedCount uint32) *v1.AffinityReport {
	if observedCount < uint32(len(samples)) {
		observedCount = uint32(len(samples))
	}
	var report *v1.AffinityReport
	if t.plan == nil {
		report = buildBaselineResidencyReport(peakObs, peakBytes)
	} else {
		report = evaluatePlannedResidency(t.plan, applied, peakObs, peakBytes, int(observedCount))
	}
	if report == nil {
		return nil
	}

	report.ResidencySamples = observedCount
	if peakBytes > 0 {
		report.PeakRssBytes = peakBytes
		report.PeakRssLocalRatio = report.GetLocalMemoryRatio()
		report.PeakRssMemoryNodes = cloneNumaMemory(peakObs.MemoryNodes)

		warmupFloor := peakBytes / 2
		if warmupFloor == 0 {
			warmupFloor = 1
		}
		var warm []residencySample
		minAfter := 1.0
		haveWarm := false
		for _, s := range samples {
			if s.totalBytes < warmupFloor {
				continue
			}
			warm = append(warm, s)
			if !haveWarm || s.localRatio < minAfter {
				minAfter = s.localRatio
				haveWarm = true
			}
		}
		if haveWarm {
			report.MinLocalRatioAfterWarmup = minAfter
			steady := selectSteadyStateSample(warm)
			report.SteadyStateRssBytes = steady.totalBytes
			report.SteadyStateLocalRatio = steady.localRatio
			report.SteadyStateMemoryNodes = cloneNumaMemory(steady.obs.MemoryNodes)
		}
	}
	return report
}

// selectSteadyStateSample picks the median-RSS observation among post-warmup samples
// (tie-breaking toward later samples) so transient allocation spikes do not skew steady-state metrics.
func selectSteadyStateSample(warm []residencySample) residencySample {
	ordered := slices.Clone(warm)
	slices.SortFunc(ordered, func(a, b residencySample) int {
		if a.totalBytes < b.totalBytes {
			return -1
		}
		if a.totalBytes > b.totalBytes {
			return 1
		}
		if a.at.Before(b.at) {
			return -1
		}
		if a.at.After(b.at) {
			return 1
		}
		return 0
	})
	return ordered[len(ordered)/2]
}

func buildBaselineResidencyReport(obs affinity.Observed, peakBytes uint64) *v1.AffinityReport {
	if peakBytes == 0 && obs.CPUs == "" && obs.MemoryPolicy == "" && len(obs.MemoryNodes) == 0 {
		return nil
	}
	detail := "unpinned baseline residency observed (no affinity policy requested)"
	if peakBytes == 0 {
		detail = "no NUMA memory residency measured (no affinity policy requested)"
	}
	return &v1.AffinityReport{
		ObservedCpus:         obs.CPUs,
		ObservedMemoryPolicy: obs.MemoryPolicy,
		MemoryNodes:          cloneNumaMemory(obs.MemoryNodes),
		Achieved:             true,
		Detail:               detail,
		Warnings:             slices.Clone(obs.Warnings),
	}
}

func evaluatePlannedResidency(plan *affinity.Plan, applied affinity.Applied, obs affinity.Observed, peakBytes uint64, sampleCount int) *v1.AffinityReport {
	wantMem := plan.Requested.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED
	premature := wantMem && applied.Memory && len(plan.TargetNodes) > 0 && peakBytes > 0 &&
		(peakBytes < minResidencyWarnBytes || sampleCount < 2)

	if !premature {
		return affinity.Evaluate(plan, applied, obs)
	}

	// Compute observed local ratios first; only apply the premature guard when the ratio
	// would otherwise trigger a false degradation on tiny or short-lived RSS.
	full := affinity.Evaluate(plan, applied, obs)
	if full == nil || full.GetLocalMemoryRatio() >= affinity.LocalRatioThreshold {
		return full
	}

	obsNoMem := cloneObserved(obs)
	obsNoMem.MemoryNodes = nil
	base := affinity.Evaluate(plan, applied, obsNoMem)
	if base == nil {
		return full
	}

	// Filter out the synthetic "no NUMA memory distribution measured" warning from obsNoMem.
	filtered := make([]string, 0, len(base.Warnings)+1)
	for _, w := range base.Warnings {
		if w == "no NUMA memory distribution measured from /proc/<pid>/numa_maps" {
			continue
		}
		filtered = append(filtered, w)
	}

	var reason string
	switch {
	case peakBytes < minResidencyWarnBytes:
		reason = fmt.Sprintf("NUMA locality not assessed: peak RSS (%s) is below %s threshold (observed %.1f%% local across %d sample(s))",
			estimate.Human(peakBytes), estimate.Human(minResidencyWarnBytes), full.GetLocalMemoryRatio()*100, sampleCount)
	default:
		reason = fmt.Sprintf("NUMA locality not assessed: process exited after %d sample(s) before steady-state residency stabilized (observed %.1f%% local at %s)",
			sampleCount, full.GetLocalMemoryRatio()*100, estimate.Human(peakBytes))
	}
	filtered = append(filtered, reason)

	base.MemoryNodes = cloneNumaMemory(obs.MemoryNodes)
	base.LocalMemoryRatio = full.GetLocalMemoryRatio()
	base.LocalAnonRatio = full.GetLocalAnonRatio()
	base.Warnings = filtered
	if base.GetAchieved() {
		base.Detail = reason
	} else if base.Detail != "" {
		base.Detail = base.Detail + "; " + reason
	} else {
		base.Detail = reason
	}
	return base
}

func cloneObserved(obs affinity.Observed) affinity.Observed {
	return affinity.Observed{
		CPUs:         obs.CPUs,
		MemoryPolicy: obs.MemoryPolicy,
		MemoryNodes:  cloneNumaMemory(obs.MemoryNodes),
		Warnings:     slices.Clone(obs.Warnings),
	}
}

func cloneNumaMemory(nodes []*v1.NumaMemory) []*v1.NumaMemory {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]*v1.NumaMemory, len(nodes))
	for i, nm := range nodes {
		if nm != nil {
			out[i] = proto.Clone(nm).(*v1.NumaMemory)
		}
	}
	return out
}
