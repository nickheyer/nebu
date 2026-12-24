package bench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
)

const (
	defaultOfflineRuntime  = "llamacpp"
	defaultBenchReps       = 5
	gpuBusyThresholdBytes  = 512 << 20
	borrowRelaunchTimeout  = 2 * time.Minute
	maxStderrKeepBytes     = 64 << 10
	maxStdoutDiagBytes     = 64 << 10
	maxStdoutRawBytes      = 8 << 20
	maxJSONLLineBytes      = 4 << 20
	maxStderrLineBytes     = 64 << 10
	maxBenchHelpBytes      = 256 << 10
	affinityPollInterval   = 250 * time.Millisecond
	benchHelpTimeout       = 3 * time.Second
	warmupStrategyNone     = "none"
	warmupStrategyNative   = "native_flag"
	warmupStrategyDiscard  = "discard_initial_samples"
	warmupStrategyPreRun   = "pre_run_loop"
	cpuMoeOverridePattern  = `\.ffn_.*_exps\.=CPU`
)

type offlineEffective struct {
	promptTokens      []uint32
	genTokens         []uint32
	depthTokens       []uint32
	ubatches          []uint32
	batches           []uint32
	threads           []uint32
	cpuMoeLayers      []uint32
	gpuLayers         []uint32
	moeCacheMib       []uint32
	moeCacheFit       bool
	moeCacheCPUShare  string
	repetitions       uint32
	flashAttn         bool
	flashAttnMode     string
	cacheTypeK        string
	cacheTypeV        string
	loadMode          string
	loadModes         []string
	kvOffload         string
	opOffload         string
	repack            string
	kvOffloadOff      bool
	opOffloadOff      bool
	repackOff         bool
	cpuMoe            bool
	overrideTensors   []string
	noHost            bool
	device            string
	forceHostOnly     bool
	splitMode         string
	tensorSplit       string
	mainGPU           string
	numa              string
	warmupRepetitions uint32
	warmupDurationMs  uint32
	env               map[string]string
	extraArgs         []string
}

type offlineLoadGroup struct {
	label          string
	loadMode       string
	loadParams     map[string]string
	effective      offlineEffective
	args           []string
	expectedPoints uint32
}

type offlinePrepared struct {
	spec           *v1.OfflineSweepSpec
	effective      offlineEffective
	slot           *v1.Slot
	liveInst       *v1.Instance
	stored         *v1.StoredModel
	weightsPath    string
	runtimeID      string
	install        *v1.Install
	benchBinary    string
	caps           *runtimes.BenchCapabilities
	outputFmt      string
	args           []string
	groups         []offlineLoadGroup
	totalPoints    uint32
	varyingKeys    []string
	devices        []*v1.Device
	explicitDev    bool
	envOverrides   map[string]string
	gpusBusy       bool
	gpuBusyDetails []string
	affinity       *v1.Affinity
	affPlan        *affinity.Plan
	extraArgs      []string
	label          string
	warmupStrategy string
}

func (m *Manager) prepareOffline(ctx context.Context, spec *v1.OfflineSweepSpec, run *v1.BenchmarkRun) (*offlinePrepared, error) {
	return m.prepareOfflineWithOptions(ctx, spec, run, false)
}

func (m *Manager) prepareOfflineWithOptions(ctx context.Context, spec *v1.OfflineSweepSpec, run *v1.BenchmarkRun, previewOnly bool) (*offlinePrepared, error) {
	if spec.GetRepetitions() > 100 {
		return nil, fmt.Errorf("%w: repetitions %d exceeds 100", ErrBenchmark, spec.GetRepetitions())
	}
	if spec.GetWarmupRepetitions() > 20 {
		return nil, fmt.Errorf("%w: warmup_repetitions %d exceeds 20", ErrBenchmark, spec.GetWarmupRepetitions())
	}
	if spec.GetWarmupDurationMs() > 600000 {
		return nil, fmt.Errorf("%w: warmup_duration_ms %d exceeds 600000", ErrBenchmark, spec.GetWarmupDurationMs())
	}
	if spec.GetBorrowSlot() && strings.TrimSpace(spec.GetSlotId()) == "" {
		return nil, fmt.Errorf("%w: borrow_slot requires slot_id", ErrBenchmark)
	}
	if err := affinity.Validate(spec.GetAffinity()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
	}
	for _, field := range []struct{ name, val string }{
		{"flash_attn_mode", spec.GetFlashAttnMode()},
		{"kv_offload", spec.GetKvOffload()},
		{"op_offload", spec.GetOpOffload()},
		{"repack", spec.GetRepack()},
	} {
		v := strings.ToLower(strings.TrimSpace(field.val))
		if v != "" && v != "on" && v != "off" {
			return nil, fmt.Errorf("%w: %s %q must be empty, on, or off", ErrBenchmark, field.name, field.val)
		}
	}
	if lm := strings.TrimSpace(spec.GetLoadMode()); lm != "" {
		if _, err := normalizeBenchLoadMode(lm); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
		}
	}
	for _, rawLM := range spec.GetLoadModes() {
		if strings.TrimSpace(rawLM) == "" {
			continue
		}
		if _, err := normalizeBenchLoadMode(rawLM); err != nil {
			return nil, fmt.Errorf("%w: load_modes: %v", ErrBenchmark, err)
		}
	}
	var extraArgs []string
	if raw := strings.TrimSpace(spec.GetExtraArgs()); raw != "" {
		if err := runtimes.CheckArgs(raw); err != nil {
			return nil, fmt.Errorf("%w: extra_args: %v", ErrBenchmark, err)
		}
		var err error
		extraArgs, err = runtimes.RenderArgs(raw, runtimes.ArgScope{})
		if err != nil {
			return nil, fmt.Errorf("%w: extra_args: %v", ErrBenchmark, err)
		}
	}

	var slot *v1.Slot
	var liveInst *v1.Instance
	if id := strings.TrimSpace(spec.GetSlotId()); id != "" {
		if m.Slots == nil {
			return nil, fmt.Errorf("%w: slot_id %q requested, but slots manager is unavailable", ErrBenchmark, id)
		}
		var err error
		slot, liveInst, err = m.Slots.Get(id)
		if err != nil {
			return nil, err
		}
		spec.SlotId = slot.GetId()
	}

	sourceID := strings.TrimSpace(spec.GetSourceId())
	repo := strings.TrimSpace(spec.GetRepo())
	group := strings.TrimSpace(spec.GetGroup())
	if repo == "" && slot != nil {
		if req := slot.GetRequest(); req != nil && req.GetRepo() != "" {
			sourceID = cmp.Or(sourceID, req.GetSourceId())
			repo = req.GetRepo()
			group = cmp.Or(group, req.GetGroup())
		} else if liveInst != nil && liveInst.GetRepo() != "" {
			sourceID = cmp.Or(sourceID, liveInst.GetSourceId())
			repo = liveInst.GetRepo()
			group = cmp.Or(group, liveInst.GetGroup())
		}
	}
	if repo == "" {
		return nil, fmt.Errorf("%w: offline sweep requires repo (or a slot_id holding a model)", ErrBenchmark)
	}
	if m.Store == nil {
		return nil, fmt.Errorf("%w: model store is unavailable", ErrBenchmark)
	}
	stored, err := resolveStoredModel(m.Store, sourceID, repo, group)
	if err != nil {
		return nil, err
	}
	weightsPath, err := resolveWeightsPath(stored)
	if err != nil {
		return nil, err
	}

	runtimeID := cmp.Or(strings.TrimSpace(spec.GetRuntimeId()), slot.GetRuntimeId(), defaultOfflineRuntime)
	installID := strings.TrimSpace(spec.GetInstallId())
	if installID == "" && slot != nil && (slot.GetRuntimeId() == "" || slot.GetRuntimeId() == runtimeID) {
		installID = slot.GetInstallId()
	}
	if m.Installs == nil {
		return nil, fmt.Errorf("%w: installs manager is unavailable", ErrBenchmark)
	}
	var install *v1.Install
	if installID != "" {
		install, err = m.Installs.Get(ctx, installID)
	} else {
		install, err = m.Installs.Default(ctx, runtimeID)
	}
	if err != nil {
		return nil, err
	}
	if explicitRT := strings.TrimSpace(spec.GetRuntimeId()); explicitRT != "" && install.GetRuntimeId() != explicitRT {
		return nil, fmt.Errorf("%w: install %s belongs to runtime %s, not %s", ErrBenchmark, install.GetId(), install.GetRuntimeId(), explicitRT)
	}
	runtimeID = install.GetRuntimeId()

	benchBinary, err := locateBenchBinary(install)
	if err != nil {
		return nil, err
	}

	var profile *v1.HostProfile
	if m.Host != nil {
		profile, err = m.Host.Profile(ctx, false)
		if err != nil {
			return nil, fmt.Errorf("probe host profile: %w", err)
		}
	}

	var rawDevIDs []string
	explicitDev := false
	forceHostPlacement := shouldInheritSlot(spec, slot) && slot != nil && slot.GetPlacement() == v1.Placement_PLACEMENT_HOST && len(spec.GetDeviceIds()) == 0
	switch {
	case len(spec.GetDeviceIds()) > 0:
		rawDevIDs = spec.GetDeviceIds()
		explicitDev = true
	case forceHostPlacement:
		explicitDev = true
	case slot != nil && len(slot.GetDeviceIds()) > 0:
		rawDevIDs = localDeviceIDs(slot.GetDeviceIds())
		explicitDev = true
	}

	var targetDevices []*v1.Device
	if profile != nil && !forceHostPlacement {
		if explicitDev {
			for _, id := range rawDevIDs {
				d := host.Device(profile, id)
				if d == nil {
					return nil, fmt.Errorf("%w: device %q was not found on host", ErrBenchmark, id)
				}
				targetDevices = append(targetDevices, d)
			}
		} else {
			targetDevices = selectProfileDevices(profile, nil)
		}
	}

	var aff *v1.Affinity
	if affinity.Enabled(spec.GetAffinity()) {
		aff = affinity.Normalize(spec.GetAffinity())
	} else if slot != nil && affinity.Enabled(slot.GetAffinity()) {
		aff = affinity.Normalize(slot.GetAffinity())
	}

	var affPlan *affinity.Plan
	if aff != nil {
		var topo *v1.NumaTopology
		if profile != nil {
			topo = profile.GetNuma()
		}
		affPlan, err = affinity.Resolve(aff, topo, targetDevices)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
		}
	}

	caps, err := m.loadBenchCapabilities(ctx, install, benchBinary)
	if err != nil {
		return nil, err
	}
	effective, parity := resolveOfflineEffectiveWithParity(spec, slot, liveInst, affPlan, extraArgs, caps, weightsPath, stored, install, targetDevices)
	effective.warmupRepetitions = spec.GetWarmupRepetitions()
	effective.warmupDurationMs = spec.GetWarmupDurationMs()

	if effective.forceHostOnly {
		targetDevices = nil
		explicitDev = true
	}

	// Check GPU occupancy: preview mode reports busy GPUs as warnings rather than failing,
	// while live runs fail fast before persisting when not borrowing a slot or allowing busy GPUs.
	var gpuBusyDetails []string
	var gpusBusy bool
	if previewOnly {
		if details, gerr := m.inspectGPUOccupancy(ctx, targetDevices); gerr == nil && len(details) > 0 {
			gpusBusy = true
			gpuBusyDetails = details
		}
	} else if !spec.GetAllowBusy() && !(spec.GetBorrowSlot() && slot != nil) {
		if err := m.checkGPUOccupancy(ctx, targetDevices); err != nil {
			return nil, err
		}
	}

	outputFmt := "json"
	if caps != nil && caps.SupportsJSONL {
		outputFmt = "jsonl"
	}
	warmupStrategy := selectWarmupStrategy(effective.warmupRepetitions, effective.warmupDurationMs, caps)

	groups, err := expandOfflineSweep(weightsPath, effective, caps, outputFmt)
	if err != nil {
		return nil, err
	}
	var totalPoints uint32
	for _, g := range groups {
		totalPoints += g.expectedPoints
	}
	benchArgs := groups[0].args
	if len(groups) > 1 {
		// Validate combined argument shape for provenance display while retaining per-group execution args.
		if combined, cerr := buildLlamaBenchArgsWithOptions(weightsPath, effective, caps, outputFmt, nil, 0); cerr == nil {
			benchArgs = combined
		}
	}

	envOverrides := offlineEnvOverrides(effective.env, targetDevices, explicitDev, effective.forceHostOnly)
	effectiveLoadModeSummary := strings.Join(effective.loadModes, ",")
	if effectiveLoadModeSummary == "" {
		effectiveLoadModeSummary = cmp.Or(effective.loadMode, "auto")
	}

	run.SlotId = slot.GetId()
	run.SourceId = stored.GetSourceId()
	run.Repo = stored.GetRepo()
	run.Group = stored.GetGroup()
	run.RuntimeId = runtimeID
	run.InstallId = install.GetId()
	run.BuildCommit = buildCommitOf(install)
	run.Affinity = aff
	run.Params = offlineParamMap(spec, effective, weightsPath, benchBinary, targetDevices)
	run.Parity = parity
	run.EffectiveWarmupStrategy = warmupStrategy
	run.Provenance = m.buildProvenance(ctx, provenanceInput{
		executablePath:    benchBinary,
		install:           install,
		stored:            stored,
		weightsPath:       weightsPath,
		effectiveLoadMode: effectiveLoadModeSummary,
		command:           append([]string{benchBinary}, benchArgs...),
		envOverrides:      envOverrides,
		profile:           profile,
		devices:           targetDevices,
		slot:              slot,
		caps:              caps,
	})
	repCount := effective.repetitions
	if repCount == 0 {
		repCount = defaultBenchReps
	}
	run.Progress = &v1.BenchmarkProgress{
		TotalPoints:      totalPoints,
		TotalRepetitions: repCount,
	}

	label := path.Base(stored.GetRepo())
	if stored.GetGroup() != "" {
		label += ":" + stored.GetGroup()
	}

	return &offlinePrepared{
		spec:           spec,
		effective:      effective,
		slot:           slot,
		liveInst:       liveInst,
		stored:         stored,
		weightsPath:    weightsPath,
		runtimeID:      runtimeID,
		install:        install,
		benchBinary:    benchBinary,
		caps:           caps,
		outputFmt:      outputFmt,
		args:           benchArgs,
		groups:         groups,
		totalPoints:    totalPoints,
		varyingKeys:    sweepVaryingKeys(effective),
		devices:        targetDevices,
		explicitDev:    explicitDev,
		envOverrides:   envOverrides,
		gpusBusy:       gpusBusy,
		gpuBusyDetails: gpuBusyDetails,
		affinity:       aff,
		affPlan:        affPlan,
		extraArgs:      extraArgs,
		label:          label,
		warmupStrategy: warmupStrategy,
	}, nil
}

func (m *Manager) runOffline(ctx context.Context, h *tasks.Handle, run *v1.BenchmarkRun, prep *offlinePrepared) error {
	// If borrowing a live slot, stop it cleanly and guarantee relaunch via a fresh context on exit.
	if prep.spec.GetBorrowSlot() && prep.slot != nil && m.Slots != nil {
		curSlot, curInst, err := m.Slots.Get(prep.slot.GetId())
		if err != nil {
			return fmt.Errorf("read slot %s for borrow_slot: %w", prep.slot.GetName(), err)
		}
		if slotIsLive(curSlot, curInst) {
			h.Message("stopping borrowed slot " + curSlot.GetName())
			h.Logf("borrow_slot: stopping live slot %s before running llama-bench", curSlot.GetName())
			if _, err := m.Slots.Stop(ctx, curSlot.GetId()); err != nil {
				return fmt.Errorf("stop borrowed slot %s: %w", curSlot.GetName(), err)
			}
			defer func() {
				h.Logf("borrow_slot: relaunching slot %s", curSlot.GetName())
				rctx, cancel := context.WithTimeout(context.Background(), borrowRelaunchTimeout)
				defer cancel()
				if _, _, rtask, rerr := m.Slots.Relaunch(rctx, curSlot.GetId()); rerr != nil {
					h.Logf("warning: failed to relaunch borrowed slot %s: %v", curSlot.GetName(), rerr)
					m.log().Warn("failed to relaunch borrowed slot", "slot", curSlot.GetName(), "err", rerr)
				} else if rtask != nil {
					h.Logf("borrow_slot: relaunched slot %s (task %s)", curSlot.GetName(), rtask.GetId())
				}
			}()
			if m.Host != nil {
				_, _ = m.Host.Profile(ctx, true)
			}
		}
	}

	if !prep.spec.GetAllowBusy() {
		if err := m.checkGPUOccupancy(ctx, prep.devices); err != nil {
			return err
		}
	}

	envOverrides := offlineEnvOverrides(prep.effective.env, prep.devices, prep.explicitDev, prep.effective.forceHostOnly)
	env := applyEnvOverrides(proc.Environ(), envOverrides)
	env = proc.WithLibraryDir(env, prep.install.GetDir())
	env = proc.WithLibraryDir(env, filepath.Dir(prep.benchBinary))
	workDir := cmp.Or(prep.install.GetDir(), filepath.Dir(prep.benchBinary))

	computePhase := offlineComputePhase(prep.effective)
	totalVRAM := targetVRAMBytes(prep.devices)
	hw := newHardwareSession(run.GetHardwareOptions(), m.NvidiaSMIBin, m.PerfBin, prep.devices)
	hwStopped := false
	stopHW := func() {
		if hw == nil || hwStopped {
			return
		}
		hwStopped = true
		run.Hardware = hw.stop()
		samples := hw.telemetrySamples()
		run.ReliabilityWarnings = mergeReliabilityWarnings(run.ReliabilityWarnings, evaluateThermalDrift(samples))
		m.saveTelemetry(run.GetId(), samples)
	}
	if hw != nil {
		hw.setHost(m.Host)
		if prep.affPlan != nil {
			hw.setTargetCPUs(prep.affPlan.TargetCPUs)
		}
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, "")
		hw.setAutoExitLoading(computePhase)
		hw.startGPU(ctx)
		defer stopHW()
	}

	outputFmt := "json"
	if prep.caps != nil && prep.caps.SupportsJSONL {
		outputFmt = "jsonl"
	}

	strategy := prep.warmupStrategy
	run.EffectiveWarmupStrategy = strategy
	warmupReps := prep.effective.warmupRepetitions
	warmupDurMs := prep.effective.warmupDurationMs

	// Execute duration-based pre-run warmup loop before measured points.
	if strategy == warmupStrategyPreRun && warmupDurMs > 0 {
		h.Message("running offline warmup")
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, "warmup")
		durExecuted, err := m.runOfflineDurationWarmup(ctx, h, run, prep, workDir, env, warmupDurMs)
		if err != nil {
			return err
		}
		run.WarmupDurationMsExecuted = durExecuted
		h.Logf("offline warmup completed in %d ms (strategy=%s)", durExecuted, strategy)
	}

	sweepStarted := time.Now()
	repCount := prep.effective.repetitions
	if repCount == 0 {
		repCount = defaultBenchReps
	}
	totalPoints := prep.totalPoints
	if totalPoints == 0 {
		totalPoints = 1
	}
	var completedPoints uint32
	nameCounts := map[string]int{}
	var bestAffReport *v1.AffinityReport
	var mmapWarnings []string
	defer func() {
		if bestAffReport != nil {
			attachRunAffinity(run, bestAffReport, mmapWarnings)
		}
		for _, mw := range mmapWarnings {
			if !slices.Contains(run.Warnings, mw) {
				run.Warnings = append(run.Warnings, mw)
			}
		}
	}()

	updateProgress := func(pointLabel string, curParams map[string]string) {
		elapsed := uint64(max(0, time.Since(sweepStarted).Milliseconds()))
		var estRem uint64
		if completedPoints > 0 && totalPoints > completedPoints {
			estRem = elapsed * uint64(totalPoints-completedPoints) / uint64(completedPoints)
		}
		curRep := repCount
		if completedPoints == 0 {
			curRep = 0
		}
		run.Progress = &v1.BenchmarkProgress{
			CompletedPoints:      completedPoints,
			TotalPoints:          totalPoints,
			CurrentRepetition:    curRep,
			TotalRepetitions:     repCount,
			CurrentPoint:         pointLabel,
			CurrentParams:        maps.Clone(curParams),
			ElapsedMs:            elapsed,
			EstimatedRemainingMs: estRem,
		}
		h.Progress(uint64(completedPoints), uint64(totalPoints), cmp.Or(pointLabel, "running llama-bench"))
	}

	updateProgress(prep.groups[0].label, prep.groups[0].loadParams)

	for groupIdx, group := range prep.groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		h.Message(fmt.Sprintf("running llama-bench (%s)", group.label))

		measuredReps := group.effective.repetitions
		if measuredReps == 0 {
			measuredReps = defaultBenchReps
		}

		// When pre_run_loop was chosen for count-based warmup (after fallback from discard_initial_samples),
		// run an unmeasured warmup invocation for this group first.
		if strategy == warmupStrategyPreRun && warmupDurMs == 0 && warmupReps > 0 {
			hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, group.label)
			if err := m.runOfflineCountWarmup(ctx, h, run, prep, group, workDir, env, warmupReps); err != nil {
				return err
			}
			run.WarmupRepetitionsExcluded = warmupReps
		}

		execGroup := func(useStrategy string) (groupRunResult, error) {
			var extraWarmup []string
			var repOverride uint32
			var discardCount uint32
			switch useStrategy {
			case warmupStrategyNative:
				extraWarmup = []string{prep.caps.WarmupFlag, strconv.FormatUint(uint64(warmupReps), 10)}
				run.WarmupRepetitionsExcluded = warmupReps
			case warmupStrategyDiscard:
				repOverride = measuredReps + warmupReps
				discardCount = warmupReps
				run.WarmupRepetitionsExcluded = warmupReps
			}
			cmdArgs, err := buildLlamaBenchArgsWithOptions(prep.weightsPath, group.effective, prep.caps, outputFmt, extraWarmup, repOverride)
			if err != nil {
				return groupRunResult{}, err
			}
			return m.executeOfflineGroup(ctx, h, run, prep, group, cmdArgs, workDir, env, hw, computePhase, totalVRAM,
				measuredReps, discardCount, nameCounts, &completedPoints, &totalPoints, updateProgress)
		}

		trialsSnap := len(run.Trials)
		nameCountsSnap := maps.Clone(nameCounts)
		completedSnap := completedPoints
		totalSnap := totalPoints

		res, err := execGroup(strategy)
		if res.mmapWarn != "" && !slices.Contains(mmapWarnings, res.mmapWarn) {
			mmapWarnings = append(mmapWarnings, res.mmapWarn)
		}
		if res.affReport != nil {
			bestAffReport = pickDominantAffinityReport(bestAffReport, res.affReport)
		}
		if err != nil {
			return err
		}

		// Automatic fallback: if discard_initial_samples was attempted but the binary omitted
		// or returned insufficient samples_ts/samples_ns, roll back partial group trials and re-run cleanly.
		if strategy == warmupStrategyDiscard && res.missingSamplesForDiscard {
			h.Logf("llama-bench omitted sufficient samples_ts/samples_ns; switching warmup strategy from %s to %s", warmupStrategyDiscard, warmupStrategyPreRun)
			run.Trials = run.Trials[:trialsSnap]
			run.Summary = summarizeTrials(run.Trials)
			clear(nameCounts)
			maps.Copy(nameCounts, nameCountsSnap)
			completedPoints = completedSnap
			totalPoints = totalSnap

			strategy = warmupStrategyPreRun
			run.EffectiveWarmupStrategy = warmupStrategyPreRun
			run.WarmupRepetitionsExcluded = warmupReps
			res2, err2 := execGroup(warmupStrategyNone)
			if res2.mmapWarn != "" && !slices.Contains(mmapWarnings, res2.mmapWarn) {
				mmapWarnings = append(mmapWarnings, res2.mmapWarn)
			}
			if res2.affReport != nil {
				bestAffReport = pickDominantAffinityReport(bestAffReport, res2.affReport)
			}
			if err2 != nil {
				return err2
			}
		}

		// Persist intermediate state after each load group.
		if groupIdx+1 < len(prep.groups) {
			run.Summary = summarizeTrials(run.Trials)
			_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
		}
	}

	stopHW()

	run.Summary = summarizeTrials(run.Trials)
	if run.Provenance != nil && len(run.Trials) > 0 {
		if lm := run.Trials[0].GetPointParams()["load_mode"]; lm != "" && len(prep.effective.loadModes) <= 1 {
			run.Provenance.EffectiveLoadMode = lm
		}
	}

	// NEB-22: Warn when offline sweep does not reproduce production slot context or memory footprint.
	var peakBenchVRAM uint64
	if run.GetHardware() != nil {
		peakBenchVRAM = run.GetHardware().GetGpuVramPeakBytes()
	}
	for _, tr := range run.Trials {
		if pv := tr.GetHardware().GetGpuVramPeakBytes(); pv > peakBenchVRAM {
			peakBenchVRAM = pv
		}
	}
	for _, warn := range buildProductionMismatchWarnings(prep.slot, prep.liveInst, prep.stored, run.Trials, peakBenchVRAM) {
		if !slices.Contains(run.Warnings, warn) {
			run.Warnings = append(run.Warnings, warn)
		}
	}

	if completedPoints < totalPoints {
		totalPoints = completedPoints
	}
	run.Progress = &v1.BenchmarkProgress{
		CompletedPoints:      completedPoints,
		TotalPoints:          max(totalPoints, completedPoints),
		CurrentRepetition:    repCount,
		TotalRepetitions:     repCount,
		CurrentPoint:         "completed",
		ElapsedMs:            uint64(max(0, time.Since(sweepStarted).Milliseconds())),
		EstimatedRemainingMs: 0,
	}

	h.Progress(uint64(max(completedPoints, 1)), uint64(max(completedPoints, 1)), "completed")
	h.Logf("offline sweep finished: %d/%d trials succeeded, decode=%.2f t/s, prompt=%.2f t/s",
		run.Summary.GetTrialsSucceeded(), run.Summary.GetTrialsTotal(),
		run.Summary.GetDecodeTokensPerSecond(), run.Summary.GetPromptTokensPerSecond())
	return nil
}

type groupRunResult struct {
	affReport                *v1.AffinityReport
	mmapWarn                 string
	missingSamplesForDiscard bool
}

func (m *Manager) executeOfflineGroup(
	ctx context.Context,
	h *tasks.Handle,
	run *v1.BenchmarkRun,
	prep *offlinePrepared,
	group offlineLoadGroup,
	args []string,
	workDir string,
	env []string,
	hw *hardwareSession,
	computePhase v1.BenchmarkPhase,
	totalVRAM uint64,
	repCount uint32,
	discardWarmup uint32,
	nameCounts map[string]int,
	completedPoints *uint32,
	totalPoints *uint32,
	updateProgress func(pointLabel string, curParams map[string]string),
) (groupRunResult, error) {
	h.Logf("launching %s %s", prep.benchBinary, strings.Join(redact.Args(args), " "))
	mmapWarn := offlineMmapWarning(prep.affPlan, group.loadMode, args)
	if mmapWarn != "" {
		h.Logf("warning: %s", mmapWarn)
	}

	if hw != nil {
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, group.label)
		hw.setAutoExitLoading(computePhase)
	}

	cmd := exec.CommandContext(ctx, prep.benchBinary, args...)
	cmd.Dir = workDir
	cmd.Env = env

	stderrLog := &stderrCapture{
		limit: maxStderrKeepBytes,
		onLine: func(line string) {
			h.Logf("llama-bench: %s", line)
			observeOfflineStderrPhase(hw, line, computePhase)
		},
	}

	groupStart := time.Now()
	pointStart := groupStart
	var residency *residencyTracker
	var applied affinity.Applied
	var streamedCount int
	var missingSamplesForDiscard bool
	var streamMu sync.Mutex
	started := make(chan struct{})

	stdoutStream := &jsonlStreamCapture{
		diagCap: &boundedCapture{limit: maxStdoutDiagBytes},
		rawMax:  maxStdoutRawBytes,
		onRow: func(row llamaBenchRow) {
			<-started
			streamMu.Lock()
			defer streamMu.Unlock()
			streamedCount++
			if discardWarmup > 0 && !rowHasDiscardableSamples(row, discardWarmup) {
				missingSamplesForDiscard = true
				return
			}
			if hw != nil {
				hw.triggerPoll()
			}
			now := time.Now()
			if now.Before(pointStart) {
				now = pointStart
			}
			if residency != nil {
				residency.sampleAt(now)
			}
			mergeBenchRowProvenance(run.Provenance, row)
			if run.BuildCommit == "" && row.BuildCommit != "" {
				run.BuildCommit = row.BuildCommit
			}
			trial := buildTrialFromBenchRow(row, group.loadMode, prep.varyingKeys, nameCounts, repCount, discardWarmup)
			populateOfflineTrialContext(trial, prep.stored, group.effective.cacheTypeK, group.effective.cacheTypeV)
			trial.StartedAt = timestamppb.New(pointStart)
			trial.FinishedAt = timestamppb.New(now)
			if hw != nil {
				ptHW := hw.snapshotWindow(pointStart, now, "")
				enrichTrialHardware(trial, ptHW, totalVRAM)
			}
			if residency != nil {
				trial.AffinityReport = residency.snapshotWindow(pointStart, now, applied)
			}
			run.Trials = append(run.Trials, trial)
			run.Summary = summarizeTrials(run.Trials)
			*completedPoints++
			if *completedPoints > *totalPoints {
				*totalPoints = *completedPoints
			}
			updateProgress(trial.GetName(), trial.GetPointParams())
			_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
			pointStart = now.Add(time.Nanosecond)
		},
	}

	cmd.Stdout = stdoutStream
	cmd.Stderr = stderrLog

	var tree *proc.Tree
	var startApplied affinity.Applied
	var err error
	tree, startApplied, err = startAffinityCmd(cmd, prep.affPlan)
	if err != nil {
		close(started)
		return groupRunResult{mmapWarn: mmapWarn}, fmt.Errorf("start llama-bench: %w", err)
	}
	defer tree.Close()
	pid := cmd.Process.Pid

	streamMu.Lock()
	applied = startApplied
	residency = startResidencyTracker(prep.affPlan, m.measureAffinity, pid, affinityPollInterval)
	res := residency
	streamMu.Unlock()
	close(started)
	if hw != nil {
		if res != nil {
			hw.setLocalRatioFn(res.latest)
		}
		hw.startPerf(ctx, pid)
	}

	waitErr := cmd.Wait()
	groupEnd := time.Now()
	stderrLog.flush()
	stdoutStream.flush()

	if hw != nil {
		hw.detachPerf()
	}

	var affReport *v1.AffinityReport
	if residency != nil {
		affReport = residency.stopAndEvaluate(applied)
	}
	if hw != nil {
		hw.setLocalRatioFn(nil)
	}

	if waitErr != nil {
		if ctx.Err() != nil {
			return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, ctx.Err()
		}
		var exitCode int32 = -1
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = int32(exitErr.ExitCode())
		}
		run.Diagnostics = buildFailureDiagnostics(exitCode, append([]string{prep.benchBinary}, args...), stdoutStream.diagCap, stderrLog)
		detail := strings.TrimSpace(stderrLog.tail())
		if detail != "" {
			return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, fmt.Errorf("llama-bench failed: %w: %s", waitErr, detail)
		}
		return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, fmt.Errorf("llama-bench failed: %w", waitErr)
	}

	if streamedCount > 0 {
		if missingSamplesForDiscard {
			return groupRunResult{affReport: affReport, mmapWarn: mmapWarn, missingSamplesForDiscard: true}, nil
		}
		return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, nil
	}

	// Non-streamed JSON array output (either -o json binary or stub emitting JSON array).
	rows, err := decodeLlamaBenchRows(stdoutStream.rawBytes())
	if err != nil {
		run.Diagnostics = buildFailureDiagnostics(0, append([]string{prep.benchBinary}, args...), stdoutStream.diagCap, stderrLog)
		return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, fmt.Errorf("parse llama-bench JSON output: %w", err)
	}
	if discardWarmup > 0 {
		allDiscardable := len(rows) > 0
		for _, r := range rows {
			if !rowHasDiscardableSamples(r, discardWarmup) {
				allDiscardable = false
				break
			}
		}
		if !allDiscardable {
			return groupRunResult{affReport: affReport, mmapWarn: mmapWarn, missingSamplesForDiscard: true}, nil
		}
	}

	varying := mergeVaryingKeys(prep.varyingKeys, rows, group.loadMode)
	var groupHW *v1.BenchmarkHardwareSummary
	if hw != nil {
		groupHW = hw.snapshotWindow(groupStart, groupEnd, "")
	}
	for _, row := range rows {
		mergeBenchRowProvenance(run.Provenance, row)
		if run.BuildCommit == "" && row.BuildCommit != "" {
			run.BuildCommit = row.BuildCommit
		}
		trial := buildTrialFromBenchRow(row, group.loadMode, varying, nameCounts, repCount, discardWarmup)
		populateOfflineTrialContext(trial, prep.stored, group.effective.cacheTypeK, group.effective.cacheTypeV)
		trial.StartedAt = timestamppb.New(groupStart)
		trial.FinishedAt = timestamppb.New(groupEnd)
		if groupHW != nil {
			enrichTrialHardware(trial, groupHW, totalVRAM)
		}
		if affReport != nil {
			trial.AffinityReport = affReport
		}
		run.Trials = append(run.Trials, trial)
		*completedPoints++
		if *completedPoints > *totalPoints {
			*totalPoints = *completedPoints
		}
		updateProgress(trial.GetName(), trial.GetPointParams())
	}
	run.Summary = summarizeTrials(run.Trials)
	_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
	return groupRunResult{affReport: affReport, mmapWarn: mmapWarn}, nil
}

func (m *Manager) runOfflineDurationWarmup(
	ctx context.Context,
	h *tasks.Handle,
	run *v1.BenchmarkRun,
	prep *offlinePrepared,
	workDir string,
	env []string,
	durationMs uint32,
) (uint32, error) {
	if len(prep.groups) == 0 {
		return 0, nil
	}
	warmEff := warmupEffectiveForGroup(prep.groups[0].effective)
	outputFmt := "json"
	if prep.caps != nil && prep.caps.SupportsJSONL {
		outputFmt = "jsonl"
	}
	warmArgs, err := buildLlamaBenchArgsWithOptions(prep.weightsPath, warmEff, prep.caps, outputFmt, nil, 1)
	if err != nil {
		return 0, err
	}

	started := time.Now()
	target := time.Duration(durationMs) * time.Millisecond
	iter := 0
	for {
		if err := ctx.Err(); err != nil {
			return uint32(max(0, time.Since(started).Milliseconds())), err
		}
		iter++
		h.Logf("offline warmup pass %d (elapsed %dms / %dms)", iter, time.Since(started).Milliseconds(), durationMs)
		cmd := exec.CommandContext(ctx, prep.benchBinary, warmArgs...)
		cmd.Dir = workDir
		cmd.Env = env
		stdoutCap := &boundedCapture{limit: maxStdoutDiagBytes}
		stderrLog := &stderrCapture{
			limit: maxStderrKeepBytes,
			onLine: func(line string) {
				h.Logf("llama-bench (warmup): %s", line)
			},
		}
		cmd.Stdout = stdoutCap
		cmd.Stderr = stderrLog
		tree, _, err := startAffinityCmd(cmd, prep.affPlan)
		if err != nil {
			return uint32(max(0, time.Since(started).Milliseconds())), fmt.Errorf("start warmup llama-bench: %w", err)
		}
		waitErr := cmd.Wait()
		tree.Close()
		stderrLog.flush()
		if waitErr != nil {
			if ctx.Err() != nil {
				return uint32(max(0, time.Since(started).Milliseconds())), ctx.Err()
			}
			var exitCode int32 = -1
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = int32(exitErr.ExitCode())
			}
			run.Diagnostics = buildFailureDiagnostics(exitCode, append([]string{prep.benchBinary}, warmArgs...), stdoutCap, stderrLog)
			if detail := strings.TrimSpace(stderrLog.tail()); detail != "" {
				return uint32(max(0, time.Since(started).Milliseconds())), fmt.Errorf("warmup llama-bench failed: %w: %s", waitErr, detail)
			}
			return uint32(max(0, time.Since(started).Milliseconds())), fmt.Errorf("warmup llama-bench failed: %w", waitErr)
		}
		if time.Since(started) >= target {
			break
		}
	}
	return uint32(max(0, time.Since(started).Milliseconds())), nil
}

func (m *Manager) runOfflineCountWarmup(
	ctx context.Context,
	h *tasks.Handle,
	run *v1.BenchmarkRun,
	prep *offlinePrepared,
	group offlineLoadGroup,
	workDir string,
	env []string,
	warmupReps uint32,
) error {
	warmEff := warmupEffectiveForGroup(group.effective)
	outputFmt := "json"
	if prep.caps != nil && prep.caps.SupportsJSONL {
		outputFmt = "jsonl"
	}
	warmArgs, err := buildLlamaBenchArgsWithOptions(prep.weightsPath, warmEff, prep.caps, outputFmt, nil, warmupReps)
	if err != nil {
		return err
	}
	h.Logf("offline warmup (%s): running %d unmeasured repetition(s)", group.label, warmupReps)
	cmd := exec.CommandContext(ctx, prep.benchBinary, warmArgs...)
	cmd.Dir = workDir
	cmd.Env = env
	stdoutCap := &boundedCapture{limit: maxStdoutDiagBytes}
	stderrLog := &stderrCapture{
		limit: maxStderrKeepBytes,
		onLine: func(line string) {
			h.Logf("llama-bench (warmup): %s", line)
		},
	}
	cmd.Stdout = stdoutCap
	cmd.Stderr = stderrLog
	tree, _, err := startAffinityCmd(cmd, prep.affPlan)
	if err != nil {
		return fmt.Errorf("start warmup llama-bench: %w", err)
	}
	defer tree.Close()
	waitErr := cmd.Wait()
	stderrLog.flush()
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exitCode int32 = -1
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = int32(exitErr.ExitCode())
		}
		run.Diagnostics = buildFailureDiagnostics(exitCode, append([]string{prep.benchBinary}, warmArgs...), stdoutCap, stderrLog)
		if detail := strings.TrimSpace(stderrLog.tail()); detail != "" {
			return fmt.Errorf("warmup llama-bench failed: %w: %s", waitErr, detail)
		}
		return fmt.Errorf("warmup llama-bench failed: %w", waitErr)
	}
	return nil
}

// startAffinityCmd starts cmd inside an isolated process tree with affinity applied so
// context cancellation terminates the entire process group cleanly.
func startAffinityCmd(cmd *exec.Cmd, plan *affinity.Plan) (*proc.Tree, affinity.Applied, error) {
	cmd.SysProcAttr = proc.Attr()
	var mu sync.Mutex
	var tree *proc.Tree
	cmd.Cancel = func() error {
		mu.Lock()
		defer mu.Unlock()
		if tree != nil {
			tree.Kill()
		}
		return nil
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = proc.WaitDelay
	}
	mu.Lock()
	defer mu.Unlock()
	applied, err := affinity.Start(cmd, plan)
	if err != nil {
		return nil, applied, err
	}
	tree = proc.Adopt(cmd)
	return tree, applied, nil
}

func warmupEffectiveForGroup(eff offlineEffective) offlineEffective {
	out := eff
	if len(out.promptTokens) > 1 {
		out.promptTokens = out.promptTokens[:1]
	}
	if len(out.genTokens) > 1 {
		out.genTokens = out.genTokens[:1]
	}
	if len(out.depthTokens) > 1 {
		out.depthTokens = out.depthTokens[:1]
	}
	if len(out.ubatches) > 1 {
		out.ubatches = out.ubatches[:1]
	}
	if len(out.batches) > 1 {
		out.batches = out.batches[:1]
	}
	if len(out.threads) > 1 {
		out.threads = out.threads[:1]
	}
	return out
}

func selectWarmupStrategy(warmupReps, warmupDurMs uint32, caps *runtimes.BenchCapabilities) string {
	if warmupDurMs > 0 {
		return warmupStrategyPreRun
	}
	if warmupReps == 0 {
		return warmupStrategyNone
	}
	if supportsNativeWarmupReps(caps, warmupReps) {
		return warmupStrategyNative
	}
	return warmupStrategyDiscard
}

func supportsNativeWarmupReps(caps *runtimes.BenchCapabilities, warmupReps uint32) bool {
	if caps == nil || !caps.SupportsWarmup || caps.WarmupFlag == "" || caps.WarmupFlag == "--no-warmup" {
		return false
	}
	spec, ok := caps.Lookup(caps.WarmupFlag)
	if !ok || !spec.TakesValue {
		return false
	}
	if len(spec.Choices) > 0 {
		return slices.Contains(spec.Choices, strconv.FormatUint(uint64(warmupReps), 10))
	}
	return true
}

func pickDominantAffinityReport(cur, next *v1.AffinityReport) *v1.AffinityReport {
	if cur == nil {
		return next
	}
	if next == nil {
		return cur
	}
	if next.GetPeakRssBytes() > cur.GetPeakRssBytes() {
		return next
	}
	return cur
}

func attachRunAffinity(run *v1.BenchmarkRun, report *v1.AffinityReport, mmapWarnings []string) {
	if report == nil {
		return
	}
	for _, w := range mmapWarnings {
		if w != "" && !slices.Contains(report.Warnings, w) {
			report.Warnings = append(report.Warnings, w)
		}
	}
	run.AffinityReport = report
	kept := make([]*v1.Measurement, 0, len(run.Measurements)+len(report.GetMemoryNodes()))
	for _, meas := range run.Measurements {
		if !strings.HasPrefix(meas.GetKey(), "host.numa.node") {
			kept = append(kept, meas)
		}
	}
	for _, nm := range report.GetMemoryNodes() {
		if nm.GetBytes() == 0 {
			continue
		}
		kept = append(kept, &v1.Measurement{
			Key:   fmt.Sprintf("host.numa.node%d", nm.GetNode()),
			Bytes: nm.GetBytes(),
			Line:  fmt.Sprintf("anon %s, file %s", estimate.Human(nm.GetAnonBytes()), estimate.Human(nm.GetFileBytes())),
		})
	}
	run.Measurements = kept
}

func buildFailureDiagnostics(exitCode int32, command []string, stdoutCap *boundedCapture, stderrLog *stderrCapture) *v1.BenchmarkFailureDiagnostics {
	diag := &v1.BenchmarkFailureDiagnostics{
		ExitCode: exitCode,
		Command:  redact.Args(command),
	}
	if stdoutCap != nil {
		diag.Stdout = redact.String(stdoutCap.text())
		diag.StdoutTruncated = stdoutCap.isTruncated()
		diag.StdoutBytes = stdoutCap.bytes()
	}
	if stderrLog != nil {
		diag.Stderr = redact.String(stderrLog.tail())
		diag.StderrTruncated = stderrLog.isTruncated()
		diag.StderrBytes = stderrLog.bytes()
	}
	return diag
}

// expandOfflineSweep partitions load-affecting parameters (load_mode, n_gpu_layers, n_cpu_moe,
// moe_cache_mib, cache_type_k, cache_type_v) into isolated load groups and validates every group's CLI args.
func expandOfflineSweep(weightsPath string, eff offlineEffective, caps *runtimes.BenchCapabilities, outputFmt string) ([]offlineLoadGroup, error) {
	loadModes := eff.loadModes
	if len(loadModes) == 0 {
		loadModes = []string{eff.loadMode}
	}
	gpuLayerSlices := splitUint32Group(eff.gpuLayers)
	cpuMoeSlices := splitUint32Group(eff.cpuMoeLayers)
	moeCacheSlices := splitUint32Group(eff.moeCacheMib)
	cacheKList := splitCSVOrSingle(eff.cacheTypeK)
	cacheVList := splitCSVOrSingle(eff.cacheTypeV)

	var groups []offlineLoadGroup
	for _, lm := range loadModes {
		for _, ngl := range gpuLayerSlices {
			for _, ncmoe := range cpuMoeSlices {
				for _, mcache := range moeCacheSlices {
					for _, ctk := range cacheKList {
						for _, ctv := range cacheVList {
							ge := eff
							ge.loadMode = lm
							ge.loadModes = nil
							if lm != "" {
								ge.loadModes = []string{lm}
							}
							ge.gpuLayers = ngl
							ge.cpuMoeLayers = ncmoe
							ge.moeCacheMib = mcache
							ge.cacheTypeK = ctk
							ge.cacheTypeV = ctv

							args, err := buildLlamaBenchArgsWithOptions(weightsPath, ge, caps, outputFmt, nil, 0)
							if err != nil {
								return nil, err
							}
							lp := map[string]string{}
							var labelParts []string
							if lm != "" {
								lp["load_mode"] = lm
								labelParts = append(labelParts, "load_mode="+lm)
							}
							if len(ngl) == 1 {
								s := strconv.FormatUint(uint64(ngl[0]), 10)
								lp["n_gpu_layers"] = s
								labelParts = append(labelParts, "ngl="+s)
							}
							if len(ncmoe) == 1 {
								s := strconv.FormatUint(uint64(ncmoe[0]), 10)
								lp["n_cpu_moe"] = s
								labelParts = append(labelParts, "ncmoe="+s)
							}
							if len(mcache) == 1 {
								s := strconv.FormatUint(uint64(mcache[0]), 10)
								lp["moe_cache_mib"] = s
								labelParts = append(labelParts, "moe_cache="+s)
							}
							if ctk != "" {
								lp["type_k"] = ctk
								labelParts = append(labelParts, "ctk="+ctk)
							}
							if ctv != "" {
								lp["type_v"] = ctv
								labelParts = append(labelParts, "ctv="+ctv)
							}
							lbl := "default"
							if len(labelParts) > 0 {
								lbl = strings.Join(labelParts, ",")
							}
							groups = append(groups, offlineLoadGroup{
								label:          lbl,
								loadMode:       lm,
								loadParams:     lp,
								effective:      ge,
								args:           args,
								expectedPoints: countGroupPoints(ge),
							})
						}
					}
				}
			}
		}
	}
	return groups, nil
}

func splitUint32Group(vals []uint32) [][]uint32 {
	if len(vals) == 0 {
		return [][]uint32{nil}
	}
	out := make([][]uint32, len(vals))
	for i, v := range vals {
		out[i] = []uint32{v}
	}
	return out
}

func splitCSVOrSingle(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return []string{""}
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" && !slices.Contains(out, part) {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}

func countGroupPoints(eff offlineEffective) uint32 {
	var workloads uint32
	if len(eff.promptTokens) == 0 {
		workloads++ // llama-bench default -p 512
	} else {
		for _, p := range eff.promptTokens {
			if p > 0 {
				workloads++
			}
		}
	}
	if len(eff.genTokens) == 0 {
		workloads++ // llama-bench default -n 128
	} else {
		for _, n := range eff.genTokens {
			if n > 0 {
				workloads++
			}
		}
	}
	if workloads == 0 {
		workloads = 1
	}
	mult := uint32(max(len(eff.depthTokens), 1)) *
		uint32(max(len(eff.ubatches), 1)) *
		uint32(max(len(eff.batches), 1)) *
		uint32(max(len(eff.threads), 1))
	return workloads * mult
}

func sweepVaryingKeys(eff offlineEffective) []string {
	var keys []string
	if len(eff.ubatches) > 1 {
		keys = append(keys, "n_ubatch")
	}
	if len(eff.batches) > 1 {
		keys = append(keys, "n_batch")
	}
	if len(eff.threads) > 1 {
		keys = append(keys, "n_threads")
	}
	if len(eff.gpuLayers) > 1 {
		keys = append(keys, "n_gpu_layers")
	}
	if len(eff.cpuMoeLayers) > 1 {
		keys = append(keys, "n_cpu_moe")
	}
	if len(eff.moeCacheMib) > 1 {
		keys = append(keys, "moe_cache_mib")
	}
	if len(eff.loadModes) > 1 {
		keys = append(keys, "load_mode")
	}
	if len(splitCSVOrSingle(eff.cacheTypeK)) > 1 {
		keys = append(keys, "type_k")
	}
	if len(splitCSVOrSingle(eff.cacheTypeV)) > 1 {
		keys = append(keys, "type_v")
	}
	slices.Sort(keys)
	return keys
}

func (m *Manager) inspectGPUOccupancy(ctx context.Context, devices []*v1.Device) ([]string, error) {
	if m.Host == nil {
		return nil, nil
	}
	targetGPUs := map[string]*v1.Device{}
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			targetGPUs[d.GetId()] = d
		}
	}
	if len(targetGPUs) == 0 {
		return nil, nil
	}
	prof, err := m.Host.Profile(ctx, true)
	if err != nil {
		return nil, fmt.Errorf("refresh host profile for GPU occupancy check: %w", err)
	}
	var busy []string
	for _, pu := range prof.GetProcesses() {
		dev, targeted := targetGPUs[pu.GetDeviceId()]
		if !targeted || pu.GetBytes() <= gpuBusyThresholdBytes {
			continue
		}
		devName := cmp.Or(dev.GetName(), dev.GetId())
		owner := pu.GetInstanceName()
		if owner == "" && pu.GetInstanceId() != "" {
			owner = pu.GetInstanceId()
		}
		if slotName := m.slotNameForInstance(pu.GetInstanceId()); slotName != "" && slotName != owner {
			if owner != "" {
				owner = fmt.Sprintf("slot %s / instance %s", slotName, owner)
			} else {
				owner = "slot " + slotName
			}
		} else if owner != "" {
			owner = "instance " + owner
		} else {
			owner = cmp.Or(pu.GetCommand(), "process")
		}
		busy = append(busy, fmt.Sprintf("%s (%s): %s pid %d using %s",
			devName, dev.GetId(), owner, pu.GetPid(), estimate.Human(pu.GetBytes())))
	}
	return busy, nil
}

func (m *Manager) checkGPUOccupancy(ctx context.Context, devices []*v1.Device) error {
	busy, err := m.inspectGPUOccupancy(ctx, devices)
	if err != nil {
		return err
	}
	if len(busy) > 0 {
		return fmt.Errorf("%w: target GPU memory is occupied (%s); pass borrow_slot with slot_id to stop and relaunch the slot, or allow_busy to run anyway",
			ErrBenchmarkBusy, strings.Join(busy, "; "))
	}
	return nil
}

func (m *Manager) slotNameForInstance(instanceID string) string {
	if instanceID == "" || m.Slots == nil {
		return ""
	}
	for _, s := range m.Slots.List() {
		if s.GetInstanceId() == instanceID {
			return s.GetName()
		}
	}
	return ""
}

func slotIsLive(s *v1.Slot, occ *v1.Instance) bool {
	if s == nil {
		return false
	}
	if occ != nil && !instances.Terminal(occ.GetState()) {
		return true
	}
	switch s.GetState() {
	case v1.SlotState_SLOT_STATE_PREPARING, v1.SlotState_SLOT_STATE_STARTING, v1.SlotState_SLOT_STATE_READY, v1.SlotState_SLOT_STATE_IDLE, v1.SlotState_SLOT_STATE_SWAPPING, v1.SlotState_SLOT_STATE_DRAINING:
		return true
	}
	return s.GetFormationId() != ""
}

func resolveStoredModel(st *store.Store, sourceID, repo, group string) (*v1.StoredModel, error) {
	if sourceID != "" && repo != "" && group != "" {
		return st.ReadManifest(sourceID, repo, group)
	}
	all, err := st.ListManifests()
	if err != nil {
		return nil, err
	}
	var matches []*v1.StoredModel
	for _, m := range all {
		if sourceID != "" && m.GetSourceId() != sourceID {
			continue
		}
		if m.GetRepo() != repo {
			continue
		}
		if group != "" && m.GetGroup() != group {
			continue
		}
		matches = append(matches, m)
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("%w: %s", store.ErrNotStored, store.Key(sourceID, repo, group))
	case 1:
		return matches[0], nil
	default:
		groups := make([]string, 0, len(matches))
		for _, m := range matches {
			groups = append(groups, store.Key(m.GetSourceId(), m.GetRepo(), m.GetGroup()))
		}
		return nil, fmt.Errorf("%w: multiple stored models match %q (%s); specify source_id and group", ErrBenchmark, repo, strings.Join(groups, ", "))
	}
}

func resolveWeightsPath(stored *v1.StoredModel) (string, error) {
	for _, sa := range stored.GetArtifacts() {
		if sa.GetArtifact().GetRole() == v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS && sa.GetPath() != "" {
			if info, err := os.Stat(sa.GetPath()); err == nil && !info.IsDir() {
				return sa.GetPath(), nil
			}
		}
	}
	if p := stored.GetPath(); p != "" {
		if info, err := os.Stat(p); err == nil {
			if !info.IsDir() {
				return p, nil
			}
			entries, err := os.ReadDir(p)
			if err == nil {
				for _, e := range entries {
					if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".gguf") {
						return filepath.Join(p, e.Name()), nil
					}
				}
			}
		}
	}
	return "", fmt.Errorf("%w: stored model %s/%s has no readable weights file", ErrBenchmark, stored.GetRepo(), stored.GetGroup())
}

// locateBenchBinary resolves llama-bench from the install artifact directory first, then facts["bench"].
// Built and prebuilt installs reject facts["bench"] paths pointing outside the install artifact directory.
func locateBenchBinary(in *v1.Install) (string, error) {
	if in == nil {
		return "", fmt.Errorf("%w: no install resolved for offline benchmark", ErrBenchmark)
	}
	names := []string{"llama-bench", "llama-bench.exe"}
	if runtime.GOOS == "windows" {
		names = []string{"llama-bench.exe", "llama-bench"}
	}
	var dirs []string
	addDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if strings.TrimSpace(in.GetPath()) != "" {
		addDir(filepath.Dir(in.GetPath()))
	}
	if strings.TrimSpace(in.GetDir()) != "" {
		addDir(in.GetDir())
		addDir(filepath.Join(in.GetDir(), "bin"))
	}
	managed := in.GetKind() == v1.InstallKind_INSTALL_KIND_BUILT || in.GetKind() == v1.InstallKind_INSTALL_KIND_PREBUILT
	for _, dir := range dirs {
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if managed && !installs.WithinArtifactDir(in, cand) {
				continue
			}
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand, nil
			}
		}
	}
	if fact := strings.TrimSpace(in.GetFacts()[runtimes.FactBench]); fact != "" {
		if managed && !installs.WithinArtifactDir(in, fact) {
			return "", fmt.Errorf("%w: install %s facts[bench] (%s) points outside the install artifact directory (%s); rebuild or reinstall llama.cpp so llama-bench is packaged alongside llama-server",
				ErrBenchmark, in.GetId(), fact, cmp.Or(in.GetDir(), filepath.Dir(in.GetPath())))
		}
		if info, err := os.Stat(fact); err == nil && !info.IsDir() {
			return fact, nil
		}
	}
	return "", fmt.Errorf("%w: llama-bench binary not found for install %s (checked artifact directory %s and facts[bench]); build or install llama.cpp with llama-bench",
		ErrBenchmark, in.GetId(), cmp.Or(in.GetDir(), filepath.Dir(in.GetPath())))
}

func localDeviceIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, dev, hasNode := strings.Cut(id, "/"); hasNode {
			out = append(out, dev)
		} else {
			out = append(out, id)
		}
	}
	return out
}

func selectProfileDevices(prof *v1.HostProfile, ids []string) []*v1.Device {
	if prof == nil {
		return nil
	}
	if len(ids) > 0 {
		var out []*v1.Device
		for _, id := range localDeviceIDs(ids) {
			if d := host.Device(prof, id); d != nil {
				out = append(out, d)
			}
		}
		return out
	}
	var out []*v1.Device
	for _, d := range prof.GetDevices() {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			out = append(out, d)
		}
	}
	return out
}

func resolveOfflineEffective(spec *v1.OfflineSweepSpec, slot *v1.Slot, liveInst *v1.Instance, affPlan *affinity.Plan, extraArgs []string) offlineEffective {
	eff, _ := resolveOfflineEffectiveWithParity(spec, slot, liveInst, affPlan, extraArgs, nil, "", nil, nil, nil)
	return eff
}

func normalizeBenchLoadMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return "auto", nil
	case "none", "no-mmap", "nommap":
		return "none", nil
	case "mmap":
		return "mmap", nil
	case "mlock":
		return "mlock", nil
	case "mmap+mlock":
		return "mmap+mlock", nil
	case "dio", "direct-io":
		return "dio", nil
	default:
		return "", fmt.Errorf("load_mode %q must be auto, none, mmap, mlock, mmap+mlock, or dio", raw)
	}
}

func isExplicitOn(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "on", "1", "true":
		return true
	default:
		return false
	}
}

func parsePositiveUint32(raw string) (uint32, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 || n > int64(^uint32(0)) {
		return 0, false
	}
	return uint32(n), true
}

func parseNonNegativeUint32(raw string) (uint32, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 || n > int64(^uint32(0)) {
		return 0, false
	}
	return uint32(n), true
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, a := range args {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

func (m *Manager) loadBenchCapabilities(ctx context.Context, install *v1.Install, benchBinary string) (*runtimes.BenchCapabilities, error) {
	if raw := strings.TrimSpace(install.GetFacts()[runtimes.FactBenchCaps]); raw != "" {
		factBin := strings.TrimSpace(install.GetFacts()[runtimes.FactBench])
		if factBin == "" || filepath.Clean(factBin) == filepath.Clean(benchBinary) {
			if caps, err := runtimes.DecodeBenchCapabilities(raw); err == nil && caps != nil && len(caps.Flags) > 0 {
				return caps, nil
			}
		}
	}
	return m.probeBenchCapabilities(ctx, install.GetDir(), benchBinary)
}

func (m *Manager) probeBenchCapabilities(ctx context.Context, installDir, benchBinary string) (*runtimes.BenchCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	key := benchBinary
	if info, err := os.Stat(benchBinary); err == nil {
		key = fmt.Sprintf("%s|%d|%d", benchBinary, info.Size(), info.ModTime().UnixNano())
	}
	m.mu.Lock()
	if cached, ok := m.capsCache[key]; ok {
		m.mu.Unlock()
		return cached, nil
	}
	m.mu.Unlock()

	hctx, cancel := context.WithTimeout(ctx, benchHelpTimeout)
	defer cancel()
	cmd := exec.CommandContext(hctx, benchBinary, "--help")
	env := proc.WithLibraryDir(proc.Environ(), installDir)
	cmd.Env = proc.WithLibraryDir(env, filepath.Dir(benchBinary))
	stdout := &cappedBuffer{limit: maxBenchHelpBytes}
	stderr := &cappedBuffer{limit: maxBenchHelpBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := proc.Run(cmd)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := hctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: probe llama-bench --help timed out: %v", ErrBenchmark, err)
	}
	combined := stdout.buf.String()
	if stderr.buf.Len() > 0 {
		if combined != "" {
			combined += "\n"
		}
		combined += stderr.buf.String()
	}
	caps := runtimes.ParseBenchHelp(combined)
	if runErr != nil && len(caps.Flags) == 0 {
		return caps, nil
	}
	if len(caps.Flags) > 0 {
		m.mu.Lock()
		if m.capsCache == nil {
			m.capsCache = map[string]*runtimes.BenchCapabilities{}
		}
		m.capsCache[key] = caps
		m.mu.Unlock()
	}
	return caps, nil
}

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.limit {
		room := b.limit - b.buf.Len()
		if len(p) <= room {
			b.buf.Write(p)
		} else {
			b.buf.Write(p[:room])
		}
	}
	return len(p), nil
}

func buildLlamaBenchArgs(weightsPath string, eff offlineEffective, caps *runtimes.BenchCapabilities) ([]string, error) {
	return buildLlamaBenchArgsWithOptions(weightsPath, eff, caps, "json", nil, 0)
}

func buildLlamaBenchArgsWithOptions(
	weightsPath string,
	eff offlineEffective,
	caps *runtimes.BenchCapabilities,
	outputFmt string,
	extraWarmupArgs []string,
	repOverride uint32,
) ([]string, error) {
	hasCaps := caps != nil && len(caps.Flags) > 0
	if outputFmt == "" {
		outputFmt = "json"
	}
	args := []string{"-m", weightsPath, "-o", outputFmt}
	appendCSV := func(flag string, vals []uint32) {
		if len(vals) == 0 {
			return
		}
		args = append(args, flag, csvUint32(vals))
	}
	appendCSV("-p", eff.promptTokens)
	appendCSV("-n", eff.genTokens)
	appendCSV("-d", eff.depthTokens)
	appendCSV("-ub", eff.ubatches)
	appendCSV("-b", eff.batches)
	appendCSV("-t", eff.threads)
	appendCSV("-ncmoe", eff.cpuMoeLayers)
	appendCSV("-ngl", eff.gpuLayers)
	appendCSV("--moe-cache-mib", eff.moeCacheMib)
	if eff.moeCacheFit && (!hasCaps || caps.Has("--moe-cache-fit")) {
		f := cmp.Or(caps.FlagFor("--moe-cache-fit"), "--moe-cache-fit")
		if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
			args = append(args, f, "1")
		} else {
			args = append(args, f)
		}
	}
	if eff.moeCacheCPUShare != "" && (!hasCaps || caps.Has("--moe-cache-cpu-share")) {
		args = append(args, cmp.Or(caps.FlagFor("--moe-cache-cpu-share"), "--moe-cache-cpu-share"), eff.moeCacheCPUShare)
	}

	reps := eff.repetitions
	if repOverride > 0 {
		reps = repOverride
	}
	if reps > 0 {
		args = append(args, "-r", strconv.FormatUint(uint64(reps), 10))
	}

	faMode := eff.flashAttnMode
	if faMode == "" && eff.flashAttn {
		faMode = "on"
	}
	switch faMode {
	case "on":
		args = append(args, "-fa", "1")
	case "off":
		if !hasCaps || caps.Has("-fa", "--flash-attn") {
			args = append(args, "-fa", "0")
		}
	}

	if eff.cacheTypeK != "" {
		args = append(args, "-ctk", eff.cacheTypeK)
	}
	if eff.cacheTypeV != "" {
		args = append(args, "-ctv", eff.cacheTypeV)
	}

	lm := eff.loadMode
	if lm == "" && len(eff.loadModes) == 1 {
		lm = eff.loadModes[0]
	}
	if lm != "" && lm != "auto" && !hasAnyFlag(eff.extraArgs, "-mmp", "--mmap", "-lm", "--load-mode", "-dio", "--direct-io", "-ml", "--mlock") {
		loadArgs, err := benchLoadModeArgs(lm, caps)
		if err != nil {
			return nil, err
		}
		args = append(args, loadArgs...)
	}

	kvOff := eff.kvOffload == "off" || (eff.kvOffload == "" && eff.kvOffloadOff)
	if kvOff && (!hasCaps || caps.Has("-nkvo", "--no-kv-offload")) {
		args = append(args, cmp.Or(caps.FlagFor("-nkvo", "--no-kv-offload"), "-nkvo"), "1")
	} else if eff.kvOffload == "on" && caps != nil {
		if f := caps.FlagFor("-nkvo", "--no-kv-offload"); f != "" {
			if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
				args = append(args, f, "0")
			}
		}
	}

	opOff := eff.opOffload == "off" || (eff.opOffload == "" && eff.opOffloadOff)
	if opOff {
		if f := caps.FlagFor("--no-op-offload", "-nopo"); f != "" {
			if spec, ok := caps.Lookup(f); !ok || spec.TakesValue {
				args = append(args, f, "1")
			} else {
				args = append(args, f)
			}
		} else if f := caps.FlagFor("--op-offload", "-opo"); f != "" {
			args = append(args, f, "0")
		}
	} else if eff.opOffload == "on" && caps != nil {
		if f := caps.FlagFor("--op-offload", "-opo"); f != "" {
			args = append(args, f, "1")
		} else if f := caps.FlagFor("--no-op-offload", "-nopo"); f != "" {
			if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
				args = append(args, f, "0")
			}
		}
	}

	repOff := eff.repack == "off" || (eff.repack == "" && eff.repackOff)
	if repOff {
		if f := caps.FlagFor("--repack", "-rtr"); f != "" {
			args = append(args, f, "0")
		} else if f := caps.FlagFor("--no-repack"); f != "" {
			if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
				args = append(args, f, "1")
			} else {
				args = append(args, f)
			}
		}
	} else if eff.repack == "on" && caps != nil {
		if f := caps.FlagFor("--repack", "-rtr"); f != "" {
			args = append(args, f, "1")
		}
	}

	if eff.cpuMoe {
		if f := caps.FlagFor("--cpu-moe", "-cmoe"); f != "" {
			if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
				args = append(args, f, "1")
			} else {
				args = append(args, f)
			}
		} else if !hasCaps || caps.Has("-ot", "--override-tensor") {
			args = append(args, cmp.Or(caps.FlagFor("-ot", "--override-tensor"), "-ot"), cpuMoeOverridePattern)
		} else if len(eff.cpuMoeLayers) == 0 && caps.Has("-ncmoe", "--n-cpu-moe") {
			args = append(args, caps.FlagFor("-ncmoe", "--n-cpu-moe"), "999")
		}
	}

	for _, ot := range eff.overrideTensors {
		if ot == "" {
			continue
		}
		if !hasCaps || caps.Has("-ot", "--override-tensor") {
			args = append(args, cmp.Or(caps.FlagFor("-ot", "--override-tensor"), "-ot"), ot)
		}
	}

	if eff.noHost && (!hasCaps || caps.Has("--no-host", "-nh")) {
		f := cmp.Or(caps.FlagFor("--no-host", "-nh"), "--no-host")
		if spec, ok := caps.Lookup(f); ok && spec.TakesValue {
			args = append(args, f, "1")
		} else {
			args = append(args, f)
		}
	}

	if eff.device != "" && (!hasCaps || caps.Has("-dev", "--device")) {
		args = append(args, cmp.Or(caps.FlagFor("-dev", "--device"), "-dev"), eff.device)
	}

	if eff.splitMode != "" && (!hasCaps || caps.Has("-sm", "--split-mode")) {
		args = append(args, cmp.Or(caps.FlagFor("-sm", "--split-mode"), "-sm"), eff.splitMode)
	}
	if eff.tensorSplit != "" && (!hasCaps || caps.Has("-ts", "--tensor-split")) {
		args = append(args, cmp.Or(caps.FlagFor("-ts", "--tensor-split"), "-ts"), eff.tensorSplit)
	}
	if eff.mainGPU != "" && (!hasCaps || caps.Has("-mg", "--main-gpu")) {
		args = append(args, cmp.Or(caps.FlagFor("-mg", "--main-gpu"), "-mg"), eff.mainGPU)
	}
	if eff.numa != "" {
		if f := caps.FlagFor("--numa"); f != "" {
			args = append(args, f, eff.numa)
		}
	}

	args = append(args, extraWarmupArgs...)
	args = append(args, eff.extraArgs...)
	if err := caps.ValidateArgs(args); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
	}
	return args, nil
}

func benchLoadModeArgs(mode string, caps *runtimes.BenchCapabilities) ([]string, error) {
	if lmFlag := caps.FlagFor("--load-mode", "-lm"); lmFlag != "" {
		if !caps.SupportsLoadMode(mode) {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary (supported: %s)",
				ErrBenchmark, mode, strings.Join(caps.LoadModes, ", "))
		}
		return []string{lmFlag, mode}, nil
	}

	hasCaps := caps != nil && len(caps.Flags) > 0
	mmpFlag := caps.FlagFor("-mmp", "--mmap")
	mlFlag := caps.FlagFor("-ml", "--mlock")
	dioFlag := caps.FlagFor("-dio", "--direct-io")

	switch mode {
	case "none":
		if hasCaps && mmpFlag == "" {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary", ErrBenchmark, mode)
		}
		return []string{cmp.Or(mmpFlag, "-mmp"), "0"}, nil
	case "mmap":
		if hasCaps && mmpFlag == "" {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary", ErrBenchmark, mode)
		}
		return []string{cmp.Or(mmpFlag, "-mmp"), "1"}, nil
	case "mlock":
		if hasCaps && mlFlag == "" {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary (requires --load-mode mlock or --mlock)", ErrBenchmark, mode)
		}
		var out []string
		if !hasCaps || mmpFlag != "" {
			out = append(out, cmp.Or(mmpFlag, "-mmp"), "0")
		}
		out = append(out, cmp.Or(mlFlag, "-ml"), "1")
		return out, nil
	case "mmap+mlock":
		if hasCaps && (mmpFlag == "" || mlFlag == "") {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary (requires --load-mode or both --mmap and --mlock)", ErrBenchmark, mode)
		}
		return []string{cmp.Or(mmpFlag, "-mmp"), "1", cmp.Or(mlFlag, "-ml"), "1"}, nil
	case "dio":
		if hasCaps && dioFlag == "" {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama-bench binary (requires --load-mode dio or --direct-io)", ErrBenchmark, mode)
		}
		var out []string
		if mmpFlag != "" {
			out = append(out, mmpFlag, "0")
		}
		out = append(out, cmp.Or(dioFlag, "--direct-io"), "1")
		return out, nil
	default:
		return nil, fmt.Errorf("%w: unsupported load_mode %q", ErrBenchmark, mode)
	}
}

func offlineMmapWarning(plan *affinity.Plan, loadMode string, args []string) string {
	if plan == nil {
		return ""
	}
	mp := plan.MemoryPolicy
	if mp != v1.MemoryPolicy_MEMORY_POLICY_BIND && mp != v1.MemoryPolicy_MEMORY_POLICY_PREFERRED {
		return ""
	}
	if loadMode == "none" || loadMode == "dio" || loadMode == "mlock" {
		return ""
	}
	// Respect explicit --mmap 0 / -mmp 0 / --load-mode none / -lm none in extra_args.
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := ""
		flag := a
		if f, v, eq := strings.Cut(a, "="); eq {
			flag, val = f, v
		} else if i+1 < len(args) {
			val = args[i+1]
		}
		switch flag {
		case "-mmp", "--mmap":
			if val == "0" || strings.EqualFold(val, "false") || strings.EqualFold(val, "off") {
				return ""
			}
		case "-lm", "--load-mode":
			v := strings.ToLower(strings.TrimSpace(val))
			if v == "none" || v == "dio" || v == "mlock" {
				return ""
			}
		case "-dio", "--direct-io":
			if val == "1" || strings.EqualFold(val, "true") || strings.EqualFold(val, "on") {
				return ""
			}
		}
	}
	return fmt.Sprintf("memory_policy is %s while llama-bench uses mmap (file-backed page cache can reside on remote NUMA nodes and cause cold-page variance); set load_mode to none or dio", affinity.FormatMemoryPolicy(mp))
}

func csvUint32(vals []uint32) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = strconv.FormatUint(uint64(v), 10)
	}
	return strings.Join(parts, ",")
}

func offlineEnvOverrides(extra map[string]string, devices []*v1.Device, explicit, forceHostOnly bool) map[string]string {
	overrides := map[string]string{}
	for k, v := range extra {
		overrides[k] = v
	}
	if forceHostOnly {
		overrides["CUDA_VISIBLE_DEVICES"] = ""
		overrides["ROCR_VISIBLE_DEVICES"] = ""
		overrides["GGML_VK_VISIBLE_DEVICES"] = ""
		return overrides
	}
	if len(devices) > 0 {
		nvidia := visibleDevices(devices, "nvidia", false)
		amd := visibleDevices(devices, "amd", true)
		vk := visibleDevices(devices, "", true)
		hasGPU := false
		for _, d := range devices {
			if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
				hasGPU = true
				break
			}
		}
		if explicit && !hasGPU {
			overrides["CUDA_VISIBLE_DEVICES"] = ""
			overrides["ROCR_VISIBLE_DEVICES"] = ""
		} else {
			if nvidia != "" {
				overrides["CUDA_VISIBLE_DEVICES"] = nvidia
			}
			if amd != "" {
				overrides["ROCR_VISIBLE_DEVICES"] = amd
			}
			if vk != "" {
				overrides["GGML_VK_VISIBLE_DEVICES"] = vk
			}
		}
	}
	return overrides
}

func applyEnvOverrides(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if ok {
			if _, replaced := overrides[k]; replaced {
				continue
			}
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func visibleDevices(devices []*v1.Device, vendor string, byIndex bool) string {
	var out []string
	for _, d := range devices {
		if vendor != "" && d.GetVendor() != vendor {
			continue
		}
		if vendor == "" && d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU {
			continue
		}
		if byIndex {
			if idx := d.GetFacts()["index"]; idx != "" {
				out = append(out, idx)
			}
			continue
		}
		if d.GetId() != "" {
			out = append(out, d.GetId())
		}
	}
	return strings.Join(out, ",")
}

func offlineParamMap(spec *v1.OfflineSweepSpec, eff offlineEffective, weightsPath, benchBinary string, devices []*v1.Device) map[string]string {
	params := map[string]string{
		"bench_binary": filepath.Base(benchBinary),
		"weights":      filepath.Base(weightsPath),
	}
	if len(devices) > 0 {
		ids := make([]string, len(devices))
		for i, d := range devices {
			ids[i] = d.GetId()
		}
		params["devices"] = strings.Join(ids, ",")
	}
	setCSV := func(k string, vals []uint32) {
		if len(vals) > 0 {
			params[k] = csvUint32(vals)
		}
	}
	setCSV("prompt_tokens", eff.promptTokens)
	setCSV("gen_tokens", eff.genTokens)
	setCSV("depth_tokens", eff.depthTokens)
	setCSV("n_ubatch", eff.ubatches)
	setCSV("n_batch", eff.batches)
	setCSV("threads", eff.threads)
	setCSV("n_cpu_moe", eff.cpuMoeLayers)
	setCSV("n_gpu_layers", eff.gpuLayers)
	setCSV("moe_cache_mib", eff.moeCacheMib)
	if eff.moeCacheFit {
		params["moe_cache_fit"] = "true"
	}
	if eff.moeCacheCPUShare != "" {
		params["moe_cache_cpu_share"] = eff.moeCacheCPUShare
	}
	if eff.repetitions > 0 {
		params["repetitions"] = strconv.FormatUint(uint64(eff.repetitions), 10)
	}
	if eff.warmupRepetitions > 0 {
		params["warmup_repetitions"] = strconv.FormatUint(uint64(eff.warmupRepetitions), 10)
	}
	if eff.warmupDurationMs > 0 {
		params["warmup_duration_ms"] = strconv.FormatUint(uint64(eff.warmupDurationMs), 10)
	}
	if eff.flashAttnMode == "on" || eff.flashAttn {
		params["flash_attn"] = "1"
	} else if eff.flashAttnMode == "off" {
		params["flash_attn"] = "0"
	}
	if eff.cacheTypeK != "" {
		params["cache_type_k"] = eff.cacheTypeK
	}
	if eff.cacheTypeV != "" {
		params["cache_type_v"] = eff.cacheTypeV
	}
	if len(eff.loadModes) > 0 {
		params["load_mode"] = strings.Join(eff.loadModes, ",")
	} else if eff.loadMode != "" {
		params["load_mode"] = eff.loadMode
	}
	if eff.kvOffload != "" {
		params["kv_offload"] = eff.kvOffload
	} else if eff.kvOffloadOff {
		params["kv_offload"] = "off"
	}
	if eff.opOffload != "" {
		params["op_offload"] = eff.opOffload
	} else if eff.opOffloadOff {
		params["op_offload"] = "off"
	}
	if eff.repack != "" {
		params["repack"] = eff.repack
	} else if eff.repackOff {
		params["repack"] = "off"
	}
	if eff.cpuMoe {
		params["cpu_moe"] = "true"
	}
	if len(eff.overrideTensors) > 0 {
		params["override_tensor"] = strings.Join(eff.overrideTensors, ",")
	}
	if eff.noHost {
		params["no_host"] = "true"
	}
	if eff.device != "" {
		params["device"] = eff.device
	}
	if eff.splitMode != "" {
		params["split_mode"] = eff.splitMode
	}
	if eff.tensorSplit != "" {
		params["tensor_split"] = eff.tensorSplit
	}
	if eff.mainGPU != "" {
		params["main_gpu"] = eff.mainGPU
	}
	if eff.numa != "" {
		params["numa"] = eff.numa
	}
	if extra := strings.TrimSpace(spec.GetExtraArgs()); extra != "" {
		params["extra_args"] = redact.String(extra)
	}
	return params
}

type llamaBenchRow struct {
	BuildCommit  string          `json:"build_commit"`
	BuildNumber  int             `json:"build_number"`
	CPUInfo      string          `json:"cpu_info"`
	GPUInfo      string          `json:"gpu_info"`
	Backends     string          `json:"backends"`
	ModelType    string          `json:"model_type"`
	ModelSize    uint64          `json:"model_size"`
	ModelNParams uint64          `json:"model_n_params"`
	NBatch       *int            `json:"n_batch"`
	NUBatch      *int            `json:"n_ubatch"`
	NThreads     *int            `json:"n_threads"`
	NGPULayers   *int            `json:"n_gpu_layers"`
	NCPUMoE      *int            `json:"n_cpu_moe"`
	MoECacheMiB  *int            `json:"moe_cache_mib"`
	TypeK        string          `json:"type_k"`
	TypeV        string          `json:"type_v"`
	FlashAttn    json.RawMessage `json:"flash_attn"`
	LoadMode     string          `json:"load_mode"`
	UseMmap      json.RawMessage `json:"use_mmap"`
	UseMlock     json.RawMessage `json:"use_mlock"`
	UseDirectIO  json.RawMessage `json:"use_direct_io"`
	NPrompt      int             `json:"n_prompt"`
	NGen         int             `json:"n_gen"`
	NDepth       int             `json:"n_depth"`
	AvgNS        float64         `json:"avg_ns"`
	StddevNS     float64         `json:"stddev_ns"`
	AvgTS        float64         `json:"avg_ts"`
	StddevTS     float64         `json:"stddev_ts"`
	SamplesNS    []int64         `json:"samples_ns"`
	SamplesTS    []float64       `json:"samples_ts"`
}

// isJSONArrayStartLine reports whether trimmed begins a JSON array rather than bracketed prose
// such as "[options]" or "[INFO]".
func isJSONArrayStartLine(trimmed []byte) bool {
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return false
	}
	rest := bytes.TrimSpace(trimmed[1:])
	if len(rest) == 0 {
		return true
	}
	return rest[0] == '{' || rest[0] == ']'
}

// extractLlamaBenchJSONPayload locates a top-level JSON array line without stripping through
// bracketed prose like "--help" option lists or "[INFO]" log prefixes.
func extractLlamaBenchJSONPayload(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if isJSONArrayStartLine(trimmed) {
		return trimmed, true
	}
	offset := 0
	for offset < len(raw) {
		nl := bytes.IndexByte(raw[offset:], '\n')
		var line []byte
		if nl < 0 {
			line = raw[offset:]
		} else {
			line = raw[offset : offset+nl]
		}
		if isJSONArrayStartLine(bytes.TrimSpace(line)) {
			return bytes.TrimSpace(raw[offset:]), true
		}
		if nl < 0 {
			break
		}
		offset += nl + 1
	}
	return nil, false
}

func decodeLlamaBenchRows(raw []byte) ([]llamaBenchRow, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty stdout from llama-bench")
	}
	if payload, ok := extractLlamaBenchJSONPayload(raw); ok {
		var rows []llamaBenchRow
		if err := json.Unmarshal(payload, &rows); err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return nil, errors.New("llama-bench returned zero rows")
		}
		return rows, nil
	}
	// Also accept JSONL (one JSON object per line) when called directly.
	var rows []llamaBenchRow
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		t := bytes.TrimSpace(line)
		if len(t) < 2 || t[0] != '{' || t[len(t)-1] != '}' {
			continue
		}
		var row llamaBenchRow
		if json.Unmarshal(t, &row) == nil && isBenchDataRow(row) {
			rows = append(rows, row)
		}
	}
	if len(rows) > 0 {
		return rows, nil
	}
	return nil, errors.New("llama-bench stdout did not contain valid JSON benchmark rows")
}

func isBenchDataRow(row llamaBenchRow) bool {
	return row.NPrompt > 0 || row.NGen > 0 || row.AvgTS > 0 || row.AvgNS > 0 || len(row.SamplesTS) > 0 || len(row.SamplesNS) > 0
}

// parseLlamaBenchJSON decodes llama-bench -o json (or jsonl) output into trials and optional build_commit.
func parseLlamaBenchJSON(raw []byte) ([]*v1.BenchmarkTrial, string, error) {
	rows, err := decodeLlamaBenchRows(raw)
	if err != nil {
		return nil, "", err
	}
	var buildCommit string
	for _, row := range rows {
		if buildCommit == "" && row.BuildCommit != "" {
			buildCommit = row.BuildCommit
		}
	}
	varying := mergeVaryingKeys(nil, rows, "")
	nameCounts := map[string]int{}
	trials := make([]*v1.BenchmarkTrial, 0, len(rows))
	for _, row := range rows {
		trials = append(trials, buildTrialFromBenchRow(row, "", varying, nameCounts, 1, 0))
	}
	return trials, buildCommit, nil
}

func mergeVaryingKeys(known []string, rows []llamaBenchRow, fallbackLoadMode string) []string {
	distinct := map[string]map[string]bool{}
	for _, row := range rows {
		pm := rowPointParams(row, fallbackLoadMode)
		for k, v := range pm {
			if distinct[k] == nil {
				distinct[k] = map[string]bool{}
			}
			distinct[k][v] = true
		}
	}
	keySet := map[string]bool{}
	for _, k := range known {
		keySet[k] = true
	}
	for k, vals := range distinct {
		if len(vals) > 1 {
			keySet[k] = true
		}
	}
	out := make([]string, 0, len(keySet))
	for k := range keySet {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func buildTrialFromBenchRow(
	row llamaBenchRow,
	fallbackLoadMode string,
	varyingKeys []string,
	nameCounts map[string]int,
	repCount uint32,
	discardWarmup uint32,
) *v1.BenchmarkTrial {
	pm := rowPointParams(row, fallbackLoadMode)
	baseName := llamaBenchBaseName(row)
	name := baseName
	if len(varyingKeys) > 0 {
		var suffix []string
		for _, k := range varyingKeys {
			if v, ok := pm[k]; ok {
				suffix = append(suffix, k+"="+v)
			}
		}
		if len(suffix) > 0 {
			name = baseName + "/" + strings.Join(suffix, ",")
		}
	}
	if nameCounts != nil {
		nameCounts[name]++
		if nameCounts[name] > 1 {
			name = fmt.Sprintf("%s#%d", name, nameCounts[name])
		}
	}

	samplesTS := slices.Clone(row.SamplesTS)
	samplesNS := slices.Clone(row.SamplesNS)

	discarded := false
	if discardWarmup > 0 {
		if len(samplesTS) > int(discardWarmup) {
			samplesTS = samplesTS[discardWarmup:]
			discarded = true
		} else if len(samplesTS) > 0 {
			samplesTS = nil
		}
		if len(samplesNS) > int(discardWarmup) {
			samplesNS = samplesNS[discardWarmup:]
			discarded = true
		} else if len(samplesNS) > 0 {
			samplesNS = nil
		}
	}

	// Derive samples_ts from post-warmup samples_ns when a binary emits samples_ns alone.
	if len(samplesTS) == 0 && len(samplesNS) > 0 {
		toks := row.NGen
		if row.NPrompt > 0 && row.NGen == 0 {
			toks = row.NPrompt
		} else if row.NPrompt > 0 && row.NGen > 0 {
			toks = row.NPrompt + row.NGen
		}
		if toks > 0 {
			samplesTS = make([]float64, 0, len(samplesNS))
			for _, ns := range samplesNS {
				if ns > 0 {
					samplesTS = append(samplesTS, float64(toks)/(float64(ns)/1e9))
				}
			}
		}
	}

	avgTS := row.AvgTS
	stddevTS := row.StddevTS
	avgNS := row.AvgNS

	var stats *v1.BenchmarkSampleStats
	if len(samplesTS) > 0 {
		stats = computeSampleStats(samplesTS)
		if discarded && stats != nil {
			avgTS = stats.GetMean()
			stddevTS = stats.GetStddev()
		}
	} else {
		effectiveReps := repCount
		if effectiveReps == 0 {
			effectiveReps = 1
		}
		stats = statsFromAggregate(avgTS, stddevTS, effectiveReps)
	}
	if discarded {
		if len(samplesNS) > 0 {
			var sumNS float64
			for _, ns := range samplesNS {
				sumNS += float64(ns)
			}
			avgNS = sumNS / float64(len(samplesNS))
		} else {
			avgNS = 0
		}
	}

	trial := &v1.BenchmarkTrial{
		Name:        name,
		DepthTokens: uint32(max(row.NDepth, 0)),
		PointParams: pm,
		SamplesTps:  samplesTS,
		SamplesNs:   samplesNS,
	}
	switch {
	case row.NPrompt > 0 && row.NGen == 0:
		trial.PromptTokens = uint32(row.NPrompt)
		trial.PromptTokensPerSecond = avgTS
		trial.PromptStats = stats
		if len(samplesTS) > 0 {
			trial.PromptSamplesTps = slices.Clone(samplesTS)
		}
		if len(samplesNS) > 0 {
			ttfts := make([]float64, len(samplesNS))
			for i, ns := range samplesNS {
				ttfts[i] = float64(ns) / 1e6
			}
			trial.TtftSamplesMs = ttfts
			trial.TtftStats = computeSampleStats(ttfts)
		}
		if avgNS > 0 {
			trial.TtftMs = avgNS / 1e6
		} else if avgTS > 0 {
			trial.TtftMs = float64(row.NPrompt) / avgTS * 1000.0
		}
	case row.NGen > 0 && row.NPrompt == 0:
		trial.CompletionTokens = uint32(row.NGen)
		trial.DecodeTokensPerSecond = avgTS
		trial.DecodeTpsStddev = stddevTS
		trial.DecodeStats = stats
		if avgTS > 0 {
			trial.MsPerToken = 1000.0 / avgTS
		}
	default:
		trial.PromptTokens = uint32(max(row.NPrompt, 0))
		trial.CompletionTokens = uint32(max(row.NGen, 0))
		trial.DecodeTokensPerSecond = avgTS
		trial.DecodeTpsStddev = stddevTS
		trial.DecodeStats = stats
		if avgTS > 0 {
			trial.MsPerToken = 1000.0 / avgTS
		}
	}
	trial.ReliabilityWarnings = evaluateTrialReliability(trial)
	return trial
}

func llamaBenchBaseName(row llamaBenchRow) string {
	var base string
	switch {
	case row.NPrompt > 0 && row.NGen == 0:
		base = fmt.Sprintf("pp%d", row.NPrompt)
	case row.NGen > 0 && row.NPrompt == 0:
		base = fmt.Sprintf("tg%d", row.NGen)
	default:
		base = fmt.Sprintf("pg%d+%d", row.NPrompt, row.NGen)
	}
	if row.NDepth > 0 {
		base += fmt.Sprintf("@d%d", row.NDepth)
	}
	return base
}

func rowPointParams(row llamaBenchRow, fallbackLoadMode string) map[string]string {
	pm := map[string]string{}
	if row.NBatch != nil {
		pm["n_batch"] = strconv.Itoa(*row.NBatch)
	}
	if row.NUBatch != nil {
		pm["n_ubatch"] = strconv.Itoa(*row.NUBatch)
	}
	if row.NThreads != nil {
		pm["n_threads"] = strconv.Itoa(*row.NThreads)
	}
	if row.NGPULayers != nil {
		pm["n_gpu_layers"] = strconv.Itoa(*row.NGPULayers)
	}
	if row.NCPUMoE != nil {
		pm["n_cpu_moe"] = strconv.Itoa(*row.NCPUMoE)
	}
	if row.MoECacheMiB != nil {
		pm["moe_cache_mib"] = strconv.Itoa(*row.MoECacheMiB)
	}
	if row.TypeK != "" {
		pm["type_k"] = row.TypeK
	}
	if row.TypeV != "" {
		pm["type_v"] = row.TypeV
	}
	if fa := formatFlashAttn(row.FlashAttn); fa != "" {
		pm["flash_attn"] = fa
	}
	pm["load_mode"] = cmp.Or(resolveRowLoadMode(row, fallbackLoadMode), "auto")
	return pm
}

func resolveRowLoadMode(row llamaBenchRow, fallback string) string {
	if lm := strings.ToLower(strings.TrimSpace(row.LoadMode)); lm != "" {
		if norm, err := normalizeBenchLoadMode(lm); err == nil {
			return norm
		}
		return lm
	}
	dio, hasDio := parseJSONBool(row.UseDirectIO)
	mmap, hasMmap := parseJSONBool(row.UseMmap)
	mlock, hasMlock := parseJSONBool(row.UseMlock)
	switch {
	case hasDio && dio:
		return "dio"
	case hasMmap && mmap && hasMlock && mlock:
		return "mmap+mlock"
	case hasMlock && mlock:
		return "mlock"
	case hasMmap && !mmap:
		return "none"
	case hasMmap && mmap:
		return "mmap"
	}
	if fb := strings.TrimSpace(fallback); fb != "" {
		return fb
	}
	return ""
}

func parseJSONBool(raw json.RawMessage) (bool, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return false, false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b, true
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n != 0, true
	}
	s = strings.ToLower(strings.Trim(s, `"`))
	switch s {
	case "true", "1", "on":
		return true, true
	case "false", "0", "off":
		return false, true
	default:
		return false, false
	}
}

func formatFlashAttn(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		if b {
			return "1"
		}
		return "0"
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return strconv.Itoa(n)
	}
	return strings.Trim(s, `"`)
}

// boundedCapture retains up to limit leading bytes while recording total bytes written and truncation.
type boundedCapture struct {
	mu         sync.Mutex
	limit      int
	buf        bytes.Buffer
	totalBytes uint64
	truncated  bool
}

func (b *boundedCapture) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.totalBytes += uint64(len(p))
	if b.limit <= 0 {
		b.buf.Write(p)
		return len(p), nil
	}
	room := b.limit - b.buf.Len()
	if room <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) <= room {
		b.buf.Write(p)
	} else {
		b.buf.Write(p[:room])
		b.truncated = true
	}
	return len(p), nil
}

func (b *boundedCapture) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(bytes.ToValidUTF8(b.buf.Bytes(), nil))
}

func (b *boundedCapture) bytes() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes
}

func (b *boundedCapture) isTruncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

// rowHasDiscardableSamples reports whether row carries strictly more per-rep samples than
// discardWarmup so stripping initial warmup repetitions leaves at least one measured sample.
func rowHasDiscardableSamples(row llamaBenchRow, discardWarmup uint32) bool {
	if discardWarmup == 0 {
		return true
	}
	if len(row.SamplesTS) > int(discardWarmup) {
		return true
	}
	if len(row.SamplesNS) > int(discardWarmup) {
		for _, ns := range row.SamplesNS[discardWarmup:] {
			if ns > 0 {
				return true
			}
		}
	}
	return false
}

// jsonlStreamCapture parses complete llama-bench JSONL rows line-by-line while retaining
// bounded diagnostic stdout and a bounded raw buffer for JSON array fallback.
type jsonlStreamCapture struct {
	mu            sync.Mutex
	diagCap       *boundedCapture
	raw           bytes.Buffer
	rawMax        int
	line          bytes.Buffer
	discardLine   bool
	sawArrayStart bool
	onRow         func(llamaBenchRow)
}

func (c *jsonlStreamCapture) Write(p []byte) (int, error) {
	if c.diagCap != nil {
		_, _ = c.diagCap.Write(p)
	}
	c.mu.Lock()
	if c.rawMax <= 0 || c.raw.Len() < c.rawMax {
		rem := len(p)
		if c.rawMax > 0 && c.raw.Len()+rem > c.rawMax {
			rem = c.rawMax - c.raw.Len()
		}
		if rem > 0 {
			c.raw.Write(p[:rem])
		}
	}
	var rows []llamaBenchRow
	rest := p
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		hasNL := nl >= 0
		chunk := rest
		if hasNL {
			chunk = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = nil
		}
		if !c.discardLine {
			if c.line.Len()+len(chunk) > maxJSONLLineBytes {
				c.line.Reset()
				c.discardLine = true
			} else {
				c.line.Write(chunk)
			}
		}
		if hasNL {
			if !c.discardLine {
				line := bytes.TrimSpace(c.line.Bytes())
				if row, ok := c.tryParseLineLocked(line); ok {
					rows = append(rows, row)
				}
			}
			c.line.Reset()
			c.discardLine = false
		}
	}
	c.mu.Unlock()

	for _, row := range rows {
		if c.onRow != nil {
			c.onRow(row)
		}
	}
	return len(p), nil
}

func (c *jsonlStreamCapture) flush() {
	c.mu.Lock()
	var rows []llamaBenchRow
	if !c.discardLine && c.line.Len() > 0 {
		line := bytes.TrimSpace(c.line.Bytes())
		if row, ok := c.tryParseLineLocked(line); ok {
			rows = append(rows, row)
		}
	}
	c.line.Reset()
	c.discardLine = false
	c.mu.Unlock()

	for _, row := range rows {
		if c.onRow != nil {
			c.onRow(row)
		}
	}
}

func (c *jsonlStreamCapture) tryParseLineLocked(trimmed []byte) (llamaBenchRow, bool) {
	if len(trimmed) == 0 {
		return llamaBenchRow{}, false
	}
	if !c.sawArrayStart && isJSONArrayStartLine(trimmed) {
		c.sawArrayStart = true
		return llamaBenchRow{}, false
	}
	if c.sawArrayStart || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return llamaBenchRow{}, false
	}
	var row llamaBenchRow
	if json.Unmarshal(trimmed, &row) == nil && isBenchDataRow(row) {
		return row, true
	}
	return llamaBenchRow{}, false
}

func (c *jsonlStreamCapture) rawBytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.raw.Bytes())
}

// stderrCapture streams lines to a callback while keeping a bounded tail for failure messages.
type stderrCapture struct {
	mu          sync.Mutex
	line        bytes.Buffer
	discardLine bool
	kept        []byte
	limit       int
	totalBytes  uint64
	truncated   bool
	onLine      func(string)
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	c.totalBytes += uint64(len(p))
	if c.limit > 0 {
		if len(p) >= c.limit {
			if cap(c.kept) < c.limit {
				c.kept = make([]byte, c.limit)
			} else {
				c.kept = c.kept[:c.limit]
			}
			copy(c.kept, p[len(p)-c.limit:])
			c.truncated = true
		} else if len(c.kept)+len(p) > c.limit {
			keep := c.limit - len(p)
			if cap(c.kept) < c.limit {
				buf := make([]byte, c.limit)
				copy(buf, c.kept[len(c.kept)-keep:])
				copy(buf[keep:], p)
				c.kept = buf
			} else {
				copy(c.kept, c.kept[len(c.kept)-keep:])
				c.kept = c.kept[:c.limit]
				copy(c.kept[keep:], p)
			}
			c.truncated = true
		} else {
			c.kept = append(c.kept, p...)
		}
	} else {
		c.kept = append(c.kept, p...)
	}

	var lines []string
	rest := p
	for len(rest) > 0 {
		nl := bytes.IndexByte(rest, '\n')
		hasNL := nl >= 0
		chunk := rest
		if hasNL {
			chunk = rest[:nl]
			rest = rest[nl+1:]
		} else {
			rest = nil
		}
		if !c.discardLine {
			if c.line.Len()+len(chunk) > maxStderrLineBytes {
				c.line.Reset()
				c.discardLine = true
			} else {
				c.line.Write(chunk)
			}
		}
		if hasNL {
			if !c.discardLine {
				text := strings.TrimRight(c.line.String(), "\r")
				if strings.TrimSpace(text) != "" {
					lines = append(lines, text)
				}
			}
			c.line.Reset()
			c.discardLine = false
		}
	}
	cb := c.onLine
	c.mu.Unlock()

	if cb != nil {
		for _, text := range lines {
			cb(text)
		}
	}
	return len(p), nil
}

func (c *stderrCapture) flush() {
	c.mu.Lock()
	var text string
	if !c.discardLine && c.line.Len() > 0 {
		text = strings.TrimRight(c.line.String(), "\r\n")
	}
	c.line.Reset()
	c.discardLine = false
	cb := c.onLine
	c.mu.Unlock()

	if strings.TrimSpace(text) != "" && cb != nil {
		cb(text)
	}
}

func (c *stderrCapture) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(bytes.ToValidUTF8(c.kept, nil))
}

func (c *stderrCapture) bytes() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalBytes
}

func (c *stderrCapture) isTruncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}

// Ensure stderrCapture and jsonlStreamCapture implement io.Writer.
var (
	_ io.Writer = (*stderrCapture)(nil)
	_ io.Writer = (*jsonlStreamCapture)(nil)
	_ io.Writer = (*boundedCapture)(nil)
)

func offlineComputePhase(eff offlineEffective) v1.BenchmarkPhase {
	hasPrompt := false
	for _, n := range eff.promptTokens {
		if n > 0 {
			hasPrompt = true
			break
		}
	}
	hasGen := false
	for _, n := range eff.genTokens {
		if n > 0 {
			hasGen = true
			break
		}
	}
	switch {
	case hasPrompt && !hasGen:
		return v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL
	case hasGen && !hasPrompt:
		return v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE
	default:
		return v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED
	}
}

func observeOfflineStderrPhase(hw *hardwareSession, line string, computePhase v1.BenchmarkPhase) {
	if hw == nil {
		return
	}
	lower := strings.ToLower(strings.TrimSpace(line))
	if lower == "" {
		return
	}
	switch {
	case strings.Contains(lower, "warming up") || strings.Contains(lower, "warmup"):
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, "")
	case hasBenchTestToken(lower, "pp"):
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL, "")
	case hasBenchTestToken(lower, "tg"):
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, "")
	case strings.Contains(lower, "llama_context:") ||
		strings.Contains(lower, "load_tensors: offloaded") ||
		strings.Contains(lower, "graph_reserve") ||
		strings.Contains(lower, "kv self size") ||
		strings.Contains(lower, "llama_kv_cache") ||
		strings.Contains(lower, "running benchmark") ||
		strings.Contains(lower, "| model"):
		hw.transitionFromLoading(computePhase)
	}
}

func hasBenchTestToken(lower, prefix string) bool {
	for _, tok := range strings.FieldsFunc(lower, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '|' || r == ',' || r == ':' || r == '(' || r == ')'
	}) {
		rest, ok := strings.CutPrefix(tok, prefix)
		if !ok || rest == "" {
			continue
		}
		if _, err := strconv.Atoi(rest); err == nil {
			return true
		}
	}
	return false
}
