//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// TreeRSS returns the summed resident set size in bytes for pid and all of its live descendants.
// It returns zero when pid is not positive or cannot be read.
func TreeRSS(pid int) uint64 {
	if pid <= 0 {
		return 0
	}
	pids := []int{pid}
	if fam, err := Snapshot(pid); err == nil {
		pids = fam.PIDs()
	}
	return rssIn("/proc", pids)
}

func rssIn(root string, pids []int) uint64 {
	var total uint64
	seen := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		data, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "status"))
		if err != nil {
			continue
		}
		total += parseVmRSS(string(data))
	}
	return total
}

func parseVmRSS(status string) uint64 {
	for _, line := range strings.Split(status, "\n") {
		rest, ok := strings.CutPrefix(line, "VmRSS:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0
		}
		n, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			return 0
		}
		unit := uint64(1024)
		if len(fields) >= 2 {
			switch strings.ToLower(fields[1]) {
			case "b":
				unit = 1
			case "kb", "kib":
				unit = 1 << 10
			case "mb", "mib":
				unit = 1 << 20
			case "gb", "gib":
				unit = 1 << 30
			}
		}
		return n * unit
	}
	return 0
}
