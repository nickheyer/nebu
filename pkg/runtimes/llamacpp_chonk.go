package runtimes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

// MoECacheStats holds parsed values from a chonk.cpp MOE_CACHE_STATS JSON log line.
type MoECacheStats struct {
	Layers                   uint64  `json:"layers"`
	Tokens                   uint64  `json:"tokens"`
	Lookups                  uint64  `json:"lookups"`
	Hits                     uint64  `json:"hits"`
	GPUMisses                uint64  `json:"gpu_misses"`
	CPUMisses                uint64  `json:"cpu_misses"`
	HitRatePct               float64 `json:"hit_rate_pct"`    // Percent of lookups satisfied from device cache (0–100).
	H2DBytes                 uint64  `json:"h2d_bytes"`       // Host-to-device bytes copied on cache misses.
	H2DMiBPerTok             float64 `json:"h2d_mib_per_tok"` // Host-to-device MiB transferred per generated token.
	PrefetchIssued           uint64  `json:"prefetch_issued"`
	PrefetchHits             uint64  `json:"prefetch_hits"`
	PrefetchBytes            uint64  `json:"prefetch_bytes"`
	PrefillStreamBatches     uint64  `json:"prefill_stream_batches"`
	PrefillLayersStaged      uint64  `json:"prefill_layers_staged"`
	PrefillH2DBytes          uint64  `json:"prefill_h2d_bytes"`
	PrefillD2DBytes          uint64  `json:"prefill_d2d_bytes"`
	PrefillCachedPairsReused uint64  `json:"prefill_cached_pairs_reused"`
	PrefillH2DPairs          uint64  `json:"prefill_h2d_pairs"`
	PrefillLeasedMiB         float64 `json:"prefill_leased_mib"` // Device MiB leased for prefill streaming staging.
	PrefillFallbackCount     uint64  `json:"prefill_fallback_count"`
	PrefillSelective         int     `json:"prefill_selective"` // 1 when selective prefill streaming is active, 0 otherwise.
	PrefillSelectedPairs     uint64  `json:"prefill_selected_pairs"`
	PrefillSkippedPairs      uint64  `json:"prefill_skipped_pairs"`
	PrefillIDSSyncMs         float64 `json:"prefill_ids_sync_ms"` // Milliseconds spent syncing routed expert IDs to host.
	PrefillStageMs           float64 `json:"prefill_stage_ms"`    // Milliseconds spent staging prefill experts.
	PrefillDrainMs           float64 `json:"prefill_drain_ms"`    // Milliseconds spent draining staged prefill copies.
}

// ChonkProfile holds parsed values from a chonk.cpp CHONK_PROFILE log line.
type ChonkProfile struct {
	CUDAContext       string // Hex pointer string printed as cuda_context=0x...
	Device            int    // CUDA device ordinal reported by the graph cache.
	GraphReplays      uint64
	GraphCaptures     uint64
	GraphUpdates      uint64
	GraphUpdateFails  uint64
	GraphEager        uint64
	EagerDisabled     uint64
	EagerIncompatible uint64
	EagerWarmup       uint64
	WarmupResets      uint64
	Evictions         uint64
	Invalidations     uint64
}

// ParseMoECacheStats returns the latest parsed MOE_CACHE_STATS JSON record and its raw log line.
func ParseMoECacheStats(lines []string) (*MoECacheStats, string, bool) {
	const marker = "MOE_CACHE_STATS "
	var best *MoECacheStats
	var bestLine string
	for _, line := range lines {
		idx := strings.Index(line, marker)
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(line[idx+len(marker):])
		brace := strings.IndexByte(rest, '{')
		if brace < 0 {
			continue
		}
		var raw map[string]json.RawMessage
		if err := json.NewDecoder(bytes.NewBufferString(rest[brace:])).Decode(&raw); err != nil {
			continue
		}
		if !hasMoECacheStatsField(raw) {
			continue
		}
		var st MoECacheStats
		if err := json.NewDecoder(bytes.NewBufferString(rest[brace:])).Decode(&st); err != nil {
			continue
		}
		cp := st
		best = &cp
		bestLine = line
	}
	if best == nil {
		return nil, "", false
	}
	return best, bestLine, true
}

// ParseChonkProfile returns the latest parsed CHONK_PROFILE record and its raw log line.
func ParseChonkProfile(lines []string) (*ChonkProfile, string, bool) {
	const marker = "CHONK_PROFILE "
	var best *ChonkProfile
	var bestLine string
	for _, line := range lines {
		idx := strings.Index(line, marker)
		if idx < 0 {
			continue
		}
		var prof ChonkProfile
		matched := 0
		for _, tok := range strings.Fields(line[idx+len(marker):]) {
			key, val, ok := strings.Cut(tok, "=")
			if !ok || val == "" {
				continue
			}
			val = strings.TrimRight(val, ",.;")
			switch key {
			case "cuda_context":
				prof.CUDAContext = val
				matched++
			case "device":
				if n, err := strconv.Atoi(val); err == nil {
					prof.Device = n
					matched++
				}
			case "graph_replays":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.GraphReplays = n
					matched++
				}
			case "graph_captures":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.GraphCaptures = n
					matched++
				}
			case "graph_updates":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.GraphUpdates = n
					matched++
				}
			case "graph_update_fails":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.GraphUpdateFails = n
					matched++
				}
			case "graph_eager":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.GraphEager = n
					matched++
				}
			case "eager_disabled":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.EagerDisabled = n
					matched++
				}
			case "eager_incompatible":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.EagerIncompatible = n
					matched++
				}
			case "eager_warmup":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.EagerWarmup = n
					matched++
				}
			case "warmup_resets":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.WarmupResets = n
					matched++
				}
			case "evictions":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.Evictions = n
					matched++
				}
			case "invalidations":
				if n, err := strconv.ParseUint(val, 10, 64); err == nil {
					prof.Invalidations = n
					matched++
				}
			}
		}
		if matched == 0 {
			continue
		}
		cp := prof
		best = &cp
		bestLine = line
	}
	if best == nil {
		return nil, "", false
	}
	return best, bestLine, true
}

// DiagnoseChonkStats inspects MOE_CACHE_STATS and CHONK_PROFILE lines against launch env
// variables and reports silent-fallback or graph-thrashing conditions.
func DiagnoseChonkStats(lines []string, env map[string]string) []string {
	var diags []string
	if st, _, ok := ParseMoECacheStats(lines); ok {
		prefetchOn := env["LLAMA_CHONK_MOE_PREFETCH"] == "1" || env["LLAMA_NEMOCHONK_MOE_PREFETCH"] == "1"
		if prefetchOn && st.PrefetchIssued == 0 && (st.Lookups > 0 || st.GPUMisses > 0) {
			diags = append(diags, "MoE prefetch is enabled but prefetch_issued=0; check n_tokens <= max_in_graph, pinned experts (load_mode=none or LLAMA_MOE_PIN_EXPERTS=1), CUDA backend, and architecture support")
		}
		if env["LLAMA_MOE_PREFILL_STREAM"] == "1" && st.PrefillFallbackCount > 0 {
			diags = append(diags, fmt.Sprintf("prefill streaming fell back %d times while LLAMA_MOE_PREFILL_STREAM=1", st.PrefillFallbackCount))
		}
	}
	if prof, _, ok := ParseChonkProfile(lines); ok {
		if prof.GraphUpdateFails > 0 {
			diags = append(diags, fmt.Sprintf("CUDA graph cache reported %d graph_update_fails", prof.GraphUpdateFails))
		}
		highInvalidations := prof.Invalidations > 0 && (prof.GraphReplays == 0 || prof.Invalidations >= 10 || prof.Invalidations*10 > prof.GraphReplays)
		if highInvalidations {
			diags = append(diags, fmt.Sprintf("CUDA graph cache reported %d invalidations across %d replays", prof.Invalidations, prof.GraphReplays))
		}
	}
	return diags
}

// AutoNumaForLaunch selects automatic NUMA memory affinity when a llama.cpp launch pins
// MoE experts in host RAM via load_mode=none.
func AutoNumaForLaunch(in Launch) *v1.Affinity {
	if in.Profile == nil || in.Profile.GetNuma() == nil {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(in.Params.Str("load_mode")), "none") {
		return nil
	}
	hasHostExperts := len(in.Plan.GetHostExpertLayers()) > 0
	if !in.Params.Bool("cpu_moe") && in.Params.Int("n_cpu_moe") <= 0 && !hasHostExperts {
		return nil
	}
	pinnedBytes := in.Plan.GetPinnedHostBytes()
	if pinnedBytes == 0 {
		pinnedBytes = planHostExpertBytes(in.Plan)
	}
	devices := in.Devices
	if len(devices) == 0 {
		devices, _ = launchDevices(in)
	}
	return affinity.AutoPinnedMemoryAffinity(in.Profile.GetNuma(), devices, pinnedBytes)
}

const (
	// llamaMargin is the share of each memory pool kept free during planning.
	llamaMargin = 0.05
	// moeCacheCliffRatio is the minimum cached fraction of host experts before warning of PCIe thrashing.
	moeCacheCliffRatio = 0.25
	// selectivePinHeadroom is the host RAM headroom required above host expert bytes for selective pinning.
	selectivePinHeadroom = 4 << 30
)

func hasMoECacheStatsField(raw map[string]json.RawMessage) bool {
	for _, key := range []string{"lookups", "layers", "hits", "prefetch_issued"} {
		if _, ok := raw[key]; ok {
			return true
		}
	}
	return false
}

// appendChonkMeasurements adds MOE_CACHE_STATS and CHONK_PROFILE counters when present.
// Core MoE cache lookup counters are always emitted when a MOE_CACHE_STATS line appears;
// prefetch, prefill, and CHONK_PROFILE counters are emitted when non-zero.
func appendChonkMeasurements(m *measurements, lines []string) {
	if st, raw, ok := ParseMoECacheStats(lines); ok {
		m.set("moe_cache.h2d_bytes", st.H2DBytes, raw)
		m.set("moe_cache.lookups", st.Lookups, raw)
		m.set("moe_cache.hits", st.Hits, raw)
		m.set("moe_cache.gpu_misses", st.GPUMisses, raw)
		m.set("moe_cache.cpu_misses", st.CPUMisses, raw)
		m.set("moe_cache.prefetch_issued", st.PrefetchIssued, raw)
		setIfNonZero(m, "moe_cache.prefetch_hits", st.PrefetchHits, raw)
		setIfNonZero(m, "moe_cache.prefetch_bytes", st.PrefetchBytes, raw)
		setIfNonZero(m, "moe_cache.prefill_h2d_bytes", st.PrefillH2DBytes, raw)
		setIfNonZero(m, "moe_cache.prefill_d2d_bytes", st.PrefillD2DBytes, raw)
		setIfNonZero(m, "moe_cache.prefill_fallback_count", st.PrefillFallbackCount, raw)
	}
	if prof, raw, ok := ParseChonkProfile(lines); ok {
		setIfNonZero(m, "chonk.graph_replays", prof.GraphReplays, raw)
		setIfNonZero(m, "chonk.graph_captures", prof.GraphCaptures, raw)
		setIfNonZero(m, "chonk.graph_updates", prof.GraphUpdates, raw)
		setIfNonZero(m, "chonk.graph_update_fails", prof.GraphUpdateFails, raw)
		setIfNonZero(m, "chonk.graph_eager", prof.GraphEager, raw)
		setIfNonZero(m, "chonk.evictions", prof.Evictions, raw)
		setIfNonZero(m, "chonk.invalidations", prof.Invalidations, raw)
	}
}

func setIfNonZero(m *measurements, key string, val uint64, line string) {
	if val > 0 {
		m.set(key, val, line)
	}
}

// validateChonkLaunch rejects incompatible moe_cache_cpu_share combinations and flags
// missing from a probed llama-server --help record.
func validateChonkLaunch(in Launch, p estimate.Params) error {
	if p.Float("moe_cache_cpu_share") > 0 && llamaDraftingActive(p) {
		return fmt.Errorf("%w: moe_cache_cpu_share > 0 is incompatible with speculative drafting", ErrParam)
	}
	helpProbed := in.InstallRecord != nil && (has(in.InstallRecord, factLoadMode) || has(in.InstallRecord, factFitFlag) || has(in.InstallRecord, factMoeCache))
	if !helpProbed {
		return nil
	}
	if p.Bool("moe_cache_fit") && !has(in.InstallRecord, FactMoeCacheFit) {
		return fmt.Errorf("%w: moe_cache_fit requires a llama.cpp install supporting --moe-cache-fit", ErrParam)
	}
	if v, ok := p["moe_cache_cpu_share"]; ok && v != nil {
		if str, isStr := v.(string); (!isStr || strings.TrimSpace(str) != "") && !has(in.InstallRecord, FactMoeCacheCPUShare) {
			return fmt.Errorf("%w: moe_cache_cpu_share requires a llama.cpp install supporting --moe-cache-cpu-share", ErrParam)
		}
	}
	return nil
}

// mirrorNemochonkPrefetch mirrors LLAMA_CHONK_MOE_PREFETCH to LLAMA_NEMOCHONK_MOE_PREFETCH
// on nemochonk architectures when the arch-specific variable is unset.
func mirrorNemochonkPrefetch(env map[string]string, p estimate.Params, d *v1.Descriptor) {
	pf := strings.TrimSpace(env["LLAMA_CHONK_MOE_PREFETCH"])
	if pf != "0" && pf != "1" {
		return
	}
	if !strings.Contains(strings.ToLower(d.GetArchitecture()), "nemochonk") {
		return
	}
	if env["LLAMA_NEMOCHONK_MOE_PREFETCH"] == "" && strings.TrimSpace(p.Str("env.LLAMA_NEMOCHONK_MOE_PREFETCH")) == "" {
		env["LLAMA_NEMOCHONK_MOE_PREFETCH"] = pf
	}
}

// autoFillCTAs populates LLAMA_MOE_CACHE_FILL_CTAS from the primary NVIDIA device facts
// when unset on a Chonk-capable MoE-offload launch.
func autoFillCTAs(in Launch, p estimate.Params, devices []*v1.Device, env, emitted map[string]string) {
	if env["LLAMA_MOE_CACHE_FILL_CTAS"] != "" || strings.TrimSpace(p.Str("env.LLAMA_MOE_CACHE_FILL_CTAS")) != "" {
		return
	}
	if !IsChonkCapable(in.InstallRecord) {
		return
	}
	moeOffload := p.Bool("cpu_moe") || p.Int("n_cpu_moe") > 0 || p.Bool("moe_cache_fit") || p.Int("moe_cache_mib") > 0 || len(in.Plan.GetHostExpertLayers()) > 0
	if !moeOffload {
		return
	}
	var primary *v1.Device
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU && d.GetVendor() == "nvidia" {
			primary = d
			break
		}
	}
	if primary == nil {
		return
	}
	facts := primary.GetFacts()
	smCount, _ := strconv.Atoi(strings.TrimSpace(facts["sm_count"]))
	pcieGen, pcieWidth := effectivePCIeLink(facts)
	ctas := affinity.RecommendFillCTAs(smCount, facts["compute_capability"], pcieGen, pcieWidth)
	val := strconv.Itoa(ctas)
	env["LLAMA_MOE_CACHE_FILL_CTAS"] = val
	emitted["moe_cache_fill_ctas"] = val
}

// effectivePCIeLink selects the link generation and width from device facts, avoiding idle
// power-saving Gen1 readings when peak observed or maximum negotiated link facts are present.
func effectivePCIeLink(facts map[string]string) (gen, width uint32) {
	parse := func(key string) uint32 {
		v, _ := strconv.ParseUint(strings.TrimSpace(facts[key]), 10, 32)
		return uint32(v)
	}
	gen = max(parse("pcie_peak_gen"), parse("pcie_max_gen"), parse("pcie_gen"))
	width = max(parse("pcie_peak_width"), parse("pcie_max_width"), parse("pcie_width"))
	return gen, width
}

// pinLlamaDevices pins the command to the launch devices plus any local companion GPU named
// by mmproj_device or draft_device.
func pinLlamaDevices(cmd *Command, in Launch, specs ...string) error {
	devices, err := launchDevices(in)
	if err != nil {
		return err
	}
	devices = withCompanionDevices(devices, in.Profile.GetDevices(), specs...)
	pinEnv(cmd.Env, devices)
	cmd.Devices = devices
	return nil
}

// withCompanionDevices appends local GPUs named in specs when missing from base.
func withCompanionDevices(base, profile []*v1.Device, specs ...string) []*v1.Device {
	if len(profile) == 0 {
		return base
	}
	out := slices.Clone(base)
	seen := make(map[string]bool, len(out))
	for _, d := range out {
		seen[d.GetId()] = true
	}
	for _, spec := range specs {
		for _, tok := range strings.Split(spec, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" || strings.EqualFold(tok, None) || strings.HasPrefix(strings.ToUpper(tok), "RPC") {
				continue
			}
			dev := matchLocalDevice(profile, tok)
			if dev == nil || seen[dev.GetId()] {
				continue
			}
			seen[dev.GetId()] = true
			out = append(out, dev)
		}
	}
	return out
}

func matchLocalDevice(profile []*v1.Device, spec string) *v1.Device {
	lower := strings.ToLower(spec)
	for _, d := range profile {
		if !isAccelerator(d) {
			continue
		}
		if strings.EqualFold(d.GetId(), spec) ||
			strings.EqualFold(d.GetFacts()["backend_id"], spec) ||
			strings.EqualFold(d.GetFacts()["ggml_id"], spec) {
			return d
		}
	}
	vendor, idx, ok := parseBackendDeviceIndex(lower)
	if !ok {
		return nil
	}
	// Vulkan indexes across all GPU vendors in profile order, so per-vendor Facts["index"] can collide.
	if vendor == "" {
		var gpus []*v1.Device
		for _, d := range profile {
			if isAccelerator(d) {
				gpus = append(gpus, d)
			}
		}
		if idx >= 0 && idx < len(gpus) {
			return gpus[idx]
		}
		return nil
	}
	idxStr := strconv.Itoa(idx)
	var fallback []*v1.Device
	for _, d := range profile {
		if !isAccelerator(d) || !strings.EqualFold(d.GetVendor(), vendor) {
			continue
		}
		if devIdx := strings.TrimSpace(d.GetFacts()["index"]); devIdx != "" {
			if devIdx == idxStr {
				return d
			}
			continue
		}
		fallback = append(fallback, d)
	}
	if idx >= 0 && idx < len(fallback) {
		return fallback[idx]
	}
	return nil
}

func isAccelerator(d *v1.Device) bool {
	return d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR
}

// parseBackendDeviceIndex parses local ggml backend names such as CUDA1, Vulkan0, ROCm1, or MTL1.
func parseBackendDeviceIndex(lower string) (vendor string, idx int, ok bool) {
	prefixes := []struct {
		prefix string
		vendor string
	}{
		{"cuda", "nvidia"},
		{"rocm", "amd"},
		{"hip", "amd"},
		{"sycl", "intel"},
		{"vulkan", ""},
		{"metal", "apple"},
		{"mtl", "apple"},
	}
	for _, p := range prefixes {
		if rest, matched := strings.CutPrefix(lower, p.prefix); matched {
			n, err := strconv.Atoi(rest)
			if err == nil && n >= 0 {
				return p.vendor, n, true
			}
			return "", 0, false
		}
	}
	return "", 0, false
}

// llamaSecondaryGPU reports whether spec names a remote RPC device or a local GPU other than mainGPU.
func llamaSecondaryGPU(spec string, mainGPU int64, hostDevices []*v1.Device) bool {
	primary := primaryAccelerator(hostDevices, mainGPU)
	for _, tok := range strings.Split(spec, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" || strings.EqualFold(tok, None) {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(tok), "RPC") {
			return true
		}
		if dev := matchLocalDevice(hostDevices, tok); dev != nil && primary != nil {
			if dev.GetId() != primary.GetId() {
				return true
			}
			continue
		}
		if _, idx, ok := parseBackendDeviceIndex(strings.ToLower(tok)); ok && int64(idx) != mainGPU {
			return true
		}
	}
	return false
}

func primaryAccelerator(hostDevices []*v1.Device, mainGPU int64) *v1.Device {
	var first, byOrdinal *v1.Device
	var ord int64
	mixed := hasMixedVendors(hostDevices)
	for _, d := range hostDevices {
		if !isAccelerator(d) {
			continue
		}
		if first == nil {
			first = d
		}
		if deviceIndex(d, hostDevices, mixed) == mainGPU {
			return d
		}
		if ord == mainGPU {
			byOrdinal = d
		}
		ord++
	}
	if byOrdinal != nil {
		return byOrdinal
	}
	return first
}

func hasMixedVendors(hostDevices []*v1.Device) bool {
	var seen string
	for _, d := range hostDevices {
		if !isAccelerator(d) {
			continue
		}
		v := strings.ToLower(strings.TrimSpace(d.GetVendor()))
		if seen == "" {
			seen = v
		} else if v != seen {
			return true
		}
	}
	return false
}

func deviceIndex(target *v1.Device, hostDevices []*v1.Device, mixedVendors bool) int64 {
	if !mixedVendors {
		if raw := strings.TrimSpace(target.GetFacts()["index"]); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				return n
			}
		}
	}
	var ord int64
	for _, d := range hostDevices {
		if !isAccelerator(d) {
			continue
		}
		if d.GetId() == target.GetId() {
			return ord
		}
		ord++
	}
	return 0
}

func llamaDraftingActive(p estimate.Params) bool {
	return llamaFile(p, "draft_model") != "" || slices.Contains(llamaDraftMethods, strings.TrimSpace(p.Str("spec_type")))
}

func llamaRollbackDepth(p estimate.Params) int {
	if !llamaDraftingActive(p) {
		return 1
	}
	if n := p.Int("draft_max"); n > 0 {
		return int(n)
	}
	if llamaMTP(p) {
		return 2
	}
	return 3
}

func llamaProjectorPool(s *estimate.Scope, _ *v1.TensorGroup) v1.PoolKind {
	if !switchOn(s.Params, "mmproj_offload", true) || strings.EqualFold(strings.TrimSpace(s.Params.Str("mmproj_device")), None) {
		return v1.PoolKind_POOL_KIND_HOST
	}
	return v1.PoolKind_POOL_KIND_DEVICE
}

func llamaDraftPool(s *estimate.Scope, _ *v1.TensorGroup) v1.PoolKind {
	if strings.EqualFold(strings.TrimSpace(s.Params.Str("draft_device")), None) {
		return v1.PoolKind_POOL_KIND_HOST
	}
	return v1.PoolKind_POOL_KIND_DEVICE
}

// llamaResidualBudget computes the usable VRAM budget and non-companion device usage for the
// GPU(s) backing the MoE cache, excluding secondary GPUs that hold offloaded companions.
func llamaResidualBudget(s *estimate.Scope, plan *v1.MemoryPlan) (usableCap, devUsed uint64, primaryIdx int64) {
	primaryIdx = max(s.Params.Int("main_gpu"), 0)
	if plan == nil {
		return 0, 0, primaryIdx
	}
	hostDevices := s.Host.GetDevices()
	var mmprojSpec string
	if switchOn(s.Params, "mmproj_offload", true) {
		mmprojSpec = s.Params.Str("mmproj_device")
	}
	draftSpec := s.Params.Str("draft_device")
	mmprojSecondary := llamaSecondaryGPU(mmprojSpec, primaryIdx, hostDevices)
	draftSecondary := llamaSecondaryGPU(draftSpec, primaryIdx, hostDevices)

	mixed := hasMixedVendors(hostDevices)
	primary := primaryAccelerator(hostDevices, primaryIdx)
	offloadedIDs := map[string]bool{}
	offloadedIdxs := map[int64]bool{}
	markOffloaded := func(spec string) {
		for _, tok := range strings.Split(spec, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" || strings.EqualFold(tok, None) || strings.HasPrefix(strings.ToUpper(tok), "RPC") {
				continue
			}
			if dev := matchLocalDevice(hostDevices, tok); dev != nil {
				if primary == nil || dev.GetId() != primary.GetId() {
					offloadedIDs[dev.GetId()] = true
					offloadedIdxs[deviceIndex(dev, hostDevices, mixed)] = true
				}
				continue
			}
			if _, idx, ok := parseBackendDeviceIndex(strings.ToLower(tok)); ok && int64(idx) != primaryIdx {
				offloadedIdxs[int64(idx)] = true
			}
		}
	}
	if mmprojSecondary {
		markOffloaded(mmprojSpec)
	}
	if draftSecondary {
		markOffloaded(draftSpec)
	}

	poolDevice := map[string]string{}
	for _, pl := range s.Host.GetPools() {
		if pl.GetDeviceId() != "" {
			poolDevice[pl.GetId()] = pl.GetDeviceId()
		}
	}
	devIdxByID := map[string]int64{}
	for _, d := range hostDevices {
		if isAccelerator(d) && d.GetId() != "" {
			devIdxByID[d.GetId()] = deviceIndex(d, hostDevices, mixed)
		}
	}

	var devPools []*v1.PoolUsage
	var totalCap, totalUsed uint64
	var primaryCap, nonOffloadedCap uint64
	matchedPrimary := false
	for _, pu := range plan.GetPools() {
		if pu.GetKind() != v1.PoolKind_POOL_KIND_DEVICE && pu.GetKind() != v1.PoolKind_POOL_KIND_UNIFIED {
			continue
		}
		devPools = append(devPools, pu)
		capBytes := pu.GetCapacityBytes()
		totalCap += capBytes
		totalUsed += pu.GetUsedBytes()

		devID := poolDevice[pu.GetPoolId()]
		idx := int64(len(devPools) - 1)
		if devID != "" {
			if mapped, ok := devIdxByID[devID]; ok {
				idx = mapped
			}
		}
		if idx == primaryIdx {
			primaryCap += capBytes
			matchedPrimary = true
		}
		if !offloadedIDs[devID] && !offloadedIdxs[idx] {
			nonOffloadedCap += capBytes
		}
	}
	if len(devPools) == 0 {
		totalCap = llamaDeviceCapacity(s)
		primaryCap = totalCap
		nonOffloadedCap = totalCap
	} else if !matchedPrimary {
		primaryCap = devPools[0].GetCapacityBytes()
	}

	explicitCache := uint64(max(s.Params.Int("moe_cache_mib"), 0)) << 20
	if totalUsed > 0 {
		devUsed = totalUsed - min(totalUsed, explicitCache)
	} else {
		overheadNoCache := plan.GetOverheadBytes() - min(plan.GetOverheadBytes(), explicitCache)
		devUsed = planDevWeightsBytes(plan) + overheadNoCache
		if s.Params.Str("kv_offload") != "off" {
			devUsed += plan.GetCacheBytes()
		}
	}

	if mmprojSecondary {
		mmprojBytes := planDevGroupBytes(plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION) +
			planDevGroupBytes(plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO)
		devUsed -= min(devUsed, mmprojBytes)
	}
	if draftSecondary {
		devUsed -= min(devUsed, planDevGroupBytes(plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT))
	}

	primaryUsable := uint64(float64(primaryCap) * (1 - llamaMargin))
	nonOffloadedUsable := uint64(float64(nonOffloadedCap) * (1 - llamaMargin))
	splitMode := strings.ToLower(strings.TrimSpace(s.Params.Str("split_mode")))

	switch {
	case len(devPools) <= 1:
		usableCap = uint64(float64(totalCap) * (1 - llamaMargin))
	case splitMode == "none":
		usableCap = primaryUsable
	case mmprojSecondary || draftSecondary:
		usableCap = nonOffloadedUsable
	case devUsed <= primaryUsable:
		usableCap = primaryUsable
	default:
		usableCap = nonOffloadedUsable
	}
	return usableCap, devUsed, primaryIdx
}

// llamaAnalyze populates MoE cache sizing, pinned vs mmap host RAM accounting, and
// the four-tier placement classification on plan.
func llamaAnalyze(s *estimate.Scope, plan *v1.MemoryPlan) {
	if plan == nil {
		return
	}
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	var hostExpertBytes, hostWeights uint64
	for _, pl := range plan.GetPlacements() {
		if pl.GetPoolId() != hostPool {
			continue
		}
		hostWeights += pl.GetBytes()
		if pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			hostExpertBytes += pl.GetBytes()
		}
	}

	explicitMiB := s.Params.Int("moe_cache_mib")
	switch {
	case explicitMiB > 0:
		plan.MoeCacheBytes = uint64(explicitMiB) << 20
	case hostExpertBytes > 0 && (s.Params.Bool("moe_cache_fit") || llamaDeviceCapacity(s) > 0):
		usableCap, devUsed, _ := llamaResidualBudget(s, plan)
		residual := usableCap - min(devUsed, usableCap)
		plan.MoeCacheBytes = min(residual, hostExpertBytes)
	}

	if hostExpertBytes > 0 {
		plan.MoeCacheRatio = min(float64(plan.MoeCacheBytes)/float64(hostExpertBytes), 1.0)
	}

	var hostCache uint64
	if s.Params.Str("kv_offload") == "off" {
		hostCache = plan.GetCacheBytes()
	}
	loadMode := strings.ToLower(strings.TrimSpace(s.Params.Str("load_mode")))
	pinExperts := s.Params.Str("moe_pin_experts") == "1"
	switch {
	case loadMode == "none" && (s.Params.Bool("cpu_moe") || s.Params.Int("n_cpu_moe") > 0 || hostExpertBytes > 0):
		plan.PinnedHostBytes = hostWeights + hostCache
		plan.MmapHostBytes = 0
	case loadMode == "dio":
		plan.PinnedHostBytes = 0
		plan.MmapHostBytes = 0
	case pinExperts:
		plan.PinnedHostBytes = hostExpertBytes
		plan.MmapHostBytes = hostWeights - min(hostWeights, hostExpertBytes)
	case loadMode == "mlock":
		plan.PinnedHostBytes = hostWeights + hostCache
		plan.MmapHostBytes = 0
	case loadMode == "mmap+mlock":
		plan.PinnedHostBytes = hostWeights
		plan.MmapHostBytes = hostWeights
	case loadMode == "none":
		plan.PinnedHostBytes = 0
		plan.MmapHostBytes = 0
	default:
		plan.PinnedHostBytes = 0
		plan.MmapHostBytes = hostWeights
	}

	if hostExpertBytes == 0 {
		plan.PlacementTier = "vram-resident"
		return
	}
	var hostNeed uint64
	for _, pu := range plan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_HOST {
			hostNeed += pu.GetUsedBytes()
		}
	}
	if hostNeed == 0 {
		hostNeed = hostWeights + hostCache
	}
	hostAvail := hostAvailableBytes(s, plan)
	switch {
	case hostAvail == 0 || hostNeed <= hostAvail:
		plan.PlacementTier = "pinned-ram-cache"
	case hostAvail >= hostExpertBytes+selectivePinHeadroom:
		plan.PlacementTier = "selective-pin"
	default:
		plan.PlacementTier = "nvme-stream"
	}
}

func llamaChonkWarnings(s *estimate.Scope) []string {
	var warnings []string
	if s.Params.Float("moe_cache_cpu_share") > 0 && llamaDraftingActive(s.Params) {
		warnings = append(warnings, "moe_cache_cpu_share > 0 is incompatible with speculative drafting; disable drafting or set moe_cache_cpu_share=0")
	}
	if s.Plan == nil {
		return warnings
	}
	hostDevices := s.Host.GetDevices()
	hostExpertBytes := planHostExpertBytes(s.Plan)
	draftBytes := planDevGroupBytes(s.Plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT)
	mmprojBytes := planDevGroupBytes(s.Plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION) +
		planDevGroupBytes(s.Plan, v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO)
	usableCap, devUsed, primaryIdx := llamaResidualBudget(s, s.Plan)
	gpuLabel := fmt.Sprintf("GPU %d", primaryIdx)
	secondaryHint := secondaryDeviceHint(s, primaryIdx)
	gpuCount := llamaGPUCount(s)
	draftOnPrimary := draftBytes > 0 && !llamaSecondaryGPU(s.Params.Str("draft_device"), primaryIdx, hostDevices)
	draftCliffAdvised := false

	moeCacheActive := s.Params.Bool("moe_cache_fit") || s.Params.Int("moe_cache_mib") > 0
	if moeCacheActive && hostExpertBytes > 0 && s.Plan.GetMoeCacheRatio() < moeCacheCliffRatio {
		ratio := s.Plan.GetMoeCacheRatio()
		warnings = append(warnings, fmt.Sprintf("GPU MoE cache covers only %.0f%% of host experts (%s of %s), risking a PCIe cache-thrashing cliff",
			ratio*100, estimate.Human(s.Plan.GetMoeCacheBytes()), estimate.Human(hostExpertBytes)))
		if draftOnPrimary {
			usedNoDraft := devUsed - min(devUsed, draftBytes)
			reclaimedBytes := min(usableCap-min(usedNoDraft, usableCap), hostExpertBytes)
			reclaimedRatio := float64(reclaimedBytes) / float64(hostExpertBytes)
			if reclaimedBytes > s.Plan.GetMoeCacheBytes() && (reclaimedRatio >= moeCacheCliffRatio || reclaimedRatio-ratio >= 0.10) {
				draftCliffAdvised = true
				if gpuCount >= 2 {
					warnings = append(warnings, fmt.Sprintf("moving the %s draft model off %s (%s) or disabling drafting would raise MoE cache coverage to %.0f%%",
						estimate.Human(draftBytes), gpuLabel, offloadPhrase("--spec-draft-device", secondaryHint), reclaimedRatio*100))
				} else {
					warnings = append(warnings, fmt.Sprintf("disabling speculative drafting frees %s on %s and would raise MoE cache coverage to %.0f%%",
						estimate.Human(draftBytes), gpuLabel, reclaimedRatio*100))
				}
			}
		}
	}

	if gpuCount >= 2 && hostExpertBytes > 0 {
		if mmprojBytes > 0 && switchOn(s.Params, "mmproj_offload", true) && !llamaSecondaryGPU(s.Params.Str("mmproj_device"), primaryIdx, hostDevices) {
			warnings = append(warnings, fmt.Sprintf("multi-GPU host detected with host-spilled MoE experts; move the multimodal projector off %s %s",
				gpuLabel, offloadDest("--mmproj-device", secondaryHint)))
		}
		if draftOnPrimary && !draftCliffAdvised {
			warnings = append(warnings, fmt.Sprintf("multi-GPU host detected with host-spilled MoE experts; move the draft model off %s %s",
				gpuLabel, offloadDest("--spec-draft-device", secondaryHint)))
		}
	}

	if pinned := s.Plan.GetPinnedHostBytes(); pinned > 0 {
		if avail := hostAvailableBytes(s, s.Plan); avail > 0 && pinned > avail {
			warnings = append(warnings, fmt.Sprintf("pinned host memory (%s) exceeds available RAM (%s), risking OOM or swap thrashing",
				estimate.Human(pinned), estimate.Human(avail)))
		}
	}

	switch s.Plan.GetPlacementTier() {
	case "selective-pin":
		if s.Params.Str("moe_pin_experts") != "1" {
			warnings = append(warnings, "host RAM cannot hold all weights pinned; set moe_pin_experts=1 (LLAMA_MOE_PIN_EXPERTS=1) to pin only MoE experts")
		}
	case "nvme-stream":
		loadMode := strings.ToLower(strings.TrimSpace(s.Params.Str("load_mode")))
		if loadMode == "none" {
			warnings = append(warnings, "host RAM is tight for MoE experts; switch load_mode to mmap and consider NVMe streaming with moe_cache_willneed=1 (LLAMA_MOE_CACHE_WILLNEED=1)")
		} else if s.Params.Str("moe_cache_willneed") != "1" {
			warnings = append(warnings, "host RAM is tight for MoE experts; consider NVMe streaming with moe_cache_willneed=1 (LLAMA_MOE_CACHE_WILLNEED=1)")
		}
	}
	return warnings
}

func secondaryDeviceHint(s *estimate.Scope, primaryIdx int64) string {
	hostDevices := s.Host.GetDevices()
	mixed := hasMixedVendors(hostDevices)
	primary := primaryAccelerator(hostDevices, primaryIdx)
	for _, d := range hostDevices {
		if !isAccelerator(d) {
			continue
		}
		if primary != nil && d.GetId() == primary.GetId() {
			continue
		}
		idx := deviceIndex(d, hostDevices, mixed)
		if primary == nil && idx == primaryIdx {
			continue
		}
		var prefix string
		if mixed {
			prefix = "Vulkan"
		} else {
			switch strings.ToLower(strings.TrimSpace(d.GetVendor())) {
			case "nvidia":
				prefix = "CUDA"
			case "amd":
				prefix = "ROCm"
			case "apple":
				prefix = "MTL"
			case "intel":
				prefix = "SYCL"
			default:
				prefix = "Vulkan"
			}
		}
		return fmt.Sprintf("%s%d", prefix, idx)
	}
	return "secondary GPU"
}

func offloadPhrase(flag, hint string) string {
	if hint == "secondary GPU" {
		return "to a secondary GPU"
	}
	return flag + " " + hint
}

func offloadDest(flag, hint string) string {
	if hint == "secondary GPU" {
		return "to a secondary GPU"
	}
	return "with " + flag + " " + hint
}

func planHostExpertBytes(plan *v1.MemoryPlan) uint64 {
	if plan == nil {
		return 0
	}
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	var total uint64
	for _, pl := range plan.GetPlacements() {
		if pl.GetPoolId() == hostPool && pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			total += pl.GetBytes()
		}
	}
	return total
}

func planDevWeightsBytes(plan *v1.MemoryPlan) uint64 {
	if plan == nil {
		return 0
	}
	devPool := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)
	var total uint64
	for _, pl := range plan.GetPlacements() {
		if pl.GetPoolId() == devPool {
			total += pl.GetBytes()
		}
	}
	return total
}

func planDevGroupBytes(plan *v1.MemoryPlan, kind v1.TensorGroupKind) uint64 {
	if plan == nil {
		return 0
	}
	devPool := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)
	var total uint64
	for _, pl := range plan.GetPlacements() {
		if pl.GetPoolId() == devPool && pl.GetKind() == kind {
			total += pl.GetBytes()
		}
	}
	return total
}

func hostAvailableBytes(s *estimate.Scope, plan *v1.MemoryPlan) uint64 {
	var numaAvail uint64
	for _, n := range s.Host.GetNuma().GetNodes() {
		numaAvail += n.GetMemoryAvailableBytes()
	}
	if numaAvail > 0 {
		return numaAvail
	}
	var freeTotal, capTotal uint64
	for _, pl := range s.Host.GetPools() {
		if pl.GetKind() != v1.PoolKind_POOL_KIND_HOST {
			continue
		}
		freeTotal += pl.GetFreeBytes()
		capTotal += pl.GetTotalBytes()
	}
	if freeTotal > 0 {
		return freeTotal
	}
	if capTotal > 0 {
		return capTotal
	}
	for _, pu := range plan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_HOST {
			capTotal += pu.GetCapacityBytes()
		}
	}
	return capTotal
}

func llamaGPUCount(s *estimate.Scope) int {
	n := 0
	for _, d := range s.Host.GetDevices() {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU {
			n++
		}
	}
	if n > 0 {
		return n
	}
	for _, pl := range s.Host.GetPools() {
		if pl.GetKind() == v1.PoolKind_POOL_KIND_DEVICE {
			n++
		}
	}
	return n
}
