package instances

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/launch"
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
