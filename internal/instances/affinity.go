package instances

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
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
	var targetNodes, targetCPUs []uint32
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
