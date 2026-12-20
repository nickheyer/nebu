//go:build linux

package bench

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const (
	perfProbeTimeout = 3 * time.Second
	perfStopTimeout  = 5 * time.Second
)

type perfHandle struct {
	unavailableReason string
	warnings          []string

	cmd      *exec.Cmd
	stderr   bytes.Buffer
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
}

func probePerf(ctx context.Context, perfBin string) (string, string) {
	binName := cmp.Or(perfBin, "perf")
	binPath, err := exec.LookPath(binName)
	if err != nil {
		return "", fmt.Sprintf("%s binary not found in PATH", binName)
	}
	paranoid := readPerfParanoid()

	pctx, cancel := context.WithTimeout(ctx, perfProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", "cycles,instructions", "--", "true")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	out := strings.TrimSpace(stderr.String())
	if err != nil {
		return "", formatPerfUnavailable(paranoid, out, err)
	}
	if counters, ok := parsePerfCSV(out); !ok || len(counters) == 0 {
		return "", formatPerfUnavailable(paranoid, out, nil)
	}
	return binPath, ""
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
		return fmt.Sprintf("perf stat blocked by kernel permissions (perf_event_paranoid=%s; lower to <=1 or grant CAP_PERFMON)", paranoid)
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
	binPath, reason := probePerf(ctx, perfBin)
	if reason != "" {
		return &perfHandle{unavailableReason: reason}
	}
	pctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", perfEvents, "-p", strconv.Itoa(pid))
	h := &perfHandle{
		cmd:    cmd,
		cancel: cancel,
		done:   make(chan struct{}),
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
	counters, ok := parsePerfCSV(h.stderr.String())
	if !ok {
		summary.PerfSampled = false
		summary.PerfUnavailableReason = formatPerfUnavailable(readPerfParanoid(), h.stderr.String(), nil)
		return
	}
	summary.PerfSampled = true
	summary.PerfCounters = counters
}
