package affinity

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// Auto selects NUMA nodes from the launch's GPU PCIe locality.
	Auto = "auto"

	// LocalRatioThreshold is the minimum fraction of resident memory on target
	// NUMA nodes required to mark memory locality achieved.
	LocalRatioThreshold = 0.95

	// interleaveMinBytes avoids flagging interleave skew on tiny processes that
	// have not allocated enough pages to spread across nodes.
	interleaveMinBytes = 16 << 20

	// interleaveMaxSkew is the maximum excess over an even 1/N split allowed
	// before reporting an unbalanced interleave distribution.
	interleaveMaxSkew = 0.35
)

// ErrAffinity reports an invalid or unachievable process affinity configuration.
var ErrAffinity = errors.New("invalid affinity")

// Plan holds resolved CPU, cache domain, and NUMA memory targets for one process launch.
type Plan struct {
	Requested          *v1.Affinity
	TargetNodes        []uint32
	TargetCPUs         []uint32
	TargetCacheDomains []uint32
	MemoryPolicy       v1.MemoryPolicy
	ApplyCPU           bool
	ApplyMemory        bool
	Strict             bool
	Warnings           []string
}

// Applied reports which pre-exec placement controls succeeded when starting a process.
type Applied struct {
	CPU      bool
	Memory   bool
	Warnings []string
}

// Observed holds post-launch CPU affinity and NUMA memory measurements read from procfs.
type Observed struct {
	CPUs         string
	MemoryPolicy string
	MemoryNodes  []*v1.NumaMemory
	Warnings     []string
}

// PCILink holds current and maximum PCIe link generation and lane width for a PCI device.
type PCILink struct {
	CurrentGen   uint32
	CurrentWidth uint32
	MaxGen       uint32
	MaxWidth     uint32
}

// Enabled reports whether a requests any process-level CPU or NUMA memory placement.
func Enabled(a *v1.Affinity) bool {
	if a == nil {
		return false
	}
	node := strings.TrimSpace(a.GetNumaNode())
	explicitNode := node != "" && !strings.EqualFold(node, Auto)
	return a.GetCpuPolicy() != v1.CpuPolicy_CPU_POLICY_UNSPECIFIED ||
		a.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED ||
		a.GetPhysicalCoresOnly() ||
		explicitNode ||
		strings.TrimSpace(a.GetCacheDomains()) != ""
}

// Normalize returns a canonical copy of a, or nil when no placement is requested.
func Normalize(a *v1.Affinity) *v1.Affinity {
	if !Enabled(a) {
		return nil
	}
	out := proto.Clone(a).(*v1.Affinity)
	node := strings.TrimSpace(out.GetNumaNode())
	switch {
	case node == "":
		out.NumaNode = ""
	case strings.EqualFold(node, Auto):
		out.NumaNode = Auto
	default:
		if ids, err := ParseList(node); err == nil {
			out.NumaNode = FormatList(ids)
		} else {
			out.NumaNode = node
		}
	}
	ccd := strings.TrimSpace(out.GetCacheDomains())
	if ccd == "" {
		out.CacheDomains = ""
	} else if ids, err := ParseList(ccd); err == nil {
		out.CacheDomains = FormatList(ids)
	} else {
		out.CacheDomains = ccd
	}
	return out
}

// Validate checks a for invalid enum values or malformed NUMA node or cache domain syntax.
func Validate(a *v1.Affinity) error {
	if a == nil {
		return nil
	}
	switch a.GetCpuPolicy() {
	case v1.CpuPolicy_CPU_POLICY_UNSPECIFIED,
		v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
		v1.CpuPolicy_CPU_POLICY_ALL:
	default:
		return fmt.Errorf("%w: unknown cpu_policy %d", ErrAffinity, a.GetCpuPolicy())
	}
	switch a.GetMemoryPolicy() {
	case v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED,
		v1.MemoryPolicy_MEMORY_POLICY_BIND,
		v1.MemoryPolicy_MEMORY_POLICY_PREFERRED,
		v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE:
	default:
		return fmt.Errorf("%w: unknown memory_policy %d", ErrAffinity, a.GetMemoryPolicy())
	}
	node := strings.TrimSpace(a.GetNumaNode())
	if node != "" && !strings.EqualFold(node, Auto) {
		if _, err := ParseList(node); err != nil {
			return fmt.Errorf("%w: numa_node %q: %v", ErrAffinity, a.GetNumaNode(), err)
		}
	}
	if ccd := strings.TrimSpace(a.GetCacheDomains()); ccd != "" {
		if _, err := ParseList(ccd); err != nil {
			return fmt.Errorf("%w: cache_domains %q: %v", ErrAffinity, a.GetCacheDomains(), err)
		}
	}
	return nil
}

// Resolve computes the concrete CPU and NUMA node targets for one launch process
// given the slot's affinity policy, the host's NUMA topology, and the process's devices.
func Resolve(req *v1.Affinity, topo *v1.NumaTopology, devices []*v1.Device) (*Plan, error) {
	if !Enabled(req) {
		return nil, nil
	}
	if err := Validate(req); err != nil {
		return nil, err
	}
	req = Normalize(req)
	plan := &Plan{
		Requested: req,
		Strict:    req.GetStrict(),
	}
	warnOrFail := func(msg string) error {
		plan.Warnings = append(plan.Warnings, msg)
		if plan.Strict {
			return fmt.Errorf("%w: %s", ErrAffinity, msg)
		}
		return nil
	}
	if topo == nil || len(topo.GetNodes()) == 0 {
		if err := warnOrFail("host NUMA topology is unavailable on this platform"); err != nil {
			return nil, err
		}
		return plan, nil
	}

	nodeMap := make(map[uint32]*v1.NumaNode, len(topo.GetNodes()))
	for _, n := range topo.GetNodes() {
		nodeMap[n.GetId()] = n
	}

	nodeSpec := strings.TrimSpace(req.GetNumaNode())
	explicitNode := nodeSpec != "" && !strings.EqualFold(nodeSpec, Auto)
	cacheSpec := strings.TrimSpace(req.GetCacheDomains())
	hasCacheDomains := cacheSpec != ""
	wantNodes := explicitNode ||
		req.GetCpuPolicy() == v1.CpuPolicy_CPU_POLICY_GPU_LOCAL ||
		req.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED

	if wantNodes {
		nodes, err := resolveNodes(nodeSpec, explicitNode, topo, nodeMap, devices, warnOrFail)
		if err != nil {
			return nil, err
		}
		plan.TargetNodes = nodes
	} else if hasCacheDomains && req.GetCpuPolicy() == v1.CpuPolicy_CPU_POLICY_UNSPECIFIED && hasGPUDevices(devices) {
		nodes, _ := resolveNodes(nodeSpec, false, topo, nodeMap, devices, func(string) error { return nil })
		plan.TargetNodes = nodes
	}

	cpuPolicy := effectiveCPUPolicy(req, explicitNode, len(plan.TargetNodes) > 0)
	if cpuPolicy != v1.CpuPolicy_CPU_POLICY_UNSPECIFIED {
		cpus, targetDomains, err := selectCPUs(cpuPolicy, req.GetPhysicalCoresOnly(), cacheSpec, plan.TargetNodes, topo, nodeMap, warnOrFail)
		if err != nil {
			return nil, err
		}
		plan.TargetCacheDomains = targetDomains
		if len(cpus) == 0 {
			if err := warnOrFail("no usable CPUs resolved for requested placement"); err != nil {
				return nil, err
			}
		} else {
			plan.TargetCPUs = cpus
			if !topo.GetCpuAffinityPermitted() {
				msg := "CPU affinity is not permitted in this environment"
				if detail := topo.GetCpuAffinityError(); detail != "" {
					msg += ": " + detail
				}
				if err := warnOrFail(msg); err != nil {
					return nil, err
				}
			} else {
				plan.ApplyCPU = true
			}
		}
	}

	if mp := req.GetMemoryPolicy(); mp != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED {
		if len(plan.TargetNodes) == 0 {
			if err := warnOrFail("no target NUMA node resolved for memory policy " + FormatMemoryPolicy(mp)); err != nil {
				return nil, err
			}
		} else if !topo.GetMemoryPolicyPermitted() {
			msg := "NUMA memory policy is not permitted in this environment"
			if detail := topo.GetMemoryPolicyError(); detail != "" {
				msg += ": " + detail
			}
			if err := warnOrFail(msg); err != nil {
				return nil, err
			}
		} else {
			plan.MemoryPolicy = mp
			plan.ApplyMemory = true
		}
	}

	return plan, nil
}

// Evaluate compares post-launch measurements against plan and builds the instance report.
func Evaluate(plan *Plan, applied Applied, obs Observed) *v1.AffinityReport {
	if plan == nil {
		return nil
	}
	report := &v1.AffinityReport{
		Requested:               proto.Clone(plan.Requested).(*v1.Affinity),
		TargetNodes:             slices.Clone(plan.TargetNodes),
		TargetCpus:              slices.Clone(plan.TargetCPUs),
		TargetCacheDomains:      slices.Clone(plan.TargetCacheDomains),
		TargetNodesRange:        FormatList(plan.TargetNodes),
		TargetCpusRange:         FormatList(plan.TargetCPUs),
		TargetCacheDomainsRange: FormatList(plan.TargetCacheDomains),
		CpuAffinityApplied:      applied.CPU,
		MemoryPolicyApplied:     applied.Memory,
		ObservedCpus:            obs.CPUs,
		ObservedMemoryPolicy:    obs.MemoryPolicy,
		MemoryNodes:             obs.MemoryNodes,
	}
	report.Warnings = append(report.Warnings, plan.Warnings...)
	report.Warnings = append(report.Warnings, applied.Warnings...)
	report.Warnings = append(report.Warnings, obs.Warnings...)

	nodeSpec := strings.TrimSpace(plan.Requested.GetNumaNode())
	explicitNode := nodeSpec != "" && !strings.EqualFold(nodeSpec, Auto)
	wantCPU := effectiveCPUPolicy(plan.Requested, explicitNode, len(plan.TargetNodes) > 0) != v1.CpuPolicy_CPU_POLICY_UNSPECIFIED
	wantMem := plan.Requested.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED
	wantCCD := strings.TrimSpace(plan.Requested.GetCacheDomains()) != ""

	achieved := true
	if wantCPU {
		if !applied.CPU || len(plan.TargetCPUs) == 0 {
			achieved = false
		} else if obs.CPUs != "" {
			if observed, err := ParseList(obs.CPUs); err == nil && !subsetOf(observed, plan.TargetCPUs) {
				achieved = false
				report.Warnings = append(report.Warnings, fmt.Sprintf("observed CPU mask %s extends beyond target CPUs %s", obs.CPUs, FormatList(plan.TargetCPUs)))
			}
		}
	}
	if wantCCD && len(plan.TargetCacheDomains) == 0 {
		achieved = false
	}

	targetSet := toSet(plan.TargetNodes)
	var totalBytes, localBytes uint64
	var totalAnon, localAnon uint64
	var remoteFileBytes, remoteAnonBytes uint64
	var remoteNodes []uint32
	for _, nm := range obs.MemoryNodes {
		totalBytes += nm.GetBytes()
		totalAnon += nm.GetAnonBytes()
		if targetSet[nm.GetNode()] {
			localBytes += nm.GetBytes()
			localAnon += nm.GetAnonBytes()
		} else if nm.GetBytes() > 0 {
			remoteNodes = append(remoteNodes, nm.GetNode())
			remoteFileBytes += nm.GetFileBytes()
			remoteAnonBytes += nm.GetAnonBytes()
		}
	}
	if totalBytes > 0 {
		report.LocalMemoryRatio = float64(localBytes) / float64(totalBytes)
	}
	if totalAnon > 0 {
		report.LocalAnonRatio = float64(localAnon) / float64(totalAnon)
	}

	if wantMem {
		if !applied.Memory || len(plan.TargetNodes) == 0 {
			achieved = false
		} else if totalBytes == 0 {
			report.Warnings = append(report.Warnings, "no NUMA memory distribution measured from /proc/<pid>/numa_maps")
		} else {
			if report.LocalMemoryRatio < LocalRatioThreshold {
				achieved = false
				remoteBytes := totalBytes - localBytes
				msg := fmt.Sprintf("only %.1f%% of resident memory is on target NUMA node(s) %s (%s remote on node(s) %s)",
					report.LocalMemoryRatio*100, FormatList(plan.TargetNodes), estimate.Human(remoteBytes), FormatList(remoteNodes))
				if remoteFileBytes > remoteAnonBytes && (totalAnon == 0 || report.LocalAnonRatio >= LocalRatioThreshold) {
					msg += "; remote pages are primarily file-backed mmap page cache"
				}
				report.Warnings = append(report.Warnings, msg)
			}
			if plan.Requested.GetMemoryPolicy() == v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE && len(plan.TargetNodes) > 1 && totalBytes >= interleaveMinBytes {
				expected := 1.0 / float64(len(plan.TargetNodes))
				var maxShare float64
				for _, nm := range obs.MemoryNodes {
					if targetSet[nm.GetNode()] {
						share := float64(nm.GetBytes()) / float64(totalBytes)
						if share > maxShare {
							maxShare = share
						}
					}
				}
				if maxShare > expected+interleaveMaxSkew {
					achieved = false
					report.Warnings = append(report.Warnings, fmt.Sprintf("interleaved memory is skewed (max single-node share %.1f%% across %d nodes)", maxShare*100, len(plan.TargetNodes)))
				}
			}
		}
	}

	report.Achieved = achieved
	report.Detail = describeReport(report, totalBytes, wantCPU, wantMem)
	return report
}

// ParseList parses a Linux CPU or NUMA node list such as "0-3,8,10-11" into sorted unique IDs.
func ParseList(s string) ([]uint32, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty list")
	}
	seen := map[uint32]bool{}
	var out []uint32
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty range in %q", s)
		}
		if loStr, hiStr, hasRange := strings.Cut(part, "-"); hasRange {
			lo, err := strconv.ParseUint(strings.TrimSpace(loStr), 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q", part)
			}
			hi, err := strconv.ParseUint(strings.TrimSpace(hiStr), 10, 32)
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q", part)
			}
			if hi < lo {
				return nil, fmt.Errorf("descending range %q", part)
			}
			if hi-lo > 16384 {
				return nil, fmt.Errorf("range %q exceeds limit", part)
			}
			for id := lo; id <= hi; id++ {
				u := uint32(id)
				if !seen[u] {
					seen[u] = true
					out = append(out, u)
				}
			}
			continue
		}
		v, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("invalid id %q", part)
		}
		u := uint32(v)
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	slices.Sort(out)
	return out, nil
}

// FormatList formats IDs as a compact sorted Linux range list such as "0-3,8".
func FormatList(ids []uint32) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var b strings.Builder
	start, prev := sorted[0], sorted[0]
	flush := func() {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		if start == prev {
			b.WriteString(strconv.FormatUint(uint64(start), 10))
		} else {
			b.WriteString(strconv.FormatUint(uint64(start), 10))
			b.WriteByte('-')
			b.WriteString(strconv.FormatUint(uint64(prev), 10))
		}
	}
	for _, id := range sorted[1:] {
		if id == prev+1 {
			prev = id
			continue
		}
		flush()
		start, prev = id, id
	}
	flush()
	return b.String()
}

// NormalizePCIBusID normalizes vendor PCI bus addresses (such as nvidia-smi's
// "00000000:01:00.0") to the lowercase sysfs form ("0000:01:00.0").
func NormalizePCIBusID(bus string) string {
	bus = strings.ToLower(strings.TrimSpace(bus))
	if bus == "" {
		return ""
	}
	parts := strings.Split(bus, ":")
	switch len(parts) {
	case 2:
		return "0000:" + parts[0] + ":" + parts[1]
	case 3:
		domain := parts[0]
		if len(domain) > 4 {
			trimmed := strings.TrimLeft(domain, "0")
			if len(trimmed) < 4 {
				domain = strings.Repeat("0", 4-len(trimmed)) + trimmed
			} else {
				domain = trimmed
			}
		} else if len(domain) < 4 {
			domain = strings.Repeat("0", 4-len(domain)) + domain
		}
		return domain + ":" + parts[1] + ":" + parts[2]
	default:
		return bus
	}
}

// ParseCPUPolicy parses a CLI or API CPU policy string.
func ParseCPUPolicy(s string) (v1.CpuPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none", "off", "default":
		return v1.CpuPolicy_CPU_POLICY_UNSPECIFIED, nil
	case "gpu-local", "gpu_local", "gpulocal":
		return v1.CpuPolicy_CPU_POLICY_GPU_LOCAL, nil
	case "all":
		return v1.CpuPolicy_CPU_POLICY_ALL, nil
	default:
		return v1.CpuPolicy_CPU_POLICY_UNSPECIFIED, fmt.Errorf("%w: cpu_policy %q must be none, gpu-local, or all", ErrAffinity, s)
	}
}

// FormatCPUPolicy formats a CpuPolicy for CLI and log output.
func FormatCPUPolicy(p v1.CpuPolicy) string {
	switch p {
	case v1.CpuPolicy_CPU_POLICY_GPU_LOCAL:
		return "gpu-local"
	case v1.CpuPolicy_CPU_POLICY_ALL:
		return "all"
	default:
		return "none"
	}
}

// ParseMemoryPolicy parses a CLI or API NUMA memory policy string.
func ParseMemoryPolicy(s string) (v1.MemoryPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "none", "off", "default":
		return v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, nil
	case "bind":
		return v1.MemoryPolicy_MEMORY_POLICY_BIND, nil
	case "preferred", "prefer":
		return v1.MemoryPolicy_MEMORY_POLICY_PREFERRED, nil
	case "interleave":
		return v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE, nil
	default:
		return v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED, fmt.Errorf("%w: memory_policy %q must be none, bind, preferred, or interleave", ErrAffinity, s)
	}
}

// FormatMemoryPolicy formats a MemoryPolicy for CLI and log output.
func FormatMemoryPolicy(p v1.MemoryPolicy) string {
	switch p {
	case v1.MemoryPolicy_MEMORY_POLICY_BIND:
		return "bind"
	case v1.MemoryPolicy_MEMORY_POLICY_PREFERRED:
		return "preferred"
	case v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE:
		return "interleave"
	default:
		return "none"
	}
}

// Summary formats a compact human-readable description of a, or "-" when disabled.
func Summary(a *v1.Affinity) string {
	if !Enabled(a) {
		return "-"
	}
	var parts []string
	if a.GetCpuPolicy() != v1.CpuPolicy_CPU_POLICY_UNSPECIFIED {
		parts = append(parts, "cpu="+FormatCPUPolicy(a.GetCpuPolicy()))
	}
	if a.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_UNSPECIFIED {
		parts = append(parts, "mem="+FormatMemoryPolicy(a.GetMemoryPolicy()))
	}
	if a.GetPhysicalCoresOnly() {
		parts = append(parts, "physical-cores")
	}
	if node := strings.TrimSpace(a.GetNumaNode()); node != "" {
		parts = append(parts, "numa="+node)
	}
	if ccd := strings.TrimSpace(a.GetCacheDomains()); ccd != "" {
		parts = append(parts, "ccd="+ccd)
	}
	if a.GetStrict() {
		parts = append(parts, "strict")
	}
	return strings.Join(parts, ",")
}

// ParsePCIeSpeedGen converts a sysfs PCIe link speed string such as "16.0 GT/s PCIe"
// into its PCIe generation number, returning zero when unknown or unparseable.
func ParsePCIeSpeedGen(raw string) uint32 {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return 0
	}
	gtps, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || gtps <= 0 {
		return 0
	}
	switch {
	case gtps >= 120.0:
		return 7
	case gtps >= 60.0:
		return 6
	case gtps >= 30.0:
		return 5
	case gtps >= 15.0:
		return 4
	case gtps >= 7.5:
		return 3
	case gtps >= 4.5:
		return 2
	case gtps >= 2.0:
		return 1
	default:
		return 0
	}
}

// FormatCacheDomainSummary builds a compact description of cache domains on one NUMA node.
func FormatCacheDomainSummary(domains []*v1.CacheDomain) string {
	if len(domains) == 0 {
		return ""
	}
	var size uint64
	uniformSize := true
	var physCount uint32
	uniformPhys := true
	for i, d := range domains {
		sz := d.GetSizeBytes()
		pc := d.GetPhysicalCpuCount()
		if pc == 0 {
			pc = uint32(len(d.GetPhysicalCpus()))
		}
		if i == 0 {
			size = sz
			physCount = pc
			continue
		}
		if sz != size {
			uniformSize = false
		}
		if pc != physCount {
			uniformPhys = false
		}
	}
	var out string
	if uniformSize && size > 0 {
		out = fmt.Sprintf("%d x %s", len(domains), estimate.Human(size))
	} else {
		out = fmt.Sprintf("%d domains", len(domains))
	}
	if uniformPhys && physCount > 0 {
		out += fmt.Sprintf(" (%dc/domain)", physCount)
	}
	return out
}

// PopulateTopologySummaries derives compact range, count, and summary fields on topo in place.
func PopulateTopologySummaries(topo *v1.NumaTopology) {
	if topo == nil {
		return
	}
	if topo.AllowedNodesRange == "" && len(topo.GetAllowedNodes()) > 0 {
		topo.AllowedNodesRange = FormatList(topo.GetAllowedNodes())
	}
	if topo.AllowedCpusRange == "" && len(topo.GetAllowedCpus()) > 0 {
		topo.AllowedCpusRange = FormatList(topo.GetAllowedCpus())
	}
	var totalCPUs, totalPhys uint32
	for _, n := range topo.GetNodes() {
		if n.CpuCount == 0 {
			n.CpuCount = uint32(len(n.GetCpus()))
		}
		if n.PhysicalCpuCount == 0 {
			n.PhysicalCpuCount = uint32(len(n.GetPhysicalCpus()))
		}
		if n.CpusRange == "" && len(n.GetCpus()) > 0 {
			n.CpusRange = FormatList(n.GetCpus())
		}
		if n.PhysicalCpusRange == "" && len(n.GetPhysicalCpus()) > 0 {
			n.PhysicalCpusRange = FormatList(n.GetPhysicalCpus())
		}
		for _, dom := range n.GetCacheDomains() {
			if dom.CpuCount == 0 {
				dom.CpuCount = uint32(len(dom.GetCpus()))
			}
			if dom.PhysicalCpuCount == 0 {
				dom.PhysicalCpuCount = uint32(len(dom.GetPhysicalCpus()))
			}
			if dom.CpusRange == "" && len(dom.GetCpus()) > 0 {
				dom.CpusRange = FormatList(dom.GetCpus())
			}
			if dom.PhysicalCpusRange == "" && len(dom.GetPhysicalCpus()) > 0 {
				dom.PhysicalCpusRange = FormatList(dom.GetPhysicalCpus())
			}
		}
		if n.CacheDomainCount == 0 {
			n.CacheDomainCount = uint32(len(n.GetCacheDomains()))
		}
		if n.CacheDomainSummary == "" && len(n.GetCacheDomains()) > 0 {
			n.CacheDomainSummary = FormatCacheDomainSummary(n.GetCacheDomains())
		}
		totalCPUs += n.GetCpuCount()
		totalPhys += n.GetPhysicalCpuCount()
	}
	if topo.TotalCpus == 0 {
		topo.TotalCpus = totalCPUs
	}
	if topo.TotalPhysicalCpus == 0 {
		topo.TotalPhysicalCpus = totalPhys
	}
}

// CompactReport returns a copy of r with compact range strings populated and verbose
// target_cpus integer arrays cleared.
func CompactReport(r *v1.AffinityReport) *v1.AffinityReport {
	if r == nil {
		return nil
	}
	out := proto.Clone(r).(*v1.AffinityReport)
	if out.TargetNodesRange == "" && len(out.GetTargetNodes()) > 0 {
		out.TargetNodesRange = FormatList(out.GetTargetNodes())
	}
	if out.TargetCpusRange == "" && len(out.GetTargetCpus()) > 0 {
		out.TargetCpusRange = FormatList(out.GetTargetCpus())
	}
	if out.TargetCacheDomainsRange == "" && len(out.GetTargetCacheDomains()) > 0 {
		out.TargetCacheDomainsRange = FormatList(out.GetTargetCacheDomains())
	}
	out.TargetCpus = nil
	return out
}

// EffectiveCPUCount returns the smaller of topo's logical CPU count (TotalCpus, or
// len(AllowedCpus) when TotalCpus is zero) and CgroupEffectiveCpus when set. It returns
// zero when topo is nil or neither count is known.
func EffectiveCPUCount(topo *v1.NumaTopology) int {
	if topo == nil {
		return 0
	}
	base := int(topo.GetTotalCpus())
	if base == 0 {
		base = len(topo.GetAllowedCpus())
	}
	cg := int(topo.GetCgroupEffectiveCpus())
	switch {
	case base > 0 && cg > 0:
		return min(base, cg)
	case cg > 0:
		return cg
	default:
		return base
	}
}

// AutoPinnedMemoryAffinity selects a non-strict NUMA placement policy for pinned MoE
// expert launches based on GPU locality and available host memory. It returns nil when
// topo is missing, memory policy syscalls are blocked, no allowed node exists, or any
// GPU/accelerator reports an unknown, negative, or offline NUMA node on a multi-node
// host (len(allowedNodes) > 1).
//
// When len(allowedNodes) > 1, pinnedBytes > 0, localAvail > 0, and pinnedBytes exceeds
// localAvail (the sum of MemoryAvailableBytes, falling back to MemoryFreeBytes, on the
// device-local node(s)), it switches to MEMORY_POLICY_INTERLEAVE across all allowed
// (or online) nodes and leaves CpuPolicy unspecified because [v1.Affinity] shares
// numa_node between CPU and memory policy. Otherwise, including when pinnedBytes is
// zero, it returns MEMORY_POLICY_BIND with NumaNode set to [Auto] and sets CpuPolicy
// to CPU_POLICY_GPU_LOCAL when CpuAffinityPermitted is true.
func AutoPinnedMemoryAffinity(topo *v1.NumaTopology, devices []*v1.Device, pinnedBytes uint64) *v1.Affinity {
	if topo == nil || len(topo.GetNodes()) == 0 || !topo.GetMemoryPolicyPermitted() {
		return nil
	}
	nodeMap := make(map[uint32]*v1.NumaNode, len(topo.GetNodes()))
	allNodes := make([]uint32, 0, len(topo.GetNodes()))
	for _, n := range topo.GetNodes() {
		nodeMap[n.GetId()] = n
		allNodes = append(allNodes, n.GetId())
	}
	slices.Sort(allNodes)
	allNodes = slices.Compact(allNodes)

	var allowSet map[uint32]bool
	if allowed := topo.GetAllowedNodes(); len(allowed) > 0 {
		allowSet = toSet(allowed)
		var filtered []uint32
		for _, id := range allNodes {
			if allowSet[id] {
				filtered = append(filtered, id)
			}
		}
		allNodes = filtered
	}
	if len(allNodes) == 0 {
		return nil
	}

	var localNodes []uint32
	seen := map[uint32]bool{}
	for _, d := range devices {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU && d.GetKind() != v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(d.GetFacts()["numa_node"]))
		if err != nil || id < 0 {
			if len(allNodes) > 1 {
				return nil
			}
			continue
		}
		u := uint32(id)
		if _, ok := nodeMap[u]; !ok {
			if len(allNodes) > 1 {
				return nil
			}
			continue
		}
		if !seen[u] {
			seen[u] = true
			localNodes = append(localNodes, u)
		}
	}
	if len(localNodes) == 0 && len(topo.GetNodes()) == 1 {
		localNodes = []uint32{topo.GetNodes()[0].GetId()}
	}
	if allowSet != nil {
		var filtered []uint32
		for _, id := range localNodes {
			if allowSet[id] {
				filtered = append(filtered, id)
			}
		}
		localNodes = filtered
	}
	if len(localNodes) == 0 {
		return nil
	}
	slices.Sort(localNodes)

	var localAvail uint64
	for _, id := range localNodes {
		n := nodeMap[id]
		avail := n.GetMemoryAvailableBytes()
		if avail == 0 {
			avail = n.GetMemoryFreeBytes()
		}
		localAvail += avail
	}

	if len(allNodes) > 1 && pinnedBytes > 0 && localAvail > 0 && pinnedBytes > localAvail {
		return &v1.Affinity{
			MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE,
			NumaNode:     FormatList(allNodes),
		}
	}
	var cpuPolicy v1.CpuPolicy
	if topo.GetCpuAffinityPermitted() {
		cpuPolicy = v1.CpuPolicy_CPU_POLICY_GPU_LOCAL
	}
	return &v1.Affinity{
		CpuPolicy:    cpuPolicy,
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		NumaNode:     Auto,
	}
}

// RecommendFillCTAs returns a recommended LLAMA_MOE_CACHE_FILL_CTAS value clamped to
// [2, 64] based on GPU SM count, CUDA compute capability (such as "8.9" or "sm_120"),
// and PCIe link generation and width. It scales base architecture defaults by the square
// root of PCIe bandwidth relative to Gen4 x16 and caps the result at max(2, smCount/8)
// when smCount is positive.
func RecommendFillCTAs(smCount int, computeCap string, pcieGen, pcieWidth uint32) int {
	base := 4
	if major, minor, ok := parseComputeCapability(computeCap); ok {
		switch {
		case major >= 9 || (major == 8 && minor >= 9):
			base = 8
		case (major == 7 && minor >= 5) || major == 8:
			base = 4
		default:
			base = 2
		}
	}

	scaled := float64(base) * pcieBandwidthScale(pcieGen, pcieWidth)
	ctas := int(math.Round(scaled))
	if smCount > 0 {
		if smCap := max(minFillCTAs, smCount/8); ctas > smCap {
			ctas = smCap
		}
	}
	return min(max(ctas, minFillCTAs), maxFillCTAs)
}

func effectiveCPUPolicy(req *v1.Affinity, explicitNode, hasResolvedNodes bool) v1.CpuPolicy {
	if req.GetCpuPolicy() != v1.CpuPolicy_CPU_POLICY_UNSPECIFIED {
		return req.GetCpuPolicy()
	}
	if strings.TrimSpace(req.GetCacheDomains()) != "" {
		if explicitNode || hasResolvedNodes {
			return v1.CpuPolicy_CPU_POLICY_GPU_LOCAL
		}
		return v1.CpuPolicy_CPU_POLICY_ALL
	}
	if req.GetPhysicalCoresOnly() {
		if explicitNode {
			return v1.CpuPolicy_CPU_POLICY_GPU_LOCAL
		}
		return v1.CpuPolicy_CPU_POLICY_ALL
	}
	return v1.CpuPolicy_CPU_POLICY_UNSPECIFIED
}

func hasGPUDevices(devices []*v1.Device) bool {
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			return true
		}
	}
	return false
}

func resolveNodes(nodeSpec string, explicit bool, topo *v1.NumaTopology, nodeMap map[uint32]*v1.NumaNode, devices []*v1.Device, warnOrFail func(string) error) ([]uint32, error) {
	var raw []uint32
	if explicit {
		parsed, err := ParseList(nodeSpec)
		if err != nil {
			return nil, fmt.Errorf("%w: numa_node %q: %v", ErrAffinity, nodeSpec, err)
		}
		var missing []uint32
		for _, id := range parsed {
			if _, ok := nodeMap[id]; ok {
				raw = append(raw, id)
			} else {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			if err := warnOrFail(fmt.Sprintf("requested NUMA node(s) %s do not exist on this host", FormatList(missing))); err != nil {
				return nil, err
			}
		}
	} else {
		var gpus []*v1.Device
		for _, d := range devices {
			if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
				gpus = append(gpus, d)
			}
		}
		if len(gpus) == 0 {
			if len(topo.GetNodes()) == 1 {
				raw = []uint32{topo.GetNodes()[0].GetId()}
			} else {
				if err := warnOrFail("no GPU device assigned to auto-resolve NUMA node on a multi-NUMA host; set numa_node explicitly"); err != nil {
					return nil, err
				}
			}
		} else {
			seen := map[uint32]bool{}
			for _, g := range gpus {
				val := strings.TrimSpace(g.GetFacts()["numa_node"])
				id, err := strconv.Atoi(val)
				switch {
				case err == nil && id >= 0:
					u := uint32(id)
					if _, ok := nodeMap[u]; ok {
						if !seen[u] {
							seen[u] = true
							raw = append(raw, u)
						}
					} else if err := warnOrFail(fmt.Sprintf("device %s reports NUMA node %d which is not online", g.GetId(), id)); err != nil {
						return nil, err
					}
				case len(topo.GetNodes()) == 1:
					u := topo.GetNodes()[0].GetId()
					if !seen[u] {
						seen[u] = true
						raw = append(raw, u)
					}
				default:
					if err := warnOrFail(fmt.Sprintf("device %s PCIe NUMA node is unknown (%q) on a multi-NUMA host", g.GetId(), val)); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	slices.Sort(raw)
	raw = slices.Compact(raw)
	if len(raw) == 0 {
		return nil, nil
	}

	if allowed := topo.GetAllowedNodes(); len(allowed) > 0 {
		allowSet := toSet(allowed)
		var kept, denied []uint32
		for _, id := range raw {
			if allowSet[id] {
				kept = append(kept, id)
			} else {
				denied = append(denied, id)
			}
		}
		if len(denied) > 0 {
			if err := warnOrFail(fmt.Sprintf("NUMA node(s) %s are outside the container's allowed memory nodes (%s)", FormatList(denied), FormatList(allowed))); err != nil {
				return nil, err
			}
		}
		raw = kept
	}
	return raw, nil
}

func selectCPUs(
	policy v1.CpuPolicy,
	physicalOnly bool,
	cacheSpec string,
	targetNodes []uint32,
	topo *v1.NumaTopology,
	nodeMap map[uint32]*v1.NumaNode,
	warnOrFail func(string) error,
) ([]uint32, []uint32, error) {
	var nodes []*v1.NumaNode
	switch policy {
	case v1.CpuPolicy_CPU_POLICY_GPU_LOCAL:
		for _, id := range targetNodes {
			if n, ok := nodeMap[id]; ok {
				nodes = append(nodes, n)
			}
		}
	case v1.CpuPolicy_CPU_POLICY_ALL:
		nodes = topo.GetNodes()
	default:
		return nil, nil, nil
	}

	if cacheSpec != "" && len(nodes) > 0 {
		hasDomains := false
		for _, n := range nodes {
			if len(n.GetCacheDomains()) > 0 {
				hasDomains = true
				break
			}
		}
		if !hasDomains {
			if err := warnOrFail("L3/CCD cache domain topology is unavailable on this host"); err != nil {
				return nil, nil, err
			}
		} else {
			requested, err := ParseList(cacheSpec)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: cache_domains %q: %v", ErrAffinity, cacheSpec, err)
			}
			reqSet := toSet(requested)
			found := make(map[uint32]bool, len(requested))
			var out []uint32
			for _, n := range nodes {
				var nodePhysSet map[uint32]bool
				if physicalOnly && len(n.GetPhysicalCpus()) > 0 {
					nodePhysSet = toSet(n.GetPhysicalCpus())
				}
				for _, dom := range n.GetCacheDomains() {
					if !reqSet[dom.GetId()] {
						continue
					}
					found[dom.GetId()] = true
					switch {
					case physicalOnly && len(dom.GetPhysicalCpus()) > 0:
						out = append(out, dom.GetPhysicalCpus()...)
					case physicalOnly && len(nodePhysSet) > 0:
						for _, cpu := range dom.GetCpus() {
							if nodePhysSet[cpu] {
								out = append(out, cpu)
							}
						}
					default:
						out = append(out, dom.GetCpus()...)
					}
				}
			}
			var matched, missing []uint32
			for _, id := range requested {
				if found[id] {
					matched = append(matched, id)
				} else {
					missing = append(missing, id)
				}
			}
			if len(missing) > 0 {
				if err := warnOrFail(fmt.Sprintf("requested L3/CCD cache domain(s) %s do not exist on target NUMA node(s)", FormatList(missing))); err != nil {
					return nil, nil, err
				}
			}
			slices.Sort(out)
			return slices.Compact(out), matched, nil
		}
	}

	var out []uint32
	for _, n := range nodes {
		if physicalOnly && len(n.GetPhysicalCpus()) > 0 {
			out = append(out, n.GetPhysicalCpus()...)
		} else {
			out = append(out, n.GetCpus()...)
		}
	}
	if len(out) == 0 && policy == v1.CpuPolicy_CPU_POLICY_ALL && !physicalOnly {
		out = append(out, topo.GetAllowedCpus()...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil, nil
}

func describeReport(r *v1.AffinityReport, totalBytes uint64, wantCPU, wantMem bool) string {
	var parts []string
	if len(r.GetTargetNodes()) > 0 {
		parts = append(parts, "nodes "+FormatList(r.GetTargetNodes()))
	}
	if len(r.GetTargetCacheDomains()) > 0 {
		parts = append(parts, "CCDs "+FormatList(r.GetTargetCacheDomains()))
	}
	if wantCPU {
		if r.GetCpuAffinityApplied() {
			label := "CPUs " + FormatList(r.GetTargetCpus())
			if r.GetRequested().GetPhysicalCoresOnly() {
				label += " (physical)"
			}
			parts = append(parts, label)
		} else {
			parts = append(parts, "CPU affinity not applied")
		}
	}
	if wantMem {
		mp := FormatMemoryPolicy(r.GetRequested().GetMemoryPolicy())
		if r.GetMemoryPolicyApplied() {
			if obs := r.GetObservedMemoryPolicy(); obs != "" {
				parts = append(parts, obs)
			} else {
				parts = append(parts, mp)
			}
			if totalBytes > 0 {
				pct := math.Round(r.GetLocalMemoryRatio()*1000) / 10
				parts = append(parts, fmt.Sprintf("%.1f%% local (%s)", pct, estimate.Human(totalBytes)))
			}
		} else {
			parts = append(parts, "memory policy "+mp+" not applied")
		}
	}
	if !r.GetAchieved() && len(r.GetWarnings()) > 0 {
		parts = append(parts, r.GetWarnings()[0])
	}
	return strings.Join(parts, ", ")
}

func toSet(ids []uint32) map[uint32]bool {
	m := make(map[uint32]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

func subsetOf(items, allowed []uint32) bool {
	set := toSet(allowed)
	for _, id := range items {
		if !set[id] {
			return false
		}
	}
	return true
}

const (
	// minFillCTAs and maxFillCTAs match chonk.cpp's accepted LLAMA_MOE_CACHE_FILL_CTAS range.
	minFillCTAs = 2
	maxFillCTAs = 64
)

func parseComputeCapability(s string) (major, minor int, ok bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return 0, 0, false
	}
	if rest, hasPrefix := strings.CutPrefix(s, "sm_"); hasPrefix {
		if n := len(rest); n > 0 && (rest[n-1] == 'a' || rest[n-1] == 'f') {
			rest = rest[:n-1]
		}
		if len(rest) < 2 {
			return 0, 0, false
		}
		maj, ok := parseDigits(rest[:len(rest)-1])
		if !ok {
			return 0, 0, false
		}
		minV, ok := parseDigits(rest[len(rest)-1:])
		if !ok {
			return 0, 0, false
		}
		return maj, minV, true
	}
	majStr, minStr, hasDot := strings.Cut(s, ".")
	if !hasDot {
		return 0, 0, false
	}
	maj, ok := parseDigits(strings.TrimSpace(majStr))
	if !ok {
		return 0, 0, false
	}
	minV, ok := parseDigits(strings.TrimSpace(minStr))
	if !ok {
		return 0, 0, false
	}
	return maj, minV, true
}

func parseDigits(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, false
	}
	return v, true
}

func pcieBandwidthScale(gen, width uint32) float64 {
	if gen == 0 || width == 0 {
		return 1.0
	}
	perLane := pcieLaneGBps(gen)
	ratio := (perLane * float64(width)) / (pcieLaneGBps(4) * 16.0)
	if ratio <= 0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return 1.0
	}
	return math.Sqrt(ratio)
}

func pcieLaneGBps(gen uint32) float64 {
	switch gen {
	case 1:
		return 0.25
	case 2:
		return 0.5
	case 3:
		return 0.985
	case 4:
		return 1.969
	case 5:
		return 3.938
	case 6:
		return 7.877
	default:
		return 15.754
	}
}
