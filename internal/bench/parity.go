package bench

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func shouldInheritSlot(spec *v1.OfflineSweepSpec, slot *v1.Slot) bool {
	if slot == nil {
		return false
	}
	if spec != nil && spec.InheritSlot != nil {
		return spec.GetInheritSlot()
	}
	return true
}

func isAutoOrEmpty(v string) bool {
	v = strings.TrimSpace(v)
	return v == "" || strings.EqualFold(v, "auto")
}

// mergedSlotParams merges slot params, saved slot request params, and live instance solved params
// without allowing "auto" placeholders on the slot to clobber concrete solved values on the instance.
func mergedSlotParams(slot *v1.Slot, liveInst *v1.Instance) (map[string]string, map[string]string) {
	if slot == nil && liveInst == nil {
		return nil, nil
	}
	vals := map[string]string{}
	sources := map[string]string{}

	apply := func(src map[string]string, origin string, onlyIfUnsetOrAuto bool) {
		for k, raw := range src {
			v := strings.TrimSpace(raw)
			if v == "" {
				continue
			}
			cur, exists := vals[k]
			if onlyIfUnsetOrAuto {
				if isAutoOrEmpty(v) {
					continue
				}
				if exists && !isAutoOrEmpty(cur) && !(k == "threads" && cur == "-1") {
					continue
				}
				vals[k] = v
				sources[k] = origin
				continue
			}
			if exists && !isAutoOrEmpty(cur) && isAutoOrEmpty(v) {
				continue
			}
			vals[k] = v
			sources[k] = origin
		}
	}

	if slot != nil {
		apply(slot.GetParams(), "slot", false)
		if req := slot.GetRequest(); req != nil {
			apply(req.GetParams(), "slot", false)
		}
	}
	if liveInst != nil {
		if plan := liveInst.GetPlan(); plan != nil {
			apply(plan.GetEffectiveParams(), "instance", true)
			apply(plan.GetParams(), "instance", true)
		}
		apply(liveInst.GetParams(), "instance", true)
	}
	return vals, sources
}

type parsedSlotArgs struct {
	params          map[string]string
	overrideTensors []string
	omitted         []*v1.BenchmarkParitySetting
}

func parseSlotServerArgs(
	slot *v1.Slot,
	slotParams map[string]string,
	weightsPath string,
	stored *v1.StoredModel,
	install *v1.Install,
	devices []*v1.Device,
) parsedSlotArgs {
	out := parsedSlotArgs{params: map[string]string{}}
	if slot == nil {
		return out
	}
	raw := runtimes.RunArgs(slot.GetArgs(), slot.GetRequest().GetArgs())
	if raw == "" {
		return out
	}

	scope := buildSlotArgScope(slot, slotParams, weightsPath, stored, install, devices)
	tokens, err := runtimes.RenderArgs(raw, scope)
	if err != nil {
		out.omitted = append(out.omitted, &v1.BenchmarkParitySetting{
			Name:   "slot.args",
			Value:  redact.String(raw),
			Source: "slot_args",
			Reason: fmt.Sprintf("could not render slot args template for offline sweep: %v", err),
		})
		return out
	}

	var hasMmapSet, mmapVal bool
	var hasMlockSet, mlockVal bool
	var hasDio bool

	peekBoolOrVal := func(i int) (val string, consumed bool) {
		if i+1 >= len(tokens) {
			return "", false
		}
		next := strings.ToLower(strings.TrimSpace(tokens[i+1]))
		switch next {
		case "0", "1", "true", "false", "on", "off", "auto":
			return next, true
		default:
			return "", false
		}
	}

	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" {
			continue
		}
		flag, eqVal, hasEq := strings.Cut(tok, "=")
		consumeVal := func() (string, bool) {
			if hasEq {
				return eqVal, true
			}
			if i+1 < len(tokens) && (!strings.HasPrefix(tokens[i+1], "-") || looksSignedNumber(tokens[i+1])) {
				i++
				return tokens[i], true
			}
			return "", false
		}

		switch flag {
		case "-ot", "--override-tensor":
			if val, ok := consumeVal(); ok && strings.TrimSpace(val) != "" {
				out.overrideTensors = append(out.overrideTensors, strings.TrimSpace(val))
			}
		case "--cpu-moe", "-cmoe":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["cpu_moe"] = "false"
				} else {
					out.params["cpu_moe"] = "true"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["cpu_moe"] = "false"
				} else {
					out.params["cpu_moe"] = "true"
				}
			} else {
				out.params["cpu_moe"] = "true"
			}
		case "--load-mode", "-lm":
			if val, ok := consumeVal(); ok {
				out.params["load_mode"] = strings.TrimSpace(val)
			}
		case "--no-mmap":
			hasMmapSet, mmapVal = true, false
		case "--mmap", "-mmp":
			if hasEq {
				hasMmapSet, mmapVal = true, !isExplicitOff(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				hasMmapSet, mmapVal = true, !isExplicitOff(v)
			} else {
				hasMmapSet, mmapVal = true, true
			}
		case "--mlock", "-ml":
			if hasEq {
				hasMlockSet, mlockVal = true, !isExplicitOff(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				hasMlockSet, mlockVal = true, !isExplicitOff(v)
			} else {
				hasMlockSet, mlockVal = true, true
			}
		case "--direct-io", "-dio":
			if hasEq {
				hasDio = !isExplicitOff(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				hasDio = !isExplicitOff(v)
			} else {
				hasDio = true
			}
		case "-fa", "--flash-attn":
			if hasEq {
				out.params["flash_attn"] = normalizeSwitchVal(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				out.params["flash_attn"] = normalizeSwitchVal(v)
			} else {
				out.params["flash_attn"] = "on"
			}
		case "-b", "--batch-size":
			if val, ok := consumeVal(); ok {
				out.params["n_batch"] = strings.TrimSpace(val)
			}
		case "-ub", "--ubatch-size":
			if val, ok := consumeVal(); ok {
				out.params["n_ubatch"] = strings.TrimSpace(val)
			}
		case "-t", "--threads":
			if val, ok := consumeVal(); ok {
				out.params["threads"] = strings.TrimSpace(val)
			}
		case "-ngl", "--n-gpu-layers", "--gpu-layers":
			if val, ok := consumeVal(); ok {
				out.params["n_gpu_layers"] = strings.TrimSpace(val)
			}
		case "-ncmoe", "--n-cpu-moe":
			if val, ok := consumeVal(); ok {
				out.params["n_cpu_moe"] = strings.TrimSpace(val)
			}
		case "--moe-cache-mib":
			if val, ok := consumeVal(); ok {
				out.params["moe_cache_mib"] = strings.TrimSpace(val)
			}
		case "--moe-cache-fit":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["moe_cache_fit"] = "false"
				} else {
					out.params["moe_cache_fit"] = "true"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["moe_cache_fit"] = "false"
				} else {
					out.params["moe_cache_fit"] = "true"
				}
			} else {
				out.params["moe_cache_fit"] = "true"
			}
		case "--moe-cache-cpu-share":
			if val, ok := consumeVal(); ok {
				out.params["moe_cache_cpu_share"] = strings.TrimSpace(val)
			}
		case "-ctk", "--cache-type-k":
			if val, ok := consumeVal(); ok {
				out.params["cache_type_k"] = strings.TrimSpace(val)
			}
		case "-ctv", "--cache-type-v":
			if val, ok := consumeVal(); ok {
				out.params["cache_type_v"] = strings.TrimSpace(val)
			}
		case "-sm", "--split-mode":
			if val, ok := consumeVal(); ok {
				out.params["split_mode"] = strings.TrimSpace(val)
			}
		case "-ts", "--tensor-split":
			if val, ok := consumeVal(); ok {
				out.params["tensor_split"] = strings.TrimSpace(val)
			}
		case "-mg", "--main-gpu":
			if val, ok := consumeVal(); ok {
				out.params["main_gpu"] = strings.TrimSpace(val)
			}
		case "-nkvo", "--no-kv-offload":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["kv_offload"] = "on"
				} else {
					out.params["kv_offload"] = "off"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["kv_offload"] = "on"
				} else {
					out.params["kv_offload"] = "off"
				}
			} else {
				out.params["kv_offload"] = "off"
			}
		case "--kv-offload":
			if hasEq {
				out.params["kv_offload"] = normalizeSwitchVal(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				out.params["kv_offload"] = normalizeSwitchVal(v)
			} else {
				out.params["kv_offload"] = "on"
			}
		case "-nopo", "--no-op-offload":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["op_offload"] = "on"
				} else {
					out.params["op_offload"] = "off"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["op_offload"] = "on"
				} else {
					out.params["op_offload"] = "off"
				}
			} else {
				out.params["op_offload"] = "off"
			}
		case "-opo", "--op-offload":
			if hasEq {
				out.params["op_offload"] = normalizeSwitchVal(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				out.params["op_offload"] = normalizeSwitchVal(v)
			} else {
				out.params["op_offload"] = "on"
			}
		case "--no-repack":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["repack"] = "on"
				} else {
					out.params["repack"] = "off"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["repack"] = "on"
				} else {
					out.params["repack"] = "off"
				}
			} else {
				out.params["repack"] = "off"
			}
		case "--repack", "-rtr":
			if hasEq {
				out.params["repack"] = normalizeSwitchVal(eqVal)
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				out.params["repack"] = normalizeSwitchVal(v)
			} else {
				out.params["repack"] = "on"
			}
		case "--numa":
			if val, ok := consumeVal(); ok {
				out.params["numa"] = strings.TrimSpace(val)
			}
		case "--no-host", "-nh":
			if hasEq {
				if isExplicitOff(eqVal) {
					out.params["no_host"] = "false"
				} else {
					out.params["no_host"] = "true"
				}
			} else if v, ok := peekBoolOrVal(i); ok {
				i++
				if isExplicitOff(v) {
					out.params["no_host"] = "false"
				} else {
					out.params["no_host"] = "true"
				}
			} else {
				out.params["no_host"] = "true"
			}
		case "-dev", "--device":
			if val, ok := consumeVal(); ok {
				out.params["device"] = strings.TrimSpace(val)
			}
		default:
			val := ""
			if hasEq {
				val = eqVal
			} else if i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
				i++
				val = tokens[i]
			}
			out.omitted = append(out.omitted, &v1.BenchmarkParitySetting{
				Name:   flag,
				Value:  redactParityValue(flag, val),
				Source: "slot_args",
				Reason: "server-only or untranslatable flag in slot.args has no llama-bench equivalent",
			})
		}
	}

	if out.params["load_mode"] == "" {
		switch {
		case hasDio:
			out.params["load_mode"] = "dio"
		case hasMlockSet && mlockVal && hasMmapSet && mmapVal:
			out.params["load_mode"] = "mmap+mlock"
		case hasMlockSet && mlockVal:
			out.params["load_mode"] = "mlock"
		case hasMmapSet && !mmapVal:
			out.params["load_mode"] = "none"
		case hasMmapSet && mmapVal:
			out.params["load_mode"] = "mmap"
		}
	}
	return out
}

func buildSlotArgScope(
	slot *v1.Slot,
	slotParams map[string]string,
	weightsPath string,
	stored *v1.StoredModel,
	install *v1.Install,
	devices []*v1.Device,
) runtimes.ArgScope {
	artifacts := map[string]string{}
	if weightsPath != "" {
		artifacts["weights"] = weightsPath
	}
	if stored != nil {
		if stored.GetPath() != "" {
			artifacts["weights_dir"] = stored.GetPath()
		}
		for _, sa := range stored.GetArtifacts() {
			if sa.GetPath() == "" {
				continue
			}
			switch sa.GetArtifact().GetRole() {
			case v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS:
				if artifacts["weights"] == "" {
					artifacts["weights"] = sa.GetPath()
				}
			case v1.ArtifactRole_ARTIFACT_ROLE_PROJECTOR:
				artifacts["mmproj"] = sa.GetPath()
			}
		}
	}
	devIDs := make([]string, 0, len(devices))
	for _, d := range devices {
		if d.GetId() != "" {
			devIDs = append(devIDs, d.GetId())
		}
	}
	var inst runtimes.Install
	if install != nil {
		inst = runtimes.Install{
			Path:    install.GetPath(),
			Dir:     install.GetDir(),
			Version: install.GetVersion(),
		}
	}
	return runtimes.ArgScope{
		Name:      slot.GetName(),
		Model:     weightsPath,
		Artifacts: artifacts,
		Params:    slotParams,
		Devices:   devIDs,
		Install:   inst,
	}
}

func looksSignedNumber(s string) bool {
	if len(s) < 2 || s[0] != '-' {
		return false
	}
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

func normalizeSwitchVal(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "1", "true":
		return "on"
	case "off", "0", "false":
		return "off"
	case "auto":
		return "auto"
	default:
		return strings.ToLower(strings.TrimSpace(v))
	}
}

func isExplicitOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false":
		return true
	default:
		return false
	}
}

func splitOverrideTensors(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// Split on top-level commas after '=' while preserving commas inside regex quantifiers/groups/classes.
	var out []string
	var cur strings.Builder
	var braceDepth, parenDepth, bracketDepth int
	var escaped, hasEq bool
	flush := func() {
		if tok := strings.TrimSpace(cur.String()); tok != "" {
			out = append(out, tok)
		}
		cur.Reset()
		hasEq = false
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			cur.WriteByte(ch)
			escaped = true
			continue
		}
		if bracketDepth > 0 {
			if ch == ']' {
				bracketDepth--
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '[':
			bracketDepth++
			cur.WriteByte(ch)
		case '{':
			braceDepth++
			cur.WriteByte(ch)
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
			cur.WriteByte(ch)
		case '(':
			parenDepth++
			cur.WriteByte(ch)
		case ')':
			if parenDepth > 0 {
				parenDepth--
			}
			cur.WriteByte(ch)
		case '=':
			if braceDepth == 0 && parenDepth == 0 {
				hasEq = true
			}
			cur.WriteByte(ch)
		case ',':
			if braceDepth == 0 && parenDepth == 0 && hasEq {
				flush()
				continue
			}
			cur.WriteByte(ch)
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return out
}

func resolveOfflineEffectiveWithParity(
	spec *v1.OfflineSweepSpec,
	slot *v1.Slot,
	liveInst *v1.Instance,
	affPlan *affinity.Plan,
	extraArgs []string,
	caps *runtimes.BenchCapabilities,
	weightsPath string,
	stored *v1.StoredModel,
	install *v1.Install,
	devices []*v1.Device,
) (offlineEffective, *v1.BenchmarkParityReport) {
	inherit := shouldInheritSlot(spec, slot)
	hasCaps := caps != nil && len(caps.Flags) > 0

	eff := offlineEffective{
		promptTokens: slices.Clone(spec.GetPromptTokens()),
		genTokens:    slices.Clone(spec.GetGenTokens()),
		depthTokens:  slices.Clone(spec.GetDepthTokens()),
		ubatches:     slices.Clone(spec.GetUbatches()),
		batches:      slices.Clone(spec.GetBatches()),
		threads:      slices.Clone(spec.GetThreads()),
		cpuMoeLayers: slices.Clone(spec.GetCpuMoeLayers()),
		gpuLayers:    slices.Clone(spec.GetGpuLayers()),
		moeCacheMib:  slices.Clone(spec.GetMoeCacheMib()),
		repetitions:  spec.GetRepetitions(),
		cacheTypeK:   strings.TrimSpace(spec.GetCacheTypeK()),
		cacheTypeV:   strings.TrimSpace(spec.GetCacheTypeV()),
		extraArgs:    slices.Clone(extraArgs),
	}

	// Explicit flash_attn_mode takes precedence over legacy bool flash_attn.
	explicitFAMode := strings.ToLower(strings.TrimSpace(spec.GetFlashAttnMode()))
	if explicitFAMode == "" && spec.GetFlashAttn() {
		explicitFAMode = "on"
	}
	eff.flashAttnMode = explicitFAMode
	eff.flashAttn = explicitFAMode == "on"

	explicitKVOffload := strings.ToLower(strings.TrimSpace(spec.GetKvOffload()))
	explicitOpOffload := strings.ToLower(strings.TrimSpace(spec.GetOpOffload()))
	explicitRepack := strings.ToLower(strings.TrimSpace(spec.GetRepack()))
	eff.kvOffload = explicitKVOffload
	eff.opOffload = explicitOpOffload
	eff.repack = explicitRepack
	eff.kvOffloadOff = explicitKVOffload == "off"
	eff.opOffloadOff = explicitOpOffload == "off"
	eff.repackOff = explicitRepack == "off"

	// Explicit load_modes / load_mode.
	explicitLoadModes := resolveExplicitLoadModes(spec)
	if len(explicitLoadModes) > 0 {
		eff.loadModes = explicitLoadModes
		eff.loadMode = explicitLoadModes[0]
	}

	var parity *v1.BenchmarkParityReport
	if slot != nil {
		parity = &v1.BenchmarkParityReport{
			SlotInherited: inherit,
			SlotId:        slot.GetId(),
			SlotName:      slot.GetName(),
		}
	}

	addInherited := func(name, val, source, flag, reason string) {
		if parity == nil {
			return
		}
		parity.Inherited = append(parity.Inherited, &v1.BenchmarkParitySetting{
			Name:      name,
			Value:     redactParityValue(name, val),
			Source:    source,
			BenchFlag: flag,
			Reason:    reason,
		})
	}
	addOverridden := func(name, overrideVal, slotVal, slotSource, reason string) {
		if parity == nil {
			return
		}
		if reason == "" {
			reason = fmt.Sprintf("overridden by sweep spec (slot %s had %s)", slotSource, redactParityValue(name, slotVal))
		}
		parity.Overridden = append(parity.Overridden, &v1.BenchmarkParitySetting{
			Name:   name,
			Value:  redactParityValue(name, overrideVal),
			Source: "override",
			Reason: reason,
		})
	}
	addOmitted := func(name, val, source, reason string) {
		if parity == nil {
			return
		}
		parity.Omitted = append(parity.Omitted, &v1.BenchmarkParitySetting{
			Name:   name,
			Value:  redactParityValue(name, val),
			Source: source,
			Reason: reason,
		})
	}

	if !inherit {
		if len(eff.threads) == 0 && !hasAnyFlag(extraArgs, "-t", "--threads") {
			if affPlan != nil && affPlan.ApplyCPU && len(affPlan.TargetCPUs) > 0 {
				eff.threads = []uint32{uint32(len(affPlan.TargetCPUs))}
			}
		}
		return eff, parity
	}

	slotParams, paramSources := mergedSlotParams(slot, liveInst)
	if slotParams == nil {
		slotParams = map[string]string{}
	}
	if paramSources == nil {
		paramSources = map[string]string{}
	}
	parsedArgs := parseSlotServerArgs(slot, slotParams, weightsPath, stored, install, devices)
	for k, v := range parsedArgs.params {
		if v == "" {
			continue
		}
		slotParams[k] = v
		paramSources[k] = "slot_args"
	}
	parity.Omitted = append(parity.Omitted, parsedArgs.omitted...)

	handled := map[string]bool{}
	mark := func(k string) { handled[k] = true }

	// Slot host-only placement.
	if slot.GetPlacement() == v1.Placement_PLACEMENT_HOST {
		if len(spec.GetGpuLayers()) > 0 || hasAnyFlag(extraArgs, "-ngl", "--n-gpu-layers") || len(spec.GetDeviceIds()) > 0 {
			addOverridden("placement", "explicit device/gpu_layers", "host", "slot", "overridden by explicit sweep gpu_layers, device_ids, or extra_args")
		} else {
			eff.forceHostOnly = true
			eff.gpuLayers = []uint32{0}
			addInherited("placement", "host", "slot", "-ngl 0, CUDA_VISIBLE_DEVICES=''", "host-only slot hides GPUs and sets n_gpu_layers=0")
		}
	}

	// load_mode
	mark("load_mode")
	if slotLM := strings.TrimSpace(slotParams["load_mode"]); !isAutoOrEmpty(slotLM) {
		normLM, err := normalizeBenchLoadMode(slotLM)
		switch {
		case len(explicitLoadModes) > 0:
			addOverridden("load_mode", strings.Join(explicitLoadModes, ","), slotLM, paramSources["load_mode"], "")
		case hasAnyFlag(extraArgs, "-mmp", "--mmap", "-lm", "--load-mode", "-dio", "--direct-io", "-ml", "--mlock"):
			addOverridden("load_mode", "extra_args", slotLM, paramSources["load_mode"], "overridden by load-mode flag in extra_args")
		case err != nil:
			addOmitted("load_mode", slotLM, paramSources["load_mode"], err.Error())
		case hasCaps && !caps.SupportsLoadMode(normLM):
			addOmitted("load_mode", normLM, paramSources["load_mode"], "load_mode is not supported by this llama-bench binary")
		default:
			eff.loadMode = normLM
			eff.loadModes = []string{normLM}
			flag := cmp.Or(caps.FlagFor("--load-mode", "-lm"), caps.FlagFor("-mmp", "--mmap"), "--load-mode")
			addInherited("load_mode", normLM, paramSources["load_mode"], flag, "")
		}
	}

	// cache_type_k / cache_type_v
	mark("cache_type_k")
	if slotCK := strings.TrimSpace(slotParams["cache_type_k"]); !isAutoOrEmpty(slotCK) {
		switch {
		case eff.cacheTypeK != "":
			addOverridden("cache_type_k", eff.cacheTypeK, slotCK, paramSources["cache_type_k"], "")
		case hasAnyFlag(extraArgs, "-ctk", "--cache-type-k"):
			addOverridden("cache_type_k", "extra_args", slotCK, paramSources["cache_type_k"], "overridden by extra_args")
		default:
			eff.cacheTypeK = slotCK
			addInherited("cache_type_k", slotCK, paramSources["cache_type_k"], "-ctk", "")
		}
	}
	mark("cache_type_v")
	if slotCV := strings.TrimSpace(slotParams["cache_type_v"]); !isAutoOrEmpty(slotCV) {
		switch {
		case eff.cacheTypeV != "":
			addOverridden("cache_type_v", eff.cacheTypeV, slotCV, paramSources["cache_type_v"], "")
		case hasAnyFlag(extraArgs, "-ctv", "--cache-type-v"):
			addOverridden("cache_type_v", "extra_args", slotCV, paramSources["cache_type_v"], "overridden by extra_args")
		default:
			eff.cacheTypeV = slotCV
			addInherited("cache_type_v", slotCV, paramSources["cache_type_v"], "-ctv", "")
		}
	}

	// flash_attn
	mark("flash_attn")
	if slotFA := normalizeSwitchVal(slotParams["flash_attn"]); slotFA == "on" || slotFA == "off" {
		switch {
		case explicitFAMode != "":
			addOverridden("flash_attn", explicitFAMode, slotFA, paramSources["flash_attn"], "")
		case hasAnyFlag(extraArgs, "-fa", "--flash-attn"):
			addOverridden("flash_attn", "extra_args", slotFA, paramSources["flash_attn"], "overridden by extra_args")
		default:
			eff.flashAttnMode = slotFA
			eff.flashAttn = slotFA == "on"
			flagVal := "-fa 1"
			if slotFA == "off" {
				flagVal = "-fa 0"
			}
			addInherited("flash_attn", slotFA, paramSources["flash_attn"], flagVal, "")
		}
	}

	// n_batch
	mark("n_batch")
	if slotVal := strings.TrimSpace(slotParams["n_batch"]); !isAutoOrEmpty(slotVal) {
		switch {
		case len(eff.batches) > 0:
			addOverridden("n_batch", csvUint32(eff.batches), slotVal, paramSources["n_batch"], "")
		case hasAnyFlag(extraArgs, "-b", "--batch-size"):
			addOverridden("n_batch", "extra_args", slotVal, paramSources["n_batch"], "overridden by extra_args")
		default:
			if v, ok := parsePositiveUint32(slotVal); ok {
				eff.batches = []uint32{v}
				addInherited("n_batch", slotVal, paramSources["n_batch"], "-b", "")
			} else {
				addOmitted("n_batch", slotVal, paramSources["n_batch"], "non-positive batch size")
			}
		}
	}

	// n_ubatch
	mark("n_ubatch")
	if slotVal := strings.TrimSpace(slotParams["n_ubatch"]); !isAutoOrEmpty(slotVal) {
		switch {
		case len(eff.ubatches) > 0:
			addOverridden("n_ubatch", csvUint32(eff.ubatches), slotVal, paramSources["n_ubatch"], "")
		case hasAnyFlag(extraArgs, "-ub", "--ubatch-size"):
			addOverridden("n_ubatch", "extra_args", slotVal, paramSources["n_ubatch"], "overridden by extra_args")
		default:
			if v, ok := parsePositiveUint32(slotVal); ok {
				eff.ubatches = []uint32{v}
				addInherited("n_ubatch", slotVal, paramSources["n_ubatch"], "-ub", "")
			} else {
				addOmitted("n_ubatch", slotVal, paramSources["n_ubatch"], "non-positive micro-batch size")
			}
		}
	}

	// n_gpu_layers
	mark("n_gpu_layers")
	if slotVal := strings.TrimSpace(slotParams["n_gpu_layers"]); !isAutoOrEmpty(slotVal) {
		switch {
		case len(eff.gpuLayers) > 0:
			if !eff.forceHostOnly {
				addOverridden("n_gpu_layers", csvUint32(eff.gpuLayers), slotVal, paramSources["n_gpu_layers"], "")
			}
		case hasAnyFlag(extraArgs, "-ngl", "--n-gpu-layers"):
			addOverridden("n_gpu_layers", "extra_args", slotVal, paramSources["n_gpu_layers"], "overridden by extra_args")
		default:
			if strings.EqualFold(slotVal, "all") {
				eff.gpuLayers = []uint32{999}
				addInherited("n_gpu_layers", "all (999)", paramSources["n_gpu_layers"], "-ngl", "")
			} else if v, ok := parseNonNegativeUint32(slotVal); ok {
				eff.gpuLayers = []uint32{v}
				addInherited("n_gpu_layers", slotVal, paramSources["n_gpu_layers"], "-ngl", "")
			} else {
				addOmitted("n_gpu_layers", slotVal, paramSources["n_gpu_layers"], "unparseable layer count")
			}
		}
	}

	// n_cpu_moe
	mark("n_cpu_moe")
	if slotVal := strings.TrimSpace(slotParams["n_cpu_moe"]); !isAutoOrEmpty(slotVal) {
		switch {
		case len(eff.cpuMoeLayers) > 0:
			addOverridden("n_cpu_moe", csvUint32(eff.cpuMoeLayers), slotVal, paramSources["n_cpu_moe"], "")
		case hasAnyFlag(extraArgs, "-ncmoe", "--n-cpu-moe"):
			addOverridden("n_cpu_moe", "extra_args", slotVal, paramSources["n_cpu_moe"], "overridden by extra_args")
		case hasCaps && !caps.Has("-ncmoe", "--n-cpu-moe"):
			addOmitted("n_cpu_moe", slotVal, paramSources["n_cpu_moe"], "installed llama-bench binary does not support -ncmoe")
		default:
			if v, ok := parseNonNegativeUint32(slotVal); ok {
				eff.cpuMoeLayers = []uint32{v}
				addInherited("n_cpu_moe", slotVal, paramSources["n_cpu_moe"], "-ncmoe", "")
			} else {
				addOmitted("n_cpu_moe", slotVal, paramSources["n_cpu_moe"], "unparseable CPU MoE layer count")
			}
		}
	}

	// cpu_moe
	mark("cpu_moe")
	if isExplicitOn(slotParams["cpu_moe"]) {
		switch {
		case len(eff.cpuMoeLayers) > 0 || len(spec.GetCpuMoeLayers()) > 0 || hasAnyFlag(extraArgs, "--cpu-moe", "-cmoe", "-ncmoe", "--n-cpu-moe"):
			overrideVal := "override"
			if len(eff.cpuMoeLayers) > 0 {
				overrideVal = "n_cpu_moe=" + csvUint32(eff.cpuMoeLayers)
			}
			addOverridden("cpu_moe", overrideVal, "true", paramSources["cpu_moe"], "superseded by explicit n_cpu_moe or extra_args")
		case caps != nil && caps.Has("--cpu-moe", "-cmoe"):
			eff.cpuMoe = true
			addInherited("cpu_moe", "true", paramSources["cpu_moe"], caps.FlagFor("--cpu-moe", "-cmoe"), "")
		case !hasCaps || caps.Has("-ot", "--override-tensor"):
			eff.cpuMoe = true
			addInherited("cpu_moe", "true", paramSources["cpu_moe"], `-ot "\.ffn_.*_exps\.=CPU"`, "translated --cpu-moe into tensor override")
		case caps.Has("-ncmoe", "--n-cpu-moe"):
			eff.cpuMoe = true
			addInherited("cpu_moe", "true", paramSources["cpu_moe"], "-ncmoe 999", "translated --cpu-moe into -ncmoe 999")
		default:
			addOmitted("cpu_moe", "true", paramSources["cpu_moe"], "installed llama-bench binary does not support --cpu-moe, -ot, or -ncmoe")
		}
	}

	// override_tensor (param + slot_args)
	mark("override_tensor")
	var slotOT []string
	var slotOTSource string
	if rawOT := strings.TrimSpace(slotParams["override_tensor"]); rawOT != "" {
		slotOT = append(slotOT, splitOverrideTensors(rawOT)...)
		slotOTSource = paramSources["override_tensor"]
	}
	if len(parsedArgs.overrideTensors) > 0 {
		slotOT = append(slotOT, parsedArgs.overrideTensors...)
		if slotOTSource == "" {
			slotOTSource = "slot_args"
		}
	}
	if len(slotOT) > 0 {
		switch {
		case hasAnyFlag(extraArgs, "-ot", "--override-tensor"):
			addOverridden("override_tensor", "extra_args", strings.Join(slotOT, ","), slotOTSource, "overridden by -ot/--override-tensor in extra_args")
		case hasCaps && !caps.Has("-ot", "--override-tensor"):
			addOmitted("override_tensor", strings.Join(slotOT, ","), slotOTSource, "installed llama-bench binary does not support -ot/--override-tensor")
		default:
			eff.overrideTensors = slotOT
			addInherited("override_tensor", strings.Join(slotOT, ","), slotOTSource, cmp.Or(caps.FlagFor("-ot", "--override-tensor"), "-ot"), "")
		}
	}

	// moe_cache_mib
	mark("moe_cache_mib")
	if slotVal := strings.TrimSpace(slotParams["moe_cache_mib"]); !isAutoOrEmpty(slotVal) && slotVal != "0" {
		switch {
		case len(eff.moeCacheMib) > 0:
			addOverridden("moe_cache_mib", csvUint32(eff.moeCacheMib), slotVal, paramSources["moe_cache_mib"], "")
		case hasAnyFlag(extraArgs, "--moe-cache-mib"):
			addOverridden("moe_cache_mib", "extra_args", slotVal, paramSources["moe_cache_mib"], "overridden by extra_args")
		case hasCaps && !caps.Has("--moe-cache-mib"):
			addOmitted("moe_cache_mib", slotVal, paramSources["moe_cache_mib"], "installed llama-bench binary does not support --moe-cache-mib")
		default:
			if v, ok := parsePositiveUint32(slotVal); ok {
				eff.moeCacheMib = []uint32{v}
				addInherited("moe_cache_mib", slotVal, paramSources["moe_cache_mib"], "--moe-cache-mib", "")
			}
		}
	}

	// moe_cache_fit
	mark("moe_cache_fit")
	if isExplicitOn(slotParams["moe_cache_fit"]) {
		switch {
		case hasAnyFlag(extraArgs, "--moe-cache-fit"):
			addOverridden("moe_cache_fit", "extra_args", "true", paramSources["moe_cache_fit"], "overridden by extra_args")
		case hasCaps && !caps.Has("--moe-cache-fit"):
			addOmitted("moe_cache_fit", "true", paramSources["moe_cache_fit"], "installed llama-bench binary does not support --moe-cache-fit")
		default:
			eff.moeCacheFit = true
			addInherited("moe_cache_fit", "true", paramSources["moe_cache_fit"], cmp.Or(caps.FlagFor("--moe-cache-fit"), "--moe-cache-fit"), "")
		}
	}

	// moe_cache_cpu_share
	mark("moe_cache_cpu_share")
	if slotVal := strings.TrimSpace(slotParams["moe_cache_cpu_share"]); !isAutoOrEmpty(slotVal) {
		switch {
		case hasAnyFlag(extraArgs, "--moe-cache-cpu-share"):
			addOverridden("moe_cache_cpu_share", "extra_args", slotVal, paramSources["moe_cache_cpu_share"], "overridden by extra_args")
		case hasCaps && !caps.Has("--moe-cache-cpu-share"):
			addOmitted("moe_cache_cpu_share", slotVal, paramSources["moe_cache_cpu_share"], "installed llama-bench binary does not support --moe-cache-cpu-share")
		default:
			if f, err := strconv.ParseFloat(slotVal, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
				eff.moeCacheCPUShare = slotVal
				addInherited("moe_cache_cpu_share", slotVal, paramSources["moe_cache_cpu_share"], cmp.Or(caps.FlagFor("--moe-cache-cpu-share"), "--moe-cache-cpu-share"), "")
			} else {
				addOmitted("moe_cache_cpu_share", slotVal, paramSources["moe_cache_cpu_share"], "unparseable moe_cache_cpu_share value")
			}
		}
	}

	// threads
	mark("threads")
	if slotVal := strings.TrimSpace(slotParams["threads"]); !isAutoOrEmpty(slotVal) && slotVal != "-1" {
		switch {
		case len(eff.threads) > 0:
			addOverridden("threads", csvUint32(eff.threads), slotVal, paramSources["threads"], "")
		case hasAnyFlag(extraArgs, "-t", "--threads"):
			addOverridden("threads", "extra_args", slotVal, paramSources["threads"], "overridden by extra_args")
		default:
			if v, ok := parsePositiveUint32(slotVal); ok {
				eff.threads = []uint32{v}
				addInherited("threads", slotVal, paramSources["threads"], "-t", "")
			}
		}
	}
	if len(eff.threads) == 0 && !hasAnyFlag(extraArgs, "-t", "--threads") {
		if affPlan != nil && affPlan.ApplyCPU && len(affPlan.TargetCPUs) > 0 {
			eff.threads = []uint32{uint32(len(affPlan.TargetCPUs))}
		}
	}

	// kv_offload
	mark("kv_offload")
	if slotKV := normalizeSwitchVal(slotParams["kv_offload"]); slotKV == "on" || slotKV == "off" {
		switch {
		case explicitKVOffload != "":
			addOverridden("kv_offload", explicitKVOffload, slotKV, paramSources["kv_offload"], "")
		case hasAnyFlag(extraArgs, "-nkvo", "--no-kv-offload"):
			addOverridden("kv_offload", "extra_args", slotKV, paramSources["kv_offload"], "overridden by extra_args")
		case slotKV == "off" && hasCaps && !caps.Has("-nkvo", "--no-kv-offload"):
			addOmitted("kv_offload", slotKV, paramSources["kv_offload"], "installed llama-bench binary does not support -nkvo/--no-kv-offload")
		default:
			eff.kvOffload = slotKV
			eff.kvOffloadOff = slotKV == "off"
			if slotKV == "off" {
				addInherited("kv_offload", slotKV, paramSources["kv_offload"], cmp.Or(caps.FlagFor("-nkvo", "--no-kv-offload"), "-nkvo")+" 1", "")
			} else {
				addInherited("kv_offload", slotKV, paramSources["kv_offload"], "default (enabled)", "")
			}
		}
	}

	// op_offload
	mark("op_offload")
	if slotOp := normalizeSwitchVal(slotParams["op_offload"]); slotOp == "on" || slotOp == "off" {
		switch {
		case explicitOpOffload != "":
			addOverridden("op_offload", explicitOpOffload, slotOp, paramSources["op_offload"], "")
		case hasAnyFlag(extraArgs, "-nopo", "--no-op-offload", "-opo", "--op-offload"):
			addOverridden("op_offload", "extra_args", slotOp, paramSources["op_offload"], "overridden by extra_args")
		case slotOp == "off" && hasCaps && !caps.Has("--no-op-offload", "-nopo", "--op-offload", "-opo"):
			addOmitted("op_offload", slotOp, paramSources["op_offload"], "installed llama-bench binary does not support op-offload flags")
		default:
			eff.opOffload = slotOp
			eff.opOffloadOff = slotOp == "off"
			if slotOp == "off" {
				flag := cmp.Or(caps.FlagFor("--no-op-offload", "-nopo"), caps.FlagFor("--op-offload", "-opo"), "-nopo")
				addInherited("op_offload", slotOp, paramSources["op_offload"], flag, "")
			} else {
				addInherited("op_offload", slotOp, paramSources["op_offload"], "default (enabled)", "")
			}
		}
	}

	// repack
	mark("repack")
	if slotRep := normalizeSwitchVal(slotParams["repack"]); slotRep == "on" || slotRep == "off" {
		switch {
		case explicitRepack != "":
			addOverridden("repack", explicitRepack, slotRep, paramSources["repack"], "")
		case hasAnyFlag(extraArgs, "--repack", "-rtr", "--no-repack"):
			addOverridden("repack", "extra_args", slotRep, paramSources["repack"], "overridden by extra_args")
		case slotRep == "off" && hasCaps && !caps.Has("--repack", "-rtr", "--no-repack"):
			addOmitted("repack", slotRep, paramSources["repack"], "installed llama-bench binary does not support repack flags")
		default:
			eff.repack = slotRep
			eff.repackOff = slotRep == "off"
			if slotRep == "off" {
				flag := cmp.Or(caps.FlagFor("--repack", "-rtr"), caps.FlagFor("--no-repack"), "--repack 0")
				addInherited("repack", slotRep, paramSources["repack"], flag, "")
			} else {
				addInherited("repack", slotRep, paramSources["repack"], "default (enabled)", "")
			}
		}
	}

	// split_mode, tensor_split, main_gpu, numa, no_host, device
	mark("split_mode")
	if sm := strings.TrimSpace(slotParams["split_mode"]); !isAutoOrEmpty(sm) {
		switch {
		case hasAnyFlag(extraArgs, "-sm", "--split-mode"):
			addOverridden("split_mode", "extra_args", sm, paramSources["split_mode"], "overridden by extra_args")
		case hasCaps && !caps.Has("-sm", "--split-mode"):
			addOmitted("split_mode", sm, paramSources["split_mode"], "installed llama-bench binary does not support -sm/--split-mode")
		default:
			eff.splitMode = sm
			addInherited("split_mode", sm, paramSources["split_mode"], cmp.Or(caps.FlagFor("-sm", "--split-mode"), "-sm"), "")
		}
	}

	mark("tensor_split")
	if ts := strings.TrimSpace(slotParams["tensor_split"]); !isAutoOrEmpty(ts) {
		switch {
		case hasAnyFlag(extraArgs, "-ts", "--tensor-split"):
			addOverridden("tensor_split", "extra_args", ts, paramSources["tensor_split"], "overridden by extra_args")
		case hasCaps && !caps.Has("-ts", "--tensor-split"):
			addOmitted("tensor_split", ts, paramSources["tensor_split"], "installed llama-bench binary does not support -ts/--tensor-split")
		default:
			eff.tensorSplit = ts
			addInherited("tensor_split", ts, paramSources["tensor_split"], cmp.Or(caps.FlagFor("-ts", "--tensor-split"), "-ts"), "")
		}
	}

	mark("main_gpu")
	if mg := strings.TrimSpace(slotParams["main_gpu"]); !isAutoOrEmpty(mg) {
		switch {
		case hasAnyFlag(extraArgs, "-mg", "--main-gpu"):
			addOverridden("main_gpu", "extra_args", mg, paramSources["main_gpu"], "overridden by extra_args")
		case hasCaps && !caps.Has("-mg", "--main-gpu"):
			addOmitted("main_gpu", mg, paramSources["main_gpu"], "installed llama-bench binary does not support -mg/--main-gpu")
		default:
			eff.mainGPU = mg
			addInherited("main_gpu", mg, paramSources["main_gpu"], cmp.Or(caps.FlagFor("-mg", "--main-gpu"), "-mg"), "")
		}
	}

	mark("numa")
	if numa := strings.TrimSpace(slotParams["numa"]); !isAutoOrEmpty(numa) {
		switch {
		case hasAnyFlag(extraArgs, "--numa"):
			addOverridden("numa", "extra_args", numa, paramSources["numa"], "overridden by extra_args")
		case hasCaps && !caps.Has("--numa"):
			addOmitted("numa", numa, paramSources["numa"], "installed llama-bench binary does not support --numa")
		default:
			eff.numa = numa
			addInherited("numa", numa, paramSources["numa"], "--numa", "")
		}
	}

	mark("no_host")
	if isExplicitOn(slotParams["no_host"]) {
		switch {
		case hasAnyFlag(extraArgs, "--no-host", "-nh"):
			addOverridden("no_host", "extra_args", "true", paramSources["no_host"], "overridden by extra_args")
		case hasCaps && !caps.Has("--no-host", "-nh"):
			addOmitted("no_host", "true", paramSources["no_host"], "installed llama-bench binary does not support --no-host")
		default:
			eff.noHost = true
			addInherited("no_host", "true", paramSources["no_host"], cmp.Or(caps.FlagFor("--no-host", "-nh"), "--no-host"), "")
		}
	}

	mark("device")
	if dev := strings.TrimSpace(slotParams["device"]); !isAutoOrEmpty(dev) {
		switch {
		case hasAnyFlag(extraArgs, "-dev", "--device"):
			addOverridden("device", "extra_args", dev, paramSources["device"], "overridden by extra_args")
		case hasCaps && !caps.Has("-dev", "--device"):
			addOmitted("device", dev, paramSources["device"], "installed llama-bench binary does not support -dev/--device")
		default:
			eff.device = dev
			addInherited("device", dev, paramSources["device"], cmp.Or(caps.FlagFor("-dev", "--device"), "-dev"), "")
		}
	}

	// cuda_disable_graphs -> GGML_CUDA_DISABLE_GRAPHS=1
	mark("cuda_disable_graphs")
	if isExplicitOn(slotParams["cuda_disable_graphs"]) {
		if eff.env == nil {
			eff.env = map[string]string{}
		}
		if _, exists := slotParams["env.GGML_CUDA_DISABLE_GRAPHS"]; !exists {
			eff.env["GGML_CUDA_DISABLE_GRAPHS"] = "1"
			addInherited("cuda_disable_graphs", "true", paramSources["cuda_disable_graphs"], "env:GGML_CUDA_DISABLE_GRAPHS=1", "")
		}
	}

	// Chonk/MoE tuning env params; explicit env.<VAR> overrides take precedence.
	for _, m := range chonkEnvMappings {
		mark(m.param)
		v := strings.TrimSpace(slotParams[m.param])
		if isAutoOrEmpty(v) {
			continue
		}
		if _, exists := slotParams["env."+m.envName]; exists {
			continue
		}
		if eff.env == nil {
			eff.env = map[string]string{}
		}
		eff.env[m.envName] = v
		addInherited(m.param, v, paramSources[m.param], "env:"+m.envName+"="+v, "")
	}

	// env.* parameters and remaining omitted server-only parameters.
	keys := make([]string, 0, len(slotParams))
	for k := range slotParams {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if handled[k] {
			continue
		}
		v := strings.TrimSpace(slotParams[k])
		if isAutoOrEmpty(v) {
			continue
		}
		if name, ok := strings.CutPrefix(k, "env."); ok && name != "" {
			if eff.env == nil {
				eff.env = map[string]string{}
			}
			eff.env[name] = v
			addInherited(k, v, paramSources[k], "env:"+name, "")
			continue
		}
		// Skip default false/no-op diagnostic switches unless explicitly configured meaningfully.
		if isNoOpSlotParam(k, v) {
			continue
		}
		addOmitted(k, v, paramSources[k], omittedParamReason(k))
	}

	sortParityReport(parity)
	return eff, parity
}

func resolveExplicitLoadModes(spec *v1.OfflineSweepSpec) []string {
	if spec == nil {
		return nil
	}
	var out []string
	for _, raw := range spec.GetLoadModes() {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		if norm, err := normalizeBenchLoadMode(raw); err == nil && !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	if len(out) > 0 {
		return out
	}
	if lm := strings.TrimSpace(spec.GetLoadMode()); lm != "" {
		if norm, err := normalizeBenchLoadMode(lm); err == nil {
			return []string{norm}
		}
	}
	return nil
}

var chonkEnvMappings = []struct {
	param   string
	envName string
}{
	{"chonk_moe_prefetch", "LLAMA_CHONK_MOE_PREFETCH"},
	{"chonk_graph_cache", "LLAMA_CHONK_GRAPH_CACHE"},
	{"cuda_graph_slots", "LLAMA_CUDA_GRAPH_SLOTS"},
	{"moe_cache_fill_ctas", "LLAMA_MOE_CACHE_FILL_CTAS"},
	{"moe_cache_borrow", "LLAMA_MOE_CACHE_BORROW"},
	{"moe_cache_max_in_graph", "LLAMA_MOE_CACHE_MAX_IN_GRAPH"},
	{"moe_prefill_stream", "LLAMA_MOE_PREFILL_STREAM"},
	{"moe_prefill_stream_selective", "LLAMA_MOE_PREFILL_STREAM_SELECTIVE"},
	{"moe_prefill_stream_min_tokens", "LLAMA_MOE_PREFILL_STREAM_MIN_TOKENS"},
	{"moe_prefill_stream_lookahead", "LLAMA_MOE_PREFILL_STREAM_LOOKAHEAD"},
	{"moe_prefill_lookahead_k", "LLAMA_MOE_PREFILL_LOOKAHEAD_K"},
	{"moe_cache_split_join", "LLAMA_MOE_CACHE_SPLIT_JOIN"},
	{"target_greedy_argmax", "LLAMA_TARGET_GREEDY_ARGMAX"},
	{"draft_gpu_argmax", "LLAMA_DRAFT_GPU_ARGMAX"},
	{"nemochonk_gdp3", "LLAMA_NEMOCHONK_GDP3"},
	{"spec_verify_buckets", "LLAMA_SPEC_VERIFY_BUCKETS"},
	{"moe_pin_experts", "LLAMA_MOE_PIN_EXPERTS"},
	{"moe_cache_willneed", "LLAMA_MOE_CACHE_WILLNEED"},
	{"moe_cache_stats", "LLAMA_MOE_CACHE_STATS"},
	{"chonk_profile", "LLAMA_CHONK_PROFILE"},
}

func isNoOpSlotParam(name, val string) bool {
	if val == "false" {
		switch name {
		case "cpu_moe", "moe_cache_fit", "no_host", "cuda_disable_graphs", "swa_full", "embedding", "reranking",
			"verbose_prompt", "no_warmup", "no_perf", "check_tensors", "offline", "props",
			"lora_init_without_apply", "draft_cpu_moe":
			return true
		}
	}
	if name == "n_parallel" && val == "-1" {
		return true
	}
	if name == "threads" && val == "-1" {
		return true
	}
	return false
}

func omittedParamReason(name string) string {
	switch {
	case name == "n_ctx":
		return "llama-bench allocates context per sweep point (depth + prompt + gen) instead of fixed server n_ctx; use depth_tokens to test long-context depth"
	case name == "n_parallel" || name == "kv_unified" || name == "kv_unified_per_slot" || name == "cont_batching":
		return "llama-bench runs single-sequence benchmarks and does not model multi-slot server concurrency"
	case name == "spec_type" || name == "draft_model" || strings.HasPrefix(name, "draft_") || strings.HasPrefix(name, "ngram_") || strings.HasPrefix(name, "lookup_cache_"):
		return "llama-bench does not support speculative decoding or draft models; use an online benchmark"
	case name == "cache_ram" || name == "cache_prompt" || name == "cache_idle_slots" || name == "ctx_checkpoints" || name == "checkpoint_min_step" || name == "cache_reuse" || name == "slot_prompt_similarity":
		return "server-only prompt cache / slot reuse setting has no llama-bench equivalent"
	case strings.HasPrefix(name, "rope_") || strings.HasPrefix(name, "yarn_"):
		return "RoPE/YaRN context scaling flags are not exposed by llama-bench"
	case strings.HasPrefix(name, "lora") || strings.HasPrefix(name, "control_vector"):
		return "LoRA adapters and control vectors are not supported by llama-bench"
	case name == "fit" || name == "fit_ctx" || name == "fit_target":
		return "auto-fit solver runs only in llama-server; concrete solved placement params are inherited separately"
	case name == "threads_batch":
		return "llama-bench uses a single -t/--threads value rather than separate prompt-batch threads"
	case name == "n_cpu_ffn" || name == "lazy_mode" || name == "swa_full":
		return "llama-server placement/attention parameter has no llama-bench flag"
	default:
		return "server-only runtime parameter has no llama-bench equivalent"
	}
}

func redactParityValue(name, val string) string {
	if val == "" {
		return ""
	}
	if strings.HasPrefix(name, "-") {
		if masked := redact.Args([]string{name, val}); len(masked) >= 2 {
			return masked[1]
		}
	}
	secret := redact.IsSecretKey(name)
	if !secret {
		if envName, ok := strings.CutPrefix(name, "env."); ok {
			secret = redact.IsSecretKey(envName)
		}
	}
	if secret {
		return redact.Placeholder
	}
	return redact.String(val)
}

func sortParityReport(p *v1.BenchmarkParityReport) {
	if p == nil {
		return
	}
	cmpSetting := func(a, b *v1.BenchmarkParitySetting) int {
		if c := strings.Compare(a.GetName(), b.GetName()); c != 0 {
			return c
		}
		return strings.Compare(a.GetSource(), b.GetSource())
	}
	slices.SortFunc(p.Inherited, cmpSetting)
	slices.SortFunc(p.Overridden, cmpSetting)
	slices.SortFunc(p.Omitted, cmpSetting)
}
