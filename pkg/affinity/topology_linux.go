//go:build linux

package affinity

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// ProbeTopology reads the host's NUMA nodes, physical core topology, cpuset limits,
// and container syscall permissions from sysfs, procfs, and live syscall checks.
func ProbeTopology() *v1.NumaTopology {
	return defaultSysReader().probeTopology()
}

// PCINumaNode returns the PCIe NUMA node reported by sysfs for pciBusID.
// A returned node of -1 indicates the kernel/firmware reports no specific NUMA affinity.
func PCINumaNode(pciBusID string) (int, bool) {
	return defaultSysReader().pciNumaNode(pciBusID)
}

type sysReader struct {
	sysRoot       string
	procRoot      string
	probeSyscalls func(allowedNodes []uint32) (cpuOK bool, cpuErr string, memOK bool, memErr string)
}

func defaultSysReader() sysReader {
	return sysReader{
		sysRoot:       "/sys",
		procRoot:      "/proc",
		probeSyscalls: probeSyscalls,
	}
}

func (r sysReader) pciNumaNode(pciBusID string) (int, bool) {
	norm := NormalizePCIBusID(pciBusID)
	if norm == "" {
		return 0, false
	}
	data, err := os.ReadFile(filepath.Join(r.sysRoot, "bus", "pci", "devices", norm, "numa_node"))
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return n, true
}

func (r sysReader) probeTopology() *v1.NumaTopology {
	allowedCPUs, allowedNodes := r.readSelfStatus()
	onlineCPUs := r.readCPUOnline()
	if len(allowedCPUs) == 0 {
		allowedCPUs = onlineCPUs
	} else if len(onlineCPUs) > 0 {
		allowedCPUs = intersect(allowedCPUs, onlineCPUs)
	}

	nodeIDs := r.readOnlineNodes()
	if len(nodeIDs) == 0 && len(allowedCPUs) > 0 {
		// Kernels without /sys/devices/system/node still expose a single logical node 0.
		nodeIDs = []uint32{0}
	}
	if len(allowedNodes) == 0 {
		allowedNodes = slices.Clone(nodeIDs)
	}

	allowedSet := toSet(allowedCPUs)
	nodes := make([]*v1.NumaNode, 0, len(nodeIDs))
	for _, id := range nodeIDs {
		cpus := r.readNodeCPUs(id)
		if len(cpus) == 0 && len(nodeIDs) == 1 {
			cpus = slices.Clone(allowedCPUs)
		} else if len(allowedSet) > 0 {
			cpus = filterSet(cpus, allowedSet)
		}
		phys := r.physicalCPUs(cpus)
		total, free := r.readNodeMeminfo(id)
		nodes = append(nodes, &v1.NumaNode{
			Id:               id,
			Cpus:             cpus,
			PhysicalCpus:     phys,
			MemoryTotalBytes: total,
			MemoryFreeBytes:  free,
		})
	}

	cpuOK, cpuErr, memOK, memErr := r.probeSyscalls(allowedNodes)
	return &v1.NumaTopology{
		Nodes:                 nodes,
		AllowedNodes:          allowedNodes,
		AllowedCpus:           allowedCPUs,
		CpuAffinityPermitted:  cpuOK,
		CpuAffinityError:      cpuErr,
		MemoryPolicyPermitted: memOK,
		MemoryPolicyError:     memErr,
	}
}

func (r sysReader) readSelfStatus() (cpus, nodes []uint32) {
	data, err := os.ReadFile(filepath.Join(r.procRoot, "self", "status"))
	if err != nil {
		return nil, nil
	}
	for _, line := range strings.Split(string(data), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch strings.TrimSpace(key) {
		case "Cpus_allowed_list":
			if parsed, err := ParseList(val); err == nil {
				cpus = parsed
			}
		case "Mems_allowed_list":
			if parsed, err := ParseList(val); err == nil {
				nodes = parsed
			}
		}
	}
	return cpus, nodes
}

func (r sysReader) readCPUOnline() []uint32 {
	data, err := os.ReadFile(filepath.Join(r.sysRoot, "devices", "system", "cpu", "online"))
	if err != nil {
		return nil
	}
	ids, err := ParseList(string(data))
	if err != nil {
		return nil
	}
	return ids
}

func (r sysReader) readOnlineNodes() []uint32 {
	if data, err := os.ReadFile(filepath.Join(r.sysRoot, "devices", "system", "node", "online")); err == nil {
		if ids, err := ParseList(string(data)); err == nil && len(ids) > 0 {
			return ids
		}
	}
	entries, err := os.ReadDir(filepath.Join(r.sysRoot, "devices", "system", "node"))
	if err != nil {
		return nil
	}
	var ids []uint32
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rest, ok := strings.CutPrefix(e.Name(), "node")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(rest, 10, 32)
		if err != nil {
			continue
		}
		ids = append(ids, uint32(n))
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (r sysReader) readNodeCPUs(node uint32) []uint32 {
	path := filepath.Join(r.sysRoot, "devices", "system", "node", fmt.Sprintf("node%d", node), "cpulist")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	ids, err := ParseList(string(data))
	if err != nil {
		return nil
	}
	return ids
}

func (r sysReader) readNodeMeminfo(node uint32) (total, free uint64) {
	path := filepath.Join(r.sysRoot, "devices", "system", "node", fmt.Sprintf("node%d", node), "meminfo")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		_, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch {
		case strings.Contains(line, "MemTotal:"):
			total = kb << 10
		case strings.Contains(line, "MemFree:"):
			free = kb << 10
		}
	}
	return total, free
}

// physicalCPUs selects one logical CPU per physical core from cpus.
func (r sysReader) physicalCPUs(cpus []uint32) []uint32 {
	if len(cpus) == 0 {
		return nil
	}
	inSet := toSet(cpus)
	seenRep := map[uint32]bool{}
	seenCoreKey := map[string]bool{}
	var out []uint32

	for _, cpu := range cpus {
		dir := filepath.Join(r.sysRoot, "devices", "system", "cpu", fmt.Sprintf("cpu%d", cpu), "topology")
		if siblings := r.readSiblings(dir); len(siblings) > 0 {
			rep := cpu
			for _, s := range siblings {
				if inSet[s] && s < rep {
					rep = s
				}
			}
			if !seenRep[rep] {
				seenRep[rep] = true
				out = append(out, rep)
			}
			continue
		}
		pkg, pkgErr := os.ReadFile(filepath.Join(dir, "physical_package_id"))
		core, coreErr := os.ReadFile(filepath.Join(dir, "core_id"))
		if pkgErr == nil && coreErr == nil {
			key := strings.TrimSpace(string(pkg)) + ":" + strings.TrimSpace(string(core))
			if !seenCoreKey[key] {
				seenCoreKey[key] = true
				out = append(out, cpu)
			}
			continue
		}
		if !seenRep[cpu] {
			seenRep[cpu] = true
			out = append(out, cpu)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (r sysReader) readSiblings(topologyDir string) []uint32 {
	for _, name := range []string{"thread_siblings_list", "core_cpus_list"} {
		data, err := os.ReadFile(filepath.Join(topologyDir, name))
		if err != nil {
			continue
		}
		if ids, err := ParseList(string(data)); err == nil && len(ids) > 0 {
			return ids
		}
	}
	return nil
}

func intersect(a, b []uint32) []uint32 {
	return filterSet(a, toSet(b))
}

func filterSet(ids []uint32, allowed map[uint32]bool) []uint32 {
	var out []uint32
	for _, id := range ids {
		if allowed[id] {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
