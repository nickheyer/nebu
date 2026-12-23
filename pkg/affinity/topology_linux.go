//go:build linux

package affinity

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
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

// PCILocalCPUList returns the compact local CPU range reported by sysfs for pciBusID.
func PCILocalCPUList(pciBusID string) string {
	return defaultSysReader().pciLocalCPUList(pciBusID)
}

// PCIRootComplex returns the PCIe root complex name (such as "pci0000:c0") and the
// slash-separated PCI bus path from root port to device for pciBusID.
func PCIRootComplex(pciBusID string) (root, path string) {
	return defaultSysReader().pciRootComplex(pciBusID)
}

// PCILinkInfo reads current and maximum PCIe link generation and width from sysfs for pciBusID.
func PCILinkInfo(pciBusID string) (PCILink, bool) {
	return defaultSysReader().pciLinkInfo(pciBusID)
}

type sysReader struct {
	sysRoot       string
	procRoot      string
	cgroupRoot    string
	probeSyscalls func(allowedNodes []uint32) (cpuOK bool, cpuErr string, memOK bool, memErr string)
}

func defaultSysReader() sysReader {
	return sysReader{
		sysRoot:       "/sys",
		procRoot:      "/proc",
		cgroupRoot:    "/sys/fs/cgroup",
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

func (r sysReader) pciLocalCPUList(pciBusID string) string {
	norm := NormalizePCIBusID(pciBusID)
	if norm == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(r.sysRoot, "bus", "pci", "devices", norm, "local_cpulist"))
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(string(data))
	if ids, err := ParseList(raw); err == nil {
		return FormatList(ids)
	}
	return raw
}

func (r sysReader) pciRootComplex(pciBusID string) (root, path string) {
	norm := NormalizePCIBusID(pciBusID)
	if norm == "" {
		return "", ""
	}
	devPath := filepath.Join(r.sysRoot, "bus", "pci", "devices", norm)
	resolved, err := filepath.EvalSymlinks(devPath)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(filepath.ToSlash(resolved), "/")
	var hops []string
	for _, seg := range parts {
		if strings.HasPrefix(seg, "pci") && strings.Contains(seg, ":") {
			root = seg
			hops = nil
			continue
		}
		if root != "" && isPCIBDF(seg) {
			hops = append(hops, seg)
		}
	}
	return root, strings.Join(hops, "/")
}

func (r sysReader) pciLinkInfo(pciBusID string) (PCILink, bool) {
	norm := NormalizePCIBusID(pciBusID)
	if norm == "" {
		return PCILink{}, false
	}
	return readPCILinkDir(filepath.Join(r.sysRoot, "bus", "pci", "devices", norm))
}

func readPCILinkDir(devDir string) (PCILink, bool) {
	var link PCILink
	if data, err := os.ReadFile(filepath.Join(devDir, "current_link_speed")); err == nil {
		link.CurrentGen = ParsePCIeSpeedGen(string(data))
	}
	if data, err := os.ReadFile(filepath.Join(devDir, "max_link_speed")); err == nil {
		link.MaxGen = ParsePCIeSpeedGen(string(data))
	}
	if data, err := os.ReadFile(filepath.Join(devDir, "current_link_width")); err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32); err == nil {
			link.CurrentWidth = uint32(n)
		}
	}
	if data, err := os.ReadFile(filepath.Join(devDir, "max_link_width")); err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32); err == nil {
			link.MaxWidth = uint32(n)
		}
	}
	ok := link.CurrentGen > 0 || link.CurrentWidth > 0 || link.MaxGen > 0 || link.MaxWidth > 0
	return link, ok
}

func isPCIBDF(seg string) bool {
	if len(seg) < 10 {
		return false
	}
	parts := strings.Split(seg, ":")
	return len(parts) == 3 && strings.Contains(parts[2], ".")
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
		cacheDomains := r.readNodeCacheDomains(cpus, phys)
		total, free, avail, fileCache := r.readNodeMeminfo(id)
		distances := r.readNodeDistances(id)
		nodes = append(nodes, &v1.NumaNode{
			Id:                   id,
			Cpus:                 cpus,
			PhysicalCpus:         phys,
			MemoryTotalBytes:     total,
			MemoryFreeBytes:      free,
			MemoryAvailableBytes: avail,
			MemoryFileCacheBytes: fileCache,
			Distances:            distances,
			CacheDomains:         cacheDomains,
		})
	}

	cgroupQuota, cgroupEffCPUs := r.readCgroupCPUQuota(allowedCPUs)
	cpuOK, cpuErr, memOK, memErr := r.probeSyscalls(allowedNodes)
	topo := &v1.NumaTopology{
		Nodes:                 nodes,
		AllowedNodes:          allowedNodes,
		AllowedCpus:           allowedCPUs,
		CpuAffinityPermitted:  cpuOK,
		CpuAffinityError:      cpuErr,
		MemoryPolicyPermitted: memOK,
		MemoryPolicyError:     memErr,
		CgroupCpuQuota:        cgroupQuota,
		CgroupEffectiveCpus:   cgroupEffCPUs,
	}
	PopulateTopologySummaries(topo)
	return topo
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

// readCgroupCPUQuota walks the process's cgroup v2 unified hierarchy from its leaf
// directory up to cgroupRoot and returns the tightest cpu.max quota and its rounded
// effective CPU cap. It returns zeroes when cgroupRoot is empty, no v2 entry exists,
// or no ancestor sets a numeric quota.
func (r sysReader) readCgroupCPUQuota(allowedCPUs []uint32) (float64, uint32) {
	if r.cgroupRoot == "" {
		return 0, 0
	}
	data, err := os.ReadFile(filepath.Join(r.procRoot, "self", "cgroup"))
	if err != nil {
		return 0, 0
	}
	rel, ok := parseCgroupV2Path(string(data))
	if !ok {
		return 0, 0
	}
	// Cleaning against "/" prevents malformed /proc/self/cgroup paths from escaping cgroupRoot.
	cleanRoot := filepath.Clean(r.cgroupRoot)
	cleanRel := filepath.Clean("/" + rel)
	cur := filepath.Join(cleanRoot, strings.TrimPrefix(cleanRel, "/"))

	var minQuota float64
	found := false
	for {
		if maxData, err := os.ReadFile(filepath.Join(cur, "cpu.max")); err == nil {
			if q, ok := parseCgroupCPUMax(string(maxData)); ok && (!found || q < minQuota) {
				minQuota = q
				found = true
			}
		}
		if cur == cleanRoot {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if !found {
		return 0, 0
	}

	ceil := math.Ceil(minQuota)
	var eff uint32
	switch {
	case ceil < 1:
		eff = 1
	case ceil > math.MaxUint32:
		eff = math.MaxUint32
	default:
		eff = uint32(ceil)
	}
	if len(allowedCPUs) > 0 && eff > uint32(len(allowedCPUs)) {
		eff = uint32(len(allowedCPUs))
	}
	return minQuota, eff
}

func parseCgroupV2Path(content string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if rel, ok := strings.CutPrefix(line, "0::"); ok {
			return rel, true
		}
	}
	return "", false
}

func parseCgroupCPUMax(raw string) (float64, bool) {
	fields := strings.Fields(raw)
	if len(fields) != 2 || fields[0] == "max" {
		return 0, false
	}
	quota, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || quota == 0 {
		return 0, false
	}
	period, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil || period == 0 {
		return 0, false
	}
	q := float64(quota) / float64(period)
	if q <= 0 || math.IsNaN(q) || math.IsInf(q, 0) {
		return 0, false
	}
	return q, true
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

func (r sysReader) readNodeMeminfo(node uint32) (total, free, available, fileCache uint64) {
	path := filepath.Join(r.sysRoot, "devices", "system", "node", fmt.Sprintf("node%d", node), "meminfo")
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, 0
	}
	var activeFile, inactiveFile, sreclaimable, filePages uint64
	for _, line := range strings.Split(string(data), "\n") {
		keyPart, rest, ok := strings.Cut(line, ":")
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
		keyFields := strings.Fields(keyPart)
		if len(keyFields) == 0 {
			continue
		}
		switch keyFields[len(keyFields)-1] {
		case "MemTotal":
			total = kb << 10
		case "MemFree":
			free = kb << 10
		case "Active(file)":
			activeFile = kb << 10
		case "Inactive(file)":
			inactiveFile = kb << 10
		case "SReclaimable":
			sreclaimable = kb << 10
		case "FilePages":
			filePages = kb << 10
		}
	}
	reclaimFile := activeFile + inactiveFile
	if filePages > 0 {
		fileCache = filePages
	} else {
		fileCache = reclaimFile
	}
	if reclaimFile > 0 {
		available = free + reclaimFile + sreclaimable
	} else {
		available = free + filePages + sreclaimable
	}
	if total > 0 && available > total {
		available = total
	}
	return total, free, available, fileCache
}

func (r sysReader) readNodeDistances(node uint32) []uint32 {
	path := filepath.Join(r.sysRoot, "devices", "system", "node", fmt.Sprintf("node%d", node), "distance")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return nil
	}
	out := make([]uint32, 0, len(fields))
	for _, f := range fields {
		v, err := strconv.ParseUint(f, 10, 32)
		if err != nil {
			return nil
		}
		out = append(out, uint32(v))
	}
	return out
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

// readNodeCacheDomains discovers shared last-level cache domains (such as AMD Zen CCDs
// or L3 clusters) for one NUMA node from sysfs cpu cache descriptors.
func (r sysReader) readNodeCacheDomains(nodeCPUs, nodePhys []uint32) []*v1.CacheDomain {
	if len(nodeCPUs) == 0 {
		return nil
	}
	nodeSet := toSet(nodeCPUs)
	physSet := toSet(nodePhys)

	type domainEntry struct {
		cpus      []uint32
		sizeBytes uint64
	}
	byKey := make(map[string]*domainEntry)

	for _, cpu := range nodeCPUs {
		shared, sizeBytes, ok := r.readCPULastLevelCache(cpu)
		if !ok {
			continue
		}
		domCPUs := filterSet(shared, nodeSet)
		if len(domCPUs) == 0 {
			continue
		}
		key := FormatList(domCPUs)
		if existing, exists := byKey[key]; exists {
			if existing.sizeBytes == 0 && sizeBytes > 0 {
				existing.sizeBytes = sizeBytes
			}
			continue
		}
		byKey[key] = &domainEntry{
			cpus:      domCPUs,
			sizeBytes: sizeBytes,
		}
	}
	if len(byKey) == 0 {
		return nil
	}

	entries := make([]*domainEntry, 0, len(byKey))
	for _, entry := range byKey {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b *domainEntry) int {
		return slices.Compare(a.cpus, b.cpus)
	})

	domains := make([]*v1.CacheDomain, len(entries))
	for i, entry := range entries {
		phys := filterSet(entry.cpus, physSet)
		domains[i] = &v1.CacheDomain{
			Id:                uint32(i),
			SizeBytes:         entry.sizeBytes,
			Cpus:              entry.cpus,
			PhysicalCpus:      phys,
			CpusRange:         FormatList(entry.cpus),
			PhysicalCpusRange: FormatList(phys),
			CpuCount:          uint32(len(entry.cpus)),
			PhysicalCpuCount:  uint32(len(phys)),
		}
	}
	return domains
}

// readCPULastLevelCache selects the highest-level Unified or Data cache descriptor
// under /sys/devices/system/cpu/cpu<id>/cache/index*.
func (r sysReader) readCPULastLevelCache(cpu uint32) (shared []uint32, sizeBytes uint64, ok bool) {
	cacheDir := filepath.Join(r.sysRoot, "devices", "system", "cpu", fmt.Sprintf("cpu%d", cpu), "cache")
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, 0, false
	}

	var bestLevel int
	var bestUnified bool
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "index") {
			continue
		}
		dir := filepath.Join(cacheDir, e.Name())
		levelData, err := os.ReadFile(filepath.Join(dir, "level"))
		if err != nil {
			continue
		}
		level, err := strconv.Atoi(strings.TrimSpace(string(levelData)))
		if err != nil || level <= 0 {
			continue
		}
		typeData, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil {
			continue
		}
		cacheType := strings.TrimSpace(string(typeData))
		isUnified := strings.EqualFold(cacheType, "Unified")
		isData := strings.EqualFold(cacheType, "Data")
		if !isUnified && !isData {
			continue
		}
		listData, err := os.ReadFile(filepath.Join(dir, "shared_cpu_list"))
		if err != nil {
			continue
		}
		cpus, err := ParseList(string(listData))
		if err != nil || len(cpus) == 0 {
			continue
		}
		if ok && (level < bestLevel || (level == bestLevel && (!isUnified || bestUnified))) {
			continue
		}
		var sz uint64
		if sizeData, err := os.ReadFile(filepath.Join(dir, "size")); err == nil {
			sz = parseCacheSize(string(sizeData))
		}
		shared = cpus
		sizeBytes = sz
		bestLevel = level
		bestUnified = isUnified
		ok = true
	}
	return shared, sizeBytes, ok
}

// parseCacheSize parses a sysfs cache size string (such as "32768K", "32M", or "1048576")
// into bytes, returning 0 when the input is empty or malformed.
func parseCacheSize(s string) uint64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	upper := strings.ToUpper(s)
	var shift uint
	var numStr string
	switch {
	case strings.HasSuffix(upper, "GIB"):
		shift, numStr = 30, upper[:len(upper)-3]
	case strings.HasSuffix(upper, "GB"):
		shift, numStr = 30, upper[:len(upper)-2]
	case strings.HasSuffix(upper, "G"):
		shift, numStr = 30, upper[:len(upper)-1]
	case strings.HasSuffix(upper, "MIB"):
		shift, numStr = 20, upper[:len(upper)-3]
	case strings.HasSuffix(upper, "MB"):
		shift, numStr = 20, upper[:len(upper)-2]
	case strings.HasSuffix(upper, "M"):
		shift, numStr = 20, upper[:len(upper)-1]
	case strings.HasSuffix(upper, "KIB"):
		shift, numStr = 10, upper[:len(upper)-3]
	case strings.HasSuffix(upper, "KB"):
		shift, numStr = 10, upper[:len(upper)-2]
	case strings.HasSuffix(upper, "K"):
		shift, numStr = 10, upper[:len(upper)-1]
	case strings.HasSuffix(upper, "B"):
		shift, numStr = 0, upper[:len(upper)-1]
	default:
		shift, numStr = 0, upper
	}
	v, err := strconv.ParseUint(strings.TrimSpace(numStr), 10, 64)
	if err != nil {
		return 0
	}
	if shift > 0 && v > (math.MaxUint64>>shift) {
		return 0
	}
	return v << shift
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
