//go:build !linux

package probes

import (
	"context"

	"github.com/lotekrelay/nebu/pkg/host"
)

type memoryHW struct{}

func (memoryHW) ID() string              { return "memory-hw" }
func (memoryHW) Description() string     { return "Physical memory DIMMs, speed, channels, and bandwidth" }
func (memoryHW) Runs(string, string) bool { return false }
func (memoryHW) Run(context.Context) host.Result {
	return skipped("memory hardware probe is supported on Linux only")
}
