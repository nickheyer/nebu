//go:build !windows

package launch

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// openStdin prepares a stdin handle for the child process. When fifoPath is set,
// a named FIFO is created and opened read-write so stdin stays writable even
// if the daemon restarts and adopts the running process.
func openStdin(fifoPath string) (child *os.File, writer io.WriteCloser, cleanup func(), err error) {
	if fifoPath == "" {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil, nil, err
		}
		return r, w, func() {
			r.Close()
			w.Close()
		}, nil
	}
	if err := os.MkdirAll(filepath.Dir(fifoPath), 0o755); err != nil {
		return nil, nil, nil, err
	}
	_ = os.Remove(fifoPath)
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		return nil, nil, nil, fmt.Errorf("mkfifo %s: %w", fifoPath, err)
	}
	// Opening O_RDWR avoids blocking on open and prevents EOF when no external writer is attached.
	f, err := os.OpenFile(fifoPath, os.O_RDWR, 0o600)
	if err != nil {
		_ = os.Remove(fifoPath)
		return nil, nil, nil, err
	}
	w, err := os.OpenFile(fifoPath, os.O_WRONLY, 0o600)
	if err != nil {
		f.Close()
		_ = os.Remove(fifoPath)
		return nil, nil, nil, err
	}
	return f, w, func() {
		w.Close()
		f.Close()
	}, nil
}

// attachStdin opens an existing stdin FIFO for an adopted process.
func attachStdin(fifoPath string) io.WriteCloser {
	if fifoPath == "" {
		return nil
	}
	info, err := os.Stat(fifoPath)
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return nil
	}
	f, err := os.OpenFile(fifoPath, os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	return f
}

// removeStdinFIFO deletes a leftover FIFO after the process exits.
func removeStdinFIFO(fifoPath string) {
	if fifoPath == "" {
		return
	}
	if err := os.Remove(fifoPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
}
