package bench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/probes"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
)

const kindBenchmark = "benchmark"

var (
	// ErrUnknownBenchmark reports a benchmark ID that does not exist.
	ErrUnknownBenchmark = errors.New("unknown benchmark")
	// ErrBenchmark reports an invalid benchmark request or unresolvable target.
	ErrBenchmark = errors.New("invalid benchmark request")
	// ErrBenchmarkBusy reports a benchmark refused because it is running or target GPUs are occupied.
	ErrBenchmarkBusy = errors.New("benchmark busy")
)

// LocalGateway dispatches in-process HTTP requests to the daemon's gateway.
type LocalGateway interface {
	Client(origin string) *http.Client
	LocalBase() string
}

// Manager runs, persists, lists, deletes, and compares benchmark runs.
type Manager struct {
	DB        *db.DB
	Slots     *slots.Manager
	Instances *instances.Manager
	Installs  *installs.Manager
	Store     *store.Store
	Host      *host.Prober
	Tasks     *tasks.Manager
	Events    *events.Bus
	Gateway   LocalGateway
	Log       *slog.Logger

	// HTTPClient overrides the redirect-refusing HTTP client used for direct instance probes in tests.
	HTTPClient *http.Client
	// MeasureAffinity overrides affinity.Measure for offline sweep verification in tests.
	MeasureAffinity func(pid int) affinity.Observed
	// NvidiaSMIBin overrides the nvidia-smi executable path for GPU sampling in tests.
	NvidiaSMIBin string
	// PerfBin overrides the perf executable path for Linux hardware counter sampling in tests.
	PerfBin string

	mu         sync.Mutex
	running    map[string]*v1.Task
	slotSweeps map[string]string
	capsCache  map[string]*runtimes.BenchCapabilities
	hashCache  map[string]string
}

// Recover marks benchmark runs left running by a previous daemon as failed.
func (m *Manager) Recover(ctx context.Context) error {
	if m.DB == nil {
		return nil
	}
	n, err := m.DB.FailUnfinishedBenchmarks(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		m.log().Info("marked unfinished benchmarks from the previous daemon as failed", "benchmarks", n)
	}
	return nil
}

// Run validates req, persists a running benchmark record, and launches its background task.
func (m *Manager) Run(ctx context.Context, req *v1.RunBenchmarkRequest) (*v1.BenchmarkRun, *v1.Task, error) {
	if req == nil {
		return nil, nil, fmt.Errorf("%w: request is nil", ErrBenchmark)
	}
	hasOnline := req.GetOnline() != nil
	hasOffline := req.GetOffline() != nil
	if hasOnline == hasOffline {
		return nil, nil, fmt.Errorf("%w: exactly one of online or offline spec is required", ErrBenchmark)
	}
	if req.GetHardware().GetSampleIntervalMs() > 60000 {
		return nil, nil, fmt.Errorf("%w: sample_interval_ms %d exceeds 60000", ErrBenchmark, req.GetHardware().GetSampleIntervalMs())
	}
	if m.DB == nil || m.Tasks == nil {
		return nil, nil, errors.New("benchmark manager requires DB and Tasks")
	}

	now := timestamppb.Now()
	run := &v1.BenchmarkRun{
		Id:              db.NewID(),
		Name:            strings.TrimSpace(req.GetName()),
		State:           v1.BenchmarkState_BENCHMARK_STATE_RUNNING,
		CreatedAt:       now,
		Tags:            cleanTags(req.GetTags()),
		HardwareOptions: cloneHardwareOptions(req.GetHardware()),
	}

	var title string
	var labels map[string]string
	var execFn func(context.Context, *tasks.Handle, *v1.BenchmarkRun) error
	var sweepSlotID string

	if hasOnline {
		spec := proto.Clone(req.GetOnline()).(*v1.OnlineBenchmarkSpec)
		prep, err := m.prepareOnline(ctx, spec, run)
		if err != nil {
			return nil, nil, err
		}
		if len(prep.candidates) > 0 && prep.slot != nil {
			if err := m.acquireSlotSweep(prep.slot.GetId(), run.GetId()); err != nil {
				return nil, nil, err
			}
			sweepSlotID = prep.slot.GetId()
		}
		run.Kind = v1.BenchmarkKind_BENCHMARK_KIND_ONLINE
		run.Online = spec
		if run.Name == "" {
			if len(prep.candidates) > 0 {
				run.Name = "online-sweep " + prep.label
			} else {
				run.Name = "online " + prep.label
			}
		}
		title = "benchmark " + run.Name
		labels = benchmarkLabels(run, "online")
		execFn = func(tctx context.Context, h *tasks.Handle, job *v1.BenchmarkRun) error {
			return m.runOnline(tctx, h, job, prep)
		}
	} else {
		spec := proto.Clone(req.GetOffline()).(*v1.OfflineSweepSpec)
		prep, err := m.prepareOffline(ctx, spec, run)
		if err != nil {
			return nil, nil, err
		}
		run.Kind = v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE
		run.Offline = spec
		if run.Name == "" {
			run.Name = "sweep " + prep.label
		}
		title = "benchmark " + run.Name
		labels = benchmarkLabels(run, "offline")
		execFn = func(tctx context.Context, h *tasks.Handle, job *v1.BenchmarkRun) error {
			return m.runOffline(tctx, h, job, prep)
		}
	}

	preflightNotice := m.applyPerfPreflight(ctx, run)

	var job *v1.BenchmarkRun
	var aborted bool
	ready := make(chan struct{})
	task := m.Tasks.Start(kindBenchmark, title, labels, func(tctx context.Context, h *tasks.Handle) (retErr error) {
		<-ready
		if aborted {
			return context.Canceled
		}
		defer m.untrack(job.GetId())
		if sweepSlotID != "" {
			defer m.releaseSlotSweep(sweepSlotID, job.GetId())
		}
		defer func() {
			if r := recover(); r != nil {
				m.log().Error("benchmark task panicked", "benchmark", job.GetId(), "panic", r)
				retErr = m.finish(tctx, job, fmt.Errorf("benchmark panicked: %v", r))
			}
		}()
		job.StartedAt = timestamppb.Now()
		if preflightNotice != "" {
			h.Logf("preflight warning: %s", preflightNotice)
		}
		err := execFn(tctx, h, job)
		return m.finish(tctx, job, err)
	})
	run.TaskId = task.GetId()
	job = proto.Clone(run).(*v1.BenchmarkRun)
	m.track(run.GetId(), task)
	if err := m.save(ctx, run, v1.EventAction_EVENT_ACTION_CREATED); err != nil {
		aborted = true
		m.untrack(run.GetId())
		if sweepSlotID != "" {
			m.releaseSlotSweep(sweepSlotID, run.GetId())
		}
		_, _ = m.Tasks.Cancel(task.GetId())
		close(ready)
		return nil, nil, err
	}
	close(ready)
	return Sanitize(run), task, nil
}

// List returns persisted benchmark runs newest first with cursor pagination.
func (m *Manager) List(ctx context.Context, req *v1.ListBenchmarksRequest) ([]*v1.BenchmarkRun, string, error) {
	if req == nil {
		req = &v1.ListBenchmarksRequest{}
	}
	start, err := parseCursor(req.GetCursor())
	if err != nil {
		return nil, "", err
	}
	limit := int(req.GetLimit())
	queryLimit := limit
	if limit > 0 {
		queryLimit = limit + 1
	}
	items, err := m.DB.ListBenchmarks(ctx, db.BenchmarkQuery{
		SlotID:    strings.TrimSpace(req.GetSlotId()),
		InstallID: strings.TrimSpace(req.GetInstallId()),
		Kind:      req.GetKind(),
		Query:     req.GetQuery(),
		Limit:     queryLimit,
		Offset:    start,
	})
	if err != nil {
		return nil, "", err
	}
	next := ""
	if limit > 0 && len(items) > limit {
		items = items[:limit]
		next = strconv.Itoa(start + limit)
	}
	sanitized := make([]*v1.BenchmarkRun, len(items))
	for i, item := range items {
		sanitized[i] = Sanitize(item)
	}
	return sanitized, next, nil
}

// Get fetches one benchmark run by ID, returning ErrUnknownBenchmark when absent.
func (m *Manager) Get(ctx context.Context, id string) (*v1.BenchmarkRun, error) {
	run, err := m.DB.GetBenchmark(ctx, id)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrUnknownBenchmark, id)
	}
	return Sanitize(run), err
}

// Delete removes a completed benchmark run and refuses to delete one currently running.
func (m *Manager) Delete(ctx context.Context, id string) (*v1.BenchmarkRun, error) {
	run, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if m.isRunning(id) || run.GetState() == v1.BenchmarkState_BENCHMARK_STATE_RUNNING {
		return nil, fmt.Errorf("%w: benchmark %s is still running, cancel its task first", ErrBenchmarkBusy, id)
	}
	if _, err := m.DB.DeleteBenchmark(ctx, id); err != nil {
		return nil, err
	}
	clean := Sanitize(run)
	m.Events.Publish(v1.EventKind_EVENT_KIND_BENCHMARK, v1.EventAction_EVENT_ACTION_DELETED, clean.GetId(), clean)
	return clean, nil
}

// Compare loads baselineID and candidateID and computes their structured A/B diff.
func (m *Manager) Compare(ctx context.Context, baselineID, candidateID string) (*v1.BenchmarkComparison, error) {
	return m.CompareWithOptions(ctx, baselineID, candidateID, CompareOptions{})
}

// CompareWithOptions loads baselineID and candidateID and computes their normalized A/B diff
// using explicit match dimensions, ignored parameters, and trial filters.
func (m *Manager) CompareWithOptions(ctx context.Context, baselineID, candidateID string, opts CompareOptions) (*v1.BenchmarkComparison, error) {
	baseline, err := m.Get(ctx, baselineID)
	if err != nil {
		return nil, err
	}
	candidate, err := m.Get(ctx, candidateID)
	if err != nil {
		return nil, err
	}
	return SanitizeComparison(CompareRunsWithOptions(baseline, candidate, opts)), nil
}

// Telemetry returns persisted hardware telemetry samples and phase spans for one benchmark run.
func (m *Manager) Telemetry(ctx context.Context, req *v1.GetBenchmarkTelemetryRequest) (*v1.GetBenchmarkTelemetryResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, fmt.Errorf("%w: benchmark id is required", ErrBenchmark)
	}
	run, err := m.Get(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	samples, err := m.DB.ListBenchmarkTelemetry(ctx, run.GetId(), req.GetPhase(), req.GetDeviceId())
	if err != nil {
		return nil, err
	}
	total := uint32(len(samples))
	downsampled := false
	if maxPts := int(req.GetMaxPoints()); maxPts > 0 && len(samples) > maxPts {
		samples = downsampleTelemetry(samples, maxPts)
		downsampled = true
	}
	var spans []*v1.BenchmarkPhaseSpan
	for _, sp := range run.GetHardware().GetPhaseSpans() {
		if req.GetPhase() != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED && sp.GetPhase() != req.GetPhase() {
			continue
		}
		spans = append(spans, proto.Clone(sp).(*v1.BenchmarkPhaseSpan))
	}
	return &v1.GetBenchmarkTelemetryResponse{
		BenchmarkId:  run.GetId(),
		TotalSamples: total,
		Samples:      samples,
		PhaseSpans:   spans,
		Downsampled:  downsampled,
	}, nil
}

func (m *Manager) applyPerfPreflight(ctx context.Context, run *v1.BenchmarkRun) string {
	if m.Host == nil || run == nil || !run.GetHardwareOptions().GetSamplePerf() {
		return ""
	}
	prof, err := m.Host.Profile(ctx, false)
	if err != nil || prof == nil {
		return ""
	}
	tel := prof.GetTelemetry()
	if tel == nil || tel.GetPerfAvailable() {
		return ""
	}
	if m.PerfBin != "" {
		want := probes.FindPerfBinary(m.PerfBin)
		got := strings.TrimSpace(tel.GetPerfBinary())
		if want != "" && (got == "" || filepath.Clean(want) != filepath.Clean(got)) {
			return ""
		}
	}
	reason := strings.TrimSpace(tel.GetPerfUnavailableReason())
	if reason == "" {
		reason = "Linux perf hardware counters unavailable on this host"
	}
	notice := reason
	if hint := strings.TrimSpace(tel.GetPerfHint()); hint != "" {
		notice = fmt.Sprintf("%s (%s)", reason, hint)
	}
	run.Hardware = &v1.BenchmarkHardwareSummary{
		PerfSampled:           false,
		PerfUnavailableReason: reason,
		Warnings:              []string{notice},
	}
	return notice
}

func (m *Manager) saveTelemetry(benchmarkID string, samples []*v1.BenchmarkTelemetrySample) {
	if m.DB == nil || benchmarkID == "" || len(samples) == 0 {
		return
	}
	if err := m.DB.PutBenchmarkTelemetry(context.Background(), benchmarkID, samples); err != nil {
		m.log().Warn("benchmark telemetry write failed", "id", benchmarkID, "samples", len(samples), "err", err)
	}
}

func downsampleTelemetry(samples []*v1.BenchmarkTelemetrySample, maxPoints int) []*v1.BenchmarkTelemetrySample {
	n := len(samples)
	if maxPoints <= 0 || n <= maxPoints {
		return samples
	}
	if maxPoints == 1 {
		return []*v1.BenchmarkTelemetrySample{samples[0]}
	}
	if maxPoints == 2 {
		return []*v1.BenchmarkTelemetrySample{samples[0], samples[n-1]}
	}

	// Collect endpoints and phase-transition boundaries (both sides of every phase change).
	pinnedMap := map[int]bool{0: true, n - 1: true}
	var boundaries []int
	for i := 1; i < n; i++ {
		if samples[i].GetPhase() != samples[i-1].GetPhase() {
			for _, idx := range []int{i - 1, i} {
				if !pinnedMap[idx] {
					pinnedMap[idx] = true
					boundaries = append(boundaries, idx)
				}
			}
		}
	}

	// If phase boundaries exceed the budget, sample them uniformly so endpoints stay pinned.
	if len(pinnedMap) > maxPoints {
		budget := maxPoints - 2
		kept := map[int]bool{0: true, n - 1: true}
		if budget > 0 && len(boundaries) > 0 {
			step := float64(len(boundaries)-1) / float64(max(budget-1, 1))
			for i := range budget {
				bi := int(float64(i)*step + 0.5)
				if bi >= len(boundaries) {
					bi = len(boundaries) - 1
				}
				kept[boundaries[bi]] = true
			}
		}
		pinnedMap = kept
	}

	pinned := make([]int, 0, len(pinnedMap))
	for idx := range pinnedMap {
		pinned = append(pinned, idx)
	}
	slices.Sort(pinned)

	// Fill remaining point budget across interior intervals by selecting the peak-activity sample
	// in each bucket so transient utilization/power/PCIe spikes are retained.
	remaining := maxPoints - len(pinned)
	if remaining > 0 {
		type gap struct {
			start int // inclusive interior start
			end   int // exclusive interior end
		}
		var gaps []gap
		totalInterior := 0
		for i := 0; i+1 < len(pinned); i++ {
			lo, hi := pinned[i]+1, pinned[i+1]
			if hi > lo {
				gaps = append(gaps, gap{start: lo, end: hi})
				totalInterior += hi - lo
			}
		}
		if totalInterior > 0 {
			alloc := make([]int, len(gaps))
			used := 0
			for i, g := range gaps {
				share := int(float64(remaining)*float64(g.end-g.start)/float64(totalInterior) + 0.5)
				if share > g.end-g.start {
					share = g.end - g.start
				}
				alloc[i] = share
				used += share
			}
			// Rebalance rounding drift against remaining budget.
			for used > remaining {
				best := -1
				for i := range alloc {
					if alloc[i] > 0 && (best < 0 || alloc[i] > alloc[best]) {
						best = i
					}
				}
				if best < 0 {
					break
				}
				alloc[best]--
				used--
			}
			for used < remaining {
				best := -1
				for i, g := range gaps {
					if alloc[i] < g.end-g.start && (best < 0 || (g.end-g.start)-alloc[i] > (gaps[best].end-gaps[best].start)-alloc[best]) {
						best = i
					}
				}
				if best < 0 {
					break
				}
				alloc[best]++
				used++
			}
			for i, g := range gaps {
				k := alloc[i]
				if k <= 0 {
					continue
				}
				width := float64(g.end-g.start) / float64(k)
				for b := range k {
					bLo := g.start + int(float64(b)*width)
					bHi := g.start + int(float64(b+1)*width)
					if b == k-1 || bHi > g.end {
						bHi = g.end
					}
					if bHi <= bLo {
						bHi = min(bLo+1, g.end)
					}
					bestIdx := bLo
					bestScore := telemetryActivityScore(samples[bLo])
					for j := bLo + 1; j < bHi; j++ {
						if sc := telemetryActivityScore(samples[j]); sc > bestScore {
							bestScore = sc
							bestIdx = j
						}
					}
					pinnedMap[bestIdx] = true
				}
			}
		}
	}

	indices := make([]int, 0, len(pinnedMap))
	for idx := range pinnedMap {
		indices = append(indices, idx)
	}
	slices.Sort(indices)

	out := make([]*v1.BenchmarkTelemetrySample, 0, len(indices))
	for _, idx := range indices {
		out = append(out, samples[idx])
	}
	return out
}

func telemetryActivityScore(s *v1.BenchmarkTelemetrySample) float64 {
	if s == nil {
		return 0
	}
	var score float64
	for _, g := range s.GetGpus() {
		score += g.GetGpuUtilPct() + g.GetPowerWatts() + g.GetPcieTxMbps() + g.GetPcieRxMbps() + float64(g.GetVramUsedBytes())/float64(1<<30)
	}
	if cpu := s.GetCpu(); cpu != nil {
		score += cpu.GetUtilPct()
	}
	return score
}

// Sanitize returns a copy of run with secret parameters, extra args, errors,
// trial errors/params, measurements, and raw profile JSON redacted.
func Sanitize(run *v1.BenchmarkRun) *v1.BenchmarkRun {
	if run == nil {
		return nil
	}
	out := proto.Clone(run).(*v1.BenchmarkRun)
	if len(out.Params) > 0 {
		out.Params = redact.Params(out.Params)
	}
	if out.Error != "" {
		out.Error = redact.String(out.Error)
	}
	if out.RawProfileJson != "" {
		out.RawProfileJson = redact.JSON(out.RawProfileJson)
	}
	if out.Offline != nil && out.Offline.ExtraArgs != "" {
		out.Offline.ExtraArgs = redact.String(out.Offline.ExtraArgs)
	}
	if out.Online != nil {
		for _, c := range out.Online.Candidates {
			if c == nil {
				continue
			}
			if len(c.Params) > 0 {
				c.Params = redact.Params(c.Params)
			}
			if c.Args != "" {
				c.Args = redact.String(c.Args)
			}
		}
	}
	for _, snap := range out.CandidateSnapshots {
		if snap == nil {
			continue
		}
		if len(snap.Params) > 0 {
			snap.Params = redact.Params(snap.Params)
		}
		if snap.Args != "" {
			snap.Args = redact.String(snap.Args)
		}
		if snap.Error != "" {
			snap.Error = redact.String(snap.Error)
		}
		for _, meas := range snap.Measurements {
			if meas.Line != "" {
				meas.Line = redact.String(meas.Line)
			}
		}
	}
	for _, t := range out.Trials {
		if t.Error != "" {
			t.Error = redact.String(t.Error)
		}
		if len(t.PointParams) > 0 {
			t.PointParams = redact.Params(t.PointParams)
		}
		sanitizeHardwareSummary(t.Hardware)
		sanitizeReliabilityWarnings(t.ReliabilityWarnings)
	}
	sanitizeReliabilityWarnings(out.ReliabilityWarnings)
	sanitizeHardwareSummary(out.Hardware)
	for _, meas := range out.Measurements {
		if meas.Line != "" {
			meas.Line = redact.String(meas.Line)
		}
	}
	if d := out.Diagnostics; d != nil {
		if len(d.Command) > 0 {
			d.Command = redact.Args(d.Command)
		}
		if d.Stdout != "" {
			d.Stdout = redact.String(d.Stdout)
		}
		if d.Stderr != "" {
			d.Stderr = redact.String(d.Stderr)
		}
	}
	if p := out.Provenance; p != nil {
		if len(p.Command) > 0 {
			p.Command = redact.Args(p.Command)
		}
		if len(p.EnvOverrides) > 0 {
			p.EnvOverrides = redact.Env(p.EnvOverrides)
		}
		if len(p.BuildVars) > 0 {
			p.BuildVars = redact.Params(p.BuildVars)
		}
		for i, patch := range p.BuildPatches {
			p.BuildPatches[i] = redact.String(patch)
		}
		if len(p.RuntimeDefaults) > 0 {
			p.RuntimeDefaults = redact.Params(p.RuntimeDefaults)
		}
	}
	if pr := out.Parity; pr != nil {
		sanitizeParitySettings(pr.Inherited)
		sanitizeParitySettings(pr.Overridden)
		sanitizeParitySettings(pr.Omitted)
	}
	if prog := out.Progress; prog != nil && len(prog.CurrentParams) > 0 {
		prog.CurrentParams = redact.Params(prog.CurrentParams)
	}
	for i, w := range out.Warnings {
		out.Warnings[i] = redact.String(w)
	}
	return out
}

func sanitizeHardwareSummary(hw *v1.BenchmarkHardwareSummary) {
	if hw == nil {
		return
	}
	if hw.PerfUnavailableReason != "" {
		hw.PerfUnavailableReason = redact.String(hw.PerfUnavailableReason)
	}
	if hw.PcieUnavailableReason != "" {
		hw.PcieUnavailableReason = redact.String(hw.PcieUnavailableReason)
	}
	for i, w := range hw.Warnings {
		hw.Warnings[i] = redact.String(w)
	}
}

func sanitizeParitySettings(settings []*v1.BenchmarkParitySetting) {
	for _, s := range settings {
		if s == nil {
			continue
		}
		if s.Value != "" {
			s.Value = redactParityValue(s.Name, s.Value)
		}
		if s.Reason != "" {
			s.Reason = redact.String(s.Reason)
		}
	}
}

// SanitizeComparison returns a copy of cmp with both runs and parameter diffs
// redacted.
func SanitizeComparison(cmp *v1.BenchmarkComparison) *v1.BenchmarkComparison {
	if cmp == nil {
		return nil
	}
	out := proto.Clone(cmp).(*v1.BenchmarkComparison)
	out.Baseline = Sanitize(out.Baseline)
	out.Candidate = Sanitize(out.Candidate)
	for _, d := range out.ParamDiffs {
		secret := redact.IsSecretKey(d.GetKey())
		if !secret {
			if envName, ok := strings.CutPrefix(d.GetKey(), "env."); ok {
				secret = redact.IsSecretKey(envName)
			}
		}
		if secret {
			if d.Baseline != "" {
				d.Baseline = redact.Placeholder
			}
			if d.Candidate != "" {
				d.Candidate = redact.Placeholder
			}
		} else {
			d.Baseline = redact.String(d.Baseline)
			d.Candidate = redact.String(d.Candidate)
		}
	}
	for i, w := range out.CompatibilityWarnings {
		out.CompatibilityWarnings[i] = redact.String(w)
	}
	sanitizeReliabilityWarnings(out.ReliabilityWarnings)
	for _, t := range out.Trials {
		if t == nil {
			continue
		}
		if len(t.MatchedParams) > 0 {
			t.MatchedParams = redact.Params(t.MatchedParams)
		}
		sanitizeReliabilityWarnings(t.ReliabilityWarnings)
	}
	return out
}

func sanitizeReliabilityWarnings(warnings []*v1.BenchmarkReliabilityWarning) {
	for _, w := range warnings {
		if w != nil && w.Message != "" {
			w.Message = redact.String(w.Message)
		}
	}
}

func (m *Manager) acquireSlotSweep(slotID, benchID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.slotSweeps == nil {
		m.slotSweeps = map[string]string{}
	}
	if active, busy := m.slotSweeps[slotID]; busy {
		return fmt.Errorf("%w: slot %s already has an active online sweep (%s)", ErrBenchmarkBusy, slotID, active)
	}
	m.slotSweeps[slotID] = benchID
	return nil
}

func (m *Manager) releaseSlotSweep(slotID, benchID string) {
	m.mu.Lock()
	if m.slotSweeps[slotID] == benchID {
		delete(m.slotSweeps, slotID)
	}
	m.mu.Unlock()
}

func (m *Manager) track(id string, task *v1.Task) {
	m.mu.Lock()
	if m.running == nil {
		m.running = map[string]*v1.Task{}
	}
	m.running[id] = task
	m.mu.Unlock()
}

func (m *Manager) untrack(id string) {
	m.mu.Lock()
	delete(m.running, id)
	m.mu.Unlock()
}

func (m *Manager) isRunning(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.running[id]
	return ok
}

func (m *Manager) save(ctx context.Context, run *v1.BenchmarkRun, action v1.EventAction) error {
	clean := Sanitize(run)
	if err := m.DB.PutBenchmark(ctx, clean); err != nil {
		return err
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_BENCHMARK, action, clean.GetId(), clean)
	return nil
}

func (m *Manager) finish(ctx context.Context, run *v1.BenchmarkRun, err error) error {
	run.FinishedAt = timestamppb.Now()
	if len(run.Trials) > 0 {
		for _, tr := range run.Trials {
			if tr != nil && len(tr.ReliabilityWarnings) == 0 {
				tr.ReliabilityWarnings = evaluateTrialReliability(tr)
			}
		}
		run.Summary = summarizeTrials(run.Trials)
		run.ReliabilityWarnings = mergeRunReliability(run.Trials, run.ReliabilityWarnings)
	}
	if run.Progress != nil && run.StartedAt != nil {
		if elapsed := run.FinishedAt.AsTime().Sub(run.StartedAt.AsTime()).Milliseconds(); elapsed > 0 {
			run.Progress.ElapsedMs = uint64(elapsed)
		}
		if err == nil {
			run.Progress.EstimatedRemainingMs = 0
		}
	}
	switch {
	case err == nil:
		run.State = v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED
	case errors.Is(err, context.Canceled) || ctx.Err() != nil:
		run.State = v1.BenchmarkState_BENCHMARK_STATE_CANCELLED
		run.Error = err.Error()
	default:
		run.State = v1.BenchmarkState_BENCHMARK_STATE_FAILED
		run.Error = err.Error()
	}
	if perr := m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED); perr != nil {
		m.log().Warn("benchmark record write failed", "id", run.GetId(), "err", perr)
	}
	return err
}

func (m *Manager) log() *slog.Logger {
	if m.Log != nil {
		return m.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (m *Manager) httpClient() *http.Client {
	if m.HTTPClient != nil {
		return m.HTTPClient
	}
	return noRedirectHTTPClient
}

func (m *Manager) measureAffinity(pid int) affinity.Observed {
	if m.MeasureAffinity != nil {
		return m.MeasureAffinity(pid)
	}
	return affinity.Measure(pid)
}

func (m *Manager) installBuildCommit(ctx context.Context, installID string) string {
	if m.Installs == nil || installID == "" {
		return ""
	}
	in, err := m.Installs.Get(ctx, installID)
	if err != nil {
		return ""
	}
	return buildCommitOf(in)
}

func buildCommitOf(in *v1.Install) string {
	if in == nil {
		return ""
	}
	return cmp.Or(strings.TrimSpace(in.GetFacts()["commit"]), strings.TrimSpace(in.GetVersion()))
}

func parseCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: invalid cursor %q", ErrBenchmark, cursor)
	}
	return n, nil
}

func cleanTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

func cloneHardwareOptions(h *v1.BenchmarkHardwareOptions) *v1.BenchmarkHardwareOptions {
	if h == nil {
		return nil
	}
	return proto.Clone(h).(*v1.BenchmarkHardwareOptions)
}

func benchmarkLabels(run *v1.BenchmarkRun, mode string) map[string]string {
	labels := map[string]string{
		"benchmark": run.GetId(),
		"mode":      mode,
	}
	if run.GetSlotId() != "" {
		labels["slot"] = run.GetSlotId()
	}
	if run.GetInstallId() != "" {
		labels["install"] = run.GetInstallId()
	}
	if run.GetRuntimeId() != "" {
		labels["runtime"] = run.GetRuntimeId()
	}
	return labels
}

// summarizeTrials aggregates headline metrics across all trials in a run.
func summarizeTrials(trials []*v1.BenchmarkTrial) *v1.BenchmarkSummary {
	summary := &v1.BenchmarkSummary{
		TrialsTotal: uint32(len(trials)),
	}
	var promptSum, decodeSum, msSum, ttftSum float64
	var promptN, decodeN, msN, ttftN int
	var draftOffered, draftAccepted uint64
	var acceptSum, tpvcSum float64
	var acceptN, tpvcN int

	for _, t := range trials {
		if t.GetError() != "" {
			continue
		}
		summary.TrialsSucceeded++
		if v := t.GetPromptTokensPerSecond(); v > 0 {
			promptSum += v
			promptN++
		}
		if v := t.GetDecodeTokensPerSecond(); v > 0 {
			decodeSum += v
			decodeN++
		}
		if v := t.GetMsPerToken(); v > 0 {
			msSum += v
			msN++
		}
		if v := t.GetTtftMs(); v > 0 {
			ttftSum += v
			ttftN++
		}
		if t.GetDraftOffered() > 0 {
			draftOffered += uint64(t.GetDraftOffered())
			draftAccepted += uint64(t.GetDraftAccepted())
		} else if v := t.GetDraftAcceptanceRate(); v > 0 {
			acceptSum += v
			acceptN++
		}
		if v := t.GetTokensPerVerifyCycle(); v > 0 {
			tpvcSum += v
			tpvcN++
		}
	}

	if promptN > 0 {
		summary.PromptTokensPerSecond = promptSum / float64(promptN)
	}
	if decodeN > 0 {
		summary.DecodeTokensPerSecond = decodeSum / float64(decodeN)
	}
	switch {
	case msN > 0:
		summary.MsPerToken = msSum / float64(msN)
	case summary.DecodeTokensPerSecond > 0:
		summary.MsPerToken = 1000.0 / summary.DecodeTokensPerSecond
	}
	if ttftN > 0 {
		summary.TtftMs = ttftSum / float64(ttftN)
	}
	switch {
	case draftOffered > 0:
		summary.DraftAcceptanceRate = float64(draftAccepted) / float64(draftOffered)
	case acceptN > 0:
		summary.DraftAcceptanceRate = acceptSum / float64(acceptN)
	}
	if tpvcN > 0 {
		summary.TokensPerVerifyCycle = tpvcSum / float64(tpvcN)
	}
	return summary
}
