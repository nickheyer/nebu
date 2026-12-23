package instances

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/tasks"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// The argument after a flag in a fake process command line
func flagValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// A one port launch binds port 0 and the manager reads the port back from the process, while a two port launch keeps a reservation
func TestEphemeralPortReadBack(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	ready := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	proc := n.launcher.Proc("solo")
	if got := flagValue(proc.Args, "--port"); got != "0" {
		t.Fatalf("a one port launch asks the kernel for its port, got --port %s", got)
	}
	if port := portOf(t, ready.GetEndpoint()); port == 0 || port != proc.Port() {
		t.Fatalf("endpoint %s, the process listens on %d", ready.GetEndpoint(), proc.Port())
	}
	if eps := n.registrar.Endpoints(ownerOf(in.GetId())); len(eps) != 1 || eps[0].Address.Port != proc.Port() {
		t.Fatalf("published %+v for port %d", eps, proc.Port())
	}
	if inv := ready.GetInventory(); inv.GetAccelerator() != "cpu" || strings.Join(inv.GetModalities(), ",") != "text" || inv.GetThroughputClass() != "host" {
		t.Fatalf("inventory %+v", inv)
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	grpc, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/model", Group: "q4", RuntimeId: fake.RuntimeID, Name: "pair", Params: map[string]string{fake.ParamGRPC: "true"}})
	if err != nil {
		t.Fatal(err)
	}
	ready = waitState(t, m, grpc.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	pair := n.launcher.Proc("pair")
	if got := flagValue(pair.Args, "--port"); got == "0" || got == "" {
		t.Fatalf("a two port launch runs on a reservation, got --port %q", got)
	}
	if port := portOf(t, ready.GetEndpoint()); port != pair.Port() {
		t.Fatalf("endpoint %s, the process listens on %d", ready.GetEndpoint(), pair.Port())
	}
	if _, err := m.Stop(ctx, grpc.GetId()); err != nil {
		t.Fatal(err)
	}
}

// A runtime whose sleep call fails is unloaded by stopping, the failure recorded, and a wake launches it again
func TestSleepFailureUnloadsByStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	run := soloRun(map[string]string{fake.ParamSleep: "true", fake.ParamFailSleep: "true"})
	run.IdleUnloadSeconds = 1
	in, _, err := m.Run(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	owner := ownerOf(in.GetId())
	idle := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_IDLE)
	proc := n.launcher.Proc("solo")
	if proc.Sleeps.Load() != 1 || proc.Asleep() {
		t.Fatalf("sleeps %d asleep %v", proc.Sleeps.Load(), proc.Asleep())
	}
	waitFor(t, "the process stopped", func() bool { return len(n.launcher.StopOrder()) == 1 })
	if len(n.registrar.Endpoints(owner)) != 0 || !strings.Contains(idle.GetError(), "sleep failed, unloaded by stopping") {
		t.Fatalf("endpoints %v error %q", n.registrar.Endpoints(owner), idle.GetError())
	}
	if c := ConditionOf(idle.GetConditions(), CondReady); c.GetStatus() != v1.ConditionStatus_CONDITION_STATUS_FALSE || c.GetReason() != ReasonIdle || !strings.Contains(c.GetMessage(), "refused to sleep") {
		t.Fatalf("ready condition %v", c)
	}
	if err := m.Wake(ctx, pools.OwnerRef{Kind: pools.OwnerInstance, ID: in.GetId()}); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if got := n.launcher.Launches("solo"); got != 2 || len(n.registrar.Endpoints(owner)) != 1 {
		t.Fatalf("the wake launched again: %d launches, endpoints %v", got, n.registrar.Endpoints(owner))
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
}

// Scraped running or queued requests keep an instance loaded through its idle window as the dispatch counter does
func TestIdleWindowCountsScrapedLoad(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	run := soloRun(nil)
	run.IdleUnloadSeconds = 1
	in, _, err := m.Run(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	for _, load := range [][2]int{{1, 0}, {0, 2}} {
		n.traffic.SetLoad(in.GetId(), load[0], load[1])
		time.Sleep(2 * time.Second)
		if got := current(t, m, in.GetId()).GetState(); got != v1.InstanceState_INSTANCE_STATE_READY {
			t.Fatalf("an instance scraped at running %d queued %d went %s", load[0], load[1], got)
		}
	}
	n.traffic.SetLoad(in.GetId(), 0, 0)
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_IDLE)
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	m.Load = nil
	if _, _, err := m.Run(ctx, run); err == nil || !strings.Contains(err.Error(), "scraped load") {
		t.Fatalf("idle unload without a scrape reader is refused: %v", err)
	}
}

// The run tasks of an instance other than the one given
func otherRuns(m *Manager, id, task string) []string {
	var out []string
	for _, t := range m.Tasks.List(false) {
		if t.GetLabels()["instance"] == id && t.GetId() != task {
			out = append(out, t.GetTitle())
		}
	}
	return out
}

// Cancelling an instance's launch task stops it as a stop request does, its intent cleared and no launch tried again
func TestCancelledLaunchTaskStopsTheInstance(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, task, err := m.Run(ctx, soloRun(map[string]string{fake.ParamHang: "true"}))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the process launched", func() bool { return n.launcher.Launches("solo") == 1 })
	if _, err := m.Tasks.Cancel(task.GetId()); err != nil {
		t.Fatal(err)
	}
	stopped := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_STOPPED)
	if stopped.GetDesiredRunning() {
		t.Fatal("a cancelled launch keeps the instance wanted")
	}
	if final, err := m.Tasks.Wait(ctx, task.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_CANCELED {
		t.Fatalf("the launch task ended %v %v", final.GetState(), err)
	}
	// Several restart delays pass and nothing launches again
	time.Sleep(300 * time.Millisecond)
	if got := n.launcher.Launches("solo"); got != 1 {
		t.Fatalf("%d launches after the cancel, want the one cancelled", got)
	}
	if rec := current(t, m, in.GetId()); rec.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED || rec.GetDesiredRunning() {
		t.Fatalf("state %s desired %v", rec.GetState(), rec.GetDesiredRunning())
	}
	if others := otherRuns(m, in.GetId(), task.GetId()); len(others) != 0 {
		t.Fatalf("tasks started after the cancel %v", others)
	}
	if _, ok := n.registrar.Named("solo"); ok {
		t.Fatal("a stopped instance keeps no route")
	}
}

// A daemon closing during a launch, or its task manager shutting down, keeps the instance wanted for the next daemon
func TestShutdownDuringLaunchKeepsIntent(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, _, err := m.Run(ctx, soloRun(map[string]string{fake.ParamHang: "true"}))
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the process launched", func() bool { return n.launcher.Launches("solo") == 1 })
	m.Close()
	if rec := current(t, m, in.GetId()); rec.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED || !rec.GetDesiredRunning() {
		t.Fatalf("closed during a launch: state %s desired %v", rec.GetState(), rec.GetDesiredRunning())
	}

	// The task manager's own context ending cancels the task without it counting as a person's cancel
	other := n.manager(t, ctx, nil)
	base, closeTasks := context.WithCancel(ctx)
	other.Tasks = tasks.New(base, other.Log, n.db, other.Events)
	again, task, err := other.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/model", Group: "q4", RuntimeId: fake.RuntimeID, Name: "held", Params: map[string]string{fake.ParamHang: "true"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the second process launched", func() bool { return n.launcher.Launches("held") == 1 })
	closeTasks()
	if final, err := other.Tasks.Wait(ctx, task.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_CANCELED {
		t.Fatalf("the launch task ended %v %v", final.GetState(), err)
	}
	if !current(t, other, again.GetId()).GetDesiredRunning() {
		t.Fatal("the task manager shutting down cleared the instance's intent")
	}
	other.Close()
	if rec := current(t, other, again.GetId()); !Terminal(rec.GetState()) || !rec.GetDesiredRunning() {
		t.Fatalf("closed after its task manager: state %s desired %v", rec.GetState(), rec.GetDesiredRunning())
	}
}

// An attempt started after a stop was asked for ends before its launch begins, the stop having found no attempt to cancel
func TestAttemptAfterStopEndsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in := m.newInstance(&v1.Instance{Id: db.NewID(), Name: "late", State: v1.InstanceState_INSTANCE_STATE_STARTING}, fake.Runtime{})
	ran := make(chan struct{}, 1)
	a := in.startAttempt("run late", func(ctx context.Context, h *tasks.Handle) error {
		ran <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	select {
	case <-a.finished:
	case <-time.After(5 * time.Second):
		t.Fatal("an attempt after a stop kept running")
	}
	if len(ran) != 0 || !errors.Is(a.err, errStopped) {
		t.Fatalf("the launch ran %v, error %v", len(ran) != 0, a.err)
	}
}

// A stopped record and a failed one a previous daemon left start again in place under their ids, a live one, a slot's or a seat's refused
func TestStartRelaunchesInPlace(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if _, _, err := m.Start(ctx, in.GetId()); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "already") {
		t.Fatalf("starting a live instance: %v", err)
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	// Two starts at once start one run
	var wg sync.WaitGroup
	results := make([]error, 2)
	starts := make([]*v1.Task, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, starts[i], results[i] = m.Start(ctx, in.GetId())
		}()
	}
	wg.Wait()
	var task *v1.Task
	for i, err := range results {
		switch {
		case err == nil && task == nil:
			task = starts[i]
		case err == nil:
			t.Fatal("two starts at once both started a run")
		case !errors.Is(err, runtimes.ErrParam):
			t.Fatalf("the second start: %v", err)
		}
	}
	if task == nil || task.GetTitle() != "start solo" {
		t.Fatalf("the start answered task %v, errors %v", task, results)
	}
	ready := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if ready.GetId() != in.GetId() || !ready.GetDesiredRunning() || ready.GetError() != "" || n.launcher.Launches("solo") != 2 {
		t.Fatalf("started again as %s desired %v error %q after %d launches", ready.GetId(), ready.GetDesiredRunning(), ready.GetError(), n.launcher.Launches("solo"))
	}
	if _, ok := n.registrar.Named("solo"); !ok {
		t.Fatal("the start names its route again")
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}

	// Another live instance holding the name refuses the start
	taken, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, taken.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if _, _, err := m.Start(ctx, in.GetId()); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("starting under a name another instance holds: %v", err)
	}
	if _, err := m.Stop(ctx, taken.GetId()); err != nil {
		t.Fatal(err)
	}

	// A slot's occupant and a seat start with their slot and formation
	for _, rec := range []*v1.Instance{
		{Id: db.NewID(), Name: "slotted", SlotId: "s1", State: v1.InstanceState_INSTANCE_STATE_STOPPED, Request: soloRun(nil)},
		{Id: db.NewID(), Name: "seated", Seat: &v1.SeatSpec{FormationId: "f1", Name: "chain"}, State: v1.InstanceState_INSTANCE_STATE_FAILED, Request: soloRun(nil)},
	} {
		m.mu.Lock()
		m.list = append(m.list, m.newInstance(rec, fake.Runtime{}))
		m.mu.Unlock()
		want := "run the formation"
		if rec.GetSlotId() != "" {
			want = "start the slot"
		}
		if _, _, err := m.Start(ctx, rec.GetId()); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), want) {
			t.Fatalf("starting %s: %v", rec.GetName(), err)
		}
	}

	// A record that failed under a previous daemon starts again with its error and what triage read of it cleared
	failed := current(t, m, in.GetId())
	failed.State, failed.Error = v1.InstanceState_INSTANCE_STATE_FAILED, "boom"
	failed.Triage = []*v1.TriageHit{{Id: "boom", Summary: "the last run went boom", Line: "boom"}}
	if err := n.db.PutInstance(ctx, failed); err != nil {
		t.Fatal(err)
	}
	second := n.manager(t, ctx, nil)
	if err := second.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if rec := current(t, second, in.GetId()); rec.GetState() != v1.InstanceState_INSTANCE_STATE_FAILED || rec.GetDesiredRunning() {
		t.Fatalf("recovered %s desired %v", rec.GetState(), rec.GetDesiredRunning())
	}
	started, _, err := second.Start(ctx, in.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if started.GetId() != in.GetId() || started.GetError() != "" || len(started.GetTriage()) != 0 || started.GetState() != v1.InstanceState_INSTANCE_STATE_STARTING {
		t.Fatalf("started %v", started)
	}
	again := waitState(t, second, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if again.GetId() != in.GetId() || n.launcher.Launches("solo") != 4 {
		t.Fatalf("started the failed record as %s after %d launches", again.GetId(), n.launcher.Launches("solo"))
	}
	if _, err := second.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
}
