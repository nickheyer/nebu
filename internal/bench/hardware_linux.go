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

	"golang.org/x/sys/unix"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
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

func findPerfBinary(explicit string) string {
	if explicit != "" {
		p, err := exec.LookPath(explicit)
		if err != nil {
			return ""
		}
		return p
	}
	if p, err := exec.LookPath("perf"); err == nil {
		return p
	}
	candidates := []string{
		"/usr/bin/perf",
		"/usr/sbin/perf",
		"/usr/local/bin/perf",
		"/run/current-system/sw/bin/perf",
	}
	var uts unix.Utsname
	if unix.Uname(&uts) == nil {
		rel := unix.ByteSliceToString(uts.Release[:])
		if rel != "" {
			candidates = append(candidates, filepath.Join("/usr/lib/linux-tools-"+rel, "perf"))
			candidates = append(candidates, filepath.Join("/usr/lib/linux-tools", rel, "perf"))
		}
	}
	for _, cand := range candidates {
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand
		}
	}
	if matches, err := filepath.Glob("/usr/lib/linux-tools*/perf"); err == nil {
		for _, cand := range matches {
			if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
				return cand
			}
		}
	}
	return ""
}

func probePerfCLI(ctx context.Context, binPath string) (events string, warning string, reason string) {
	paranoid := readPerfParanoid()

	tryProbe := func(probeEvents string) (string, error, bool) {
		pctx, cancel := context.WithTimeout(ctx, perfProbeTimeout)
		defer cancel()
		cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", probeEvents, "--", "true")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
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

	// If no explicit perf binary override was set and perf is not installed, use Linux perf_event_open directly.
	binPath := findPerfBinary(perfBin)
	if binPath == "" {
		if perfBin != "" {
			return &perfHandle{unavailableReason: fmt.Sprintf("%s binary not found in PATH", perfBin)}
		}
		native, reason := startNativePerf(pid)
		if reason != "" {
			return &perfHandle{unavailableReason: reason}
		}
		return &perfHandle{native: native}
	}

	events, warn, reason := probePerfCLI(ctx, binPath)
	if reason != "" {
		// If the discovered system perf binary failed (for example, kernel-version wrapper mismatch),
		// fall back to native perf_event_open when no explicit binary override was forced.
		if perfBin == "" {
			if native, nreason := startNativePerf(pid); nreason == "" {
				return &perfHandle{native: native}
			}
		}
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
