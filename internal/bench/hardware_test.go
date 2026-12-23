package bench

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestParseNvidiaSMICSV(t *testing.T) {
	t.Run("full 6-column multi-GPU", func(t *testing.T) {
		csvData := "80, 60, 12288, 300.5, 2048, 4096\n90, 70, 8192, 250.5, 1024, 2048\n"
		rows, err := parseNvidiaSMICSV([]byte(csvData))
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("got %d rows, want 2", len(rows))
		}
		g := &gpuSampler{}
		g.accumulate(rows)
		summary := &v1.BenchmarkHardwareSummary{}
		g.stop(summary)

		if !summary.GetGpuSampled() {
			t.Fatal("expected gpu_sampled = true")
		}
		if !almostEqual(summary.GetGpuUtilAvgPct(), 85.0, 1e-6) {
			t.Fatalf("gpu_util_avg_pct = %v, want 85", summary.GetGpuUtilAvgPct())
		}
		if !almostEqual(summary.GetGpuUtilPeakPct(), 90.0, 1e-6) {
			t.Fatalf("gpu_util_peak_pct = %v, want 90", summary.GetGpuUtilPeakPct())
		}
		if !almostEqual(summary.GetGpuMemUtilAvgPct(), 65.0, 1e-6) {
			t.Fatalf("gpu_mem_util_avg_pct = %v, want 65", summary.GetGpuMemUtilAvgPct())
		}
		wantVRAM := uint64(12288+8192) << 20
		if summary.GetGpuVramPeakBytes() != wantVRAM {
			t.Fatalf("gpu_vram_peak_bytes = %d, want %d", summary.GetGpuVramPeakBytes(), wantVRAM)
		}
		if !almostEqual(summary.GetGpuPowerAvgWatts(), 551.0, 1e-6) {
			t.Fatalf("gpu_power_avg_watts = %v, want 551", summary.GetGpuPowerAvgWatts())
		}
		if !almostEqual(summary.GetPcieTxMbpsAvg(), 3.0, 1e-6) || !almostEqual(summary.GetPcieRxMbpsAvg(), 6.0, 1e-6) {
			t.Fatalf("pcie avg = tx %v rx %v, want 3 and 6", summary.GetPcieTxMbpsAvg(), summary.GetPcieRxMbpsAvg())
		}
	})

	t.Run("4-column basic with N/A power", func(t *testing.T) {
		csvData := "55, 40, 4096, [N/A]\n"
		rows, err := parseNvidiaSMICSV([]byte(csvData))
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || !rows[0].hasGPUUtil || rows[0].hasPower || rows[0].vramBytes != (4096<<20) {
			t.Fatalf("unexpected row: %+v", rows)
		}
	})
}

func TestGPUSamplerFallbackAndCleanStop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	dir := t.TempDir()
	fakeSMI := filepath.Join(dir, "nvidia-smi")
	script := `#!/bin/sh
case "$*" in
  *pcie.tx_throughput*)
    echo 'Field "pcie.tx_throughput" is not a valid field to query.' >&2
    exit 2
    ;;
  *)
    echo "75, 50, 16384, 280.0"
    ;;
esac
`
	if err := os.WriteFile(fakeSMI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	hw := newHardwareSession(&v1.BenchmarkHardwareOptions{
		SampleGpu:        true,
		SampleIntervalMs: 50,
	}, fakeSMI, "", nil)
	hw.startGPU(ctx)
	time.Sleep(120 * time.Millisecond)
	summary := hw.stop()

	if !summary.GetGpuSampled() {
		t.Fatalf("expected gpu_sampled = true, warnings = %v", summary.GetWarnings())
	}
	if !almostEqual(summary.GetGpuUtilAvgPct(), 75.0, 1e-6) || summary.GetGpuVramPeakBytes() != (16384<<20) {
		t.Fatalf("unexpected GPU summary: %+v", summary)
	}
	foundFallbackWarn := false
	for _, w := range summary.GetWarnings() {
		if strings.Contains(strings.ToLower(w), "pcie") {
			foundFallbackWarn = true
		}
	}
	if !foundFallbackWarn {
		t.Fatalf("expected fallback warning about pcie, got %v", summary.GetWarnings())
	}
}

func TestGPUSamplerActiveComputeWindowAndDmonPCIe(t *testing.T) {
	g := &gpuSampler{}
	// 3 idle model-load polls (0% GPU/mem, 40 W) + 2 active inference polls (60% & 80% GPU, 280 W & 320 W, PCIe TX/RX).
	for range 3 {
		g.accumulate([]gpuSampleRow{{
			gpuUtil: 0, hasGPUUtil: true,
			memUtil: 0, hasMemUtil: true,
			vramBytes: 20 << 30, hasVRAM: true,
			powerWatts: 40, hasPower: true,
			pcieTxMbps: 10, hasPCIeTx: true,
			pcieRxMbps: 5, hasPCIeRx: true,
		}})
	}
	g.accumulate([]gpuSampleRow{{
		gpuUtil: 60, hasGPUUtil: true,
		memUtil: 40, hasMemUtil: true,
		vramBytes: 74 << 30, hasVRAM: true,
		powerWatts: 280, hasPower: true,
		pcieTxMbps: 1000, hasPCIeTx: true,
		pcieRxMbps: 600, hasPCIeRx: true,
	}})
	g.accumulate([]gpuSampleRow{{
		gpuUtil: 80, hasGPUUtil: true,
		memUtil: 60, hasMemUtil: true,
		vramBytes: 75 << 30, hasVRAM: true,
		powerWatts: 320, hasPower: true,
		pcieTxMbps: 2000, hasPCIeTx: true,
		pcieRxMbps: 1400, hasPCIeRx: true,
	}})

	summary := &v1.BenchmarkHardwareSummary{}
	g.stop(summary)

	if summary.GetGpuSamplesTotal() != 5 || summary.GetGpuSamplesActive() != 2 {
		t.Fatalf("samples total=%d active=%d, want 5 and 2", summary.GetGpuSamplesTotal(), summary.GetGpuSamplesActive())
	}
	if !almostEqual(summary.GetGpuUtilAvgPct(), 28.0, 1e-6) || !almostEqual(summary.GetGpuUtilActiveAvgPct(), 70.0, 1e-6) {
		t.Fatalf("gpu util avg=%v active=%v, want 28 and 70", summary.GetGpuUtilAvgPct(), summary.GetGpuUtilActiveAvgPct())
	}
	if !almostEqual(summary.GetGpuMemUtilActiveAvgPct(), 50.0, 1e-6) {
		t.Fatalf("gpu mem util active=%v, want 50", summary.GetGpuMemUtilActiveAvgPct())
	}
	if !almostEqual(summary.GetGpuPowerActiveAvgWatts(), 300.0, 1e-6) {
		t.Fatalf("gpu power active=%v, want 300", summary.GetGpuPowerActiveAvgWatts())
	}
	if !almostEqual(summary.GetPcieTxMbpsActiveAvg(), 1500.0, 1e-6) || !almostEqual(summary.GetPcieTxMbpsPeak(), 2000.0, 1e-6) {
		t.Fatalf("pcie tx active=%v peak=%v, want 1500 and 2000", summary.GetPcieTxMbpsActiveAvg(), summary.GetPcieTxMbpsPeak())
	}
	if !almostEqual(summary.GetPcieRxMbpsActiveAvg(), 1000.0, 1e-6) || !almostEqual(summary.GetPcieRxMbpsPeak(), 1400.0, 1e-6) {
		t.Fatalf("pcie rx active=%v peak=%v, want 1000 and 1400", summary.GetPcieRxMbpsActiveAvg(), summary.GetPcieRxMbpsPeak())
	}

	dmonOut := `# gpu  rxpci  txpci
# Idx   MB/s   MB/s
    0    380    125
    1    120     75
`
	tx, rx, ok := parseNvidiaDmonPCIe([]byte(dmonOut))
	if !ok || !almostEqual(tx, 200.0, 1e-6) || !almostEqual(rx, 500.0, 1e-6) {
		t.Fatalf("parseNvidiaDmonPCIe = tx=%v rx=%v ok=%v, want 200/500/true", tx, rx, ok)
	}
}

func TestLiveNVMLAndNativePerf(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("live NVML and native perf_event_open test runs on Linux")
	}
	t.Run("NVML direct poller if libnvidia-ml present", func(t *testing.T) {
		poller, err := openNVMLPoller(nil)
		if err != nil {
			t.Skipf("NVML unavailable on this host: %v", err)
		}
		defer poller.close()
		rows, warns := poller.poll()
		if len(rows) == 0 {
			t.Fatalf("NVML returned 0 GPU rows (warnings=%v)", warns)
		}
		t.Logf("NVML live poll: %d GPU(s), row[0]=%+v warnings=%v", len(rows), rows[0], warns)
		if !rows[0].hasVRAM || !rows[0].hasGPUUtil {
			t.Fatalf("expected VRAM and GPU util from NVML, got %+v", rows[0])
		}
		if !rows[0].hasPCIeTx && !rows[0].hasPCIeRx && len(warns) == 0 {
			t.Fatalf("expected either NVML PCIe throughput or an explicit unsupported warning, got %+v", rows[0])
		}
	})

	t.Run("native perf_event_open", func(t *testing.T) {
		native, reason := startNativePerf(os.Getpid())
		if reason != "" {
			t.Skipf("native perf_event_open unavailable on this kernel: %s", reason)
		}
		// Burn deterministic user-space cycles to verify counter increments.
		var acc uint64
		for i := range uint64(2_000_000) {
			acc += i*3 + 1
		}
		if acc == 0 {
			t.Fatal("unreachable")
		}
		summary := &v1.BenchmarkHardwareSummary{}
		native.stop(summary)
		t.Logf("native perf_event_open counters: %+v", summary.GetPerfCounters())
		if !summary.GetPerfSampled() || summary.GetPerfCounters()["cycles"] <= 0 || summary.GetPerfCounters()["instructions"] <= 0 || summary.GetPerfCounters()["ipc"] <= 0 {
			t.Fatalf("expected live cycles/instructions/ipc from perf_event_open, got sampled=%v reason=%q counters=%v",
				summary.GetPerfSampled(), summary.GetPerfUnavailableReason(), summary.GetPerfCounters())
		}
	})
}

func TestParsePerfCSV(t *testing.T) {
	sample := `# started on host
1000000000,,cycles:u,500000000,100.00,,
2500000000,,instructions:u,500000000,100.00,2.50,insn per cycle
50000,,cache-misses,500000000,100.00,,
12500,,LLC-load-misses,500000000,100.00,,
<not counted>,,branch-misses,0,0.00,,
`
	counters, ok := parsePerfCSV(sample)
	if !ok {
		t.Fatal("expected parsePerfCSV ok = true")
	}
	if counters["cycles"] != 1e9 || counters["instructions"] != 2.5e9 {
		t.Fatalf("cycles/instructions = %v", counters)
	}
	if !almostEqual(counters["ipc"], 2.5, 1e-6) {
		t.Fatalf("ipc = %v, want 2.5", counters["ipc"])
	}
	if counters["cache-misses"] != 50000 || counters["llc-load-misses"] != 12500 {
		t.Fatalf("cache counters = %v", counters)
	}

	// Hybrid CPU PMU names sum together into canonical keys.
	hybrid := "400,,cpu_core/cycles/,100,100.00\n600,,cpu_atom/cycles/,100,100.00\n1500,,cpu_core/instructions/,100,100.00\n500,,cpu_atom/instructions/,100,100.00\n"
	hc, ok := parsePerfCSV(hybrid)
	if !ok || hc["cycles"] != 1000 || hc["instructions"] != 2000 || !almostEqual(hc["ipc"], 2.0, 1e-6) {
		t.Fatalf("hybrid counters = %v (ok=%v)", hc, ok)
	}

	if _, ok := parsePerfCSV("<not supported>,,cycles,0,0.00\n"); ok {
		t.Fatal("expected <not supported>-only output to return ok = false")
	}
}

func TestPerfSamplerLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		hw := newHardwareSession(&v1.BenchmarkHardwareOptions{SamplePerf: true}, "", "", nil)
		hw.startPerf(context.Background(), os.Getpid())
		summary := hw.stop()
		if summary.GetPerfSampled() || !strings.Contains(summary.GetPerfUnavailableReason(), "Linux") {
			t.Fatalf("unexpected non-Linux perf summary: %+v", summary)
		}
		return
	}

	dir := t.TempDir()
	// 1. Fake perf script that passes probe and emits CSV on SIGINT.
	goodPerf := filepath.Join(dir, "perf-ok")
	goodScript := `#!/bin/sh
case "$*" in
  *"-- true"*)
    echo "1000,,cycles,100,100.00" >&2
    echo "2000,,instructions,100,100.00" >&2
    exit 0
    ;;
  *)
    trap 'echo "500000,,cycles,200,100.00" >&2; echo "1000000,,instructions,200,100.00" >&2; echo "42,,cache-misses,200,100.00" >&2; echo "7,,LLC-load-misses,200,100.00" >&2; exit 0' INT TERM
    while true; do sleep 1; done
    ;;
esac
`
	if err := os.WriteFile(goodPerf, []byte(goodScript), 0o755); err != nil {
		t.Fatal(err)
	}

	hw := newHardwareSession(&v1.BenchmarkHardwareOptions{SamplePerf: true}, "", goodPerf, nil)
	hw.startPerf(context.Background(), os.Getpid())
	time.Sleep(50 * time.Millisecond)
	summary := hw.stop()
	if !summary.GetPerfSampled() {
		t.Fatalf("expected perf_sampled = true, reason = %q", summary.GetPerfUnavailableReason())
	}
	if !almostEqual(summary.GetPerfCounters()["ipc"], 2.0, 1e-6) || summary.GetPerfCounters()["llc-load-misses"] != 7 {
		t.Fatalf("unexpected perf counters: %v", summary.GetPerfCounters())
	}

	// 2. Fake perf script that is blocked by kernel permissions.
	blockedPerf := filepath.Join(dir, "perf-blocked")
	blockedScript := `#!/bin/sh
echo "Access to performance monitoring and observability operations is limited." >&2
exit 255
`
	if err := os.WriteFile(blockedPerf, []byte(blockedScript), 0o755); err != nil {
		t.Fatal(err)
	}
	hwBlocked := newHardwareSession(&v1.BenchmarkHardwareOptions{SamplePerf: true}, "", blockedPerf, nil)
	hwBlocked.startPerf(context.Background(), os.Getpid())
	blockedSummary := hwBlocked.stop()
	if blockedSummary.GetPerfSampled() {
		t.Fatal("expected perf_sampled = false when blocked")
	}
	if blockedSummary.GetPerfUnavailableReason() == "" {
		t.Fatal("expected non-empty perf_unavailable_reason when blocked")
	}
}

type staticTelemetryProbe struct {
	tel *v1.TelemetryCapabilities
}

func (staticTelemetryProbe) ID() string               { return "telemetry" }
func (staticTelemetryProbe) Description() string      { return "static telemetry" }
func (staticTelemetryProbe) Runs(string, string) bool { return true }
func (p staticTelemetryProbe) Run(context.Context) host.Result {
	return host.Result{Status: v1.ProbeStatus_PROBE_STATUS_OK, Telemetry: p.tel}
}

func TestPhaseSeparatedTelemetryMultiGPUDmonPreflightAndDownsample(t *testing.T) {
	// 1. Multi-GPU dmon parsing attributes RX/TX per GPU index.
	dmonOut := "# gpu  rxpci  txpci\n# Idx   MB/s   MB/s\n    0    420    150\n    1    180     90\n"
	byGPU, ok := parseNvidiaDmonPCIeByGPU([]byte(dmonOut))
	if !ok || len(byGPU) != 2 || byGPU[0][0] != 150 || byGPU[0][1] != 420 || byGPU[1][0] != 90 || byGPU[1][1] != 180 {
		t.Fatalf("parseNvidiaDmonPCIeByGPU = %+v ok=%v", byGPU, ok)
	}

	// 2. Phase-separated hardware aggregation retains loading vs prefill vs decode separately from whole-run stats.
	hw := newHardwareSession(&v1.BenchmarkHardwareOptions{SampleGpu: true}, "", "", nil)
	hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, "")
	hw.onGPUPoll([]gpuSampleRow{{deviceID: "gpu0", gpuUtil: 2, hasGPUUtil: true, memUtil: 1, hasMemUtil: true, vramBytes: 10 << 30, hasVRAM: true, powerWatts: 50, hasPower: true}})
	hw.onGPUPoll([]gpuSampleRow{{deviceID: "gpu0", gpuUtil: 4, hasGPUUtil: true, memUtil: 2, hasMemUtil: true, vramBytes: 12 << 30, hasVRAM: true, powerWatts: 60, hasPower: true}})

	g1 := hw.enterOnlineRequest("case-1")
	hw.onGPUPoll([]gpuSampleRow{{deviceID: "gpu0", gpuUtil: 95, hasGPUUtil: true, memUtil: 70, hasMemUtil: true, vramBytes: 24 << 30, hasVRAM: true, powerWatts: 420, hasPower: true, pcieGen: 5, pcieWidth: 16, pcieTxMbps: 800, hasPCIeTx: true, pcieRxMbps: 1200, hasPCIeRx: true}})
	// Second concurrent request enters prefill while g1 moves to decode -> MIXED!
	g1.firstToken()
	hw.onGPUPoll([]gpuSampleRow{{deviceID: "gpu0", gpuUtil: 78, hasGPUUtil: true, memUtil: 88, hasMemUtil: true, vramBytes: 24 << 30, hasVRAM: true, powerWatts: 340, hasPower: true}})
	g2 := hw.enterOnlineRequest("case-1")
	hw.onGPUPoll([]gpuSampleRow{{deviceID: "gpu0", gpuUtil: 90, hasGPUUtil: true, memUtil: 82, hasMemUtil: true, vramBytes: 24 << 30, hasVRAM: true, powerWatts: 380, hasPower: true}})
	g1.done()
	g2.done()

	sum := hw.stop()
	if sum.GetTelemetrySampleCount() != 5 {
		t.Fatalf("TelemetrySampleCount = %d, want 5", sum.GetTelemetrySampleCount())
	}
	byPhase := map[v1.BenchmarkPhase]*v1.BenchmarkPhaseHardware{}
	for _, p := range sum.GetPhases() {
		byPhase[p.GetPhase()] = p
	}
	if ld := byPhase[v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING]; ld == nil || ld.GetSampleCount() != 2 || !almostEqual(ld.GetGpuUtilAvgPct(), 3.0, 1e-6) || !almostEqual(ld.GetGpuPowerAvgWatts(), 55.0, 1e-6) {
		t.Fatalf("loading phase = %+v", ld)
	}
	if pf := byPhase[v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL]; pf == nil || pf.GetSampleCount() != 1 || !almostEqual(pf.GetGpuUtilAvgPct(), 95.0, 1e-6) || !almostEqual(pf.GetPcieRxMbpsAvg(), 1200.0, 1e-6) {
		t.Fatalf("prefill phase = %+v", pf)
	}
	if dc := byPhase[v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE]; dc == nil || dc.GetSampleCount() != 1 || !almostEqual(dc.GetGpuUtilAvgPct(), 78.0, 1e-6) {
		t.Fatalf("decode phase = %+v", dc)
	}
	if mx := byPhase[v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED]; mx == nil || mx.GetSampleCount() != 1 || !almostEqual(mx.GetGpuUtilAvgPct(), 90.0, 1e-6) {
		t.Fatalf("mixed phase = %+v", mx)
	}

	// 3. Downsampling preserves endpoints and respects maxPoints.
	many := make([]*v1.BenchmarkTelemetrySample, 50)
	for i := range many {
		many[i] = &v1.BenchmarkTelemetrySample{OffsetMs: uint64(i * 100)}
	}
	ds := downsampleTelemetry(many, 10)
	if len(ds) != 10 || ds[0].GetOffsetMs() != 0 || ds[len(ds)-1].GetOffsetMs() != 4900 {
		t.Fatalf("downsampleTelemetry len=%d first=%d last=%d", len(ds), ds[0].GetOffsetMs(), ds[len(ds)-1].GetOffsetMs())
	}

	// 4. Manager perf preflight surfaces perfUnavailableReason immediately before completion.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	database, err := db.Open(filepath.Join(t.TempDir(), "preflight.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	prober := host.New([]host.Probe{staticTelemetryProbe{tel: &v1.TelemetryCapabilities{
		PerfAvailable:         false,
		PerfUnavailableReason: "perf_event_open blocked by seccomp",
		PerfHint:              "grant CAP_PERFMON",
	}}}, nil, time.Minute)
	mgr := &Manager{
		DB:     database,
		Host:   prober,
		Tasks:  tasks.New(ctx, nil, database, events.New()),
		Events: events.New(),
	}
	run := &v1.BenchmarkRun{
		Id:              "b-preflight",
		HardwareOptions: &v1.BenchmarkHardwareOptions{SamplePerf: true},
	}
	notice := mgr.applyPerfPreflight(ctx, run)
	if !strings.Contains(notice, "CAP_PERFMON") || run.GetHardware().GetPerfUnavailableReason() != "perf_event_open blocked by seccomp" {
		t.Fatalf("applyPerfPreflight notice=%q hw=%+v", notice, run.GetHardware())
	}

	// 5. CompactComparison and SelectComparisonFields.
	base := &v1.BenchmarkRun{
		Id: "b1", Name: "base", Params: map[string]string{"n_ubatch": "256"},
		Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 50},
		Trials:  []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 50}},
	}
	cand := &v1.BenchmarkRun{
		Id: "b2", Name: "cand", Params: map[string]string{"n_ubatch": "512"},
		Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 100},
		Trials:  []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 100}},
	}
	fullCmp := CompareRuns(base, cand)
	compactCmp := CompactComparison(fullCmp)
	if len(compactCmp.GetBaseline().GetTrials()) != 0 || len(compactCmp.GetBaseline().GetParams()) != 0 || len(compactCmp.GetParamDiffs()) != 1 || len(compactCmp.GetTrials()) != 1 {
		t.Fatalf("CompactComparison unexpected: %+v", compactCmp)
	}
	sel, err := SelectComparisonFields(compactCmp, []string{"summary", "param_diffs"})
	if err != nil {
		t.Fatal(err)
	}
	if sel.GetDecodeSpeedup() != 2.0 || len(sel.GetParamDiffs()) != 1 || sel.GetBaseline() != nil || len(sel.GetTrials()) != 0 {
		t.Fatalf("SelectComparisonFields unexpected: %+v", sel)
	}
	if _, err := SelectComparisonFields(compactCmp, []string{"nope"}); !errors.Is(err, ErrInvalidField) {
		t.Fatalf("expected ErrInvalidField, got %v", err)
	}
}

func TestHardwareSessionConcurrentRaceAndCapWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	dir := t.TempDir()
	fakeSMI := filepath.Join(dir, "nvidia-smi")
	script := "#!/bin/sh\necho '0, GPU-0, 75, 50, 16384, 280.0, 2100, 9500, P0, 62, 5, 16'\n"
	if err := os.WriteFile(fakeSMI, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prober := host.New(nil, nil, time.Minute)
	hw := newHardwareSession(&v1.BenchmarkHardwareOptions{
		SampleGpu:        true,
		SamplePerf:       true,
		SampleIntervalMs: 50,
	}, fakeSMI, filepath.Join(dir, "missing-perf"), []*v1.Device{{Id: "GPU-0", Vendor: "nvidia", Facts: map[string]string{"index": "0"}}})

	ctx := context.Background()
	hw.setPhase(v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, "")
	hw.startGPU(ctx)

	var wg sync.WaitGroup
	// Concurrently update localRatioFn, host, startPerf, and drive overlapping online phase guards.
	wg.Add(1)
	go func() {
		defer wg.Done()
		hw.setHost(prober)
		hw.setLocalRatioFn(func() (uint64, float64) { return 4 << 30, 0.99 })
		hw.startPerf(ctx, os.Getpid())
	}()
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				g := hw.enterOnlineRequest("case-race")
				time.Sleep(2 * time.Millisecond)
				g.firstToken()
				g.firstToken() // idempotent
				time.Sleep(2 * time.Millisecond)
				g.done()
				g.done() // idempotent
			}
		}()
	}
	wg.Wait()
	summary := hw.stop()
	if !summary.GetGpuSampled() {
		t.Fatalf("expected gpu_sampled=true, got %+v", summary)
	}

	// Verify one-time warning when sample cap is reached.
	capSess := newHardwareSession(&v1.BenchmarkHardwareOptions{SampleGpu: true}, "", "", nil)
	capSess.samples = make([]*v1.BenchmarkTelemetrySample, maxTelemetrySamples)
	row := []gpuSampleRow{{deviceID: "gpu0", gpuUtil: 50, hasGPUUtil: true}}
	capSess.recordSample(row, nil)
	capSess.recordSample(row, nil)
	capSummary := capSess.stop()
	capWarns := 0
	for _, w := range capSummary.GetWarnings() {
		if strings.Contains(w, "sample cap") {
			capWarns++
		}
	}
	if capWarns != 1 {
		t.Fatalf("expected exactly 1 sample-cap warning, got %d (%v)", capWarns, capSummary.GetWarnings())
	}
}

func TestAggregatePhaseHardwareIncludesZeroPCIePolls(t *testing.T) {
	samples := []*v1.BenchmarkTelemetrySample{
		{OffsetMs: 0, Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, Gpus: []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: 80, PcieTxMbps: 0, PcieRxMbps: 0}}},
		{OffsetMs: 500, Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, Gpus: []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: 80, PcieTxMbps: 0, PcieRxMbps: 0}}},
		{OffsetMs: 1000, Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, Gpus: []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: 80, PcieTxMbps: 1000, PcieRxMbps: 2000}}},
		{OffsetMs: 1500, Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, Gpus: []*v1.GpuTelemetrySample{{DeviceId: "gpu0", GpuUtilPct: 80, PcieTxMbps: 1000, PcieRxMbps: 2000}}},
	}
	phases := aggregatePhaseHardware(samples, nil, true)
	if len(phases) != 1 {
		t.Fatalf("expected 1 phase, got %d", len(phases))
	}
	if !almostEqual(phases[0].GetPcieTxMbpsAvg(), 500.0, 1e-6) || !almostEqual(phases[0].GetPcieRxMbpsAvg(), 1000.0, 1e-6) {
		t.Fatalf("phase PCIe avg = tx %.1f rx %.1f, want 500 / 1000 (including zero polls)", phases[0].GetPcieTxMbpsAvg(), phases[0].GetPcieRxMbpsAvg())
	}
	if !almostEqual(phases[0].GetPcieTxMbpsPeak(), 1000.0, 1e-6) || !almostEqual(phases[0].GetPcieRxMbpsPeak(), 2000.0, 1e-6) {
		t.Fatalf("phase PCIe peak = tx %.1f rx %.1f, want 1000 / 2000", phases[0].GetPcieTxMbpsPeak(), phases[0].GetPcieRxMbpsPeak())
	}
}

func TestSelectComparisonFieldsDedupAndBlank(t *testing.T) {
	base := &v1.BenchmarkRun{Id: "b1", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 50}, Params: map[string]string{"a": "1"}, Trials: []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 50}}}
	cand := &v1.BenchmarkRun{Id: "b2", Summary: &v1.BenchmarkSummary{DecodeTokensPerSecond: 100}, Params: map[string]string{"a": "2"}, Trials: []*v1.BenchmarkTrial{{Name: "t1", DecodeTokensPerSecond: 100}}}
	cmp := CompareRuns(base, cand)

	deduped, err := SelectComparisonFields(cmp, []string{"trials", "TRIALS", "param_diffs", "param_diffs"})
	if err != nil {
		t.Fatal(err)
	}
	if len(deduped.GetTrials()) != 1 || len(deduped.GetParamDiffs()) != 1 {
		t.Fatalf("expected deduplicated trials and param_diffs, got trials=%d param_diffs=%d", len(deduped.GetTrials()), len(deduped.GetParamDiffs()))
	}

	blank, err := SelectComparisonFields(cmp, []string{"", "   "})
	if err != nil {
		t.Fatal(err)
	}
	if blank.GetDecodeSpeedup() != 2.0 || blank.GetBaseline() == nil || len(blank.GetTrials()) != 1 {
		t.Fatalf("blank fields should return comparison unmodified, got %+v", blank)
	}
}

func TestDownsampleTelemetryPreservesBoundariesAndPeaks(t *testing.T) {
	samples := make([]*v1.BenchmarkTelemetrySample, 100)
	for i := range samples {
		ph := v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE
		if i < 20 {
			ph = v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING
		} else if i < 40 {
			ph = v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL
		}
		power := 100.0
		if i == 73 {
			power = 550.0 // transient power spike inside DECODE
		}
		samples[i] = &v1.BenchmarkTelemetrySample{
			OffsetMs: uint64(i * 100),
			Phase:    ph,
			Gpus:     []*v1.GpuTelemetrySample{{DeviceId: "gpu0", PowerWatts: power}},
		}
	}

	ds := downsampleTelemetry(samples, 14)
	if len(ds) != 14 {
		t.Fatalf("len(ds) = %d, want 14", len(ds))
	}
	seenOffsets := map[uint64]bool{}
	for i, s := range ds {
		seenOffsets[s.GetOffsetMs()] = true
		if i > 0 && s.GetOffsetMs() <= ds[i-1].GetOffsetMs() {
			t.Fatalf("non-monotonic offset at %d: %d <= %d", i, s.GetOffsetMs(), ds[i-1].GetOffsetMs())
		}
	}
	// Endpoints (0, 99), phase boundaries (19, 20, 39, 40), and transient spike (73) must all survive.
	for _, wantIdx := range []int{0, 19, 20, 39, 40, 73, 99} {
		if !seenOffsets[uint64(wantIdx*100)] {
			t.Fatalf("missing critical index %d (offset %d) in downsampled telemetry", wantIdx, wantIdx*100)
		}
	}
}

func TestHardwareSessionSnapshotWindowAndTrialMetrics(t *testing.T) {
	base := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	hw := &hardwareSession{
		startedAt:      base,
		totalVRAMBytes: 32 << 30,
		pcieSeen:       true,
		samples: []*v1.BenchmarkTelemetrySample{
			{
				TimestampMs: base.Add(100 * time.Millisecond).UnixMilli(),
				OffsetMs:    100,
				Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
				TrialName:   "pt1",
				Gpus: []*v1.GpuTelemetrySample{{
					DeviceId:      "GPU-0",
					GpuUtilPct:    40,
					MemUtilPct:    30,
					VramUsedBytes: 10 << 30,
					PowerWatts:    150,
					PcieTxMbps:    200,
					PcieRxMbps:    100,
				}},
				Cpu: &v1.CpuTelemetrySample{
					PerfDeltas: map[string]float64{"cycles": 1000, "instructions": 1500},
				},
			},
			{
				TimestampMs: base.Add(2000 * time.Millisecond).UnixMilli(),
				OffsetMs:    2000,
				Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
				TrialName:   "pt2",
				Gpus: []*v1.GpuTelemetrySample{{
					DeviceId:      "GPU-0",
					GpuUtilPct:    90,
					MemUtilPct:    80,
					VramUsedBytes: 24 << 30,
					PowerWatts:    300,
					PcieTxMbps:    800,
					PcieRxMbps:    600,
				}},
				Cpu: &v1.CpuTelemetrySample{
					PerfDeltas: map[string]float64{"cycles": 2000, "instructions": 4000},
				},
			},
		},
	}

	win1 := hw.snapshotWindow(base, base.Add(1*time.Second), "")
	if win1 == nil || !win1.GetGpuSampled() || win1.GetGpuVramPeakBytes() != (10<<30) || !almostEqual(win1.GetGpuPowerActiveAvgWatts(), 150, 1e-6) {
		t.Fatalf("unexpected win1: %+v", win1)
	}
	if !win1.GetPerfSampled() || !almostEqual(win1.GetPerfCounters()["ipc"], 1.5, 1e-6) {
		t.Fatalf("unexpected win1 perf: %+v", win1.GetPerfCounters())
	}

	win2 := hw.snapshotWindow(base.Add(1500*time.Millisecond), base.Add(3*time.Second), "")
	if win2 == nil || win2.GetGpuVramPeakBytes() != (24<<30) || !almostEqual(win2.GetGpuUtilActiveAvgPct(), 90, 1e-6) {
		t.Fatalf("unexpected win2: %+v", win2)
	}
	if !almostEqual(win2.GetPerfCounters()["ipc"], 2.0, 1e-6) {
		t.Fatalf("unexpected win2 ipc: %+v", win2.GetPerfCounters())
	}

	tr := &v1.BenchmarkTrial{Name: "pt2", DecodeTokensPerSecond: 60}
	enrichTrialHardware(tr, win2, 32<<30)
	if tr.GetVramHeadroomBytes() != (8<<30) {
		t.Fatalf("vram_headroom_bytes = %d, want 8 GiB", tr.GetVramHeadroomBytes())
	}
	if !almostEqual(tr.GetEnergyJoulesPerToken(), 5.0, 1e-6) {
		t.Fatalf("energy_joules_per_token = %v, want 5.0 (300W / 60 tok/s)", tr.GetEnergyJoulesPerToken())
	}

	// Headroom clamps at 0 if peak exceeds configured total.
	trOverflow := &v1.BenchmarkTrial{Name: "overflow", DecodeTokensPerSecond: 50}
	enrichTrialHardware(trOverflow, win2, 20<<30)
	if trOverflow.GetVramHeadroomBytes() != 0 {
		t.Fatalf("expected clamped headroom 0, got %d", trOverflow.GetVramHeadroomBytes())
	}
}

func TestHardwareSessionSnapshotWindowActivePhaseSpanAndPerfWarningDedup(t *testing.T) {
	base := time.Date(2026, 9, 1, 14, 0, 0, 0, time.UTC)
	hw := &hardwareSession{
		startedAt:      base,
		totalVRAMBytes: 32 << 30,
		curPhase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
		spans: []*v1.BenchmarkPhaseSpan{
			{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, StartOffsetMs: 0, EndOffsetMs: 500},
			// Active unclosed DECODE span whose EndOffsetMs equals StartOffsetMs until phase changes.
			{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, StartOffsetMs: 500, EndOffsetMs: 500},
		},
		samples: []*v1.BenchmarkTelemetrySample{
			{
				TimestampMs: base.Add(800 * time.Millisecond).UnixMilli(),
				OffsetMs:    800,
				Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
				Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "GPU-0", GpuUtilPct: 80, PowerWatts: 200, VramUsedBytes: 12 << 30}},
			},
			{
				TimestampMs: base.Add(1800 * time.Millisecond).UnixMilli(),
				OffsetMs:    1800,
				Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
				Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "GPU-0", GpuUtilPct: 90, PowerWatts: 250, VramUsedBytes: 12 << 30}},
			},
		},
	}

	// Point 1 window [500ms, 1200ms] must project the active DECODE span and report non-zero duration & metrics.
	w1 := hw.snapshotWindow(base.Add(500*time.Millisecond), base.Add(1200*time.Millisecond), "")
	if w1 == nil || len(w1.GetPhases()) != 1 || w1.GetPhases()[0].GetPhase() != v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE || w1.GetPhases()[0].GetDurationMs() != 700 {
		t.Fatalf("point 1 active span phases = %+v", w1.GetPhases())
	}
	// Point 2 window [1200ms, 2200ms] must also project the still-active DECODE span.
	w2 := hw.snapshotWindow(base.Add(1200*time.Millisecond), base.Add(2200*time.Millisecond), "")
	if w2 == nil || len(w2.GetPhases()) != 1 || w2.GetPhases()[0].GetPhase() != v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE || w2.GetPhases()[0].GetDurationMs() != 1000 {
		t.Fatalf("point 2 active span phases = %+v", w2.GetPhases())
	}

	// Verify mergePerfSummary (called by detachPerf) deduplicates repeated perf warnings across load groups.
	hw.mergePerfSummary(&v1.BenchmarkHardwareSummary{
		PerfUnavailableReason: "perf blocked by seccomp",
		Warnings:              []string{"perf blocked by seccomp"},
	})
	hw.mergePerfSummary(&v1.BenchmarkHardwareSummary{
		PerfUnavailableReason: "perf blocked by seccomp",
		Warnings:              []string{"perf blocked by seccomp"},
	})
	if len(hw.perfWarnings) != 1 {
		t.Fatalf("expected deduplicated perfWarnings (len 1), got %v", hw.perfWarnings)
	}
}
