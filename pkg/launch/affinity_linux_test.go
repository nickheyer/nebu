//go:build linux

package launch

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Verifies ProcessLauncher applies CPU affinity and NUMA memory policy before exec,
// keeping Pdeathsig intact so the launched process stays alive and runs on the target mask.
func TestProcessLauncherAppliesAffinityAndStaysAlive(t *testing.T) {
	topo := affinity.ProbeTopology()
	if topo == nil || len(topo.GetNodes()) == 0 || len(topo.GetNodes()[0].GetCpus()) == 0 {
		t.Skip("host NUMA topology unavailable")
	}
	if !topo.GetCpuAffinityPermitted() {
		t.Skipf("sched_setaffinity not permitted: %s", topo.GetCpuAffinityError())
	}

	targetNode := topo.GetNodes()[0].GetId()
	targetCPU := topo.GetNodes()[0].GetCpus()[0]
	plan := &affinity.Plan{
		Requested: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
			NumaNode:     affinity.FormatList([]uint32{targetNode}),
		},
		TargetNodes:  []uint32{targetNode},
		TargetCPUs:   []uint32{targetCPU},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  topo.GetMemoryPolicyPermitted(),
	}

	var gotApplied affinity.Applied
	p, err := launcher().Launch(context.Background(), Spec{
		Command:    "sh",
		Args:       []string{"-c", "grep '^Cpus_allowed_list:' /proc/self/status; sleep 30"},
		LogPath:    logPath(t),
		Affinity:   plan,
		OnAffinity: func(a affinity.Applied) { gotApplied = a },
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer p.Stop(context.Background(), 2*time.Second)

	lines := waitLines(t, p.Log(), 1)
	if !gotApplied.CPU {
		t.Fatalf("expected CPU affinity applied, got %+v", gotApplied)
	}
	wantCPU := affinity.FormatList([]uint32{targetCPU})
	if !strings.Contains(lines[0], wantCPU) {
		t.Fatalf("child status line = %q, want CPU %q", lines[0], wantCPU)
	}

	// Process must remain running (Pdeathsig must not trigger after UnlockOSThread) and Measure must see it.
	obs := affinity.Measure(p.Pid())
	if obs.CPUs != wantCPU {
		t.Fatalf("Measure CPUs = %q, want %q", obs.CPUs, wantCPU)
	}
	if topo.GetMemoryPolicyPermitted() {
		if !gotApplied.Memory {
			t.Fatalf("expected memory policy applied, got %+v", gotApplied)
		}
		wantPol := "bind:" + affinity.FormatList([]uint32{targetNode})
		if !strings.Contains(obs.MemoryPolicy, wantPol) {
			t.Fatalf("Measure MemoryPolicy = %q, want %q", obs.MemoryPolicy, wantPol)
		}
	}
}
