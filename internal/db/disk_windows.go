//go:build windows

package db

import (
	"golang.org/x/sys/windows"
)

// freeDiskBytes reports available bytes for unprivileged writes on the filesystem containing dir.
func freeDiskBytes(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &totalFree); err != nil {
		return 0, err
	}
	return free, nil
}
