package bench

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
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
		if strings.Contains(w, "pcie") {
			foundFallbackWarn = true
		}
	}
	if !foundFallbackWarn {
		t.Fatalf("expected fallback warning about pcie, got %v", summary.GetWarnings())
	}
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
