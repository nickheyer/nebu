package bench

import (
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/nebu/pkg/affinity"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

type residencySample struct {
	totalBytes uint64
	localRatio float64
}

// residencyTracker periodically samples /proc/<pid>/numa_maps across a benchmark
// run and retains the peak-RSS observation so process teardown never overwrites
// the steady-state NUMA residency measurement.
type residencyTracker struct {
	plan      *affinity.Plan
	targetSet map[uint32]bool
	measure   func(int) affinity.Observed
	pid       int
	interval  time.Duration

	mu          sync.Mutex
	samples     []residencySample
	peakObs     affinity.Observed
	peakBytes   uint64
	firstCPUs   string
	firstPolicy string
	anyObs      affinity.Observed

	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

func startResidencyTracker(plan *affinity.Plan, measure func(int) affinity.Observed, pid int, interval time.Duration) *residencyTracker {
	if plan == nil || measure == nil || pid <= 0 {
		return nil
	}
	if interval <= 0 {
		interval = affinityPollInterval
	}
	targetSet := make(map[uint32]bool, len(plan.TargetNodes))
	for _, id := range plan.TargetNodes {
		targetSet[id] = true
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

func (t *residencyTracker) record(obs affinity.Observed) {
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
	t.samples = append(t.samples, residencySample{
		totalBytes: totalBytes,
		localRatio: localRatio,
	})
	if totalBytes > t.peakBytes {
		t.peakBytes = totalBytes
		t.peakObs = cloneObserved(obs)
	}
}

// stopAndEvaluate stops polling, evaluates affinity against the peak-RSS observation,
// and attaches peak-RSS and post-warmup NUMA locality trajectory fields.
func (t *residencyTracker) stopAndEvaluate(applied affinity.Applied) *v1.AffinityReport {
	if t == nil {
		return nil
	}
	t.stopOnce.Do(func() {
		close(t.done)
		t.wg.Wait()
	})

	t.mu.Lock()
	obs := t.anyObs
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
	samples := slices.Clone(t.samples)
	t.mu.Unlock()

	report := affinity.Evaluate(t.plan, applied, obs)
	if report == nil {
		return nil
	}
	report.ResidencySamples = uint32(len(samples))
	if peakBytes > 0 {
		report.PeakRssBytes = peakBytes
		report.PeakRssLocalRatio = report.GetLocalMemoryRatio()
		report.PeakRssMemoryNodes = cloneNumaMemory(obs.MemoryNodes)

		warmupFloor := peakBytes / 2
		if warmupFloor == 0 {
			warmupFloor = 1
		}
		minAfter := 1.0
		haveWarm := false
		for _, s := range samples {
			if s.totalBytes < warmupFloor {
				continue
			}
			if !haveWarm || s.localRatio < minAfter {
				minAfter = s.localRatio
				haveWarm = true
			}
		}
		if haveWarm {
			report.MinLocalRatioAfterWarmup = minAfter
		}
	}
	return report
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
