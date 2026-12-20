package affinity_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/affinity"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

func dualSocketTopology(memPermitted bool) *v1.NumaTopology {
	t := &v1.NumaTopology{
		Nodes: []*v1.NumaNode{
			{Id: 0, Cpus: []uint32{0, 1, 2, 3, 8, 9, 10, 11}, PhysicalCpus: []uint32{0, 1, 2, 3}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 40 << 30},
			{Id: 1, Cpus: []uint32{4, 5, 6, 7, 12, 13, 14, 15}, PhysicalCpus: []uint32{4, 5, 6, 7}, MemoryTotalBytes: 64 << 30, MemoryFreeBytes: 40 << 30},
		},
		AllowedNodes:          []uint32{0, 1},
		AllowedCpus:           []uint32{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: memPermitted,
	}
	if !memPermitted {
		t.MemoryPolicyError = "EPERM (blocked by container seccomp or missing CAP_SYS_NICE)"
	}
	return t
}

func gpuOnNode(id, node string) *v1.Device {
	return &v1.Device{
		Id:    id,
		Kind:  v1.DeviceKind_DEVICE_KIND_GPU,
		Facts: map[string]string{"numa_node": node},
	}
}

func TestParseAndFormatList(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"0", "0"},
		{"0-3,8,10-12", "0-3,8,10-12"},
		{"5, 3, 4, 3, 1", "1,3-5"},
	}
	for _, tc := range cases {
		ids, err := affinity.ParseList(tc.in)
		if err != nil {
			t.Fatalf("ParseList(%q): %v", tc.in, err)
		}
		if got := affinity.FormatList(ids); got != tc.want {
			t.Errorf("FormatList(ParseList(%q)) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"", "auto", "3-1", "a", "0,,2", "-1"} {
		if _, err := affinity.ParseList(bad); err == nil {
			t.Errorf("ParseList(%q) succeeded, want error", bad)
		}
	}
}

func TestNormalizePCIBusID(t *testing.T) {
	cases := map[string]string{
		"00000000:01:00.0": "0000:01:00.0",
		"00000000:C1:00.0": "0000:c1:00.0",
		"0000:41:00.0":     "0000:41:00.0",
		"00010000:02:00.0": "10000:02:00.0",
		"81:00.0":          "0000:81:00.0",
		"":                 "",
	}
	for in, want := range cases {
		if got := affinity.NormalizePCIBusID(in); got != want {
			t.Errorf("NormalizePCIBusID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveGPULocalPhysicalCores(t *testing.T) {
	req := &v1.Affinity{
		CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
		PhysicalCoresOnly: true,
		NumaNode:          "auto",
	}
	plan, err := affinity.Resolve(req, dualSocketTopology(true), []*v1.Device{gpuOnNode("gpu1", "1")})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := affinity.FormatList(plan.TargetNodes); got != "1" {
		t.Fatalf("TargetNodes = %q, want 1", got)
	}
	if got := affinity.FormatList(plan.TargetCPUs); got != "4-7" {
		t.Fatalf("TargetCPUs = %q, want 4-7", got)
	}
	if !plan.ApplyCPU || !plan.ApplyMemory {
		t.Fatalf("ApplyCPU=%v ApplyMemory=%v, want both true", plan.ApplyCPU, plan.ApplyMemory)
	}
}

func TestResolveMultiGPUAcrossNodes(t *testing.T) {
	req := &v1.Affinity{
		CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE,
		PhysicalCoresOnly: true,
	}
	plan, err := affinity.Resolve(req, dualSocketTopology(true), []*v1.Device{gpuOnNode("gpu0", "0"), gpuOnNode("gpu1", "1")})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got := affinity.FormatList(plan.TargetNodes); got != "0-1" {
		t.Fatalf("TargetNodes = %q, want 0-1", got)
	}
	if got := affinity.FormatList(plan.TargetCPUs); got != "0-7" {
		t.Fatalf("TargetCPUs = %q, want 0-7", got)
	}
}

func TestResolveBlockedMempolicyStrictVsBestEffort(t *testing.T) {
	req := &v1.Affinity{
		CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
		PhysicalCoresOnly: true,
	}
	topo := dualSocketTopology(false)
	devs := []*v1.Device{gpuOnNode("gpu0", "0")}

	// Best-effort degrades memory policy while keeping CPU affinity.
	plan, err := affinity.Resolve(req, topo, devs)
	if err != nil {
		t.Fatalf("best-effort Resolve returned error: %v", err)
	}
	if !plan.ApplyCPU || plan.ApplyMemory {
		t.Fatalf("ApplyCPU=%v ApplyMemory=%v, want true/false", plan.ApplyCPU, plan.ApplyMemory)
	}
	if len(plan.Warnings) == 0 || !strings.Contains(plan.Warnings[0], "EPERM") {
		t.Fatalf("expected EPERM warning, got %v", plan.Warnings)
	}

	// Strict fails fast.
	req.Strict = true
	if _, err := affinity.Resolve(req, topo, devs); !errors.Is(err, affinity.ErrAffinity) {
		t.Fatalf("strict Resolve err = %v, want ErrAffinity", err)
	}
}

func TestResolveSingleNodeUnknownPCINumaFallsBackToNode0(t *testing.T) {
	topo := &v1.NumaTopology{
		Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
		AllowedNodes:          []uint32{0},
		AllowedCpus:           []uint32{0, 1, 2, 3},
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: true,
	}
	req := &v1.Affinity{
		CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
		PhysicalCoresOnly: true,
		Strict:            true,
	}
	plan, err := affinity.Resolve(req, topo, []*v1.Device{gpuOnNode("gpu0", "-1")})
	if err != nil {
		t.Fatalf("single-node fallback failed: %v", err)
	}
	if got := affinity.FormatList(plan.TargetNodes); got != "0" {
		t.Fatalf("TargetNodes = %q, want 0", got)
	}
	if got := affinity.FormatList(plan.TargetCPUs); got != "0-1" {
		t.Fatalf("TargetCPUs = %q, want 0-1", got)
	}
}

func TestEvaluateLocalityVerdicts(t *testing.T) {
	req := &v1.Affinity{
		CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
		PhysicalCoresOnly: true,
	}
	plan, err := affinity.Resolve(req, dualSocketTopology(true), []*v1.Device{gpuOnNode("gpu0", "0")})
	if err != nil {
		t.Fatal(err)
	}

	// Achieved: CPU subset matches and >99% memory on node 0.
	okReport := affinity.Evaluate(plan, affinity.Applied{CPU: true, Memory: true}, affinity.Observed{
		CPUs:         "0-3",
		MemoryPolicy: "bind:0",
		MemoryNodes: []*v1.NumaMemory{
			{Node: 0, Bytes: 10 << 30, AnonBytes: 10 << 30},
			{Node: 1, Bytes: 10 << 20, FileBytes: 10 << 20},
		},
	})
	if !okReport.GetAchieved() {
		t.Fatalf("expected achieved=true, detail=%q warnings=%v", okReport.GetDetail(), okReport.GetWarnings())
	}

	// Remote mmap page cache spill: anon is 100% local, file-backed is remote.
	spillReport := affinity.Evaluate(plan, affinity.Applied{CPU: true, Memory: true}, affinity.Observed{
		CPUs:         "0-3",
		MemoryPolicy: "bind:0",
		MemoryNodes: []*v1.NumaMemory{
			{Node: 0, Bytes: 2 << 30, AnonBytes: 2 << 30},
			{Node: 1, Bytes: 8 << 30, FileBytes: 8 << 30},
		},
	})
	if spillReport.GetAchieved() {
		t.Fatalf("expected achieved=false on remote spill, detail=%q", spillReport.GetDetail())
	}
	if spillReport.GetLocalAnonRatio() < 0.99 || spillReport.GetLocalMemoryRatio() > 0.25 {
		t.Fatalf("unexpected ratios: anon=%.2f total=%.2f", spillReport.GetLocalAnonRatio(), spillReport.GetLocalMemoryRatio())
	}
	if !strings.Contains(strings.Join(spillReport.GetWarnings(), " "), "file-backed mmap") {
		t.Fatalf("expected file-backed mmap hint in warnings, got %v", spillReport.GetWarnings())
	}

	// CPU affinity escape: process widened its CPU mask to node 1.
	escapeReport := affinity.Evaluate(plan, affinity.Applied{CPU: true, Memory: true}, affinity.Observed{
		CPUs:         "0-7",
		MemoryPolicy: "bind:0",
		MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 4 << 30, AnonBytes: 4 << 30}},
	})
	if escapeReport.GetAchieved() {
		t.Fatalf("expected achieved=false when CPU mask escapes target CPUs")
	}
}
