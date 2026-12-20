//go:build linux

package affinity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"golang.org/x/sys/unix"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSysReaderMultiNumaTopology(t *testing.T) {
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	procDir := filepath.Join(root, "proc")

	writeFile(t, filepath.Join(sys, "devices/system/cpu/online"), "0-7\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/online"), "0-1\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/cpulist"), "0-1,4-5\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/meminfo"), "Node 0 MemTotal:       67108864 kB\nNode 0 MemFree:        33554432 kB\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/cpulist"), "2-3,6-7\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/meminfo"), "Node 1 MemTotal:       67108864 kB\nNode 1 MemFree:        16777216 kB\n")

	// SMT pairs: (0,4), (1,5) on node 0; (2,6), (3,7) on node 1.
	siblings := map[string]string{
		"cpu0": "0,4", "cpu4": "0,4",
		"cpu1": "1,5", "cpu5": "1,5",
		"cpu2": "2,6", "cpu6": "2,6",
		"cpu3": "3,7", "cpu7": "3,7",
	}
	for cpu, list := range siblings {
		writeFile(t, filepath.Join(sys, "devices/system/cpu", cpu, "topology/thread_siblings_list"), list+"\n")
	}

	// Container cpuset allows CPUs 1,4,5,2,6 and nodes 0-1 (CPU 0 disallowed, so physical core (0,4) picks 4).
	writeFile(t, filepath.Join(procDir, "self/status"), "Name:\tnebu\nCpus_allowed_list:\t1-2,4-6\nMems_allowed_list:\t0-1\n")
	writeFile(t, filepath.Join(sys, "bus/pci/devices/0000:81:00.0/numa_node"), "1\n")

	r := sysReader{
		sysRoot:  sys,
		procRoot: procDir,
		probeSyscalls: func([]uint32) (bool, string, bool, string) {
			return true, "", false, "EPERM"
		},
	}
	topo := r.probeTopology()
	if len(topo.GetNodes()) != 2 {
		t.Fatalf("got %d nodes, want 2", len(topo.GetNodes()))
	}
	if got := FormatList(topo.GetNodes()[0].GetCpus()); got != "1,4-5" {
		t.Fatalf("node0 cpus = %q, want 1,4-5", got)
	}
	if got := FormatList(topo.GetNodes()[0].GetPhysicalCpus()); got != "1,4" {
		t.Fatalf("node0 physical cpus = %q, want 1,4", got)
	}
	if got := FormatList(topo.GetNodes()[1].GetPhysicalCpus()); got != "2" {
		t.Fatalf("node1 physical cpus = %q, want 2", got)
	}
	if topo.GetNodes()[0].GetMemoryTotalBytes() != 64<<30 {
		t.Fatalf("node0 total = %d, want %d", topo.GetNodes()[0].GetMemoryTotalBytes(), uint64(64<<30))
	}
	if node, ok := r.pciNumaNode("00000000:81:00.0"); !ok || node != 1 {
		t.Fatalf("pciNumaNode = (%d, %v), want (1, true)", node, ok)
	}
}

func TestParseNumaMapsAndMeasureFrom(t *testing.T) {
	procDir := t.TempDir()
	writeFile(t, filepath.Join(procDir, "100/status"), "Cpus_allowed_list:\t0-3\n")
	writeFile(t, filepath.Join(procDir, "100/numa_maps"), strings.Join([]string{
		"7f0000000000 bind:0 anon=100 dirty=100 N0=100 kernelpagesize_kB=4",
		"7f0001000000 bind:0 huge anon=2 dirty=2 N0=2 kernelpagesize_kB=2048",
		"7f0002000000 prefer (many):0,1 file=/models/m.gguf mapped=50 N0=10 N1=40 kernelpagesize_kB=4",
		"7f0003000000 default file=/lib/libc.so anon=2 mapped=8 N0=10 kernelpagesize_kB=4",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(procDir, "101/numa_maps"), "7f0004000000 bind:0 anon=50 N0=50 kernelpagesize_kB=4\n")

	obs := measureFrom(procDir, 100, []int{100, 101})
	if obs.CPUs != "0-3" {
		t.Fatalf("CPUs = %q, want 0-3", obs.CPUs)
	}
	if obs.MemoryPolicy != "bind:0, prefer (many):0,1" {
		t.Fatalf("MemoryPolicy = %q, want %q", obs.MemoryPolicy, "bind:0, prefer (many):0,1")
	}
	if len(obs.MemoryNodes) != 2 {
		t.Fatalf("got %d memory nodes, want 2", len(obs.MemoryNodes))
	}
	// Node 0: 100*4K (anon) + 2*2M (anon) + 10*4K (file) + 10*4K (2 anon, 8 file) + 50*4K (anon)
	wantN0 := uint64(100*4096 + 2*(2<<20) + 10*4096 + 10*4096 + 50*4096)
	wantN0Anon := uint64(100*4096 + 2*(2<<20) + 2*4096 + 50*4096)
	wantN0File := wantN0 - wantN0Anon
	if got := obs.MemoryNodes[0]; got.GetNode() != 0 || got.GetBytes() != wantN0 || got.GetAnonBytes() != wantN0Anon || got.GetFileBytes() != wantN0File {
		t.Fatalf("node0 = %+v, want bytes=%d anon=%d file=%d", got, wantN0, wantN0Anon, wantN0File)
	}
	// Node 1: 40*4K file
	wantN1 := uint64(40 * 4096)
	if got := obs.MemoryNodes[1]; got.GetNode() != 1 || got.GetBytes() != wantN1 || got.GetAnonBytes() != 0 || got.GetFileBytes() != wantN1 {
		t.Fatalf("node1 = %+v, want bytes=%d anon=0 file=%d", got, wantN1, wantN1)
	}
}

// Verifies on a real Linux host that Start applies CPU affinity and NUMA memory policy
// across clone/exec into the child process and restores the parent thread cleanly.
func TestStartInheritsAffinityAndMempolicyOnLinux(t *testing.T) {
	topo := ProbeTopology()
	if topo == nil || len(topo.GetNodes()) == 0 || len(topo.GetNodes()[0].GetCpus()) == 0 {
		t.Skip("host NUMA topology unavailable")
	}
	if !topo.GetCpuAffinityPermitted() {
		t.Skipf("sched_setaffinity not permitted: %s", topo.GetCpuAffinityError())
	}

	targetCPU := topo.GetNodes()[0].GetCpus()[0]
	targetNode := topo.GetNodes()[0].GetId()
	plan := &Plan{
		Requested: &v1.Affinity{
			CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
			NumaNode:     FormatList([]uint32{targetNode}),
		},
		TargetNodes:  []uint32{targetNode},
		TargetCPUs:   []uint32{targetCPU},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  topo.GetMemoryPolicyPermitted(),
	}

	// Capture parent's initial affinity and mempolicy on a sample check.
	origCPUs, err := getCPUAffinity()
	if err != nil {
		t.Fatalf("getCPUAffinity: %v", err)
	}

	cmd := exec.Command("/bin/sh", "-c", "grep '^Cpus_allowed_list:' /proc/self/status; head -n 40 /proc/self/numa_maps")
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	applied, err := Start(cmd, plan)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	var buf strings.Builder
	tmp := make([]byte, 4096)
	for {
		n, rerr := outPipe.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rerr != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	if !applied.CPU {
		t.Fatalf("expected CPU affinity applied, warnings=%v", applied.Warnings)
	}
	output := buf.String()
	wantCPU := FormatList([]uint32{targetCPU})
	if got := parseStatusField(output, "Cpus_allowed_list"); got != wantCPU {
		t.Fatalf("child Cpus_allowed_list = %q, want %q\nfull output:\n%s", got, wantCPU, output)
	}
	if topo.GetMemoryPolicyPermitted() {
		if !applied.Memory {
			t.Fatalf("expected memory policy applied, warnings=%v", applied.Warnings)
		}
		wantPolicy := "bind:" + FormatList([]uint32{targetNode})
		if !strings.Contains(output, wantPolicy) {
			t.Fatalf("child numa_maps did not inherit %q:\n%s", wantPolicy, output)
		}
	}

	// Ensure the calling thread was restored to its prior affinity and default mempolicy.
	afterCPUs, err := getCPUAffinity()
	if err != nil {
		t.Fatalf("getCPUAffinity after: %v", err)
	}
	if afterCPUs.Count() != origCPUs.Count() {
		t.Fatalf("parent CPU affinity count changed: got %d, want %d", afterCPUs.Count(), origCPUs.Count())
	}
	if topo.GetMemoryPolicyPermitted() {
		mode, _, err := rawGetMempolicy()
		if err != nil {
			t.Fatalf("rawGetMempolicy after: %v", err)
		}
		if (mode & ^int32(unix.MPOL_MODE_FLAGS)) != unix.MPOL_DEFAULT {
			t.Fatalf("parent thread mempolicy not restored to MPOL_DEFAULT, got mode %d", mode)
		}
	}
}
