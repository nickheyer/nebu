package probes

import (
	"context"
	"fmt"
	"strconv"

	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// NUMA topology, physical CPU cores, cpuset bounds, and container placement syscall permissions.
type numaTopology struct{}

func (numaTopology) ID() string          { return "numa" }
func (numaTopology) Description() string { return "NUMA topology and process placement permissions" }
func (numaTopology) Runs(os, _ string) bool {
	return os == "linux"
}

func (numaTopology) Run(context.Context) host.Result {
	topo := affinity.ProbeTopology()
	if topo == nil || len(topo.GetNodes()) == 0 {
		return skipped("no NUMA topology found")
	}
	res := found(nil, nil, nil, formatNumaDetail(topo))
	res.Numa = topo
	return res
}

func formatNumaDetail(topo *v1.NumaTopology) string {
	var cpus, physical, cacheDomains int
	for _, n := range topo.GetNodes() {
		cpus += len(n.GetCpus())
		physical += len(n.GetPhysicalCpus())
		cacheDomains += len(n.GetCacheDomains())
	}
	memStatus := "mempolicy permitted"
	if !topo.GetMemoryPolicyPermitted() {
		memStatus = "mempolicy blocked: " + topo.GetMemoryPolicyError()
	}
	if cacheDomains > 0 {
		return fmt.Sprintf("%d nodes, %d CCDs, %d CPUs (%d physical), %s", len(topo.GetNodes()), cacheDomains, cpus, physical, memStatus)
	}
	return fmt.Sprintf("%d nodes, %d CPUs (%d physical), %s", len(topo.GetNodes()), cpus, physical, memStatus)
}

// attachPCITopology enriches PCIe devices with sysfs NUMA node, local CPU range,
// PCIe root complex, and link speed facts and returns corresponding GpuTopology entries.
func attachPCITopology(devices []*v1.Device) []*v1.GpuTopology {
	var topo []*v1.GpuTopology
	for _, d := range devices {
		bus := d.GetFacts()["pci_bus_id"]
		if bus == "" {
			continue
		}
		if d.Facts == nil {
			d.Facts = map[string]string{}
		}
		numaNode := int32(-1)
		if raw := d.Facts["numa_node"]; raw != "" {
			if n, err := strconv.Atoi(raw); err == nil {
				numaNode = int32(n)
			}
		} else if node, ok := affinity.PCINumaNode(bus); ok {
			d.Facts["numa_node"] = strconv.Itoa(node)
			numaNode = int32(node)
		}
		localCPUs := affinity.PCILocalCPUList(bus)
		if localCPUs != "" && d.Facts["local_cpus"] == "" {
			d.Facts["local_cpus"] = localCPUs
		}
		rootComplex, pciePath := affinity.PCIRootComplex(bus)
		if rootComplex != "" && d.Facts["pcie_root_complex"] == "" {
			d.Facts["pcie_root_complex"] = rootComplex
		}
		if d.Facts["pcie_gen"] == "" || d.Facts["pcie_max_gen"] == "" || d.Facts["pcie_width"] == "" || d.Facts["pcie_max_width"] == "" {
			if link, ok := affinity.PCILinkInfo(bus); ok {
				if link.CurrentGen > 0 && d.Facts["pcie_gen"] == "" {
					d.Facts["pcie_gen"] = strconv.FormatUint(uint64(link.CurrentGen), 10)
				}
				if link.CurrentWidth > 0 && d.Facts["pcie_width"] == "" {
					d.Facts["pcie_width"] = strconv.FormatUint(uint64(link.CurrentWidth), 10)
				}
				if link.MaxGen > 0 && d.Facts["pcie_max_gen"] == "" {
					d.Facts["pcie_max_gen"] = strconv.FormatUint(uint64(link.MaxGen), 10)
				}
				if link.MaxWidth > 0 && d.Facts["pcie_max_width"] == "" {
					d.Facts["pcie_max_width"] = strconv.FormatUint(uint64(link.MaxWidth), 10)
				}
			}
		}
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			topo = append(topo, &v1.GpuTopology{
				DeviceId:        d.GetId(),
				PciBusId:        affinity.NormalizePCIBusID(bus),
				NumaNode:        numaNode,
				LocalCpusRange:  localCPUs,
				PcieRootComplex: rootComplex,
				PciePath:        pciePath,
			})
		}
	}
	return topo
}
