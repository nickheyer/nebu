package installs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func openDiagManager(t *testing.T) (*Manager, *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	return &Manager{
		DB:       database,
		Runtimes: rts,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, database
}

func TestInspectInstallCapabilitiesQueriesTruncationErrorsAndOutOfTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stubs require POSIX sh")
	}
	ctx := context.Background()
	mgr, database := openDiagManager(t)

	root := t.TempDir()
	outDir := filepath.Join(root, "out")
	srcDir := filepath.Join(root, "src", "build", "bin")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(root, "invoked.marker")
	serverBin := filepath.Join(outDir, "llama-server")
	serverScript := fmt.Sprintf(`#!/bin/sh
touch %q
case "$1" in
  --help)
    echo "server help stdout"
    echo "server help stderr hf_SuperSecretTokenValue1234567890" >&2
    exit 0
    ;;
  --version)
    echo "version: 6100 (abc123)"
    echo "LD_LIBRARY_PATH=$LD_LIBRARY_PATH DYLD_LIBRARY_PATH=$DYLD_LIBRARY_PATH"
    exit 0
    ;;
  --list-devices)
    echo "stdout device header"
    echo "device probe failed" >&2
    exit 7
    ;;
esac
exit 2
`, marker)
	if err := os.WriteFile(serverBin, []byte(serverScript), 0o755); err != nil {
		t.Fatal(err)
	}

	benchBin := filepath.Join(outDir, "llama-bench")
	benchScript := `#!/bin/sh
case "$1" in
  --help)
    cat <<'HELP'
usage: llama-bench [options]
  -m, --model <filename>                (default: m.gguf)
  -lm, --load-mode <auto|none|mmap|mlock|mmap+mlock|dio> (default: auto)
  -o, --output <csv|json|jsonl|md|sql>  (default: md)
HELP
    exit 0
    ;;
  --version)
    # Emit >300 KiB on stdout and >300 KiB on stderr to exercise stream caps.
    dd if=/dev/zero bs=1024 count=300 2>/dev/null | tr '\0' 'A'
    dd if=/dev/zero bs=1024 count=300 2>/dev/null | tr '\0' 'B' >&2
    exit 0
    ;;
  --list-devices)
    echo "  CUDA0: RTX 5090 (32768 MiB)"
    exit 0
    ;;
esac
`
	if err := os.WriteFile(benchBin, []byte(benchScript), 0o755); err != nil {
		t.Fatal(err)
	}

	rt, err := mgr.Runtimes.Get("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	in := &v1.Install{
		Id:        "llama-built-1",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      serverBin,
		Dir:       outDir,
		Version:   "b6100",
		CreatedAt: timestamppb.Now(),
	}
	mgr.probe(ctx, rt, in)
	in.Facts["hf_token"] = "hf_SecretFactKeyValue1234567890"
	in.Facts["notes"] = "token=hf_SecretInFactNote1234567890"
	if err := database.PutInstall(ctx, in); err != nil {
		t.Fatal(err)
	}
	// Clear the marker left by mgr.probe so we can verify capabilities runs NO subprocess.
	_ = os.Remove(marker)

	// 1. Default query ("capabilities") returns persisted facts without executing any subprocess.
	capResp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		RuntimeId: "llamacpp",
		Target:    "bench",
	})
	if err != nil {
		t.Fatalf("InspectInstall capabilities: %v", err)
	}
	if capResp.GetQuery() != runtimes.QueryCapabilities || capResp.GetExitCode() != 0 || capResp.GetBinary() != benchBin {
		t.Fatalf("unexpected capabilities metadata: %+v", capResp)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("capabilities query must not execute subprocess")
	}
	if capResp.GetFacts()["hf_token"] != "[REDACTED]" {
		t.Fatalf("secret fact key not redacted: %q", capResp.GetFacts()["hf_token"])
	}
	if strings.Contains(capResp.GetFacts()["notes"], "hf_SecretInFactNote") || !strings.Contains(capResp.GetFacts()["notes"], "[REDACTED]") {
		t.Fatalf("secret token in fact value not redacted: %q", capResp.GetFacts()["notes"])
	}
	if !strings.Contains(capResp.GetStdout(), `"load_mode_flag": "--load-mode"`) {
		t.Fatalf("bench capabilities stdout missing parsed JSON: %q", capResp.GetStdout())
	}
	if capResp.GetFacts()[runtimes.FactBenchLoadMode] != "--load-mode:auto,none,mmap,mlock,mmap+mlock,dio" {
		t.Fatalf("bench_load_mode fact = %q", capResp.GetFacts()[runtimes.FactBenchLoadMode])
	}
	if len(capResp.GetAvailableTargets()) != 4 {
		t.Fatalf("available_targets len = %d, want 4", len(capResp.GetAvailableTargets()))
	}

	// 2. Server --help separates stdout/stderr and redacts secrets.
	helpResp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "server",
		Query:     "help",
	})
	if err != nil {
		t.Fatalf("InspectInstall help: %v", err)
	}
	if helpResp.GetExitCode() != 0 || strings.TrimSpace(helpResp.GetStdout()) != "server help stdout" {
		t.Fatalf("help stdout/exit = (%q, %d)", helpResp.GetStdout(), helpResp.GetExitCode())
	}
	if strings.Contains(helpResp.GetStderr(), "hf_SuperSecretTokenValue1234567890") || !strings.Contains(helpResp.GetStderr(), "[REDACTED]") {
		t.Fatalf("help stderr failed redaction: %q", helpResp.GetStderr())
	}

	// 3. Server --version receives library search path for outDir.
	verResp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "server",
		Query:     "version",
	})
	if err != nil {
		t.Fatalf("InspectInstall version: %v", err)
	}
	if !strings.Contains(verResp.GetStdout(), outDir) {
		t.Fatalf("expected library dir %q in version env output: %q", outDir, verResp.GetStdout())
	}

	// 4. Non-zero exit code is captured cleanly rather than returning an RPC error.
	devResp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "server",
		Query:     "list-devices", // hyphenated alias normalizes to list_devices
	})
	if err != nil {
		t.Fatalf("InspectInstall list-devices: %v", err)
	}
	if devResp.GetExitCode() != 7 || devResp.GetQuery() != "list_devices" || !strings.Contains(devResp.GetStderr(), "device probe failed") {
		t.Fatalf("non-zero response = %+v", devResp)
	}

	// 5. Large stdout/stderr outputs are bounded at 256 KiB each with truncation metadata.
	truncResp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "bench",
		Query:     "version",
	})
	if err != nil {
		t.Fatalf("InspectInstall truncation: %v", err)
	}
	if !truncResp.GetStdoutTruncated() || !truncResp.GetStderrTruncated() {
		t.Fatalf("expected both streams truncated: out=%v err=%v", truncResp.GetStdoutTruncated(), truncResp.GetStderrTruncated())
	}
	if len(truncResp.GetStdout()) != diagnoseMaxOutputBytes || len(truncResp.GetStderr()) != diagnoseMaxOutputBytes {
		t.Fatalf("truncated sizes = (%d, %d), want %d", len(truncResp.GetStdout()), len(truncResp.GetStderr()), diagnoseMaxOutputBytes)
	}
	if truncResp.GetStdoutBytes() != 300*1024 || truncResp.GetStderrBytes() != 300*1024 {
		t.Fatalf("total bytes = (%d, %d), want %d", truncResp.GetStdoutBytes(), truncResp.GetStderrBytes(), 300*1024)
	}

	// 6. Allowlist rejects unknown targets and queries with runtimes.ErrParam.
	if _, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{InstallId: in.GetId(), Target: "shell", Query: "help"}); !errors.Is(err, runtimes.ErrParam) {
		t.Fatalf("unknown target err = %v, want ErrParam", err)
	}
	if _, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{InstallId: in.GetId(), Target: "server", Query: "--model /etc/passwd"}); !errors.Is(err, runtimes.ErrParam) {
		t.Fatalf("unknown query err = %v, want ErrParam", err)
	}

	// 7. Out-of-tree binary in facts["bench"] is rejected for built installs.
	srcBench := filepath.Join(srcDir, "llama-bench")
	if err := os.WriteFile(srcBench, []byte("#!/bin/sh\necho leaked\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	outDirNoBench := filepath.Join(root, "out-no-bench")
	if err := os.MkdirAll(outDirNoBench, 0o755); err != nil {
		t.Fatal(err)
	}
	serverOnly := filepath.Join(outDirNoBench, "llama-server")
	if err := os.WriteFile(serverOnly, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := &v1.Install{
		Id:        "llama-stale",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      serverOnly,
		Dir:       outDirNoBench,
		Facts:     map[string]string{runtimes.FactBench: srcBench},
		CreatedAt: timestamppb.Now(),
	}
	if err := database.PutInstall(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: stale.GetId(),
		Target:    "bench",
		Query:     "help",
	}); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "outside install artifact directory") {
		t.Fatalf("out-of-tree bench err = %v, want ErrParam mentioning artifact directory", err)
	}
}

type builtLlamaStubRecipe struct{}

func (builtLlamaStubRecipe) ID() string             { return "llama-stub" }
func (builtLlamaStubRecipe) RuntimeID() string      { return "llamacpp" }
func (builtLlamaStubRecipe) Description() string    { return "stub llama build" }
func (builtLlamaStubRecipe) Source() recipes.Source { return recipes.Source{} }
func (builtLlamaStubRecipe) Tools() []string        { return []string{"sh"} }
func (builtLlamaStubRecipe) Facts() []string        { return nil }
func (builtLlamaStubRecipe) Vars() []recipes.Var    { return nil }
func (builtLlamaStubRecipe) Variants() []recipes.Variant {
	return []recipes.Variant{{ID: "cpu", Applies: func(*v1.HostProfile) bool { return true }}}
}
func (builtLlamaStubRecipe) Sandbox() recipes.Sandbox {
	return recipes.Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST}
}
func (builtLlamaStubRecipe) Patches() []recipes.Patch { return nil }
func (builtLlamaStubRecipe) Outputs() []string        { return (recipes.LlamaCpp{}).Outputs() }
func (builtLlamaStubRecipe) Binary() string           { return "llama-server" }
func (builtLlamaStubRecipe) Timeout() time.Duration   { return time.Minute }
func (builtLlamaStubRecipe) Steps(*recipes.Build) []recipes.Step {
	script := `set -eu
mkdir -p build/bin build/tools
cat <<'EOF' > build/bin/llama-server
#!/bin/sh
case "$1" in
  --version) echo "version: 7000 (abcdef0)" ;;
  --help) echo "  --load-mode MODE" ;;
  --list-devices) echo "  CPU: host" ;;
esac
EOF
chmod 755 build/bin/llama-server
cat <<'EOF' > build/tools/llama-bench-real
#!/bin/sh
case "$1" in
  --help)
    echo "  -m, --model <filename>"
    echo "  -lm, --load-mode <auto|none|mmap|dio> (default: auto)"
    echo "  -o, --output <csv|json|jsonl> (default: md)"
    ;;
  --version) echo "llama-bench 7000" ;;
esac
EOF
chmod 755 build/tools/llama-bench-real
ln -s ../tools/llama-bench-real build/bin/llama-bench
`
	return []recipes.Step{{Name: "build", Command: []string{"sh", "-c", script}}}
}

func TestBuiltInstallRemainsSelfContainedAfterDeletingSourceTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stubs require POSIX sh")
	}
	ctx := context.Background()
	mgr, database := openDiagManager(t)

	engine := &build.Engine{Root: filepath.Join(t.TempDir(), "builds")}
	rc := builtLlamaStubRecipe{}
	sel, err := build.Select(rc, &v1.HostProfile{Os: "linux", Arch: "amd64", Facts: map[string]string{}}, build.Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := sel.Build()
	if err := engine.Resolve(ctx, sel, b); err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	if err := engine.Run(ctx, sel, b, &logBuf, nil); err != nil {
		t.Fatalf("engine.Run: %v\n%s", err, logBuf.String())
	}

	// Delete src/ completely before probing or inspecting the install.
	if err := os.RemoveAll(filepath.Join(b.GetDir(), "src")); err != nil {
		t.Fatal(err)
	}

	rt, err := mgr.Runtimes.Get("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	in := &v1.Install{
		Id:        "llama-self-contained",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      b.GetBinary(),
		Dir:       filepath.Dir(b.GetBinary()),
		CreatedAt: timestamppb.Now(),
	}
	mgr.probe(ctx, rt, in)
	if err := database.PutInstall(ctx, in); err != nil {
		t.Fatal(err)
	}

	wantBench := filepath.Join(filepath.Dir(b.GetBinary()), "llama-bench")
	if in.GetFacts()[runtimes.FactBench] != wantBench {
		t.Fatalf("facts[bench] = %q, want %q", in.GetFacts()[runtimes.FactBench], wantBench)
	}
	if in.GetFacts()[runtimes.FactBenchLoadMode] != "--load-mode:auto,none,mmap,dio" {
		t.Fatalf("facts[bench_load_mode] = %q", in.GetFacts()[runtimes.FactBenchLoadMode])
	}
	caps, err := runtimes.DecodeBenchCapabilities(in.GetFacts()[runtimes.FactBenchCaps])
	if err != nil || caps == nil || !caps.SupportsJSONL || !caps.SupportsLoadMode("dio") {
		t.Fatalf("decoded bench caps = (%+v, %v)", caps, err)
	}

	resp, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "bench",
		Query:     "version",
	})
	if err != nil {
		t.Fatalf("InspectInstall after src deletion: %v", err)
	}
	if resp.GetExitCode() != 0 || strings.TrimSpace(resp.GetStdout()) != "llama-bench 7000" {
		t.Fatalf("unexpected version output: %+v", resp)
	}
}

type stubSlowDiagRuntime struct {
	runtimes.LlamaCpp
	timeout time.Duration
}

func (stubSlowDiagRuntime) ID() string { return "slowdiag" }
func (s stubSlowDiagRuntime) Diagnostics() []runtimes.DiagnosticTarget {
	return []runtimes.DiagnosticTarget{
		{
			Name:    "server",
			Resolve: func(in *v1.Install) string { return in.GetPath() },
			Queries: []runtimes.DiagnosticQuery{
				{Name: "slow", Args: []string{"--slow"}, Timeout: s.timeout},
			},
		},
	}
}

func TestInspectInstallTimeoutAndCancellationKillProcessTree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group kill test requires POSIX sh")
	}
	database, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	rts, err := runtimes.New([]runtimes.Runtime{stubSlowDiagRuntime{timeout: 200 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	mgr := &Manager{
		DB:       database,
		Runtimes: rts,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	bin := filepath.Join(dir, "slow-server")
	script := fmt.Sprintf(`#!/bin/sh
sleep 30 &
echo $! > %q
wait
`, pidFile)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	in := &v1.Install{
		Id:        "slow-1",
		RuntimeId: "slowdiag",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      bin,
		Dir:       dir,
		CreatedAt: timestamppb.Now(),
	}
	if err := database.PutInstall(context.Background(), in); err != nil {
		t.Fatal(err)
	}

	waitChildDead := func(t *testing.T) {
		t.Helper()
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			return
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !proc.Exists(pid) {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("grandchild pid %d survived process-group kill", pid)
	}

	// 1. Query timeout must return DeadlineExceeded promptly and kill child process group.
	start := time.Now()
	_, err = mgr.InspectInstall(context.Background(), &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "server",
		Query:     "slow",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long (pipe EOF hang?): %v", elapsed)
	}
	waitChildDead(t)

	// 2. Caller cancellation must return context.Canceled promptly and kill child process group.
	_ = os.Remove(pidFile)
	cctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	start = time.Now()
	_, err = mgr.InspectInstall(cctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "server",
		Query:     "slow",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel err = %v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancel took too long (pipe EOF hang?): %v", elapsed)
	}
	waitChildDead(t)
}

func TestProbeAndInspectRejectInTreeSymlinkEscape(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and shell scripts require POSIX")
	}
	ctx := context.Background()
	mgr, database := openDiagManager(t)

	root := t.TempDir()
	outDir := filepath.Join(root, "out")
	srcDir := filepath.Join(root, "src", "build", "bin")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	serverBin := filepath.Join(outDir, "llama-server")
	if err := os.WriteFile(serverBin, []byte("#!/bin/sh\necho 'version: 7100 (abc)'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	escapedBench := filepath.Join(srcDir, "llama-bench")
	if err := os.WriteFile(escapedBench, []byte("#!/bin/sh\necho '  -lm, --load-mode <auto|none>'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Place an in-tree symlink escaping to ../src/build/bin/llama-bench and a dangling symlink for llama-fit-params.
	benchLink := filepath.Join(outDir, "llama-bench")
	if err := os.Symlink(filepath.Join("..", "src", "build", "bin", "llama-bench"), benchLink); err != nil {
		t.Fatal(err)
	}
	fitLink := filepath.Join(outDir, "llama-fit-params")
	if err := os.Symlink(filepath.Join(root, "nonexistent", "llama-fit-params"), fitLink); err != nil {
		t.Fatal(err)
	}

	in := &v1.Install{
		Id:        "llama-escape",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      serverBin,
		Dir:       outDir,
		CreatedAt: timestamppb.Now(),
	}

	// WithinArtifactDir must fail closed on both escaping and dangling symlinks.
	if WithinArtifactDir(in, benchLink) {
		t.Fatalf("WithinArtifactDir(%q) = true, want false for escaping symlink", benchLink)
	}
	if WithinArtifactDir(in, fitLink) {
		t.Fatalf("WithinArtifactDir(%q) = true, want false for dangling symlink", fitLink)
	}

	rt, err := mgr.Runtimes.Get("llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	mgr.probe(ctx, rt, in)
	if in.GetFacts()[runtimes.FactBench] != "" || in.GetFacts()[runtimes.FactBenchCaps] != "" {
		t.Fatalf("probe must ignore escaping bench symlink, got facts=%v", in.GetFacts())
	}
	if in.GetFacts()["fit_params"] != "" {
		t.Fatalf("probe must ignore dangling fit_params symlink, got facts=%v", in.GetFacts())
	}
	if err := database.PutInstall(ctx, in); err != nil {
		t.Fatal(err)
	}

	if _, err := mgr.InspectInstall(ctx, &v1.InspectInstallRequest{
		InstallId: in.GetId(),
		Target:    "bench",
		Query:     "help",
	}); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "outside install artifact directory") {
		t.Fatalf("InspectInstall escaping bench symlink err = %v, want ErrParam outside artifact directory", err)
	}
}
