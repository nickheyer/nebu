package bench

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

const maxPreviewPoints = 512

// Preview resolves a benchmark specification into its exact command(s), inherited slot settings,
// effective defaults, expanded sweep matrix, device and affinity resolution, and compatibility
// warnings without persisting a run, stopping a slot, or executing anything.
func (m *Manager) Preview(ctx context.Context, req *v1.PreviewBenchmarkRequest) (*v1.PreviewBenchmarkResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: request is nil", ErrBenchmark)
	}
	hasOnline := req.GetOnline() != nil
	hasOffline := req.GetOffline() != nil
	if hasOnline == hasOffline {
		return nil, fmt.Errorf("%w: exactly one of online or offline spec is required", ErrBenchmark)
	}
	if req.GetHardware().GetSampleIntervalMs() > 60000 {
		return nil, fmt.Errorf("%w: sample_interval_ms %d exceeds 60000", ErrBenchmark, req.GetHardware().GetSampleIntervalMs())
	}

	run := &v1.BenchmarkRun{
		Name:            strings.TrimSpace(req.GetName()),
		Tags:            cleanTags(req.GetTags()),
		HardwareOptions: cloneHardwareOptions(req.GetHardware()),
	}

	if hasOffline {
		return m.previewOffline(ctx, proto.Clone(req.GetOffline()).(*v1.OfflineSweepSpec), run)
	}
	return m.previewOnline(ctx, proto.Clone(req.GetOnline()).(*v1.OnlineBenchmarkSpec), run)
}

func (m *Manager) previewOffline(ctx context.Context, spec *v1.OfflineSweepSpec, run *v1.BenchmarkRun) (*v1.PreviewBenchmarkResponse, error) {
	prep, err := m.prepareOfflineWithOptions(ctx, spec, run, true)
	if err != nil {
		return nil, err
	}

	repCount := prep.effective.repetitions
	if repCount == 0 {
		repCount = defaultBenchReps
	}

	var warnings []string
	addWarn := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg != "" && !slices.Contains(warnings, msg) {
			warnings = append(warnings, msg)
		}
	}

	if prep.gpusBusy {
		details := strings.Join(prep.gpuBusyDetails, "; ")
		switch {
		case spec.GetBorrowSlot() && prep.slot != nil:
			addWarn(fmt.Sprintf("target GPUs are currently occupied (%s); borrow_slot will cleanly stop and relaunch slot %s during execution", details, prep.slot.GetName()))
		case spec.GetAllowBusy():
			addWarn(fmt.Sprintf("target GPUs are currently occupied (%s); allow_busy is enabled so execution will proceed despite active processes", details))
		default:
			addWarn(fmt.Sprintf("target GPUs are currently occupied (%s); execution will fail unless borrow_slot or allow_busy is enabled", details))
		}
	}

	if notice := m.applyPerfPreflight(ctx, run); notice != "" {
		addWarn("perf preflight: " + notice)
	}

	if prep.affPlan != nil {
		for _, w := range prep.affPlan.Warnings {
			addWarn(w)
		}
	}

	var commands []string
	var primaryCmd []string
	var points []*v1.PreviewSweepPoint
	var syntheticTrials []*v1.BenchmarkTrial
	truncated := false

	for _, group := range prep.groups {
		groupArgs, err := previewGroupArgs(prep, group, repCount)
		if err != nil {
			return nil, err
		}
		if warn := offlineMmapWarning(prep.affPlan, group.loadMode, groupArgs); warn != "" {
			addWarn(warn)
		}

		groupCmd := redact.Args(append([]string{prep.benchBinary}, groupArgs...))
		if len(primaryCmd) == 0 {
			primaryCmd = groupCmd
		}
		commands = append(commands, strings.Join(groupCmd, " "))

		groupPts := expandGroupPreviewPoints(group, groupCmd, prep.varyingKeys, prep.stored, repCount)
		for _, pt := range groupPts {
			syntheticTrials = append(syntheticTrials, &v1.BenchmarkTrial{
				Name:             pt.GetName(),
				ContextCapacity:  pt.GetContextCapacity(),
				EffectiveKvBytes: pt.GetEffectiveKvBytes(),
			})
			if len(points) < maxPreviewPoints {
				points = append(points, pt)
			} else {
				truncated = true
			}
		}
	}

	if truncated {
		addWarn(fmt.Sprintf("preview sweep matrix contains %d points; showing first %d points", prep.totalPoints, maxPreviewPoints))
	}

	for _, warn := range buildProductionMismatchWarnings(prep.slot, prep.liveInst, prep.stored, syntheticTrials, 0) {
		addWarn(warn)
	}

	devIDs := make([]string, 0, len(prep.devices))
	for _, d := range prep.devices {
		if d.GetId() != "" {
			devIDs = append(devIDs, d.GetId())
		}
	}

	effDefaults := buildOfflineEffectiveDefaults(prep)

	resp := &v1.PreviewBenchmarkResponse{
		Kind:                    v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		SlotId:                  prep.slot.GetId(),
		SlotName:                prep.slot.GetName(),
		RuntimeId:               prep.runtimeID,
		InstallId:               prep.install.GetId(),
		Binary:                  prep.benchBinary,
		Command:                 primaryCmd,
		Commands:                commands,
		EnvOverrides:            redact.Env(prep.envOverrides),
		EffectiveDefaults:       effDefaults,
		Parity:                  run.GetParity(),
		Points:                  points,
		TotalPoints:             prep.totalPoints,
		RepetitionsPerPoint:     repCount,
		TotalRepetitions:        prep.totalPoints * repCount,
		DeviceIds:               devIDs,
		GpusBusy:                prep.gpusBusy,
		Affinity:                cloneAffinity(prep.affinity),
		AffinityPreview:         previewAffinityReport(prep.affPlan),
		EffectiveWarmupStrategy: prep.warmupStrategy,
		WarmupRepetitions:       prep.effective.warmupRepetitions,
		WarmupDurationMs:        prep.effective.warmupDurationMs,
		Warnings:                warnings,
		Provenance:              run.GetProvenance(),
	}
	return SanitizePreview(resp), nil
}

func (m *Manager) previewOnline(ctx context.Context, spec *v1.OnlineBenchmarkSpec, run *v1.BenchmarkRun) (*v1.PreviewBenchmarkResponse, error) {
	prep, err := m.prepareOnline(ctx, spec, run)
	if err != nil {
		return nil, err
	}

	var warnings []string
	addWarn := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg != "" && !slices.Contains(warnings, msg) {
			warnings = append(warnings, msg)
		}
	}
	if notice := m.applyPerfPreflight(ctx, run); notice != "" {
		addWarn("perf preflight: " + notice)
	}
	if prep.affPlan != nil {
		for _, w := range prep.affPlan.Warnings {
			addWarn(w)
		}
	}

	uncached := isOnlineUncached(prep.spec)
	if len(prep.candidates) > 0 && prep.slot != nil {
		addWarn(fmt.Sprintf("online sweep will sequentially apply %d candidate configuration(s) to slot %q with uncached prompts and restore the original slot configuration afterward",
			len(prep.candidates), prep.slot.GetName()))
	}

	contextCap, effectiveKV := onlineContextAndKV(prep.instance, prep.slot, prep.stored)

	var points []*v1.PreviewSweepPoint
	var totalPoints uint32
	var totalReps uint32
	var repsPerPoint uint32

	buildCasePoint := func(prefix string, extraParams map[string]string, c *v1.BenchmarkPromptCase) *v1.PreviewSweepPoint {
		pm := map[string]string{
			"max_tokens":  strconv.FormatUint(uint64(c.GetMaxTokens()), 10),
			"repeats":     strconv.FormatUint(uint64(c.GetRepeats()), 10),
			"concurrency": strconv.FormatUint(uint64(max(c.GetConcurrency(), 1)), 10),
		}
		if c.GetPadTokens() > 0 {
			pm["pad_tokens"] = strconv.FormatUint(uint64(c.GetPadTokens()), 10)
		}
		if c.GetWarmup() > 0 {
			pm["warmup"] = strconv.FormatUint(uint64(c.GetWarmup()), 10)
		}
		if uncached {
			pm["uncached"] = "true"
		}
		for k, v := range extraParams {
			pm[k] = v
		}
		ptName := c.GetName()
		if prefix != "" {
			ptName = prefix + "/" + ptName
		}
		return &v1.PreviewSweepPoint{
			Name:             ptName,
			Params:           redact.Params(pm),
			Repetitions:      c.GetRepeats(),
			ContextCapacity:  contextCap,
			EffectiveKvBytes: effectiveKV,
		}
	}

	uniformReps := true
	var firstReps uint32
	recordCase := func(prefix string, extraParams map[string]string, c *v1.BenchmarkPromptCase) {
		totalPoints++
		reps := c.GetRepeats()
		totalReps += reps
		if firstReps == 0 {
			firstReps = reps
		} else if reps != firstReps {
			uniformReps = false
		}
		if len(points) < maxPreviewPoints {
			points = append(points, buildCasePoint(prefix, extraParams, c))
		}
	}

	if len(prep.candidates) > 0 {
		for _, candIdx := range buildCandidateSchedule(len(prep.candidates), prep.spec.GetAbbaInterleave()) {
			cand := prep.candidates[candIdx]
			candPM := candidatePointParams(cand)
			for _, c := range prep.cases {
				recordCase(cand.GetName(), candPM, c)
			}
		}
	} else {
		for _, c := range prep.cases {
			recordCase("", nil, c)
		}
	}
	if uniformReps {
		repsPerPoint = firstReps
	} else {
		repsPerPoint = 0
	}

	var cmd []string
	var commands []string
	var binary string
	if prov := run.GetProvenance(); prov != nil {
		binary = prov.GetExecutablePath()
		cmd = redact.Args(prov.GetCommand())
		if len(cmd) > 0 {
			commands = []string{strings.Join(cmd, " ")}
		}
	}

	devIDs := make([]string, 0, len(prep.devices))
	for _, d := range prep.devices {
		if d.GetId() != "" {
			devIDs = append(devIDs, d.GetId())
		}
	}

	effDefaults := map[string]string{
		"max_tokens":  strconv.Itoa(defaultOnlineMaxToks),
		"repeats":     strconv.Itoa(defaultOnlineRepeats),
		"concurrency": "1",
		"uncached":    strconv.FormatBool(uncached),
		"direct":      strconv.FormatBool(prep.spec.GetDirect()),
	}
	if prep.spec.GetVerifyParity() {
		effDefaults["verify_parity"] = "true"
	}
	if prep.spec.GetAbbaInterleave() {
		effDefaults["abba_interleave"] = "true"
	}
	if prep.spec.GetPromoteWinner() {
		effDefaults["promote_winner"] = "true"
	}
	if prep.spec.GetDirect() && prep.endpoint != "" {
		effDefaults["endpoint"] = prep.endpoint
	} else if prep.gatewayModel != "" {
		effDefaults["gateway_model"] = prep.gatewayModel
	}

	var envOverrides map[string]string
	if prov := run.GetProvenance(); prov != nil && len(prov.GetEnvOverrides()) > 0 {
		envOverrides = redact.Env(prov.GetEnvOverrides())
	}

	var warmupReps uint32
	var totalWarmups uint32
	for _, c := range prep.cases {
		if w := c.GetWarmup(); w > 0 {
			totalWarmups += w
			if w > warmupReps {
				warmupReps = w
			}
		}
	}
	warmupStrategy := warmupStrategyNone
	if totalWarmups > 0 {
		warmupStrategy = warmupStrategyPreRun
	}

	resp := &v1.PreviewBenchmarkResponse{
		Kind:                    v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
		SlotId:                  run.GetSlotId(),
		SlotName:                prep.slot.GetName(),
		RuntimeId:               run.GetRuntimeId(),
		InstallId:               run.GetInstallId(),
		Binary:                  binary,
		Command:                 cmd,
		Commands:                commands,
		EnvOverrides:            envOverrides,
		EffectiveDefaults:       effDefaults,
		Points:                  points,
		TotalPoints:             totalPoints,
		RepetitionsPerPoint:     repsPerPoint,
		TotalRepetitions:        totalReps,
		DeviceIds:               devIDs,
		Affinity:                cloneAffinity(run.GetAffinity()),
		AffinityPreview:         previewAffinityReport(prep.affPlan),
		EffectiveWarmupStrategy: warmupStrategy,
		WarmupRepetitions:       warmupReps,
		Warnings:                warnings,
		Provenance:              run.GetProvenance(),
	}
	return SanitizePreview(resp), nil
}

func previewGroupArgs(prep *offlinePrepared, group offlineLoadGroup, repCount uint32) ([]string, error) {
	var extraWarmup []string
	var repOverride uint32
	switch prep.warmupStrategy {
	case warmupStrategyNative:
		if prep.caps != nil && prep.caps.WarmupFlag != "" && prep.effective.warmupRepetitions > 0 {
			extraWarmup = []string{prep.caps.WarmupFlag, strconv.FormatUint(uint64(prep.effective.warmupRepetitions), 10)}
		}
	case warmupStrategyDiscard:
		if prep.effective.warmupRepetitions > 0 {
			repOverride = repCount + prep.effective.warmupRepetitions
		}
	}
	return buildLlamaBenchArgsWithOptions(prep.weightsPath, group.effective, prep.caps, prep.outputFmt, extraWarmup, repOverride)
}

func expandGroupPreviewPoints(
	group offlineLoadGroup,
	groupCmd []string,
	varyingKeys []string,
	stored *v1.StoredModel,
	repCount uint32,
) []*v1.PreviewSweepPoint {
	eff := group.effective

	type workload struct {
		prompt uint32
		gen    uint32
	}
	var workloads []workload
	if len(eff.promptTokens) == 0 {
		workloads = append(workloads, workload{prompt: 512})
	} else {
		for _, p := range eff.promptTokens {
			if p > 0 {
				workloads = append(workloads, workload{prompt: p})
			}
		}
	}
	if len(eff.genTokens) == 0 {
		workloads = append(workloads, workload{gen: 128})
	} else {
		for _, n := range eff.genTokens {
			if n > 0 {
				workloads = append(workloads, workload{gen: n})
			}
		}
	}
	if len(workloads) == 0 {
		workloads = append(workloads, workload{prompt: 512})
	}

	depths := eff.depthTokens
	if len(depths) == 0 {
		depths = []uint32{0}
	}
	ubatches := optUint32List(eff.ubatches)
	batches := optUint32List(eff.batches)
	threads := optUint32List(eff.threads)

	var out []*v1.PreviewSweepPoint
	for _, w := range workloads {
		for _, d := range depths {
			for _, ub := range ubatches {
				for _, b := range batches {
					for _, th := range threads {
						pm := maps.Clone(group.loadParams)
						if pm == nil {
							pm = map[string]string{}
						}
						if ub.set {
							pm["n_ubatch"] = strconv.FormatUint(uint64(ub.val), 10)
						}
						if b.set {
							pm["n_batch"] = strconv.FormatUint(uint64(b.val), 10)
						}
						if th.set {
							pm["n_threads"] = strconv.FormatUint(uint64(th.val), 10)
						}
						if eff.flashAttnMode == "on" || (eff.flashAttnMode == "" && eff.flashAttn) {
							pm["flash_attn"] = "1"
						} else if eff.flashAttnMode == "off" {
							pm["flash_attn"] = "0"
						}
						if pm["load_mode"] == "" {
							pm["load_mode"] = cmp.Or(group.loadMode, "auto")
						}

						var base string
						switch {
						case w.prompt > 0 && w.gen == 0:
							base = fmt.Sprintf("pp%d", w.prompt)
						case w.gen > 0 && w.prompt == 0:
							base = fmt.Sprintf("tg%d", w.gen)
						default:
							base = fmt.Sprintf("pg%d+%d", w.prompt, w.gen)
						}
						if d > 0 {
							base += fmt.Sprintf("@d%d", d)
						}
						name := base
						if len(varyingKeys) > 0 {
							var suffix []string
							for _, k := range varyingKeys {
								if v, ok := pm[k]; ok && v != "" {
									suffix = append(suffix, k+"="+v)
								}
							}
							if len(suffix) > 0 {
								name = base + "/" + strings.Join(suffix, ",")
							}
						}

						ctxCap := d + w.prompt + w.gen
						ubVal := uint32(512)
						if ub.set && ub.val > 0 {
							ubVal = ub.val
						}
						kvBytes := estimateKVBytes(stored, ctxCap, ubVal, eff.cacheTypeK, eff.cacheTypeV)

						out = append(out, &v1.PreviewSweepPoint{
							Name:             name,
							Params:           redact.Params(pm),
							Command:          slices.Clone(groupCmd),
							Repetitions:      repCount,
							ContextCapacity:  ctxCap,
							EffectiveKvBytes: kvBytes,
						})
					}
				}
			}
		}
	}
	return out
}

type optUint32 struct {
	set bool
	val uint32
}

func optUint32List(vals []uint32) []optUint32 {
	if len(vals) == 0 {
		return []optUint32{{set: false}}
	}
	out := make([]optUint32, len(vals))
	for i, v := range vals {
		out[i] = optUint32{set: true, val: v}
	}
	return out
}

func buildOfflineEffectiveDefaults(prep *offlinePrepared) map[string]string {
	defaults := map[string]string{
		"output_format": cmp.Or(prep.outputFmt, "json"),
		"repetitions":   strconv.Itoa(defaultBenchReps),
	}
	if len(prep.effective.promptTokens) == 0 {
		defaults["prompt_tokens"] = "512"
	}
	if len(prep.effective.genTokens) == 0 {
		defaults["gen_tokens"] = "128"
	}
	if len(prep.effective.depthTokens) == 0 {
		defaults["depth_tokens"] = "0"
	}
	if len(prep.effective.loadModes) == 0 && prep.effective.loadMode == "" {
		defaults["load_mode"] = "auto"
	}
	if prep.caps != nil {
		for _, flagName := range trackedBenchDefaultFlags {
			if f, ok := prep.caps.Lookup(flagName); ok && strings.TrimSpace(f.Default) != "" {
				defaults[f.Canonical] = strings.TrimSpace(f.Default)
			}
		}
	}
	return redact.Params(defaults)
}

func previewAffinityReport(plan *affinity.Plan) *v1.AffinityReport {
	if plan == nil {
		return nil
	}
	rep := &v1.AffinityReport{
		Requested:               cloneAffinity(plan.Requested),
		TargetNodes:             slices.Clone(plan.TargetNodes),
		TargetCpus:              slices.Clone(plan.TargetCPUs),
		TargetCacheDomains:      slices.Clone(plan.TargetCacheDomains),
		TargetNodesRange:        affinity.FormatList(plan.TargetNodes),
		TargetCpusRange:         affinity.FormatList(plan.TargetCPUs),
		TargetCacheDomainsRange: affinity.FormatList(plan.TargetCacheDomains),
		Warnings:                slices.Clone(plan.Warnings),
		Detail:                  "resolved placement preview (not yet executed)",
	}
	return rep
}

// SanitizePreview returns a copy of resp with commands, environment overrides,
// defaults, parity values, point parameters, provenance, and warnings redacted.
func SanitizePreview(resp *v1.PreviewBenchmarkResponse) *v1.PreviewBenchmarkResponse {
	if resp == nil {
		return nil
	}
	out := proto.Clone(resp).(*v1.PreviewBenchmarkResponse)
	if len(out.Command) > 0 {
		out.Command = redact.Args(out.Command)
	}
	for i, c := range out.Commands {
		out.Commands[i] = redact.String(c)
	}
	if len(out.EnvOverrides) > 0 {
		out.EnvOverrides = redact.Env(out.EnvOverrides)
	}
	if len(out.EffectiveDefaults) > 0 {
		out.EffectiveDefaults = redact.Params(out.EffectiveDefaults)
	}
	if pr := out.Parity; pr != nil {
		sanitizeParitySettings(pr.Inherited)
		sanitizeParitySettings(pr.Overridden)
		sanitizeParitySettings(pr.Omitted)
	}
	for _, pt := range out.Points {
		if pt == nil {
			continue
		}
		if len(pt.Params) > 0 {
			pt.Params = redact.Params(pt.Params)
		}
		if len(pt.Command) > 0 {
			pt.Command = redact.Args(pt.Command)
		}
	}
	for i, w := range out.Warnings {
		out.Warnings[i] = redact.String(w)
	}
	if p := out.Provenance; p != nil {
		if len(p.Command) > 0 {
			p.Command = redact.Args(p.Command)
		}
		if len(p.EnvOverrides) > 0 {
			p.EnvOverrides = redact.Env(p.EnvOverrides)
		}
		if len(p.BuildVars) > 0 {
			p.BuildVars = redact.Params(p.BuildVars)
		}
		for i, patch := range p.BuildPatches {
			p.BuildPatches[i] = redact.String(patch)
		}
		if len(p.RuntimeDefaults) > 0 {
			p.RuntimeDefaults = redact.Params(p.RuntimeDefaults)
		}
	}
	return out
}
