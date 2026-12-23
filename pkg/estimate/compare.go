package estimate

import (
	"fmt"
	"math"
	"slices"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

// CompareAllocation compares planned allocations against measurements collected at readiness.
// It returns nil when plan is nil or no comparable measurements are present.
func CompareAllocation(plan *v1.MemoryPlan, measurements []*v1.Measurement) *v1.AllocationComparison {
	if plan == nil || len(measurements) == 0 {
		return nil
	}
	got := measurementMap(measurements)
	est := plannedBreakdown(plan)

	comp := &v1.AllocationComparison{
		WeightsMismatch: WeightsMissized(plan, measurements),
	}
	if v, ok := firstMeasured(got, DeviceUsedKey, "device.self"); ok {
		comp.DeviceTotal = makeDelta(DeviceUsedKey, est.deviceTotal, v)
	}
	if !est.unifiedOnly || est.hostTotal > 0 {
		if v, ok := firstMeasured(got, HostUsedKey, "host.self"); ok {
			comp.HostTotal = makeDelta(HostUsedKey, est.hostTotal, v)
		}
	}
	if v, ok := got["device.weights"]; ok {
		comp.DeviceWeights = makeDelta("device.weights", est.deviceWeights, v)
	}
	if v, ok := got["host.weights"]; ok {
		comp.HostWeights = makeDelta("host.weights", est.hostWeights, v)
	}
	if v, ok := got["device.cache"]; ok {
		comp.DeviceCache = makeDelta("device.cache", est.deviceCache, v)
	}
	if v, ok := got["host.cache"]; ok {
		comp.HostCache = makeDelta("host.cache", est.hostCache, v)
	}
	if v, ok := got["device.compute"]; ok {
		comp.DeviceCompute = makeDelta("device.compute", est.deviceCompute, v)
	}

	poolEst := poolEstimates(plan)
	var detailKeys []string
	for k := range got {
		if strings.HasPrefix(k, devicePoolUsedPrefix) {
			detailKeys = append(detailKeys, k)
		}
	}
	slices.Sort(detailKeys)
	for _, k := range detailKeys {
		poolID := strings.TrimPrefix(k, devicePoolUsedPrefix)
		comp.Details = append(comp.Details, makeDelta(k, poolEst[poolID], got[k]))
	}

	if comp.DeviceTotal == nil && comp.HostTotal == nil &&
		comp.DeviceWeights == nil && comp.HostWeights == nil &&
		comp.DeviceCache == nil && comp.HostCache == nil &&
		comp.DeviceCompute == nil && len(comp.Details) == 0 {
		return nil
	}
	comp.Summary = formatAllocationSummary(comp)
	return comp
}

// WeightsMissized reports whether measured device or host weight allocations diverge enough from
// plan to indicate a placement mismatch, guarding overhead calibration against skewed samples.
func WeightsMissized(plan *v1.MemoryPlan, measurements []*v1.Measurement) bool {
	if plan == nil || len(measurements) == 0 {
		return false
	}
	got := measurementMap(measurements)
	est := plannedBreakdown(plan)
	totalWeights := plan.GetWeightsBytes()

	if measDev, ok := got["device.weights"]; ok {
		if sideWeightsMissized(est.deviceWeights, measDev, totalWeights) {
			return true
		}
	}
	if measHost, ok := got["host.weights"]; ok {
		if sideWeightsMissized(est.hostWeights, measHost, totalWeights) {
			return true
		}
	}
	return false
}

const (
	weightsMismatchRel   = 0.10
	weightsShareMin      = 0.05
	devicePoolUsedPrefix = DeviceUsedKey + "."
)

type plannedEstimates struct {
	unifiedOnly   bool
	deviceTotal   uint64
	hostTotal     uint64
	deviceWeights uint64
	hostWeights   uint64
	deviceCache   uint64
	hostCache     uint64
	deviceCompute uint64
}

func sideWeightsMissized(estSide, measSide, totalWeights uint64) bool {
	var relExceeds bool
	if estSide == 0 {
		relExceeds = measSide > 0
	} else {
		relExceeds = math.Abs(float64(measSide)/float64(estSide)-1) > weightsMismatchRel
	}
	if !relExceeds {
		return false
	}
	if totalWeights == 0 {
		return true
	}
	return float64(absDiffUint64(measSide, estSide))/float64(totalWeights) > weightsShareMin
}

func unifiedOnlyPlan(plan *v1.MemoryPlan) bool {
	hasUnified := false
	for _, pu := range plan.GetPools() {
		switch pu.GetKind() {
		case v1.PoolKind_POOL_KIND_UNIFIED:
			hasUnified = true
		case v1.PoolKind_POOL_KIND_DEVICE, v1.PoolKind_POOL_KIND_HOST:
			return false
		}
	}
	return hasUnified
}

func poolEstimates(plan *v1.MemoryPlan) map[string]uint64 {
	var devPoolTotal uint64
	for _, pu := range plan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_DEVICE || pu.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED {
			devPoolTotal += pu.GetUsedBytes()
		}
	}
	serving := min(devPoolTotal, plan.GetServingBytes())
	out := make(map[string]uint64, len(plan.GetPools()))
	for _, pu := range plan.GetPools() {
		used := pu.GetUsedBytes()
		if serving > 0 && devPoolTotal > 0 && (pu.GetKind() == v1.PoolKind_POOL_KIND_DEVICE || pu.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED) {
			share := uint64(math.Round(float64(serving) * float64(used) / float64(devPoolTotal)))
			used -= min(used, share)
		}
		out[pu.GetPoolId()] = used
	}
	return out
}

func plannedBreakdown(plan *v1.MemoryPlan) plannedEstimates {
	unifiedOnly := unifiedOnlyPlan(plan)
	devPlanned := PlannedDevice(plan)
	idleDev := devPlanned - min(devPlanned, plan.GetServingBytes())
	est := plannedEstimates{
		unifiedOnly: unifiedOnly,
		deviceTotal: idleDev,
		hostTotal:   IdleHost(plan),
	}
	devSide := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)
	hostSide := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	var devLayers, hostLayers uint64
	for _, pl := range plan.GetPlacements() {
		switch pl.GetPoolId() {
		case devSide:
			est.deviceWeights += pl.GetBytes()
			if pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER {
				devLayers += uint64(pl.GetCount())
			}
		case hostSide:
			est.hostWeights += pl.GetBytes()
			if pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER {
				hostLayers += uint64(pl.GetCount())
			}
		}
	}
	hostOnlyUnified := unifiedOnly && est.deviceWeights == 0 && est.hostWeights > 0 && devLayers == 0
	if hostOnlyUnified {
		est.deviceTotal = 0
		est.hostTotal = idleDev
	}
	cache := plan.GetCacheBytes()
	switch {
	case plan.GetParams()["kv_offload"] == "off", hostOnlyUnified, est.deviceTotal == 0 && PlannedHost(plan) > 0:
		est.hostCache = cache
	case devLayers+hostLayers > 0 && hostLayers > 0:
		est.deviceCache = uint64(math.Round(float64(cache) * float64(devLayers) / float64(devLayers+hostLayers)))
		est.hostCache = cache - min(cache, est.deviceCache)
	default:
		est.deviceCache = cache
	}
	if est.deviceTotal > 0 && !hostOnlyUnified {
		est.deviceCompute = plan.GetComputeBytes()
	}
	return est
}

func measurementMap(list []*v1.Measurement) map[string]uint64 {
	out := make(map[string]uint64, len(list))
	for _, m := range list {
		if m.GetKey() != "" {
			out[m.GetKey()] = m.GetBytes()
		}
	}
	return out
}

func firstMeasured(m map[string]uint64, keys ...string) (uint64, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return 0, false
}

func makeDelta(key string, estimated, measured uint64) *v1.AllocationDelta {
	delta := int64(measured) - int64(estimated)
	var errPct float64
	if estimated > 0 {
		errPct = float64(delta) * 100 / float64(estimated)
	}
	return &v1.AllocationDelta{
		Key:            key,
		EstimatedBytes: estimated,
		MeasuredBytes:  measured,
		DeltaBytes:     delta,
		ErrorPercent:   errPct,
	}
}

func absDiffUint64(a, b uint64) uint64 {
	if a >= b {
		return a - b
	}
	return b - a
}

func formatAllocationSummary(c *v1.AllocationComparison) string {
	type part struct {
		label string
		delta *v1.AllocationDelta
	}
	items := []part{
		{"device", c.GetDeviceTotal()},
		{"host", c.GetHostTotal()},
		{"device weights", c.GetDeviceWeights()},
		{"host weights", c.GetHostWeights()},
		{"device cache", c.GetDeviceCache()},
		{"host cache", c.GetHostCache()},
		{"device compute", c.GetDeviceCompute()},
	}
	var out []string
	for _, it := range items {
		d := it.delta
		if d == nil {
			continue
		}
		entry := fmt.Sprintf("%s %s vs %s est (%s", it.label, Human(d.GetMeasuredBytes()), Human(d.GetEstimatedBytes()), formatSignedBytes(d.GetDeltaBytes()))
		if d.GetEstimatedBytes() > 0 {
			entry += fmt.Sprintf(", %+.1f%%", d.GetErrorPercent())
		}
		entry += ")"
		out = append(out, entry)
	}
	if c.GetWeightsMismatch() {
		out = append(out, "weights placement mismatch")
	}
	return strings.Join(out, "; ")
}

func formatSignedBytes(delta int64) string {
	if delta < 0 {
		return "-" + Human(uint64(-delta))
	}
	return "+" + Human(uint64(delta))
}
