//go:build !linux

package bench

import (
	"context"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const perfUnsupportedReason = "perf stat is only supported on Linux"

type perfHandle struct{}

func startPerf(context.Context, string, int) *perfHandle {
	return &perfHandle{}
}

func (h *perfHandle) stop(summary *v1.BenchmarkHardwareSummary) {
	if h == nil {
		return
	}
	summary.PerfSampled = false
	summary.PerfUnavailableReason = perfUnsupportedReason
}
