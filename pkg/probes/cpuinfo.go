package probes

import (
	"context"
	"fmt"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// The CPU model, flags, and thread count from procfs, one block per logical processor
type cpuinfo struct{}

func (cpuinfo) ID() string          { return "cpuinfo" }
func (cpuinfo) Description() string { return "CPU model and flags from procfs" }
func (cpuinfo) Runs(os, arch string) bool {
	return on([]string{"linux"}, nil, os, arch)
}

func (p cpuinfo) Run(context.Context) host.Result {
	data, res, ok := file("/proc/cpuinfo")
	if !ok {
		return res
	}
	return parseCPUInfo(data)
}

// Uses the first processor's model and counts logical processor blocks as threads.
func parseCPUInfo(data []byte) host.Result {
	blocks := kvBlocks(data)
	if len(blocks) == 0 {
		return skipped("/proc/cpuinfo lists no processors")
	}
	first := blocks[0]
	// Processor blocks repeat the package model.
	device := &v1.Device{
		Id:     "cpu-" + first["physical id"],
		Kind:   v1.DeviceKind_DEVICE_KIND_CPU,
		Vendor: first["vendor_id"],
		Name:   first["model name"],
		Facts:  map[string]string{"cores": first["cpu cores"], "siblings": first["siblings"], "threads": itoa(len(blocks)), "flags": first["flags"]},
	}
	detail := fmt.Sprintf("%d threads", len(blocks))
	if cores := first["cpu cores"]; cores != "" {
		detail = cores + " cores, " + detail
	}
	return found([]*v1.Device{device}, nil, nil, detail)
}
