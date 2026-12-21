package bench

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const (
	defaultSampleInterval = 500 * time.Millisecond
	minSampleInterval     = 50 * time.Millisecond
	nvidiaPollTimeout     = 5 * time.Second
	perfEvents            = "cycles,instructions,cache-misses,LLC-load-misses"
	perfUserEvents        = "cycles:u,instructions:u,cache-misses:u,LLC-load-misses:u"
)

var (
	nvidiaBasicArgs = []string{
		"--query-gpu=utilization.gpu,utilization.memory,memory.used,power.draw",
		"--format=csv,noheader,nounits",
	}
	nvidiaDmonArgs = []string{
		"dmon", "-s", "t", "-c", "1",
	}
)

type gpuPoller interface {
	poll() ([]gpuSampleRow, []string)
	close()
}

// hardwareSession coordinates opt-in GPU and Linux perf samplers for one benchmark run.
type hardwareSession struct {
	opts       *v1.BenchmarkHardwareOptions
	nvidiaBin  string
	perfBin    string
	gpuIDs     []string
	gpuIndices []string
	gpu        *gpuSampler
	perf       *perfHandle
	warningsMu sync.Mutex
	warnings   []string
}

func newHardwareSession(opts *v1.BenchmarkHardwareOptions, nvidiaBin, perfBin string, devices []*v1.Device) *hardwareSession {
	if opts == nil || (!opts.GetSampleGpu() && !opts.GetSamplePerf()) {
		return nil
	}
	var gpuIDs, gpuIndices []string
	for _, d := range devices {
		if d.GetVendor() != "nvidia" {
			continue
		}
		if d.GetId() != "" {
			gpuIDs = append(gpuIDs, d.GetId())
		}
		if idx := strings.TrimSpace(d.GetFacts()["index"]); idx != "" {
			gpuIndices = append(gpuIndices, idx)
		}
	}
	return &hardwareSession{
		opts:       opts,
		nvidiaBin:  nvidiaBin,
		perfBin:    perfBin,
		gpuIDs:     gpuIDs,
		gpuIndices: gpuIndices,
	}
}

func (s *hardwareSession) startGPU(ctx context.Context) {
	if s == nil || !s.opts.GetSampleGpu() {
		return
	}
	interval := defaultSampleInterval
	if ms := s.opts.GetSampleIntervalMs(); ms > 0 {
		interval = max(time.Duration(ms)*time.Millisecond, minSampleInterval)
	}

	// Prefer native NVML via purego when no custom nvidia-smi binary override is configured.
	if s.nvidiaBin == "" {
		if poller, err := openNVMLPoller(s.gpuIDs); err == nil {
			s.gpu = startNVMLGPUSampler(ctx, poller, interval)
			return
		}
	}

	binName := cmp.Or(s.nvidiaBin, "nvidia-smi")
	binPath, err := exec.LookPath(binName)
	if err != nil {
		s.addWarning(fmt.Sprintf("GPU sampling unavailable: %s not found in PATH", binName))
		return
	}
	s.gpu = startGPUSampler(ctx, binPath, s.gpuIDs, s.gpuIndices, interval)
}

func (s *hardwareSession) startPerf(ctx context.Context, pid int) {
	if s == nil || !s.opts.GetSamplePerf() {
		return
	}
	s.perf = startPerf(ctx, s.perfBin, pid)
}

// stop terminates all active samplers, joins their goroutines, and returns the aggregated summary.
func (s *hardwareSession) stop() *v1.BenchmarkHardwareSummary {
	if s == nil {
		return nil
	}
	summary := &v1.BenchmarkHardwareSummary{}
	if s.gpu != nil {
		s.gpu.stop(summary)
	}
	if s.perf != nil {
		s.perf.stop(summary)
	}
	s.warningsMu.Lock()
	summary.Warnings = append(summary.Warnings, s.warnings...)
	s.warningsMu.Unlock()
	return summary
}

func (s *hardwareSession) addWarning(msg string) {
	s.warningsMu.Lock()
	s.warnings = append(s.warnings, msg)
	s.warningsMu.Unlock()
}

type gpuSampleRow struct {
	gpuUtil    float64
	hasGPUUtil bool
	memUtil    float64
	hasMemUtil bool
	vramBytes  uint64
	hasVRAM    bool
	powerWatts float64
	hasPower   bool
	pcieTxMbps float64
	hasPCIeTx  bool
	pcieRxMbps float64
	hasPCIeRx  bool
}

type gpuSampler struct {
	poller     gpuPoller
	bin        string
	gpuIDs     []string
	gpuIndices []string
	interval   time.Duration
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	stopOnce   sync.Once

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

func startNVMLGPUSampler(parent context.Context, poller gpuPoller, interval time.Duration) *gpuSampler {
	ctx, cancel := context.WithCancel(parent)
	g := &gpuSampler{
		poller:   poller,
		interval: interval,
		cancel:   cancel,
	}
	g.wg.Add(1)
	go g.loop(ctx)
	return g
}

func startGPUSampler(parent context.Context, bin string, gpuIDs, gpuIndices []string, interval time.Duration) *gpuSampler {
	ctx, cancel := context.WithCancel(parent)
	g := &gpuSampler{
		bin:        bin,
		gpuIDs:     gpuIDs,
		gpuIndices: gpuIndices,
		interval:   interval,
		cancel:     cancel,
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
		}
		return
	}

	out, err := g.query(ctx, nvidiaBasicArgs)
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

	// If basic CSV omitted PCIe columns, probe nvidia-smi dmon -s t -c 1 for real rxpci/txpci MB/s.
	hasPCIe := false
	for _, r := range rows {
		if r.hasPCIeTx || r.hasPCIeRx {
			hasPCIe = true
			break
		}
	}
	if !hasPCIe && !g.dmonDisabled {
		if tx, rx, ok := g.pollDmonPCIe(ctx); ok {
			rows[0].pcieTxMbps, rows[0].hasPCIeTx = tx, true
			rows[0].pcieRxMbps, rows[0].hasPCIeRx = rx, true
		} else if ctx.Err() == nil {
			g.dmonDisabled = true
			g.warnings = append(g.warnings, "nvidia-smi dmon PCIe throughput query unavailable; continuing with core GPU metrics")
		}
	}
	g.accumulate(rows)
}

func (g *gpuSampler) pollDmonPCIe(ctx context.Context) (txMbps, rxMbps float64, ok bool) {
	qctx, cancel := context.WithTimeout(ctx, nvidiaPollTimeout)
	defer cancel()
	args := make([]string, 0, len(nvidiaDmonArgs)+2)
	args = append(args, nvidiaDmonArgs...)
	if len(g.gpuIndices) > 0 {
		args = append(args, "-i", strings.Join(g.gpuIndices, ","))
	}
	cmd := exec.CommandContext(qctx, g.bin, args...)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return 0, 0, false
	}
	return parseNvidiaDmonPCIe(stdout.Bytes())
}

// parseNvidiaDmonPCIe parses `nvidia-smi dmon -s t -c 1` output (columns: gpu, rxpci, txpci in MB/s).
func parseNvidiaDmonPCIe(data []byte) (txMbps, rxMbps float64, ok bool) {
	rxIdx, txIdx := -1, -1
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			fields := strings.Fields(strings.TrimPrefix(line, "#"))
			for i, f := range fields {
				switch strings.ToLower(f) {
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
		if okRx && okTx && rx >= 0 && tx >= 0 {
			rxMbps += rx
			txMbps += tx
			ok = true
		}
	}
	return txMbps, rxMbps, ok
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
	if err := cmd.Run(); err != nil {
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
			g.poller.close()
		}
	})
	summary.Warnings = append(summary.Warnings, g.warnings...)
	if g.polls == 0 {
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

// parseNvidiaSMICSV parses nvidia-smi --format=csv,noheader,nounits rows with 4 or 6 columns.
// memory.used is reported in MiB; optional columns 5-6 are treated as PCIe TX/RX in KB/s and converted to MB/s.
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
