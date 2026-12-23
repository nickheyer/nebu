package instances

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/text"
)

type staticHostProbe struct{ res host.Result }

func (staticHostProbe) ID() string               { return "static" }
func (staticHostProbe) Description() string      { return "static host probe" }
func (staticHostProbe) Runs(string, string) bool { return true }
func (p staticHostProbe) Run(context.Context) host.Result {
	return p.res
}

type staticSlots struct{ res *Reservation }

func (s staticSlots) Reservation(context.Context, string) (*Reservation, error) {
	return s.res, nil
}
func (staticSlots) Settle(string, *v1.RunRequest) error { return nil }
func (staticSlots) Owns(string) bool                    { return false }
func (staticSlots) OnInstance(*v1.Instance)             {}

func numaHostProber(memPermitted bool) *host.Prober {
	numa := &v1.NumaTopology{
		Nodes: []*v1.NumaNode{
			{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 48 << 30},
			{Id: 1, Cpus: []uint32{4, 5, 6, 7}, PhysicalCpus: []uint32{4, 5}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 48 << 30},
		},
		AllowedNodes:          []uint32{0, 1},
		AllowedCpus:           []uint32{0, 1, 2, 3, 4, 5, 6, 7},
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: memPermitted,
	}
	if !memPermitted {
		numa.MemoryPolicyError = "EPERM (blocked by container seccomp or missing CAP_SYS_NICE)"
	}
	return host.New([]host.Probe{staticHostProbe{res: host.Result{
		Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "Test GPU 0", MemoryTotalBytes: 24 << 30, MemoryFreeBytes: 24 << 30, Facts: map[string]string{"index": "0", "pci_bus_id": "0000:01:00.0", "numa_node": "0"}},
			{Id: "GPU-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "Test GPU 1", MemoryTotalBytes: 24 << 30, MemoryFreeBytes: 24 << 30, Facts: map[string]string{"index": "1", "pci_bus_id": "0000:81:00.0", "numa_node": "1"}},
		},
		Pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 24 << 30, FreeBytes: 24 << 30},
			{Id: "GPU-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-1", TotalBytes: 24 << 30, FreeBytes: 24 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 96 << 30},
		},
		Numa: numa,
	}}}, nil, time.Minute)
}

func TestSlotAffinityAchievedAndDegradedReporting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Host = numaHostProber(true)
	m.Slots = staticSlots{res: &Reservation{
		SlotID:    "slot-1",
		Name:      "gpu1-slot",
		DeviceIDs: []string{"GPU-1"},
		RuntimeID: fake.RuntimeID,
		Affinity: &v1.Affinity{
			CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
			PhysicalCoresOnly: true,
			NumaNode:          "auto",
		},
	}}
	m.MeasureAffinity = func(int) affinity.Observed {
		return affinity.Observed{
			CPUs:         "4-5",
			MemoryPolicy: "bind:1",
			MemoryNodes: []*v1.NumaMemory{
				{Node: 1, Bytes: 8 << 30, AnonBytes: 8 << 30},
			},
		}
	}

	in, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/model", Group: "q4", RuntimeId: fake.RuntimeID, SlotId: "slot-1"})
	if err != nil {
		t.Fatal(err)
	}
	ready := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	rep := ready.GetAffinity()
	if rep == nil || !rep.GetAchieved() {
		t.Fatalf("expected achieved affinity report, got %+v", rep)
	}
	if got := affinity.FormatList(rep.GetTargetNodes()); got != "1" {
		t.Fatalf("TargetNodes = %q, want 1", got)
	}
	if got := affinity.FormatList(rep.GetTargetCpus()); got != "4-5" {
		t.Fatalf("TargetCpus = %q, want 4-5", got)
	}
	if !ConditionTrue(ready.GetConditions(), CondLocality) {
		t.Fatalf("expected CondLocality=True, conditions=%+v", ready.GetConditions())
	}
	foundNode1 := false
	for _, ms := range ready.GetMeasurements() {
		if ms.GetKey() == "host.numa.node1" && ms.GetBytes() == 8<<30 {
			foundNode1 = true
		}
	}
	if !foundNode1 {
		t.Fatalf("expected host.numa.node1 measurement, got %+v", ready.GetMeasurements())
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}

	// Verify blocked set_mempolicy fails strictly when strict=true and degrades when strict=false.
	m.Host = numaHostProber(false)
	m.Slots = staticSlots{res: &Reservation{
		SlotID:    "slot-2",
		Name:      "strict-slot",
		DeviceIDs: []string{"GPU-0"},
		RuntimeID: fake.RuntimeID,
		Affinity: &v1.Affinity{
			CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
			PhysicalCoresOnly: true,
			Strict:            true,
		},
	}}
	if _, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/model", Group: "q4", RuntimeId: fake.RuntimeID, SlotId: "slot-2"}); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "EPERM") {
		t.Fatalf("strict blocked mempolicy err = %v, want ErrParam containing EPERM", err)
	}

	m.Slots = staticSlots{res: &Reservation{
		SlotID:    "slot-3",
		Name:      "best-effort-slot",
		DeviceIDs: []string{"GPU-0"},
		RuntimeID: fake.RuntimeID,
		Affinity: &v1.Affinity{
			CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
			PhysicalCoresOnly: true,
			Strict:            false,
		},
	}}
	m.MeasureAffinity = func(int) affinity.Observed {
		return affinity.Observed{
			CPUs:         "0-1",
			MemoryPolicy: "default",
			MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 4 << 30, AnonBytes: 4 << 30}},
		}
	}
	in2, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/model", Group: "q4", RuntimeId: fake.RuntimeID, SlotId: "slot-3"})
	if err != nil {
		t.Fatal(err)
	}
	ready2 := waitState(t, m, in2.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if rep2 := ready2.GetAffinity(); rep2 == nil || rep2.GetAchieved() || !rep2.GetCpuAffinityApplied() || rep2.GetMemoryPolicyApplied() {
		t.Fatalf("expected degraded best-effort report with CPU applied and memory skipped, got %+v", rep2)
	}
	if cond := ConditionOf(ready2.GetConditions(), CondLocality); cond == nil || cond.GetReason() != ReasonLocalityDegraded {
		t.Fatalf("expected LocalityDegraded condition, got %+v", cond)
	}
	if _, err := m.Stop(ctx, in2.GetId()); err != nil {
		t.Fatal(err)
	}
}

type recordingLauncher struct {
	specs []launch.Spec
}

type stubLaunchHandle struct {
	pid  int
	done chan struct{}
	log  *launch.Log
}

func (h *stubLaunchHandle) Pid() int                                  { return h.pid }
func (h *stubLaunchHandle) Done() <-chan struct{}                     { return h.done }
func (h *stubLaunchHandle) Err() error                                { return nil }
func (h *stubLaunchHandle) Log() *launch.Log                          { return h.log }
func (h *stubLaunchHandle) Sync()                                     {}
func (h *stubLaunchHandle) Stop(context.Context, time.Duration) error { return nil }

func (l *recordingLauncher) Launch(_ context.Context, spec launch.Spec) (launch.Handle, error) {
	l.specs = append(l.specs, spec)
	if spec.OnAffinity != nil && spec.Affinity != nil {
		spec.OnAffinity(affinity.Applied{CPU: spec.Affinity.ApplyCPU, Memory: spec.Affinity.ApplyMemory})
	}
	return &stubLaunchHandle{
		pid:  4242 + len(l.specs),
		done: make(chan struct{}),
		log:  launch.NewLog(16),
	}, nil
}

func TestCoordinateAffinityLaunchThreadsAndLoadMode(t *testing.T) {
	cpuPlan := func(cpus []uint32, memPolicy v1.MemoryPolicy, applyMem bool) *affinity.Plan {
		return &affinity.Plan{
			TargetNodes:  []uint32{0},
			TargetCPUs:   cpus,
			MemoryPolicy: memPolicy,
			ApplyCPU:     len(cpus) > 0,
			ApplyMemory:  applyMem,
		}
	}

	t.Run("replaces default --threads -1 and preserves --threads-batch", func(t *testing.T) {
		plan := cpuPlan([]uint32{0, 1, 2, 3, 4, 5, 6, 7}, v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, false)
		args := []string{"--model", "m.gguf", "--threads", "-1", "--threads-batch", "64"}
		params := map[string]string{"threads": "-1", "threads_batch": "64"}

		gotArgs, gotParams, n := coordinateAffinityLaunch("llamacpp", false, plan, args, params)
		if n != 8 {
			t.Fatalf("threadsSet = %d, want 8", n)
		}
		wantArgs := []string{"--model", "m.gguf", "--threads", "8", "--threads-batch", "64"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("gotArgs = %v, want %v", gotArgs, wantArgs)
		}
		if gotParams["threads"] != "8" || gotParams["threads_batch"] != "64" {
			t.Fatalf("gotParams = %v", gotParams)
		}
		// Original slices/maps must not be mutated in place.
		if args[3] != "-1" || params["threads"] != "-1" {
			t.Fatalf("input args/params mutated: args=%v params=%v", args, params)
		}
	})

	t.Run("appends --threads when omitted", func(t *testing.T) {
		plan := cpuPlan([]uint32{0, 1, 2, 3}, v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, false)
		gotArgs, gotParams, n := coordinateAffinityLaunch("llamacpp", false, plan, []string{"--model", "m.gguf"}, nil)
		if n != 4 {
			t.Fatalf("threadsSet = %d, want 4", n)
		}
		if want := []string{"--model", "m.gguf", "--threads", "4"}; !slices.Equal(gotArgs, want) {
			t.Fatalf("gotArgs = %v, want %v", gotArgs, want)
		}
		if gotParams["threads"] != "4" {
			t.Fatalf("gotParams = %v", gotParams)
		}
	})

	t.Run("replaces --threads=-1 and -t -1", func(t *testing.T) {
		plan := cpuPlan([]uint32{0, 1, 2, 3, 4, 5}, v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, false)
		gotArgs, _, n := coordinateAffinityLaunch("llamacpp", false, plan, []string{"--threads=-1"}, nil)
		if n != 6 || !slices.Equal(gotArgs, []string{"--threads=6"}) {
			t.Fatalf("got (%v, %d), want ([--threads=6], 6)", gotArgs, n)
		}
		gotShort, _, n2 := coordinateAffinityLaunch("llamacpp", false, plan, []string{"-t", "-1"}, nil)
		if n2 != 6 || !slices.Equal(gotShort, []string{"-t", "6"}) {
			t.Fatalf("got (%v, %d), want ([-t 6], 6)", gotShort, n2)
		}
	})

	t.Run("preserves explicit positive threads across flag forms", func(t *testing.T) {
		plan := cpuPlan([]uint32{0, 1, 2, 3}, v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, false)
		cases := [][]string{
			{"--model", "m.gguf", "--threads", "32"},
			{"--model", "m.gguf", "--threads=32"},
			{"--model", "m.gguf", "-t", "16"},
			{"--model", "m.gguf", "-t=16"},
			{"--model", "m.gguf", "--threads", "-1", "--threads", "32"},
		}
		for _, tc := range cases {
			gotArgs, gotParams, n := coordinateAffinityLaunch("llamacpp", false, plan, tc, map[string]string{"threads": "32"})
			if n != 0 || gotParams != nil || !slices.Equal(gotArgs, tc) {
				t.Fatalf("explicit args %v modified: got args=%v params=%v n=%d", tc, gotArgs, gotParams, n)
			}
		}
	})

	t.Run("ignores non-llamacpp runtimes and helper roles", func(t *testing.T) {
		plan := cpuPlan([]uint32{0, 1, 2, 3}, v1.MemoryPolicy_MEMORY_POLICY_BIND, true)
		args := []string{"--model", "m"}
		gotArgs, gotParams, n := coordinateAffinityLaunch("vllm", false, plan, args, nil)
		if n != 0 || gotParams != nil || !slices.Equal(gotArgs, args) || len(plan.Warnings) != 0 {
			t.Fatalf("vllm should be untouched: args=%v params=%v n=%d warnings=%v", gotArgs, gotParams, n, plan.Warnings)
		}
		gotArgs, gotParams, n = coordinateAffinityLaunch("llamacpp", true, plan, args, nil)
		if n != 0 || gotParams != nil || !slices.Equal(gotArgs, args) || len(plan.Warnings) != 0 {
			t.Fatalf("helper role should be untouched: args=%v params=%v n=%d warnings=%v", gotArgs, gotParams, n, plan.Warnings)
		}
	})

	t.Run("warns on bind or preferred with mmap load_mode and skips none/dio/mlock/interleave", func(t *testing.T) {
		warnCases := []struct {
			name   string
			policy v1.MemoryPolicy
			args   []string
			params map[string]string
		}{
			{"bind unset", v1.MemoryPolicy_MEMORY_POLICY_BIND, []string{"--model", "m.gguf"}, nil},
			{"bind auto", v1.MemoryPolicy_MEMORY_POLICY_BIND, []string{"--load-mode", "auto"}, map[string]string{"load_mode": "auto"}},
			{"bind mmap", v1.MemoryPolicy_MEMORY_POLICY_BIND, []string{"--load-mode", "mmap"}, map[string]string{"load_mode": "mmap"}},
			{"bind mmap+mlock", v1.MemoryPolicy_MEMORY_POLICY_BIND, []string{"--mlock"}, map[string]string{"load_mode": "mmap+mlock"}},
			{"preferred unset", v1.MemoryPolicy_MEMORY_POLICY_PREFERRED, []string{"--model", "m.gguf"}, nil},
		}
		for _, tc := range warnCases {
			plan := cpuPlan(nil, tc.policy, true)
			coordinateAffinityLaunch("llamacpp", false, plan, tc.args, tc.params)
			if len(plan.Warnings) != 1 || !strings.Contains(plan.Warnings[0], "load_mode=none or dio") {
				t.Fatalf("%s: expected mmap warning, got %v", tc.name, plan.Warnings)
			}
		}

		noWarnCases := []struct {
			name     string
			policy   v1.MemoryPolicy
			applyMem bool
			args     []string
			params   map[string]string
		}{
			{"bind none param", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--no-mmap"}, map[string]string{"load_mode": "none"}},
			{"bind dio param", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--load-mode", "dio"}, map[string]string{"load_mode": "dio"}},
			{"bind mlock param", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--no-mmap", "--mlock"}, map[string]string{"load_mode": "mlock"}},
			{"bind --load-mode=dio arg", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--load-mode=dio"}, nil},
			{"bind --direct-io arg", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--direct-io"}, nil},
			{"bind --no-mmap arg", v1.MemoryPolicy_MEMORY_POLICY_BIND, true, []string{"--no-mmap"}, nil},
			{"interleave default", v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE, true, []string{"--model", "m.gguf"}, nil},
			{"bind not applied", v1.MemoryPolicy_MEMORY_POLICY_BIND, false, []string{"--model", "m.gguf"}, nil},
		}
		for _, tc := range noWarnCases {
			plan := cpuPlan(nil, tc.policy, tc.applyMem)
			coordinateAffinityLaunch("llamacpp", false, plan, tc.args, tc.params)
			if len(plan.Warnings) != 0 {
				t.Fatalf("%s: unexpected warnings %v", tc.name, plan.Warnings)
			}
		}
	})
}

func TestStartRanksCoordinatesLlamaCppThreadsAndMmapWarning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	topo := &v1.NumaTopology{
		Nodes: []*v1.NumaNode{
			{
				Id:           0,
				Cpus:         []uint32{0, 1, 2, 3, 4, 5, 6, 7},
				PhysicalCpus: []uint32{0, 1, 2, 3},
				CacheDomains: []*v1.CacheDomain{
					{Id: 0, SizeBytes: 32 << 20, Cpus: []uint32{0, 1, 4, 5}, PhysicalCpus: []uint32{0, 1}},
					{Id: 1, SizeBytes: 32 << 20, Cpus: []uint32{2, 3, 6, 7}, PhysicalCpus: []uint32{2, 3}},
				},
			},
		},
		AllowedNodes:          []uint32{0},
		AllowedCpus:           []uint32{0, 1, 2, 3, 4, 5, 6, 7},
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: true,
	}
	profile := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Facts: map[string]string{"numa_node": "0"}},
		},
		Numa: topo,
	}

	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := events.New()
	tm := tasks.New(ctx, logger, database, bus)
	recLauncher := &recordingLauncher{}
	m := &Manager{
		Dir:      t.TempDir(),
		DB:       database,
		Events:   bus,
		Log:      logger,
		Launcher: recLauncher,
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-1",
				MemoryPolicy: "bind:0",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 4 << 30, AnonBytes: 4 << 30}},
			}
		},
	}

	in := &instance{
		mgr: m,
		rec: &v1.Instance{
			Id:        "inst-llama",
			RuntimeId: "llamacpp",
			State:     v1.InstanceState_INSTANCE_STATE_STARTING,
			Command:   []string{"llama-server", "--model", "m.gguf", "--threads", "-1"},
			Params:    map[string]string{"threads": "-1"},
		},
		exited: make(chan struct{}),
	}
	prep := &prepared{
		profile: profile,
		planned: profile,
		res: &Reservation{
			DeviceIDs: []string{"GPU-0"},
			Affinity: &v1.Affinity{
				CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
				MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
				PhysicalCoresOnly: true,
				CacheDomains:      "0",
			},
		},
	}
	cmds := []*runtimes.Command{
		{
			Command: "llama-server",
			Args:    []string{"--model", "m.gguf", "--threads", "-1"},
			Params:  map[string]string{"threads": "-1"},
		},
	}

	var report *v1.AffinityReport
	task := tm.Start("launch", "inst-llama", nil, func(ctx context.Context, h *tasks.Handle) error {
		if _, err := m.startRanks(ctx, h, in, prep, cmds, t.TempDir()); err != nil {
			return err
		}
		report, _, _ = m.evaluateAffinity(h, in)
		return nil
	})
	doneTask, err := tm.Wait(ctx, task.GetId())
	if err != nil {
		t.Fatal(err)
	}
	_, taskLogs, err := tm.Get(task.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if doneTask.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("task failed: %s (logs: %v)", doneTask.GetError(), taskLogs)
	}

	if len(recLauncher.specs) != 1 {
		t.Fatalf("launched %d specs, want 1", len(recLauncher.specs))
	}
	if want := []string{"--model", "m.gguf", "--threads", "2"}; !slices.Equal(recLauncher.specs[0].Args, want) {
		t.Fatalf("launched args = %v, want %v", recLauncher.specs[0].Args, want)
	}
	snap := in.snapshot()
	if snap.GetParams()["threads"] != "2" {
		t.Fatalf("instance params threads = %q, want 2", snap.GetParams()["threads"])
	}
	if wantCmd := []string{"llama-server", "--model", "m.gguf", "--threads", "2"}; !slices.Equal(snap.GetCommand(), wantCmd) {
		t.Fatalf("instance command = %v, want %v", snap.GetCommand(), wantCmd)
	}

	logs := strings.Join(taskLogs, "\n")
	if !strings.Contains(logs, "affinity set unset threads to 2 matching pinned CPUs") {
		t.Fatalf("expected threads adjustment log, got:\n%s", logs)
	}
	if !strings.Contains(logs, "load_mode=none or dio") {
		t.Fatalf("expected mmap warning in task logs, got:\n%s", logs)
	}
	if report == nil || !report.GetAchieved() {
		t.Fatalf("expected achieved report, got %+v", report)
	}
	if got := affinity.FormatList(report.GetTargetCacheDomains()); got != "0" {
		t.Fatalf("report TargetCacheDomains = %q, want 0", got)
	}
	if !strings.Contains(strings.Join(report.GetWarnings(), "\n"), "load_mode=none or dio") {
		t.Fatalf("expected mmap warning in AffinityReport.Warnings, got %v", report.GetWarnings())
	}

	// Explicit positive threads + load_mode=dio leaves threads untouched and emits no mmap warning.
	in2 := &instance{
		mgr: m,
		rec: &v1.Instance{
			Id:        "inst-llama-explicit",
			RuntimeId: "llamacpp",
			State:     v1.InstanceState_INSTANCE_STATE_STARTING,
			Command:   []string{"llama-server", "--model", "m.gguf", "--threads", "32", "--load-mode", "dio"},
			Params:    map[string]string{"threads": "32", "load_mode": "dio"},
		},
		exited: make(chan struct{}),
	}
	cmds2 := []*runtimes.Command{
		{
			Command: "llama-server",
			Args:    []string{"--model", "m.gguf", "--threads", "32", "--load-mode", "dio"},
			Params:  map[string]string{"threads": "32", "load_mode": "dio"},
		},
	}
	var report2 *v1.AffinityReport
	task2 := tm.Start("launch", "inst-llama-explicit", nil, func(ctx context.Context, h *tasks.Handle) error {
		if _, err := m.startRanks(ctx, h, in2, prep, cmds2, t.TempDir()); err != nil {
			return err
		}
		report2, _, _ = m.evaluateAffinity(h, in2)
		return nil
	})
	doneTask2, err := tm.Wait(ctx, task2.GetId())
	if err != nil {
		t.Fatal(err)
	}
	_, taskLogs2, err := tm.Get(task2.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if doneTask2.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("task2 failed: %s (logs: %v)", doneTask2.GetError(), taskLogs2)
	}
	if want := []string{"--model", "m.gguf", "--threads", "32", "--load-mode", "dio"}; !slices.Equal(recLauncher.specs[1].Args, want) {
		t.Fatalf("explicit launched args = %v, want %v", recLauncher.specs[1].Args, want)
	}
	if len(report2.GetWarnings()) != 0 {
		t.Fatalf("expected no warnings with load_mode=dio, got %v", report2.GetWarnings())
	}
}

func TestAggregateAffinityReportsMergesCacheDomains(t *testing.T) {
	r0 := &v1.AffinityReport{
		Requested:           &v1.Affinity{CacheDomains: "0,1"},
		TargetNodes:         []uint32{0},
		TargetCpus:          []uint32{0, 1},
		TargetCacheDomains:  []uint32{1, 0},
		CpuAffinityApplied:  true,
		MemoryPolicyApplied: true,
		Achieved:            true,
	}
	r1 := &v1.AffinityReport{
		Requested:           &v1.Affinity{CacheDomains: "0,1"},
		TargetNodes:         []uint32{1},
		TargetCpus:          []uint32{8, 9},
		TargetCacheDomains:  []uint32{0, 2},
		CpuAffinityApplied:  true,
		MemoryPolicyApplied: true,
		Achieved:            true,
	}
	agg := aggregateAffinityReports([]*v1.AffinityReport{r0, r1})
	if got := affinity.FormatList(agg.GetTargetCacheDomains()); got != "0-2" {
		t.Fatalf("TargetCacheDomains = %q, want 0-2", got)
	}
	if got := affinity.FormatList(agg.GetTargetNodes()); got != "0-1" {
		t.Fatalf("TargetNodes = %q, want 0-1", got)
	}
}

func TestAutoNumaForPinnedMoELaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	profile := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"numa_node": "0"}},
			{Id: "GPU-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"numa_node": "1"}},
		},
		Numa: &v1.NumaTopology{
			Nodes: []*v1.NumaNode{
				{Id: 0, Cpus: []uint32{0, 1}, PhysicalCpus: []uint32{0, 1}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 48 << 30},
				{Id: 1, Cpus: []uint32{2, 3}, PhysicalCpus: []uint32{2, 3}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 48 << 30},
			},
			AllowedNodes:          []uint32{0, 1},
			AllowedCpus:           []uint32{0, 1, 2, 3},
			CpuAffinityPermitted:  true,
			MemoryPolicyPermitted: true,
		},
	}

	database, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bus := events.New()
	tm := tasks.New(ctx, logger, database, bus)
	recLauncher := &recordingLauncher{}
	m := &Manager{
		Dir:      t.TempDir(),
		DB:       database,
		Events:   bus,
		Log:      logger,
		Launcher: recLauncher,
	}

	run := func(name, runtimeID string, prep *prepared) (launch.Spec, string) {
		t.Helper()
		before := len(recLauncher.specs)
		in := &instance{
			mgr: m,
			rec: &v1.Instance{
				Id:        name,
				RuntimeId: runtimeID,
				State:     v1.InstanceState_INSTANCE_STATE_STARTING,
				Command:   []string{"llama-server", "--model", "m.gguf"},
			},
			exited: make(chan struct{}),
		}
		cmds := []*runtimes.Command{{Command: "llama-server", Args: []string{"--model", "m.gguf"}, Params: map[string]string{}}}
		task := tm.Start("launch", name, nil, func(ctx context.Context, h *tasks.Handle) error {
			_, err := m.startRanks(ctx, h, in, prep, cmds, t.TempDir())
			return err
		})
		done, err := tm.Wait(ctx, task.GetId())
		if err != nil {
			t.Fatal(err)
		}
		_, logs, err := tm.Get(task.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
			t.Fatalf("%s failed: %s", name, done.GetError())
		}
		if len(recLauncher.specs) != before+1 {
			t.Fatalf("%s launched %d specs, want %d", name, len(recLauncher.specs)-before, 1)
		}
		return recLauncher.specs[before], strings.Join(logs, "\n")
	}

	// Auto-NUMA activates for llamacpp pinned MoE launch (-cmoe -lm none) when no explicit affinity is set.
	constrainedGPU1 := Constrain(profile, []string{"GPU-1"}, 0, v1.Placement_PLACEMENT_UNSPECIFIED, nil)
	specAuto, logsAuto := run("inst-auto", "llamacpp", &prepared{
		profile: profile,
		planned: constrainedGPU1,
		params:  estimate.Params{"load_mode": "none", "cpu_moe": true},
		res:     &Reservation{DeviceIDs: []string{"GPU-1"}},
	})
	if specAuto.Affinity == nil {
		t.Fatalf("expected auto-numa affinity plan, got nil (logs: %s)", logsAuto)
	}
	if specAuto.Affinity.Strict {
		t.Fatal("auto-numa affinity must be non-strict")
	}
	if specAuto.Affinity.MemoryPolicy != v1.MemoryPolicy_MEMORY_POLICY_BIND || affinity.FormatList(specAuto.Affinity.TargetNodes) != "1" {
		t.Fatalf("unexpected auto-numa plan: mem=%v nodes=%v", specAuto.Affinity.MemoryPolicy, specAuto.Affinity.TargetNodes)
	}
	if !strings.Contains(logsAuto, "auto-numa:") {
		t.Fatalf("expected auto-numa log line, got:\n%s", logsAuto)
	}

	// Explicit user affinity is never overridden.
	specExplicit, logsExplicit := run("inst-explicit", "llamacpp", &prepared{
		profile: profile,
		planned: profile,
		params:  estimate.Params{"load_mode": "none", "cpu_moe": true},
		res: &Reservation{
			DeviceIDs: []string{"GPU-1"},
			Affinity: &v1.Affinity{
				CpuPolicy:    v1.CpuPolicy_CPU_POLICY_ALL,
				MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE,
				NumaNode:     "0,1",
			},
		},
	})
	if specExplicit.Affinity == nil || specExplicit.Affinity.MemoryPolicy != v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE || affinity.FormatList(specExplicit.Affinity.TargetNodes) != "0-1" {
		t.Fatalf("explicit affinity overridden: %+v", specExplicit.Affinity)
	}
	if strings.Contains(logsExplicit, "auto-numa:") {
		t.Fatalf("explicit affinity should not log auto-numa:\n%s", logsExplicit)
	}

	// Unpinned mmap launch does not trigger auto-NUMA.
	specMmap, logsMmap := run("inst-mmap", "llamacpp", &prepared{
		profile: profile,
		planned: profile,
		params:  estimate.Params{"load_mode": "mmap", "cpu_moe": true},
		res:     &Reservation{DeviceIDs: []string{"GPU-1"}},
	})
	if specMmap.Affinity != nil || strings.Contains(logsMmap, "auto-numa:") {
		t.Fatalf("mmap launch should not trigger auto-numa: affinity=%+v logs=%s", specMmap.Affinity, logsMmap)
	}

	// Non-llamacpp runtime does not trigger llamacpp auto-NUMA.
	specOther, logsOther := run("inst-other", "vllm", &prepared{
		profile: profile,
		planned: profile,
		params:  estimate.Params{"load_mode": "none", "cpu_moe": true},
		res:     &Reservation{DeviceIDs: []string{"GPU-1"}},
	})
	if specOther.Affinity != nil || strings.Contains(logsOther, "auto-numa:") {
		t.Fatalf("non-llamacpp launch should not trigger auto-numa: affinity=%+v logs=%s", specOther.Affinity, logsOther)
	}
}

func TestPromoteNumaLoadMode(t *testing.T) {
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	devPool := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)

	dualTopo := &v1.NumaTopology{
		Nodes: []*v1.NumaNode{
			{Id: 0, Cpus: []uint32{0, 1}, PhysicalCpus: []uint32{0, 1}, MemoryTotalBytes: 512 << 30, MemoryAvailableBytes: 450 << 30},
			{Id: 1, Cpus: []uint32{2, 3}, PhysicalCpus: []uint32{2, 3}, MemoryTotalBytes: 512 << 30, MemoryAvailableBytes: 450 << 30},
		},
		AllowedNodes:          []uint32{0, 1},
		AllowedCpus:           []uint32{0, 1, 2, 3},
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: true,
	}
	hostWeightsPlan := &v1.MemoryPlan{
		PlacementTier: "pinned-ram-cache",
		Placements: []*v1.GroupPlacement{
			{PoolId: hostPool, Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Bytes: 160 << 30},
			{PoolId: devPool, Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Bytes: 60 << 30},
		},
		Pools: []*v1.PoolUsage{
			{PoolId: hostPool, Kind: v1.PoolKind_POOL_KIND_HOST, UsedBytes: 165 << 30},
		},
	}
	bindNode0 := &affinity.Plan{
		TargetNodes:  []uint32{0},
		TargetCPUs:   []uint32{0, 1},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  true,
	}
	modernInstall := &v1.Install{Facts: map[string]string{"load_mode": "--load-mode"}}
	legacyInstall := &v1.Install{Facts: map[string]string{"no_mmap": "--no-mmap"}}

	t.Run("promotes unset load_mode to --load-mode none on modern build", func(t *testing.T) {
		args := []string{"--model", "m.gguf"}
		params := map[string]string{"n_cpu_moe": "39"}
		gotArgs, gotParams, detail, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, hostWeightsPlan, modernInstall, args, params)
		if !ok {
			t.Fatalf("expected promotion")
		}
		if want := []string{"--model", "m.gguf", "--load-mode", "none"}; !slices.Equal(gotArgs, want) {
			t.Fatalf("gotArgs = %v, want %v", gotArgs, want)
		}
		if gotParams["load_mode"] != "none" || gotParams["n_cpu_moe"] != "39" {
			t.Fatalf("gotParams = %v", gotParams)
		}
		if !strings.Contains(detail, "promoted automatic load_mode to none") {
			t.Fatalf("unexpected detail: %q", detail)
		}
		if params["load_mode"] != "" {
			t.Fatalf("input params mutated: %v", params)
		}
	})

	t.Run("replaces explicit --load-mode auto in place", func(t *testing.T) {
		args := []string{"--model", "m.gguf", "--load-mode", "auto"}
		params := map[string]string{"load_mode": "auto"}
		gotArgs, gotParams, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, hostWeightsPlan, modernInstall, args, params)
		if !ok {
			t.Fatalf("expected promotion")
		}
		if want := []string{"--model", "m.gguf", "--load-mode", "none"}; !slices.Equal(gotArgs, want) {
			t.Fatalf("gotArgs = %v, want %v", gotArgs, want)
		}
		if gotParams["load_mode"] != "none" {
			t.Fatalf("gotParams = %v", gotParams)
		}
	})

	t.Run("uses --no-mmap on legacy install", func(t *testing.T) {
		gotArgs, gotParams, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, hostWeightsPlan, legacyInstall, []string{"--model", "m.gguf"}, nil)
		if !ok {
			t.Fatalf("expected promotion on legacy build")
		}
		if want := []string{"--model", "m.gguf", "--no-mmap"}; !slices.Equal(gotArgs, want) || gotParams["load_mode"] != "none" {
			t.Fatalf("got args=%v params=%v", gotArgs, gotParams)
		}
	})

	t.Run("respects explicit mmap, single-NUMA, VRAM-only, tight-RAM, and interleave", func(t *testing.T) {
		// Explicit mmap param.
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, hostWeightsPlan, modernInstall, []string{"--load-mode", "mmap"}, map[string]string{"load_mode": "mmap"}); ok {
			t.Fatal("explicit load_mode=mmap must not be promoted")
		}
		// Explicit --mmap CLI arg.
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, hostWeightsPlan, modernInstall, []string{"--model", "m.gguf", "--mmap"}, nil); ok {
			t.Fatal("explicit --mmap arg must not be promoted")
		}
		// Single-NUMA host.
		singleTopo := &v1.NumaTopology{Nodes: []*v1.NumaNode{dualTopo.Nodes[0]}}
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, singleTopo, hostWeightsPlan, modernInstall, []string{"--model", "m.gguf"}, nil); ok {
			t.Fatal("single-NUMA host must not promote load_mode")
		}
		// All weights in VRAM (no host weights).
		vramOnly := &v1.MemoryPlan{
			Placements: []*v1.GroupPlacement{{PoolId: devPool, Bytes: 40 << 30}},
		}
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, vramOnly, modernInstall, []string{"--model", "m.gguf"}, nil); ok {
			t.Fatal("VRAM-only model must not promote load_mode")
		}
		// Tight RAM on target NUMA node (165 GiB needed, 166 GiB available < 4 GiB headroom).
		tightTopo := &v1.NumaTopology{
			Nodes: []*v1.NumaNode{
				{Id: 0, MemoryAvailableBytes: 166 << 30},
				{Id: 1, MemoryAvailableBytes: 512 << 30},
			},
		}
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, tightTopo, hostWeightsPlan, modernInstall, []string{"--model", "m.gguf"}, nil); ok {
			t.Fatal("tight local NUMA RAM must not promote load_mode")
		}
		// nvme-stream placement tier.
		nvmePlan := &v1.MemoryPlan{
			PlacementTier: "nvme-stream",
			Placements:    hostWeightsPlan.Placements,
			Pools:         hostWeightsPlan.Pools,
		}
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, bindNode0, dualTopo, nvmePlan, modernInstall, []string{"--model", "m.gguf"}, nil); ok {
			t.Fatal("nvme-stream tier must not promote load_mode")
		}
		// Interleave policy.
		interleavePlan := &affinity.Plan{TargetNodes: []uint32{0, 1}, MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE, ApplyMemory: true}
		if _, _, _, ok := promoteNumaLoadMode("llamacpp", false, interleavePlan, dualTopo, hostWeightsPlan, modernInstall, []string{"--model", "m.gguf"}, nil); ok {
			t.Fatal("interleave policy must not promote load_mode")
		}
	})

	t.Run("startRanks promotes load_mode, coordinates threads, and suppresses mmap warning", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		profile := &v1.HostProfile{
			Devices: []*v1.Device{
				{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"numa_node": "0"}},
			},
			Numa: dualTopo,
		}
		database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { database.Close() })
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		bus := events.New()
		tm := tasks.New(ctx, logger, database, bus)
		recLauncher := &recordingLauncher{}
		m := &Manager{
			Dir:      t.TempDir(),
			DB:       database,
			Events:   bus,
			Log:      logger,
			Launcher: recLauncher,
			MeasureAffinity: func(int) affinity.Observed {
				return affinity.Observed{
					CPUs:         "0-1",
					MemoryPolicy: "bind:0",
					MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 165 << 30, AnonBytes: 165 << 30}},
				}
			},
		}
		in := &instance{
			mgr: m,
			rec: &v1.Instance{
				Id:        "inst-numa-promote",
				RuntimeId: "llamacpp",
				State:     v1.InstanceState_INSTANCE_STATE_STARTING,
				Command:   []string{"llama-server", "--model", "m.gguf", "--threads", "-1"},
				Params:    map[string]string{"threads": "-1"},
			},
			exited: make(chan struct{}),
		}
		prep := &prepared{
			profile: profile,
			planned: profile,
			plan:    hostWeightsPlan,
			install: modernInstall,
			res: &Reservation{
				DeviceIDs: []string{"GPU-0"},
				Affinity: &v1.Affinity{
					CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
					MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
					PhysicalCoresOnly: true,
					NumaNode:          "auto",
				},
			},
		}
		cmds := []*runtimes.Command{{
			Command: "llama-server",
			Args:    []string{"--model", "m.gguf", "--threads", "-1"},
			Params:  map[string]string{"threads": "-1"},
		}}
		var report *v1.AffinityReport
		task := tm.Start("launch", "inst-numa-promote", nil, func(ctx context.Context, h *tasks.Handle) error {
			if _, err := m.startRanks(ctx, h, in, prep, cmds, t.TempDir()); err != nil {
				return err
			}
			report, _, _ = m.evaluateAffinity(h, in)
			return nil
		})
		done, err := tm.Wait(ctx, task.GetId())
		if err != nil {
			t.Fatal(err)
		}
		_, taskLogs, err := tm.Get(task.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
			t.Fatalf("task failed: %s (logs: %v)", done.GetError(), taskLogs)
		}
		wantArgs := []string{"--model", "m.gguf", "--threads", "2", "--load-mode", "none"}
		if !slices.Equal(recLauncher.specs[0].Args, wantArgs) {
			t.Fatalf("launched args = %v, want %v", recLauncher.specs[0].Args, wantArgs)
		}
		snap := in.snapshot()
		if snap.GetParams()["load_mode"] != "none" || snap.GetParams()["threads"] != "2" {
			t.Fatalf("instance params = %v", snap.GetParams())
		}
		if wantCmd := append([]string{"llama-server"}, wantArgs...); !slices.Equal(snap.GetCommand(), wantCmd) {
			t.Fatalf("instance command = %v, want %v", snap.GetCommand(), wantCmd)
		}
		if report == nil || !report.GetAchieved() || len(report.GetWarnings()) != 0 {
			t.Fatalf("expected clean achieved report with no mmap warning, got %+v", report)
		}
		logs := strings.Join(taskLogs, "\n")
		if !strings.Contains(logs, "promoted automatic load_mode to none") {
			t.Fatalf("expected promotion log, got:\n%s", logs)
		}
	})
}
