package launch

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/proc"
)

func launcher() *ProcessLauncher {
	return &ProcessLauncher{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func logPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "out.log")
}

func waitLines(t *testing.T, l *Log, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if lines := l.Tail(0); len(lines) >= n {
			return lines
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("wanted %d lines, have %v", n, l.Tail(0))
	return nil
}

func TestLaunchLogsAndStop(t *testing.T) {
	path := logPath(t)
	p, err := launcher().Launch(context.Background(), Spec{Command: "sh", Args: []string{"-c", "echo out; echo err 1>&2; echo $NEBU_TEST; sleep 30"}, Env: map[string]string{"NEBU_TEST": "envval"}, LogPath: path})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(waitLines(t, p.Log(), 3), "\n")
	for _, want := range []string{"out", "err", "envval"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("log missing %q: %q", want, joined)
		}
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "envval") {
		t.Fatalf("output file should hold the output: %q", data)
	}
	if p.Err() != nil {
		t.Fatal("running process should have no exit error")
	}
	start := time.Now()
	if err := p.Stop(context.Background(), 2*time.Second); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("stop took too long")
	}
	select {
	case <-p.Done():
	default:
		t.Fatal("done should be closed after stop")
	}
	if p.Err() == nil {
		t.Fatal("terminated process should report an exit error")
	}
	if _, err := launcher().Launch(context.Background(), Spec{Command: "true"}); err == nil {
		t.Fatal("launch without a log path must fail")
	}
}

func TestFollow(t *testing.T) {
	l := NewLog(3)
	for _, s := range []string{"a", "b", "c", "d"} {
		l.Write(s)
	}
	if tail := l.Tail(2); len(tail) != 2 || tail[0] != "c" {
		t.Fatalf("tail %v", tail)
	}
	var got []string
	done := make(chan error, 1)
	go func() {
		done <- l.Follow(context.Background(), 0, func(lines []string) error {
			got = append(got, lines...)
			return nil
		})
	}()
	time.Sleep(20 * time.Millisecond)
	l.Write("e")
	l.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, "") != "bcde" {
		t.Fatalf("followed %v", got)
	}
}

func TestWaitHealthy(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	p, _ := launcher().Launch(context.Background(), Spec{Command: "sleep", Args: []string{"30"}, LogPath: logPath(t)})
	defer p.Stop(context.Background(), time.Second)
	if err := WaitHealthy(context.Background(), p, srv.URL, 10*time.Millisecond, 5*time.Second, func(time.Duration) { t.Fatal("a healthy start is not slow") }); err != nil {
		t.Fatal(err)
	}
	dead, _ := launcher().Launch(context.Background(), Spec{Command: "sh", Args: []string{"-c", "exit 3"}, LogPath: logPath(t)})
	err := WaitHealthy(context.Background(), dead, "http://127.0.0.1:1/health", 10*time.Millisecond, 5*time.Second, func(time.Duration) {})
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("expected exit error, got %v", err)
	}
	// A live process that stays unhealthy is reported slow, over and over, and never given up on
	alive, _ := launcher().Launch(context.Background(), Spec{Command: "sleep", Args: []string{"30"}, LogPath: logPath(t)})
	defer alive.Stop(context.Background(), time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	var slow []time.Duration
	err = WaitHealthy(ctx, alive, "http://127.0.0.1:1/health", 10*time.Millisecond, 20*time.Millisecond, func(waited time.Duration) {
		slow = append(slow, waited)
		if len(slow) == 3 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || len(slow) < 3 {
		t.Fatalf("expected the wait to outlive three slow reports, got %v after %v", err, slow)
	}
}

func TestRunningAndTerminate(t *testing.T) {
	spec := Spec{Command: "sleep", Args: []string{"30"}, LogPath: logPath(t)}
	p, err := launcher().Launch(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	pid := p.Pid()
	if !proc.Running(pid, append([]string{"sleep"}, spec.Args...)) {
		t.Fatal("live process with matching command should be running")
	}
	if proc.Running(pid, []string{"sleep", "31"}) {
		t.Fatal("different command must not match")
	}
	if proc.Running(pid, nil) {
		t.Fatal("empty command must not match")
	}
	if !proc.Terminate(context.Background(), pid, 2*time.Second) {
		t.Fatal("terminate should report the process gone")
	}
	<-p.Done()
	if proc.Running(pid, []string{"sleep", "30"}) {
		t.Fatal("terminated process must not be running")
	}
	if !proc.Terminate(context.Background(), pid, time.Second) {
		t.Fatal("terminate on a gone pid is true")
	}
}

func TestAdoptIgnoringTerm(t *testing.T) {
	path := logPath(t)
	p, err := launcher().Launch(context.Background(), Spec{Command: "sh", Args: []string{"-c", `trap "" TERM; i=0; while :; do i=$((i+1)); echo tick $i; sleep 0.05; done`}, LogPath: path})
	if err != nil {
		t.Fatal(err)
	}
	waitLines(t, p.Log(), 2)
	a, err := Adopt(p.Pid(), path)
	if err != nil {
		t.Fatal(err)
	}
	if a.Pid() != p.Pid() || a.Err() != nil {
		t.Fatal("adopted handle should mirror the pid with no exit yet")
	}
	before := len(waitLines(t, a.Log(), 3))
	waitLines(t, a.Log(), before+2)
	start := time.Now()
	if err := a.Stop(context.Background(), 300*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 6*time.Second {
		t.Fatal("stop should escalate to kill within the grace plus kill wait")
	}
	select {
	case <-a.Done():
	default:
		t.Fatal("adopted done should be closed after stop")
	}
	if a.Err() != nil {
		t.Fatalf("an exit this daemon asked for is clean, got %v", a.Err())
	}
	<-p.Done()
	if proc.Running(p.Pid(), []string{"sh"}) {
		t.Fatal("process should be gone")
	}
	if a.Stop(context.Background(), time.Second) != nil {
		t.Fatal("stop after done is a no-op")
	}
}

// An adopted process leaving on its own reports an unknown exit, the stop it never got telling it from a clean one
func TestAdoptedUnaskedExitIsUnknown(t *testing.T) {
	path := logPath(t)
	p, err := launcher().Launch(context.Background(), Spec{Command: "sh", Args: []string{"-c", `echo one; sleep 0.3; echo two; exit 0`}, LogPath: path})
	if err != nil {
		t.Fatal(err)
	}
	waitLines(t, p.Log(), 1)
	a, err := Adopt(p.Pid(), path)
	if err != nil {
		t.Fatal(err)
	}
	<-a.Done()
	<-p.Done()
	if !errors.Is(a.Err(), ErrUnknownExit) {
		t.Fatalf("an exit nobody asked for is unknown, got %v", a.Err())
	}
}

func TestRotateAndReadTail(t *testing.T) {
	old := LogFileMax
	LogFileMax = 1500
	defer func() { LogFileMax = old }()
	path := logPath(t)
	p, err := launcher().Launch(context.Background(), Spec{Command: "sh", Args: []string{"-c", `seq -f 'line%g' 1 300; sleep 0.5; echo last`}, LogPath: path})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	lines := p.Log().Tail(0)
	if len(lines) != 301 || lines[0] != "line1" || lines[300] != "last" {
		t.Fatalf("ring should hold every line: %d %v", len(lines), lines[:3])
	}
	info, _ := os.Stat(path)
	if info.Size() >= 2400 {
		t.Fatalf("file should have been truncated past the cap, size %d", info.Size())
	}
	tail, err := ReadTail(path, 2)
	if err != nil || len(tail) == 0 || len(tail) > 2 || tail[len(tail)-1] != "last" {
		t.Fatalf("tail %v %v", tail, err)
	}
	if all, _ := ReadTail(path, 0); len(all) == 0 || all[len(all)-1] != "last" {
		t.Fatalf("all %v", all)
	}
	if _, err := ReadTail(filepath.Join(t.TempDir(), "missing"), 5); err == nil {
		t.Fatal("missing file should error")
	}
}

func TestLaunchSetsLibraryPathWithoutDuplicateEnvKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX dynamic library search path does not apply on Windows")
	}
	libVar := "LD_LIBRARY_PATH"
	if runtime.GOOS == "darwin" {
		libVar = "DYLD_LIBRARY_PATH"
	}

	root := t.TempDir()
	workDir := filepath.Join(root, "out")
	binDir := filepath.Join(workDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptPath := filepath.Join(binDir, "print-env")
	script := "#!/bin/sh\nenv\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Verify launchEnv merges overrides and library dirs without duplicate env keys.
	merged := launchEnv(
		[]string{"PATH=/usr/bin", libVar + "=/host/lib", "FOO=old"},
		map[string]string{libVar: "/custom/lib", "FOO": "new"},
		workDir,
		scriptPath,
	)
	libCount := 0
	fooCount := 0
	var gotLib, gotFoo string
	for _, kv := range merged {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case libVar:
			libCount++
			gotLib = v
		case "FOO":
			fooCount++
			gotFoo = v
		}
	}
	wantLib := binDir + string(os.PathListSeparator) + workDir + string(os.PathListSeparator) + "/custom/lib"
	if libCount != 1 || gotLib != wantLib {
		t.Fatalf("%s count=%d val=%q, want count=1 val=%q", libVar, libCount, gotLib, wantLib)
	}
	if fooCount != 1 || gotFoo != "new" {
		t.Fatalf("FOO count=%d val=%q, want count=1 val=new", fooCount, gotFoo)
	}

	// Verify ProcessLauncher.Launch propagates the merged library path to the child process.
	t.Setenv(libVar, "/host/lib")
	p, err := launcher().Launch(context.Background(), Spec{
		Command: scriptPath,
		Dir:     workDir,
		Env:     map[string]string{libVar: "/custom/lib"},
		LogPath: logPath(t),
	})
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	if p.Err() != nil {
		t.Fatalf("process exit error: %v", p.Err())
	}
	matches := 0
	var childLib string
	for _, line := range p.Log().Tail(0) {
		if val, ok := strings.CutPrefix(line, libVar+"="); ok {
			matches++
			childLib = val
		}
	}
	if matches != 1 || childLib != wantLib {
		t.Fatalf("child %s matches=%d val=%q, want 1 and %q", libVar, matches, childLib, wantLib)
	}
}
