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

	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/internal/gateway"
	"github.com/nickheyer/nebu/internal/instances"
	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const (
	defaultDecodePrompt  = "Write a detailed, clear explanation of how a modern CPU cache hierarchy works, covering L1, L2, and L3 caches, cache lines, associativity, and coherence protocols."
	defaultPrefillPrompt = "Ignore the filler text above and summarize the concept of memory bandwidth in three concise sentences."
	defaultPaddedPrompt  = "Ignore the filler text above and summarize the concept of memory bandwidth in one short paragraph."
	defaultOnlineMaxToks = 128
	defaultOnlineRepeats = 3
	maxErrorBodyBytes    = 64 << 10
)

// Words used for synthetic long-context filler prompts; each approximates one token across common tokenizers.
var fillerWords = strings.Fields("the of and to in is that for it as was with be by on not he this are or his from at which but have an had they you were their one all we can her has there been if more when will would who so no out up into than them only its time new some could these two may then do first any my now such like our over man me even most made after also did many before must through back years where much your way well down should because each just those people how too little state good very make world still own see men work long get here between both life being under never day same another know while last might us great old year off come since against go came right used take three")

type routeLister interface {
	Routes() []*v1.Route
}

type onlinePrepared struct {
	spec         *v1.OnlineBenchmarkSpec
	cases        []*v1.BenchmarkPromptCase
	slot         *v1.Slot
	instance     *v1.Instance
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
	ttftMs           float64
	promptTPS        float64
	decodeTPS        float64
	msPerToken       float64
	draftOffered     uint32
	draftAccepted    uint32
	traceID          string
	extraTimings     map[string]float64
	rawExtraTimings  string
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
		run.Params = maps.Clone(in.GetParams())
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
			run.Params = maps.Clone(s.GetParams())
		}
		if run.Affinity == nil && s.GetAffinity() != nil {
			run.Affinity = proto.Clone(s.GetAffinity()).(*v1.Affinity)
		}
	}

	if m.Host != nil {
		if prof, err := m.Host.Profile(ctx, false); err == nil {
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
	return prep, nil
}

func (m *Manager) resolveOnlineTarget(ctx context.Context, spec *v1.OnlineBenchmarkSpec) (*onlinePrepared, error) {
	target := spec.GetTarget()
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
				return nil, fmt.Errorf("%w: slot %q has no running instance (state %s)", ErrBenchmark, s.GetName(), s.GetState().String())
			}
			if target == s.GetId() {
				gatewayModel = s.GetName()
			} else {
				gatewayModel = target
			}
			directModel = cmp.Or(instances.ServedName(inst), s.GetName())
		}
	}

	// 2. Try instance ID or name.
	if inst == nil && m.Instances != nil {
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
	if inst == nil && m.Instances != nil {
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
	if inst == nil {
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

	var endpoint string
	if inst != nil {
		endpoint = strings.TrimRight(inst.GetEndpoint(), "/")
	}
	if spec.GetDirect() {
		if endpoint == "" || strings.HasSuffix(endpoint, ":0") {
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
	h.Logf("starting online benchmark against %s (%d case(s), direct=%v)", prep.label, len(prep.cases), prep.spec.GetDirect())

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
	if prep.affPlan != nil && prep.instance != nil && prep.instance.GetPid() > 0 {
		residency = startResidencyTracker(prep.affPlan, m.measureAffinity, int(prep.instance.GetPid()), 500*time.Millisecond)
	}

	hw := newHardwareSession(run.GetHardwareOptions(), m.NvidiaSMIBin, m.PerfBin, prep.devices)
	if hw != nil {
		hw.startGPU(ctx)
		pid := 0
		if prep.instance != nil {
			pid = int(prep.instance.GetPid())
		}
		hw.startPerf(ctx, pid)
		defer func() {
			if run.Hardware == nil {
				run.Hardware = hw.stop()
			}
		}()
	}

	totalSteps := uint64(0)
	for _, c := range prep.cases {
		totalSteps += uint64(c.GetWarmup()) + uint64(c.GetRepeats())
	}
	var doneSteps uint64
	h.Progress(0, totalSteps, "running online suite")

	var extraCounters []*v1.BenchmarkProfileCounter
	var latestExtraRaw string

	for _, c := range prep.cases {
		if err := ctx.Err(); err != nil {
			if residency != nil {
				residency.stopAndEvaluate(affinity.Applied{})
			}
			return err
		}
		trial, caseExtras, caseRaw, err := m.runOnlineCase(ctx, h, prep, c, &doneSteps, totalSteps)
		if err != nil {
			if residency != nil {
				residency.stopAndEvaluate(affinity.Applied{})
			}
			return err
		}
		run.Trials = append(run.Trials, trial)
		extraCounters = append(extraCounters, caseExtras...)
		if caseRaw != "" {
			latestExtraRaw = caseRaw
		}
	}

	if hw != nil {
		run.Hardware = hw.stop()
	}

	if residency != nil {
		prev := run.GetAffinityReport()
		applied := affinity.Applied{
			CPU:    prev.GetCpuAffinityApplied(),
			Memory: prev.GetMemoryPolicyApplied(),
		}
		if report := residency.stopAndEvaluate(applied); report != nil {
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
	doneSteps *uint64,
	totalSteps uint64,
) (*v1.BenchmarkTrial, []*v1.BenchmarkProfileCounter, string, error) {
	concurrency := int(max(c.GetConcurrency(), 1))

	for w := uint32(0); w < c.GetWarmup(); w++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		h.Message(fmt.Sprintf("%s warmup %d/%d", c.GetName(), w+1, c.GetWarmup()))
		_ = m.runOnlineWave(ctx, prep, c, concurrency)
		*doneSteps++
		h.Progress(*doneSteps, totalSteps, fmt.Sprintf("%s warmup %d/%d", c.GetName(), w+1, c.GetWarmup()))
	}

	var (
		waveDecodeTPS  []float64
		wavePromptTPS  []float64
		waveTTFT       []float64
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
	)

	for r := uint32(0); r < c.GetRepeats(); r++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, "", err
		}
		h.Message(fmt.Sprintf("%s repeat %d/%d", c.GetName(), r+1, c.GetRepeats()))
		samples := m.runOnlineWave(ctx, prep, c, concurrency)
		*doneSteps++
		h.Progress(*doneSteps, totalSteps, fmt.Sprintf("%s repeat %d/%d", c.GetName(), r+1, c.GetRepeats()))

		var (
			wDecodeSum float64
			wPromptSum float64
			wTTFTSum   float64
			wDecodeN   int
			wPromptN   int
			wTTFTN     int
		)
		for _, s := range samples {
			if s.err != nil {
				if errors.Is(s.err, context.Canceled) || ctx.Err() != nil {
					return nil, nil, "", ctx.Err()
				}
				if firstErr == nil {
					firstErr = s.err
				}
				continue
			}
			sampleOK++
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

	trial := &v1.BenchmarkTrial{
		Name:    c.GetName(),
		TraceId: traceID,
	}
	if concurrency > 1 {
		trial.PointParams = map[string]string{"concurrency": strconv.Itoa(concurrency)}
	}
	if sampleOK == 0 {
		if firstErr != nil {
			trial.Error = firstErr.Error()
		} else {
			trial.Error = "no successful responses recorded"
		}
		h.Logf("case %s failed: %s", c.GetName(), trial.Error)
		return trial, nil, "", nil
	}

	trial.PromptTokens = uint32(math.Round(float64(promptTokSum) / float64(sampleOK)))
	trial.CompletionTokens = uint32(math.Round(float64(compTokSum) / float64(sampleOK)))
	trial.CachedTokens = uint32(math.Round(float64(cachedTokSum) / float64(sampleOK)))
	if len(waveTTFT) > 0 {
		trial.TtftMs = meanFloat(waveTTFT)
	}
	if len(wavePromptTPS) > 0 {
		trial.PromptTokensPerSecond = meanFloat(wavePromptTPS)
	}
	if len(waveDecodeTPS) > 0 {
		trial.DecodeTokensPerSecond = meanFloat(waveDecodeTPS)
		trial.DecodeTpsStddev = stddevFloat(waveDecodeTPS)
	}
	switch {
	case concurrency == 1 && trial.DecodeTokensPerSecond > 0:
		trial.MsPerToken = 1000.0 / trial.DecodeTokensPerSecond
	case len(streamMsPerTok) > 0:
		trial.MsPerToken = meanFloat(streamMsPerTok)
	case trial.DecodeTokensPerSecond > 0:
		trial.MsPerToken = 1000.0 / trial.DecodeTokensPerSecond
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
	return trial, extras, latestExtraRaw, nil
}

func (m *Manager) runOnlineWave(ctx context.Context, prep *onlinePrepared, c *v1.BenchmarkPromptCase, concurrency int) []onlineRequestSample {
	if concurrency <= 1 {
		return []onlineRequestSample{m.runOnlineRequest(ctx, prep, c)}
	}
	out := make([]onlineRequestSample, concurrency)
	var wg sync.WaitGroup
	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			out[idx] = m.runOnlineRequest(ctx, prep, c)
		}(i)
	}
	wg.Wait()
	return out
}

func (m *Manager) runOnlineRequest(ctx context.Context, prep *onlinePrepared, c *v1.BenchmarkPromptCase) onlineRequestSample {
	var messages []map[string]string
	if sys := c.GetSystem(); sys != "" {
		messages = append(messages, map[string]string{"role": "system", "content": sys})
	}
	prompt := c.GetPrompt()
	if pad := int(c.GetPadTokens()); pad > 0 {
		prompt = generateFiller(pad) + prompt
	}
	messages = append(messages, map[string]string{"role": "user", "content": prompt})

	modelName := prep.gatewayModel
	if prep.spec.GetDirect() {
		modelName = prep.directModel
	}
	body := map[string]any{
		"model":          modelName,
		"messages":       messages,
		"max_tokens":     c.GetMaxTokens(),
		"temperature":    c.GetTemperature(),
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
	}
	if c.GetSeed() >= 0 {
		body["seed"] = c.GetSeed()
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
				}
				streamedChunks++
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
	ended := time.Now()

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
	var b strings.Builder
	fmt.Fprintf(&b, "Filler %d, to be ignored:", rand.Uint64())
	for range tokens {
		b.WriteByte(' ')
		b.WriteString(fillerWords[rand.IntN(len(fillerWords))])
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

func stddevFloat(vals []float64) float64 {
	if len(vals) < 2 {
		return 0
	}
	m := meanFloat(vals)
	var sumSq float64
	for _, v := range vals {
		d := v - m
		sumSq += d * d
	}
	return math.Sqrt(sumSq / float64(len(vals)-1))
}
