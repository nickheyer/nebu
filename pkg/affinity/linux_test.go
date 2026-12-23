//go:build linux

package affinity

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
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

func TestParseCacheSize(t *testing.T) {
	cases := []struct {
		in   string
		want uint64
	}{
		{"32768K\n", 32 << 20},
		{"32M", 32 << 20},
		{"32MiB", 32 << 20},
		{"1G", 1 << 30},
		{"1048576", 1048576},
		{"1048576B", 1048576},
		{"512 KB", 512 << 10},
		{"", 0},
		{"N/A", 0},
		{"-32K", 0},
	}
	for _, tc := range cases {
		if got := parseCacheSize(tc.in); got != tc.want {
			t.Errorf("parseCacheSize(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func writeFakeEPYCSysfs(t *testing.T, sys string) {
	t.Helper()
	// Simulate 2 NUMA nodes, 2 Zen 3 CCDs per node, 8 physical cores + 8 SMT siblings per CCD
	// (32 physical cores total: 0-31; SMT siblings: 32-63).
	writeFile(t, filepath.Join(sys, "devices/system/cpu/online"), "0-63\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/online"), "0-1\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/cpulist"), "0-15,32-47\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/cpulist"), "16-31,48-63\n")

	type ccdSpec struct {
		physStart int
		sizeStr   string
	}
	ccds := []ccdSpec{
		{physStart: 0, sizeStr: "32768K"},
		{physStart: 8, sizeStr: "32768K"},
		{physStart: 16, sizeStr: "32M"},
		{physStart: 24, sizeStr: "33554432"},
	}
	for _, ccd := range ccds {
		physEnd := ccd.physStart + 7
		smtStart := ccd.physStart + 32
		smtEnd := physEnd + 32
		l3Shared := FormatList([]uint32{
			uint32(ccd.physStart), uint32(ccd.physStart + 1), uint32(ccd.physStart + 2), uint32(ccd.physStart + 3),
			uint32(ccd.physStart + 4), uint32(ccd.physStart + 5), uint32(ccd.physStart + 6), uint32(ccd.physStart + 7),
			uint32(smtStart), uint32(smtStart + 1), uint32(smtStart + 2), uint32(smtStart + 3),
			uint32(smtStart + 4), uint32(smtStart + 5), uint32(smtStart + 6), uint32(smtEnd),
		})
		for off := range 8 {
			p := ccd.physStart + off
			s := smtStart + off
			pair := FormatList([]uint32{uint32(p), uint32(s)})
			for _, cpu := range []int{p, s} {
				cpuDir := filepath.Join(sys, "devices/system/cpu", "cpu"+strconv.Itoa(cpu))
				writeFile(t, filepath.Join(cpuDir, "topology/thread_siblings_list"), pair+"\n")
				// L1d, L1i, L2 Unified, L3 Unified
				writeFile(t, filepath.Join(cpuDir, "cache/index0/level"), "1\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index0/type"), "Data\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index0/size"), "32K\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index0/shared_cpu_list"), pair+"\n")

				writeFile(t, filepath.Join(cpuDir, "cache/index1/level"), "1\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index1/type"), "Instruction\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index1/size"), "32K\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index1/shared_cpu_list"), pair+"\n")

				writeFile(t, filepath.Join(cpuDir, "cache/index2/level"), "2\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index2/type"), "Unified\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index2/size"), "512K\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index2/shared_cpu_list"), pair+"\n")

				writeFile(t, filepath.Join(cpuDir, "cache/index3/level"), "3\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index3/type"), "Unified\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index3/size"), ccd.sizeStr+"\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index3/shared_cpu_list"), l3Shared+"\n")

				// Instruction cache at a higher level must be ignored.
				writeFile(t, filepath.Join(cpuDir, "cache/index4/level"), "4\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index4/type"), "Instruction\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index4/size"), "64M\n")
				writeFile(t, filepath.Join(cpuDir, "cache/index4/shared_cpu_list"), "0-63\n")
			}
		}
	}
}

func TestSysReaderEPYCMultiCCDTopology(t *testing.T) {
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	procDir := filepath.Join(root, "proc")
	writeFakeEPYCSysfs(t, sys)
	writeFile(t, filepath.Join(procDir, "self/status"), "Cpus_allowed_list:\t0-63\nMems_allowed_list:\t0-1\n")

	r := sysReader{
		sysRoot:       sys,
		procRoot:      procDir,
		probeSyscalls: func([]uint32) (bool, string, bool, string) { return true, "", true, "" },
	}
	topo := r.probeTopology()
	if len(topo.GetNodes()) != 2 {
		t.Fatalf("got %d nodes, want 2", len(topo.GetNodes()))
	}

	n0 := topo.GetNodes()[0]
	if len(n0.GetCacheDomains()) != 2 {
		t.Fatalf("node0 got %d cache domains, want 2", len(n0.GetCacheDomains()))
	}
	if d := n0.GetCacheDomains()[0]; d.GetId() != 0 || d.GetSizeBytes() != 32<<20 || FormatList(d.GetCpus()) != "0-7,32-39" || FormatList(d.GetPhysicalCpus()) != "0-7" {
		t.Fatalf("node0 ccd0 = %+v", d)
	}
	if d := n0.GetCacheDomains()[1]; d.GetId() != 1 || d.GetSizeBytes() != 32<<20 || FormatList(d.GetCpus()) != "8-15,40-47" || FormatList(d.GetPhysicalCpus()) != "8-15" {
		t.Fatalf("node0 ccd1 = %+v", d)
	}

	n1 := topo.GetNodes()[1]
	if len(n1.GetCacheDomains()) != 2 {
		t.Fatalf("node1 got %d cache domains, want 2", len(n1.GetCacheDomains()))
	}
	if d := n1.GetCacheDomains()[0]; d.GetId() != 0 || d.GetSizeBytes() != 32<<20 || FormatList(d.GetCpus()) != "16-23,48-55" || FormatList(d.GetPhysicalCpus()) != "16-23" {
		t.Fatalf("node1 ccd0 = %+v", d)
	}
	if d := n1.GetCacheDomains()[1]; d.GetId() != 1 || d.GetSizeBytes() != 32<<20 || FormatList(d.GetCpus()) != "24-31,56-63" || FormatList(d.GetPhysicalCpus()) != "24-31" {
		t.Fatalf("node1 ccd1 = %+v", d)
	}

	// Container cpuset removes node0's first CCD completely, drops CPU 8 (keeping its SMT sibling 40),
	// and partially restricts both CCDs on node1.
	writeFile(t, filepath.Join(procDir, "self/status"), "Cpus_allowed_list:\t9-11,40-43,16-19,48-51,24-25\nMems_allowed_list:\t0-1\n")
	restricted := r.probeTopology()

	rn0 := restricted.GetNodes()[0]
	if len(rn0.GetCacheDomains()) != 1 {
		t.Fatalf("restricted node0 got %d cache domains, want 1", len(rn0.GetCacheDomains()))
	}
	if d := rn0.GetCacheDomains()[0]; d.GetId() != 0 || FormatList(d.GetCpus()) != "9-11,40-43" || FormatList(d.GetPhysicalCpus()) != "9-11,40" {
		t.Fatalf("restricted node0 ccd0 = %+v", d)
	}

	rn1 := restricted.GetNodes()[1]
	if len(rn1.GetCacheDomains()) != 2 {
		t.Fatalf("restricted node1 got %d cache domains, want 2", len(rn1.GetCacheDomains()))
	}
	if d := rn1.GetCacheDomains()[0]; d.GetId() != 0 || FormatList(d.GetCpus()) != "16-19,48-51" || FormatList(d.GetPhysicalCpus()) != "16-19" {
		t.Fatalf("restricted node1 ccd0 = %+v", d)
	}
	if d := rn1.GetCacheDomains()[1]; d.GetId() != 1 || FormatList(d.GetCpus()) != "24-25" || FormatList(d.GetPhysicalCpus()) != "24-25" {
		t.Fatalf("restricted node1 ccd1 = %+v", d)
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

func TestMeminfoAvailableDistancesCompactAndPCIeTopology(t *testing.T) {
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	procDir := filepath.Join(root, "proc")

	writeFile(t, filepath.Join(sys, "devices/system/cpu/online"), "0-7\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/online"), "0-1\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/cpulist"), "0-3\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/distance"), "10 21\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node0/meminfo"), strings.Join([]string{
		"Node 0 MemTotal:       134217728 kB",
		"Node 0 MemFree:         33554432 kB",
		"Node 0 Active(file):    20971520 kB",
		"Node 0 Inactive(file):  10485760 kB",
		"Node 0 SReclaimable:     2097152 kB",
		"Node 0 FilePages:       31457280 kB",
	}, "\n")+"\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/cpulist"), "4-7\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/distance"), "21 10\n")
	writeFile(t, filepath.Join(sys, "devices/system/node/node1/meminfo"), "Node 1 MemTotal:       67108864 kB\nNode 1 MemFree:        67108864 kB\nNode 1 Active(file):   10485760 kB\n")
	writeFile(t, filepath.Join(procDir, "self/status"), "Cpus_allowed_list:\t0-7\nMems_allowed_list:\t0-1\n")

	// Synthetic PCIe device under a real sysfs-like path with link speed/width & local_cpulist.
	realDev := filepath.Join(sys, "devices/pci0000:80/0000:80:01.1/0000:81:00.0")
	writeFile(t, filepath.Join(realDev, "local_cpulist"), "4-7\n")
	writeFile(t, filepath.Join(realDev, "current_link_speed"), "2.5 GT/s PCIe\n")
	writeFile(t, filepath.Join(realDev, "current_link_width"), "16\n")
	writeFile(t, filepath.Join(realDev, "max_link_speed"), "32.0 GT/s PCIe\n")
	writeFile(t, filepath.Join(realDev, "max_link_width"), "16\n")
	if err := os.MkdirAll(filepath.Join(sys, "bus/pci/devices"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDev, filepath.Join(sys, "bus/pci/devices/0000:81:00.0")); err != nil {
		t.Fatal(err)
	}

	r := sysReader{
		sysRoot:       sys,
		procRoot:      procDir,
		probeSyscalls: func([]uint32) (bool, string, bool, string) { return true, "", true, "" },
	}
	topo := r.probeTopology()
	if topo.GetAllowedNodesRange() != "0-1" || topo.GetAllowedCpusRange() != "0-7" || topo.GetTotalCpus() != 8 || topo.GetTotalPhysicalCpus() != 8 {
		t.Fatalf("unexpected topology summary: %+v", topo)
	}
	n0 := topo.GetNodes()[0]
	wantAvail := uint64(33554432+20971520+10485760+2097152) << 10
	if n0.GetMemoryAvailableBytes() != wantAvail {
		t.Fatalf("node0 MemoryAvailableBytes = %d, want %d", n0.GetMemoryAvailableBytes(), wantAvail)
	}
	if n0.GetMemoryFileCacheBytes() != 31457280<<10 {
		t.Fatalf("node0 MemoryFileCacheBytes = %d, want %d", n0.GetMemoryFileCacheBytes(), uint64(31457280<<10))
	}
	if len(n0.GetDistances()) != 2 || n0.GetDistances()[0] != 10 || n0.GetDistances()[1] != 21 {
		t.Fatalf("node0 distances = %v, want [10 21]", n0.GetDistances())
	}
	if n0.GetCpusRange() != "0-3" || n0.GetCpuCount() != 4 {
		t.Fatalf("node0 compact ranges = %q count=%d", n0.GetCpusRange(), n0.GetCpuCount())
	}
	// Node 1 available must clamp to MemTotal.
	if n1 := topo.GetNodes()[1]; n1.GetMemoryAvailableBytes() != n1.GetMemoryTotalBytes() {
		t.Fatalf("node1 MemoryAvailableBytes = %d, want clamped to %d", n1.GetMemoryAvailableBytes(), n1.GetMemoryTotalBytes())
	}

	if got := r.pciLocalCPUList("00000000:81:00.0"); got != "4-7" {
		t.Fatalf("pciLocalCPUList = %q, want 4-7", got)
	}
	rootComplex, pciPath := r.pciRootComplex("0000:81:00.0")
	if rootComplex != "pci0000:80" || !strings.Contains(pciPath, "0000:80:01.1/0000:81:00.0") {
		t.Fatalf("pciRootComplex = (%q, %q)", rootComplex, pciPath)
	}
	link, ok := r.pciLinkInfo("0000:81:00.0")
	if !ok || link.CurrentGen != 1 || link.CurrentWidth != 16 || link.MaxGen != 5 || link.MaxWidth != 16 {
		t.Fatalf("pciLinkInfo = (%+v, %v), want Gen1/x16 max Gen5/x16", link, ok)
	}

	// Verify GT/s -> PCIe generation mapping across all gens.
	for _, tc := range []struct {
		raw  string
		want uint32
	}{
		{"2.5 GT/s PCIe", 1},
		{"5.0 GT/s PCIe", 2},
		{"8.0 GT/s PCIe", 3},
		{"16.0 GT/s PCIe", 4},
		{"32.0 GT/s PCIe", 5},
		{"64.0 GT/s PCIe", 6},
		{"Unknown", 0},
	} {
		if got := ParsePCIeSpeedGen(tc.raw); got != tc.want {
			t.Errorf("ParsePCIeSpeedGen(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}

	// CompactReport compresses target_cpus while retaining range strings and node/cache domain IDs.
	rep := CompactReport(&v1.AffinityReport{
		TargetNodes:        []uint32{0},
		TargetCacheDomains: []uint32{0, 1},
		TargetCpus:         []uint32{0, 1, 2, 3, 8, 9},
	})
	if len(rep.GetTargetCpus()) != 0 {
		t.Fatalf("expected CompactReport to clear TargetCpus, got %v", rep.GetTargetCpus())
	}
	if rep.GetTargetCpusRange() != "0-3,8-9" || rep.GetTargetNodesRange() != "0" || rep.GetTargetCacheDomainsRange() != "0-1" {
		t.Fatalf("unexpected CompactReport ranges: %+v", rep)
	}
	if len(rep.GetTargetCacheDomains()) != 2 {
		t.Fatalf("expected TargetCacheDomains preserved, got %v", rep.GetTargetCacheDomains())
	}
}

func TestSysReaderCgroupV2CPUQuota(t *testing.T) {
	setup := func(t *testing.T, allowedCPUs, selfCgroup string, files map[string]string) *v1.NumaTopology {
		t.Helper()
		root := t.TempDir()
		sys := filepath.Join(root, "sys")
		procDir := filepath.Join(root, "proc")
		cgDir := filepath.Join(root, "cgroup")

		writeFile(t, filepath.Join(sys, "devices/system/cpu/online"), allowedCPUs+"\n")
		writeFile(t, filepath.Join(sys, "devices/system/node/online"), "0\n")
		writeFile(t, filepath.Join(sys, "devices/system/node/node0/cpulist"), allowedCPUs+"\n")
		writeFile(t, filepath.Join(procDir, "self/status"), "Cpus_allowed_list:\t"+allowedCPUs+"\nMems_allowed_list:\t0\n")
		if selfCgroup != "" {
			writeFile(t, filepath.Join(procDir, "self/cgroup"), selfCgroup)
		}
		for rel, content := range files {
			writeFile(t, filepath.Join(cgDir, rel), content)
		}
		r := sysReader{
			sysRoot:       sys,
			procRoot:      procDir,
			cgroupRoot:    cgDir,
			probeSyscalls: func([]uint32) (bool, string, bool, string) { return true, "", true, "" },
		}
		return r.probeTopology()
	}

	cases := []struct {
		name      string
		allowed   string
		cgroup    string
		files     map[string]string
		wantQuota float64
		wantEff   uint32
	}{
		{
			name:    "unlimited max",
			allowed: "0-7",
			cgroup:  "0::/app\n",
			files:   map[string]string{"app/cpu.max": "max 100000\n"},
		},
		{
			name:      "exact integer quota",
			allowed:   "0-7",
			cgroup:    "0::/app\n",
			files:     map[string]string{"app/cpu.max": "400000 100000\n"},
			wantQuota: 4.0,
			wantEff:   4,
		},
		{
			name:      "fractional quota rounds up",
			allowed:   "0-7",
			cgroup:    "0::/app\n",
			files:     map[string]string{"app/cpu.max": "250000 100000\n"},
			wantQuota: 2.5,
			wantEff:   3,
		},
		{
			name:      "sub-core quota clamps to minimum 1",
			allowed:   "0-7",
			cgroup:    "0::/app\n",
			files:     map[string]string{"app/cpu.max": "25000 100000\n"},
			wantQuota: 0.25,
			wantEff:   1,
		},
		{
			name:      "nested cgroup picks tightest ancestor",
			allowed:   "0-7",
			cgroup:    "0::/parent/child/leaf\n",
			files:     map[string]string{"parent/cpu.max": "200000 100000\n", "parent/child/cpu.max": "500000 100000\n", "parent/child/leaf/cpu.max": "max 100000\n"},
			wantQuota: 2.0,
			wantEff:   2,
		},
		{
			name:      "quota larger than allowed cpus clamps effective count",
			allowed:   "0-3",
			cgroup:    "0::/app\n",
			files:     map[string]string{"app/cpu.max": "1200000 100000\n"},
			wantQuota: 12.0,
			wantEff:   4,
		},
		{
			name:    "malformed cpu.max ignored",
			allowed: "0-7",
			cgroup:  "0::/app\n",
			files:   map[string]string{"app/cpu.max": "bad 100000\n"},
		},
		{
			name:    "zero period ignored",
			allowed: "0-7",
			cgroup:  "0::/app\n",
			files:   map[string]string{"app/cpu.max": "200000 0\n"},
		},
		{
			name:      "malformed child falls back to valid parent",
			allowed:   "0-7",
			cgroup:    "0::/parent/child\n",
			files:     map[string]string{"parent/cpu.max": "300000 100000\n", "parent/child/cpu.max": "oops\n"},
			wantQuota: 3.0,
			wantEff:   3,
		},
		{
			name:    "v1-only cgroup file ignored",
			allowed: "0-7",
			cgroup:  "1:cpu:/app\n",
			files:   map[string]string{"app/cpu.max": "200000 100000\n"},
		},
		{
			name:    "root cgroup unlimited",
			allowed: "0-7",
			cgroup:  "0::/\n",
			files:   map[string]string{"cpu.max": "max 100000\n"},
		},
		{
			name:      "path traversal stays inside cgroupRoot",
			allowed:   "0-7",
			cgroup:    "0::/../../etc\n",
			files:     map[string]string{"cpu.max": "300000 100000\n"},
			wantQuota: 3.0,
			wantEff:   3,
		},
		{
			name:      "trailing spaces on cgroup line",
			allowed:   "0-7",
			cgroup:    "0::/app   \n",
			files:     map[string]string{"app/cpu.max": "300000 100000\n"},
			wantQuota: 3.0,
			wantEff:   3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			topo := setup(t, tc.allowed, tc.cgroup, tc.files)
			if topo.GetCgroupCpuQuota() != tc.wantQuota {
				t.Fatalf("CgroupCpuQuota = %v, want %v", topo.GetCgroupCpuQuota(), tc.wantQuota)
			}
			if topo.GetCgroupEffectiveCpus() != tc.wantEff {
				t.Fatalf("CgroupEffectiveCpus = %d, want %d", topo.GetCgroupEffectiveCpus(), tc.wantEff)
			}
		})
	}

	t.Run("empty cgroupRoot disables cgroup lookup", func(t *testing.T) {
		root := t.TempDir()
		sys := filepath.Join(root, "sys")
		procDir := filepath.Join(root, "proc")
		writeFile(t, filepath.Join(sys, "devices/system/cpu/online"), "0-7\n")
		writeFile(t, filepath.Join(sys, "devices/system/node/online"), "0\n")
		writeFile(t, filepath.Join(sys, "devices/system/node/node0/cpulist"), "0-7\n")
		writeFile(t, filepath.Join(procDir, "self/status"), "Cpus_allowed_list:\t0-7\nMems_allowed_list:\t0\n")
		writeFile(t, filepath.Join(procDir, "self/cgroup"), "0::/\n")
		r := sysReader{
			sysRoot:       sys,
			procRoot:      procDir,
			probeSyscalls: func([]uint32) (bool, string, bool, string) { return true, "", true, "" },
		}
		topo := r.probeTopology()
		if topo.GetCgroupCpuQuota() != 0 || topo.GetCgroupEffectiveCpus() != 0 {
			t.Fatalf("got quota=%v eff=%d, want 0/0", topo.GetCgroupCpuQuota(), topo.GetCgroupEffectiveCpus())
		}
	})
}
