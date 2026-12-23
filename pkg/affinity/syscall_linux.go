//go:build linux

package affinity

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"unsafe"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"golang.org/x/sys/unix"
)

// numaMaskBits matches unix.CPUSet's fixed 1024-bit width passed as maxnode to
// set_mempolicy and get_mempolicy.
const numaMaskBits = 1024

// Start applies plan's CPU affinity and NUMA memory policy on a locked OS thread
// around cmd.Start so the child inherits both across clone/exec, then restores
// the calling thread before unlocking.
func Start(cmd *exec.Cmd, plan *Plan) (Applied, error) {
	if plan == nil || (!plan.ApplyCPU && !plan.ApplyMemory) {
		return Applied{}, cmd.Start()
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var applied Applied

	if plan.ApplyCPU {
		origCPU, err := getCPUAffinity()
		if err != nil {
			msg := fmt.Sprintf("read current CPU affinity: %v", err)
			if plan.Strict {
				return applied, fmt.Errorf("%w: %s", ErrAffinity, msg)
			}
			applied.Warnings = append(applied.Warnings, msg)
		} else if err := setCPUAffinity(plan.TargetCPUs); err != nil {
			msg := fmt.Sprintf("sched_setaffinity(%s): %v", FormatList(plan.TargetCPUs), err)
			if plan.Strict {
				return applied, fmt.Errorf("%w: %s", ErrAffinity, msg)
			}
			applied.Warnings = append(applied.Warnings, msg)
		} else {
			applied.CPU = true
			defer func() {
				_ = restoreCPUAffinity(origCPU)
			}()
		}
	}

	if plan.ApplyMemory {
		origMode, origMask, origOK := getMempolicy()
		warn, err := applyMemoryPolicy(plan.MemoryPolicy, plan.TargetNodes)
		if warn != "" {
			applied.Warnings = append(applied.Warnings, warn)
		}
		if err != nil {
			msg := fmt.Sprintf("set_mempolicy(%s, nodes %s): %s", FormatMemoryPolicy(plan.MemoryPolicy), FormatList(plan.TargetNodes), explainMempolicyErr(err))
			if plan.Strict {
				return applied, fmt.Errorf("%w: %s", ErrAffinity, msg)
			}
			applied.Warnings = append(applied.Warnings, msg)
		} else {
			applied.Memory = true
			defer func() {
				restoreMempolicy(origMode, origMask, origOK)
			}()
		}
	}

	return applied, cmd.Start()
}

// probeSyscalls checks whether the current container/process permits sched_setaffinity,
// get_mempolicy, and set_mempolicy without leaving modified thread state behind.
func probeSyscalls(allowedNodes []uint32) (cpuOK bool, cpuErr string, memOK bool, memErr string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if cur, err := getCPUAffinity(); err != nil {
		cpuErr = fmt.Sprintf("sched_getaffinity: %v", err)
	} else if err := restoreCPUAffinity(cur); err != nil {
		cpuErr = fmt.Sprintf("sched_setaffinity: %v", err)
	} else {
		cpuOK = true
	}

	origMode, origMask, err := rawGetMempolicy()
	if err != nil {
		memErr = explainMempolicyErr(err)
		return cpuOK, cpuErr, false, memErr
	}

	if len(allowedNodes) > 0 {
		mask, err := buildNodeMask([]uint32{allowedNodes[0]})
		if err != nil {
			return cpuOK, cpuErr, false, err.Error()
		}
		// Immediately restore after probing MPOL_BIND with zero allocations in between.
		bindErr := unix.SetMemPolicy(unix.MPOL_BIND, &mask)
		restoreMempolicy(origMode, origMask, true)
		if bindErr != nil {
			return cpuOK, cpuErr, false, explainMempolicyErr(bindErr)
		}
		return cpuOK, cpuErr, true, ""
	}

	if err := resetMempolicyDefault(); err != nil {
		return cpuOK, cpuErr, false, explainMempolicyErr(err)
	}
	restoreMempolicy(origMode, origMask, true)
	return cpuOK, cpuErr, true, ""
}

func getCPUAffinity() (unix.CPUSetDynamic, error) {
	for maxCPU := 1024; maxCPU <= 65536; maxCPU *= 2 {
		set := unix.NewCPUSet(maxCPU - 1)
		err := unix.SchedGetaffinityDynamic(0, set)
		if err == nil {
			return set, nil
		}
		if !errors.Is(err, unix.EINVAL) {
			return nil, err
		}
	}
	return nil, unix.EINVAL
}

func setCPUAffinity(cpus []uint32) error {
	if len(cpus) == 0 {
		return errors.New("empty CPU list")
	}
	maxCPU := int(slices.Max(cpus))
	if maxCPU < 1023 {
		maxCPU = 1023
	}
	set := unix.NewCPUSet(maxCPU)
	for _, cpu := range cpus {
		set.Set(int(cpu))
	}
	return unix.SchedSetaffinityDynamic(0, set)
}

func restoreCPUAffinity(set unix.CPUSetDynamic) error {
	if len(set) == 0 {
		return nil
	}
	return unix.SchedSetaffinityDynamic(0, set)
}

func applyMemoryPolicy(policy v1.MemoryPolicy, nodes []uint32) (warning string, err error) {
	mask, err := buildNodeMask(nodes)
	if err != nil {
		return "", err
	}
	switch policy {
	case v1.MemoryPolicy_MEMORY_POLICY_BIND:
		return "", unix.SetMemPolicy(unix.MPOL_BIND, &mask)
	case v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE:
		return "", unix.SetMemPolicy(unix.MPOL_INTERLEAVE, &mask)
	case v1.MemoryPolicy_MEMORY_POLICY_PREFERRED:
		if len(nodes) > 1 {
			if err := unix.SetMemPolicy(unix.MPOL_PREFERRED_MANY, &mask); err == nil {
				return "", nil
			} else if !errors.Is(err, unix.EINVAL) {
				return "", err
			}
			single, err := buildNodeMask(nodes[:1])
			if err != nil {
				return "", err
			}
			if err := unix.SetMemPolicy(unix.MPOL_PREFERRED, &single); err != nil {
				return "", err
			}
			return fmt.Sprintf("kernel lacks MPOL_PREFERRED_MANY; fell back to MPOL_PREFERRED on node %d", nodes[0]), nil
		}
		return "", unix.SetMemPolicy(unix.MPOL_PREFERRED, &mask)
	default:
		return "", resetMempolicyDefault()
	}
}

func buildNodeMask(nodes []uint32) (unix.CPUSet, error) {
	var mask unix.CPUSet
	if len(nodes) == 0 {
		return mask, errors.New("empty NUMA node list")
	}
	for _, n := range nodes {
		if n >= numaMaskBits-1 {
			return mask, fmt.Errorf("NUMA node %d exceeds mask limit %d", n, numaMaskBits-2)
		}
		mask.Set(int(n))
	}
	return mask, nil
}

func getMempolicy() (int32, unix.CPUSet, bool) {
	mode, mask, err := rawGetMempolicy()
	return mode, mask, err == nil
}

func rawGetMempolicy() (int32, unix.CPUSet, error) {
	var mode int32
	var mask unix.CPUSet
	_, _, errno := unix.Syscall6(
		unix.SYS_GET_MEMPOLICY,
		uintptr(unsafe.Pointer(&mode)),
		uintptr(unsafe.Pointer(&mask)),
		numaMaskBits,
		0,
		0,
		0,
	)
	if errno != 0 {
		return 0, mask, errno
	}
	return mode, mask, nil
}

func resetMempolicyDefault() error {
	_, _, errno := unix.Syscall(unix.SYS_SET_MEMPOLICY, unix.MPOL_DEFAULT, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func restoreMempolicy(mode int32, mask unix.CPUSet, ok bool) {
	if !ok || (mode & ^int32(unix.MPOL_MODE_FLAGS)) == unix.MPOL_DEFAULT {
		_ = resetMempolicyDefault()
		return
	}
	_ = unix.SetMemPolicy(int(mode), &mask)
}

func explainMempolicyErr(err error) string {
	switch {
	case errors.Is(err, syscall.EPERM):
		return "EPERM (blocked by container seccomp or missing CAP_SYS_NICE)"
	case errors.Is(err, syscall.ENOSYS):
		return "ENOSYS (kernel lacks NUMA memory policy support)"
	case errors.Is(err, syscall.EINVAL):
		return "EINVAL (invalid NUMA policy or node outside container Mems_allowed)"
	default:
		return err.Error()
	}
}
