//go:build !linux

package affinity

import (
	"fmt"
	"os/exec"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// ProbeTopology returns nil on non-Linux hosts where Linux NUMA sysfs and syscalls are absent.
func ProbeTopology() *v1.NumaTopology { return nil }

// PCINumaNode reports no PCIe NUMA locality on non-Linux hosts.
func PCINumaNode(string) (int, bool) { return 0, false }

// Start runs cmd without Linux CPU/NUMA placement, failing only when plan is strict.
func Start(cmd *exec.Cmd, plan *Plan) (Applied, error) {
	if plan != nil && (plan.ApplyCPU || plan.ApplyMemory) {
		msg := "process CPU and NUMA placement is supported on Linux only"
		if plan.Strict {
			return Applied{}, fmt.Errorf("%w: %s", ErrAffinity, msg)
		}
		return Applied{Warnings: []string{msg}}, cmd.Start()
	}
	return Applied{}, cmd.Start()
}

// Measure returns a warning explaining NUMA memory measurement requires Linux.
func Measure(int) Observed {
	return Observed{Warnings: []string{"NUMA memory measurement is supported on Linux only"}}
}
