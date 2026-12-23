//go:build linux

package bench

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type nativePerfEvent struct {
	name   string
	typ    uint32
	config uint64
}

var nativePerfEvents = []nativePerfEvent{
	{name: "cycles", typ: unix.PERF_TYPE_HARDWARE, config: unix.PERF_COUNT_HW_CPU_CYCLES},
	{name: "instructions", typ: unix.PERF_TYPE_HARDWARE, config: unix.PERF_COUNT_HW_INSTRUCTIONS},
	{name: "cache-misses", typ: unix.PERF_TYPE_HARDWARE, config: unix.PERF_COUNT_HW_CACHE_MISSES},
	{
		name:   "llc-load-misses",
		typ:    unix.PERF_TYPE_HW_CACHE,
		config: unix.PERF_COUNT_HW_CACHE_LL | (unix.PERF_COUNT_HW_CACHE_OP_READ << 8) | (unix.PERF_COUNT_HW_CACHE_RESULT_MISS << 16),
	},
}

type nativePerfFD struct {
	name string
	fd   int
}

type nativePerfHandle struct {
	mu   sync.Mutex
	fds  []nativePerfFD
	prev map[string]float64
}

func listProcessTIDs(pid int) []int {
	entries, err := os.ReadDir(filepath.Join("/proc", strconv.Itoa(pid), "task"))
	if err != nil {
		return []int{pid}
	}
	tids := make([]int, 0, len(entries))
	for _, e := range entries {
		if tid, err := strconv.Atoi(e.Name()); err == nil && tid > 0 {
			tids = append(tids, tid)
		}
	}
	if len(tids) == 0 {
		return []int{pid}
	}
	return tids
}

// startNativePerf attaches user-space hardware PMU counters directly via Linux
// perf_event_open so CPU profiling works even when the perf CLI binary is not installed.
func startNativePerf(pid int) (*nativePerfHandle, string) {
	tids := listProcessTIDs(pid)
	var fds []nativePerfFD
	var permErr, unsupErr, otherErr error

	for _, tid := range tids {
		for _, ev := range nativePerfEvents {
			attr := &unix.PerfEventAttr{
				Type:   ev.typ,
				Size:   unix.PERF_ATTR_SIZE_VER0,
				Config: ev.config,
				Bits:   unix.PerfBitDisabled | unix.PerfBitInherit | unix.PerfBitExcludeKernel | unix.PerfBitExcludeHv,
			}
			fd, err := unix.PerfEventOpen(attr, tid, -1, -1, unix.PERF_FLAG_FD_CLOEXEC)
			if err != nil {
				switch {
				case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
					if permErr == nil {
						permErr = err
					}
				case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.EINVAL):
					if unsupErr == nil {
						unsupErr = err
					}
				default:
					if otherErr == nil {
						otherErr = err
					}
				}
				continue
			}
			_ = unix.IoctlSetInt(fd, unix.PERF_EVENT_IOC_RESET, 0)
			if err := unix.IoctlSetInt(fd, unix.PERF_EVENT_IOC_ENABLE, 0); err != nil {
				_ = unix.Close(fd)
				continue
			}
			fds = append(fds, nativePerfFD{name: ev.name, fd: fd})
		}
	}

	if len(fds) == 0 {
		paranoid := readPerfParanoid()
		switch {
		case permErr != nil:
			if paranoid != "" {
				return nil, fmt.Sprintf("perf_event_open blocked by kernel permissions (perf_event_paranoid=%s; lower to <=2 for user-space counters or grant CAP_PERFMON)", paranoid)
			}
			return nil, fmt.Sprintf("perf_event_open blocked by kernel permissions: %v", permErr)
		case unsupErr != nil:
			return nil, "hardware PMU counters are not supported in this environment"
		case otherErr != nil:
			return nil, fmt.Sprintf("perf_event_open failed: %v", otherErr)
		default:
			return nil, "perf_event_open returned no readable hardware counters"
		}
	}
	return &nativePerfHandle{fds: fds, prev: map[string]float64{}}, ""
}

// readDelta reads incremental counter values since the previous read without closing fds.
func (n *nativePerfHandle) readDelta() map[string]float64 {
	if n == nil {
		return nil
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.fds) == 0 {
		return nil
	}
	cur := map[string]float64{}
	var buf [8]byte
	for _, item := range n.fds {
		nr, err := unix.Read(item.fd, buf[:])
		if err == nil && nr == len(buf) {
			cur[item.name] += float64(binary.LittleEndian.Uint64(buf[:]))
		}
	}
	if len(cur) == 0 {
		return nil
	}
	deltas := map[string]float64{}
	for name, val := range cur {
		d := val - n.prev[name]
		if d > 0 {
			deltas[name] = d
		}
		n.prev[name] = val
	}
	if len(deltas) == 0 {
		return nil
	}
	if cycles := deltas["cycles"]; cycles > 0 && deltas["instructions"] > 0 {
		deltas["ipc"] = deltas["instructions"] / cycles
	}
	return deltas
}

func (n *nativePerfHandle) stop(summary *v1.BenchmarkHardwareSummary) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.fds) == 0 {
		return
	}
	counters := map[string]float64{}
	var buf [8]byte
	for _, item := range n.fds {
		_ = unix.IoctlSetInt(item.fd, unix.PERF_EVENT_IOC_DISABLE, 0)
		nr, err := unix.Read(item.fd, buf[:])
		_ = unix.Close(item.fd)
		if err == nil && nr == len(buf) {
			counters[item.name] += float64(binary.LittleEndian.Uint64(buf[:]))
		}
	}
	n.fds = nil
	if len(counters) == 0 {
		summary.PerfSampled = false
		summary.PerfUnavailableReason = "perf_event_open returned no readable hardware counters"
		return
	}
	if cycles := counters["cycles"]; cycles > 0 && counters["instructions"] > 0 {
		counters["ipc"] = counters["instructions"] / cycles
	}
	summary.PerfSampled = true
	summary.PerfCounters = counters
}
