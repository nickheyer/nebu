//go:build !linux

package probes

import (
	"context"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// FindPerfBinary returns an empty string on non-Linux hosts.
func FindPerfBinary(string) string { return "" }

// ProbeTelemetry reports unavailable hardware telemetry capabilities on non-Linux hosts.
func ProbeTelemetry(context.Context, string) *v1.TelemetryCapabilities {
	return &v1.TelemetryCapabilities{
		PerfUnavailableReason: "Linux perf PMU counters are supported on Linux only",
		PcieUnavailableReason: "NVML PCIe throughput polling is supported on Linux only",
	}
}

type telemetryProbe struct {
	perfBin string
}

func (telemetryProbe) ID() string              { return "telemetry" }
func (telemetryProbe) Description() string     { return "Hardware benchmark telemetry (Linux perf and NVML PCIe)" }
func (telemetryProbe) Runs(string, string) bool { return false }
func (p telemetryProbe) Run(ctx context.Context) host.Result {
	res := skipped("hardware telemetry capability probe is supported on Linux only")
	res.Telemetry = ProbeTelemetry(ctx, p.perfBin)
	return res
}
