package instances

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/internal/calibrate"
	"github.com/nickheyer/nebu/internal/db"
	"github.com/nickheyer/nebu/internal/instances/fake"
	"github.com/nickheyer/nebu/pkg/descriptor"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
)

// Both projected and unprojected runs teach the architecture's cache factor regardless of how far
// the runtime's layout is from the generic formula. Projected plans do not replan, and overhead
// calibration skips only when the plan's cache diverges from the measured allocation.
func TestLearnCacheRecordsFromProjectedAndFormulaPlans(t *testing.T) {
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
		replan, missized bool
		wantRatio        float64
		says, never      string
	}{
		// The tool sized 32 GiB where the formulas give 96: factor 1/3 is learned for future unprojected plans, no noisy warning
		"the tool's size holds":            {&v1.MemoryPlan{CacheBytes: 32 * gib, CacheRatio: 1.0 / 3, Projected: true}, false, false, 1.0 / 3, "sized by fake", "no factor is learned"},
		"the tool's size is far too":       {&v1.MemoryPlan{CacheBytes: 64 * gib, CacheRatio: 2.0 / 3, Projected: true}, false, true, 1.0 / 3, "sized by fake", "no factor is learned"},
		"the tool sized without a formula": {&v1.MemoryPlan{CacheBytes: 32 * gib, CacheRatio: 0, Projected: true}, false, false, 1, "sized by fake", "no factor is learned"},
		"the formulas' size is far":        {&v1.MemoryPlan{CacheBytes: 96 * gib, CacheRatio: 1}, true, true, 1.0 / 3, "plans now scale their cache by 0.33", "no factor is learned"},
		"the formulas' size holds":         {&v1.MemoryPlan{CacheBytes: 33 * gib}, true, false, 32.0 / 33, "plans now scale their cache by", "sized by"},
		"the tool and the formulas agree":  {&v1.MemoryPlan{CacheBytes: 32 * gib, CacheRatio: 32.0 / 33, Projected: true}, false, false, 32.0 / 33, "sized by fake", "no factor is learned"},
	} {
		// Each case learns for an architecture of its own, so no case reads another's factor
		arch := &v1.Descriptor{Architecture: "oddarch-" + strings.ReplaceAll(name, " ", "-"), Family: "default"}
		in := m.newInstance(&v1.Instance{Id: db.NewID(), Name: "odd", State: v1.InstanceState_INSTANCE_STATE_STARTING, Plan: c.plan}, fake.Runtime{})
		var said []string
		replan := m.learnCache(ctx, func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) }, in, arch, allocated)
		missized := cacheMissized(c.plan, allocated)
		if replan != c.replan || missized != c.missized {
			t.Fatalf("%s: replan %v missized %v, want %v %v", name, replan, missized, c.replan, c.missized)
		}
		if len(said) != 1 || !strings.Contains(said[0], c.says) || strings.Contains(said[0], c.never) {
			t.Fatalf("%s: said %q", name, said)
		}
		if r := table.Ratio(fake.RuntimeID, arch.GetArchitecture()); r < c.wantRatio-1e-3 || r > c.wantRatio+1e-3 {
			t.Fatalf("%s: plans scale their cache by %v, want %v", name, r, c.wantRatio)
		}
	}
	rows, err := n.db.ListCalibrations(ctx)
	if err != nil || len(rows) != 5 {
		t.Fatalf("every run with a formula base records its ratio: %d rows %v", len(rows), err)
	}
}

// A runtime whose policy cannot size a novel architecture's header still prepares and launches
type unplannableRuntime struct{ fake.Runtime }

func (unplannableRuntime) Policy() *estimate.Policy {
	return &estimate.Policy{
		CacheBytes: func(*estimate.Scope) uint64 { return 1 },
	}
}

func TestPrepareLaunchesWhenPlanCannotSizeHeader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	rts, err := runtimes.New([]runtimes.Runtime{unplannableRuntime{}})
	if err != nil {
		t.Fatal(err)
	}
	m.Runtimes = rts
	// Store a model whose descriptor lacks KV header fields so Policy.Plan returns MissingError
	model := &v1.StoredModel{
		SourceId: "src", Repo: "org/future", Group: "q4", FormatId: fake.Format, Path: t.TempDir(),
		Descriptor_: &v1.Descriptor{
			FormatId: fake.Format, Group: "q4", Architecture: "future_arch", Family: "default",
			Kind:     v1.ModelKind_MODEL_KIND_LANGUAGE,
			Metadata: map[string]string{descriptor.RevisionKey: descriptor.Revision},
		},
	}
	if err := m.Store.WriteManifest(model); err != nil {
		t.Fatal(err)
	}
	req := &v1.RunRequest{SourceId: "src", Repo: "org/future", Group: "q4", RuntimeId: fake.RuntimeID, Name: "future"}
	p, err := m.prepare(ctx, req, "")
	if err != nil {
		t.Fatalf("planning gap must not block launch: %v", err)
	}
	if p.plan != nil || !strings.Contains(p.warning, "launching anyway") {
		t.Fatalf("expected nil plan with warning, got plan=%v warning=%q", p.plan, p.warning)
	}
	// Manager.Plan returns an unspecified verdict (not RemotePlan FITS) so swaps drain safely instead of OOMing
	plan, err := m.Plan(ctx, req)
	if err != nil || plan.GetRemote() || plan.GetVerdict() != v1.FitVerdict_FIT_VERDICT_UNSPECIFIED {
		t.Fatalf("Manager.Plan for unplannable local model: %+v %v", plan, err)
	}
}
