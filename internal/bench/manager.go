package bench

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/nebu/internal/db"
	"github.com/nickheyer/nebu/internal/installs"
	"github.com/nickheyer/nebu/internal/instances"
	"github.com/nickheyer/nebu/internal/slots"
	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/events"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/store"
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

	mu        sync.Mutex
	running   map[string]*v1.Task
	helpCache map[string]string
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

	if hasOnline {
		spec := proto.Clone(req.GetOnline()).(*v1.OnlineBenchmarkSpec)
		prep, err := m.prepareOnline(ctx, spec, run)
		if err != nil {
			return nil, nil, err
		}
		run.Kind = v1.BenchmarkKind_BENCHMARK_KIND_ONLINE
		run.Online = spec
		if run.Name == "" {
			run.Name = "online " + prep.label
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

	var job *v1.BenchmarkRun
	ready := make(chan struct{})
	task := m.Tasks.Start(kindBenchmark, title, labels, func(tctx context.Context, h *tasks.Handle) error {
		<-ready
		defer m.untrack(job.GetId())
		job.StartedAt = timestamppb.Now()
		err := execFn(tctx, h, job)
		return m.finish(tctx, job, err)
	})
	run.TaskId = task.GetId()
	job = proto.Clone(run).(*v1.BenchmarkRun)
	m.track(run.GetId(), task)
	if err := m.save(ctx, run, v1.EventAction_EVENT_ACTION_CREATED); err != nil {
		m.untrack(run.GetId())
		_, _ = m.Tasks.Cancel(task.GetId())
		close(ready)
		return nil, nil, err
	}
	close(ready)
	return proto.Clone(run).(*v1.BenchmarkRun), task, nil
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
	return items, next, nil
}

// Get fetches one benchmark run by ID, returning ErrUnknownBenchmark when absent.
func (m *Manager) Get(ctx context.Context, id string) (*v1.BenchmarkRun, error) {
	run, err := m.DB.GetBenchmark(ctx, id)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrUnknownBenchmark, id)
	}
	return run, err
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
	m.Events.Publish(v1.EventKind_EVENT_KIND_BENCHMARK, v1.EventAction_EVENT_ACTION_DELETED, run.GetId(), run)
	return run, nil
}

// Compare loads baselineID and candidateID and computes their structured A/B diff.
func (m *Manager) Compare(ctx context.Context, baselineID, candidateID string) (*v1.BenchmarkComparison, error) {
	baseline, err := m.Get(ctx, baselineID)
	if err != nil {
		return nil, err
	}
	candidate, err := m.Get(ctx, candidateID)
	if err != nil {
		return nil, err
	}
	return CompareRuns(baseline, candidate), nil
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
	if err := m.DB.PutBenchmark(ctx, run); err != nil {
		return err
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_BENCHMARK, action, run.GetId(), run)
	return nil
}

func (m *Manager) finish(ctx context.Context, run *v1.BenchmarkRun, err error) error {
	run.FinishedAt = timestamppb.Now()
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
