//go:build unix

package proc

import (
	"strings"
	"syscall"
)

// Nothing to claim, a signal reaches any process we may signal
func Init() {}

// A started process with everything it spawns, stoppable as one through its process group
type Tree struct{ pid int }

func adopt(pid int) *Tree { return &Tree{pid: pid} }

func interruptTree(t *Tree) { signalGroup(t.pid, syscall.SIGTERM) }

func killTree(t *Tree) { signalGroup(t.pid, syscall.SIGKILL) }

func closeTree(t *Tree) {}

// Asks a foreign process group to stop
func interrupt(pid int) { signalGroup(pid, syscall.SIGTERM) }

// Ends a foreign process group at once
func kill(pid int) { signalGroup(pid, syscall.SIGKILL) }

// Signals the process group, falling back to the process alone
func signalGroup(pid int, sig syscall.Signal) {
	if err := syscall.Kill(-pid, sig); err != nil {
		syscall.Kill(pid, sig)
	}
}

// Reports whether a process with pid exists
func Exists(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// SignalName sends a named POSIX signal to pid's process group, returning false if unknown.
func SignalName(pid int, name string) bool {
	if pid <= 0 {
		return false
	}
	var sig syscall.Signal
	switch strings.ToUpper(strings.TrimPrefix(strings.TrimSpace(name), "SIG")) {
	case "INT":
		sig = syscall.SIGINT
	case "TERM":
		sig = syscall.SIGTERM
	case "QUIT":
		sig = syscall.SIGQUIT
	case "HUP":
		sig = syscall.SIGHUP
	case "USR1":
		sig = syscall.SIGUSR1
	case "USR2":
		sig = syscall.SIGUSR2
	case "KILL":
		sig = syscall.SIGKILL
	default:
		return false
	}
	signalGroup(pid, sig)
	return true
}
