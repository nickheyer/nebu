package bench

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

var benchArchRegistry, _ = archs.New(archs.All())

var kvTypeBytes = map[string]float64{
	"f32":    4.0,
	"f16":    2.0,
	"bf16":   2.0,
	"q8_0":   1.0625,
	"q5_1":   0.75,
	"q5_0":   0.6875,
	"q4_1":   0.625,
	"q4_0":   0.5625,
	"iq4_nl": 0.5625,
}

func kvElementBytes(cacheType string) float64 {
	if w, ok := kvTypeBytes[strings.ToLower(strings.TrimSpace(cacheType))]; ok {
		return w
	}
	return 2.0
}

// estimateKVBytes estimates KV cache bytes for a model descriptor at contextCapacity tokens
// using the architecture family registry and K/V quantization widths.
func estimateKVBytes(stored *v1.StoredModel, contextCapacity, ubatch uint32, cacheTypeK, cacheTypeV string) uint64 {
	if stored == nil || stored.GetDescriptor_() == nil || contextCapacity == 0 || benchArchRegistry == nil {
		return 0
	}
	desc := stored.GetDescriptor_()
	params := formats.ParamsOf(desc.GetParams())
	fam := benchArchRegistry.Pick(desc.GetArchitecture(), params)
	if fam == nil {
		return 0
	}
	if ubatch == 0 {
		ubatch = 512
	}
	run := archs.Run{
		Context:   float64(contextCapacity),
		UBatch:    float64(ubatch),
		Sequences: 1,
	}
	elemsPerTok, err := archs.CachePerToken(fam, params, run)
	if err != nil || elemsPerTok <= 0 {
		return 0
	}
	kW := kvElementBytes(cacheTypeK)
	vW := kvElementBytes(cacheTypeV)
	return uint64(math.Round(float64(contextCapacity) * elemsPerTok * (kW + vW) / 2.0))
}

// populateOfflineTrialContext sets distinct context_capacity and effective_kv_bytes on an offline trial.
func populateOfflineTrialContext(trial *v1.BenchmarkTrial, stored *v1.StoredModel, fallbackCacheK, fallbackCacheV string) {
	if trial == nil {
		return
	}
	ctxCap := trial.GetDepthTokens() + trial.GetPromptTokens() + trial.GetCompletionTokens()
	trial.ContextCapacity = ctxCap

	ubatch := uint32(512)
	if raw := trial.GetPointParams()["n_ubatch"]; raw != "" {
		if v, ok := parsePositiveUint32(raw); ok {
			ubatch = v
		}
	}
	typeK := trial.GetPointParams()["type_k"]
	if typeK == "" {
		typeK = fallbackCacheK
	}
	typeV := trial.GetPointParams()["type_v"]
	if typeV == "" {
		typeV = fallbackCacheV
	}
	trial.EffectiveKvBytes = estimateKVBytes(stored, ctxCap, ubatch, typeK, typeV)
}

// onlineContextAndKV resolves allocated context capacity and effective KV cache bytes for a live instance.
func onlineContextAndKV(inst *v1.Instance, slot *v1.Slot, stored *v1.StoredModel) (contextCap uint32, kvBytes uint64) {
	if inst != nil {
		if inv := inst.GetInventory(); inv != nil && inv.GetContextLength() > 0 {
			contextCap = inv.GetContextLength()
		}
		if contextCap == 0 {
			for _, m := range []map[string]string{
				inst.GetParams(),
				inst.GetPlan().GetEffectiveParams(),
				inst.GetPlan().GetParams(),
			} {
				if v, ok := parsePositiveUint32(m["n_ctx"]); ok {
					contextCap = v
					break
				}
			}
		}
		var measuredKV uint64
		for _, meas := range inst.GetMeasurements() {
			if meas.GetKey() == "device.cache" || meas.GetKey() == "host.cache" {
				measuredKV += meas.GetBytes()
			}
		}
		if measuredKV > 0 {
			kvBytes = measuredKV
		} else if inst.GetPlan().GetCacheBytes() > 0 {
			kvBytes = inst.GetPlan().GetCacheBytes()
		}
	}
	if contextCap == 0 && slot != nil {
		for _, m := range []map[string]string{slot.GetRequest().GetParams(), slot.GetParams()} {
			if v, ok := parsePositiveUint32(m["n_ctx"]); ok {
				contextCap = v
				break
			}
		}
	}
	if kvBytes == 0 && contextCap > 0 && stored != nil {
		slotParams, _ := mergedSlotParams(slot, inst)
		ubatch := uint32(512)
		if v, ok := parsePositiveUint32(slotParams["n_ubatch"]); ok {
			ubatch = v
		}
		kvBytes = estimateKVBytes(stored, contextCap, ubatch, slotParams["cache_type_k"], slotParams["cache_type_v"])
	}
	return contextCap, kvBytes
}

// buildProductionMismatchWarnings warns when an offline sweep does not reproduce the production
// slot's context length, sequence concurrency, KV footprint, or VRAM footprint.
func buildProductionMismatchWarnings(
	slot *v1.Slot,
	liveInst *v1.Instance,
	stored *v1.StoredModel,
	trials []*v1.BenchmarkTrial,
	peakBenchVRAM uint64,
) []string {
	if slot == nil && liveInst == nil {
		return nil
	}
	slotLabel := "slot"
	if slot != nil && slot.GetName() != "" {
		slotLabel = fmt.Sprintf("slot %q", slot.GetName())
	} else if liveInst != nil && liveInst.GetName() != "" {
		slotLabel = fmt.Sprintf("instance %q", liveInst.GetName())
	}

	prodCtx, prodKV := onlineContextAndKV(liveInst, slot, stored)
	slotParams, _ := mergedSlotParams(slot, liveInst)

	var prodParallel uint32
	if v, ok := parsePositiveUint32(slotParams["n_parallel"]); ok {
		prodParallel = v
	}

	var prodVRAM uint64
	if liveInst != nil {
		for _, meas := range liveInst.GetMeasurements() {
			if meas.GetKey() == estimate.DeviceUsedKey && meas.GetBytes() > 0 {
				prodVRAM = meas.GetBytes()
				break
			}
		}
		if prodVRAM == 0 && liveInst.GetPlan() != nil {
			for _, pool := range liveInst.GetPlan().GetPools() {
				if pool.GetKind() == v1.PoolKind_POOL_KIND_DEVICE {
					prodVRAM += pool.GetUsedBytes()
				}
			}
		}
	}

	var maxTrialCtx uint32
	var maxTrialKV uint64
	for _, tr := range trials {
		if tr.GetError() != "" {
			continue
		}
		if tr.GetContextCapacity() > maxTrialCtx {
			maxTrialCtx = tr.GetContextCapacity()
		}
		if tr.GetEffectiveKvBytes() > maxTrialKV {
			maxTrialKV = tr.GetEffectiveKvBytes()
		}
	}

	var warnings []string
	add := func(msg string) {
		if msg != "" && !slices.Contains(warnings, msg) {
			warnings = append(warnings, msg)
		}
	}

	if prodCtx > 0 && maxTrialCtx > 0 && maxTrialCtx < prodCtx {
		add(fmt.Sprintf("offline sweep max context capacity (%d tokens) is smaller than production %s context (%d tokens); pass depth_tokens to reproduce long-context KV and compute pressure",
			maxTrialCtx, slotLabel, prodCtx))
	}
	if prodParallel > 1 {
		add(fmt.Sprintf("offline llama-bench tests single-sequence execution and does not reproduce production %s concurrency (n_parallel=%d)",
			slotLabel, prodParallel))
	}
	if prodKV > 0 && maxTrialKV > 0 && maxTrialKV*2 < prodKV {
		add(fmt.Sprintf("offline sweep estimated KV cache footprint (%s) is much smaller than production %s KV allocation (%s)",
			estimate.Human(maxTrialKV), slotLabel, estimate.Human(prodKV)))
	}
	if prodVRAM > 0 && peakBenchVRAM > 0 && float64(peakBenchVRAM) < float64(prodVRAM)*0.75 {
		add(fmt.Sprintf("offline sweep peak VRAM (%s) is below production %s memory footprint (%s)",
			estimate.Human(peakBenchVRAM), slotLabel, estimate.Human(prodVRAM)))
	}
	return warnings
}
