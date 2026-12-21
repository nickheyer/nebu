//go:build linux

package proc

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTreeRSS(t *testing.T) {
	if got := TreeRSS(0); got != 0 {
		t.Fatalf("TreeRSS(0) = %d, want 0", got)
	}
	if got := TreeRSS(-1); got != 0 {
		t.Fatalf("TreeRSS(-1) = %d, want 0", got)
	}
	if got := TreeRSS(os.Getpid()); got == 0 {
		t.Fatal("TreeRSS(self) = 0, want > 0")
	}
}

func TestRSSInProcTree(t *testing.T) {
	root := t.TempDir()
	writeStatus := func(pid, body string) {
		t.Helper()
		dir := filepath.Join(root, pid)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "status"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeStatus("100", "Name:\tllama-server\nVmPeak:\t10240 kB\nVmRSS:\t2048 kB\n")
	writeStatus("101", "Name:\tworker\nVmRSS:\t512 kB\n")
	writeStatus("102", "Name:\tzombie\n")

	// Duplicate PIDs are deduplicated and missing/empty VmRSS entries are ignored.
	got := rssIn(root, []int{100, 101, 100, 102, 999})
	want := uint64(2048+512) * 1024
	if got != want {
		t.Fatalf("rssIn = %d, want %d", got, want)
	}
}
