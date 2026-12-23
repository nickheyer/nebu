package instances

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/calibrate"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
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

type measuredRuntime struct {
	fake.Runtime
	measurements []*v1.Measurement
}

func (r measuredRuntime) Measure([]string) []*v1.Measurement { return r.measurements }

type staticProbe struct{ res host.Result }

func (staticProbe) ID() string            { return "static" }
func (staticProbe) Description() string   { return "static" }
func (staticProbe) Runs(string, string) bool { return true }
func (p staticProbe) Run(context.Context) host.Result { return p.res }

type stubHandle struct {
	pid int
	log *launch.Log
}

func (h *stubHandle) Pid() int                                { return h.pid }
func (h *stubHandle) Log() *launch.Log                        { return h.log }
func (h *stubHandle) Done() <-chan struct{}                   { return make(chan struct{}) }
func (h *stubHandle) Err() error                              { return nil }
func (h *stubHandle) Sync()                                   {}
func (h *stubHandle) Stop(context.Context, time.Duration) error { return nil }

func TestBecomeReadyRecordsAllocationHostRSSPerPoolAndGuardsCalibration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const gib = 1 << 30
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	table, err := calibrate.Open(ctx, n.db)
	if err != nil {
		t.Fatal(err)
	}
	m.Calibration = table
	m.MeasureHostRSS = func(pid int) uint64 { return 12 * gib }

	runReady := func(instID, arch string, meas []*v1.Measurement, devUsed uint64) *v1.Instance {
		m.Host = host.New([]host.Probe{staticProbe{res: host.Result{
			Status: v1.ProbeStatus_PROBE_STATUS_OK,
			Devices: []*v1.Device{
				{Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "RTX"},
			},
			Pools: []*v1.MemoryPool{
				{Id: "pool0", DeviceId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 * gib, FreeBytes: 24*gib - devUsed},
				{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 * gib, FreeBytes: 100 * gib},
			},
			Processes: []*v1.ProcessUse{
				{DeviceId: "gpu0", Pid: 4242, Bytes: devUsed, InstanceId: instID},
			},
		}}}, nil, time.Minute)
		plan := &v1.MemoryPlan{
			Verdict:       v1.FitVerdict_FIT_VERDICT_PARTIAL,
			Projected:     true,
			CacheRatio:    1,
			WeightsBytes:  20 * gib,
			CacheBytes:    2 * gib,
			OverheadBytes: 1 * gib,
			ComputeBytes:  512 << 20,
			Pools: []*v1.PoolUsage{
				{PoolId: "pool0", Kind: v1.PoolKind_POOL_KIND_DEVICE, UsedBytes: 13 * gib, CapacityBytes: 24 * gib},
				{PoolId: "host", Kind: v1.PoolKind_POOL_KIND_HOST, UsedBytes: 10 * gib, CapacityBytes: 128 * gib},
			},
			Placements: []*v1.GroupPlacement{
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 10 * gib, Count: 10},
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "host", Bytes: 10 * gib, Count: 10},
			},
		}
		rt := measuredRuntime{measurements: meas}
		rec := &v1.Instance{
			Id: instID, Name: instID, SourceId: "src", Repo: "org/model", Group: "q4",
			RuntimeId: fake.RuntimeID, State: v1.InstanceState_INSTANCE_STATE_STARTING,
			Pid: 4242, Endpoint: "http://127.0.0.1:9999", Plan: plan,
		}
		in := m.newInstance(rec, rt)
		if err := m.DB.PutInstance(ctx, rec); err != nil {
			t.Fatal(err)
		}
		p := &prepared{
			rt:         rt,
			descriptor: &v1.Descriptor{Architecture: arch, Family: "default"},
			profile:    &v1.HostProfile{Pools: []*v1.MemoryPool{{Id: "pool0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 * gib, FreeBytes: 24 * gib}}},
			plan:       plan,
			generation: 1,
		}
		done := make(chan error, 1)
		m.Tasks.Start("run", "run "+instID, nil, func(tctx context.Context, h *tasks.Handle) error {
			err := m.becomeReady(tctx, h, in, p, &stubHandle{pid: 4242, log: launch.NewLog(16)}, "", false)
			done <- err
			return err
		})
		if err := <-done; err != nil {
			t.Fatalf("%s becomeReady: %v", instID, err)
		}
		return in.snapshot()
	}

	// Weight-mismatched launch (7 GiB device weights vs 10 GiB planned) must NOT record overhead calibration.
	bad := runReady("i-mismatch", "arch-mismatch", []*v1.Measurement{
		{Key: "device.weights", Bytes: 7 * gib},
		{Key: "host.weights", Bytes: 13 * gib},
		{Key: "device.cache", Bytes: 2 * gib},
	}, 10*gib)
	if bad.GetAllocation() == nil || !bad.GetAllocation().GetWeightsMismatch() {
		t.Fatalf("expected allocation with weights_mismatch=true, got %+v", bad.GetAllocation())
	}
	if bad.GetAllocation().GetDeviceTotal().GetEstimatedBytes() != 13*gib || bad.GetAllocation().GetDeviceTotal().GetMeasuredBytes() != 10*gib {
		t.Fatalf("unexpected device_total allocation: %+v", bad.GetAllocation().GetDeviceTotal())
	}
	if bad.GetAllocation().GetHostTotal().GetEstimatedBytes() != 10*gib || bad.GetAllocation().GetHostTotal().GetMeasuredBytes() != 12*gib {
		t.Fatalf("expected host.used=12 GiB vs 10 GiB est in allocation, got %+v", bad.GetAllocation().GetHostTotal())
	}
	if len(bad.GetAllocation().GetDetails()) != 1 || bad.GetAllocation().GetDetails()[0].GetKey() != "device.used.pool0" || bad.GetAllocation().GetDetails()[0].GetMeasuredBytes() != 10*gib {
		t.Fatalf("expected per-pool device.used.pool0 detail, got %+v", bad.GetAllocation().GetDetails())
	}
	if got := table.Delta(fake.RuntimeID, "arch-mismatch"); got != 0 {
		t.Fatalf("weight-mismatched launch corrupted calibration delta: %v", got)
	}

	// Matched weights launch records overhead calibration normally.
	good := runReady("i-matched", "arch-matched", []*v1.Measurement{
		{Key: "device.weights", Bytes: 10 * gib},
		{Key: "host.weights", Bytes: 10 * gib},
		{Key: "device.cache", Bytes: 2 * gib},
	}, 14*gib)
	if good.GetAllocation() == nil || good.GetAllocation().GetWeightsMismatch() {
		t.Fatalf("matched launch should not flag weights_mismatch: %+v", good.GetAllocation())
	}
	if got := table.Delta(fake.RuntimeID, "arch-matched"); got == 0 {
		t.Fatal("matched launch should record overhead calibration delta")
	}
}

func TestStartAndApplyClearStaleMeasurementsAndAllocation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)

	injectStale := func() {
		inst, err := m.find(in.GetId())
		if err != nil {
			t.Fatal(err)
		}
		inst.update(func(r *v1.Instance) {
			r.Measurements = append(r.Measurements,
				&v1.Measurement{Key: "host.weights", Bytes: 9 << 30},
				&v1.Measurement{Key: "device.used.old_gpu", Bytes: 7 << 30},
			)
			r.Allocation = &v1.AllocationComparison{
				Summary:         "stale-prior-launch",
				WeightsMismatch: true,
			}
		})
	}
	assertNoStale := func(rec *v1.Instance, phase string) {
		t.Helper()
		for _, ms := range rec.GetMeasurements() {
			if ms.GetKey() == "host.weights" || ms.GetKey() == "device.used.old_gpu" {
				t.Fatalf("%s retained stale measurement %q: %+v", phase, ms.GetKey(), rec.GetMeasurements())
			}
		}
		if rec.GetAllocation().GetSummary() == "stale-prior-launch" {
			t.Fatalf("%s retained stale allocation: %+v", phase, rec.GetAllocation())
		}
	}

	// Apply clears stale allocation immediately and clears stale measurements on the new generation's launch.
	injectStale()
	applied, err := m.Apply(ctx, in.GetId(), soloRun(map[string]string{fake.ParamMaxSeqs: "8"}))
	if err != nil {
		t.Fatal(err)
	}
	if applied.GetAllocation() != nil {
		t.Fatalf("Apply should clear stale allocation immediately, got %+v", applied.GetAllocation())
	}
	waitFor(t, "generation 2 ready", func() bool {
		rec := current(t, m, in.GetId())
		return rec.GetObservedGeneration() == 2 && rec.GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	assertNoStale(current(t, m, in.GetId()), "after Apply")

	// Start clears stale measurements and allocation in reopen() and does not carry them into the relaunch.
	injectStale()
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_STOPPED)
	started, _, err := m.Start(ctx, in.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if len(started.GetMeasurements()) != 0 || started.GetAllocation() != nil {
		t.Fatalf("Start reopen should clear stale measurements and allocation: meas=%+v alloc=%+v", started.GetMeasurements(), started.GetAllocation())
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	assertNoStale(current(t, m, in.GetId()), "after Start")
	m.Stop(ctx, in.GetId())
}
