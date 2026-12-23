package slots

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/pools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Fails unless the slot is stopped, keeps the group as its request, wants nothing running, and names no route
func (n *slotNode) wantStopped(t *testing.T, s *v1.Slot, group string) {
	t.Helper()
	got := n.slot(t, s.GetId())
	if got.GetState() != v1.SlotState_SLOT_STATE_STOPPED || got.GetRequest().GetGroup() != group || got.GetDesiredRunning() || got.GetInstanceId() != "" {
		t.Fatalf("slot state %s request %v desired %v instance %q", got.GetState(), got.GetRequest(), got.GetDesiredRunning(), got.GetInstanceId())
	}
	if instances.ConditionTrue(got.GetConditions(), CondOccupied) || instances.ConditionOf(got.GetConditions(), CondReady).GetReason() != "Stopped" {
		t.Fatalf("stopped slot conditions %v", got.GetConditions())
	}
	n.wantRoutes(t, s, "")
}

// A stop of the occupant leaves the slot stopped with its request, a start launches it again, the slot's own stop does the same, and an evict empties it
func TestSlotStopKeepsRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSlotNode(t, ctx)
	s := n.filled(t, ctx)
	first := n.occupant(t, s.GetId())
	if _, err := n.instances.Stop(ctx, first.GetId()); err != nil {
		t.Fatal(err)
	}
	n.wantStopped(t, s, "q4")
	if err := n.slots.Wake(ctx, pools.OwnerRef{Kind: pools.OwnerSlot, ID: s.GetId()}); !errors.Is(err, ErrSlot) {
		t.Fatalf("a wake starts a stopped slot: %v", err)
	}

	// A start from stopped launches the saved request and wants it running again
	next, in, task, err := n.slots.Relaunch(ctx, s.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if in.GetId() == first.GetId() || !next.GetDesiredRunning() || next.GetRequest().GetGroup() != "q4" {
		t.Fatalf("started slot %v occupant %s", next, in.GetId())
	}
	if err := n.instances.Tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the started slot to serve", func() bool { return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_READY })
	n.wantRoutes(t, s, instances.ServedName(n.occupant(t, s.GetId())), "chat", "main")

	// The slot's own stop stops the occupant through its drain and keeps the request, a second stop changing nothing
	stopped, err := n.slots.Stop(ctx, s.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if stopped.GetState() != v1.SlotState_SLOT_STATE_STOPPED {
		t.Fatalf("stop answered %s", stopped.GetState())
	}
	if got, err := n.instances.Get(in.GetId()); err != nil || got.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED || got.GetDesiredRunning() {
		t.Fatalf("the occupant after the slot's stop %v %v", got.GetState(), err)
	}
	n.wantStopped(t, s, "q4")
	if again, err := n.slots.Stop(ctx, s.GetId()); err != nil || again.GetState() != v1.SlotState_SLOT_STATE_STOPPED {
		t.Fatalf("stopping a stopped slot %v %v", again.GetState(), err)
	}

	// An evict still empties the slot, request and all
	if _, err := n.slots.Evict(ctx, s.GetId()); err != nil {
		t.Fatal(err)
	}
	if got := n.slot(t, s.GetId()); got.GetState() != v1.SlotState_SLOT_STATE_EMPTY || got.GetRequest() != nil || got.GetDesiredRunning() {
		t.Fatalf("evicted slot %v", got)
	}
	if _, _, _, err := n.slots.Relaunch(ctx, s.GetId()); !errors.Is(err, ErrSlot) {
		t.Fatalf("starting an evicted slot: %v", err)
	}
}

// A stopped slot stays stopped with its request through a daemon restart, nothing launching it, until it is started
func TestSlotStoppedSurvivesRecover(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	every := reconcileEvery
	reconcileEvery = 20 * time.Millisecond
	t.Cleanup(func() { reconcileEvery = every })
	n := newSlotNode(t, ctx)
	s := n.filled(t, ctx)
	name := n.occupant(t, s.GetId()).GetName()
	if _, err := n.slots.Stop(ctx, s.GetId()); err != nil {
		t.Fatal(err)
	}
	n.instances.Close()
	n.registrar = fake.NewRegistrar()
	n.start(t, ctx)
	if err := n.instances.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if err := n.slots.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	// Reconcile passes go by without a launch
	time.Sleep(300 * time.Millisecond)
	if got := n.launcher.Launches(name); got != 1 {
		t.Fatalf("%d launches of the stopped slot's model, want the first alone", got)
	}
	n.wantStopped(t, s, "q4")
	_, _, task, err := n.slots.Relaunch(ctx, s.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if err := n.instances.Tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the slot started after the restart to serve", func() bool { return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_READY })
}

// Cancelling the occupant's launch task from outside stops the slot, which launches nothing more until it is started
func TestCancelledOccupantTaskStopsSlot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	every := reconcileEvery
	reconcileEvery = 20 * time.Millisecond
	t.Cleanup(func() { reconcileEvery = every })
	n := newSlotNode(t, ctx)
	s, err := n.slots.Create(ctx, &v1.CreateSlotRequest{Name: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.slots.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	run := slotRun(s.GetId(), "q4")
	run.Params = map[string]string{fake.ParamHang: "true"}
	// Filling an empty slot answers the occupant's own launch task
	_, in, task, err := n.slots.Swap(ctx, &v1.SwapRequest{SlotId: s.GetId(), Run: run})
	if err != nil {
		t.Fatal(err)
	}
	if task.GetLabels()["instance"] != in.GetId() {
		t.Fatalf("the fill answered task %v for occupant %s", task, in.GetId())
	}
	waitFor(t, "the occupant to launch", func() bool { return n.launcher.Launches("main") == 1 })
	if _, err := n.instances.Tasks.Cancel(task.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the slot to stop", func() bool { return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_STOPPED })
	time.Sleep(300 * time.Millisecond)
	if got := n.launcher.Launches("main"); got != 1 {
		t.Fatalf("%d launches after the cancel", got)
	}
	n.wantStopped(t, s, "q4")
}

// A restart swaps the occupant for a fresh launch of the slot's own request, a stopped slot restarting by starting, and a start of an idle slot wakes it
func TestSlotRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSlotNode(t, ctx)
	s := n.filled(t, ctx)
	before := n.occupant(t, s.GetId())
	restarting, task, err := n.slots.Restart(ctx, s.GetId(), false)
	if err != nil {
		t.Fatal(err)
	}
	if restarting.GetState() != v1.SlotState_SLOT_STATE_SWAPPING || task.GetTitle() != "restart main" {
		t.Fatalf("restart answered %s task %q", restarting.GetState(), task.GetTitle())
	}
	if err := n.instances.Tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatal(err)
	}
	got := n.slot(t, s.GetId())
	after := n.occupant(t, s.GetId())
	if got.GetState() != v1.SlotState_SLOT_STATE_READY || after.GetId() == before.GetId() || got.GetRequest().GetGroup() != "q4" || !got.GetDesiredRunning() {
		t.Fatalf("restarted slot %s occupant %s, before %s", got.GetState(), after.GetId(), before.GetId())
	}
	if old, err := n.instances.Get(before.GetId()); err != nil || !instances.Terminal(old.GetState()) {
		t.Fatalf("the occupant before the restart %v %v", old.GetState(), err)
	}
	// The roomy host fits both, so the occupant served until its replacement did
	if _, logs, err := n.instances.Tasks.Get(task.GetId()); err != nil || len(logs) == 0 || !strings.HasPrefix(logs[0], "swap mode "+ModeBlueGreen) {
		t.Fatalf("restart log %q %v", logs, err)
	}
	if c := instances.ConditionOf(got.GetConditions(), CondSwapping); c.GetReason() != "Settled" {
		t.Fatalf("swapping condition %v", c)
	}
	n.wantRoutes(t, s, instances.ServedName(after), "chat", "main")

	// A stopped slot restarts by starting its request
	if _, err := n.slots.Stop(ctx, s.GetId()); err != nil {
		t.Fatal(err)
	}
	if _, task, err = n.slots.Restart(ctx, s.GetId(), true); err != nil {
		t.Fatal(err)
	}
	if err := n.instances.Tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the restarted stopped slot to serve", func() bool { return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_READY })
	if _, err := n.slots.Evict(ctx, s.GetId()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := n.slots.Restart(ctx, s.GetId(), false); !errors.Is(err, ErrSlot) {
		t.Fatalf("restarting an empty slot: %v", err)
	}

	// Starting an idle slot wakes its occupant in place instead of refusing it
	run := slotRun(s.GetId(), "q4")
	run.IdleUnloadSeconds = 1
	if _, _, _, err := n.slots.Swap(ctx, &v1.SwapRequest{SlotId: s.GetId(), Run: run}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the slot to idle", func() bool { return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_IDLE })
	idle := n.occupant(t, s.GetId())
	woke, in, task, err := n.slots.Relaunch(ctx, s.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if in.GetId() != idle.GetId() || task != nil || !woke.GetDesiredRunning() {
		t.Fatalf("waking answered occupant %s task %v", in.GetId(), task)
	}
	waitFor(t, "the woken slot to serve", func() bool {
		return n.slot(t, s.GetId()).GetState() == v1.SlotState_SLOT_STATE_READY && n.occupant(t, s.GetId()).GetId() == idle.GetId()
	})
}
