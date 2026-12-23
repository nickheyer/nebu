package runtimes

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// A launch opens the library its param names, else the one beside the server, else the host's, and fails when
// there is none.
func TestHearFindsItsLibrary(t *testing.T) {
	own, host, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	was := hearHostDirs
	hearHostDirs = []string{host}
	t.Cleanup(func() { hearHostDirs = was })
	install := Install{Path: filepath.Join(own, hearServer)}
	name := filepath.Base(hearLibraries(install)[0])
	launch := func(params estimate.Params) (*Command, error) {
		return Hear{}.Launch(Launch{Name: "m", Params: params, Host: "127.0.0.1", Port: 9, Install: install, Model: &v1.StoredModel{Path: "/store/m"}})
	}
	keep := func(dir string) string {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		return file
	}
	if _, err := launch(nil); !errors.Is(err, ErrParam) {
		t.Fatalf("a launch with no library anywhere: %v", err)
	}
	hosts := keep(host)
	if cmd, err := launch(nil); err != nil || cmd.Params[hearLibrary] != hosts {
		t.Fatalf("the host's library: %v %v", cmd, err)
	}
	beside := keep(own)
	if cmd, err := launch(nil); err != nil || cmd.Params[hearLibrary] != beside {
		t.Fatalf("the library beside the server: %v %v", cmd, err)
	}
	named := keep(elsewhere)
	if cmd, err := launch(estimate.Params{hearLibrary: named}); err != nil || cmd.Params[hearLibrary] != named {
		t.Fatalf("the library the param names: %v %v", cmd, err)
	}
}
