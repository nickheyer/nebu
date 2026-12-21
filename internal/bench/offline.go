package bench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	"github.com/nickheyer/nebu/internal/instances"
	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/estimate"
	"github.com/nickheyer/nebu/pkg/host"
	"github.com/nickheyer/nebu/pkg/proc"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/store"
)

const (
	defaultOfflineRuntime = "llamacpp"
	gpuBusyThresholdBytes = 512 << 20
	borrowRelaunchTimeout = 2 * time.Minute
	maxStderrKeepBytes    = 64 << 10
	affinityPollInterval  = 250 * time.Millisecond
	benchHelpTimeout      = 3 * time.Second
)

type offlineEffective struct {
	promptTokens []uint32
	genTokens    []uint32
	depthTokens  []uint32
	ubatches     []uint32
	batches      []uint32
	threads      []uint32
	cpuMoeLayers []uint32
	gpuLayers    []uint32
	moeCacheMib  []uint32
	repetitions  uint32
	flashAttn    bool
	cacheTypeK   string
	cacheTypeV   string
	loadMode     string
	kvOffloadOff bool
	opOffloadOff bool
	repackOff    bool
	splitMode    string
	tensorSplit  string
	mainGPU      string
	numa         string
	env          map[string]string
	extraArgs    []string
}

type offlinePrepared struct {
	spec        *v1.OfflineSweepSpec
	effective   offlineEffective
	slot        *v1.Slot
	stored      *v1.StoredModel
	weightsPath string
	runtimeID   string
	install     *v1.Install
	benchBinary string
	devices     []*v1.Device
	explicitDev bool
	affinity    *v1.Affinity
	affPlan     *affinity.Plan
	extraArgs   []string
	label       string
}

func (m *Manager) prepareOffline(ctx context.Context, spec *v1.OfflineSweepSpec, run *v1.BenchmarkRun) (*offlinePrepared, error) {
	if spec.GetRepetitions() > 100 {
		return nil, fmt.Errorf("%w: repetitions %d exceeds 100", ErrBenchmark, spec.GetRepetitions())
	}
	if spec.GetBorrowSlot() && strings.TrimSpace(spec.GetSlotId()) == "" {
		return nil, fmt.Errorf("%w: borrow_slot requires slot_id", ErrBenchmark)
	}
	if err := affinity.Validate(spec.GetAffinity()); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
	}
	if lm := strings.TrimSpace(spec.GetLoadMode()); lm != "" {
		if _, err := normalizeBenchLoadMode(lm); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBenchmark, err)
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
	switch {
	case len(spec.GetDeviceIds()) > 0:
		rawDevIDs = spec.GetDeviceIds()
		explicitDev = true
	case slot != nil && len(slot.GetDeviceIds()) > 0:
		rawDevIDs = localDeviceIDs(slot.GetDeviceIds())
		explicitDev = true
	}

	var targetDevices []*v1.Device
	if profile != nil {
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

	// When not borrowing a slot, fail fast before persisting a run if target GPUs are busy.
	if !spec.GetAllowBusy() && !(spec.GetBorrowSlot() && slot != nil) {
		if err := m.checkGPUOccupancy(ctx, targetDevices); err != nil {
			return nil, err
		}
	}

	effective := resolveOfflineEffective(spec, slot, liveInst, affPlan, extraArgs)

	run.SlotId = slot.GetId()
	run.SourceId = stored.GetSourceId()
	run.Repo = stored.GetRepo()
	run.Group = stored.GetGroup()
	run.RuntimeId = runtimeID
	run.InstallId = install.GetId()
	run.BuildCommit = buildCommitOf(install)
	run.Affinity = aff
	run.Params = offlineParamMap(spec, effective, weightsPath, benchBinary, targetDevices)

	label := path.Base(stored.GetRepo())
	if stored.GetGroup() != "" {
		label += ":" + stored.GetGroup()
	}

	return &offlinePrepared{
		spec:        spec,
		effective:   effective,
		slot:        slot,
		stored:      stored,
		weightsPath: weightsPath,
		runtimeID:   runtimeID,
		install:     install,
		benchBinary: benchBinary,
		devices:     targetDevices,
		explicitDev: explicitDev,
		affinity:    aff,
		affPlan:     affPlan,
		extraArgs:   extraArgs,
		label:       label,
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

	var benchHelp string
	if needsBenchHelp(prep.effective) {
		benchHelp = m.probeBenchHelp(ctx, prep.benchBinary)
	}
	args := buildLlamaBenchArgs(prep.weightsPath, prep.effective, benchHelp)
	env := buildOfflineEnv(proc.Environ(), prep.effective.env, prep.devices, prep.explicitDev)
	workDir := cmp.Or(prep.install.GetDir(), filepath.Dir(prep.benchBinary))

	h.Message("running llama-bench")
	h.Logf("launching %s %s", prep.benchBinary, strings.Join(args, " "))
	mmapWarn := offlineMmapWarning(prep.affPlan, prep.effective.loadMode, args)
	if mmapWarn != "" {
		h.Logf("warning: %s", mmapWarn)
	}

	hw := newHardwareSession(run.GetHardwareOptions(), m.NvidiaSMIBin, m.PerfBin, prep.devices)
	if hw != nil {
		hw.startGPU(ctx)
		defer func() {
			if run.Hardware == nil {
				run.Hardware = hw.stop()
			}
		}()
	}

	cmd := exec.CommandContext(ctx, prep.benchBinary, args...)
	cmd.Dir = workDir
	cmd.Env = env

	var stdout bytes.Buffer
	stderrLog := &stderrCapture{
		limit: maxStderrKeepBytes,
		onLine: func(line string) {
			h.Logf("llama-bench: %s", line)
		},
	}
	cmd.Stdout = &stdout
	cmd.Stderr = stderrLog

	applied, err := affinity.Start(cmd, prep.affPlan)
	if err != nil {
		return fmt.Errorf("start llama-bench: %w", err)
	}
	pid := cmd.Process.Pid

	if hw != nil {
		hw.startPerf(ctx, pid)
	}

	residency := startResidencyTracker(prep.affPlan, m.measureAffinity, pid, affinityPollInterval)

	waitErr := cmd.Wait()
	stderrLog.flush()

	if hw != nil {
		run.Hardware = hw.stop()
	}

	if residency != nil {
		report := residency.stopAndEvaluate(applied)
		if report != nil {
			if mmapWarn != "" && !slices.Contains(report.Warnings, mmapWarn) {
				report.Warnings = append(report.Warnings, mmapWarn)
			}
			run.AffinityReport = report
			for _, nm := range report.GetMemoryNodes() {
				if nm.GetBytes() == 0 {
					continue
				}
				run.Measurements = append(run.Measurements, &v1.Measurement{
					Key:   fmt.Sprintf("host.numa.node%d", nm.GetNode()),
					Bytes: nm.GetBytes(),
					Line:  fmt.Sprintf("anon %s, file %s", estimate.Human(nm.GetAnonBytes()), estimate.Human(nm.GetFileBytes())),
				})
			}
		}
	}

	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		detail := strings.TrimSpace(stderrLog.tail())
		if detail != "" {
			return fmt.Errorf("llama-bench failed: %w: %s", waitErr, detail)
		}
		return fmt.Errorf("llama-bench failed: %w", waitErr)
	}

	trials, buildCommit, err := parseLlamaBenchJSON(stdout.Bytes())
	if err != nil {
		return fmt.Errorf("parse llama-bench JSON output: %w", err)
	}
	if run.BuildCommit == "" && buildCommit != "" {
		run.BuildCommit = buildCommit
	}
	run.Trials = trials
	run.Summary = summarizeTrials(trials)

	h.Progress(1, 1, "completed")
	h.Logf("offline sweep finished: %d/%d trials succeeded, decode=%.2f t/s, prompt=%.2f t/s",
		run.Summary.GetTrialsSucceeded(), run.Summary.GetTrialsTotal(),
		run.Summary.GetDecodeTokensPerSecond(), run.Summary.GetPromptTokensPerSecond())
	return nil
}

func (m *Manager) checkGPUOccupancy(ctx context.Context, devices []*v1.Device) error {
	if m.Host == nil {
		return nil
	}
	targetGPUs := map[string]*v1.Device{}
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			targetGPUs[d.GetId()] = d
		}
	}
	if len(targetGPUs) == 0 {
		return nil
	}
	prof, err := m.Host.Profile(ctx, true)
	if err != nil {
		return fmt.Errorf("refresh host profile for GPU occupancy check: %w", err)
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
	case v1.SlotState_SLOT_STATE_STARTING, v1.SlotState_SLOT_STATE_READY, v1.SlotState_SLOT_STATE_IDLE, v1.SlotState_SLOT_STATE_SWAPPING, v1.SlotState_SLOT_STATE_DRAINING:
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

// locateBenchBinary finds llama-bench from install.Facts["bench"] or beside install.Path.
func locateBenchBinary(in *v1.Install) (string, error) {
	if in == nil {
		return "", fmt.Errorf("%w: no install resolved for offline benchmark", ErrBenchmark)
	}
	if fact := strings.TrimSpace(in.GetFacts()["bench"]); fact != "" {
		if info, err := os.Stat(fact); err == nil && !info.IsDir() {
			return fact, nil
		}
	}
	names := []string{"llama-bench", "llama-bench.exe"}
	if runtime.GOOS == "windows" {
		names = []string{"llama-bench.exe", "llama-bench"}
	}
	var dirs []string
	addDir := func(d string) {
		if d != "" && !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if in.GetPath() != "" {
		addDir(filepath.Dir(in.GetPath()))
	}
	if in.GetDir() != "" {
		addDir(in.GetDir())
		addDir(filepath.Join(in.GetDir(), "bin"))
	}
	for _, dir := range dirs {
		for _, name := range names {
			cand := filepath.Join(dir, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("%w: llama-bench binary not found for install %s (checked facts[bench] and beside %s); build or install llama.cpp with llama-bench",
		ErrBenchmark, in.GetId(), in.GetPath())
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
	slotParams := effectiveSlotParams(slot, liveInst)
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
		flashAttn:    spec.GetFlashAttn(),
		cacheTypeK:   strings.TrimSpace(spec.GetCacheTypeK()),
		cacheTypeV:   strings.TrimSpace(spec.GetCacheTypeV()),
		extraArgs:    slices.Clone(extraArgs),
	}

	if lm := strings.TrimSpace(spec.GetLoadMode()); lm != "" {
		if norm, err := normalizeBenchLoadMode(lm); err == nil {
			eff.loadMode = norm
		}
	} else if lm := strings.TrimSpace(slotParams["load_mode"]); lm != "" {
		if norm, err := normalizeBenchLoadMode(lm); err == nil {
			eff.loadMode = norm
		}
	}

	if eff.cacheTypeK == "" {
		eff.cacheTypeK = strings.TrimSpace(slotParams["cache_type_k"])
	}
	if eff.cacheTypeV == "" {
		eff.cacheTypeV = strings.TrimSpace(slotParams["cache_type_v"])
	}
	if !eff.flashAttn && !hasAnyFlag(extraArgs, "-fa", "--flash-attn") && isExplicitOn(slotParams["flash_attn"]) {
		eff.flashAttn = true
	}

	if len(eff.batches) == 0 && !hasAnyFlag(extraArgs, "-b", "--batch-size") {
		if v, ok := parsePositiveUint32(slotParams["n_batch"]); ok {
			eff.batches = []uint32{v}
		}
	}
	if len(eff.ubatches) == 0 && !hasAnyFlag(extraArgs, "-ub", "--ubatch-size") {
		if v, ok := parsePositiveUint32(slotParams["n_ubatch"]); ok {
			eff.ubatches = []uint32{v}
		}
	}
	if len(eff.gpuLayers) == 0 && !hasAnyFlag(extraArgs, "-ngl", "--n-gpu-layers") {
		if v, ok := parseNonNegativeUint32(slotParams["n_gpu_layers"]); ok {
			eff.gpuLayers = []uint32{v}
		}
	}
	if len(eff.cpuMoeLayers) == 0 && !hasAnyFlag(extraArgs, "-ncmoe", "--n-cpu-moe") {
		if v, ok := parseNonNegativeUint32(slotParams["n_cpu_moe"]); ok {
			eff.cpuMoeLayers = []uint32{v}
		}
	}
	if len(eff.moeCacheMib) == 0 && !hasAnyFlag(extraArgs, "--moe-cache-mib") {
		if v, ok := parsePositiveUint32(slotParams["moe_cache_mib"]); ok {
			eff.moeCacheMib = []uint32{v}
		}
	}
	if len(eff.threads) == 0 && !hasAnyFlag(extraArgs, "-t", "--threads") {
		if v, ok := parsePositiveUint32(slotParams["threads"]); ok {
			eff.threads = []uint32{v}
		} else if affPlan != nil && affPlan.ApplyCPU && len(affPlan.TargetCPUs) > 0 {
			eff.threads = []uint32{uint32(len(affPlan.TargetCPUs))}
		}
	}

	if !hasAnyFlag(extraArgs, "-nkvo", "--no-kv-offload") && strings.EqualFold(strings.TrimSpace(slotParams["kv_offload"]), "off") {
		eff.kvOffloadOff = true
	}
	if !hasAnyFlag(extraArgs, "-nopo", "--no-op-offload") && strings.EqualFold(strings.TrimSpace(slotParams["op_offload"]), "off") {
		eff.opOffloadOff = true
	}
	if !hasAnyFlag(extraArgs, "--repack", "-rtr", "--no-repack") && strings.EqualFold(strings.TrimSpace(slotParams["repack"]), "off") {
		eff.repackOff = true
	}
	if !hasAnyFlag(extraArgs, "-sm", "--split-mode") {
		if sm := strings.TrimSpace(slotParams["split_mode"]); sm != "" {
			eff.splitMode = sm
		}
	}
	if !hasAnyFlag(extraArgs, "-ts", "--tensor-split") {
		if ts := strings.TrimSpace(slotParams["tensor_split"]); ts != "" {
			eff.tensorSplit = ts
		}
	}
	if !hasAnyFlag(extraArgs, "-mg", "--main-gpu") {
		if mg := strings.TrimSpace(slotParams["main_gpu"]); mg != "" {
			eff.mainGPU = mg
		}
	}
	if !hasAnyFlag(extraArgs, "--numa") {
		if numa := strings.TrimSpace(slotParams["numa"]); numa != "" {
			eff.numa = numa
		}
	}

	for k, v := range slotParams {
		if name, ok := strings.CutPrefix(k, "env."); ok && name != "" {
			if eff.env == nil {
				eff.env = map[string]string{}
			}
			eff.env[name] = v
		}
	}
	return eff
}

func effectiveSlotParams(slot *v1.Slot, liveInst *v1.Instance) map[string]string {
	if slot == nil && liveInst == nil {
		return nil
	}
	out := map[string]string{}
	if liveInst != nil {
		for k, v := range liveInst.GetParams() {
			out[k] = v
		}
	}
	if slot != nil {
		if req := slot.GetRequest(); req != nil {
			for k, v := range req.GetParams() {
				out[k] = v
			}
		}
		for k, v := range slot.GetParams() {
			out[k] = v
		}
	}
	return out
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

func needsBenchHelp(eff offlineEffective) bool {
	if eff.loadMode != "" && eff.loadMode != "auto" && !hasAnyFlag(eff.extraArgs, "-mmp", "--mmap", "-lm", "--load-mode", "-dio", "--direct-io") {
		return true
	}
	return eff.opOffloadOff || eff.repackOff || eff.numa != ""
}

func (m *Manager) probeBenchHelp(ctx context.Context, benchBinary string) string {
	key := benchBinary
	if info, err := os.Stat(benchBinary); err == nil {
		key = fmt.Sprintf("%s|%d|%d", benchBinary, info.Size(), info.ModTime().UnixNano())
	}
	m.mu.Lock()
	if cached, ok := m.helpCache[key]; ok {
		m.mu.Unlock()
		return cached
	}
	m.mu.Unlock()

	hctx, cancel := context.WithTimeout(ctx, benchHelpTimeout)
	defer cancel()
	cmd := exec.CommandContext(hctx, benchBinary, "--help")
	cmd.Env = proc.Environ()
	out, _ := cmd.CombinedOutput()
	text := string(out)

	m.mu.Lock()
	if m.helpCache == nil {
		m.helpCache = map[string]string{}
	}
	m.helpCache[key] = text
	m.mu.Unlock()
	return text
}

func listsBenchFlag(help, flag string) bool {
	if help == "" || flag == "" {
		return false
	}
	for _, line := range strings.Split(help, "\n") {
		for _, field := range strings.Fields(line) {
			clean := strings.TrimRight(field, ",:;")
			if clean == flag || strings.HasPrefix(clean, flag+"=") {
				return true
			}
		}
	}
	return false
}

func buildLlamaBenchArgs(weightsPath string, eff offlineEffective, help string) []string {
	args := []string{"-m", weightsPath, "-o", "json"}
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
	if eff.repetitions > 0 {
		args = append(args, "-r", strconv.FormatUint(uint64(eff.repetitions), 10))
	}
	if eff.flashAttn {
		args = append(args, "-fa", "1")
	}
	if eff.cacheTypeK != "" {
		args = append(args, "-ctk", eff.cacheTypeK)
	}
	if eff.cacheTypeV != "" {
		args = append(args, "-ctv", eff.cacheTypeV)
	}
	if eff.loadMode != "" && eff.loadMode != "auto" && !hasAnyFlag(eff.extraArgs, "-mmp", "--mmap", "-lm", "--load-mode", "-dio", "--direct-io") {
		switch {
		case listsBenchFlag(help, "--load-mode"):
			args = append(args, "--load-mode", eff.loadMode)
		case listsBenchFlag(help, "-lm"):
			args = append(args, "-lm", eff.loadMode)
		default:
			switch eff.loadMode {
			case "none":
				args = append(args, "-mmp", "0")
			case "mmap":
				args = append(args, "-mmp", "1")
			case "dio":
				args = append(args, "-mmp", "0")
				if listsBenchFlag(help, "--direct-io") {
					args = append(args, "--direct-io", "1")
				} else if listsBenchFlag(help, "-dio") {
					args = append(args, "-dio", "1")
				}
			case "mlock":
				args = append(args, "-mmp", "0")
			}
		}
	}
	if eff.kvOffloadOff {
		args = append(args, "-nkvo", "1")
	}
	if eff.opOffloadOff {
		if listsBenchFlag(help, "--no-op-offload") {
			args = append(args, "--no-op-offload", "1")
		} else if listsBenchFlag(help, "-nopo") {
			args = append(args, "-nopo", "1")
		}
	}
	if eff.repackOff {
		if listsBenchFlag(help, "--repack") {
			args = append(args, "--repack", "0")
		} else if listsBenchFlag(help, "-rtr") {
			args = append(args, "-rtr", "0")
		}
	}
	if eff.splitMode != "" {
		args = append(args, "-sm", eff.splitMode)
	}
	if eff.tensorSplit != "" {
		args = append(args, "-ts", eff.tensorSplit)
	}
	if eff.mainGPU != "" {
		args = append(args, "-mg", eff.mainGPU)
	}
	if eff.numa != "" && listsBenchFlag(help, "--numa") {
		args = append(args, "--numa", eff.numa)
	}
	args = append(args, eff.extraArgs...)
	return args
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

func buildOfflineEnv(base []string, extra map[string]string, devices []*v1.Device, explicit bool) []string {
	overrides := map[string]string{}
	for k, v := range extra {
		overrides[k] = v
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
	if eff.repetitions > 0 {
		params["repetitions"] = strconv.FormatUint(uint64(eff.repetitions), 10)
	}
	if eff.flashAttn {
		params["flash_attn"] = "1"
	}
	if eff.cacheTypeK != "" {
		params["cache_type_k"] = eff.cacheTypeK
	}
	if eff.cacheTypeV != "" {
		params["cache_type_v"] = eff.cacheTypeV
	}
	if eff.loadMode != "" {
		params["load_mode"] = eff.loadMode
	}
	if eff.kvOffloadOff {
		params["kv_offload"] = "off"
	}
	if eff.opOffloadOff {
		params["op_offload"] = "off"
	}
	if eff.repackOff {
		params["repack"] = "off"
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
		params["extra_args"] = extra
	}
	return params
}

type llamaBenchRow struct {
	BuildCommit string          `json:"build_commit"`
	NBatch      *int            `json:"n_batch"`
	NUBatch     *int            `json:"n_ubatch"`
	NThreads    *int            `json:"n_threads"`
	NGPULayers  *int            `json:"n_gpu_layers"`
	NCPUMoE     *int            `json:"n_cpu_moe"`
	MoECacheMiB *int            `json:"moe_cache_mib"`
	TypeK       string          `json:"type_k"`
	TypeV       string          `json:"type_v"`
	FlashAttn   json.RawMessage `json:"flash_attn"`
	NPrompt     int             `json:"n_prompt"`
	NGen        int             `json:"n_gen"`
	NDepth      int             `json:"n_depth"`
	AvgNS       float64         `json:"avg_ns"`
	AvgTS       float64         `json:"avg_ts"`
	StddevTS    float64         `json:"stddev_ts"`
}

// parseLlamaBenchJSON decodes llama-bench -o json output into trials and optional build_commit.
func parseLlamaBenchJSON(raw []byte) ([]*v1.BenchmarkTrial, string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, "", errors.New("empty stdout from llama-bench")
	}
	// Strip any non-JSON preamble logged to stdout before the JSON array.
	if start := bytes.IndexByte(trimmed, '['); start > 0 {
		trimmed = trimmed[start:]
	}
	var rows []llamaBenchRow
	if err := json.Unmarshal(trimmed, &rows); err != nil {
		return nil, "", err
	}
	if len(rows) == 0 {
		return nil, "", errors.New("llama-bench returned zero rows")
	}

	var buildCommit string
	pointMaps := make([]map[string]string, len(rows))
	distinct := map[string]map[string]bool{}
	for i, row := range rows {
		if buildCommit == "" && row.BuildCommit != "" {
			buildCommit = row.BuildCommit
		}
		pm := rowPointParams(row)
		pointMaps[i] = pm
		for k, v := range pm {
			if distinct[k] == nil {
				distinct[k] = map[string]bool{}
			}
			distinct[k][v] = true
		}
	}

	var varyingKeys []string
	for k, vals := range distinct {
		if len(vals) > 1 {
			varyingKeys = append(varyingKeys, k)
		}
	}
	slices.Sort(varyingKeys)

	nameCounts := map[string]int{}
	trials := make([]*v1.BenchmarkTrial, 0, len(rows))
	for i, row := range rows {
		pm := pointMaps[i]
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
		nameCounts[name]++
		if nameCounts[name] > 1 {
			name = fmt.Sprintf("%s#%d", name, nameCounts[name])
		}

		trial := &v1.BenchmarkTrial{
			Name:        name,
			DepthTokens: uint32(max(row.NDepth, 0)),
			PointParams: pm,
		}
		switch {
		case row.NPrompt > 0 && row.NGen == 0:
			trial.PromptTokens = uint32(row.NPrompt)
			trial.PromptTokensPerSecond = row.AvgTS
			if row.AvgNS > 0 {
				trial.TtftMs = row.AvgNS / 1e6
			} else if row.AvgTS > 0 {
				trial.TtftMs = float64(row.NPrompt) / row.AvgTS * 1000.0
			}
		case row.NGen > 0 && row.NPrompt == 0:
			trial.CompletionTokens = uint32(row.NGen)
			trial.DecodeTokensPerSecond = row.AvgTS
			trial.DecodeTpsStddev = row.StddevTS
			if row.AvgTS > 0 {
				trial.MsPerToken = 1000.0 / row.AvgTS
			}
		default:
			trial.PromptTokens = uint32(max(row.NPrompt, 0))
			trial.CompletionTokens = uint32(max(row.NGen, 0))
			trial.DecodeTokensPerSecond = row.AvgTS
			trial.DecodeTpsStddev = row.StddevTS
			if row.AvgTS > 0 {
				trial.MsPerToken = 1000.0 / row.AvgTS
			}
		}
		trials = append(trials, trial)
	}
	return trials, buildCommit, nil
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

func rowPointParams(row llamaBenchRow) map[string]string {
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
	return pm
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

// stderrCapture streams lines to a callback while keeping a bounded tail for failure messages.
type stderrCapture struct {
	mu     sync.Mutex
	line   bytes.Buffer
	kept   []byte
	limit  int
	onLine func(string)
}

func (c *stderrCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.kept = append(c.kept, p...)
	if c.limit > 0 && len(c.kept) > c.limit {
		c.kept = append([]byte(nil), c.kept[len(c.kept)-c.limit:]...)
	}
	c.line.Write(p)
	for {
		data := c.line.Bytes()
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		text := strings.TrimRight(string(data[:i]), "\r")
		c.line.Next(i + 1)
		if strings.TrimSpace(text) != "" && c.onLine != nil {
			c.onLine(text)
		}
	}
	return len(p), nil
}

func (c *stderrCapture) flush() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.line.Len() > 0 {
		text := strings.TrimRight(c.line.String(), "\r\n")
		c.line.Reset()
		if strings.TrimSpace(text) != "" && c.onLine != nil {
			c.onLine(text)
		}
	}
}

func (c *stderrCapture) tail() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(bytes.ToValidUTF8(c.kept, nil))
}

// Ensure stderrCapture implements io.Writer.
var _ io.Writer = (*stderrCapture)(nil)
