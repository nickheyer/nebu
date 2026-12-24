//go:build windows

package launch

import (
	"io"
	"os"
)

// openStdin creates an anonymous pipe on Windows where named FIFOs are unavailable.
func openStdin(_ string) (child *os.File, writer io.WriteCloser, cleanup func(), err error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, nil, err
	}
	return r, w, func() {
		r.Close()
		w.Close()
	}, nil
}

func attachStdin(_ string) io.WriteCloser { return nil }

func removeStdinFIFO(_ string) {}
