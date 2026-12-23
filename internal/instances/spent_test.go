package instances

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/instances/fake"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// A process that lives on while its health says it will never serve again is stopped and launched again, as a
// crash is, where a health failure of any other kind only takes the instance out of traffic
func TestSpentProcessIsRestarted(t *testing.T) {
	var _ runtimes.HealthFinal = fake.Runtime{}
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
	first := n.launcher.Proc("solo")
	n.launcher.Spend("solo")
	waitFor(t, "the restart", func() bool {
		rec := current(t, m, in.GetId())
		return rec.GetRestarts() == 1 && rec.GetState() == v1.InstanceState_INSTANCE_STATE_READY && rec.GetHealthy()
	})
	if n.launcher.Launches("solo") != 2 || n.launcher.Proc("solo") == first {
		t.Fatalf("the process was launched again: %d launches", n.launcher.Launches("solo"))
	}
	select {
	case <-first.Done():
	default:
		t.Fatal("the spent process was stopped")
	}
	waitFor(t, "traffic again", func() bool { return n.registrar.Ready(in.GetId()) })
	// The log of the process that was stopped is kept, closed by the line that says why
	var kept []string
	if err := m.Logs(ctx, in.GetId(), false, 0, func(lines []string) error {
		kept = append(kept, lines...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(kept, func(line string) bool {
		return strings.Contains(line, "==== stopped serving: the fake answered its health as spent ====")
	}) {
		t.Fatalf("the kept log says why the process was restarted:\n%s", strings.Join(kept, "\n"))
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
}
