package doctor

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
)

// A host probe that reports each run and holds it until the test lets it finish
type gate struct{ started, release chan struct{} }

func (gate) ID() string               { return "gate" }
func (gate) Description() string      { return "a probe the test holds open" }
func (gate) Runs(string, string) bool { return true }
func (g gate) Run(ctx context.Context) host.Result {
	g.started <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
	}
	return host.Result{Status: v1.ProbeStatus_PROBE_STATUS_OK}
}

func newDoctor(t *testing.T, ctx context.Context, probe host.Probe) *Doctor {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	rts, err := runtimes.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	recipes, err := build.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	return &Doctor{Host: prober, Runtimes: rts, Sources: sources.NewRegistry(), Store: blobs, Installs: &installs.Manager{DB: database, Host: prober, Recipes: recipes}, Tasks: tasks.New(ctx, log, database, events.New())}
}

// Probe tasks the doctor started, oldest first
func probeTasks(d *Doctor) []*v1.Task {
	var out []*v1.Task
	for _, t := range d.Tasks.List(false) {
		if t.GetKind() == Kind {
			out = append(out, t)
		}
	}
	return out
}

// Waits until every probe task has ended
func settled(t *testing.T, d *Doctor) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ended := true
		for _, task := range probeTasks(d) {
			ended = ended && terminal(task.GetState())
		}
		if ended {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("probe tasks never ended")
}

func terminal(s v1.TaskState) bool {
	return s == v1.TaskState_TASK_STATE_SUCCEEDED || s == v1.TaskState_TASK_STATE_FAILED || s == v1.TaskState_TASK_STATE_CANCELED
}

// A forced probe starts at once when none runs, a start while one runs answers with it, and probes
// forced while one runs start exactly one more once it ends
func TestForceQueuesOneProbe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := gate{started: make(chan struct{}, 4), release: make(chan struct{})}
	d := newDoctor(t, ctx, g)
	d.Force()
	<-g.started
	first := probeTasks(d)
	if len(first) != 1 {
		t.Fatalf("%d probe tasks after the first force", len(first))
	}
	if running, err := d.Start(ctx); err != nil || running.GetId() != first[0].GetId() {
		t.Fatalf("a start while a probe runs answers %v err %v, want %s", running.GetId(), err, first[0].GetId())
	}
	d.Force()
	d.Force()
	if n := len(probeTasks(d)); n != 1 {
		t.Fatalf("%d probe tasks while the first runs", n)
	}
	g.release <- struct{}{}
	<-g.started
	if n := len(probeTasks(d)); n != 2 {
		t.Fatalf("%d probe tasks once the first ended", n)
	}
	g.release <- struct{}{}
	settled(t, d)
	if n := len(probeTasks(d)); n != 2 || len(g.started) != 0 {
		t.Fatalf("%d probe tasks and %d probes waiting after the queued one ended", n, len(g.started))
	}
	d.Force()
	<-g.started
	g.release <- struct{}{}
	settled(t, d)
	if n := len(probeTasks(d)); n != 3 {
		t.Fatalf("%d probe tasks after a force with none running", n)
	}
}

// A probe forced while one runs starts its task when that one is cancelled, joining the probe still running, and none starts once the daemon shuts down
func TestForceOutlivesCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := gate{started: make(chan struct{}, 4), release: make(chan struct{})}
	d := newDoctor(t, ctx, g)
	d.Force()
	<-g.started
	d.Force()
	if _, err := d.Tasks.Cancel(probeTasks(d)[0].GetId()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(probeTasks(d)) != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d probe tasks after cancelling the first", len(probeTasks(d)))
		}
		time.Sleep(5 * time.Millisecond)
	}
	d.Force()
	cancel()
	settled(t, d)
	if n := len(probeTasks(d)); n != 2 || len(g.started) != 0 {
		t.Fatalf("%d probe tasks and %d probes started beside the first after shutdown", n, len(g.started))
	}
	g.release <- struct{}{}
}

// A provider no credential has been added for yet is enabled: the check of its source passes and fails no probe
func TestProviderWithoutCredentialIsEnabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := gate{started: make(chan struct{}, 1), release: make(chan struct{})}
	d := newDoctor(t, ctx, g)
	if err := d.Sources.Reload([]*v1.Source{{Id: "openai", Kind: v1.SourceKind_SOURCE_KIND_OPENAI, Name: "OpenAI"}}); err != nil {
		t.Fatal(err)
	}
	d.Force()
	<-g.started
	g.release <- struct{}{}
	settled(t, d)
	task, lines, err := d.Tasks.Get(probeTasks(d)[0].GetId())
	if err != nil {
		t.Fatal(err)
	}
	var said string
	for _, line := range lines {
		if strings.Contains(line, "source.openai") {
			said = line
		}
	}
	if !strings.HasPrefix(said, "ok ") || !strings.Contains(said, "enabled") || strings.Contains(task.GetError(), "failed") {
		t.Fatalf("source check %q, task %s: %s", said, task.GetState(), task.GetError())
	}
}

type staticProbe struct{ res host.Result }

func (staticProbe) ID() string               { return "numa" }
func (staticProbe) Description() string      { return "static numa probe" }
func (staticProbe) Runs(string, string) bool { return true }
func (p staticProbe) Run(context.Context) host.Result {
	return p.res
}

func TestDoctorWarnsWhenContainerBlocksMempolicy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := staticProbe{res: host.Result{
		Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Numa: &v1.NumaTopology{
			Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1}, PhysicalCpus: []uint32{0}}},
			AllowedNodes:          []uint32{0},
			AllowedCpus:           []uint32{0, 1},
			CpuAffinityPermitted:  true,
			MemoryPolicyPermitted: false,
			MemoryPolicyError:     "EPERM (blocked by container seccomp or missing CAP_SYS_NICE)",
		},
	}}
	d := newDoctor(t, ctx, probe)
	d.Force()
	settled(t, d)
	_, lines, err := d.Tasks.Get(probeTasks(d)[0].GetId())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "ok   numa.topology") || !strings.Contains(joined, "ok   numa.cpu_affinity") {
		t.Fatalf("expected ok numa topology/cpu lines, got:\n%s", joined)
	}
	if !strings.Contains(joined, "warn numa.memory_policy") || !strings.Contains(joined, "CAP_SYS_NICE") {
		t.Fatalf("expected warn numa.memory_policy with SYS_NICE hint, got:\n%s", joined)
	}
}

func TestDoctorReportsTelemetryAndMemoryChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe := staticProbe{res: host.Result{
		Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Memory: &v1.MemorySubsystem{
			PopulatedDimms:           4,
			TotalSlots:               8,
			MemoryType:               "DDR5",
			ConfiguredSpeedMts:       4800,
			ChannelsPerSocket:        4,
			Sockets:                  1,
			TheoreticalBandwidthGbps: 153.6,
			Source:                   "smbios",
		},
		Telemetry: &v1.TelemetryCapabilities{
			PerfAvailable:           false,
			PerfUnavailableReason:   "perf_event_open blocked by seccomp",
			PerfHint:                "grant CAP_PERFMON or configure NEBU_BENCHMARKS_PERF_BIN",
			NvmlAvailable:           true,
			PcieThroughputAvailable: false,
			PcieUnavailableReason:   "nvmlDeviceGetPcieThroughput returned NVML_ERROR_NOT_SUPPORTED",
		},
	}}
	d := newDoctor(t, ctx, probe)
	d.Force()
	settled(t, d)
	_, lines, err := d.Tasks.Get(probeTasks(d)[0].GetId())
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "ok   memory.subsystem") || !strings.Contains(joined, "153.6 GB/s") {
		t.Fatalf("expected ok memory.subsystem line, got:\n%s", joined)
	}
	if !strings.Contains(joined, "warn telemetry.perf") || !strings.Contains(joined, "CAP_PERFMON") {
		t.Fatalf("expected warn telemetry.perf with CAP_PERFMON hint, got:\n%s", joined)
	}
	if !strings.Contains(joined, "warn telemetry.pcie") || !strings.Contains(joined, "NVML_ERROR_NOT_SUPPORTED") {
		t.Fatalf("expected warn telemetry.pcie with NVML reason, got:\n%s", joined)
	}
}
