package runtimes

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestCustomAdHocSpecAndLaunch(t *testing.T) {
	rt := Custom{}
	if !IsOpaque(rt) {
		t.Fatal("Custom must be opaque")
	}
	if !AcceptsFormat(rt, "raw") || !AcceptsFormat(rt, "anything") || !AcceptsFormat(rt, "") {
		t.Fatal("Custom must accept every format")
	}
	if NeedsInstall(rt, map[string]string{"command": "/usr/bin/python3"}) {
		t.Fatal("explicit command without Install template should not require an install")
	}
	if !NeedsInstall(rt, map[string]string{}) {
		t.Fatal("empty command should require an adopted install")
	}

	rawParams := map[string]string{
		"command":        "java",
		"workdir":        "{{.StateDir}}",
		"stdin":          "true",
		"model_mode":     "none",
		"protocol":       "tcp",
		"listen":         "0.0.0.0:25565",
		"log_match":      `Done \(`,
		"stop_stdin":     "stop",
		"restart_policy": "on_failure",
	}
	spec := EffectiveCustomSpec(rt, rawParams)
	if spec == nil {
		t.Fatal("EffectiveCustomSpec returned nil")
	}
	if !spec.GetLaunch().GetStdin() || spec.GetLaunch().GetModel() != v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE {
		t.Fatalf("launch spec mismatch: %+v", spec.GetLaunch())
	}
	if len(spec.GetPorts()) != 1 || spec.GetPorts()[0].GetProtocol() != v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP {
		t.Fatalf("ports mismatch: %+v", spec.GetPorts())
	}
	if len(spec.GetExpose()) != 1 || spec.GetExpose()[0].GetListen() != "0.0.0.0:25565" {
		t.Fatalf("expose mismatch: %+v", spec.GetExpose())
	}

	resolved, err := Resolve(rt, rawParams)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	cmd, err := rt.Launch(Launch{
		Name:       "survival",
		Params:     resolved,
		Host:       "127.0.0.1",
		Port:       25565,
		Ports:      map[string]int{"main": 25565},
		StateDir:   "/state/survival",
		CacheDir:   "/state/survival/cache",
		TmpDir:     "/state/survival/tmp",
		InstanceID: "inst-1",
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	if cmd.Command != "java" || cmd.WorkDir != "/state/survival" || !cmd.Stdin {
		t.Fatalf("unexpected cmd: %+v", cmd)
	}
	if cmd.Env["NEBU_PORT"] != "25565" || cmd.Env["NEBU_PORT_MAIN"] != "25565" || cmd.Env["NEBU_STATE_DIR"] != "/state/survival" {
		t.Fatalf("unexpected env: %+v", cmd.Env)
	}
}

func TestCustomSpecRuntimeProcessAndContainer(t *testing.T) {
	mcSpec := &v1.CustomRuntimeSpec{
		Id:   "minecraft",
		Name: "Minecraft Server",
		Launch: &v1.CustomLaunchSpec{
			Command: "java",
			Args:    []string{"-Xmx{{.Param \"heap_gb\"}}G", "-jar", "{{.BundleDir}}/server.jar", "nogui"},
			Workdir: "{{.StateDir}}",
			Stdin:   true,
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Params: []*v1.Param{
			{Name: "heap_gb", Label: "Heap GB", Type: v1.ParamType_PARAM_TYPE_INT, Default: "4"},
		},
		Ports: []*v1.CustomPort{
			{Name: "game", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP, Bind: v1.CustomBindMode_CUSTOM_BIND_MODE_HOST, Port: 25565},
			{Name: "rcon", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP, Bind: v1.CustomBindMode_CUSTOM_BIND_MODE_LOOPBACK},
		},
		Expose: []*v1.CustomExpose{
			{Port: "game", Listen: "0.0.0.0:25565", Auth: v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE},
		},
		Lifecycle: &v1.CustomLifecycle{
			Ready: &v1.CustomProbe{LogMatch: `Done \([0-9.]+s\)!`},
			Stop:  &v1.CustomStop{Stdin: "stop\n", GraceMs: 30000},
		},
	}

	errs, warnings := ValidateCustomSpec(mcSpec)
	if len(errs) != 0 {
		t.Fatalf("expected valid minecraft spec, got errors: %v", errs)
	}
	if len(warnings) == 0 {
		t.Fatal("expected warning for unauthenticated non-loopback listener")
	}

	rt, err := NewCustomSpecRuntime(mcSpec, "/custom/minecraft")
	if err != nil {
		t.Fatalf("NewCustomSpecRuntime: %v", err)
	}
	if NeedsInstall(rt, nil) {
		t.Fatal("minecraft runtime has explicit java command and should not need an install")
	}
	params, err := Assume(rt, map[string]string{"heap_gb": "8"})
	if err != nil {
		t.Fatalf("assume: %v", err)
	}
	cmd, err := rt.Launch(Launch{
		Name:       "world-1",
		Params:     params,
		Host:       "127.0.0.1",
		Port:       25565,
		Ports:      map[string]int{"game": 25565, "rcon": 25575},
		BundleDir:  "/custom/minecraft",
		StateDir:   "/state/world-1",
		CacheDir:   "/state/world-1/cache",
		TmpDir:     "/state/world-1/tmp",
		InstanceID: "inst-mc",
		Devices: []*v1.Device{
			{Id: "GPU-abc", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "0"}},
		},
	})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	wantArgs := []string{"-Xmx8G", "-jar", "/custom/minecraft/server.jar", "nogui"}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("args = %v, want %v", cmd.Args, wantArgs)
	}
	if cmd.Env["NEBU_PORT_GAME"] != "25565" || cmd.Env["NEBU_PORT_RCON"] != "25575" || cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-abc" {
		t.Fatalf("env = %+v", cmd.Env)
	}

	// Container launch renders podman/docker args with mounts, env, and GPU passthrough.
	ctrSpec := &v1.CustomRuntimeSpec{
		Id:   "comfy-ctr",
		Name: "ComfyUI Container",
		Launch: &v1.CustomLaunchSpec{
			Driver:        v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER,
			Image:         "ghcr.io/example/comfy:latest",
			ContainerArgs: []string{"--shm-size=4g"},
			Args:          []string{"--port", "{{.Port}}"},
			Env:           map[string]string{"FOO": "bar"},
			Model:         v1.CustomModelMode_CUSTOM_MODEL_MODE_OPTIONAL,
		},
		Ports: []*v1.CustomPort{
			{Name: "http", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Expose: []*v1.CustomExpose{
			{Port: "http", HttpHost: "comfy.localhost"},
		},
	}
	crt, err := NewCustomSpecRuntime(ctrSpec, "/custom/comfy-ctr")
	if err != nil {
		t.Fatalf("NewCustomSpecRuntime container: %v", err)
	}
	ccmd, err := crt.Launch(Launch{
		Name:      "comfy",
		Host:      "127.0.0.1",
		Port:      18188,
		Ports:     map[string]int{"http": 18188},
		BundleDir: "/custom/comfy-ctr",
		StateDir:  "/state/comfy",
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "0"}},
		},
	})
	if err != nil {
		t.Fatalf("container launch: %v", err)
	}
	joined := strings.Join(ccmd.Args, " ")
	base := filepath.Base(ccmd.Command)
	if (base != "podman" && base != "docker" && base != "nerdctl") || !strings.Contains(joined, "--shm-size=4g") || !strings.Contains(joined, "ghcr.io/example/comfy:latest") || !strings.Contains(joined, "--port 18188") {
		t.Fatalf("unexpected container cmd: %s %v", ccmd.Command, ccmd.Args)
	}
}

func TestValidateCustomSpecRejectsInvalid(t *testing.T) {
	bad := &v1.CustomRuntimeSpec{
		Id: "BAD ID!",
		Expose: []*v1.CustomExpose{
			{Port: "missing", HttpPath: "/"},
			{Port: "missing", HttpPath: "/nebu.v1.InstanceService"},
		},
		Lifecycle: &v1.CustomLifecycle{
			Ready: &v1.CustomProbe{LogMatch: "[unclosed"},
		},
	}
	errs, _ := ValidateCustomSpec(bad)
	if len(errs) < 4 {
		t.Fatalf("expected >=4 validation errors, got %v", errs)
	}
}

func TestRegistryDynamicCustomOverlay(t *testing.T) {
	reg := registry(t)
	if !reg.IsBuiltIn("llamacpp") || !reg.IsBuiltIn("custom") {
		t.Fatal("built-in runtimes must be marked built-in")
	}
	// Refuses overwriting built-in ID.
	badBuiltIn, err := NewCustomSpecRuntime(&v1.CustomRuntimeSpec{
		Id:     "llamacpp",
		Launch: &v1.CustomLaunchSpec{Command: "echo"},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetCustom(badBuiltIn); err == nil {
		t.Fatal("SetCustom must reject built-in IDs")
	}

	rt, err := NewCustomSpecRuntime(&v1.CustomRuntimeSpec{
		Id:     "my-worker",
		Name:   "My Worker",
		Launch: &v1.CustomLaunchSpec{Command: "echo", Model: v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE},
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.SetCustom(rt); err != nil {
		t.Fatalf("SetCustom: %v", err)
	}
	got, err := reg.Get("my-worker")
	if err != nil || !IsOpaque(got) || got.Name() != "My Worker" {
		t.Fatalf("Get custom runtime: %v %v", got, err)
	}
	if reg.API("my-worker") != v1.ApiFlavor_API_FLAVOR_OPAQUE {
		t.Fatalf("API = %v, want OPAQUE", reg.API("my-worker"))
	}
	reg.DeleteCustom("my-worker")
	if _, err := reg.Get("my-worker"); err == nil {
		t.Fatal("deleted custom runtime should not be found")
	}
}

func TestCustomPrepareRenderAndValidation(t *testing.T) {
	onceTrue := true
	onceFalse := false
	spec := &v1.CustomRuntimeSpec{
		Id:   "flito",
		Name: "FLiTo",
		Launch: &v1.CustomLaunchSpec{
			Command: "{{.StateDir}}/.venv/bin/python",
			Args:    []string{"{{.BundleDir}}/server.py", "--port", "{{.Port}}"},
			Workdir: "{{.StateDir}}",
			Env:     map[string]string{"SHARED_ENV": "from-launch", "OVERRIDE_ME": "launch"},
			Model:   v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Params: []*v1.Param{
			{Name: "workers", Flag: "--workers", Type: v1.ParamType_PARAM_TYPE_INT, Default: "2"},
		},
		Ports: []*v1.CustomPort{
			{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP},
		},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{
				Command:   "./bootstrap.sh",
				Args:      []string{"--state", "{{.StateDir}}"},
				Env:       map[string]string{"OVERRIDE_ME": "prepare", "PREP_ONLY": "1"},
				Once:      &onceTrue,
				TimeoutMs: 5400000,
			},
			Health: &v1.CustomProbe{
				Port:             "api",
				HttpPath:         "/health",
				StartupTimeoutMs: 120000,
			},
		},
	}

	errs, warnings := ValidateCustomSpec(spec)
	if len(errs) != 0 || len(warnings) != 0 {
		t.Fatalf("expected clean validation, got errs=%v warnings=%v", errs, warnings)
	}
	rt, err := NewCustomSpecRuntime(spec, "/custom/flito")
	if err != nil {
		t.Fatalf("NewCustomSpecRuntime: %v", err)
	}
	if !rt.Prepares("") {
		t.Fatal("expected Prepares() to return true")
	}
	if got := rt.PrepareTimeout(); got.Milliseconds() != 5400000 {
		t.Fatalf("PrepareTimeout = %v, want 5400000ms", got)
	}

	params, err := Assume(rt, map[string]string{"workers": "4", "env.HF_TOKEN": "tok-123"})
	if err != nil {
		t.Fatalf("Assume: %v", err)
	}
	cmd, marker, err := RenderCustomPrepare(spec, rt.Params(), "/custom/flito", Launch{
		Name:       "flito",
		Params:     params,
		BundleDir:  "/custom/flito",
		StateDir:   "/state/flito",
		CacheDir:   "/state/flito/cache",
		TmpDir:     "/tmp/flito",
		InstanceID: "inst-1",
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "0"}},
		},
	})
	if err != nil {
		t.Fatalf("RenderCustomPrepare: %v", err)
	}
	if cmd.Command != "/custom/flito/bootstrap.sh" {
		t.Fatalf("prepare command = %q, want /custom/flito/bootstrap.sh", cmd.Command)
	}
	wantArgs := []string{"--state", "/state/flito"}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("prepare args = %v, want %v (must not include server flagArgs)", cmd.Args, wantArgs)
	}
	if cmd.WorkDir != "/state/flito" {
		t.Fatalf("prepare workdir = %q, want /state/flito", cmd.WorkDir)
	}
	if cmd.Env["NEBU_STATE_DIR"] != "/state/flito" ||
		cmd.Env["NEBU_BUNDLE_DIR"] != "/custom/flito" ||
		cmd.Env["NEBU_LIFECYCLE_PHASE"] != "prepare" ||
		cmd.Env["SHARED_ENV"] != "from-launch" ||
		cmd.Env["OVERRIDE_ME"] != "prepare" ||
		cmd.Env["PREP_ONLY"] != "1" ||
		cmd.Env["HF_TOKEN"] != "tok-123" ||
		cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-0" {
		t.Fatalf("unexpected prepare env: %+v", cmd.Env)
	}
	if marker != filepath.Join("/state/flito", ".nebu-prepared", ".prepared") {
		t.Fatalf("marker = %q", marker)
	}

	// once: false disables marker caching; explicit custom marker renders as a template.
	spec.Lifecycle.Prepare.Once = &onceFalse
	if CustomPrepareOnce(spec.Lifecycle.Prepare) {
		t.Fatal("CustomPrepareOnce should be false when once=false")
	}
	_, noMarker, err := RenderCustomPrepare(spec, rt.Params(), "/custom/flito", Launch{StateDir: "/state/flito"})
	if err != nil || noMarker != "" {
		t.Fatalf("expected empty marker for once=false, got %q err=%v", noMarker, err)
	}
	spec.Lifecycle.Prepare.Once = nil
	spec.Lifecycle.Prepare.Marker = "{{.StateDir}}/.ready-marker"
	if !CustomPrepareOnce(spec.Lifecycle.Prepare) {
		t.Fatal("CustomPrepareOnce should default to true when once is omitted")
	}
	_, customMarker, err := RenderCustomPrepare(spec, rt.Params(), "/custom/flito", Launch{StateDir: "/state/flito"})
	if err != nil || customMarker != "/state/flito/.ready-marker" {
		t.Fatalf("custom marker = %q err=%v", customMarker, err)
	}

	// Container prepare skips port bindings and names container -prep.
	ctrSpec := &v1.CustomRuntimeSpec{
		Id: "ctr-prep",
		Launch: &v1.CustomLaunchSpec{
			Driver: v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER,
			Image:  "ghcr.io/example/app:latest",
			Model:  v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE,
		},
		Ports: []*v1.CustomPort{{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP, Port: 8000}},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{Command: "/nebu/bundle/setup.sh"},
		},
	}
	ctrCmd, _, err := RenderCustomPrepare(ctrSpec, nil, "/custom/ctr-prep", Launch{
		InstanceID: "i1",
		StateDir:   "/state/ctr-prep",
		Ports:      map[string]int{"api": 18080},
	})
	if err != nil {
		t.Fatalf("container prepare: %v", err)
	}
	joined := strings.Join(ctrCmd.Args, " ")
	if !strings.Contains(joined, "--name nebu-i1-prep") || strings.Contains(joined, " -p ") || !strings.Contains(joined, "/nebu/bundle/setup.sh") {
		t.Fatalf("unexpected container prepare args: %s", joined)
	}

	// Validation warnings for large per-probe timeout_ms without startup_timeout_ms and empty prepare.command.
	warnSpec := &v1.CustomRuntimeSpec{
		Id:     "warn-rt",
		Launch: &v1.CustomLaunchSpec{Command: "/bin/true", PrepareCommand: "/bin/true"},
		Ports:  []*v1.CustomPort{{Name: "api", Protocol: v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP}},
		Lifecycle: &v1.CustomLifecycle{
			Prepare: &v1.CustomPrepare{Command: ""},
			Health:  &v1.CustomProbe{Port: "api", HttpPath: "/health", TimeoutMs: 120000},
		},
	}
	wErrs, wWarns := ValidateCustomSpec(warnSpec)
	if !strings.Contains(strings.Join(wErrs, ";"), "lifecycle.prepare.command is required") {
		t.Fatalf("expected missing prepare.command error, got %v", wErrs)
	}
	joinedWarns := strings.Join(wWarns, ";")
	if !strings.Contains(joinedWarns, "startup_timeout_ms") || !strings.Contains(joinedWarns, "takes precedence") {
		t.Fatalf("expected startup_timeout_ms and precedence warnings, got %v", wWarns)
	}
}

func TestCustomSpecRuntimeMetricsHealthPath(t *testing.T) {
	cases := []struct {
		name      string
		lifecycle *v1.CustomLifecycle
		wantPort  string
		wantPath  string
		wantNil   bool
	}{
		{
			name: "health probe http_path populates metrics health_path",
			lifecycle: &v1.CustomLifecycle{
				Health: &v1.CustomProbe{Port: "api", HttpPath: "/health"},
			},
			wantPort: "api",
			wantPath: "/health",
		},
		{
			name: "leading slash normalized",
			lifecycle: &v1.CustomLifecycle{
				Health: &v1.CustomProbe{Port: "health", HttpPath: "healthz"},
			},
			wantPort: "health",
			wantPath: "/healthz",
		},
		{
			name: "falls back to ready probe http_path when health omitted",
			lifecycle: &v1.CustomLifecycle{
				Ready: &v1.CustomProbe{Port: "api", HttpPath: "/ready"},
			},
			wantPort: "api",
			wantPath: "/ready",
		},
		{
			name: "non-HTTP health probe does not fall back to ready http_path",
			lifecycle: &v1.CustomLifecycle{
				Ready:  &v1.CustomProbe{Port: "api", HttpPath: "/ready"},
				Health: &v1.CustomProbe{Port: "api", Tcp: true},
			},
			wantNil: true,
		},
		{
			name: "explicit lifecycle.metrics.health_path is preserved",
			lifecycle: &v1.CustomLifecycle{
				Health:  &v1.CustomProbe{Port: "api", HttpPath: "/health"},
				Metrics: &v1.MetricNames{MetricsPath: "/metrics", HealthPath: "/custom-health"},
			},
			wantPort: "api",
			wantPath: "/custom-health",
		},
		{
			name: "lifecycle.metrics without health_path inherits lifecycle.health.http_path",
			lifecycle: &v1.CustomLifecycle{
				Health:  &v1.CustomProbe{Port: "api", HttpPath: "/health"},
				Metrics: &v1.MetricNames{MetricsPath: "/metrics", QueuedRequests: "q"},
			},
			wantPort: "api",
			wantPath: "/health",
		},
		{
			name: "log_match only runtime leaves metrics nil",
			lifecycle: &v1.CustomLifecycle{
				Ready: &v1.CustomProbe{LogMatch: "READY"},
			},
			wantNil: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &v1.CustomRuntimeSpec{
				Id:        "test-rt",
				Launch:    &v1.CustomLaunchSpec{Command: "/bin/true"},
				Ports:     []*v1.CustomPort{{Name: "api"}, {Name: "health"}},
				Lifecycle: tc.lifecycle,
			}
			rt, err := NewCustomSpecRuntime(spec, "")
			if err != nil {
				t.Fatalf("NewCustomSpecRuntime: %v", err)
			}
			got := rt.Metrics()
			if tc.wantNil {
				if got != nil {
					t.Fatalf("Metrics() = %+v, want nil", got)
				}
				if _, _, ok := CustomHTTPHealthProbe(spec); ok {
					t.Fatal("CustomHTTPHealthProbe() ok = true, want false")
				}
				return
			}
			if got == nil || got.GetHealthPath() != tc.wantPath {
				t.Fatalf("Metrics().HealthPath = %q (metrics=%+v), want %q", got.GetHealthPath(), got, tc.wantPath)
			}
			port, _, ok := CustomHTTPHealthProbe(spec)
			if !ok || port != tc.wantPort {
				t.Fatalf("CustomHTTPHealthProbe() port=%q ok=%v, want %q true", port, ok, tc.wantPort)
			}
		})
	}
}
