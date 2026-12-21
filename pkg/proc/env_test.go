package proc

import (
	"runtime"
	"slices"
	"testing"
)

func TestWithLibraryDir(t *testing.T) {
	base := []string{"PATH=/usr/bin", "HOME=/root"}

	// Linux prepends to LD_LIBRARY_PATH, deduplicating and preserving existing order.
	got := withLibraryDir(base, "/opt/llama/out", "linux", ':')
	want := []string{"PATH=/usr/bin", "HOME=/root", "LD_LIBRARY_PATH=/opt/llama/out"}
	if !slices.Equal(got, want) {
		t.Fatalf("linux fresh = %v, want %v", got, want)
	}
	if len(base) != 2 {
		t.Fatalf("caller env mutated: %v", base)
	}

	// Prepending onto an existing LD_LIBRARY_PATH moves dir to the front without duplicates.
	existing := []string{"FOO=1", "LD_LIBRARY_PATH=/usr/local/lib:/opt/llama/out/:/usr/lib:/usr/local/lib", "BAR=2"}
	got = withLibraryDir(existing, "/opt/llama/out", "linux", ':')
	want = []string{"FOO=1", "LD_LIBRARY_PATH=/opt/llama/out:/usr/local/lib:/usr/lib", "BAR=2"}
	if !slices.Equal(got, want) {
		t.Fatalf("linux dedup = %v, want %v", got, want)
	}

	// FreeBSD uses LD_LIBRARY_PATH as well.
	got = withLibraryDir(base, "/opt/llama/out", "freebsd", ':')
	want = []string{"PATH=/usr/bin", "HOME=/root", "LD_LIBRARY_PATH=/opt/llama/out"}
	if !slices.Equal(got, want) {
		t.Fatalf("freebsd = %v, want %v", got, want)
	}

	// Darwin uses DYLD_LIBRARY_PATH and preserves existing entries.
	darwinEnv := []string{"DYLD_LIBRARY_PATH=/opt/a:/opt/b"}
	got = withLibraryDir(darwinEnv, "/opt/b", "darwin", ':')
	want = []string{"DYLD_LIBRARY_PATH=/opt/b:/opt/a"}
	if !slices.Equal(got, want) {
		t.Fatalf("darwin = %v, want %v", got, want)
	}

	// Empty dir or Windows is a no-op.
	if got := withLibraryDir(base, "   ", "linux", ':'); !slices.Equal(got, base) {
		t.Fatalf("empty dir = %v, want %v", got, base)
	}
	if got := withLibraryDir(base, `C:\llama`, "windows", ';'); !slices.Equal(got, base) {
		t.Fatalf("windows = %v, want %v", got, base)
	}

	// Exported WithLibraryDir matches current runtime.GOOS.
	exported := WithLibraryDir(base, "/opt/llama/out")
	switch runtime.GOOS {
	case "windows":
		if !slices.Equal(exported, base) {
			t.Fatalf("exported windows = %v, want %v", exported, base)
		}
	case "darwin":
		if !slices.Contains(exported, "DYLD_LIBRARY_PATH=/opt/llama/out") {
			t.Fatalf("exported darwin = %v", exported)
		}
	default:
		if !slices.Contains(exported, "LD_LIBRARY_PATH=/opt/llama/out") {
			t.Fatalf("exported unix = %v", exported)
		}
	}
}
