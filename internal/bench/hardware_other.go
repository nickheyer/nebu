//go:build !linux

package bench

import (
	"context"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const perfUnsupportedReason = "perf stat is only supported on Linux"

type perfHandle struct{}

func startPerf(context.Context, string, int) *perfHandle {
	return &perfHandle{}
}

func (h *perfHandle) readDelta() map[string]float64 {
	return nil
}

func (h *perfHandle) stop(summary *v1.BenchmarkHardwareSummary) {
	if h == nil {
		return
	}
	summary.PerfSampled = false
	summary.PerfUnavailableReason = perfUnsupportedReason
}

type cpuMeter struct{}

func newCPUMeter(int, []uint32) *cpuMeter { return nil }
func (*cpuMeter) setPID(int)              {}
func (*cpuMeter) setTargetCPUs([]uint32)  {}
func (*cpuMeter) sample(*perfHandle, func() (uint64, float64)) *v1.CpuTelemetrySample {
	return nil
}
