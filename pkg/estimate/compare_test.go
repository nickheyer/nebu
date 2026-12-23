package estimate_test

import (
	"math"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestCompareAllocationAndWeightsMissized(t *testing.T) {
	if got := estimate.CompareAllocation(nil, []*v1.Measurement{{Key: estimate.DeviceUsedKey, Bytes: 1}}); got != nil {
		t.Fatalf("nil plan should yield nil comparison: %+v", got)
	}
	plan := &v1.MemoryPlan{
		WeightsBytes:  20 * gib,
		CacheBytes:    4 * gib,
		OverheadBytes: 2 * gib,
		ComputeBytes:  1 * gib,
		ReserveBytes:  8 * gib,
		Pools: []*v1.PoolUsage{
			{PoolId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, UsedBytes: 16 * gib, CapacityBytes: 24 * gib},
			{PoolId: "host", Kind: v1.PoolKind_POOL_KIND_HOST, UsedBytes: 18 * gib, CapacityBytes: 128 * gib}, // 10 GiB weights + 8 GiB reserve
		},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 4 * gib, Count: 32},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 6 * gib, Count: 6},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "host", Bytes: 10 * gib, Count: 10},
		},
	}

	if got := estimate.CompareAllocation(plan, nil); got != nil {
		t.Fatalf("empty measurements should yield nil comparison: %+v", got)
	}

	// Exact match produces zero deltas and no weights mismatch.
	matched := []*v1.Measurement{
		{Key: estimate.DeviceUsedKey, Bytes: 16 * gib},
		{Key: estimate.DeviceUsedKey + ".gpu0", Bytes: 16 * gib},
		{Key: estimate.HostUsedKey, Bytes: 10 * gib},
		{Key: "device.weights", Bytes: 10 * gib},
		{Key: "host.weights", Bytes: 10 * gib},
		{Key: "device.cache", Bytes: 4 * gib},
		{Key: "device.compute", Bytes: 1 * gib},
	}
	cmp := estimate.CompareAllocation(plan, matched)
	if cmp == nil || cmp.GetWeightsMismatch() {
		t.Fatalf("matched allocation: %+v", cmp)
	}
	if cmp.GetDeviceTotal().GetDeltaBytes() != 0 || cmp.GetHostTotal().GetEstimatedBytes() != 10*gib || cmp.GetHostTotal().GetDeltaBytes() != 0 {
		t.Fatalf("matched totals: dev=%+v host=%+v", cmp.GetDeviceTotal(), cmp.GetHostTotal())
	}
	if len(cmp.GetDetails()) != 1 || cmp.GetDetails()[0].GetKey() != "device.used.gpu0" || cmp.GetDetails()[0].GetDeltaBytes() != 0 {
		t.Fatalf("per-pool details: %+v", cmp.GetDetails())
	}

	// MoE placement mismatch: runtime put 2 GiB less weights on GPU (-20%) and 2 GiB more on host (+20%).
	mismatched := []*v1.Measurement{
		{Key: estimate.DeviceUsedKey, Bytes: 14 * gib},
		{Key: estimate.HostUsedKey, Bytes: 12 * gib},
		{Key: "device.weights", Bytes: 8 * gib},
		{Key: "host.weights", Bytes: 12 * gib},
		{Key: "device.cache", Bytes: 4 * gib},
		{Key: "device.compute", Bytes: 1536 * mib},
	}
	cmp = estimate.CompareAllocation(plan, mismatched)
	if cmp == nil || !cmp.GetWeightsMismatch() || !estimate.WeightsMissized(plan, mismatched) {
		t.Fatalf("expected weights mismatch: %+v", cmp)
	}
	if got := cmp.GetDeviceWeights().GetDeltaBytes(); got != -int64(2*gib) {
		t.Fatalf("device weights delta = %d, want %d", got, -int64(2*gib))
	}
	if got := cmp.GetDeviceWeights().GetErrorPercent(); math.Abs(got-(-20.0)) > 1e-6 {
		t.Fatalf("device weights error = %f%%, want -20%%", got)
	}
	if got := cmp.GetHostWeights().GetDeltaBytes(); got != int64(2*gib) {
		t.Fatalf("host weights delta = %d, want %d", got, int64(2*gib))
	}
	if got := cmp.GetDeviceCompute().GetErrorPercent(); math.Abs(got-50.0) > 1e-6 {
		t.Fatalf("device compute error = %f%%, want +50%%", got)
	}
	if !strings.Contains(cmp.GetSummary(), "weights placement mismatch") {
		t.Fatalf("summary missing mismatch note: %q", cmp.GetSummary())
	}

	// Small host embedding drift (50 MiB on a 40 GiB model) must NOT trigger WeightsMissized.
	densePlan := &v1.MemoryPlan{
		WeightsBytes: 40 * gib,
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 40*gib - 300*mib, Count: 40},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, PoolId: "host", Bytes: 300 * mib, Count: 1},
		},
	}
	benign := []*v1.Measurement{
		{Key: "device.weights", Bytes: 40*gib - 300*mib},
		{Key: "host.weights", Bytes: 350 * mib},
	}
	if estimate.WeightsMissized(densePlan, benign) {
		t.Fatal("small host embedding variance should not flag weights mismatch")
	}

	// Fallback to breakdown device.self / host.self when OS probes did not report device.used / host.used.
	breakdownOnly := []*v1.Measurement{
		{Key: "device.self", Bytes: 15 * gib},
		{Key: "host.self", Bytes: 11 * gib},
	}
	cmp = estimate.CompareAllocation(plan, breakdownOnly)
	if cmp == nil || cmp.GetDeviceTotal().GetMeasuredBytes() != 15*gib || cmp.GetHostTotal().GetMeasuredBytes() != 11*gib {
		t.Fatalf("breakdown fallback: %+v", cmp)
	}

	// Symmetric total-weights share guard on device.weights: tiny device drift (<5% of total weights) is not a mismatch.
	hostHeavy := &v1.MemoryPlan{
		WeightsBytes: 40 * gib,
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 300 * mib, Count: 1},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "host", Bytes: 40*gib - 300*mib, Count: 40},
		},
	}
	if estimate.WeightsMissized(hostHeavy, []*v1.Measurement{
		{Key: "device.weights", Bytes: 400 * mib},
		{Key: "host.weights", Bytes: 40*gib - 400*mib},
	}) {
		t.Fatal("small device weight variance (<5% of total weights) should not flag weights mismatch")
	}

	// ServingBytes is deducted proportionally from per-pool device estimates in Details.
	multiGPU := &v1.MemoryPlan{
		WeightsBytes: 20 * gib,
		ServingBytes: 2 * gib,
		Pools: []*v1.PoolUsage{
			{PoolId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, UsedBytes: 12 * gib, CapacityBytes: 24 * gib},
			{PoolId: "gpu1", Kind: v1.PoolKind_POOL_KIND_DEVICE, UsedBytes: 12 * gib, CapacityBytes: 24 * gib},
		},
	}
	cmp = estimate.CompareAllocation(multiGPU, []*v1.Measurement{
		{Key: estimate.DeviceUsedKey, Bytes: 22 * gib},
		{Key: estimate.DeviceUsedKey + ".gpu0", Bytes: 11 * gib},
		{Key: estimate.DeviceUsedKey + ".gpu1", Bytes: 11 * gib},
	})
	if cmp.GetDeviceTotal().GetEstimatedBytes() != 22*gib || cmp.GetDeviceTotal().GetDeltaBytes() != 0 {
		t.Fatalf("multi-GPU device total: %+v", cmp.GetDeviceTotal())
	}
	if len(cmp.GetDetails()) != 2 || cmp.GetDetails()[0].GetEstimatedBytes() != 11*gib || cmp.GetDetails()[0].GetDeltaBytes() != 0 ||
		cmp.GetDetails()[1].GetEstimatedBytes() != 11*gib || cmp.GetDetails()[1].GetDeltaBytes() != 0 {
		t.Fatalf("multi-GPU per-pool serving deduction: %+v", cmp.GetDetails())
	}

	// Unified GPU plan omits bogus HostTotal vs 0 B when no separate POOL_KIND_HOST exists.
	unifiedGPU := &v1.MemoryPlan{
		WeightsBytes: 16 * gib,
		CacheBytes:   2 * gib,
		ComputeBytes: 1 * gib,
		Pools: []*v1.PoolUsage{
			{PoolId: "unified", Kind: v1.PoolKind_POOL_KIND_UNIFIED, UsedBytes: 19 * gib, CapacityBytes: 64 * gib},
		},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 16 * gib, Count: 32},
		},
	}
	cmp = estimate.CompareAllocation(unifiedGPU, []*v1.Measurement{
		{Key: estimate.DeviceUsedKey, Bytes: 19 * gib},
		{Key: estimate.HostUsedKey, Bytes: 19 * gib},
		{Key: "device.compute", Bytes: 1 * gib},
	})
	if cmp.GetHostTotal() != nil {
		t.Fatalf("unified GPU plan should not compare host.used against 0 B: %+v", cmp.GetHostTotal())
	}
	if cmp.GetDeviceCompute().GetEstimatedBytes() != 1*gib {
		t.Fatalf("unified GPU plan should estimate device compute: %+v", cmp.GetDeviceCompute())
	}

	// Host-only unified plan compares host.used against unified pool usage, places cache on host, and includes host cache in summary.
	unifiedHost := &v1.MemoryPlan{
		WeightsBytes: 16 * gib,
		CacheBytes:   2 * gib,
		ComputeBytes: 1 * gib,
		Pools: []*v1.PoolUsage{
			{PoolId: "unified", Kind: v1.PoolKind_POOL_KIND_UNIFIED, UsedBytes: 19 * gib, CapacityBytes: 64 * gib},
		},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "host", Bytes: 16 * gib, Count: 32},
		},
	}
	cmp = estimate.CompareAllocation(unifiedHost, []*v1.Measurement{
		{Key: estimate.HostUsedKey, Bytes: 19 * gib},
		{Key: "host.cache", Bytes: 2 * gib},
		{Key: "device.compute", Bytes: 0},
	})
	if cmp.GetHostTotal().GetEstimatedBytes() != 19*gib || cmp.GetHostTotal().GetDeltaBytes() != 0 {
		t.Fatalf("host-only unified host_total: %+v", cmp.GetHostTotal())
	}
	if cmp.GetHostCache().GetEstimatedBytes() != 2*gib || cmp.GetHostCache().GetDeltaBytes() != 0 {
		t.Fatalf("host-only unified host_cache: %+v", cmp.GetHostCache())
	}
	if cmp.GetDeviceCompute().GetEstimatedBytes() != 0 {
		t.Fatalf("host-only unified should not estimate device compute: %+v", cmp.GetDeviceCompute())
	}
	if !strings.Contains(cmp.GetSummary(), "host cache") {
		t.Fatalf("summary missing host cache: %q", cmp.GetSummary())
	}
}
