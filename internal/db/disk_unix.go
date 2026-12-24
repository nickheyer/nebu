//go:build unix

package db

import "golang.org/x/sys/unix"

// freeDiskBytes reports available bytes for unprivileged writes on the filesystem containing dir.
func freeDiskBytes(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
