//go:build linux

package probes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/unix"

	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	telemetryPerfHint = "grant CAP_PERFMON, allow perf_event_open in container seccomp, set kernel.perf_event_paranoid<=2, or configure benchmarks.perf_bin / NEBU_BENCHMARKS_PERF_BIN"
	perfProbeTimeout  = 2 * time.Second
)

// FindPerfBinary locates a usable Linux perf executable from explicit, PATH, or
// standard kernel-matched linux-tools directories.
func FindPerfBinary(explicit string) string {
	explicit = strings.TrimSpace(explicit)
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

// ProbeTelemetry checks Linux perf PMU counter permissions and NVML PCIe throughput support.
func ProbeTelemetry(ctx context.Context, perfBin string) *v1.TelemetryCapabilities {
	caps := &v1.TelemetryCapabilities{
		PerfEventParanoid: readPerfEventParanoid(),
	}
	probePerfCapability(ctx, perfBin, caps)
	probeNVMLCapability(caps)
	return caps
}

type telemetryProbe struct {
	perfBin string
}

func (telemetryProbe) ID() string          { return "telemetry" }
func (telemetryProbe) Description() string { return "Hardware benchmark telemetry (Linux perf and NVML PCIe)" }
func (telemetryProbe) Runs(osName, _ string) bool {
	return osName == "linux"
}

func (p telemetryProbe) Run(ctx context.Context) host.Result {
	caps := ProbeTelemetry(ctx, p.perfBin)
	var parts []string
	if caps.GetPerfAvailable() {
		scope := "user"
		if caps.GetPerfKernelCounters() {
			scope = "kernel+user"
		}
		parts = append(parts, fmt.Sprintf("perf ok (%s, %s)", caps.GetPerfBackend(), scope))
	} else {
		parts = append(parts, "perf unavailable")
	}
	if caps.GetNvmlAvailable() {
		if caps.GetPcieThroughputAvailable() {
			parts = append(parts, "NVML PCIe ok")
		} else {
			parts = append(parts, "NVML ok (PCIe throughput unavailable)")
		}
	}
	res := found(nil, nil, nil, strings.Join(parts, "; "))
	res.Telemetry = caps
	return res
}

func probePerfCapability(ctx context.Context, explicitBin string, caps *v1.TelemetryCapabilities) {
	explicitBin = strings.TrimSpace(explicitBin)
	binPath := FindPerfBinary(explicitBin)
	caps.PerfBinary = binPath

	if explicitBin != "" {
		if binPath == "" {
			caps.PerfUnavailableReason = fmt.Sprintf("configured perf binary %q not found", explicitBin)
			caps.PerfHint = "verify benchmarks.perf_bin / NEBU_BENCHMARKS_PERF_BIN points to an executable perf binary"
			return
		}
		if kernelOK, userOK, reason := probePerfCLIStatus(ctx, binPath, caps.GetPerfEventParanoid()); kernelOK || userOK {
			caps.PerfAvailable = true
			caps.PerfBackend = "perf"
			caps.PerfKernelCounters = kernelOK
			caps.PerfUserCounters = userOK
			return
		} else {
			caps.PerfUnavailableReason = reason
			caps.PerfHint = telemetryPerfHint
			return
		}
	}

	// Probe native perf_event_open directly on the current thread first (zero subprocess cost).
	kernelOK, userOK, nativeReason := probeNativePerfEventOpen(caps.GetPerfEventParanoid())
	if kernelOK || userOK {
		caps.PerfAvailable = true
		caps.PerfBackend = "perf_event_open"
		caps.PerfKernelCounters = kernelOK
		caps.PerfUserCounters = userOK
		return
	}

	// Fall back to discovered perf CLI binary if present (for example when perf carries file capabilities).
	if binPath != "" {
		if cliKernel, cliUser, cliReason := probePerfCLIStatus(ctx, binPath, caps.GetPerfEventParanoid()); cliKernel || cliUser {
			caps.PerfAvailable = true
			caps.PerfBackend = "perf"
			caps.PerfKernelCounters = cliKernel
			caps.PerfUserCounters = cliUser
			return
		} else if cliReason != "" {
			caps.PerfUnavailableReason = cliReason
			caps.PerfHint = telemetryPerfHint
			return
		}
	}

	caps.PerfUnavailableReason = nativeReason
	caps.PerfHint = telemetryPerfHint
}

func probeNativePerfEventOpen(paranoid string) (kernelOK, userOK bool, reason string) {
	openCycle := func(excludeKernel bool) error {
		bits := uint64(unix.PerfBitDisabled | unix.PerfBitExcludeHv)
		if excludeKernel {
			bits |= unix.PerfBitExcludeKernel
		}
		attr := &unix.PerfEventAttr{
			Type:   unix.PERF_TYPE_HARDWARE,
			Size:   unix.PERF_ATTR_SIZE_VER0,
			Config: unix.PERF_COUNT_HW_CPU_CYCLES,
			Bits:   bits,
		}
		fd, err := unix.PerfEventOpen(attr, 0, -1, -1, unix.PERF_FLAG_FD_CLOEXEC)
		if err != nil {
			return err
		}
		_ = unix.Close(fd)
		return nil
	}

	if err := openCycle(false); err == nil {
		return true, true, ""
	}
	err := openCycle(true)
	if err == nil {
		return false, true, ""
	}
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		if paranoid != "" {
			return false, false, fmt.Sprintf("perf_event_open blocked by kernel permissions (perf_event_paranoid=%s)", paranoid)
		}
		return false, false, fmt.Sprintf("perf_event_open blocked by permissions (%v)", err)
	case errors.Is(err, unix.ENOSYS):
		return false, false, "perf_event_open blocked by seccomp or unsupported by kernel (ENOSYS)"
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
		return false, false, fmt.Sprintf("hardware PMU counters unavailable in this environment (%v)", err)
	default:
		return false, false, fmt.Sprintf("perf_event_open failed: %v", err)
	}
}

func probePerfCLIStatus(ctx context.Context, binPath, paranoid string) (kernelOK, userOK bool, reason string) {
	tryEvents := func(events string) (string, error, bool) {
		pctx, cancel := context.WithTimeout(ctx, perfProbeTimeout)
		defer cancel()
		cmd := exec.CommandContext(pctx, binPath, "stat", "-x", ",", "-e", events, "--", "true")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := proc.Run(cmd)
		out := strings.TrimSpace(stderr.String())
		if err != nil {
			return out, err, false
		}
		for _, line := range strings.Split(out, "\n") {
			fields := strings.Split(strings.TrimSpace(line), ",")
			if len(fields) >= 3 && fields[0] != "" && !strings.HasPrefix(fields[0], "<") && !strings.HasPrefix(line, "#") {
				return out, nil, true
			}
		}
		return out, nil, false
	}

	out, err, ok := tryEvents("cycles,instructions")
	if ok {
		return true, true, ""
	}
	if _, _, okUser := tryEvents("cycles:u,instructions:u"); okUser {
		return false, true, ""
	}
	lower := strings.ToLower(out)
	if paranoid != "" && (strings.Contains(lower, "paranoid") || strings.Contains(lower, "permission") || strings.Contains(lower, "not permitted") || strings.Contains(lower, "access to performance")) {
		return false, false, fmt.Sprintf("perf stat blocked by kernel permissions (perf_event_paranoid=%s)", paranoid)
	}
	if out != "" {
		for _, line := range strings.Split(out, "\n") {
			if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
				return false, false, "perf stat unavailable: " + t
			}
		}
	}
	if err != nil {
		return false, false, fmt.Sprintf("perf stat probe failed: %v", err)
	}
	return false, false, "perf stat returned no readable hardware counters"
}

func readPerfEventParanoid() string {
	data, err := os.ReadFile("/proc/sys/kernel/perf_event_paranoid")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

type nvmlProbeBindings struct {
	ready       bool
	loadErr     string
	initV2      func() uint32
	shutdown    func() uint32
	getCount    func(*uint32) uint32
	getHandle   func(uint32, *uintptr) uint32
	getPCIe     func(uintptr, uint32, *uint32) uint32
	hasGetPCIe  bool
}

var (
	nvmlProbeOnce sync.Once
	nvmlProbeLib  nvmlProbeBindings
)

func loadNVMLProbeBindings() *nvmlProbeBindings {
	nvmlProbeOnce.Do(func() {
		candidates := []string{
			"libnvidia-ml.so.1",
			"/usr/lib64/libnvidia-ml.so.1",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/libnvidia-ml.so.1",
		}
		var handle uintptr
		var lastErr error
		for _, path := range candidates {
			h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil {
				handle = h
				break
			}
			lastErr = err
		}
		if handle == 0 {
			if lastErr != nil {
				nvmlProbeLib.loadErr = "NVML library unavailable: " + lastErr.Error()
			} else {
				nvmlProbeLib.loadErr = "libnvidia-ml.so.1 not found"
			}
			return
		}
		bind := func(fn any, names ...string) bool {
			for _, name := range names {
				if sym, err := purego.Dlsym(handle, name); err == nil && sym != 0 {
					purego.RegisterFunc(fn, sym)
					return true
				}
			}
			return false
		}
		if !bind(&nvmlProbeLib.initV2, "nvmlInit_v2", "nvmlInit") ||
			!bind(&nvmlProbeLib.shutdown, "nvmlShutdown") ||
			!bind(&nvmlProbeLib.getCount, "nvmlDeviceGetCount_v2", "nvmlDeviceGetCount") ||
			!bind(&nvmlProbeLib.getHandle, "nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex") {
			nvmlProbeLib.loadErr = "NVML core symbols missing in libnvidia-ml.so.1"
			return
		}
		nvmlProbeLib.hasGetPCIe = bind(&nvmlProbeLib.getPCIe, "nvmlDeviceGetPcieThroughput")
		nvmlProbeLib.ready = true
	})
	return &nvmlProbeLib
}

func probeNVMLCapability(caps *v1.TelemetryCapabilities) {
	lib := loadNVMLProbeBindings()
	if !lib.ready {
		caps.NvmlAvailable = false
		caps.PcieThroughputAvailable = false
		caps.PcieUnavailableReason = lib.loadErr
		return
	}
	if rc := lib.initV2(); rc != 0 {
		caps.PcieUnavailableReason = fmt.Sprintf("nvmlInit_v2 failed (code %d)", rc)
		return
	}
	defer lib.shutdown()
	caps.NvmlAvailable = true

	var count uint32
	if rc := lib.getCount(&count); rc != 0 || count == 0 {
		caps.PcieUnavailableReason = "NVML reported no NVIDIA GPUs"
		return
	}
	if !lib.hasGetPCIe {
		caps.PcieUnavailableReason = "nvmlDeviceGetPcieThroughput symbol missing in libnvidia-ml.so.1"
		return
	}
	var dev uintptr
	if rc := lib.getHandle(0, &dev); rc != 0 || dev == 0 {
		caps.PcieUnavailableReason = fmt.Sprintf("nvmlDeviceGetHandleByIndex failed (code %d)", rc)
		return
	}
	var kbps uint32
	rc := lib.getPCIe(dev, 0, &kbps)
	switch rc {
	case 0:
		caps.PcieThroughputAvailable = true
	case 3:
		caps.PcieUnavailableReason = "NVML_ERROR_NOT_SUPPORTED (GPU or driver does not expose PCIe throughput counters)"
	case 4:
		caps.PcieUnavailableReason = "NVML_ERROR_NO_PERMISSION (insufficient permissions for PCIe throughput counters)"
	default:
		caps.PcieUnavailableReason = fmt.Sprintf("nvmlDeviceGetPcieThroughput returned error code %d", rc)
	}
}
