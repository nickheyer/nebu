//go:build !linux

package proc

// TreeRSS returns the summed resident set size in bytes for pid and all of its live descendants.
// On non-Linux platforms it returns zero.
func TreeRSS(int) uint64 { return 0 }
