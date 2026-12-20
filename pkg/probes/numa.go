package probes

import (
	"context"
	"fmt"
	"strconv"

	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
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

// attachPCINumaNodes reads /sys/bus/pci/devices/<bdf>/numa_node for each device with a PCI bus ID.
func attachPCINumaNodes(devices []*v1.Device) {
	for _, d := range devices {
		if d.GetFacts()["numa_node"] != "" {
			continue
		}
		bus := d.GetFacts()["pci_bus_id"]
		if bus == "" {
			continue
		}
		if node, ok := affinity.PCINumaNode(bus); ok {
			if d.Facts == nil {
				d.Facts = map[string]string{}
			}
			d.Facts["numa_node"] = strconv.Itoa(node)
		}
	}
}
