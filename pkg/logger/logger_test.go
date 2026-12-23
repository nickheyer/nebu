package logger

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

func TestNewKeepsRecentLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nebu.log")
	log, recent, _, closer, err := New(&v1.Logging{File: path, Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	log.Info("listening", "addr", "127.0.0.1:8484")
	log.Debug("rpc", "procedure", "/nebu.v1.HostService/GetProfile")
	closer.Close()
	lines := recent.Tail(0)
	if len(lines) != 2 || !strings.Contains(lines[0], "msg=listening") || !strings.Contains(lines[1], "procedure=/nebu.v1.HostService/GetProfile") {
		t.Fatalf("%q", lines)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "\n") != 2 || !strings.Contains(string(data), "msg=listening") {
		t.Fatalf("%q", data)
	}
}

func TestNewKeepsOnlyEnabledLevels(t *testing.T) {
	log, recent, level, closer, err := New(&v1.Logging{File: filepath.Join(t.TempDir(), "nebu.log"), Level: "warn"})
	if err != nil {
		t.Fatal(err)
	}
	log.Info("quiet")
	log.Warn("loud")
	// The handle a reload sets takes effect on the next line
	level.Set(ParseLevel("debug"))
	log.Debug("fine")
	closer.Close()
	if lines := recent.Tail(0); len(lines) != 2 || !strings.Contains(lines[0], "msg=loud") || !strings.Contains(lines[1], "msg=fine") {
		t.Fatalf("%q", lines)
	}
}

func TestLineWriterSplitsOnNewlines(t *testing.T) {
	ring := launch.NewLog(10)
	w := &lineWriter{ring: ring}
	w.Write([]byte("one\ntw"))
	w.Write([]byte("o\nthree"))
	if got := ring.Tail(0); len(got) != 2 || got[0] != "one" || got[1] != "two" {
		t.Fatalf("%q", got)
	}
	w.Write([]byte("\n"))
	if got := ring.Tail(0); len(got) != 3 || got[2] != "three" {
		t.Fatalf("%q", got)
	}
}

func TestNewRedactsSecretsAndRestrictsFileMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nebu.log")
	// Pre-create with permissive mode 0644 to verify logger.New tightens existing log files to 0600.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(path, 0o644)
	}
	log, recent, _, closer, err := New(&v1.Logging{File: path, Level: "debug"})
	if err != nil {
		t.Fatal(err)
	}
	log.Warn(
		"tool failed with BSA1234567890abcdefghij",
		"brave_key", "secret-brave-val",
		"url", "https://discord.com/api/webhooks/42/SuperSecretWebhookToken",
		"err", errors.New("Authorization: Bearer topsecret123"),
	)
	closer.Close()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("log file mode = %#o, want 0600", mode)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ringText := strings.Join(recent.Tail(0), "\n")
	for where, text := range map[string]string{"file": string(data), "ring": ringText} {
		for _, secret := range []string{"BSA1234567890abcdefghij", "secret-brave-val", "SuperSecretWebhookToken", "topsecret123"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s leaked %q:\n%s", where, secret, text)
			}
		}
		if !strings.Contains(text, redact.Placeholder) {
			t.Errorf("%s missing redaction placeholder:\n%s", where, text)
		}
	}
}
