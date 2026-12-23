package host

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// ErrInvalidField reports an unrecognized field name passed to [SelectProfileFields].
var ErrInvalidField = errors.New("invalid profile field")

var validProfileFields = []string{
	"devices",
	"facts",
	"gpu_topology",
	"memory",
	"numa",
	"pools",
	"probes",
	"processes",
	"storage",
	"telemetry",
}

// CompactProfile returns a copy of p with verbose per-CPU integer arrays, individual
// DIMM records, CPU ISA flag strings, and raw probe entries stripped while retaining
// compressed range strings, counts, and subsystem summaries.
func CompactProfile(p *v1.HostProfile) *v1.HostProfile {
	if p == nil {
		return nil
	}
	out := proto.Clone(p).(*v1.HostProfile)
	out.Probes = nil
	for _, d := range out.GetDevices() {
		delete(d.GetFacts(), "flags")
	}
	if numa := out.GetNuma(); numa != nil {
		affinity.PopulateTopologySummaries(numa)
		numa.AllowedNodes = nil
		numa.AllowedCpus = nil
		for _, n := range numa.GetNodes() {
			n.Cpus = nil
			n.PhysicalCpus = nil
			for _, dom := range n.GetCacheDomains() {
				dom.Cpus = nil
				dom.PhysicalCpus = nil
			}
		}
	}
	if mem := out.GetMemory(); mem != nil {
		mem.Dimms = nil
	}
	return out
}

// SelectProfileFields returns a copy of p keeping base host identity fields and only
// the top-level sections named in fields. When fields is empty, p is returned unchanged.
func SelectProfileFields(p *v1.HostProfile, fields []string) (*v1.HostProfile, error) {
	if p == nil || len(fields) == 0 {
		return p, nil
	}
	want := make(map[string]bool, len(fields))
	for _, raw := range fields {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if !slices.Contains(validProfileFields, name) {
			return nil, fmt.Errorf("%w %q (valid: %s)", ErrInvalidField, raw, strings.Join(validProfileFields, ", "))
		}
		want[name] = true
	}
	if len(want) == 0 {
		return p, nil
	}
	out := &v1.HostProfile{
		Hostname: p.GetHostname(),
		Os:       p.GetOs(),
		Arch:     p.GetArch(),
		ProbedAt: p.GetProbedAt(),
		Home:     p.GetHome(),
	}
	if want["devices"] {
		for _, d := range p.GetDevices() {
			out.Devices = append(out.Devices, proto.Clone(d).(*v1.Device))
		}
	}
	if want["pools"] {
		for _, pl := range p.GetPools() {
			out.Pools = append(out.Pools, proto.Clone(pl).(*v1.MemoryPool))
		}
	}
	if want["storage"] {
		for _, st := range p.GetStorage() {
			out.Storage = append(out.Storage, proto.Clone(st).(*v1.Storage))
		}
	}
	if want["facts"] && len(p.GetFacts()) > 0 {
		out.Facts = make(map[string]string, len(p.GetFacts()))
		for k, v := range p.GetFacts() {
			out.Facts[k] = v
		}
	}
	if want["probes"] {
		for _, pr := range p.GetProbes() {
			out.Probes = append(out.Probes, proto.Clone(pr).(*v1.ProbeResult))
		}
	}
	if want["processes"] {
		for _, pu := range p.GetProcesses() {
			out.Processes = append(out.Processes, proto.Clone(pu).(*v1.ProcessUse))
		}
	}
	if want["numa"] && p.GetNuma() != nil {
		out.Numa = proto.Clone(p.GetNuma()).(*v1.NumaTopology)
	}
	if want["memory"] && p.GetMemory() != nil {
		out.Memory = proto.Clone(p.GetMemory()).(*v1.MemorySubsystem)
	}
	if want["gpu_topology"] {
		for _, g := range p.GetGpuTopology() {
			out.GpuTopology = append(out.GpuTopology, proto.Clone(g).(*v1.GpuTopology))
		}
	}
	if want["telemetry"] && p.GetTelemetry() != nil {
		out.Telemetry = proto.Clone(p.GetTelemetry()).(*v1.TelemetryCapabilities)
	}
	return out, nil
}
