//go:build !unix && !windows

package db

// freeDiskBytes returns zero on unsupported platforms to bypass the disk-space precheck.
func freeDiskBytes(string) (uint64, error) { return 0, nil }
