package instances

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/text"
)

const (
	mmapMempolicyWarning = "NUMA memory policy is set with mmap weight loading; file-backed page cache may reside on remote nodes (consider load_mode=none or dio)"

	// numaLoadModeMinHeadroom reserves free RAM on target NUMA nodes before auto-promoting
	// mmap weight loading to anonymous load_mode=none under bind/preferred policies.
	numaLoadModeMinHeadroom = 4 << 30
)

// The process affinity policy this launch carries from its seat or slot, nil when unconfigured.
func (p *prepared) affinity() *v1.Affinity {
	if p == nil {
		return nil
	}
	if p.seat != nil && affinity.Enabled(p.seat.GetAffinity()) {
		return p.seat.GetAffinity()
	}
	if p.res != nil && affinity.Enabled(p.res.Affinity) {
		return p.res.Affinity
	}
	return nil
}

// The devices used to resolve GPU-local NUMA placement for one rank or for pre-launch validation.
func launchAffinityDevices(p *prepared, cmdDevices []*v1.Device) []*v1.Device {
	if len(cmdDevices) > 0 {
		return cmdDevices
	}
	if p == nil {
		return nil
	}
	if p.seat != nil {
		return seatDevices(p.profile, p.seat.GetDevices())
	}
	if p.res.placement() == v1.Placement_PLACEMENT_HOST {
		return nil
	}
	if devs := slotDevices(p.planned, p.res); len(devs) > 0 {
		return devs
	}
	var out []*v1.Device
	for _, d := range p.planned.GetDevices() {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			out = append(out, d)
		}
	}
	return out
}

// Measures post-launch CPU affinity and NUMA memory distribution for pid.
func (m *Manager) measureAffinity(pid int) affinity.Observed {
	if m.MeasureAffinity != nil {
		return m.MeasureAffinity(pid)
	}
	return affinity.Measure(pid)
}

// Evaluates post-launch CPU affinity and NUMA memory locality across every rank of in.
func (m *Manager) evaluateAffinity(h *tasks.Handle, in *instance) (*v1.AffinityReport, []*v1.AffinityReport, []*v1.Measurement) {
	in.mu.Lock()
	plans := slices.Clone(in.affinityPlans)
	applied := slices.Clone(in.affinityApplied)
	in.mu.Unlock()
	if len(plans) == 0 {
		return nil, nil, nil
	}
	hasAny := false
	for _, pl := range plans {
		if pl != nil {
			hasAny = true
			break
		}
	}
	if !hasAny {
		return nil, nil, nil
	}

	refs := rankRefs(in.snapshot())
	reports := make([]*v1.AffinityReport, len(plans))
	for i, pl := range plans {
		if pl == nil {
			continue
		}
		var app affinity.Applied
		if i < len(applied) {
			app = applied[i]
		}
		var pid int
		if i < len(refs) {
			pid = int(refs[i].pid)
		}
		obs := m.measureAffinity(pid)
		rep := affinity.Evaluate(pl, app, obs)
		reports[i] = rep
		prefix := "affinity"
		if len(plans) > 1 {
			prefix = fmt.Sprintf("rank %d affinity", i)
		}
		status := "achieved"
		if !rep.GetAchieved() {
			status = "degraded"
		}
		if rep.GetDetail() != "" {
			h.Logf("%s (%s): %s", prefix, status, rep.GetDetail())
		} else {
			h.Logf("%s: %s", prefix, status)
		}
		for _, w := range rep.GetWarnings() {
			h.Logf("%s warning: %s", prefix, w)
		}
	}

	var instReport *v1.AffinityReport
	if len(reports) == 1 {
		instReport = reports[0]
	} else {
		instReport = aggregateAffinityReports(reports)
	}
	if instReport == nil {
		return nil, nil, nil
	}

	var extra []*v1.Measurement
	for _, nm := range instReport.GetMemoryNodes() {
		if nm.GetBytes() == 0 {
			continue
		}
		extra = append(extra, &v1.Measurement{
			Key:   fmt.Sprintf("host.numa.node%d", nm.GetNode()),
			Bytes: nm.GetBytes(),
			Line:  fmt.Sprintf("anon %s, file %s", estimate.Human(nm.GetAnonBytes()), estimate.Human(nm.GetFileBytes())),
		})
	}
	return instReport, reports, extra
}

// Aggregates per-rank placement reports into one summary report on the instance record.
func aggregateAffinityReports(reports []*v1.AffinityReport) *v1.AffinityReport {
	var valid []*v1.AffinityReport
	for _, r := range reports {
		if r != nil {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	if len(valid) == 1 {
		return proto.Clone(valid[0]).(*v1.AffinityReport)
	}

	out := &v1.AffinityReport{
		Requested:           proto.Clone(valid[0].GetRequested()).(*v1.Affinity),
		CpuAffinityApplied:  true,
		MemoryPolicyApplied: true,
		Achieved:            true,
	}
	type totals struct{ bytes, anon, file uint64 }
	byNode := map[uint32]*totals{}
	var targetNodes, targetCPUs, targetCacheDomains []uint32
	var obsCPUs, obsPols, details []string
	seenCPU, seenPol, seenWarn := map[string]bool{}, map[string]bool{}, map[string]bool{}

	for i, r := range valid {
		if !r.GetCpuAffinityApplied() {
			out.CpuAffinityApplied = false
		}
		if !r.GetMemoryPolicyApplied() {
			out.MemoryPolicyApplied = false
		}
		if !r.GetAchieved() {
			out.Achieved = false
		}
		targetNodes = append(targetNodes, r.GetTargetNodes()...)
		targetCPUs = append(targetCPUs, r.GetTargetCpus()...)
		targetCacheDomains = append(targetCacheDomains, r.GetTargetCacheDomains()...)
		if c := r.GetObservedCpus(); c != "" && !seenCPU[c] {
			seenCPU[c] = true
			obsCPUs = append(obsCPUs, c)
		}
		if p := r.GetObservedMemoryPolicy(); p != "" && !seenPol[p] {
			seenPol[p] = true
			obsPols = append(obsPols, p)
		}
		for _, nm := range r.GetMemoryNodes() {
			t := byNode[nm.GetNode()]
			if t == nil {
				t = &totals{}
				byNode[nm.GetNode()] = t
			}
			t.bytes += nm.GetBytes()
			t.anon += nm.GetAnonBytes()
			t.file += nm.GetFileBytes()
		}
		for _, w := range r.GetWarnings() {
			tagged := fmt.Sprintf("rank %d: %s", i, w)
			if !seenWarn[tagged] {
				seenWarn[tagged] = true
				out.Warnings = append(out.Warnings, tagged)
			}
		}
		if r.GetDetail() != "" {
			details = append(details, fmt.Sprintf("rank %d: %s", i, r.GetDetail()))
		}
	}

	slices.Sort(targetNodes)
	out.TargetNodes = slices.Compact(targetNodes)
	slices.Sort(targetCPUs)
	out.TargetCpus = slices.Compact(targetCPUs)
	slices.Sort(targetCacheDomains)
	out.TargetCacheDomains = slices.Compact(targetCacheDomains)
	out.ObservedCpus = strings.Join(obsCPUs, "; ")
	out.ObservedMemoryPolicy = strings.Join(obsPols, "; ")

	targetSet := map[uint32]bool{}
	for _, n := range out.TargetNodes {
		targetSet[n] = true
	}
	var nodeIDs []uint32
	for id := range byNode {
		nodeIDs = append(nodeIDs, id)
	}
	slices.Sort(nodeIDs)
	var totalBytes, localBytes, totalAnon, localAnon uint64
	for _, id := range nodeIDs {
		t := byNode[id]
		out.MemoryNodes = append(out.MemoryNodes, &v1.NumaMemory{
			Node:      id,
			Bytes:     t.bytes,
			AnonBytes: t.anon,
			FileBytes: t.file,
		})
		totalBytes += t.bytes
		totalAnon += t.anon
		if targetSet[id] {
			localBytes += t.bytes
			localAnon += t.anon
		}
	}
	if totalBytes > 0 {
		out.LocalMemoryRatio = float64(localBytes) / float64(totalBytes)
	}
	if totalAnon > 0 {
		out.LocalAnonRatio = float64(localAnon) / float64(totalAnon)
	}
	out.Detail = strings.Join(details, "; ")
	return out
}

// Coordinates llama.cpp launch arguments with a resolved affinity plan: sets unset/default
// threads to match pinned CPUs and appends a non-blocking warning when bind/preferred NUMA
// memory policy is combined with mmap weight loading.
func coordinateAffinityLaunch(runtimeID string, helper bool, plan *affinity.Plan, args []string, params map[string]string) ([]string, map[string]string, int) {
	if plan == nil || runtimeID != "llamacpp" || helper {
		return args, nil, 0
	}
	updatedArgs := args
	var updatedParams map[string]string
	var threadsSet int
	if plan.ApplyCPU && len(plan.TargetCPUs) > 0 {
		if nextArgs, ok := applyAffinityThreads(args, params, len(plan.TargetCPUs)); ok {
			updatedArgs = nextArgs
			updatedParams = maps.Clone(params)
			if updatedParams == nil {
				updatedParams = map[string]string{}
			}
			updatedParams["threads"] = strconv.Itoa(len(plan.TargetCPUs))
			threadsSet = len(plan.TargetCPUs)
		}
	}
	if plan.ApplyMemory && (plan.MemoryPolicy == v1.MemoryPolicy_MEMORY_POLICY_BIND || plan.MemoryPolicy == v1.MemoryPolicy_MEMORY_POLICY_PREFERRED) {
		if llamaUsesMmapWeightLoading(updatedArgs, params) {
			plan.Warnings = append(plan.Warnings, mmapMempolicyWarning)
		}
	}
	return updatedArgs, updatedParams, threadsSet
}

// Replaces default/non-positive --threads or -t flags with targetCPUs, or appends --threads
// when unset. Leaves explicit positive thread counts and --threads-batch untouched.
func applyAffinityThreads(args []string, params map[string]string, targetCPUs int) ([]string, bool) {
	if targetCPUs <= 0 {
		return args, false
	}
	type replacement struct {
		idx    int
		prefix string
	}
	var replace []replacement
	sawFlag := false

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--threads" || a == "-t":
			sawFlag = true
			if i+1 >= len(args) {
				return args, false
			}
			n, err := strconv.Atoi(strings.TrimSpace(args[i+1]))
			if err != nil || n > 0 {
				return args, false
			}
			replace = append(replace, replacement{idx: i + 1})
			i++
		case strings.HasPrefix(a, "--threads="):
			sawFlag = true
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(a, "--threads=")))
			if err != nil || n > 0 {
				return args, false
			}
			replace = append(replace, replacement{idx: i, prefix: "--threads="})
		case strings.HasPrefix(a, "-t="):
			sawFlag = true
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(a, "-t=")))
			if err != nil || n > 0 {
				return args, false
			}
			replace = append(replace, replacement{idx: i, prefix: "-t="})
		case len(a) > 2 && strings.HasPrefix(a, "-t"):
			n, err := strconv.Atoi(a[2:])
			if err != nil {
				continue
			}
			sawFlag = true
			if n > 0 {
				return args, false
			}
			replace = append(replace, replacement{idx: i, prefix: "-t"})
		}
	}
	if !sawFlag && params != nil {
		if v := strings.TrimSpace(params["threads"]); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				return args, false
			}
		}
	}

	out := slices.Clone(args)
	val := strconv.Itoa(targetCPUs)
	if len(replace) > 0 {
		for _, r := range replace {
			out[r.idx] = r.prefix + val
		}
		return out, true
	}
	return append(out, "--threads", val), true
}

// Reports whether llama.cpp weight loading relies on mmap (unset, auto, mmap, or mmap+mlock)
// rather than private/direct I/O loading (none, dio, or mlock without mmap).
func llamaUsesMmapWeightLoading(args []string, params map[string]string) bool {
	usesMmap := true
	if params != nil {
		if mode := strings.TrimSpace(params["load_mode"]); mode != "" {
			usesMmap = loadModeUsesMmap(mode)
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--no-mmap" || a == "--direct-io" || a == "-dio":
			usesMmap = false
		case a == "--mmap":
			usesMmap = true
		case a == "--load-mode" && i+1 < len(args):
			usesMmap = loadModeUsesMmap(args[i+1])
			i++
		case strings.HasPrefix(a, "--load-mode="):
			usesMmap = loadModeUsesMmap(strings.TrimPrefix(a, "--load-mode="))
		}
	}
	return usesMmap
}

func loadModeUsesMmap(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "none", "dio", "mlock":
		return false
	default:
		return true
	}
}

// promoteNumaLoadMode switches automatic (unset or "auto") llama.cpp weight loading to
// load_mode=none when a multi-NUMA host pins memory via bind/preferred to a subset of
// nodes and planned host-resident weights fit inside target-node available RAM.
// Explicit load_mode settings and CLI flags are preserved untouched.
func promoteNumaLoadMode(
	runtimeID string,
	helper bool,
	plan *affinity.Plan,
	topo *v1.NumaTopology,
	memPlan *v1.MemoryPlan,
	install *v1.Install,
	args []string,
	params map[string]string,
) ([]string, map[string]string, string, bool) {
	if plan == nil || runtimeID != "llamacpp" || helper || topo == nil || memPlan == nil {
		return args, params, "", false
	}
	if !plan.ApplyMemory || (plan.MemoryPolicy != v1.MemoryPolicy_MEMORY_POLICY_BIND && plan.MemoryPolicy != v1.MemoryPolicy_MEMORY_POLICY_PREFERRED) {
		return args, params, "", false
	}
	if len(topo.GetNodes()) < 2 || len(plan.TargetNodes) == 0 || len(plan.TargetNodes) >= len(topo.GetNodes()) {
		return args, params, "", false
	}
	if !llamaLoadModeIsAutomatic(args, params) {
		return args, params, "", false
	}
	if tier := memPlan.GetPlacementTier(); tier == "nvme-stream" || tier == "selective-pin" {
		return args, params, "", false
	}

	hostNeed := plannedHostWeightNeed(memPlan)
	if hostNeed == 0 {
		return args, params, "", false
	}
	localAvail := numaNodesAvailableBytes(topo, plan.TargetNodes)
	if localAvail == 0 || hostNeed > localAvail || localAvail-hostNeed < numaLoadModeMinHeadroom {
		return args, params, "", false
	}

	nextArgs, ok := applyLlamaLoadModeNone(args, install)
	if !ok {
		return args, params, "", false
	}
	nextParams := maps.Clone(params)
	if nextParams == nil {
		nextParams = map[string]string{}
	}
	nextParams["load_mode"] = "none"
	detail := fmt.Sprintf("promoted automatic load_mode to none for NUMA %s locality (%s host memory fits in %s available on node(s) %s)",
		affinity.FormatMemoryPolicy(plan.MemoryPolicy), estimate.Human(hostNeed), estimate.Human(localAvail), affinity.FormatList(plan.TargetNodes))
	return nextArgs, nextParams, detail, true
}

// llamaLoadModeIsAutomatic reports whether neither params nor CLI args specify an explicit
// non-auto weight loading mode.
func llamaLoadModeIsAutomatic(args []string, params map[string]string) bool {
	if params != nil {
		if mode := strings.TrimSpace(params["load_mode"]); mode != "" && !strings.EqualFold(mode, "auto") {
			return false
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--mmap" || a == "--no-mmap" || a == "--mlock" || a == "--direct-io" || a == "-dio":
			return false
		case a == "--load-mode":
			if i+1 >= len(args) {
				return false
			}
			if v := strings.TrimSpace(args[i+1]); v != "" && !strings.EqualFold(v, "auto") {
				return false
			}
			i++
		case strings.HasPrefix(a, "--load-mode="):
			if v := strings.TrimSpace(strings.TrimPrefix(a, "--load-mode=")); v != "" && !strings.EqualFold(v, "auto") {
				return false
			}
		}
	}
	return true
}

// plannedHostWeightNeed returns the estimated host memory required when memPlan places
// model weights in host RAM, or 0 when all model weights reside on device memory.
func plannedHostWeightNeed(memPlan *v1.MemoryPlan) uint64 {
	if memPlan == nil {
		return 0
	}
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	var hostWeights uint64
	for _, pl := range memPlan.GetPlacements() {
		if pl.GetPoolId() == hostPool {
			hostWeights += pl.GetBytes()
		}
	}
	if hostWeights == 0 {
		return 0
	}
	var hostPoolUsed uint64
	for _, pu := range memPlan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_HOST {
			hostPoolUsed += pu.GetUsedBytes()
		}
	}
	return max(hostWeights, hostPoolUsed)
}

func numaNodesAvailableBytes(topo *v1.NumaTopology, targetNodes []uint32) uint64 {
	if topo == nil || len(targetNodes) == 0 {
		return 0
	}
	byID := make(map[uint32]*v1.NumaNode, len(topo.GetNodes()))
	for _, n := range topo.GetNodes() {
		byID[n.GetId()] = n
	}
	var total uint64
	for _, id := range targetNodes {
		n := byID[id]
		if n == nil {
			continue
		}
		avail := n.GetMemoryAvailableBytes()
		if avail == 0 {
			avail = n.GetMemoryFreeBytes()
		}
		total += avail
	}
	return total
}

func applyLlamaLoadModeNone(args []string, install *v1.Install) ([]string, bool) {
	out := slices.Clone(args)
	replaced := false
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == "--load-mode" && i+1 < len(out):
			out[i+1] = "none"
			replaced = true
			i++
		case strings.HasPrefix(out[i], "--load-mode="):
			out[i] = "--load-mode=none"
			replaced = true
		}
	}
	if replaced {
		return out, true
	}
	flags, err := runtimes.LlamaLoadModeArgs(install, "none")
	if err != nil || len(flags) == 0 {
		return args, false
	}
	return append(out, flags...), true
}
