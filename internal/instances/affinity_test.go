package instances

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/nebu/internal/instances/fake"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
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
