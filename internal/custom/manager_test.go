package custom

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func TestYAMLCodecRoundTripAndShortEnums(t *testing.T) {
	raw := `
id: mc-paper
name: PaperMC Server
launch:
  driver: process
  command: java
  args: ["-Xmx4G", "-jar", "{{.BundleDir}}/paper.jar", "nogui"]
  workdir: "{{.StateDir}}"
  stdin: true
  model: none
ports:
  - name: game
    protocol: tcp
    bind: host
    port: 25565
expose:
  - port: game
    listen: "0.0.0.0:25565"
    auth: none
lifecycle:
  ready:
    log_match: 'Done \([0-9.]+s\)!'
  stop:
    stdin: "stop\n"
    grace_ms: 30000
  restart_policy: on_failure
interface:
  operations:
    - name: say
      description: Broadcast a chat message
      stdin_template: "say {{.message}}"
      input_schema:
        type: object
        properties:
          message:
            type: string
        required: [message]
`
	spec, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	if spec.GetId() != "mc-paper" || spec.GetLaunch().GetModel() != v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE {
		t.Fatalf("unexpected spec: %+v", spec)
	}
	if spec.GetPorts()[0].GetProtocol() != v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP {
		t.Fatalf("port protocol = %v", spec.GetPorts()[0].GetProtocol())
	}
	if !strings.Contains(spec.GetInterface().GetOperations()[0].GetInputSchema(), `"message"`) {
		t.Fatalf("input_schema object was not stringified: %q", spec.GetInterface().GetOperations()[0].GetInputSchema())
	}

	out, err := MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !strings.Contains(string(out), "protocol: tcp") || !strings.Contains(string(out), "model: none") {
		t.Fatalf("expected short enum names in marshaled YAML:\n%s", string(out))
	}
	roundTrip, err := ParseYAML(out)
	if err != nil {
		t.Fatalf("round-trip ParseYAML: %v", err)
	}
	if roundTrip.GetId() != "mc-paper" || roundTrip.GetLifecycle().GetRestartPolicy() != v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_ON_FAILURE {
		t.Fatalf("round-trip mismatch: %+v", roundTrip)
	}
}

func TestManagerDropInWatchPutDeleteAndJailedFiles(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	roDir := t.TempDir()
	stateDir := t.TempDir()

	// Seed a read-only GitOps custom runtime and a broken drop-in runtime.
	if err := os.MkdirAll(filepath.Join(roDir, "ro-app"), 0o755); err != nil {
		t.Fatal(err)
	}
	roYAML := "id: ro-app\nname: RO App\nlaunch:\n  command: /bin/true\n  model: none\n"
	if err := os.WriteFile(filepath.Join(roDir, "ro-app", "runtime.yaml"), []byte(roYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "broken.yaml"), []byte("id: broken\nlaunch:\n  driver: invalid_driver\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	mgr := &Manager{
		Dir:          primary,
		ReadOnlyDirs: []string{roDir},
		StateDir:     stateDir,
		Runtimes:     reg,
		Events:       bus,
	}
	if err := mgr.Load(ctx); err != nil {
		t.Fatalf("Load: %v", err)
	}

	// ro-app is valid and registered; broken is surfaced with Valid=false condition and NOT registered.
	roRec, err := mgr.Get("ro-app")
	if err != nil || !roRec.GetValid() || !roRec.GetReadOnly() {
		t.Fatalf("ro-app = %+v err=%v", roRec, err)
	}
	if _, err := reg.Get("ro-app"); err != nil {
		t.Fatalf("ro-app not registered in runtime registry: %v", err)
	}
	brokenRec, err := mgr.Get("broken")
	if err != nil || brokenRec.GetValid() || brokenRec.GetError() == "" {
		t.Fatalf("broken = %+v err=%v", brokenRec, err)
	}
	if _, err := reg.Get("broken"); err == nil {
		t.Fatal("invalid runtime must not be registered")
	}

	// Mutating a read-only runtime fails with ErrReadOnly.
	if _, err := mgr.Delete(ctx, "ro-app", false); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Delete read-only err = %v, want ErrReadOnly", err)
	}

	// Put a writable runtime via API and verify runtime.yaml on disk + registry registration.
	putRec, err := mgr.Put(ctx, &v1.PutCustomRuntimeRequest{
		RawYaml: "id: echo-svc\nname: Echo\nlaunch:\n  command: /bin/sh\n  args: ['-c', '{{.BundleDir}}/run.sh']\n  model: none\nports:\n  - name: http\n    protocol: http\nexpose:\n  - port: http\n    http_path: /echo\n",
	})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !putRec.GetValid() || putRec.GetReadOnly() {
		t.Fatalf("putRec = %+v", putRec)
	}
	if _, err := os.Stat(filepath.Join(primary, "echo-svc", "runtime.yaml")); err != nil {
		t.Fatalf("runtime.yaml missing on disk: %v", err)
	}
	if _, err := reg.Get("echo-svc"); err != nil {
		t.Fatalf("echo-svc not registered: %v", err)
	}

	// Preview renders command, args, env, and ports.
	prev, err := mgr.Preview(ctx, &v1.PreviewCustomRuntimeRequest{
		RawYaml:  putRec.GetRawYaml(),
		SlotName: "my-echo",
	})
	if err != nil || !prev.GetValid() || len(prev.GetCommand()) < 3 || prev.GetPorts()["http"] == 0 {
		t.Fatalf("Preview = %+v err=%v", prev, err)
	}

	// Bundle & slot file operations + strict path jailing.
	f, err := mgr.PutRuntimeFile("echo-svc", "run.sh", []byte("#!/bin/sh\necho hi\n"), true)
	if err != nil || !f.GetExecutable() {
		t.Fatalf("PutRuntimeFile = %+v err=%v", f, err)
	}
	clean, data, _, trunc, execBit, err := mgr.ReadRuntimeFile("echo-svc", "run.sh", 0)
	if err != nil || clean != "run.sh" || trunc || !execBit || !strings.Contains(string(data), "echo hi") {
		t.Fatalf("ReadRuntimeFile = %q %q trunc=%v exec=%v err=%v", clean, string(data), trunc, execBit, err)
	}

	// Reject traversal & symlink escapes.
	if _, err := mgr.PutRuntimeFile("echo-svc", "../escape.txt", []byte("no"), false); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("traversal err = %v, want ErrPathEscape", err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	_ = os.Symlink(outside, filepath.Join(putRec.GetBundleDir(), "link.txt"))
	if _, _, _, _, _, err := mgr.ReadRuntimeFile("echo-svc", "link.txt", 0); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("symlink escape err = %v, want ErrPathEscape", err)
	}

	// Slot workspace files work independently of bundle files.
	if _, err := mgr.PutSlotFile("my-echo", "world/server.properties", []byte("motd=Nebu\n"), false); err != nil {
		t.Fatalf("PutSlotFile: %v", err)
	}
	_, slotFiles, err := mgr.ListSlotFiles("my-echo", "")
	if err != nil || len(slotFiles) < 2 {
		t.Fatalf("ListSlotFiles = %+v err=%v", slotFiles, err)
	}

	// Delete respects InUse unless force=true.
	mgr.InUse = func(id string) []string {
		if id == "echo-svc" {
			return []string{"slot:my-echo"}
		}
		return nil
	}
	if _, err := mgr.Delete(ctx, "echo-svc", false); !errors.Is(err, ErrInUse) {
		t.Fatalf("Delete in-use err = %v, want ErrInUse", err)
	}
	if _, err := mgr.Delete(ctx, "echo-svc", true); err != nil {
		t.Fatalf("Delete force: %v", err)
	}
	if _, err := reg.Get("echo-svc"); err == nil {
		t.Fatal("deleted custom runtime still in registry")
	}
}

func TestYAMLCodecLifecyclePrepareAndPreview(t *testing.T) {
	raw := `
id: flito-runtime
name: FLiTo Service
launch:
  driver: process
  command: "{{.StateDir}}/.venv/bin/python"
  args: ["{{.BundleDir}}/server.py", "--port", "{{.Port}}"]
  model: none
ports:
  - name: api
    protocol: http
expose:
  - port: api
    http_path: /flito
lifecycle:
  prepare:
    command: "{{.BundleDir}}/bootstrap.sh"
    args: ["--locked"]
    once: false
    timeout_ms: 5400000
    marker: "{{.StateDir}}/.bootstrapped"
    env:
      PIXI_HOME: "{{.StateDir}}/.pixi"
  health:
    port: api
    http_path: /health
    startup_timeout_ms: 120000
`
	spec, err := ParseYAML([]byte(raw))
	if err != nil {
		t.Fatalf("ParseYAML: %v", err)
	}
	prep := spec.GetLifecycle().GetPrepare()
	if prep == nil || prep.GetCommand() != "{{.BundleDir}}/bootstrap.sh" || prep.GetTimeoutMs() != 5400000 || prep.Once == nil || prep.GetOnce() {
		t.Fatalf("unexpected prepare spec: %+v", prep)
	}
	if h := spec.GetLifecycle().GetHealth(); h == nil || h.GetStartupTimeoutMs() != 120000 || h.GetHttpPath() != "/health" {
		t.Fatalf("unexpected health spec: %+v", h)
	}
	marshaled, err := MarshalYAML(spec)
	if err != nil {
		t.Fatalf("MarshalYAML: %v", err)
	}
	if !strings.Contains(string(marshaled), "once: false") || !strings.Contains(string(marshaled), "startup_timeout_ms: 120000") {
		t.Fatalf("unexpected marshaled yaml:\n%s", string(marshaled))
	}

	reg, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	mgr := &Manager{
		Dir:      t.TempDir(),
		StateDir: t.TempDir(),
		Runtimes: reg,
		Events:   events.New(),
	}
	prev, err := mgr.Preview(context.Background(), &v1.PreviewCustomRuntimeRequest{
		RawYaml:  raw,
		SlotName: "flito",
	})
	if err != nil || !prev.GetValid() {
		t.Fatalf("Preview failed: prev=%+v err=%v", prev, err)
	}
	if len(prev.GetPrepareCommand()) < 2 || prev.GetPrepareCommand()[1] != "--locked" {
		t.Fatalf("unexpected prepare preview command: %v", prev.GetPrepareCommand())
	}
	if prev.GetPrepareEnv()["NEBU_LIFECYCLE_PHASE"] != "prepare" || !strings.HasSuffix(prev.GetPrepareEnv()["PIXI_HOME"], "/.pixi") {
		t.Fatalf("unexpected prepare preview env: %+v", prev.GetPrepareEnv())
	}
}
