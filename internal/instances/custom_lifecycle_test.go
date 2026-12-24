package instances

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/datalayer/scrape"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/launch"
	"github.com/lotekrelay/nebu/pkg/prefixcache"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// Simulates a non-AI model-less server (like Minecraft): zero model, log_match readiness,
// interactive stdin command + output capture, persistent state_dir, and graceful stdin stop.
func TestCustomModelLessStdinServerAndGracefulStop(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Launcher = &launch.ProcessLauncher{Log: m.Log}
	m.StateDir = t.TempDir()

	var revoked atomic.Bool
	m.RuntimeEnv = func(_ context.Context, rec *v1.Instance, _ *v1.CustomRuntimeSpec) (map[string]string, func()) {
		return map[string]string{
			"NEBU_RUNTIME_TOKEN": "nebu_rt_testtoken1234567890",
			"NEBU_GATEWAY_URL":   "http://127.0.0.1:18080/_runtime/gateway",
		}, func() { revoked.Store(true) }
	}

	var customReadyCalled atomic.Bool
	var customStopped atomic.Bool
	m.OnCustomReady = func(_ context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec, ports map[string]int) ([]*v1.CustomExposureStatus, []*v1.CustomOperationInfo, error) {
		customReadyCalled.Store(true)
		return []*v1.CustomExposureStatus{{Kind: "listen", Port: "game", Target: "127.0.0.1:0"}}, nil, nil
	}
	m.OnCustomStop = func(id string) {
		customStopped.Store(true)
	}

	scriptDir := t.TempDir()
	script := filepath.Join(scriptDir, "fake-mc.sh")
	body := `#!/bin/sh
echo "STATE=$NEBU_STATE_DIR"
echo "MANIFEST=$NEBU_LAUNCH_FILE"
echo "Done (0.01s)! For help, type help"
while IFS= read -r line; do
  case "$line" in
    stop)
      echo "Saving worlds..."
      echo "CLEAN_STOP"
      exit 0
      ;;
    *)
      echo "CONSOLE: $line"
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	spec := &v1.CustomRuntimeSpec{
		Id:   "fake-mc",
		Name: "Fake Minecraft",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"{{.BundleDir}}/fake-mc.sh"},
			Workdir: "{{.StateDir}}",
			Stdin:   true,
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Ready: &v1.CustomProbe{
				LogMatch: `Done \([0-9.]+s\)!`,
			},
			Stop: &v1.CustomStop{
				Stdin:   "stop\n",
				GraceMs: 5000,
			},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_ON_FAILURE,
		},
		Inject: &v1.CustomInject{
			Gateway:        true,
			LaunchManifest: true,
		},
	}
	rt, err := runtimes.NewCustomSpecRuntime(spec, scriptDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Runtimes.SetCustom(rt); err != nil {
		t.Fatal(err)
	}

	// Launch with NO stored model at all!
	in, _, err := m.Run(ctx, &v1.RunRequest{
		RuntimeId: "fake-mc",
		Name:      "survival",
	})
	if err != nil {
		t.Fatalf("Run model-less custom runtime: %v", err)
	}
	waitFor(t, "fake-mc ready", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	rec := current(t, m, in.GetId())
	if !customReadyCalled.Load() {
		t.Fatal("OnCustomReady was not called")
	}
	if !rec.GetInventory().GetCustom().GetStdin() {
		t.Fatal("custom inventory did not record stdin=true")
	}

	// Send interactive console command and match response line.
	lines, matched, err := m.SendStdin(ctx, in.GetId(), "say hello nebu\n", 5000, `CONSOLE: say hello nebu`)
	if err != nil {
		t.Fatalf("SendStdin: %v", err)
	}
	if !matched || !strings.Contains(strings.Join(lines, "\n"), "CONSOLE: say hello nebu") {
		t.Fatalf("expected matched console echo, got matched=%v lines=%v", matched, lines)
	}

	// Stop triggers stop.stdin ("stop\n"), cleanly saves and exits, revokes token, and calls OnCustomStop.
	stopped, err := m.Stop(ctx, in.GetId())
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopped.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED {
		t.Fatalf("state = %v, want STOPPED", stopped.GetState())
	}
	if !revoked.Load() {
		t.Fatal("runtime token was not revoked on stop")
	}
	if !customStopped.Load() {
		t.Fatal("OnCustomStop was not called on stop")
	}
	var allLogs []string
	_ = m.Logs(ctx, in.GetId(), false, 0, func(ls []string) error {
		allLogs = append(allLogs, ls...)
		return nil
	})
	if !strings.Contains(strings.Join(allLogs, "\n"), "CLEAN_STOP") {
		t.Fatalf("process did not receive graceful stdin stop command; logs: %v", allLogs)
	}
}

// Verifies a zero-port headless worker with restart_policy=on_failure exits cleanly (exit 0)
// without entering a crash restart loop.
func TestCustomHeadlessWorkerCleanExitDoesNotRestart(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Launcher = &launch.ProcessLauncher{Log: m.Log}
	m.StateDir = t.TempDir()

	spec := &v1.CustomRuntimeSpec{
		Id:   "batch-worker",
		Name: "Batch Worker",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo STARTED; sleep 0.4; echo DONE; exit 0"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Ready:         &v1.CustomProbe{LogMatch: "STARTED"},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_ON_FAILURE,
		},
	}
	rt, err := runtimes.NewCustomSpecRuntime(spec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Runtimes.SetCustom(rt); err != nil {
		t.Fatal(err)
	}

	in, _, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "batch-worker", Name: "job-1"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitFor(t, "worker clean completion", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_STOPPED
	})
	rec := current(t, m, in.GetId())
	if rec.GetRestarts() != 0 {
		t.Fatalf("expected 0 restarts on clean exit 0, got %d", rec.GetRestarts())
	}
	if rec.GetDesiredRunning() {
		t.Fatal("DesiredRunning should be false after clean completion")
	}
	time.Sleep(50 * time.Millisecond)
	if current(t, m, in.GetId()).GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED {
		t.Fatal("worker should stay STOPPED")
	}
}

// Helper subprocess invoked by TestCustomHealthFallbackWithHTTPServer so the test needs no python/nc on PATH.
func TestHelperCustomHTTPServer(t *testing.T) {
	if os.Getenv("NEBU_TEST_HELPER_HTTP") != "1" {
		return
	}
	port := os.Getenv("NEBU_PORT")
	fmt.Println("HELPER_BOOTING")
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	fmt.Println("HELPER_LISTENING:" + port)
	_ = http.ListenAndServe("127.0.0.1:"+port, mux)
	os.Exit(0)
}

// Verifies Preparing -> Starting -> Ready transitions, once=true caching, live prepare & startup
// stdout streaming into the launch task log, and preserving stateDir on failure.
func TestCustomLifecyclePreparePhasesOnceAndTaskLogStreaming(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Launcher = &launch.ProcessLauncher{Log: m.Log}
	m.StateDir = t.TempDir()

	bundleDir := t.TempDir()
	gateFile := filepath.Join(t.TempDir(), "release-prepare")
	countFile := filepath.Join(t.TempDir(), "prepare-count")

	prepScript := filepath.Join(bundleDir, "bootstrap.sh")
	prepBody := fmt.Sprintf(`#!/bin/sh
echo "PREP_START phase=$NEBU_LIFECYCLE_PHASE state=$NEBU_STATE_DIR extra=$EXTRA_PREP"
echo x >> %q
while [ ! -f %q ]; do
  sleep 0.02
done
echo "PREP_DONE"
`, countFile, gateFile)
	if err := os.WriteFile(prepScript, []byte(prepBody), 0o755); err != nil {
		t.Fatal(err)
	}

	runScript := filepath.Join(bundleDir, "serve.sh")
	runBody := `#!/bin/sh
echo "SERVER_BOOT_STEP_1"
echo "SERVER_READY"
sleep 30
`
	if err := os.WriteFile(runScript, []byte(runBody), 0o755); err != nil {
		t.Fatal(err)
	}

	onceTrue := true
	spec := &v1.CustomRuntimeSpec{
		Id:   "prep-demo",
		Name: "Prepare Demo",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"{{.BundleDir}}/serve.sh"},
			Workdir: "{{.StateDir}}",
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{
				Command:   "/bin/sh",
				Args:      []string{"{{.BundleDir}}/bootstrap.sh"},
				Env:       map[string]string{"EXTRA_PREP": "ok"},
				Once:      &onceTrue,
				TimeoutMs: 30000,
			},
			Ready: &v1.CustomProbe{
				LogMatch:         "SERVER_READY",
				StartupTimeoutMs: 15000,
			},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rt, err := runtimes.NewCustomSpecRuntime(spec, bundleDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Runtimes.SetCustom(rt); err != nil {
		t.Fatal(err)
	}

	in, task1, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "prep-demo", Name: "demo-1"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Instance must enter PREPARING while bootstrap.sh is blocked on gateFile.
	waitFor(t, "instance preparing", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_PREPARING
	})
	prepRec := current(t, m, in.GetId())
	if cond := ConditionOf(prepRec.GetConditions(), CondPrepared); cond == nil || cond.GetReason() != ReasonPreparing {
		t.Fatalf("expected Prepared=Preparing condition while preparing, got %+v", prepRec.GetConditions())
	}

	// Release prepare and wait for READY.
	if err := os.WriteFile(gateFile, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "instance ready", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	readyRec := current(t, m, in.GetId())
	if !ConditionTrue(readyRec.GetConditions(), CondPrepared) {
		t.Fatalf("expected Prepared=True after prepare, got %+v", readyRec.GetConditions())
	}

	// Launch task log must contain BOTH prepare output and server startup stdout!
	_, taskLogs, err := m.Tasks.Get(task1.GetId())
	if err != nil {
		t.Fatalf("Tasks.Get: %v", err)
	}
	joined := strings.Join(taskLogs, "\n")
	for _, want := range []string{"PREP_START phase=prepare", "extra=ok", "PREP_DONE", "SERVER_BOOT_STEP_1", "SERVER_READY"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("launch task log missing %q:\n%s", want, joined)
		}
	}

	// Stop and start again: once=true must skip running bootstrap.sh a second time.
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_, task2, err := m.Start(ctx, in.GetId())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitFor(t, "instance ready second run", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	rawCount, err := os.ReadFile(countFile)
	if err != nil {
		t.Fatalf("read countFile: %v", err)
	}
	if runs := len(strings.Fields(string(rawCount))); runs != 1 {
		t.Fatalf("expected prepare to run once, ran %d times", runs)
	}
	_, task2Logs, err := m.Tasks.Get(task2.GetId())
	if err != nil {
		t.Fatalf("Tasks.Get second run: %v", err)
	}
	if !strings.Contains(strings.Join(task2Logs, "\n"), "prepare: already completed") {
		t.Fatalf("expected cached prepare message on second run, got:\n%s", strings.Join(task2Logs, "\n"))
	}
	_, _ = m.Stop(ctx, in.GetId())
}

// Verifies once=false reruns prepare on every start, custom markers created by prepare are not
// overwritten, and prepare timeout fails cleanly while preserving stateDir contents.
func TestCustomPrepareOnceFalseCustomMarkerAndTimeout(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Launcher = &launch.ProcessLauncher{Log: m.Log}
	m.StateDir = t.TempDir()

	// 1. once=false runs prepare every time.
	countFile := filepath.Join(t.TempDir(), "every-count")
	onceFalse := false
	everySpec := &v1.CustomRuntimeSpec{
		Id: "prep-every",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo READY; sleep 30"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{
				Command: "/bin/sh",
				Args:    []string{"-c", fmt.Sprintf("echo x >> %q", countFile)},
				Once:    &onceFalse,
			},
			Ready:         &v1.CustomProbe{LogMatch: "READY"},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rtEvery, err := runtimes.NewCustomSpecRuntime(everySpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Runtimes.SetCustom(rtEvery)
	in, _, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "prep-every", Name: "every-1"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "every-1 ready", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	_, _ = m.Stop(ctx, in.GetId())
	if _, _, err := m.Start(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "every-1 ready twice", func() bool {
		return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	rawCount, _ := os.ReadFile(countFile)
	if runs := len(strings.Fields(string(rawCount))); runs != 2 {
		t.Fatalf("expected once=false prepare to run 2 times, ran %d", runs)
	}
	_, _ = m.Stop(ctx, in.GetId())

	// 2. Custom marker created by prepare script itself must not be overwritten.
	onceTrue := true
	markerSpec := &v1.CustomRuntimeSpec{
		Id: "prep-marker",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo READY; sleep 30"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{
				Command: "/bin/sh",
				Args:    []string{"-c", `printf 'KEEP_ME' > "$NEBU_STATE_DIR/custom.bin"`},
				Once:    &onceTrue,
				Marker:  "{{.StateDir}}/custom.bin",
			},
			Ready:         &v1.CustomProbe{LogMatch: "READY"},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rtMarker, _ := runtimes.NewCustomSpecRuntime(markerSpec, t.TempDir())
	_ = m.Runtimes.SetCustom(rtMarker)
	inM, _, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "prep-marker", Name: "marker-1"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "marker-1 ready", func() bool {
		return current(t, m, inM.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	markerData, err := os.ReadFile(filepath.Join(m.StateDir, "marker-1", "custom.bin"))
	if err != nil || string(markerData) != "KEEP_ME" {
		t.Fatalf("custom marker overwritten or missing: data=%q err=%v", string(markerData), err)
	}
	_, _ = m.Stop(ctx, inM.GetId())

	// 3. Prepare timeout fails cleanly with PrepareFailed and preserves stateDir files.
	timeoutSpec := &v1.CustomRuntimeSpec{
		Id: "prep-timeout",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo READY; sleep 30"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{
				Command:   "/bin/sh",
				Args:      []string{"-c", `echo partial > "$NEBU_STATE_DIR/partial.txt"; sleep 10`},
				TimeoutMs: 150,
			},
			Ready:         &v1.CustomProbe{LogMatch: "READY"},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rtTimeout, _ := runtimes.NewCustomSpecRuntime(timeoutSpec, t.TempDir())
	_ = m.Runtimes.SetCustom(rtTimeout)
	inT, _, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "prep-timeout", Name: "timeout-1"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "timeout-1 failed", func() bool {
		return current(t, m, inT.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_FAILED
	})
	recT := current(t, m, inT.GetId())
	if !strings.Contains(recT.GetError(), "timed out") {
		t.Fatalf("expected timeout error, got %q", recT.GetError())
	}
	if cond := ConditionOf(recT.GetConditions(), CondPrepared); cond == nil || cond.GetReason() != ReasonPrepareFailed {
		t.Fatalf("expected PrepareFailed condition, got %+v", recT.GetConditions())
	}
	if _, err := os.Stat(filepath.Join(m.StateDir, "timeout-1", "partial.txt")); err != nil {
		t.Fatalf("expected stateDir partial file to be preserved on prepare failure: %v", err)
	}
}

// Verifies lifecycle.health acts as the readiness probe when lifecycle.ready is omitted,
// and that startup_timeout_ms enforces a readiness deadline while streaming startup stdout to the task log.
func TestCustomHealthFallbackAndStartupTimeout(t *testing.T) {
	quickBackoff(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	m.Launcher = &launch.ProcessLauncher{Log: m.Log}
	m.StateDir = t.TempDir()

	// 1. Omitting ready and setting only lifecycle.health waits for HTTP /health to pass.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	okSpec := &v1.CustomRuntimeSpec{
		Id: "health-only-ok",
		Launch: &v1.CustomLaunchSpec{
			Command: exe,
			Args:    []string{"-test.run=^TestHelperCustomHTTPServer$"},
			Env:     map[string]string{"NEBU_TEST_HELPER_HTTP": "1"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Ports: []*v1.CustomPort{
			{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Lifecycle: &v1.CustomLifecycle{
			Health: &v1.CustomProbe{
				Port:             "api",
				HttpPath:         "/health",
				StartupTimeoutMs: 10000,
			},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rtOK, err := runtimes.NewCustomSpecRuntime(okSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Runtimes.SetCustom(rtOK)
	inOK, taskOK, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "health-only-ok", Name: "health-ok"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "health-ok ready", func() bool {
		return current(t, m, inOK.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
	})
	_, logsOK, err := m.Tasks.Get(taskOK.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(logsOK, "HELPER_BOOTING") {
		t.Fatalf("expected startup stdout in task log, got: %v", logsOK)
	}
	_, _ = m.Stop(ctx, inOK.GetId())

	// 2. Omitting ready and setting lifecycle.health with startup_timeout_ms fails when /health never comes up.
	stuckSpec := &v1.CustomRuntimeSpec{
		Id: "health-only-timeout",
		Launch: &v1.CustomLaunchSpec{
			Command: "/bin/sh",
			Args:    []string{"-c", "echo STILL_INSTALLING_DEPS; sleep 30"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Ports: []*v1.CustomPort{
			{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Lifecycle: &v1.CustomLifecycle{
			Health: &v1.CustomProbe{
				Port:             "api",
				HttpPath:         "/health",
				IntervalMs:       50,
				StartupTimeoutMs: 350,
			},
			RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
		},
	}
	rtStuck, err := runtimes.NewCustomSpecRuntime(stuckSpec, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Runtimes.SetCustom(rtStuck)
	inStuck, taskStuck, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "health-only-timeout", Name: "health-stuck"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "health-stuck failed", func() bool {
		return current(t, m, inStuck.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_FAILED
	})
	recStuck := current(t, m, inStuck.GetId())
	if !strings.Contains(recStuck.GetError(), "timed out") {
		t.Fatalf("expected readiness timeout error, got %q", recStuck.GetError())
	}
	_, logsStuck, err := m.Tasks.Get(taskStuck.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(logsStuck, "\n"), "STILL_INSTALLING_DEPS") {
		t.Fatalf("expected process stdout streamed to task log before timeout, got: %v", logsStuck)
	}
}

// Verifies a custom runtime with lifecycle.health.http_path and model_route publishes its
// health path to the pool and stays ROUTE_STATE_READY both when SkipManagedProbe is enabled
// (daemon mode) and when pool health probing is active (remote/test mode).
func TestCustomModelRouteStaysReadyInPoolManager(t *testing.T) {
	quickBackoff(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, skipManaged := range []bool{false, true} {
		name := "probe_active"
		if skipManaged {
			name = "skip_managed_probe"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			n := newSeatNode(t, ctx)
			m := n.manager(t, ctx, nil)
			m.Launcher = &launch.ProcessLauncher{Log: m.Log}
			m.StateDir = t.TempDir()

			pm, err := pools.New(ctx, pools.Options{
				DB:               n.db,
				Events:           events.New(),
				NodeID:           "n1",
				Scrape:           scrape.Pace{Deciding: 20 * time.Millisecond, Working: 20 * time.Millisecond, Idle: 20 * time.Millisecond},
				ProbeInterval:    15 * time.Millisecond,
				CatalogInterval:  time.Hour,
				SkipManagedProbe: skipManaged,
			})
			if err != nil {
				t.Fatal(err)
			}
			pm.SetIndexer(prefixcache.New(prefixcache.Config{}), prefixcache.Config{})
			if err := pm.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pm.Close() })
			m.Registrar = pm

			spec := &v1.CustomRuntimeSpec{
				Id: "basalt-test",
				Launch: &v1.CustomLaunchSpec{
					Command: exe,
					Args:    []string{"-test.run=^TestHelperCustomHTTPServer$"},
					Env:     map[string]string{"NEBU_TEST_HELPER_HTTP": "1"},
					Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
				},
				Ports: []*v1.CustomPort{
					{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
				},
				Expose: []*v1.CustomExpose{
					{Port: "api", ModelRoute: true, WireFlavor: v1.ApiFlavor_API_FLAVOR_OPENAI, Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY},
				},
				Lifecycle: &v1.CustomLifecycle{
					Health: &v1.CustomProbe{
						Port:             "api",
						HttpPath:         "/health",
						StartupTimeoutMs: 10000,
					},
					RestartPolicy: v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER,
				},
			}
			rt, err := runtimes.NewCustomSpecRuntime(spec, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := m.Runtimes.SetCustom(rt); err != nil {
				t.Fatal(err)
			}

			in, _, err := m.Run(ctx, &v1.RunRequest{RuntimeId: "basalt-test", Name: "deepseek-unbound"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			waitFor(t, "basalt-test ready", func() bool {
				return current(t, m, in.GetId()).GetState() == v1.InstanceState_INSTANCE_STATE_READY
			})

			// Let several probe intervals elapse to ensure pool probing does not mark the endpoint unhealthy.
			time.Sleep(100 * time.Millisecond)

			route, ok := pm.Route("deepseek-unbound")
			if !ok {
				t.Fatal("route deepseek-unbound missing")
			}
			if route.GetStatus().GetState() != v1.RouteState_ROUTE_STATE_READY {
				t.Fatalf("route state = %v, want READY (conditions=%+v)", route.GetStatus().GetState(), route.GetStatus().GetConditions())
			}
			poolID := route.GetStatus().GetPoolIds()[0]
			pool, ok := pm.Pool(poolID)
			if !ok {
				t.Fatalf("pool %s missing", poolID)
			}
			if got := pool.GetSpec().GetMetrics().GetHealthPath(); got != "/health" {
				t.Fatalf("pool metrics health_path = %q, want /health", got)
			}
			if pool.GetStatus().GetReadyEndpoints() != 1 {
				t.Fatalf("pool ready endpoints = %d, want 1 (endpoints=%+v)", pool.GetStatus().GetReadyEndpoints(), pool.GetStatus().GetEndpoints())
			}
			if !skipManaged {
				ep := pm.Store().Endpoints(datalayer.PoolID(poolID), nil)[0]
				h, ok := datalayer.Attribute[*datalayer.HealthState](ep, datalayer.CollectorHealth)
				if !ok || !h.Healthy {
					t.Fatalf("expected active pool probe to confirm healthy, got ok=%v state=%+v", ok, h)
				}
			}
			_, _ = m.Stop(ctx, in.GetId())
		})
	}
}

func TestCustomMembershipAdHocHealthPathAndNamedHealthPort(t *testing.T) {
	// Ad-hoc custom runtime derives health_path from launch params into pool Membership.
	adHoc := runtimes.Custom{}
	mem, err := MembershipOf(adHoc, &v1.Instance{
		Id:        "i1",
		Name:      "adhoc",
		RuntimeId: runtimes.BuiltInCustomID,
		Params:    map[string]string{"health_path": "readyz"},
	}, "", "")
	if err != nil {
		t.Fatalf("MembershipOf ad-hoc: %v", err)
	}
	if mem.Metrics.GetHealthPath() != "/readyz" {
		t.Fatalf("ad-hoc Membership.Metrics.HealthPath = %q, want /readyz", mem.Metrics.GetHealthPath())
	}

	// Custom runtime with dedicated named health and metrics ports publishes those ports on its endpoint.
	spec := &v1.CustomRuntimeSpec{
		Id:     "split-ports",
		Launch: &v1.CustomLaunchSpec{Command: "/bin/true"},
		Ports: []*v1.CustomPort{
			{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
			{Name: "health", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
			{Name: "metrics", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Lifecycle: &v1.CustomLifecycle{
			Health:      &v1.CustomProbe{Port: "health", HttpPath: "/healthz"},
			MetricsPort: "metrics",
		},
	}
	rt, err := runtimes.NewCustomSpecRuntime(spec, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in := m.newInstance(&v1.Instance{
		Id:        "i2",
		Name:      "split",
		RuntimeId: "split-ports",
		Endpoint:  "http://127.0.0.1:18080",
	}, rt)
	in.setCustomRuntime(spec, map[string]int{"api": 18080, "health": 18081, "metrics": 18082}, nil, "", nil)
	eps, err := m.endpoints(ctx, in)
	if err != nil {
		t.Fatalf("endpoints: %v", err)
	}
	if len(eps) != 1 || eps[0].Address.Port != 18080 || eps[0].HealthPort != 18081 || eps[0].MetricsPort != 18082 {
		t.Fatalf("unexpected endpoint ports: %+v", eps)
	}
}
