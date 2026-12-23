//go:build linux

package bench

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lotekrelay/nebu/pkg/probes"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	perfProbeTimeout = 3 * time.Second
	perfStopTimeout  = 5 * time.Second
)

type perfHandle struct {
	unavailableReason string
	warnings          []string

	native   *nativePerfHandle
	cmd      *exec.Cmd
	stderr   bytes.Buffer
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

func probePerfCLI(ctx context.Context, binPath string) (events string, warning string, reason string) {
	paranoid := readPerfParanoid()

	tryProbe := func(probeEvents string) (string, error, bool) {
		pctx, cancel := context.WithTimeout(ctx, perfProbeTimeout)
		defer cancel()
		cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", probeEvents, "--", "true")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := proc.Run(cmd)
		out := strings.TrimSpace(stderr.String())
		if err != nil {
			return out, err, false
		}
		counters, ok := parsePerfCSV(out)
		return out, nil, ok && len(counters) > 0
	}

	out, err, ok := tryProbe("cycles,instructions")
	if ok {
		return perfEvents, "", ""
	}
	// Under default Linux perf_event_paranoid=2, user-space (:u) events succeed where kernel+user fail.
	if _, _, okUser := tryProbe("cycles:u,instructions:u"); okUser {
		warn := "collected user-space (:u) CPU PMU counters because kernel counters are restricted"
		if paranoid != "" {
			warn = fmt.Sprintf("collected user-space (:u) CPU PMU counters (perf_event_paranoid=%s restricts kernel counters)", paranoid)
		}
		return perfUserEvents, warn, ""
	}
	return "", "", formatPerfUnavailable(paranoid, out, err)
}

func readPerfParanoid() string {
	data, err := os.ReadFile("/proc/sys/kernel/perf_event_paranoid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func formatPerfUnavailable(paranoid, stderr string, err error) string {
	lower := strings.ToLower(stderr)
	if paranoid != "" && (strings.Contains(lower, "paranoid") || strings.Contains(lower, "permission") || strings.Contains(lower, "access to performance") || strings.Contains(lower, "not permitted")) {
		return fmt.Sprintf("perf stat blocked by kernel permissions (perf_event_paranoid=%s; lower to <=2 for user-space counters or grant CAP_PERFMON)", paranoid)
	}
	if strings.Contains(lower, "<not supported>") {
		return "hardware PMU counters are not supported in this environment"
	}
	if line := firstNonEmptyLine(stderr); line != "" {
		if paranoid != "" {
			return fmt.Sprintf("perf stat unavailable (perf_event_paranoid=%s): %s", paranoid, line)
		}
		return "perf stat unavailable: " + line
	}
	if err != nil {
		if paranoid != "" {
			return fmt.Sprintf("perf stat probe failed (perf_event_paranoid=%s): %v", paranoid, err)
		}
		return fmt.Sprintf("perf stat probe failed: %v", err)
	}
	return "perf stat returned no readable hardware counters"
}

func firstNonEmptyLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	return ""
}

func startPerf(ctx context.Context, perfBin string, pid int) *perfHandle {
	if pid <= 0 {
		return &perfHandle{unavailableReason: "no target process PID available for perf stat"}
	}

	explicit := strings.TrimSpace(perfBin)
	if explicit == "" {
		// Prefer native perf_event_open first (matching ProbeTelemetry) so per-sample and
		// per-phase incremental PMU counter deltas work even when the perf CLI is installed.
		native, nativeReason := startNativePerf(pid)
		if nativeReason == "" {
			return &perfHandle{native: native}
		}
		binPath := probes.FindPerfBinary("")
		if binPath == "" {
			return &perfHandle{unavailableReason: nativeReason}
		}
		return startPerfCLI(ctx, binPath, pid)
	}

	binPath := probes.FindPerfBinary(explicit)
	if binPath == "" {
		return &perfHandle{unavailableReason: fmt.Sprintf("%s binary not found in PATH", explicit)}
	}
	return startPerfCLI(ctx, binPath, pid)
}

func startPerfCLI(ctx context.Context, binPath string, pid int) *perfHandle {
	events, warn, reason := probePerfCLI(ctx, binPath)
	if reason != "" {
		return &perfHandle{unavailableReason: reason}
	}

	pctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", events, "-p", strconv.Itoa(pid))
	h := &perfHandle{
		cmd:    cmd,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	if warn != "" {
		h.warnings = append(h.warnings, warn)
	}
	cmd.Stderr = &h.stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return &perfHandle{unavailableReason: fmt.Sprintf("failed to start perf stat: %v", err)}
	}
	go func() {
		_ = cmd.Wait()
		close(h.done)
	}()
	return h
}

func (h *perfHandle) readDelta() map[string]float64 {
	if h == nil || h.native == nil {
		return nil
	}
	return h.native.readDelta()
}

func (h *perfHandle) stop(summary *v1.BenchmarkHardwareSummary) {
	if h == nil {
		return
	}
	if h.unavailableReason != "" {
		summary.PerfSampled = false
		summary.PerfUnavailableReason = h.unavailableReason
		summary.Warnings = append(summary.Warnings, h.warnings...)
		return
	}
	if h.native != nil {
		h.stopOnce.Do(func() {
			h.native.stop(summary)
		})
		summary.Warnings = append(summary.Warnings, h.warnings...)
		return
	}
	h.stopOnce.Do(func() {
		if h.cmd != nil && h.cmd.Process != nil {
			_ = h.cmd.Process.Signal(syscall.SIGINT)
		}
		select {
		case <-h.done:
		case <-time.After(perfStopTimeout):
			h.cancel()
			<-h.done
		}
		h.cancel()
	})
	summary.Warnings = append(summary.Warnings, h.warnings...)
	counters, ok := parsePerfCSV(h.stderr.String())
	if !ok {
		summary.PerfSampled = false
		summary.PerfUnavailableReason = formatPerfUnavailable(readPerfParanoid(), h.stderr.String(), nil)
		return
	}
	summary.PerfSampled = true
	summary.PerfCounters = counters
}

const linuxClkTck = 100.0

// cpuMeter tracks per-tick process CPU utilization, CPU frequency, and RSS on Linux.
type cpuMeter struct {
	mu           sync.Mutex
	pid          int
	targetCPUs   []uint32
	prevCPUSecs  float64
	prevTime     time.Time
	hasPrev      bool
}

func newCPUMeter(pid int, targetCPUs []uint32) *cpuMeter {
	return &cpuMeter{
		pid:        pid,
		targetCPUs: targetCPUs,
	}
}

func (c *cpuMeter) setPID(pid int) {
	if c == nil || pid <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pid != pid {
		c.pid = pid
		c.hasPrev = false
	}
}

func (c *cpuMeter) setTargetCPUs(cpus []uint32) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.targetCPUs = append([]uint32(nil), cpus...)
	c.mu.Unlock()
}

func (c *cpuMeter) sample(perf *perfHandle, localRatioFn func() (uint64, float64)) *v1.CpuTelemetrySample {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	pid := c.pid
	targetCPUs := c.targetCPUs
	prevSecs := c.prevCPUSecs
	prevTime := c.prevTime
	hasPrev := c.hasPrev
	c.mu.Unlock()

	now := time.Now()
	out := &v1.CpuTelemetrySample{}
	var populated bool

	if pid > 0 {
		if cpuSecs, rssBytes, ok := readProcessTreeStats(pid); ok {
			if rssBytes > 0 {
				out.RssBytes = rssBytes
				populated = true
			}
			if hasPrev {
				if dt := now.Sub(prevTime).Seconds(); dt > 0 && cpuSecs >= prevSecs {
					out.UtilPct = ((cpuSecs - prevSecs) / dt) * 100.0
					populated = true
				}
			}
			c.mu.Lock()
			if c.pid == pid {
				c.prevCPUSecs = cpuSecs
				c.prevTime = now
				c.hasPrev = true
			}
			c.mu.Unlock()
		}
	}

	if mhz := readAverageCPUFreqMHz(targetCPUs); mhz > 0 {
		out.FreqMhz = mhz
		populated = true
	}

	if localRatioFn != nil {
		rss, ratio := localRatioFn()
		if rss > 0 && out.RssBytes == 0 {
			out.RssBytes = rss
			populated = true
		}
		if ratio > 0 {
			out.LocalMemoryRatio = ratio
			populated = true
		}
	}

	if deltas := perf.readDelta(); len(deltas) > 0 {
		out.PerfDeltas = deltas
		populated = true
	}

	if !populated {
		return nil
	}
	return out
}

func readProcessTreeStats(rootPID int) (cpuSeconds float64, rssBytes uint64, ok bool) {
	pids := []int{rootPID}
	for p := range proc.Owners([]int{rootPID}) {
		if p != rootPID {
			pids = append(pids, p)
		}
	}
	pageSize := uint64(os.Getpagesize())
	for _, p := range pids {
		secs, rss, readOK := readSingleProcStat(p, pageSize)
		if readOK {
			cpuSeconds += secs
			rssBytes += rss
			ok = true
		}
	}
	return cpuSeconds, rssBytes, ok
}

func readSingleProcStat(pid int, pageSize uint64) (cpuSeconds float64, rssBytes uint64, ok bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, 0, false
	}
	s := string(data)
	closeIdx := strings.LastIndexByte(s, ')')
	if closeIdx < 0 || closeIdx+2 >= len(s) {
		return 0, 0, false
	}
	fields := strings.Fields(s[closeIdx+2:])
	// After ") ", field[0]=state (idx 3), utime=idx 14 (fields[11]), stime=idx 15 (fields[12]), rss=idx 24 (fields[21]).
	if len(fields) < 22 {
		return 0, 0, false
	}
	utime, err1 := strconv.ParseUint(fields[11], 10, 64)
	stime, err2 := strconv.ParseUint(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	rssPages, _ := strconv.ParseInt(fields[21], 10, 64)
	if rssPages > 0 {
		rssBytes = uint64(rssPages) * pageSize
	}
	return float64(utime+stime) / linuxClkTck, rssBytes, true
}

func readAverageCPUFreqMHz(targetCPUs []uint32) float64 {
	var sumKHz float64
	var count int
	readOne := func(path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
		if err == nil && v > 0 {
			sumKHz += v
			count++
		}
	}
	if len(targetCPUs) > 0 {
		for _, cpu := range targetCPUs {
			readOne(filepath.Join("/sys/devices/system/cpu", fmt.Sprintf("cpu%d", cpu), "cpufreq", "scaling_cur_freq"))
		}
	} else if matches, err := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/cpufreq/scaling_cur_freq"); err == nil {
		for _, path := range matches {
			readOne(path)
		}
	}
	if count == 0 {
		return 0
	}
	return (sumKHz / float64(count)) / 1000.0
}
