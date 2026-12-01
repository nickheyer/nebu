package instances

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/internal/calibrate"
	"github.com/nickheyer/nebu/internal/db"
	"github.com/nickheyer/nebu/internal/instances/fake"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// A plan holding what the runtime's own tool sized is judged against that size: an allocation that
// agrees with it is no missized cache however far the formulas are from it, the formulas' factor
// still recorded and never applied. A plan holding the formulas' size far from the allocation is missized
func TestLearnCacheJudgesAProjectedPlanByItsOwnSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	table, err := calibrate.Open(ctx, n.db)
	if err != nil {
		t.Fatal(err)
	}
	m.Calibration = table
	const gib = 1 << 30
	allocated := []*v1.Measurement{{Key: "device.cache", Bytes: 30 * gib}, {Key: "host.cache", Bytes: 2 * gib}, {Key: "device.used", Bytes: 99 * gib}}
	for name, c := range map[string]struct {
		plan             *v1.MemoryPlan
		learned, missize bool
		says, never      string
	}{
		// The tool sized 32 GiB where the formulas give 96
		"the tool's size holds":           {&v1.MemoryPlan{CacheBytes: 32 * gib, CacheRatio: 1.0 / 3, Projected: true}, false, false, "sized by fake's own tool", "plans keep the computed size"},
		"the tool's size is far too":      {&v1.MemoryPlan{CacheBytes: 64 * gib, CacheRatio: 2.0 / 3, Projected: true}, false, true, "sized by fake's own tool", "plans keep the computed size"},
		"the formulas' size is far":       {&v1.MemoryPlan{CacheBytes: 96 * gib, CacheRatio: 1}, false, true, "plans keep the computed size", "own tool"},
		"the formulas' size holds":        {&v1.MemoryPlan{CacheBytes: 33 * gib}, true, false, "plans now scale their cache by", "own tool"},
		"the tool and the formulas agree": {&v1.MemoryPlan{CacheBytes: 32 * gib, CacheRatio: 32.0 / 33, Projected: true}, true, false, "plans now scale their cache by", "own tool"},
	} {
		// Each case learns for an architecture of its own, so no case reads another's factor
		arch := &v1.Descriptor{Architecture: "oddarch-" + strings.ReplaceAll(name, " ", "-"), Family: "default"}
		in := m.newInstance(&v1.Instance{Id: db.NewID(), Name: "odd", State: v1.InstanceState_INSTANCE_STATE_STARTING, Plan: c.plan}, fake.Runtime{})
		var said []string
		learned, missized := m.learnCache(ctx, func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }, in, arch, allocated)
		if learned != c.learned || missized != c.missize {
			t.Fatalf("%s: learned %v missized %v, want %v %v", name, learned, missized, c.learned, c.missize)
		}
		if len(said) != 1 || !strings.Contains(said[0], c.says) || strings.Contains(said[0], c.never) {
			t.Fatalf("%s: said %q", name, said)
		}
		// A factor further than a tenth from one is kept and scales no plan
		if r := table.Ratio(fake.RuntimeID, arch.GetArchitecture()); (r != 1) != c.learned {
			t.Fatalf("%s: plans scale their cache by %v", name, r)
		}
	}
	rows, err := n.db.ListCalibrations(ctx)
	if err != nil || len(rows) != 5 {
		t.Fatalf("every run records what it allocated over the formulas' size: %d rows %v", len(rows), err)
	}
}
