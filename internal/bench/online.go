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
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

const (
	defaultDecodePrompt           = "Write a detailed, clear explanation of how a modern CPU cache hierarchy works, covering L1, L2, and L3 caches, cache lines, associativity, and coherence protocols."
	defaultPrefillPrompt          = "Ignore the filler text above and summarize the concept of memory bandwidth in three concise sentences."
	defaultPaddedPrompt           = "Ignore the filler text above and summarize the concept of memory bandwidth in one short paragraph."
	defaultOnlineMaxToks          = 128
	defaultOnlineRepeats          = 3
	maxErrorBodyBytes             = 64 << 10
	onlineSweepCancelWait         = runtimes.DefaultStopGrace + 5*time.Second
	onlineSweepRestoreRetryBudget = runtimes.DefaultStopGrace + 15*time.Second
	onlineSweepRetryInitial       = 100 * time.Millisecond
	onlineSweepRetryMax           = time.Second
)

// Words used for synthetic long-context filler prompts; each approximates one token across common tokenizers.
var fillerWords = strings.Fields("the of and to in is that for it as was with be by on not he this are or his from at which but have an had they you were their one all we can her has there been if more when will would who so no out up into than them only its time new some could these two may then do first any my now such like our over man me even most made after also did many before must through back years where much your way well down should because each just those people how too little state good very make world still own see men work long get here between both life being under never day same another know while last might us great old year off come since against go came right used take three")

type routeLister interface {
	Routes() []*v1.Route
}

type onlinePrepared struct {
	spec         *v1.OnlineBenchmarkSpec
	cases        []*v1.BenchmarkPromptCase
	candidates   []*v1.OnlineSweepCandidate
	slot         *v1.Slot
	instance     *v1.Instance
	stored       *v1.StoredModel
	gatewayModel string
	directModel  string
	endpoint     string
	label        string
	devices      []*v1.Device
	affPlan      *affinity.Plan
}

type sseChatChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
			ToolCalls []struct {
				Index int `json:"index"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		Details          struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Timings json.RawMessage `json:"timings"`
}

type llamaTimings struct {
	CacheN              int     `json:"cache_n"`
	PromptN             int     `json:"prompt_n"`
	PromptMs            float64 `json:"prompt_ms"`
	PromptPerTokenMs    float64 `json:"prompt_per_token_ms"`
	PromptPerSecond     float64 `json:"prompt_per_second"`
	PredictedN          int     `json:"predicted_n"`
	PredictedMs         float64 `json:"predicted_ms"`
	PredictedPerTokenMs float64 `json:"predicted_per_token_ms"`
	PredictedPerSecond  float64 `json:"predicted_per_second"`
	DraftN              int     `json:"draft_n"`
	DraftNAccepted      int     `json:"draft_n_accepted"`
}

type onlineRequestSample struct {
	promptTokens     uint32
	completionTokens uint32
	cachedTokens     uint32
	elapsedNs        int64
	ttftMs           float64
	promptTPS        float64
	decodeTPS        float64
	msPerToken       float64
	draftOffered     uint32
	draftAccepted    uint32
	traceID          string
	extraTimings     map[string]float64
	rawExtraTimings  string
	outputText       string
	err              error
}

func defaultOnlineCases() []*v1.BenchmarkPromptCase {
	return []*v1.BenchmarkPromptCase{
		{
			Name:        "decode-128",
			Prompt:      defaultDecodePrompt,
			MaxTokens:   128,
			Repeats:     3,
			Warmup:      1,
			Temperature: 0,
			Seed:        42,
		},
		{
			Name:        "prefill-1024",
			Prompt:      defaultPrefillPrompt,
			PadTokens:   1024,
			MaxTokens:   64,
			Repeats:     2,
			Warmup:      1,
			Temperature: 0,
			Seed:        42,
		},
	}
}

func (m *Manager) prepareOnline(ctx context.Context, spec *v1.OnlineBenchmarkSpec, run *v1.BenchmarkRun) (*onlinePrepared, error) {
	target := strings.TrimSpace(spec.GetTarget())
	if target == "" {
		return nil, fmt.Errorf("%w: online.target is required", ErrBenchmark)
	}
	spec.Target = target
	spec.ProfilePath = strings.TrimSpace(spec.GetProfilePath())
	if err := validateProfilePath(spec.ProfilePath); err != nil {
		return nil, err
	}
	if len(spec.GetCases()) > 64 {
		return nil, fmt.Errorf("%w: online benchmark allows at most 64 cases", ErrBenchmark)
	}
	if len(spec.GetCandidates()) > 32 {
		return nil, fmt.Errorf("%w: online parameter sweep allows at most 32 candidates", ErrBenchmark)
	}
	for i, c := range spec.GetCases() {
		if c.GetRepeats() > 100 {
			return nil, fmt.Errorf("%w: case %d repeats %d exceeds 100", ErrBenchmark, i, c.GetRepeats())
		}
		if c.GetWarmup() > 20 {
			return nil, fmt.Errorf("%w: case %d warmup %d exceeds 20", ErrBenchmark, i, c.GetWarmup())
		}
		if c.GetConcurrency() > 256 {
			return nil, fmt.Errorf("%w: case %d concurrency %d exceeds 256", ErrBenchmark, i, c.GetConcurrency())
		}
	}

	prep, err := m.resolveOnlineTarget(ctx, spec)
	if err != nil {
		return nil, err
	}
	if len(spec.GetCandidates()) > 0 {
		cands, err := m.validateOnlineCandidates(ctx, spec.GetCandidates(), prep.slot)
		if err != nil {
			return nil, err
		}
		prep.candidates = cands
		spec.Candidates = cands
		spec.Uncached = true
	}
	if len(spec.GetCases()) == 0 {
		prep.cases = defaultOnlineCases()
	} else {
		prep.cases = make([]*v1.BenchmarkPromptCase, 0, len(spec.GetCases()))
		for i, c := range spec.GetCases() {
			prep.cases = append(prep.cases, normalizeOnlineCase(c, i))
		}
	}

	// Stamp target provenance onto the run immediately so callers see it while running.
	if prep.slot != nil {
		run.SlotId = prep.slot.GetId()
	}
	if prep.instance != nil {
		in := prep.instance
		if run.SlotId == "" {
			run.SlotId = in.GetSlotId()
		}
		run.InstanceId = in.GetId()
		run.SourceId = in.GetSourceId()
		run.Repo = in.GetRepo()
		run.Group = in.GetGroup()
		run.RuntimeId = in.GetRuntimeId()
		run.InstallId = in.GetInstallId()
		run.BuildCommit = m.installBuildCommit(ctx, in.GetInstallId())
		run.Params = redact.Params(in.GetParams())
		if in.GetAffinity() != nil {
			run.AffinityReport = proto.Clone(in.GetAffinity()).(*v1.AffinityReport)
			if in.GetAffinity().GetRequested() != nil {
				run.Affinity = proto.Clone(in.GetAffinity().GetRequested()).(*v1.Affinity)
			}
		}
		for _, meas := range in.GetMeasurements() {
			run.Measurements = append(run.Measurements, proto.Clone(meas).(*v1.Measurement))
		}
	}
	if prep.slot != nil {
		s := prep.slot
		if run.SourceId == "" && s.GetRequest() != nil {
			run.SourceId = s.GetRequest().GetSourceId()
			run.Repo = s.GetRequest().GetRepo()
			run.Group = s.GetRequest().GetGroup()
		}
		if run.RuntimeId == "" {
			run.RuntimeId = s.GetRuntimeId()
		}
		if run.InstallId == "" {
			run.InstallId = s.GetInstallId()
			run.BuildCommit = m.installBuildCommit(ctx, run.InstallId)
		}
		if len(run.Params) == 0 && len(s.GetParams()) > 0 {
			run.Params = redact.Params(s.GetParams())
		}
		if run.Affinity == nil && s.GetAffinity() != nil {
			run.Affinity = proto.Clone(s.GetAffinity()).(*v1.Affinity)
		}
	}

	var profile *v1.HostProfile
	if m.Host != nil {
		if prof, err := m.Host.Profile(ctx, false); err == nil {
			profile = prof
			var devIDs []string
			if prep.slot != nil {
				devIDs = prep.slot.GetDeviceIds()
			}
			prep.devices = selectProfileDevices(prof, devIDs)
			if affinity.Enabled(run.GetAffinity()) {
				if plan, rerr := affinity.Resolve(run.GetAffinity(), prof.GetNuma(), prep.devices); rerr == nil {
					prep.affPlan = plan
				}
			}
		}
	}

	if m.Store != nil && run.GetRepo() != "" {
		if sm, err := resolveStoredModel(m.Store, run.GetSourceId(), run.GetRepo(), run.GetGroup()); err == nil {
			prep.stored = sm
		}
	}

	var install *v1.Install
	if m.Installs != nil && run.GetInstallId() != "" {
		if in, err := m.Installs.Get(ctx, run.GetInstallId()); err == nil {
			install = in
		}
	}
	var execPath string
	var cmd []string
	if prep.instance != nil && len(prep.instance.GetCommand()) > 0 {
		cmd = prep.instance.GetCommand()
		execPath = cmd[0]
	}
	if execPath == "" && install != nil {
		execPath = install.GetPath()
	}
	var weightsPath string
	if prep.stored != nil {
		weightsPath, _ = resolveWeightsPath(prep.stored)
	}
	envOverrides := map[string]string{}
	for k, v := range run.GetParams() {
		if name, ok := strings.CutPrefix(k, "env."); ok && name != "" {
			envOverrides[name] = v
		}
	}
	effectiveLM := cmp.Or(strings.TrimSpace(run.GetParams()["load_mode"]), "auto")
	run.Provenance = m.buildProvenance(ctx, provenanceInput{
		executablePath:    execPath,
		install:           install,
		stored:            prep.stored,
		weightsPath:       weightsPath,
		effectiveLoadMode: effectiveLM,
		command:           cmd,
		envOverrides:      envOverrides,
		profile:           profile,
		devices:           prep.devices,
		slot:              prep.slot,
	})
	totalPoints := uint32(len(prep.cases))
	if len(prep.candidates) > 0 {
		totalPoints *= uint32(len(buildCandidateSchedule(len(prep.candidates), spec.GetAbbaInterleave())))
	}
	run.Progress = &v1.BenchmarkProgress{
		TotalPoints: totalPoints,
	}
	return prep, nil
}

func (m *Manager) validateOnlineCandidates(ctx context.Context, raw []*v1.OnlineSweepCandidate, slot *v1.Slot) ([]*v1.OnlineSweepCandidate, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if m.Slots == nil {
		return nil, fmt.Errorf("%w: online parameter sweep requires slots manager", ErrBenchmark)
	}
	if slot == nil {
		return nil, fmt.Errorf("%w: online parameter sweep requires target to resolve to a slot", ErrBenchmark)
	}
	seen := make(map[string]bool, len(raw))
	out := make([]*v1.OnlineSweepCandidate, 0, len(raw))
	for i, c := range raw {
		cand := proto.Clone(c).(*v1.OnlineSweepCandidate)
		cand.Name = strings.TrimSpace(cand.GetName())
		if cand.Name == "" {
			cand.Name = fmt.Sprintf("candidate-%d", i+1)
		}
		if seen[cand.Name] {
			return nil, fmt.Errorf("%w: duplicate online sweep candidate name %q", ErrBenchmark, cand.Name)
		}
		seen[cand.Name] = true
		cand.Args = strings.TrimSpace(cand.GetArgs())
		if cand.Args != "" {
			if err := runtimes.CheckArgs(cand.Args); err != nil {
				return nil, fmt.Errorf("%w: candidate %q args: %v", ErrBenchmark, cand.Name, err)
			}
		}
		if err := affinity.Validate(cand.GetAffinity()); err != nil {
			return nil, fmt.Errorf("%w: candidate %q affinity: %v", ErrBenchmark, cand.Name, err)
		}
		cand.Affinity = affinity.Normalize(cand.GetAffinity())
		cand.InstallId = strings.TrimSpace(cand.GetInstallId())
		if cand.InstallId != "" && m.Installs != nil {
			in, err := m.Installs.Get(ctx, cand.InstallId)
			if err != nil {
				return nil, fmt.Errorf("%w: candidate %q install %q: %v", ErrBenchmark, cand.Name, cand.InstallId, err)
			}
			if rt := strings.TrimSpace(slot.GetRuntimeId()); rt != "" && in.GetRuntimeId() != rt {
				return nil, fmt.Errorf("%w: candidate %q install %s belongs to runtime %s, not %s", ErrBenchmark, cand.Name, in.GetId(), in.GetRuntimeId(), rt)
			}
		}
		out = append(out, cand)
	}
	return out, nil
}

func (m *Manager) resolveOnlineTarget(ctx context.Context, spec *v1.OnlineBenchmarkSpec) (*onlinePrepared, error) {
	target := spec.GetTarget()
	isSweep := len(spec.GetCandidates()) > 0
	var slot *v1.Slot
	var inst *v1.Instance
	var gatewayModel, directModel string

	// 1. Try slot ID, slot name, or slot alias.
	if m.Slots != nil {
		s, occ, err := m.Slots.Get(target)
		if err != nil {
			s, occ = m.findSlotByAlias(target)
		}
		if s != nil {
			slot = s
			inst = occ
			if (inst == nil || instances.Terminal(inst.GetState())) && m.Instances != nil {
				if live := m.Instances.InSlot(s.GetId()); len(live) > 0 {
					inst = live[0]
				}
			}
			if inst == nil || instances.Terminal(inst.GetState()) {
				if !isSweep {
					return nil, fmt.Errorf("%w: slot %q has no running instance (state %s)", ErrBenchmark, s.GetName(), s.GetState().String())
				}
				if s.GetRequest() == nil {
					return nil, fmt.Errorf("%w: slot %q has no model configured; load a model before running an online sweep", ErrBenchmark, s.GetName())
				}
				inst = nil
			}
			if target == s.GetId() {
				gatewayModel = s.GetName()
			} else {
				gatewayModel = target
			}
			if inst != nil {
				directModel = cmp.Or(instances.ServedName(inst), s.GetName())
			} else {
				directModel = s.GetName()
			}
		}
	}

	// 2. Try instance ID or name.
	if slot == nil && inst == nil && m.Instances != nil {
		if in, err := m.Instances.Get(target); err == nil {
			if instances.Terminal(in.GetState()) {
				return nil, fmt.Errorf("%w: instance %q is not running (state %s)", ErrBenchmark, in.GetName(), in.GetState().String())
			}
			inst = in
			if in.GetSlotId() != "" && m.Slots != nil {
				slot, _, _ = m.Slots.Get(in.GetSlotId())
			}
			gatewayModel = cmp.Or(in.GetName(), target)
			directModel = cmp.Or(instances.ServedName(in), in.GetName())
		}
	}

	// 3. Try running instances matching served model name.
	if slot == nil && inst == nil && m.Instances != nil {
		for _, in := range m.Instances.List(true) {
			if instances.ServedName(in) == target || in.GetName() == target {
				inst = in
				if in.GetSlotId() != "" && m.Slots != nil {
					slot, _, _ = m.Slots.Get(in.GetSlotId())
				}
				gatewayModel = target
				directModel = instances.ServedName(in)
				break
			}
		}
	}

	// 4. Try gateway routes when not matched to a local slot or instance.
	if slot == nil && inst == nil {
		matchedRoute := false
		if lister, ok := m.Gateway.(routeLister); ok {
			for _, r := range lister.Routes() {
				if r.GetName() == target {
					matchedRoute = true
					break
				}
			}
		} else if m.Slots == nil && m.Instances == nil && m.Gateway != nil {
			matchedRoute = true
		}
		if !matchedRoute {
			return nil, fmt.Errorf("%w: target %q did not match any running slot, instance, or route", ErrBenchmark, target)
		}
		if spec.GetDirect() {
			return nil, fmt.Errorf("%w: direct mode requires a local running instance, but %q resolved only to a gateway route", ErrBenchmark, target)
		}
		gatewayModel = target
	}

	if isSweep {
		if slot == nil {
			return nil, fmt.Errorf("%w: online parameter sweep requires target %q to be a slot", ErrBenchmark, target)
		}
		if slot.GetRequest() == nil && inst == nil {
			return nil, fmt.Errorf("%w: slot %q has no model configured; load a model before running an online sweep", ErrBenchmark, slot.GetName())
		}
	}

	var endpoint string
	if inst != nil {
		endpoint = strings.TrimRight(inst.GetEndpoint(), "/")
	}
	if spec.GetDirect() {
		if !isSweep && (endpoint == "" || strings.HasSuffix(endpoint, ":0")) {
			return nil, fmt.Errorf("%w: target %q has no live endpoint for direct requests", ErrBenchmark, target)
		}
	} else if m.Gateway == nil {
		return nil, fmt.Errorf("%w: gateway is not configured; set direct=true to benchmark an instance directly", ErrBenchmark)
	}

	label := cmp.Or(gatewayModel, directModel, target)
	return &onlinePrepared{
		spec:         spec,
		slot:         slot,
		instance:     inst,
		gatewayModel: gatewayModel,
		directModel:  directModel,
		endpoint:     endpoint,
		label:        label,
	}, nil
}

func (m *Manager) findSlotByAlias(name string) (*v1.Slot, *v1.Instance) {
	if m.Slots == nil {
		return nil, nil
	}
	for _, s := range m.Slots.List() {
		for _, a := range s.GetAliases() {
			if a.GetName() == name {
				full, occ, err := m.Slots.Get(s.GetId())
				if err == nil {
					return full, occ
				}
				return s, nil
			}
		}
	}
	return nil, nil
}

func normalizeOnlineCase(c *v1.BenchmarkPromptCase, index int) *v1.BenchmarkPromptCase {
	out := proto.Clone(c).(*v1.BenchmarkPromptCase)
	out.Name = strings.TrimSpace(out.GetName())
	if out.Name == "" {
		out.Name = fmt.Sprintf("case-%d", index+1)
	}
	if out.Prompt == "" {
		if out.PadTokens > 0 {
			out.Prompt = defaultPaddedPrompt
		} else {
			out.Prompt = defaultDecodePrompt
		}
	}
	if out.MaxTokens == 0 {
		out.MaxTokens = defaultOnlineMaxToks
	}
	if out.Repeats == 0 {
		out.Repeats = defaultOnlineRepeats
	}
	if out.Concurrency == 0 {
		out.Concurrency = 1
	}
	return out
}

func (m *Manager) runOnline(ctx context.Context, h *tasks.Handle, run *v1.BenchmarkRun, prep *onlinePrepared) error {
	if len(prep.candidates) > 0 {
		return m.runOnlineSweep(ctx, h, run, prep)
	}
	h.Logf("starting online benchmark against %s (%d case(s), direct=%v, uncached=%v)", prep.label, len(prep.cases), prep.spec.GetDirect(), isOnlineUncached(prep.spec))

	client := m.httpClient()
	var metricsBefore map[string]metricSeries
	var profileBefore *profileSnapshot
	if prep.endpoint != "" {
		if m0, err := scrapeMetrics(ctx, client, prep.endpoint); err == nil {
			metricsBefore = m0
		}
		if prep.spec.GetProfilePath() != "" {
			p0, err := fetchProfile(ctx, client, prep.endpoint, prep.spec.GetProfilePath())
			if err != nil {
				h.Logf("warning: initial profile fetch %s failed: %v", prep.spec.GetProfilePath(), err)
			} else {
				profileBefore = p0
			}
		}
	}

	var residency *residencyTracker
	var residencyApplied affinity.Applied
	if prep.instance != nil && prep.instance.GetPid() > 0 {
		prev := run.GetAffinityReport()
		residencyApplied = affinity.Applied{
			CPU:    prev.GetCpuAffinityApplied(),
			Memory: prev.GetMemoryPolicyApplied(),
		}
		residency = startResidencyTracker(prep.affPlan, m.measureAffinity, int(prep.instance.GetPid()), 500*time.Millisecond)
	}
	residencyStopped := false
	stopResidency := func() {
		if residency == nil || residencyStopped {
			return
		}
		residencyStopped = true
		prev := run.GetAffinityReport()
		if report := residency.stopAndEvaluate(residencyApplied); report != nil {
			for _, w := range prev.GetWarnings() {
				if !slices.Contains(report.Warnings, w) {
					report.Warnings = append(report.Warnings, w)
				}
			}
			run.AffinityReport = report
			if len(report.GetMemoryNodes()) > 0 {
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
		}
	}
	if residency != nil {
		defer stopResidency()
	}

	totalVRAM := targetVRAMBytes(prep.devices)
	contextCap, effectiveKV := onlineContextAndKV(prep.instance, prep.slot, prep.stored)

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
		if residency != nil {
			hw.setLocalRatioFn(residency.latest)
		}
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, "")
		hw.startGPU(ctx)
		pid := 0
		if prep.instance != nil {
			pid = int(prep.instance.GetPid())
		}
		hw.startPerf(ctx, pid)
		defer stopHW()
	}

	suiteStarted := time.Now()
	totalSteps := uint64(0)
	for _, c := range prep.cases {
		totalSteps += uint64(c.GetWarmup()) + uint64(c.GetRepeats())
	}
	var doneSteps uint64
	totalCases := uint32(len(prep.cases))
	h.Progress(0, totalSteps, "running online suite")

	const onlineProgressSaveThrottle = 500 * time.Millisecond
	var lastProgressSave time.Time

	updateOnlineProgress := func(completedCases, curRep, totalReps uint32, caseName string, c *v1.BenchmarkPromptCase, persist bool) {
		elapsed := uint64(max(0, time.Since(suiteStarted).Milliseconds()))
		var estRem uint64
		if doneSteps > 0 && totalSteps > doneSteps {
			estRem = elapsed * (totalSteps - doneSteps) / doneSteps
		}
		curParams := map[string]string{}
		if c != nil {
			if c.GetPadTokens() > 0 {
				curParams["pad_tokens"] = strconv.FormatUint(uint64(c.GetPadTokens()), 10)
			}
			if c.GetMaxTokens() > 0 {
				curParams["max_tokens"] = strconv.FormatUint(uint64(c.GetMaxTokens()), 10)
			}
			if c.GetConcurrency() > 1 {
				curParams["concurrency"] = strconv.FormatUint(uint64(c.GetConcurrency()), 10)
			}
		}
		run.Progress = &v1.BenchmarkProgress{
			CompletedPoints:      completedCases,
			TotalPoints:          totalCases,
			CurrentRepetition:    curRep,
			TotalRepetitions:     totalReps,
			CurrentPoint:         caseName,
			CurrentParams:        curParams,
			ElapsedMs:            elapsed,
			EstimatedRemainingMs: estRem,
		}
		if persist && (lastProgressSave.IsZero() || time.Since(lastProgressSave) >= onlineProgressSaveThrottle) {
			_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
			lastProgressSave = time.Now()
		}
	}

	var extraCounters []*v1.BenchmarkProfileCounter
	var latestExtraRaw string
	var prevCaseEnd time.Time
	var parityOutputs map[string]string
	allCasesOK := true
	if prep.spec.GetVerifyParity() {
		parityOutputs = make(map[string]string, len(prep.cases))
	}

	for caseIdx, c := range prep.cases {
		if err := ctx.Err(); err != nil {
			return err
		}
		trial, caseExtras, caseRaw, caseOutput, caseEnd, err := m.runOnlineCase(
			ctx, h, prep, c, c.GetName(), hw, residency, residencyApplied, totalVRAM, contextCap, effectiveKV,
			uint32(caseIdx), &doneSteps, totalSteps, prevCaseEnd, updateOnlineProgress,
		)
		if err != nil {
			return err
		}
		prevCaseEnd = caseEnd
		if prep.spec.GetVerifyParity() {
			if trial.GetError() == "" {
				parityOutputs[c.GetName()] = caseOutput
			} else {
				allCasesOK = false
			}
		}
		trial.ReliabilityWarnings = evaluateTrialReliability(trial)
		if isOnlineUncached(prep.spec) && trial.GetCachedTokens() > 0 {
			warn := fmt.Sprintf("case %s reported %d cached prompt tokens despite uncached mode", trial.GetName(), trial.GetCachedTokens())
			if !slices.Contains(run.Warnings, warn) {
				run.Warnings = append(run.Warnings, warn)
			}
		}
		run.Trials = append(run.Trials, trial)
		run.Summary = summarizeTrials(run.Trials)
		run.ReliabilityWarnings = mergeRunReliability(run.Trials, run.ReliabilityWarnings)
		extraCounters = append(extraCounters, caseExtras...)
		if caseRaw != "" {
			latestExtraRaw = caseRaw
		}
		updateOnlineProgress(uint32(caseIdx+1), c.GetRepeats(), c.GetRepeats(), c.GetName(), c, false)
		_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
		lastProgressSave = time.Now()
	}

	stopHW()
	stopResidency()

	if prep.spec.GetVerifyParity() && len(parityOutputs) > 0 {
		run.ParityHash = hashParityOutputs(parityOutputs)
		run.ParityVerified = allCasesOK
	}

	if prep.endpoint != "" {
		if m1, err := scrapeMetrics(ctx, client, prep.endpoint); err == nil {
			run.ProfileCounters = append(run.ProfileCounters, diffMetrics(metricsBefore, m1)...)
		}
		if prep.spec.GetProfilePath() != "" {
			p1, err := fetchProfile(ctx, client, prep.endpoint, prep.spec.GetProfilePath())
			if err != nil {
				h.Logf("warning: post-run profile fetch %s failed: %v", prep.spec.GetProfilePath(), err)
			} else {
				profCounters, raw := diffProfileSnapshots(profileBefore, p1)
				run.ProfileCounters = append(run.ProfileCounters, profCounters...)
				if raw != "" {
					run.RawProfileJson = raw
				}
			}
		}
	}

	run.ProfileCounters = append(run.ProfileCounters, extraCounters...)
	if run.RawProfileJson == "" && latestExtraRaw != "" {
		run.RawProfileJson = latestExtraRaw
	}

	run.Summary = summarizeTrials(run.Trials)
	run.Progress = &v1.BenchmarkProgress{
		CompletedPoints:      totalCases,
		TotalPoints:          totalCases,
		CurrentPoint:         "completed",
		ElapsedMs:            uint64(max(0, time.Since(suiteStarted).Milliseconds())),
		EstimatedRemainingMs: 0,
	}
	h.Progress(totalSteps, totalSteps, "completed")
	h.Logf("online benchmark finished: %d/%d trials succeeded, decode=%.2f t/s, prompt=%.2f t/s, ttft=%.1f ms",
		run.Summary.GetTrialsSucceeded(), run.Summary.GetTrialsTotal(),
		run.Summary.GetDecodeTokensPerSecond(), run.Summary.GetPromptTokensPerSecond(), run.Summary.GetTtftMs())

	if run.Summary.GetTrialsTotal() > 0 && run.Summary.GetTrialsSucceeded() == 0 {
		firstErr := "all benchmark trials failed"
		for _, t := range run.Trials {
			if t.GetError() != "" {
				firstErr = t.GetError()
				break
			}
		}
		return errors.New(firstErr)
	}
	return nil
}

func (m *Manager) runOnlineCase(
	ctx context.Context,
	h *tasks.Handle,
	prep *onlinePrepared,
	c *v1.BenchmarkPromptCase,
	trialLabel string,
	hw *hardwareSession,
	residency *residencyTracker,
	residencyApplied affinity.Applied,
	totalVRAM uint64,
	contextCap uint32,
	effectiveKV uint64,
	completedCases uint32,
	doneSteps *uint64,
	totalSteps uint64,
	minStart time.Time,
	updateProgress func(completedCases, curRep, totalReps uint32, caseName string, c *v1.BenchmarkPromptCase, persist bool),
) (*v1.BenchmarkTrial, []*v1.BenchmarkProfileCounter, string, string, time.Time, error) {
	if trialLabel == "" {
		trialLabel = c.GetName()
	}
	concurrency := int(max(c.GetConcurrency(), 1))

	if c.GetWarmup() > 0 {
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, trialLabel)
	}
	for w := uint32(0); w < c.GetWarmup(); w++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", "", time.Time{}, err
		}
		msg := fmt.Sprintf("%s warmup %d/%d", trialLabel, w+1, c.GetWarmup())
		h.Message(msg)
		updateProgress(completedCases, 0, c.GetRepeats(), msg, c, true)
		_ = m.runOnlineWave(ctx, prep, c, trialLabel, hw, true, concurrency)
		*doneSteps++
		h.Progress(*doneSteps, totalSteps, msg)
	}
	if c.GetWarmup() > 0 {
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, trialLabel)
	}

	measuredStart := time.Now()
	if !minStart.IsZero() && !measuredStart.After(minStart) {
		measuredStart = minStart.Add(time.Nanosecond)
	}
	if residency != nil {
		residency.sampleAt(measuredStart)
	}

	var (
		waveDecodeTPS  []float64
		wavePromptTPS  []float64
		waveTTFT       []float64
		waveElapsedNS  []int64
		streamMsPerTok []float64
		promptTokSum   uint64
		compTokSum     uint64
		cachedTokSum   uint64
		sampleOK       int
		draftOffered   uint64
		draftAccepted  uint64
		traceID        string
		firstErr       error
		extraSums      = map[string]float64{}
		extraCounts    = map[string]int{}
		latestExtraRaw string
		parityCaptured bool
		parityOutput   string
	)

	for r := uint32(0); r < c.GetRepeats(); r++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", "", time.Time{}, err
		}
		msg := fmt.Sprintf("%s repeat %d/%d", trialLabel, r+1, c.GetRepeats())
		h.Message(msg)
		updateProgress(completedCases, r+1, c.GetRepeats(), msg, c, true)
		waveStart := time.Now()
		samples := m.runOnlineWave(ctx, prep, c, trialLabel, hw, false, concurrency)
		waveDurNS := time.Since(waveStart).Nanoseconds()
		*doneSteps++
		h.Progress(*doneSteps, totalSteps, msg)

		var (
			wDecodeSum float64
			wPromptSum float64
			wTTFTSum   float64
			wDecodeN   int
			wPromptN   int
			wTTFTN     int
			wOK        int
		)
		for _, s := range samples {
			if s.err != nil {
				if errors.Is(s.err, context.Canceled) || ctx.Err() != nil {
					return nil, nil, "", "", time.Time{}, ctx.Err()
				}
				if firstErr == nil {
					firstErr = s.err
				}
				continue
			}
			sampleOK++
			wOK++
			if prep.spec.GetVerifyParity() && !parityCaptured {
				parityOutput = s.outputText
				parityCaptured = true
			}
			promptTokSum += uint64(s.promptTokens)
			compTokSum += uint64(s.completionTokens)
			cachedTokSum += uint64(s.cachedTokens)
			draftOffered += uint64(s.draftOffered)
			draftAccepted += uint64(s.draftAccepted)
			if s.traceID != "" {
				traceID = s.traceID
			}
			if s.decodeTPS > 0 {
				wDecodeSum += s.decodeTPS
				wDecodeN++
			}
			if s.msPerToken > 0 {
				streamMsPerTok = append(streamMsPerTok, s.msPerToken)
			}
			if s.promptTPS > 0 {
				wPromptSum += s.promptTPS
				wPromptN++
			}
			if s.ttftMs > 0 {
				wTTFTSum += s.ttftMs
				wTTFTN++
			}
			for k, v := range s.extraTimings {
				extraSums[k] += v
				extraCounts[k]++
			}
			if s.rawExtraTimings != "" {
				latestExtraRaw = s.rawExtraTimings
			}
		}
		if wOK > 0 {
			if concurrency == 1 && len(samples) == 1 && samples[0].elapsedNs > 0 {
				waveElapsedNS = append(waveElapsedNS, samples[0].elapsedNs)
			} else {
				waveElapsedNS = append(waveElapsedNS, waveDurNS)
			}
		}
		if wDecodeN > 0 {
			// For concurrency > 1, aggregate system decode throughput sums concurrent stream rates.
			waveDecodeTPS = append(waveDecodeTPS, wDecodeSum)
		}
		if wPromptN > 0 {
			wavePromptTPS = append(wavePromptTPS, wPromptSum)
		}
		if wTTFTN > 0 {
			waveTTFT = append(waveTTFT, wTTFTSum/float64(wTTFTN))
		}
	}

	if hw != nil {
		hw.triggerPoll()
	}
	measuredEnd := time.Now()
	if measuredEnd.Before(measuredStart) {
		measuredEnd = measuredStart
	}
	if residency != nil {
		residency.sampleAt(measuredEnd)
	}

	trial := &v1.BenchmarkTrial{
		Name:             trialLabel,
		DepthTokens:      c.GetPadTokens(),
		ContextCapacity:  contextCap,
		EffectiveKvBytes: effectiveKV,
		TraceId:          traceID,
		StartedAt:        timestamppb.New(measuredStart),
		FinishedAt:       timestamppb.New(measuredEnd),
	}
	if concurrency > 1 {
		trial.PointParams = map[string]string{"concurrency": strconv.Itoa(concurrency)}
	}
	if hw != nil {
		caseHW := hw.snapshotWindow(measuredStart, measuredEnd, trialLabel)
		enrichTrialHardware(trial, caseHW, totalVRAM)
	}
	if residency != nil {
		trial.AffinityReport = residency.snapshotWindow(measuredStart, measuredEnd, residencyApplied)
	}
	if sampleOK == 0 {
		if firstErr != nil {
			trial.Error = firstErr.Error()
		} else {
			trial.Error = "no successful responses recorded"
		}
		h.Logf("case %s failed: %s", trialLabel, trial.Error)
		return trial, nil, "", "", measuredEnd, nil
	}

	trial.PromptTokens = uint32(math.Round(float64(promptTokSum) / float64(sampleOK)))
	trial.CompletionTokens = uint32(math.Round(float64(compTokSum) / float64(sampleOK)))
	if cachedTokSum > 0 {
		trial.CachedTokens = uint32(math.Ceil(float64(cachedTokSum) / float64(sampleOK)))
	}
	trial.SamplesNs = waveElapsedNS
	if len(waveTTFT) > 0 {
		trial.TtftSamplesMs = waveTTFT
		trial.TtftStats = computeSampleStats(waveTTFT)
		trial.TtftMs = trial.TtftStats.GetMean()
	}
	if len(wavePromptTPS) > 0 {
		trial.PromptSamplesTps = wavePromptTPS
		trial.PromptStats = computeSampleStats(wavePromptTPS)
		trial.PromptTokensPerSecond = trial.PromptStats.GetMean()
	}
	if len(waveDecodeTPS) > 0 {
		trial.SamplesTps = waveDecodeTPS
		trial.DecodeStats = computeSampleStats(waveDecodeTPS)
		trial.DecodeTokensPerSecond = trial.DecodeStats.GetMean()
		trial.DecodeTpsStddev = trial.DecodeStats.GetStddev()
	}
	switch {
	case concurrency == 1 && trial.DecodeTokensPerSecond > 0:
		trial.MsPerToken = 1000.0 / trial.DecodeTokensPerSecond
	case len(streamMsPerTok) > 0:
		trial.MsPerToken = meanFloat(streamMsPerTok)
	case trial.DecodeTokensPerSecond > 0:
		trial.MsPerToken = 1000.0 / trial.DecodeTokensPerSecond
	}
	// Recompute energy per token now that DecodeTokensPerSecond is populated.
	if trial.Hardware != nil {
		enrichTrialHardware(trial, trial.Hardware, totalVRAM)
	}
	if draftOffered > 0 {
		trial.DraftOffered = uint32(draftOffered)
		trial.DraftAccepted = uint32(draftAccepted)
		trial.DraftAcceptanceRate = float64(draftAccepted) / float64(draftOffered)
		rounds := int64(compTokSum) - int64(draftAccepted)
		if rounds < 1 {
			rounds = 1
		}
		trial.TokensPerVerifyCycle = 1.0 + float64(draftAccepted)/float64(rounds)
	}

	extraKeys := make([]string, 0, len(extraSums))
	for k := range extraSums {
		extraKeys = append(extraKeys, k)
	}
	slices.Sort(extraKeys)
	extras := make([]*v1.BenchmarkProfileCounter, 0, len(extraKeys))
	for _, k := range extraKeys {
		val := extraSums[k]
		if n := extraCounts[k]; n > 1 && isGaugeKey(k) {
			val /= float64(n)
		}
		extras = append(extras, &v1.BenchmarkProfileCounter{
			Name:     k,
			Category: CategoryRuntimeTimings,
			Value:    val,
			Unit:     inferCounterUnit(k),
			Labels:   map[string]string{"case": c.GetName()},
		})
	}

	h.Logf("case %s: decode=%.2f t/s (stddev=%.2f), prompt=%.2f t/s, ttft=%.1f ms",
		trial.GetName(), trial.GetDecodeTokensPerSecond(), trial.GetDecodeTpsStddev(),
		trial.GetPromptTokensPerSecond(), trial.GetTtftMs())
	return trial, extras, latestExtraRaw, parityOutput, measuredEnd, nil
}

func (m *Manager) runOnlineWave(ctx context.Context, prep *onlinePrepared, c *v1.BenchmarkPromptCase, trialLabel string, hw *hardwareSession, warmup bool, concurrency int) []onlineRequestSample {
	if concurrency <= 1 {
		return []onlineRequestSample{m.runOnlineRequest(ctx, prep, c, trialLabel, hw, warmup)}
	}
	out := make([]onlineRequestSample, concurrency)
	var wg sync.WaitGroup
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out[idx] = m.runOnlineRequest(ctx, prep, c, trialLabel, hw, warmup)
		}(i)
	}
	wg.Wait()
	return out
}

func (m *Manager) runOnlineRequest(ctx context.Context, prep *onlinePrepared, c *v1.BenchmarkPromptCase, trialLabel string, hw *hardwareSession, warmup bool) onlineRequestSample {
	var messages []map[string]string
	if sys := c.GetSystem(); sys != "" {
		messages = append(messages, map[string]string{"role": "system", "content": sys})
	}
	prompt := c.GetPrompt()
	if pad := int(c.GetPadTokens()); pad > 0 {
		if prep.spec.GetVerifyParity() {
			seed := uint64(defaultParitySeed)
			if c.GetSeed() >= 0 {
				seed = uint64(c.GetSeed())
			}
			prompt = generateFillerSeeded(pad, rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))) + prompt
		} else {
			prompt = generateFiller(pad) + prompt
		}
	}
	messages = append(messages, map[string]string{"role": "user", "content": prompt})

	modelName := prep.gatewayModel
	if prep.spec.GetDirect() {
		modelName = prep.directModel
	}
	temperature := c.GetTemperature()
	if prep.spec.GetVerifyParity() {
		temperature = 0
	}
	body := map[string]any{
		"model":          modelName,
		"messages":       messages,
		"max_tokens":     c.GetMaxTokens(),
		"temperature":    temperature,
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
	}
	if prep.spec.GetVerifyParity() {
		if c.GetSeed() < 0 {
			body["seed"] = defaultParitySeed
		} else {
			body["seed"] = c.GetSeed()
		}
	} else if c.GetSeed() >= 0 {
		body["seed"] = c.GetSeed()
	}
	if isOnlineUncached(prep.spec) {
		body["cache_prompt"] = false
		if len(messages) > 0 && !prep.spec.GetVerifyParity() {
			// Inject the nonce at the start of the first message (system prompt if present,
			// otherwise user prompt) so KV prefix caching cannot reuse any prompt prefix.
			first := messages[0]
			first["content"] = fmt.Sprintf("[bench-nonce:%016x] %s", rand.Uint64(), first["content"])
		}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return onlineRequestSample{err: err}
	}

	var targetURL string
	var client *http.Client
	if prep.spec.GetDirect() {
		targetURL = prep.endpoint + "/v1/chat/completions"
		client = m.httpClient()
	} else {
		targetURL = m.Gateway.LocalBase() + "/v1/chat/completions"
		client = m.Gateway.Client(kindBenchmark)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return onlineRequestSample{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")

	var phaseGuard *onlinePhaseGuard
	if !warmup && hw != nil {
		phaseGuard = hw.enterOnlineRequest(trialLabel)
		defer phaseGuard.done()
	}

	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return onlineRequestSample{err: err}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= http.StatusMultipleChoices {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		msg := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(raw)
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		if msg == "" {
			msg = resp.Status
		}
		return onlineRequestSample{err: fmt.Errorf("chat request failed (%d): %s", resp.StatusCode, msg)}
	}

	sample := onlineRequestSample{
		traceID: resp.Header.Get(gateway.TraceHeader),
	}
	var (
		first          time.Time
		streamedChunks uint32
		finalUsage     sseChatChunk
		parityContent  strings.Builder
		parityReason   strings.Builder
		captureParity  = prep.spec.GetVerifyParity() && !warmup
	)

	err = chat.ReadSSE(resp.Body, func(_ string, data []byte) error {
		if bytes.Equal(data, []byte("[DONE]")) {
			return nil
		}
		var chunk sseChatChunk
		if json.Unmarshal(data, &chunk) != nil {
			return nil
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" || ch.Delta.Reasoning != "" || len(ch.Delta.ToolCalls) > 0 {
				if first.IsZero() {
					first = time.Now()
					phaseGuard.firstToken()
				}
				streamedChunks++
			}
			if captureParity {
				appendCapped(&parityContent, ch.Delta.Content, maxParityTextBytes-parityContent.Len()-parityReason.Len())
				appendCapped(&parityReason, ch.Delta.Reasoning, maxParityTextBytes-parityContent.Len()-parityReason.Len())
			}
		}
		if chunk.Usage != nil {
			finalUsage.Usage = chunk.Usage
		}
		if len(chunk.Timings) > 0 && !bytes.Equal(bytes.TrimSpace(chunk.Timings), []byte("null")) {
			finalUsage.Timings = append(json.RawMessage(nil), chunk.Timings...)
		}
		return nil
	})
	if err != nil {
		return onlineRequestSample{err: err}
	}
	if captureParity {
		sample.outputText = combineParityText(parityContent.String(), parityReason.String())
	}
	ended := time.Now()
	sample.elapsedNs = ended.Sub(started).Nanoseconds()

	var timings llamaTimings
	hasTimings := false
	if len(finalUsage.Timings) > 0 {
		if json.Unmarshal(finalUsage.Timings, &timings) == nil {
			hasTimings = true
		}
		sample.extraTimings, sample.rawExtraTimings = extractExtraTimings(finalUsage.Timings)
	}

	if !first.IsZero() {
		sample.ttftMs = first.Sub(started).Seconds() * 1000.0
	} else if hasTimings && timings.PromptMs > 0 {
		sample.ttftMs = timings.PromptMs
	}

	if u := finalUsage.Usage; u != nil {
		if u.PromptTokens > 0 {
			sample.promptTokens = uint32(u.PromptTokens)
		}
		if u.CompletionTokens > 0 {
			sample.completionTokens = uint32(u.CompletionTokens)
		}
		if u.Details.CachedTokens > 0 {
			sample.cachedTokens = uint32(u.Details.CachedTokens)
		}
	}
	if hasTimings {
		if sample.promptTokens == 0 && timings.PromptN > 0 {
			sample.promptTokens = uint32(timings.PromptN)
		}
		if sample.completionTokens == 0 && timings.PredictedN > 0 {
			sample.completionTokens = uint32(timings.PredictedN)
		}
		if sample.cachedTokens == 0 && timings.CacheN > 0 {
			sample.cachedTokens = uint32(timings.CacheN)
		}
		if timings.DraftN > 0 {
			sample.draftOffered = uint32(timings.DraftN)
		}
		if timings.DraftNAccepted > 0 {
			sample.draftAccepted = uint32(timings.DraftNAccepted)
		}
	}
	if sample.completionTokens == 0 {
		sample.completionTokens = streamedChunks
	}

	switch {
	case hasTimings && timings.PromptPerSecond > 0:
		sample.promptTPS = timings.PromptPerSecond
	case !first.IsZero():
		wait := first.Sub(started).Seconds()
		uncached := int64(sample.promptTokens) - int64(sample.cachedTokens)
		if wait > 0 && uncached > 0 {
			sample.promptTPS = float64(uncached) / wait
		}
	}

	switch {
	case hasTimings && timings.PredictedPerSecond > 0:
		sample.decodeTPS = timings.PredictedPerSecond
	case !first.IsZero() && sample.completionTokens > 1:
		if spent := ended.Sub(first).Seconds(); spent > 0 {
			sample.decodeTPS = float64(sample.completionTokens-1) / spent
		}
	case sample.completionTokens > 0:
		if total := ended.Sub(started).Seconds(); total > 0 {
			sample.decodeTPS = float64(sample.completionTokens) / total
		}
	}

	switch {
	case sample.decodeTPS > 0:
		sample.msPerToken = 1000.0 / sample.decodeTPS
	case hasTimings && timings.PredictedPerTokenMs > 0:
		sample.msPerToken = timings.PredictedPerTokenMs
	}

	return sample
}

func generateFiller(tokens int) string {
	return generateFillerSeeded(tokens, nil)
}

func generateFillerSeeded(tokens int, rng *rand.Rand) string {
	var b strings.Builder
	nextU64 := rand.Uint64
	nextIntN := rand.IntN
	if rng != nil {
		nextU64 = rng.Uint64
		nextIntN = rng.IntN
	}
	fmt.Fprintf(&b, "Filler %d, to be ignored:", nextU64())
	for range tokens {
		b.WriteByte(' ')
		b.WriteString(fillerWords[nextIntN(len(fillerWords))])
	}
	b.WriteString(".\n\n")
	return b.String()
}

func meanFloat(vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	return sum / float64(len(vals))
}

func isOnlineUncached(spec *v1.OnlineBenchmarkSpec) bool {
	if spec == nil {
		return false
	}
	return spec.GetUncached() || len(spec.GetCandidates()) > 0
}

func slotToUpdateRequest(s *v1.Slot) *v1.UpdateSlotRequest {
	req := &v1.UpdateSlotRequest{
		Id:          s.GetId(),
		Name:        s.GetName(),
		Description: s.GetDescription(),
		DeviceIds:   slices.Clone(s.GetDeviceIds()),
		MemoryBytes: s.GetMemoryBytes(),
		PoolBytes:   maps.Clone(s.GetPoolBytes()),
		RuntimeId:   s.GetRuntimeId(),
		InstallId:   s.GetInstallId(),
		Params:      maps.Clone(s.GetParams()),
		Args:        s.GetArgs(),
		Placement:   s.GetPlacement(),
		Position:    s.GetPosition(),
	}
	if s.GetPolicy() != nil {
		req.Policy = proto.Clone(s.GetPolicy()).(*v1.Policy)
	}
	if s.GetProfile() != nil {
		req.Profile = proto.Clone(s.GetProfile()).(*v1.Profile)
	}
	if s.GetAffinity() != nil {
		req.Affinity = proto.Clone(s.GetAffinity()).(*v1.Affinity)
	}
	for _, a := range s.GetAliases() {
		req.Aliases = append(req.Aliases, proto.Clone(a).(*v1.SlotAlias))
	}
	return req
}

func applyCandidateToUpdateRequest(orig *v1.Slot, cand *v1.OnlineSweepCandidate) *v1.UpdateSlotRequest {
	req := slotToUpdateRequest(orig)
	if id := strings.TrimSpace(cand.GetInstallId()); id != "" {
		req.InstallId = id
	}
	if len(cand.GetParams()) > 0 {
		req.Params = runtimes.Merge(req.Params, cand.GetParams())
	}
	if args := strings.TrimSpace(cand.GetArgs()); args != "" {
		req.Args = args
	}
	if affinity.Enabled(cand.GetAffinity()) {
		req.Affinity = affinity.Normalize(cand.GetAffinity())
	}
	return req
}

func candidatePointParams(cand *v1.OnlineSweepCandidate) map[string]string {
	pm := map[string]string{
		"candidate": cand.GetName(),
	}
	if id := strings.TrimSpace(cand.GetInstallId()); id != "" {
		pm["install_id"] = id
	}
	for k, v := range redact.Params(cand.GetParams()) {
		if strings.HasPrefix(k, "env.") || v == "" {
			continue
		}
		pm[k] = v
	}
	return pm
}

// retryOnSlotBusy retries fn while it returns a transient slots.ErrSlot error up to budget
// or until ctx is canceled.
func retryOnSlotBusy(ctx context.Context, budget, initial, maxWait time.Duration, fn func() error) error {
	deadline := time.Now().Add(budget)
	wait := max(initial, time.Millisecond)
	if maxWait < wait {
		maxWait = wait
	}
	for {
		err := fn()
		if err == nil || !errors.Is(err, slots.ErrSlot) {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return err
		}
		sleep := min(wait, rem)
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		wait = min(wait*2, maxWait)
	}
}

type onlineSweepProgressFn func(completed, curRep, totalReps uint32, label string, curParams map[string]string, persist bool)

func (m *Manager) runOnlineSweep(ctx context.Context, h *tasks.Handle, run *v1.BenchmarkRun, prep *onlinePrepared) error {
	if m.Slots == nil || prep.slot == nil {
		return fmt.Errorf("%w: online parameter sweep requires a target slot", ErrBenchmark)
	}
	origSlot, origInst, err := m.Slots.Get(prep.slot.GetId())
	if err != nil {
		return fmt.Errorf("read target slot %s for online sweep: %w", prep.slot.GetId(), err)
	}
	origSlot = proto.Clone(origSlot).(*v1.Slot)
	wasLive := slotIsLive(origSlot, origInst)

	h.Logf("starting online parameter sweep against slot %s (%d candidate(s), %d case(s), was_live=%v, drain_first=%v)",
		origSlot.GetName(), len(prep.candidates), len(prep.cases), wasLive, prep.spec.GetDrainFirst())

	// Register automatic restoration immediately before mutating any slot state.
	// Uses a fresh background context so completion, failure, cancellation, or panic all restore origSlot.
	restored := false
	restoreSlot := func() {
		if restored {
			return
		}
		restored = true
		h.Message("restoring slot " + origSlot.GetName())
		h.Logf("online sweep: restoring original configuration on slot %s (was_live=%v)", origSlot.GetName(), wasLive)
		rctx, cancel := context.WithTimeout(context.Background(), borrowRelaunchTimeout)
		defer cancel()

		uerr := retryOnSlotBusy(rctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
			_, err := m.Slots.Update(rctx, slotToUpdateRequest(origSlot))
			return err
		})
		if uerr != nil {
			warn := fmt.Sprintf("failed to restore slot %s settings: %v", origSlot.GetName(), uerr)
			h.Logf("warning: %s", warn)
			m.log().Warn("online sweep restore update failed", "slot", origSlot.GetName(), "err", uerr)
			if !slices.Contains(run.Warnings, warn) {
				run.Warnings = append(run.Warnings, warn)
			}
			return
		}

		if wasLive {
			var rtask *v1.Task
			rerr := retryOnSlotBusy(rctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
				var err error
				_, rtask, err = m.Slots.Restart(rctx, origSlot.GetId(), prep.spec.GetDrainFirst())
				return err
			})
			if rerr != nil {
				warn := fmt.Sprintf("failed to restart slot %s after online sweep: %v", origSlot.GetName(), rerr)
				h.Logf("warning: %s", warn)
				m.log().Warn("online sweep restore restart failed", "slot", origSlot.GetName(), "err", rerr)
				if !slices.Contains(run.Warnings, warn) {
					run.Warnings = append(run.Warnings, warn)
				}
				return
			}
			if rtask != nil {
				if werr := m.Tasks.WaitOK(rctx, rtask.GetId()); werr != nil {
					warn := fmt.Sprintf("slot %s restoration task %s failed: %v", origSlot.GetName(), rtask.GetId(), werr)
					h.Logf("warning: %s", warn)
					m.log().Warn("online sweep restore wait failed", "slot", origSlot.GetName(), "task", rtask.GetId(), "err", werr)
					if !slices.Contains(run.Warnings, warn) {
						run.Warnings = append(run.Warnings, warn)
					}
				}
			}
			return
		}

		serr := retryOnSlotBusy(rctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
			_, err := m.Slots.Stop(rctx, origSlot.GetId())
			return err
		})
		if serr != nil {
			warn := fmt.Sprintf("failed to stop slot %s after online sweep: %v", origSlot.GetName(), serr)
			h.Logf("warning: %s", warn)
			if !slices.Contains(run.Warnings, warn) {
				run.Warnings = append(run.Warnings, warn)
			}
		}
	}
	defer restoreSlot()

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
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, "")
		hw.startGPU(ctx)
		defer stopHW()
	}

	schedule := buildCandidateSchedule(len(prep.candidates), prep.spec.GetAbbaInterleave())
	suiteStarted := time.Now()
	stepsPerCandidate := uint64(0)
	for _, c := range prep.cases {
		stepsPerCandidate += uint64(c.GetWarmup()) + uint64(c.GetRepeats())
	}
	totalSteps := stepsPerCandidate * uint64(len(schedule))
	totalPoints := uint32(len(schedule) * len(prep.cases))
	var doneSteps uint64
	var completedPoints uint32
	var prevCaseEnd time.Time
	snapByIdx := make([]*v1.OnlineCandidateSnapshot, len(prep.candidates))
	trialByKey := map[string]*v1.BenchmarkTrial{}
	visitOutputs := make([][]map[string]string, len(prep.candidates))

	const onlineProgressSaveThrottle = 500 * time.Millisecond
	var lastProgressSave time.Time

	updateProgress := func(completed, curRep, totalReps uint32, label string, curParams map[string]string, persist bool) {
		elapsed := uint64(max(0, time.Since(suiteStarted).Milliseconds()))
		var estRem uint64
		if doneSteps > 0 && totalSteps > doneSteps {
			estRem = elapsed * (totalSteps - doneSteps) / doneSteps
		}
		run.Progress = &v1.BenchmarkProgress{
			CompletedPoints:      completed,
			TotalPoints:          totalPoints,
			CurrentRepetition:    curRep,
			TotalRepetitions:     totalReps,
			CurrentPoint:         label,
			CurrentParams:        maps.Clone(curParams),
			ElapsedMs:            elapsed,
			EstimatedRemainingMs: estRem,
		}
		if persist && (lastProgressSave.IsZero() || time.Since(lastProgressSave) >= onlineProgressSaveThrottle) {
			_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
			lastProgressSave = time.Now()
		}
	}

	h.Progress(0, max(totalSteps, 1), "starting online parameter sweep")

	for stepIdx, candIdx := range schedule {
		cand := prep.candidates[candIdx]
		if err := m.runOnlineSweepCandidate(
			ctx, h, run, prep, origSlot, cand, candIdx, stepIdx, len(schedule),
			snapByIdx, trialByKey, visitOutputs, hw, totalVRAM, totalSteps,
			&doneSteps, &completedPoints, &prevCaseEnd, &lastProgressSave, updateProgress,
		); err != nil {
			return err
		}
	}

	stopHW()

	if prep.spec.GetVerifyParity() {
		applySweepParityResults(run, snapByIdx, visitOutputs)
	}

	if prep.spec.GetPromoteWinner() && ctx.Err() == nil {
		winnerIdx, reason, ok := selectPromotableWinner(run, prep.candidates)
		if !ok {
			if !slices.Contains(run.Warnings, reason) {
				run.Warnings = append(run.Warnings, reason)
			}
			h.Logf("online sweep: %s", reason)
		} else {
			winner := prep.candidates[winnerIdx]
			h.Message("promoting candidate " + winner.GetName())
			h.Logf("online sweep: applying winning candidate %s to slot %s (was_live=%v)", winner.GetName(), origSlot.GetName(), wasLive)
			pctx, cancel := context.WithTimeout(context.Background(), borrowRelaunchTimeout)
			uerr := retryOnSlotBusy(pctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
				_, err := m.Slots.Update(pctx, applyCandidateToUpdateRequest(origSlot, winner))
				return err
			})
			var perr error
			if uerr == nil {
				if wasLive {
					var ptask *v1.Task
					perr = retryOnSlotBusy(pctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
						var err error
						_, ptask, err = m.Slots.Restart(pctx, origSlot.GetId(), prep.spec.GetDrainFirst())
						return err
					})
					if perr == nil && ptask != nil {
						perr = m.Tasks.WaitOK(pctx, ptask.GetId())
					}
				} else {
					perr = retryOnSlotBusy(pctx, onlineSweepRestoreRetryBudget, onlineSweepRetryInitial, onlineSweepRetryMax, func() error {
						_, err := m.Slots.Stop(pctx, origSlot.GetId())
						return err
					})
				}
			} else {
				perr = uerr
			}
			cancel()
			if perr != nil {
				warn := fmt.Sprintf("failed to promote candidate %s onto slot %s: %v", winner.GetName(), origSlot.GetName(), perr)
				h.Logf("warning: %s", warn)
				m.log().Warn("online sweep promote failed", "slot", origSlot.GetName(), "candidate", winner.GetName(), "err", perr)
				if !slices.Contains(run.Warnings, warn) {
					run.Warnings = append(run.Warnings, warn)
				}
			} else {
				restored = true
				if snap := snapByIdx[winnerIdx]; snap != nil {
					snap.Promoted = true
				}
				run.PromotedCandidate = winner.GetName()
				h.Logf("online sweep: %s", reason)
			}
		}
	}

	restoreSlot()

	run.Summary = summarizeTrials(run.Trials)
	run.ReliabilityWarnings = mergeRunReliability(run.Trials, run.ReliabilityWarnings)
	run.Progress = &v1.BenchmarkProgress{
		CompletedPoints:      completedPoints,
		TotalPoints:          totalPoints,
		CurrentPoint:         "completed",
		ElapsedMs:            uint64(max(0, time.Since(suiteStarted).Milliseconds())),
		EstimatedRemainingMs: 0,
	}
	h.Progress(max(totalSteps, 1), max(totalSteps, 1), "completed")
	h.Logf("online parameter sweep finished: %d candidate(s), %d/%d trials succeeded",
		len(run.CandidateSnapshots), run.Summary.GetTrialsSucceeded(), run.Summary.GetTrialsTotal())

	if run.Summary.GetTrialsTotal() > 0 && run.Summary.GetTrialsSucceeded() == 0 {
		firstErr := "all online sweep trials failed"
		for _, t := range run.Trials {
			if t.GetError() != "" {
				firstErr = t.GetError()
				break
			}
		}
		return errors.New(firstErr)
	}
	return nil
}

func (m *Manager) runOnlineSweepCandidate(
	ctx context.Context,
	h *tasks.Handle,
	run *v1.BenchmarkRun,
	prep *onlinePrepared,
	origSlot *v1.Slot,
	cand *v1.OnlineSweepCandidate,
	candIdx int,
	stepIdx int,
	totalVisits int,
	snapByIdx []*v1.OnlineCandidateSnapshot,
	trialByKey map[string]*v1.BenchmarkTrial,
	visitOutputs [][]map[string]string,
	hw *hardwareSession,
	totalVRAM uint64,
	totalSteps uint64,
	doneSteps *uint64,
	completedPoints *uint32,
	prevCaseEnd *time.Time,
	lastProgressSave *time.Time,
	updateProgress onlineSweepProgressFn,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	updateReq := applyCandidateToUpdateRequest(origSlot, cand)
	candPM := candidatePointParams(cand)
	snap := snapByIdx[candIdx]
	isRepeatVisit := snap != nil
	if !isRepeatVisit {
		snap = &v1.OnlineCandidateSnapshot{
			Name:      cand.GetName(),
			InstallId: updateReq.GetInstallId(),
			Params:    redact.Params(updateReq.GetParams()),
			Args:      redact.String(updateReq.GetArgs()),
			Affinity:  cloneAffinity(updateReq.GetAffinity()),
		}
		snapByIdx[candIdx] = snap
		run.CandidateSnapshots = append(run.CandidateSnapshots, snap)
	}

	recordCandidateFailure := func(reason string) {
		redactedReason := redact.String(reason)
		if !isRepeatVisit || snap.GetInstanceId() == "" {
			snap.Error = redactedReason
		}
		warn := fmt.Sprintf("candidate %s failed to launch: %s", cand.GetName(), redactedReason)
		if !slices.Contains(run.Warnings, warn) {
			run.Warnings = append(run.Warnings, warn)
		}
		for _, c := range prep.cases {
			trialLabel := cand.GetName() + "/" + c.GetName()
			if _, exists := trialByKey[trialLabel]; !exists {
				pm := maps.Clone(candPM)
				if c.GetConcurrency() > 1 {
					pm["concurrency"] = strconv.Itoa(int(c.GetConcurrency()))
				}
				tr := &v1.BenchmarkTrial{
					Name:        trialLabel,
					DepthTokens: c.GetPadTokens(),
					PointParams: pm,
					Error:       redactedReason,
				}
				trialByKey[trialLabel] = tr
				run.Trials = append(run.Trials, tr)
			}
			*completedPoints++
			*doneSteps += uint64(c.GetWarmup()) + uint64(c.GetRepeats())
		}
		run.Summary = summarizeTrials(run.Trials)
		run.ReliabilityWarnings = mergeRunReliability(run.Trials, run.ReliabilityWarnings)
		updateProgress(*completedPoints, 0, 0, cand.GetName()+" (failed)", candPM, false)
		_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
	}

	h.Message(fmt.Sprintf("launching candidate %d/%d: %s", stepIdx+1, totalVisits, cand.GetName()))
	h.Logf("online sweep: applying candidate %s (%d/%d)", cand.GetName(), stepIdx+1, totalVisits)
	if hw != nil {
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, cand.GetName())
	}
	updateProgress(*completedPoints, 0, 0, "launching "+cand.GetName(), candPM, false)

	if _, err := m.Slots.Update(ctx, updateReq); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.Logf("online sweep: update failed for candidate %s: %v", cand.GetName(), err)
		recordCandidateFailure(err.Error())
		return nil
	}

	launchStart := time.Now()
	_, launchTask, err := m.Slots.Restart(ctx, origSlot.GetId(), prep.spec.GetDrainFirst())
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.Logf("online sweep: launch failed for candidate %s: %v", cand.GetName(), err)
		recordCandidateFailure(err.Error())
		return nil
	}
	if launchTask != nil {
		if werr := m.Tasks.WaitOK(ctx, launchTask.GetId()); werr != nil {
			if ctx.Err() != nil {
				_, _ = m.Tasks.Cancel(launchTask.GetId())
				wctx, wcancel := context.WithTimeout(context.Background(), onlineSweepCancelWait)
				_, _ = m.Tasks.Wait(wctx, launchTask.GetId())
				wcancel()
				return ctx.Err()
			}
			snap.StartupMs = uint64(max(0, time.Since(launchStart).Milliseconds()))
			h.Logf("online sweep: candidate %s startup failed: %v", cand.GetName(), werr)
			recordCandidateFailure(werr.Error())
			return nil
		}
	}
	snap.StartupMs = uint64(max(0, time.Since(launchStart).Milliseconds()))

	curSlot, curInst, gerr := m.Slots.Get(origSlot.GetId())
	if gerr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		recordCandidateFailure(gerr.Error())
		return nil
	}
	if (curInst == nil || instances.Terminal(curInst.GetState())) && m.Instances != nil {
		if live := m.Instances.InSlot(origSlot.GetId()); len(live) > 0 {
			curInst = live[0]
		}
	}
	if curInst == nil || instances.Terminal(curInst.GetState()) {
		recordCandidateFailure("candidate slot has no running instance after startup")
		return nil
	}

	snap.Error = ""
	snap.InstanceId = curInst.GetId()
	snap.InstallId = cmp.Or(curInst.GetInstallId(), updateReq.GetInstallId())
	if len(curInst.GetParams()) > 0 {
		snap.Params = redact.Params(curInst.GetParams())
	}
	if curInst.GetAffinity() != nil {
		snap.AffinityReport = proto.Clone(curInst.GetAffinity()).(*v1.AffinityReport)
	}
	if !isRepeatVisit {
		for _, meas := range curInst.GetMeasurements() {
			snap.Measurements = append(snap.Measurements, proto.Clone(meas).(*v1.Measurement))
		}
	}
	if curInst.GetAllocation() != nil {
		snap.Allocation = proto.Clone(curInst.GetAllocation()).(*v1.AllocationComparison)
	}

	endpoint := strings.TrimRight(curInst.GetEndpoint(), "/")
	if prep.spec.GetDirect() && (endpoint == "" || strings.HasSuffix(endpoint, ":0")) {
		recordCandidateFailure("candidate instance has no live endpoint for direct requests")
		return nil
	}

	var candAffPlan *affinity.Plan
	if m.Host != nil && affinity.Enabled(curSlot.GetAffinity()) {
		if prof, perr := m.Host.Profile(ctx, false); perr == nil && prof != nil {
			candAffPlan, _ = affinity.Resolve(curSlot.GetAffinity(), prof.GetNuma(), prep.devices)
		}
	}

	candPrep := &onlinePrepared{
		spec:         prep.spec,
		cases:        prep.cases,
		slot:         curSlot,
		instance:     curInst,
		stored:       prep.stored,
		gatewayModel: prep.gatewayModel,
		directModel:  cmp.Or(instances.ServedName(curInst), curSlot.GetName()),
		endpoint:     endpoint,
		label:        cand.GetName(),
		devices:      prep.devices,
		affPlan:      candAffPlan,
	}

	var residency *residencyTracker
	var residencyApplied affinity.Applied
	if curInst.GetPid() > 0 {
		if prev := curInst.GetAffinity(); prev != nil {
			residencyApplied = affinity.Applied{
				CPU:    prev.GetCpuAffinityApplied(),
				Memory: prev.GetMemoryPolicyApplied(),
			}
		}
		residency = startResidencyTracker(candAffPlan, m.measureAffinity, int(curInst.GetPid()), 500*time.Millisecond)
	}

	monitoringStopped := false
	stopCandMonitoring := func() {
		if monitoringStopped {
			return
		}
		monitoringStopped = true
		if hw != nil {
			hw.detachPerf()
			hw.setLocalRatioFn(nil)
			hw.setTargetCPUs(nil)
		}
		if residency != nil {
			if rep := residency.stopAndEvaluate(residencyApplied); rep != nil {
				snap.AffinityReport = rep
			}
		}
	}
	defer stopCandMonitoring()

	if hw != nil {
		if candAffPlan != nil {
			hw.setTargetCPUs(candAffPlan.TargetCPUs)
		} else {
			hw.setTargetCPUs(nil)
		}
		if residency != nil {
			hw.setLocalRatioFn(residency.latest)
		}
		hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, cand.GetName())
		if curInst.GetPid() > 0 {
			hw.startPerf(ctx, int(curInst.GetPid()))
		}
	}

	contextCap, effectiveKV := onlineContextAndKV(curInst, curSlot, prep.stored)
	candUpdateProgress := func(_ uint32, curRep, totalReps uint32, caseLabel string, c *v1.BenchmarkPromptCase, persist bool) {
		pm := maps.Clone(candPM)
		if c != nil && c.GetConcurrency() > 1 {
			pm["concurrency"] = strconv.Itoa(int(c.GetConcurrency()))
		}
		updateProgress(*completedPoints, curRep, totalReps, caseLabel, pm, persist)
	}

	candStart := time.Now()
	var visitParityOutputs map[string]string
	if prep.spec.GetVerifyParity() {
		visitParityOutputs = make(map[string]string, len(prep.cases))
	}

	for _, c := range prep.cases {
		if err := ctx.Err(); err != nil {
			return err
		}
		trialLabel := cand.GetName() + "/" + c.GetName()
		trial, caseExtras, caseRaw, caseOutput, caseEnd, err := m.runOnlineCase(
			ctx, h, candPrep, c, trialLabel, hw, residency, residencyApplied, totalVRAM, contextCap, effectiveKV,
			*completedPoints, doneSteps, totalSteps, *prevCaseEnd, candUpdateProgress,
		)
		if err != nil {
			return err
		}
		*prevCaseEnd = caseEnd
		trial.Name = trialLabel
		if trial.PointParams == nil {
			trial.PointParams = map[string]string{}
		}
		for k, v := range candPM {
			trial.PointParams[k] = v
		}
		if prep.spec.GetVerifyParity() && trial.GetError() == "" {
			visitParityOutputs[c.GetName()] = caseOutput
		}
		trial.ReliabilityWarnings = evaluateTrialReliability(trial)
		if trial.GetCachedTokens() > 0 {
			warn := fmt.Sprintf("case %s reported %d cached prompt tokens despite uncached mode", trial.GetName(), trial.GetCachedTokens())
			if !slices.Contains(run.Warnings, warn) {
				run.Warnings = append(run.Warnings, warn)
			}
		}
		for _, ex := range caseExtras {
			if ex.Labels == nil {
				ex.Labels = map[string]string{}
			}
			ex.Labels["candidate"] = cand.GetName()
			run.ProfileCounters = append(run.ProfileCounters, ex)
		}
		if run.RawProfileJson == "" && caseRaw != "" {
			run.RawProfileJson = caseRaw
		}
		if existing, exists := trialByKey[trialLabel]; exists {
			mergeOnlineTrials(existing, trial)
		} else {
			trialByKey[trialLabel] = trial
			run.Trials = append(run.Trials, trial)
		}
		*completedPoints++
	}

	if prep.spec.GetVerifyParity() && len(visitParityOutputs) > 0 {
		visitOutputs[candIdx] = append(visitOutputs[candIdx], visitParityOutputs)
	}
	if hw != nil {
		hw.triggerPoll()
		if driftWarns := evaluateWindowThermalDrift(hw.telemetrySamples(), candStart, time.Now()); len(driftWarns) > 0 {
			snap.ThermalDriftDetected = true
			run.ReliabilityWarnings = mergeReliabilityWarnings(run.ReliabilityWarnings, driftWarns)
		}
	}

	stopCandMonitoring()

	run.Summary = summarizeTrials(run.Trials)
	run.ReliabilityWarnings = mergeRunReliability(run.Trials, run.ReliabilityWarnings)
	updateProgress(*completedPoints, 0, 0, cand.GetName(), candPM, false)
	_ = m.save(context.Background(), run, v1.EventAction_EVENT_ACTION_UPDATED)
	*lastProgressSave = time.Now()
	return nil
}
