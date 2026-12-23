package bench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	defaultSampleInterval = 500 * time.Millisecond
	minSampleInterval     = 50 * time.Millisecond
	nvidiaPollTimeout     = 5 * time.Second
	maxTelemetrySamples   = 50000
	perfEvents            = "cycles,instructions,cache-misses,LLC-load-misses"
	perfUserEvents        = "cycles:u,instructions:u,cache-misses:u,LLC-load-misses:u"
)

var (
	nvidiaBasicArgs = []string{
		"--query-gpu=utilization.gpu,utilization.memory,memory.used,power.draw",
		"--format=csv,noheader,nounits",
	}
	nvidiaExtendedArgs = []string{
		"--query-gpu=index,uuid,utilization.gpu,utilization.memory,memory.used,power.draw,clocks.current.sm,clocks.current.memory,pstate,temperature.gpu,pcie.link.gen.current,pcie.link.width.current",
		"--format=csv,noheader,nounits",
	}
	nvidiaDmonArgs = []string{
		"dmon", "-s", "t", "-c", "1",
	}
)

type gpuPoller interface {
	source() string
	poll() ([]gpuSampleRow, []string)
	pcieStatus() (source, unavailableReason string)
	close()
}

// hardwareSession coordinates opt-in GPU, CPU, and Linux perf samplers with phase attribution
// and bounded timeseries persistence for one benchmark run.
type hardwareSession struct {
	opts       *v1.BenchmarkHardwareOptions
	nvidiaBin  string
	perfBin    string
	gpuIDs         []string
	gpuIndices     []string
	indexToID      map[uint32]string
	totalVRAMBytes uint64

	stateMu        sync.Mutex
	host           *host.Prober
	localRatioFn   func() (uint64, float64)
	targetCPUs     []uint32
	perfSampled    bool
	perfAccum      map[string]float64
	perfUnavailMsg string
	perfWarnings   []string

	startedAt time.Time
	gpu       *gpuSampler
	perf      *perfHandle
	cpu       *cpuMeter
	cpuCancel context.CancelFunc
	cpuWG     sync.WaitGroup
	pollNow   chan struct{}

	phaseMu         sync.Mutex
	curPhase        v1.BenchmarkPhase
	curTrial        string
	inFlightPrefill int
	inFlightDecode  int
	spans           []*v1.BenchmarkPhaseSpan
	samples         []*v1.BenchmarkTelemetrySample
	sampleCapWarned bool
	pcieSeen        bool
	autoExitLoading bool
	autoComputeTo   v1.BenchmarkPhase

	warningsMu sync.Mutex
	warnings   []string

	pcieFallbackReason string
	nvmlInitErr        string
}

func newHardwareSession(opts *v1.BenchmarkHardwareOptions, nvidiaBin, perfBin string, devices []*v1.Device) *hardwareSession {
	if opts == nil || (!opts.GetSampleGpu() && !opts.GetSamplePerf()) {
		return nil
	}
	var gpuIDs, gpuIndices []string
	indexToID := map[uint32]string{}
	for _, d := range devices {
		if d.GetVendor() != "nvidia" {
			continue
		}
		if d.GetId() != "" {
			gpuIDs = append(gpuIDs, d.GetId())
		}
		if idxStr := strings.TrimSpace(d.GetFacts()["index"]); idxStr != "" {
			gpuIndices = append(gpuIndices, idxStr)
			if idx, err := strconv.ParseUint(idxStr, 10, 32); err == nil && d.GetId() != "" {
				indexToID[uint32(idx)] = d.GetId()
			}
		}
	}
	return &hardwareSession{
		opts:           opts,
		nvidiaBin:      nvidiaBin,
		perfBin:        perfBin,
		gpuIDs:         gpuIDs,
		gpuIndices:     gpuIndices,
		indexToID:      indexToID,
		totalVRAMBytes: targetVRAMBytes(devices),
		startedAt:      time.Now(),
		pollNow:        make(chan struct{}, 1),
	}
}

func targetVRAMBytes(devices []*v1.Device) uint64 {
	var total uint64
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU || d.GetKind() == v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			total += d.GetMemoryTotalBytes()
		}
	}
	return total
}

func (s *hardwareSession) setHost(h *host.Prober) {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	s.host = h
	s.stateMu.Unlock()
}

func (s *hardwareSession) setLocalRatioFn(fn func() (uint64, float64)) {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	s.localRatioFn = fn
	s.stateMu.Unlock()
}

func (s *hardwareSession) setTargetCPUs(cpus []uint32) {
	if s == nil {
		return
	}
	cp := append([]uint32(nil), cpus...)
	s.stateMu.Lock()
	s.targetCPUs = cp
	cpu := s.cpu
	s.stateMu.Unlock()
	if cpu != nil {
		cpu.setTargetCPUs(cp)
	}
}

func (s *hardwareSession) setAutoExitLoading(computePhase v1.BenchmarkPhase) {
	if s == nil {
		return
	}
	s.phaseMu.Lock()
	s.autoExitLoading = true
	s.autoComputeTo = computePhase
	s.phaseMu.Unlock()
}

func (s *hardwareSession) sampleInterval() time.Duration {
	interval := defaultSampleInterval
	if s != nil && s.opts.GetSampleIntervalMs() > 0 {
		interval = max(time.Duration(s.opts.GetSampleIntervalMs())*time.Millisecond, minSampleInterval)
	}
	return interval
}

func (s *hardwareSession) startGPU(ctx context.Context) {
	if s == nil || !s.opts.GetSampleGpu() {
		return
	}
	interval := s.sampleInterval()
	s.stateMu.Lock()
	if s.cpu == nil {
		s.cpu = newCPUMeter(0, s.targetCPUs)
	}
	s.stateMu.Unlock()

	// Prefer native NVML via purego when no custom nvidia-smi binary override is configured.
	if s.nvidiaBin == "" {
		poller, err := openNVMLPoller(s.gpuIDs)
		if err == nil {
			g := startNVMLGPUSampler(ctx, poller, interval, s.pollNow, s.onGPUPoll)
			s.stateMu.Lock()
			s.gpu = g
			s.stateMu.Unlock()
			return
		}
		s.nvmlInitErr = err.Error()
	}

	binName := cmp.Or(s.nvidiaBin, "nvidia-smi")
	binPath, err := exec.LookPath(binName)
	if err != nil {
		msg := fmt.Sprintf("GPU sampling unavailable: %s not found in PATH", binName)
		s.addWarning(msg)
		s.pcieFallbackReason = msg
		if s.nvmlInitErr != "" {
			s.pcieFallbackReason = fmt.Sprintf("NVML unavailable (%s) and %s not found in PATH", s.nvmlInitErr, binName)
		}
		return
	}
	g := startGPUSampler(ctx, binPath, s.gpuIDs, s.gpuIndices, s.indexToID, s.nvmlInitErr, interval, s.pollNow, s.onGPUPoll)
	s.stateMu.Lock()
	s.gpu = g
	s.stateMu.Unlock()
}

func (s *hardwareSession) startPerf(ctx context.Context, pid int) {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	if s.cpu == nil {
		s.cpu = newCPUMeter(pid, s.targetCPUs)
	} else if pid > 0 {
		s.cpu.setPID(pid)
	}
	s.stateMu.Unlock()
	if !s.opts.GetSamplePerf() {
		return
	}
	s.detachPerf()
	ph := startPerf(ctx, s.perfBin, pid)
	s.stateMu.Lock()
	s.perf = ph
	needCPULoop := s.gpu == nil && s.cpuCancel == nil
	var cctx context.Context
	if needCPULoop {
		var cancel context.CancelFunc
		cctx, cancel = context.WithCancel(ctx)
		s.cpuCancel = cancel
	}
	s.stateMu.Unlock()

	// If GPU sampling is disabled, drive a lightweight CPU/perf timeseries loop so CPU-only
	// runs still persist timeseries samples and phase-separated perf counters.
	if needCPULoop {
		interval := s.sampleInterval()
		s.cpuWG.Add(1)
		go func() {
			defer s.cpuWG.Done()
			s.recordSample(nil, s.sampleCPU())
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-cctx.Done():
					return
				case <-s.pollNow:
					s.recordSample(nil, s.sampleCPU())
				case <-ticker.C:
					s.recordSample(nil, s.sampleCPU())
				}
			}
		}()
	}
}

// detachPerf stops any active per-process perf handle and folds its counters into the session totals.
func (s *hardwareSession) detachPerf() {
	if s == nil {
		return
	}
	s.stateMu.Lock()
	ph := s.perf
	s.perf = nil
	s.stateMu.Unlock()
	if ph == nil {
		return
	}
	tmp := &v1.BenchmarkHardwareSummary{}
	ph.stop(tmp)
	s.mergePerfSummary(tmp)
}

func (s *hardwareSession) mergePerfSummary(tmp *v1.BenchmarkHardwareSummary) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if tmp.GetPerfSampled() {
		s.perfSampled = true
		if s.perfAccum == nil {
			s.perfAccum = map[string]float64{}
		}
		for k, v := range tmp.GetPerfCounters() {
			if k == "ipc" {
				continue
			}
			s.perfAccum[k] += v
		}
	} else if !s.perfSampled && tmp.GetPerfUnavailableReason() != "" && s.perfUnavailMsg == "" {
		s.perfUnavailMsg = tmp.GetPerfUnavailableReason()
	}
	for _, w := range tmp.GetWarnings() {
		if !slices.Contains(s.perfWarnings, w) {
			s.perfWarnings = append(s.perfWarnings, w)
		}
	}
}

func (s *hardwareSession) sampleCPU() *v1.CpuTelemetrySample {
	if s == nil {
		return nil
	}
	s.stateMu.Lock()
	cpu := s.cpu
	perf := s.perf
	localRatioFn := s.localRatioFn
	s.stateMu.Unlock()
	if cpu == nil {
		return nil
	}
	return cpu.sample(perf, localRatioFn)
}

func (s *hardwareSession) onGPUPoll(rows []gpuSampleRow) {
	if s == nil {
		return
	}
	// If offline stderr was quiet, detect compute onset once GPU utilization rises out of idle load.
	s.phaseMu.Lock()
	for _, r := range rows {
		if r.hasPCIeTx || r.hasPCIeRx {
			s.pcieSeen = true
		}
	}
	if s.autoExitLoading && s.curPhase == v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING && s.autoComputeTo != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
		for _, r := range rows {
			if r.hasGPUUtil && r.gpuUtil >= 10.0 {
				s.setPhaseLocked(s.autoComputeTo, s.curTrial)
				break
			}
		}
	}
	s.phaseMu.Unlock()

	s.stateMu.Lock()
	hostProber := s.host
	s.stateMu.Unlock()
	if hostProber != nil {
		for _, r := range rows {
			if r.deviceID != "" && (r.pcieGen > 0 || r.pcieWidth > 0) {
				hostProber.RecordPCIePeak(r.deviceID, r.pcieGen, r.pcieWidth)
			}
		}
	}
	s.recordSample(rows, s.sampleCPU())
}

// setPhase records a phase transition, closes the prior span, opens a new span, and triggers an immediate poll.
func (s *hardwareSession) setPhase(phase v1.BenchmarkPhase, trialName string) {
	if s == nil {
		return
	}
	s.phaseMu.Lock()
	changed := s.setPhaseLocked(phase, trialName)
	s.phaseMu.Unlock()
	if changed {
		s.triggerPoll()
	}
}

// transitionFromLoading moves from LOADING into targetPhase without overwriting other active phases.
func (s *hardwareSession) transitionFromLoading(targetPhase v1.BenchmarkPhase) {
	if s == nil || targetPhase == v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
		return
	}
	s.phaseMu.Lock()
	changed := false
	if s.curPhase == v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING {
		changed = s.setPhaseLocked(targetPhase, s.curTrial)
	}
	s.phaseMu.Unlock()
	if changed {
		s.triggerPoll()
	}
}

func (s *hardwareSession) setPhaseLocked(phase v1.BenchmarkPhase, trialName string) bool {
	if phase == s.curPhase && trialName == s.curTrial {
		return false
	}
	nowOff := s.offsetMs()
	if n := len(s.spans); n > 0 && s.spans[n-1].EndOffsetMs < nowOff {
		s.spans[n-1].EndOffsetMs = nowOff
	}
	if phase != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
		s.spans = append(s.spans, &v1.BenchmarkPhaseSpan{
			Phase:         phase,
			TrialName:     trialName,
			StartOffsetMs: nowOff,
			EndOffsetMs:   nowOff,
		})
	}
	s.curPhase = phase
	s.curTrial = trialName
	return true
}

func (s *hardwareSession) triggerPoll() {
	if s == nil || s.pollNow == nil {
		return
	}
	select {
	case s.pollNow <- struct{}{}:
	default:
	}
}

func (s *hardwareSession) offsetMs() uint64 {
	if s == nil || s.startedAt.IsZero() {
		return 0
	}
	d := time.Since(s.startedAt).Milliseconds()
	if d < 0 {
		return 0
	}
	return uint64(d)
}

// onlinePhaseGuard tracks one in-flight online benchmark request across PREFILL -> DECODE -> IDLE.
// All state transitions serialize directly under session.phaseMu.
type onlinePhaseGuard struct {
	session   *hardwareSession
	trialName string
	inDecode  bool
	finished  bool
}

func (s *hardwareSession) enterOnlineRequest(trialName string) *onlinePhaseGuard {
	if s == nil {
		return nil
	}
	s.phaseMu.Lock()
	s.inFlightPrefill++
	changed := s.updateOnlinePhaseLocked(trialName)
	s.phaseMu.Unlock()
	if changed {
		s.triggerPoll()
	}
	return &onlinePhaseGuard{session: s, trialName: trialName}
}

func (g *onlinePhaseGuard) firstToken() {
	if g == nil || g.session == nil {
		return
	}
	g.session.phaseMu.Lock()
	if g.inDecode || g.finished {
		g.session.phaseMu.Unlock()
		return
	}
	g.inDecode = true
	if g.session.inFlightPrefill > 0 {
		g.session.inFlightPrefill--
	}
	g.session.inFlightDecode++
	changed := g.session.updateOnlinePhaseLocked(g.trialName)
	g.session.phaseMu.Unlock()
	if changed {
		g.session.triggerPoll()
	}
}

func (g *onlinePhaseGuard) done() {
	if g == nil || g.session == nil {
		return
	}
	g.session.phaseMu.Lock()
	if g.finished {
		g.session.phaseMu.Unlock()
		return
	}
	inDecode := g.inDecode
	g.finished = true
	if inDecode {
		if g.session.inFlightDecode > 0 {
			g.session.inFlightDecode--
		}
	} else {
		if g.session.inFlightPrefill > 0 {
			g.session.inFlightPrefill--
		}
	}
	changed := g.session.updateOnlinePhaseLocked(g.trialName)
	g.session.phaseMu.Unlock()
	if changed {
		g.session.triggerPoll()
	}
}

func (s *hardwareSession) updateOnlinePhaseLocked(trialName string) bool {
	var next v1.BenchmarkPhase
	switch {
	case s.inFlightPrefill > 0 && s.inFlightDecode > 0:
		next = v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED
	case s.inFlightPrefill > 0:
		next = v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL
	case s.inFlightDecode > 0:
		next = v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE
	default:
		next = v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE
	}
	return s.setPhaseLocked(next, trialName)
}

func (s *hardwareSession) recordSample(rows []gpuSampleRow, cpu *v1.CpuTelemetrySample) {
	if s == nil || (len(rows) == 0 && cpu == nil) {
		return
	}
	now := time.Now()
	s.phaseMu.Lock()
	if len(s.samples) >= maxTelemetrySamples {
		warnNow := !s.sampleCapWarned
		s.sampleCapWarned = true
		s.phaseMu.Unlock()
		if warnNow {
			s.addWarning(fmt.Sprintf("hardware telemetry reached %d-sample cap; subsequent timeseries samples were dropped", maxTelemetrySamples))
		}
		return
	}
	offset := uint64(max(0, now.Sub(s.startedAt).Milliseconds()))
	sample := &v1.BenchmarkTelemetrySample{
		TimestampMs: now.UnixMilli(),
		OffsetMs:    offset,
		Phase:       s.curPhase,
		TrialName:   s.curTrial,
		Cpu:         cpu,
	}
	for _, r := range rows {
		sample.Gpus = append(sample.Gpus, &v1.GpuTelemetrySample{
			DeviceId:      r.deviceID,
			DeviceIndex:   r.deviceIdx,
			GpuUtilPct:    r.gpuUtil,
			MemUtilPct:    r.memUtil,
			VramUsedBytes: r.vramBytes,
			PowerWatts:    r.powerWatts,
			SmClockMhz:    r.smClockMHz,
			MemClockMhz:   r.memClockMHz,
			Pstate:        r.pstate,
			TempC:         r.tempC,
			PcieGen:       r.pcieGen,
			PcieWidth:     r.pcieWidth,
			PcieTxMbps:    r.pcieTxMbps,
			PcieRxMbps:    r.pcieRxMbps,
		})
	}
	s.samples = append(s.samples, sample)
	s.phaseMu.Unlock()
}

// stop terminates all active samplers, joins their goroutines, and returns the aggregated summary.
func (s *hardwareSession) stop() *v1.BenchmarkHardwareSummary {
	if s == nil {
		return nil
	}
	s.stateMu.Lock()
	gpu := s.gpu
	cpuCancel := s.cpuCancel
	perf := s.perf
	s.stateMu.Unlock()

	summary := &v1.BenchmarkHardwareSummary{}
	if gpu != nil {
		gpu.stop(summary)
	} else if s.opts.GetSampleGpu() && s.pcieFallbackReason != "" {
		summary.PcieSource = "none"
		summary.PcieUnavailableReason = s.pcieFallbackReason
	}
	if cpuCancel != nil {
		cpuCancel()
		s.cpuWG.Wait()
	}
	if perf != nil {
		s.detachPerf()
	}
	s.stateMu.Lock()
	if s.perfSampled && len(s.perfAccum) > 0 {
		summary.PerfSampled = true
		summary.PerfCounters = make(map[string]float64, len(s.perfAccum)+1)
		for k, v := range s.perfAccum {
			summary.PerfCounters[k] = v
		}
		if c := summary.PerfCounters["cycles"]; c > 0 && summary.PerfCounters["instructions"] > 0 {
			summary.PerfCounters["ipc"] = summary.PerfCounters["instructions"] / c
		}
	} else if s.perfUnavailMsg != "" {
		summary.PerfSampled = false
		summary.PerfUnavailableReason = s.perfUnavailMsg
	}
	summary.Warnings = append(summary.Warnings, s.perfWarnings...)
	s.stateMu.Unlock()

	s.phaseMu.Lock()
	endOff := s.offsetMs()
	if n := len(s.spans); n > 0 && s.spans[n-1].EndOffsetMs < endOff {
		s.spans[n-1].EndOffsetMs = endOff
	}
	spans := make([]*v1.BenchmarkPhaseSpan, len(s.spans))
	for i, sp := range s.spans {
		spans[i] = proto.Clone(sp).(*v1.BenchmarkPhaseSpan)
	}
	samples := make([]*v1.BenchmarkTelemetrySample, len(s.samples))
	copy(samples, s.samples)
	pcieActive := summary.GetPcieSampled() || s.pcieSeen
	s.phaseMu.Unlock()

	summary.PhaseSpans = spans
	summary.Phases = aggregatePhaseHardware(samples, spans, pcieActive)
	summary.TelemetrySampleCount = uint32(len(samples))

	s.warningsMu.Lock()
	summary.Warnings = append(summary.Warnings, s.warnings...)
	s.warningsMu.Unlock()
	return summary
}

// snapshotWindow derives a per-point hardware telemetry summary strictly from samples
// captured within [since, until] (and optionally matching trialName).
func (s *hardwareSession) snapshotWindow(since, until time.Time, trialName string) *v1.BenchmarkHardwareSummary {
	if s == nil {
		return nil
	}
	var sinceMs, untilMs int64
	if !since.IsZero() {
		sinceMs = since.UnixMilli()
	}
	if !until.IsZero() {
		untilMs = until.UnixMilli()
	}

	s.stateMu.Lock()
	gpu := s.gpu
	s.stateMu.Unlock()

	var gpuSource, pcieSource string
	if gpu != nil {
		gpuSource, pcieSource = gpu.sources()
	}

	s.phaseMu.Lock()
	var matched []*v1.BenchmarkTelemetrySample
	for _, sample := range s.samples {
		ts := sample.GetTimestampMs()
		if sinceMs > 0 && ts < sinceMs {
			continue
		}
		if untilMs > 0 && ts > untilMs {
			continue
		}
		if trialName != "" && sample.GetTrialName() != "" && sample.GetTrialName() != trialName {
			continue
		}
		matched = append(matched, sample)
	}
	var sinceOff, untilOff uint64
	if !since.IsZero() && !s.startedAt.IsZero() {
		if d := since.Sub(s.startedAt).Milliseconds(); d > 0 {
			sinceOff = uint64(d)
		}
	}
	if !until.IsZero() && !s.startedAt.IsZero() {
		if d := until.Sub(s.startedAt).Milliseconds(); d > 0 {
			untilOff = uint64(d)
		}
	}
	var spans []*v1.BenchmarkPhaseSpan
	for i, sp := range s.spans {
		if trialName != "" && sp.GetTrialName() != "" && sp.GetTrialName() != trialName {
			continue
		}
		st := sp.GetStartOffsetMs()
		en := sp.GetEndOffsetMs()
		if i == len(s.spans)-1 && s.curPhase != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
			activeEnd := untilOff
			if activeEnd == 0 {
				activeEnd = s.offsetMs()
			}
			if activeEnd > en {
				en = activeEnd
			}
		}
		if en < st {
			en = st
		}
		if untilOff > 0 && st > untilOff {
			continue
		}
		if sinceOff > 0 && en < sinceOff {
			continue
		}
		if sinceOff > 0 && st < sinceOff {
			st = sinceOff
		}
		if untilOff > 0 && en > untilOff {
			en = untilOff
		}
		spans = append(spans, &v1.BenchmarkPhaseSpan{
			Phase:         sp.GetPhase(),
			TrialName:     sp.GetTrialName(),
			StartOffsetMs: st,
			EndOffsetMs:   en,
		})
	}
	pcieSeen := s.pcieSeen
	s.phaseMu.Unlock()

	if len(matched) == 0 {
		return nil
	}
	return summarizeTelemetrySamples(matched, spans, gpuSource, pcieSource, pcieSeen)
}

func summarizeTelemetrySamples(
	samples []*v1.BenchmarkTelemetrySample,
	spans []*v1.BenchmarkPhaseSpan,
	gpuSource, pcieSource string,
	pcieSeen bool,
) *v1.BenchmarkHardwareSummary {
	if len(samples) == 0 {
		return nil
	}
	summary := &v1.BenchmarkHardwareSummary{
		GpuTelemetrySource:   gpuSource,
		TelemetrySampleCount: uint32(len(samples)),
	}

	var (
		gpuPolls         int
		activePolls      int
		gpuUtilSum       float64
		gpuUtilN         int
		gpuUtilPeak      float64
		memUtilSum       float64
		memUtilN         int
		vramPeak         uint64
		powerSum         float64
		powerN           int
		pcieTxSum        float64
		pcieTxN          int
		pcieTxPeak       float64
		pcieRxSum        float64
		pcieRxN          int
		pcieRxPeak       float64
		pciePeakGen      uint32
		pciePeakWidth    uint32
		activeGPUUtilSum float64
		activeGPUUtilN   int
		activeMemUtilSum float64
		activeMemUtilN   int
		activePowerSum   float64
		activePowerN     int
		activePcieTxSum  float64
		activePcieTxN    int
		activePcieRxSum  float64
		activePcieRxN    int
		perfSums         map[string]float64
	)

	for _, sample := range samples {
		gpus := sample.GetGpus()
		if len(gpus) > 0 {
			gpuPolls++
			var pollGPU, pollMem float64
			var pollGPUN, pollMemN int
			var pollVRAM uint64
			var pollPower, pollTx, pollRx float64
			var hasPower, hasTx, hasRx bool
			if pcieSeen {
				hasTx, hasRx = true, true
			}
			for _, g := range gpus {
				pollGPU += g.GetGpuUtilPct()
				pollGPUN++
				if g.GetGpuUtilPct() > gpuUtilPeak {
					gpuUtilPeak = g.GetGpuUtilPct()
				}
				pollMem += g.GetMemUtilPct()
				pollMemN++
				pollVRAM += g.GetVramUsedBytes()
				if g.GetPowerWatts() > 0 {
					pollPower += g.GetPowerWatts()
					hasPower = true
				}
				if g.GetPcieTxMbps() > 0 {
					pollTx += g.GetPcieTxMbps()
					hasTx = true
				}
				if g.GetPcieRxMbps() > 0 {
					pollRx += g.GetPcieRxMbps()
					hasRx = true
				}
				if g.GetPcieGen() > pciePeakGen {
					pciePeakGen = g.GetPcieGen()
				}
				if g.GetPcieWidth() > pciePeakWidth {
					pciePeakWidth = g.GetPcieWidth()
				}
			}
			var avgGPU, avgMem float64
			if pollGPUN > 0 {
				avgGPU = pollGPU / float64(pollGPUN)
				gpuUtilSum += avgGPU
				gpuUtilN++
			}
			if pollMemN > 0 {
				avgMem = pollMem / float64(pollMemN)
				memUtilSum += avgMem
				memUtilN++
			}
			if pollVRAM > vramPeak {
				vramPeak = pollVRAM
			}
			if hasPower {
				powerSum += pollPower
				powerN++
			}
			if hasTx {
				pcieTxSum += pollTx
				pcieTxN++
				if pollTx > pcieTxPeak {
					pcieTxPeak = pollTx
				}
			}
			if hasRx {
				pcieRxSum += pollRx
				pcieRxN++
				if pollRx > pcieRxPeak {
					pcieRxPeak = pollRx
				}
			}
			if avgGPU > 0 || avgMem > 0 {
				activePolls++
				if pollGPUN > 0 {
					activeGPUUtilSum += avgGPU
					activeGPUUtilN++
				}
				if pollMemN > 0 {
					activeMemUtilSum += avgMem
					activeMemUtilN++
				}
				if hasPower {
					activePowerSum += pollPower
					activePowerN++
				}
				if hasTx {
					activePcieTxSum += pollTx
					activePcieTxN++
				}
				if hasRx {
					activePcieRxSum += pollRx
					activePcieRxN++
				}
			}
		}

		if deltas := sample.GetCpu().GetPerfDeltas(); len(deltas) > 0 {
			if perfSums == nil {
				perfSums = map[string]float64{}
			}
			for k, v := range deltas {
				if k == "ipc" {
					continue
				}
				perfSums[k] += v
			}
		}
	}

	if gpuPolls > 0 {
		summary.GpuSampled = true
		summary.GpuSamplesTotal = uint32(gpuPolls)
		summary.GpuSamplesActive = uint32(activePolls)
		if gpuUtilN > 0 {
			summary.GpuUtilAvgPct = gpuUtilSum / float64(gpuUtilN)
			summary.GpuUtilPeakPct = gpuUtilPeak
		}
		if memUtilN > 0 {
			summary.GpuMemUtilAvgPct = memUtilSum / float64(memUtilN)
		}
		summary.GpuVramPeakBytes = vramPeak
		if powerN > 0 {
			summary.GpuPowerAvgWatts = powerSum / float64(powerN)
		}
		if pcieTxN > 0 {
			summary.PcieTxMbpsAvg = pcieTxSum / float64(pcieTxN)
			summary.PcieTxMbpsPeak = pcieTxPeak
		}
		if pcieRxN > 0 {
			summary.PcieRxMbpsAvg = pcieRxSum / float64(pcieRxN)
			summary.PcieRxMbpsPeak = pcieRxPeak
		}
		summary.PciePeakGen = pciePeakGen
		summary.PciePeakWidth = pciePeakWidth
		if pcieTxN > 0 || pcieRxN > 0 {
			summary.PcieSampled = true
			summary.PcieSource = cmp.Or(pcieSource, gpuSource)
		}
		if activeGPUUtilN > 0 {
			summary.GpuUtilActiveAvgPct = activeGPUUtilSum / float64(activeGPUUtilN)
		}
		if activeMemUtilN > 0 {
			summary.GpuMemUtilActiveAvgPct = activeMemUtilSum / float64(activeMemUtilN)
		}
		if activePowerN > 0 {
			summary.GpuPowerActiveAvgWatts = activePowerSum / float64(activePowerN)
		}
		if activePcieTxN > 0 {
			summary.PcieTxMbpsActiveAvg = activePcieTxSum / float64(activePcieTxN)
		}
		if activePcieRxN > 0 {
			summary.PcieRxMbpsActiveAvg = activePcieRxSum / float64(activePcieRxN)
		}
	}

	if len(perfSums) > 0 {
		if c := perfSums["cycles"]; c > 0 && perfSums["instructions"] > 0 {
			perfSums["ipc"] = perfSums["instructions"] / c
		}
		summary.PerfSampled = true
		summary.PerfCounters = perfSums
	}

	summary.Phases = aggregatePhaseHardware(samples, spans, summary.GetPcieSampled() || pcieSeen)
	return summary
}

// enrichTrialHardware attaches per-trial hardware summary, VRAM headroom, and energy per token.
func enrichTrialHardware(trial *v1.BenchmarkTrial, hw *v1.BenchmarkHardwareSummary, totalVRAM uint64) {
	if trial == nil || hw == nil {
		return
	}
	trial.Hardware = hw
	if totalVRAM > 0 && hw.GetGpuVramPeakBytes() > 0 {
		if totalVRAM > hw.GetGpuVramPeakBytes() {
			trial.VramHeadroomBytes = totalVRAM - hw.GetGpuVramPeakBytes()
		} else {
			trial.VramHeadroomBytes = 0
		}
	}
	watts := hw.GetGpuPowerActiveAvgWatts()
	if watts <= 0 {
		watts = hw.GetGpuPowerAvgWatts()
	}
	if watts > 0 && trial.GetDecodeTokensPerSecond() > 0 {
		trial.EnergyJoulesPerToken = watts / trial.GetDecodeTokensPerSecond()
	}
}

// telemetrySamples returns a snapshot of all recorded timestamped samples for persistence.
func (s *hardwareSession) telemetrySamples() []*v1.BenchmarkTelemetrySample {
	if s == nil {
		return nil
	}
	s.phaseMu.Lock()
	defer s.phaseMu.Unlock()
	out := make([]*v1.BenchmarkTelemetrySample, len(s.samples))
	copy(out, s.samples)
	return out
}

func (s *hardwareSession) addWarning(msg string) {
	s.warningsMu.Lock()
	s.warnings = append(s.warnings, msg)
	s.warningsMu.Unlock()
}

type phaseAccum struct {
	samples    uint32
	durationMs uint64
	gpuUtilSum float64
	gpuUtilN   int
	gpuPeak    float64
	memUtilSum float64
	memUtilN   int
	vramPeak   uint64
	powerSum   float64
	powerN     int
	pcieTxSum  float64
	pcieTxN    int
	pcieTxPeak float64
	pcieRxSum  float64
	pcieRxN    int
	pcieRxPeak float64
	perfSums   map[string]float64
}

var phaseDisplayOrder = []v1.BenchmarkPhase{
	v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING,
	v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP,
	v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL,
	v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
	v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED,
	v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE,
}

func aggregatePhaseHardware(samples []*v1.BenchmarkTelemetrySample, spans []*v1.BenchmarkPhaseSpan, pcieSampled bool) []*v1.BenchmarkPhaseHardware {
	byPhase := map[v1.BenchmarkPhase]*phaseAccum{}
	get := func(p v1.BenchmarkPhase) *phaseAccum {
		a := byPhase[p]
		if a == nil {
			a = &phaseAccum{}
			byPhase[p] = a
		}
		return a
	}

	for _, sp := range spans {
		p := sp.GetPhase()
		if p == v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
			continue
		}
		a := get(p)
		if sp.GetEndOffsetMs() > sp.GetStartOffsetMs() {
			a.durationMs += sp.GetEndOffsetMs() - sp.GetStartOffsetMs()
		}
	}

	for _, s := range samples {
		p := s.GetPhase()
		if p == v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
			continue
		}
		a := get(p)
		a.samples++

		var pollGPU, pollMem float64
		var pollGPUN, pollMemN int
		var pollVRAM uint64
		var pollPower, pollTx, pollRx float64
		var hasPower, hasTx, hasRx bool

		gpus := s.GetGpus()
		if pcieSampled && len(gpus) > 0 {
			hasTx = true
			hasRx = true
		}
		for _, g := range gpus {
			pollGPU += g.GetGpuUtilPct()
			pollGPUN++
			if g.GetGpuUtilPct() > a.gpuPeak {
				a.gpuPeak = g.GetGpuUtilPct()
			}
			pollMem += g.GetMemUtilPct()
			pollMemN++
			pollVRAM += g.GetVramUsedBytes()
			if g.GetPowerWatts() > 0 {
				pollPower += g.GetPowerWatts()
				hasPower = true
			}
			if g.GetPcieTxMbps() > 0 {
				pollTx += g.GetPcieTxMbps()
				hasTx = true
			}
			if g.GetPcieRxMbps() > 0 {
				pollRx += g.GetPcieRxMbps()
				hasRx = true
			}
		}
		if pollGPUN > 0 {
			a.gpuUtilSum += pollGPU / float64(pollGPUN)
			a.gpuUtilN++
		}
		if pollMemN > 0 {
			a.memUtilSum += pollMem / float64(pollMemN)
			a.memUtilN++
		}
		if pollVRAM > a.vramPeak {
			a.vramPeak = pollVRAM
		}
		if hasPower {
			a.powerSum += pollPower
			a.powerN++
		}
		if hasTx {
			a.pcieTxSum += pollTx
			a.pcieTxN++
			if pollTx > a.pcieTxPeak {
				a.pcieTxPeak = pollTx
			}
		}
		if hasRx {
			a.pcieRxSum += pollRx
			a.pcieRxN++
			if pollRx > a.pcieRxPeak {
				a.pcieRxPeak = pollRx
			}
		}
		if deltas := s.GetCpu().GetPerfDeltas(); len(deltas) > 0 {
			if a.perfSums == nil {
				a.perfSums = map[string]float64{}
			}
			for k, v := range deltas {
				if k == "ipc" {
					continue
				}
				a.perfSums[k] += v
			}
		}
	}

	if len(byPhase) == 0 {
		return nil
	}
	var out []*v1.BenchmarkPhaseHardware
	for _, p := range phaseDisplayOrder {
		a, ok := byPhase[p]
		if !ok || (a.samples == 0 && a.durationMs == 0) {
			continue
		}
		ph := &v1.BenchmarkPhaseHardware{
			Phase:            p,
			SampleCount:      a.samples,
			DurationMs:       a.durationMs,
			GpuUtilPeakPct:   a.gpuPeak,
			GpuVramPeakBytes: a.vramPeak,
		}
		if a.gpuUtilN > 0 {
			ph.GpuUtilAvgPct = a.gpuUtilSum / float64(a.gpuUtilN)
		}
		if a.memUtilN > 0 {
			ph.GpuMemUtilAvgPct = a.memUtilSum / float64(a.memUtilN)
		}
		if a.powerN > 0 {
			ph.GpuPowerAvgWatts = a.powerSum / float64(a.powerN)
		}
		if a.pcieTxN > 0 {
			ph.PcieTxMbpsAvg = a.pcieTxSum / float64(a.pcieTxN)
			ph.PcieTxMbpsPeak = a.pcieTxPeak
		}
		if a.pcieRxN > 0 {
			ph.PcieRxMbpsAvg = a.pcieRxSum / float64(a.pcieRxN)
			ph.PcieRxMbpsPeak = a.pcieRxPeak
		}
		if len(a.perfSums) > 0 {
			if c := a.perfSums["cycles"]; c > 0 && a.perfSums["instructions"] > 0 {
				a.perfSums["ipc"] = a.perfSums["instructions"] / c
			}
			ph.PerfCounters = a.perfSums
		}
		out = append(out, ph)
	}
	return out
}

type gpuSampleRow struct {
	deviceID    string
	deviceIdx   uint32
	hasIdx      bool
	gpuUtil     float64
	hasGPUUtil  bool
	memUtil     float64
	hasMemUtil  bool
	vramBytes   uint64
	hasVRAM     bool
	powerWatts  float64
	hasPower    bool
	smClockMHz  uint32
	memClockMHz uint32
	pstate      string
	tempC       float64
	hasTemp     bool
	pcieGen     uint32
	pcieWidth   uint32
	pcieTxMbps  float64
	hasPCIeTx   bool
	pcieRxMbps  float64
	hasPCIeRx   bool
}

type gpuSampler struct {
	poller      gpuPoller
	bin         string
	gpuIDs      []string
	gpuIndices  []string
	indexToID   map[uint32]string
	nvmlInitErr string
	interval    time.Duration
	pollNow     <-chan struct{}
	onPoll      func([]gpuSampleRow)
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	stopOnce    sync.Once

	srcMu             sync.Mutex
	gpuSource         string
	pcieSource        string
	pcieUnavailReason string
	extendedDisabled  bool

	gpuUtilSum       float64
	gpuUtilN         int
	gpuUtilPeak      float64
	memUtilSum       float64
	memUtilN         int
	vramPeak         uint64
	powerSum         float64
	powerN           int
	pcieTxSum        float64
	pcieTxN          int
	pcieTxPeak       float64
	pcieRxSum        float64
	pcieRxN          int
	pcieRxPeak       float64
	pciePeakGen      uint32
	pciePeakWidth    uint32
	polls            int
	activePolls      int
	activeGPUUtilSum float64
	activeGPUUtilN   int
	activeMemUtilSum float64
	activeMemUtilN   int
	activePowerSum   float64
	activePowerN     int
	activePcieTxSum  float64
	activePcieTxN    int
	activePcieRxSum  float64
	activePcieRxN    int
	dmonDisabled     bool
	warnings         []string
}

func startNVMLGPUSampler(parent context.Context, poller gpuPoller, interval time.Duration, pollNow <-chan struct{}, onPoll func([]gpuSampleRow)) *gpuSampler {
	ctx, cancel := context.WithCancel(parent)
	g := &gpuSampler{
		poller:    poller,
		gpuSource: poller.source(),
		interval:  interval,
		pollNow:   pollNow,
		onPoll:    onPoll,
		cancel:    cancel,
	}
	g.wg.Add(1)
	go g.loop(ctx)
	return g
}

func startGPUSampler(parent context.Context, bin string, gpuIDs, gpuIndices []string, indexToID map[uint32]string, nvmlInitErr string, interval time.Duration, pollNow <-chan struct{}, onPoll func([]gpuSampleRow)) *gpuSampler {
	ctx, cancel := context.WithCancel(parent)
	g := &gpuSampler{
		bin:         bin,
		gpuIDs:      gpuIDs,
		gpuIndices:  gpuIndices,
		indexToID:   indexToID,
		nvmlInitErr: nvmlInitErr,
		gpuSource:   "nvidia-smi",
		interval:    interval,
		pollNow:     pollNow,
		onPoll:      onPoll,
		cancel:      cancel,
	}
	g.wg.Add(1)
	go g.loop(ctx)
	return g
}

func (g *gpuSampler) loop(ctx context.Context) {
	defer g.wg.Done()
	g.poll(ctx)
	ticker := time.NewTicker(g.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-g.pollNow:
			g.poll(ctx)
		case <-ticker.C:
			g.poll(ctx)
		}
	}
}

func (g *gpuSampler) poll(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if g.poller != nil {
		rows, warns := g.poller.poll()
		g.warnings = append(g.warnings, warns...)
		if len(rows) > 0 {
			g.accumulate(rows)
			if g.onPoll != nil {
				g.onPoll(rows)
			}
		}
		return
	}

	var out []byte
	var err error
	if !g.extendedDisabled {
		out, err = g.query(ctx, nvidiaExtendedArgs)
		if err != nil && ctx.Err() == nil {
			g.extendedDisabled = true
		}
	}
	if g.extendedDisabled {
		out, err = g.query(ctx, nvidiaBasicArgs)
	}
	if err != nil {
		if g.polls == 0 && ctx.Err() == nil && len(g.warnings) == 0 {
			g.warnings = append(g.warnings, fmt.Sprintf("nvidia-smi poll failed: %v", err))
		}
		return
	}
	rows, err := parseNvidiaSMICSV(out)
	if err != nil || len(rows) == 0 {
		return
	}
	// Backfill device IDs and indices when basic 4-column query was used.
	for i := range rows {
		if !rows[i].hasIdx {
			if i < len(g.gpuIndices) {
				if idx, perr := strconv.ParseUint(g.gpuIndices[i], 10, 32); perr == nil {
					rows[i].deviceIdx, rows[i].hasIdx = uint32(idx), true
				}
			} else {
				rows[i].deviceIdx, rows[i].hasIdx = uint32(i), true
			}
		}
		if rows[i].deviceID == "" {
			if id, ok := g.indexToID[rows[i].deviceIdx]; ok {
				rows[i].deviceID = id
			} else if i < len(g.gpuIDs) {
				rows[i].deviceID = g.gpuIDs[i]
			}
		}
	}

	// If CSV omitted PCIe columns, probe nvidia-smi dmon -s t -c 1 for per-GPU rxpci/txpci MB/s.
	hasPCIe := false
	for _, r := range rows {
		if r.hasPCIeTx || r.hasPCIeRx {
			hasPCIe = true
			g.setPCIeSourceIfEmpty("nvidia-smi")
			break
		}
	}
	if !hasPCIe && !g.dmonDisabled {
		if byGPU, dmonErr, ok := g.pollDmonPCIe(ctx); ok {
			g.setPCIeSource("nvidia-smi-dmon")
			matched := false
			for i := range rows {
				if pair, exists := byGPU[rows[i].deviceIdx]; exists {
					rows[i].pcieTxMbps, rows[i].hasPCIeTx = pair[0], true
					rows[i].pcieRxMbps, rows[i].hasPCIeRx = pair[1], true
					matched = true
				}
			}
			if !matched {
				var sumTx, sumRx float64
				for _, pair := range byGPU {
					sumTx += pair[0]
					sumRx += pair[1]
				}
				rows[0].pcieTxMbps, rows[0].hasPCIeTx = sumTx, true
				rows[0].pcieRxMbps, rows[0].hasPCIeRx = sumRx, true
			}
		} else if ctx.Err() == nil {
			g.dmonDisabled = true
			reason := "nvidia-smi dmon PCIe throughput query unavailable"
			if dmonErr != "" {
				reason += ": " + dmonErr
			}
			if g.nvmlInitErr != "" {
				reason = fmt.Sprintf("NVML unavailable (%s); %s", g.nvmlInitErr, reason)
			}
			g.pcieUnavailReason = reason
			g.warnings = append(g.warnings, "nvidia-smi dmon PCIe throughput query unavailable; continuing with core GPU metrics")
		}
	}
	g.accumulate(rows)
	if g.onPoll != nil {
		g.onPoll(rows)
	}
}

func (g *gpuSampler) pollDmonPCIe(ctx context.Context) (byGPU map[uint32][2]float64, errDetail string, ok bool) {
	qctx, cancel := context.WithTimeout(ctx, nvidiaPollTimeout)
	defer cancel()
	args := make([]string, 0, len(nvidiaDmonArgs)+2)
	args = append(args, nvidiaDmonArgs...)
	if len(g.gpuIndices) > 0 {
		args = append(args, "-i", strings.Join(g.gpuIndices, ","))
	}
	cmd := exec.CommandContext(qctx, g.bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := proc.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, msg, false
	}
	parsed, ok := parseNvidiaDmonPCIeByGPU(stdout.Bytes())
	if !ok {
		return nil, "no readable rxpci/txpci columns in dmon output", false
	}
	return parsed, "", true
}

// parseNvidiaDmonPCIe parses `nvidia-smi dmon -s t -c 1` output into summed TX/RX MB/s across GPUs.
func parseNvidiaDmonPCIe(data []byte) (txMbps, rxMbps float64, ok bool) {
	byGPU, ok := parseNvidiaDmonPCIeByGPU(data)
	if !ok {
		return 0, 0, false
	}
	for _, pair := range byGPU {
		txMbps += pair[0]
		rxMbps += pair[1]
	}
	return txMbps, rxMbps, true
}

// parseNvidiaDmonPCIeByGPU parses `nvidia-smi dmon -s t -c 1` output into per-GPU [txMbps, rxMbps].
func parseNvidiaDmonPCIeByGPU(data []byte) (map[uint32][2]float64, bool) {
	gpuIdx, rxIdx, txIdx := -1, -1, -1
	out := map[uint32][2]float64{}
	var fallbackIdx uint32
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			fields := strings.Fields(strings.TrimPrefix(line, "#"))
			for i, f := range fields {
				switch strings.ToLower(f) {
				case "gpu":
					gpuIdx = i
				case "rxpci":
					rxIdx = i
				case "txpci":
					txIdx = i
				}
			}
			continue
		}
		if rxIdx < 0 || txIdx < 0 {
			continue
		}
		fields := strings.Fields(line)
		if rxIdx >= len(fields) || txIdx >= len(fields) {
			continue
		}
		rx, okRx := parseNvidiaFloat(fields[rxIdx])
		tx, okTx := parseNvidiaFloat(fields[txIdx])
		if !okRx || !okTx || rx < 0 || tx < 0 {
			continue
		}
		idx := fallbackIdx
		if gpuIdx >= 0 && gpuIdx < len(fields) {
			if parsed, err := strconv.ParseUint(fields[gpuIdx], 10, 32); err == nil {
				idx = uint32(parsed)
			}
		}
		fallbackIdx++
		cur := out[idx]
		cur[0] += tx
		cur[1] += rx
		out[idx] = cur
	}
	return out, len(out) > 0
}

func (g *gpuSampler) query(ctx context.Context, baseArgs []string) ([]byte, error) {
	qctx, cancel := context.WithTimeout(ctx, nvidiaPollTimeout)
	defer cancel()
	args := make([]string, 0, len(baseArgs)+2)
	if len(g.gpuIDs) > 0 {
		args = append(args, "-i", strings.Join(g.gpuIDs, ","))
	}
	args = append(args, baseArgs...)
	cmd := exec.CommandContext(qctx, g.bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := proc.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

func (g *gpuSampler) accumulate(rows []gpuSampleRow) {
	g.polls++
	var pollGPU, pollMem float64
	var pollGPUN, pollMemN int
	var pollVRAM uint64
	var pollPower, pollTx, pollRx float64
	var hasPower, hasTx, hasRx bool

	for _, r := range rows {
		if r.hasGPUUtil {
			pollGPU += r.gpuUtil
			pollGPUN++
			if r.gpuUtil > g.gpuUtilPeak {
				g.gpuUtilPeak = r.gpuUtil
			}
		}
		if r.hasMemUtil {
			pollMem += r.memUtil
			pollMemN++
		}
		if r.hasVRAM {
			pollVRAM += r.vramBytes
		}
		if r.hasPower {
			pollPower += r.powerWatts
			hasPower = true
		}
		if r.hasPCIeTx {
			pollTx += r.pcieTxMbps
			hasTx = true
		}
		if r.hasPCIeRx {
			pollRx += r.pcieRxMbps
			hasRx = true
		}
		if r.pcieGen > g.pciePeakGen {
			g.pciePeakGen = r.pcieGen
		}
		if r.pcieWidth > g.pciePeakWidth {
			g.pciePeakWidth = r.pcieWidth
		}
	}

	var avgGPU, avgMem float64
	if pollGPUN > 0 {
		avgGPU = pollGPU / float64(pollGPUN)
		g.gpuUtilSum += avgGPU
		g.gpuUtilN++
	}
	if pollMemN > 0 {
		avgMem = pollMem / float64(pollMemN)
		g.memUtilSum += avgMem
		g.memUtilN++
	}
	if pollVRAM > g.vramPeak {
		g.vramPeak = pollVRAM
	}
	if hasPower {
		g.powerSum += pollPower
		g.powerN++
	}
	if hasTx {
		g.pcieTxSum += pollTx
		g.pcieTxN++
		if pollTx > g.pcieTxPeak {
			g.pcieTxPeak = pollTx
		}
	}
	if hasRx {
		g.pcieRxSum += pollRx
		g.pcieRxN++
		if pollRx > g.pcieRxPeak {
			g.pcieRxPeak = pollRx
		}
	}

	// Track active-compute window separately so long idle/load phases do not dilute inference stats.
	if avgGPU > 0 || avgMem > 0 {
		g.activePolls++
		if pollGPUN > 0 {
			g.activeGPUUtilSum += avgGPU
			g.activeGPUUtilN++
		}
		if pollMemN > 0 {
			g.activeMemUtilSum += avgMem
			g.activeMemUtilN++
		}
		if hasPower {
			g.activePowerSum += pollPower
			g.activePowerN++
		}
		if hasTx {
			g.activePcieTxSum += pollTx
			g.activePcieTxN++
		}
		if hasRx {
			g.activePcieRxSum += pollRx
			g.activePcieRxN++
		}
	}
}

func (g *gpuSampler) stop(summary *v1.BenchmarkHardwareSummary) {
	g.stopOnce.Do(func() {
		if g.cancel != nil {
			g.cancel()
		}
		g.wg.Wait()
		if g.poller != nil {
			pcieSrc, unavail := g.poller.pcieStatus()
			g.setPCIeSource(pcieSrc)
			g.pcieUnavailReason = unavail
			g.poller.close()
		}
	})
	gpuSrc, pcieSrc := g.sources()
	summary.Warnings = append(summary.Warnings, g.warnings...)
	summary.GpuTelemetrySource = gpuSrc
	if g.polls == 0 {
		if g.pcieUnavailReason != "" {
			summary.PcieSource = "none"
			summary.PcieUnavailableReason = g.pcieUnavailReason
		}
		return
	}
	summary.GpuSampled = true
	summary.GpuSamplesTotal = uint32(g.polls)
	summary.GpuSamplesActive = uint32(g.activePolls)
	if g.gpuUtilN > 0 {
		summary.GpuUtilAvgPct = g.gpuUtilSum / float64(g.gpuUtilN)
		summary.GpuUtilPeakPct = g.gpuUtilPeak
	}
	if g.memUtilN > 0 {
		summary.GpuMemUtilAvgPct = g.memUtilSum / float64(g.memUtilN)
	}
	summary.GpuVramPeakBytes = g.vramPeak
	if g.powerN > 0 {
		summary.GpuPowerAvgWatts = g.powerSum / float64(g.powerN)
	}
	if g.pcieTxN > 0 {
		summary.PcieTxMbpsAvg = g.pcieTxSum / float64(g.pcieTxN)
		summary.PcieTxMbpsPeak = g.pcieTxPeak
	}
	if g.pcieRxN > 0 {
		summary.PcieRxMbpsAvg = g.pcieRxSum / float64(g.pcieRxN)
		summary.PcieRxMbpsPeak = g.pcieRxPeak
	}
	summary.PciePeakGen = g.pciePeakGen
	summary.PciePeakWidth = g.pciePeakWidth
	if g.pcieTxN > 0 || g.pcieRxN > 0 {
		summary.PcieSampled = true
		summary.PcieSource = cmp.Or(pcieSrc, gpuSrc)
	} else {
		summary.PcieSampled = false
		summary.PcieSource = "none"
		summary.PcieUnavailableReason = cmp.Or(g.pcieUnavailReason, "PCIe throughput counters returned no readings")
	}
	if g.activeGPUUtilN > 0 {
		summary.GpuUtilActiveAvgPct = g.activeGPUUtilSum / float64(g.activeGPUUtilN)
	}
	if g.activeMemUtilN > 0 {
		summary.GpuMemUtilActiveAvgPct = g.activeMemUtilSum / float64(g.activeMemUtilN)
	}
	if g.activePowerN > 0 {
		summary.GpuPowerActiveAvgWatts = g.activePowerSum / float64(g.activePowerN)
	}
	if g.activePcieTxN > 0 {
		summary.PcieTxMbpsActiveAvg = g.activePcieTxSum / float64(g.activePcieTxN)
	}
	if g.activePcieRxN > 0 {
		summary.PcieRxMbpsActiveAvg = g.activePcieRxSum / float64(g.activePcieRxN)
	}
}

func (g *gpuSampler) setPCIeSource(src string) {
	g.srcMu.Lock()
	g.pcieSource = src
	g.srcMu.Unlock()
}

func (g *gpuSampler) setPCIeSourceIfEmpty(src string) {
	g.srcMu.Lock()
	if g.pcieSource == "" {
		g.pcieSource = src
	}
	g.srcMu.Unlock()
}

func (g *gpuSampler) sources() (gpuSource, pcieSource string) {
	g.srcMu.Lock()
	gpuSource, pcieSource = g.gpuSource, g.pcieSource
	g.srcMu.Unlock()
	return gpuSource, pcieSource
}

// parseNvidiaSMICSV parses nvidia-smi --format=csv,noheader,nounits rows with 4, 6, or 12 columns.
// 4/6-col format: util.gpu, util.mem, memory.used (MiB), power.draw [, pcie.tx (KB/s), pcie.rx (KB/s)].
// 12-col extended format: index, uuid, util.gpu, util.mem, memory.used, power.draw, sm_clock, mem_clock, pstate, temp, pcie_gen, pcie_width.
func parseNvidiaSMICSV(data []byte) ([]gpuSampleRow, error) {
	r := csv.NewReader(bytes.NewReader(data))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	records, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	var rows []gpuSampleRow
	for _, rec := range records {
		if len(rec) == 0 || (len(rec) == 1 && strings.TrimSpace(rec[0]) == "") {
			continue
		}
		if len(rec) < 4 {
			continue
		}
		var row gpuSampleRow
		if len(rec) >= 12 {
			if idx, err := strconv.ParseUint(strings.TrimSpace(rec[0]), 10, 32); err == nil {
				row.deviceIdx, row.hasIdx = uint32(idx), true
			}
			if id := strings.TrimSpace(rec[1]); id != "" && !strings.HasPrefix(id, "[") {
				row.deviceID = id
			}
			if v, ok := parseNvidiaFloat(rec[2]); ok {
				row.gpuUtil, row.hasGPUUtil = v, true
			}
			if v, ok := parseNvidiaFloat(rec[3]); ok {
				row.memUtil, row.hasMemUtil = v, true
			}
			if v, ok := parseNvidiaFloat(rec[4]); ok && v >= 0 {
				row.vramBytes, row.hasVRAM = uint64(math.Round(v*(1<<20))), true
			}
			if v, ok := parseNvidiaFloat(rec[5]); ok {
				row.powerWatts, row.hasPower = v, true
			}
			if v, ok := parseNvidiaUint32(rec[6]); ok {
				row.smClockMHz = v
			}
			if v, ok := parseNvidiaUint32(rec[7]); ok {
				row.memClockMHz = v
			}
			if ps := strings.ToUpper(strings.TrimSpace(rec[8])); ps != "" && !strings.HasPrefix(ps, "[") && ps != "N/A" {
				row.pstate = ps
			}
			if v, ok := parseNvidiaFloat(rec[9]); ok {
				row.tempC, row.hasTemp = v, true
			}
			if v, ok := parseNvidiaUint32(rec[10]); ok {
				row.pcieGen = v
			}
			if v, ok := parseNvidiaUint32(rec[11]); ok {
				row.pcieWidth = v
			}
		} else {
			if v, ok := parseNvidiaFloat(rec[0]); ok {
				row.gpuUtil, row.hasGPUUtil = v, true
			}
			if v, ok := parseNvidiaFloat(rec[1]); ok {
				row.memUtil, row.hasMemUtil = v, true
			}
			if v, ok := parseNvidiaFloat(rec[2]); ok && v >= 0 {
				row.vramBytes, row.hasVRAM = uint64(math.Round(v*(1<<20))), true
			}
			if v, ok := parseNvidiaFloat(rec[3]); ok {
				row.powerWatts, row.hasPower = v, true
			}
			if len(rec) >= 6 {
				if v, ok := parseNvidiaFloat(rec[4]); ok && v >= 0 {
					row.pcieTxMbps, row.hasPCIeTx = v/1024.0, true
				}
				if v, ok := parseNvidiaFloat(rec[5]); ok && v >= 0 {
					row.pcieRxMbps, row.hasPCIeRx = v/1024.0, true
				}
			}
		}
		if row.hasGPUUtil || row.hasMemUtil || row.hasVRAM || row.hasPower || row.hasPCIeTx || row.hasPCIeRx {
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func parseNvidiaFloat(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || strings.HasPrefix(s, "[") || strings.EqualFold(s, "N/A") {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func parseNvidiaUint32(s string) (uint32, bool) {
	v, ok := parseNvidiaFloat(s)
	if !ok || v <= 0 {
		return 0, false
	}
	return uint32(math.Round(v)), true
}

// parsePerfCSV parses perf stat -x , CSV stderr output, normalizes event names, and computes ipc.
func parsePerfCSV(text string) (map[string]float64, bool) {
	counters := map[string]float64{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) < 3 {
			continue
		}
		rawVal := strings.TrimSpace(fields[0])
		if rawVal == "" || strings.HasPrefix(rawVal, "<") {
			continue
		}
		val, err := strconv.ParseFloat(rawVal, 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		event := normalizePerfEvent(fields[2])
		if event == "" {
			continue
		}
		counters[event] += val
	}
	if len(counters) == 0 {
		return nil, false
	}
	if cycles := counters["cycles"]; cycles > 0 && counters["instructions"] > 0 {
		counters["ipc"] = counters["instructions"] / cycles
	}
	return counters, true
}

func normalizePerfEvent(event string) string {
	event = strings.TrimSpace(event)
	if event == "" {
		return ""
	}
	// Strip hybrid PMU wrappers such as cpu_core/cycles/ or cpu_atom/LLC-load-misses/.
	if idx := strings.IndexByte(event, '/'); idx >= 0 && strings.HasSuffix(event, "/") {
		inner := strings.TrimSuffix(event[idx+1:], "/")
		if inner != "" {
			event = inner
		}
	}
	if before, _, hasMod := strings.Cut(event, ":"); hasMod {
		event = before
	}
	return strings.ToLower(strings.TrimSpace(event))
}
