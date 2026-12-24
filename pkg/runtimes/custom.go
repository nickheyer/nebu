package runtimes

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
	"google.golang.org/protobuf/proto"
)

// BuiltInCustomID is the runtime ID of the built-in zero-setup black-box runtime.
const BuiltInCustomID = "custom"

// CustomIDPattern restricts user-defined custom runtime IDs to lowercase URL-safe slugs.
var CustomIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

var customPortNamePattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)

// OpaqueRuntime is implemented by black-box custom runtimes that impose no model
// format or model kind classification.
type OpaqueRuntime interface {
	Runtime
	Opaque() bool
	CustomSpec() *v1.CustomRuntimeSpec
	EffectiveSpec(params map[string]string) *v1.CustomRuntimeSpec
	BundleDir() string
}

// IsOpaque reports whether rt is a black-box custom runtime.
func IsOpaque(rt Runtime) bool {
	o, ok := rt.(OpaqueRuntime)
	return ok && o.Opaque()
}

// EffectiveCustomSpec returns the resolved CustomRuntimeSpec for rt given launch params,
// or nil when rt is not a black-box custom runtime.
func EffectiveCustomSpec(rt Runtime, params map[string]string) *v1.CustomRuntimeSpec {
	o, ok := rt.(OpaqueRuntime)
	if !ok || !o.Opaque() {
		return nil
	}
	return o.EffectiveSpec(params)
}

// NeedsInstall reports whether rt requires a recorded Install before launching.
// Custom runtimes that declare an explicit command or container image without
// referencing {{.Install.*}} launch directly with no install record.
func NeedsInstall(rt Runtime, params map[string]string) bool {
	spec := EffectiveCustomSpec(rt, params)
	if spec == nil {
		return true
	}
	launch := spec.GetLaunch()
	if launch.GetDriver() == v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER {
		return false
	}
	cmd := strings.TrimSpace(launch.GetCommand())
	if cmd == "" {
		return true
	}
	if strings.Contains(cmd, ".Install.") {
		return true
	}
	for _, a := range launch.GetArgs() {
		if strings.Contains(a, ".Install.") {
			return true
		}
	}
	if prep := EffectiveCustomPrepare(spec); prep != nil {
		if strings.Contains(prep.GetCommand(), ".Install.") {
			return true
		}
		for _, a := range prep.GetArgs() {
			if strings.Contains(a, ".Install.") {
				return true
			}
		}
	}
	return false
}

// CustomHTTPHealthProbe returns the named port and normalized HTTP path for spec's
// health probe, falling back to its readiness probe when lifecycle.health names no
// probe target. It reports false when no HTTP health path is declared.
func CustomHTTPHealthProbe(spec *v1.CustomRuntimeSpec) (portName, path string, ok bool) {
	if spec == nil {
		return "", "", false
	}
	lc := spec.GetLifecycle()
	if lc == nil {
		return "", "", false
	}
	probe := lc.GetHealth()
	if !customProbeHasTarget(probe) {
		probe = lc.GetReady()
	}
	hp := strings.TrimSpace(probe.GetHttpPath())
	if hp == "" {
		return "", "", false
	}
	if !strings.HasPrefix(hp, "/") {
		hp = "/" + hp
	}
	return strings.TrimSpace(probe.GetPort()), hp, true
}

func customProbeHasTarget(p *v1.CustomProbe) bool {
	if p == nil {
		return false
	}
	return strings.TrimSpace(p.GetHttpPath()) != "" || p.GetTcp() || p.GetUdp() || p.GetGrpc() ||
		p.GetLogMatch() != "" || len(p.GetExec()) > 0 || p.GetFile() != "" || p.GetProcessMs() > 0
}

// EffectiveCustomPrepare returns the resolved preparation hook for spec, preferring
// lifecycle.prepare over the legacy launch.prepare_command fields, or nil when unset.
func EffectiveCustomPrepare(spec *v1.CustomRuntimeSpec) *v1.CustomPrepare {
	if spec == nil {
		return nil
	}
	if prep := spec.GetLifecycle().GetPrepare(); prep != nil && strings.TrimSpace(prep.GetCommand()) != "" {
		return proto.Clone(prep).(*v1.CustomPrepare)
	}
	if strings.TrimSpace(spec.GetLaunch().GetPrepareCommand()) != "" {
		once := true
		return &v1.CustomPrepare{
			Command:   spec.GetLaunch().GetPrepareCommand(),
			Args:      slices.Clone(spec.GetLaunch().GetPrepareArgs()),
			TimeoutMs: spec.GetLaunch().GetPrepareTimeoutMs(),
			Once:      &once,
		}
	}
	return nil
}

// CustomPrepareOnce reports whether prep caches completion and skips subsequent runs.
// Omitting once defaults to true.
func CustomPrepareOnce(prep *v1.CustomPrepare) bool {
	if prep == nil {
		return false
	}
	if prep.Once == nil {
		return true
	}
	return prep.GetOnce()
}

// RenderCustomPrepare renders the effective prepare hook for spec with full NEBU_*
// environment variables, device pinning, launch/prepare env merging, and container support.
// When once is enabled, it also returns the resolved sentinel marker path.
func RenderCustomPrepare(spec *v1.CustomRuntimeSpec, declaredParams []*v1.Param, bundleDir string, in Launch) (*Command, string, error) {
	prep := EffectiveCustomPrepare(spec)
	if prep == nil {
		return nil, "", nil
	}
	launch := spec.GetLaunch()
	driver := prep.GetDriver()
	if driver == v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_UNSPECIFIED && launch != nil {
		driver = launch.GetDriver()
	}
	mergedEnv := map[string]string{}
	if launch != nil {
		maps.Copy(mergedEnv, launch.GetEnv())
	}
	maps.Copy(mergedEnv, prep.GetEnv())
	workDirTpl := strings.TrimSpace(prep.GetWorkdir())
	if workDirTpl == "" && launch != nil {
		workDirTpl = strings.TrimSpace(launch.GetWorkdir())
	}
	prepLaunch := &v1.CustomLaunchSpec{
		Driver:  driver,
		Command: prep.GetCommand(),
		Args:    prep.GetArgs(),
		Workdir: workDirTpl,
		Env:     mergedEnv,
	}
	if launch != nil {
		prepLaunch.Image = launch.GetImage()
		prepLaunch.ContainerArgs = launch.GetContainerArgs()
		prepLaunch.Mounts = launch.GetMounts()
		prepLaunch.Gpu = launch.Gpu
	}
	prepSpec := &v1.CustomRuntimeSpec{
		Id:     spec.GetId(),
		Launch: prepLaunch,
		Params: spec.GetParams(),
	}
	inCopy := in
	inCopy.RuntimeEnv = maps.Clone(in.RuntimeEnv)
	if inCopy.RuntimeEnv == nil {
		inCopy.RuntimeEnv = map[string]string{}
	}
	inCopy.RuntimeEnv["NEBU_LIFECYCLE_PHASE"] = "prepare"
	cmd, err := launchCustomSpecMode(prepSpec, declaredParams, bundleDir, inCopy, true)
	if err != nil {
		return nil, "", err
	}
	if err := Extend(inCopy, cmd, ""); err != nil {
		return nil, "", err
	}

	var markerPath string
	if CustomPrepareOnce(prep) {
		if rawMarker := strings.TrimSpace(prep.GetMarker()); rawMarker != "" {
			inScope := inCopy
			inScope.BundleDir = cmp.Or(bundleDir, in.BundleDir)
			scope := ScopeOf(inScope, cmd)
			rendered, err := RenderTemplate(rawMarker, scope)
			if err != nil {
				return nil, "", fmt.Errorf("%w: lifecycle.prepare.marker: %v", ErrParam, err)
			}
			markerPath = strings.TrimSpace(rendered)
			if markerPath != "" && !filepath.IsAbs(markerPath) {
				if base := cmp.Or(in.StateDir, cmd.WorkDir); base != "" {
					markerPath = filepath.Join(base, markerPath)
				}
			}
		} else if in.StateDir != "" {
			markerPath = filepath.Join(in.StateDir, ".nebu-prepared", ".prepared")
		} else if pd := in.Artifacts["prepared_dir"]; pd != "" {
			markerPath = filepath.Join(pd, ".prepared")
		}
	}
	return cmd, markerPath, nil
}

// Custom is the built-in ad-hoc black-box runtime configurable directly through slot params.
type Custom struct{ BaseRuntime }

func (Custom) ID() string   { return BuiltInCustomID }
func (Custom) Name() string { return "Custom (Ad-hoc)" }
func (Custom) Description() string {
	return "Runs any binary, script, or container as a black box with no model classification"
}
func (Custom) Formats() []string        { return nil }
func (Custom) Kind() v1.ModelKind       { return v1.ModelKind_MODEL_KIND_UNSPECIFIED }
func (Custom) API() v1.ApiFlavor        { return v1.ApiFlavor_API_FLAVOR_OPAQUE }
func (Custom) Policy() *estimate.Policy { return nil }
func (Custom) Metrics() *v1.MetricNames { return nil }
func (Custom) Opaque() bool             { return true }
func (Custom) BundleDir() string        { return "" }
func (Custom) CustomSpec() *v1.CustomRuntimeSpec {
	return &v1.CustomRuntimeSpec{
		Id:          BuiltInCustomID,
		Name:        "Custom (Ad-hoc)",
		Description: "Runs any binary, script, or container as a black box with no model classification",
		Launch:      &v1.CustomLaunchSpec{Model: v1.CustomModelMode_CUSTOM_MODEL_MODE_OPTIONAL},
	}
}

func (Custom) Methods() []Method {
	return []Method{
		{ID: "adopt", Description: "Adopt any executable binary or script on the host", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"sh"}},
	}
}

func (Custom) Params() []*v1.Param {
	const (
		grpExec      = "Execution"
		grpNetwork   = "Network & Ingress"
		grpLifecycle = "Lifecycle"
		grpInterface = "Interface & Tools"
	)
	return []*v1.Param{
		{Name: "driver", Label: "Driver", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "process", Choices: []string{"process", "container"}, Group: grpExec,
			Description: "Launch as a host process or an OCI container"},
		{Name: "command", Label: "Command", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpExec, Placeholder: "Path or executable name (e.g. python3, java, ./server)",
			Description: "Executable command template; defaults to adopted install binary"},
		{Name: "image", Label: "Container image", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpExec, Placeholder: "ghcr.io/org/image:tag",
			When: []*v1.ParamWhen{{Param: "driver", Values: []string{"container"}}}, Description: "OCI container image to run"},
		{Name: "workdir", Label: "Working directory", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpExec, Placeholder: "Slot state directory",
			Description: "Working directory template for the launched process"},
		{Name: "stdin", Label: "Interactive stdin", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: grpExec,
			Description: "Keep stdin open for console commands and graceful stop"},
		{Name: "model_mode", Label: "Model mode", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "optional", Choices: []string{"optional", "required", "none"}, Group: grpExec,
			Description: "Whether a stored model is optional, required, or ignored"},

		{Name: "protocol", Label: "Port protocol", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "http", Choices: []string{"http", "h2c", "grpc", "tcp", "udp", "none"}, Group: grpNetwork,
			Description: "Primary port protocol, or none for a headless worker"},
		{Name: "http_path", Label: "HTTP mount path", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpNetwork, Placeholder: "e.g. /predict or /app/",
			Description: "Arbitrary gateway HTTP path prefix routed to this runtime"},
		{Name: "strip_prefix", Label: "Strip mount prefix", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Group: grpNetwork,
			Description: "Strip http_path before forwarding to the upstream"},
		{Name: "http_host", Label: "HTTP host", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpNetwork, Placeholder: "e.g. app.localhost",
			Description: "Virtual host served at root / on the gateway listener"},
		{Name: "listen", Label: "Dedicated listen address", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpNetwork, Placeholder: "e.g. 0.0.0.0:25565 or :8100",
			Description: "Dedicated bind address for root / HTTP or L4 TCP/UDP"},
		{Name: "model_route", Label: "Gateway model routing", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Group: grpNetwork,
			Description: "Route /v1/* and /api/* requests naming this route through"},
		{Name: "wire_flavor", Label: "Wire codec", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "opaque", Choices: []string{"opaque", "openai", "anthropic", "ollama"}, Group: grpNetwork, Advanced: true,
			Description: "Optional protocol translation codec when model_route is enabled"},
		{Name: "auth", Label: "Exposure auth", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "", Choices: []string{"", "gateway", "none"}, Group: grpNetwork, Advanced: true,
			Description: "Require gateway credentials or allow unauthenticated traffic"},

		{Name: "health_path", Label: "HTTP readiness path", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpLifecycle, Placeholder: "/health",
			Description: "HTTP readiness path; empty uses TCP or log readiness"},
		{Name: "log_match", Label: "Log readiness regex", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpLifecycle, Placeholder: "Regex matching stdout/stderr",
			Description: "Regex matched against output to mark the instance ready"},
		{Name: "stop_stdin", Label: "Graceful stop stdin", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpLifecycle, Advanced: true, Placeholder: "e.g. stop",
			Description: "Line written to stdin to request graceful shutdown"},
		{Name: "restart_policy", Label: "Restart policy", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "on_failure", Choices: []string{"on_failure", "always", "never"}, Group: grpLifecycle,
			Description: "Behavior when the process exits"},
		{Name: "concurrency", Label: "Max concurrency", Type: v1.ParamType_PARAM_TYPE_INT, Min: 0, Step: 1, Group: grpLifecycle, Placeholder: "Unlimited",
			Description: "Concurrent requests admitted by flow control (0 uncapped)"},

		{Name: "openapi_path", Label: "OpenAPI path", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpInterface, Advanced: true, Placeholder: "/openapi.json",
			Description: "OpenAPI 3.x path probed for callable tools and UI forms"},
		{Name: "mcp_path", Label: "MCP path", Type: v1.ParamType_PARAM_TYPE_STRING, Group: grpInterface, Advanced: true, Placeholder: "/mcp",
			Description: "Native MCP Streamable HTTP endpoint probed for tools"},
		{Name: "inject_gateway", Label: "Inject gateway access", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: grpInterface, Advanced: true,
			Description: "Inject NEBU_GATEWAY_URL and scoped NEBU_RUNTIME_TOKEN into the process"},
		{Name: "inject_tools", Label: "Inject slot tools", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: grpInterface, Advanced: true,
			Description: "Inject NEBU_TOOLS_MCP_URL and NEBU_TOOLS_URL for attached slot tools"},
		{Name: "inject_blobs", Label: "Inject blob exchange", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: grpInterface, Advanced: true,
			Description: "Inject NEBU_BLOBS_URL for passing binary artifacts by reference"},
	}
}

// EffectiveSpec synthesizes a CustomRuntimeSpec from ad-hoc slot/launch params.
func (Custom) EffectiveSpec(params map[string]string) *v1.CustomRuntimeSpec {
	spec := &v1.CustomRuntimeSpec{
		Id:   BuiltInCustomID,
		Name: "Custom (Ad-hoc)",
		Launch: &v1.CustomLaunchSpec{
			Driver:  parseCustomDriver(params["driver"]),
			Command: strings.TrimSpace(params["command"]),
			Workdir: strings.TrimSpace(params["workdir"]),
			Image:   strings.TrimSpace(params["image"]),
			Model:   parseCustomModelMode(params["model_mode"]),
			Stdin:   paramOn(params, "stdin"),
		},
		Lifecycle: &v1.CustomLifecycle{
			RestartPolicy: parseCustomRestartPolicy(params["restart_policy"]),
			Concurrency:   uint32(max(paramInt(params, "concurrency"), 0)),
		},
		Interface: &v1.CustomInterface{
			OpenapiPath: strings.TrimSpace(params["openapi_path"]),
			McpPath:     strings.TrimSpace(params["mcp_path"]),
		},
		Inject: &v1.CustomInject{
			Gateway: paramOn(params, "inject_gateway"),
			Tools:   paramOn(params, "inject_tools"),
			Blobs:   paramOn(params, "inject_blobs"),
		},
	}
	protoName := strings.ToLower(strings.TrimSpace(params["protocol"]))
	if protoName == "" {
		protoName = "http"
	}
	if protoName != "none" {
		portProto := parseCustomPortProtocol(protoName)
		spec.Ports = []*v1.CustomPort{{
			Name:     "main",
			Protocol: portProto,
			Bind:     v1.CustomBindMode_CUSTOM_BIND_MODE_LOOPBACK,
		}}
		modelRoute := true
		if raw, ok := params["model_route"]; ok && strings.TrimSpace(raw) != "" {
			modelRoute = paramOn(params, "model_route")
		}
		if portProto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP || portProto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
			modelRoute = false
		}
		strip := true
		if raw, ok := params["strip_prefix"]; ok && strings.TrimSpace(raw) != "" {
			strip = paramOn(params, "strip_prefix")
		}
		exp := &v1.CustomExpose{
			Port:        "main",
			HttpPath:    strings.TrimSpace(params["http_path"]),
			StripPrefix: strip,
			HttpHost:    strings.TrimSpace(params["http_host"]),
			Listen:      strings.TrimSpace(params["listen"]),
			ModelRoute:  modelRoute,
			WireFlavor:  parseWireFlavor(params["wire_flavor"]),
			Auth:        parseCustomAuth(params["auth"]),
		}
		if exp.HttpPath != "" || exp.HttpHost != "" || exp.Listen != "" || exp.ModelRoute {
			spec.Expose = []*v1.CustomExpose{exp}
		}
	}
	probe := &v1.CustomProbe{}
	if len(spec.Ports) > 0 {
		probe.Port = "main"
	}
	if lm := strings.TrimSpace(params["log_match"]); lm != "" {
		probe.LogMatch = lm
	} else if hp := strings.TrimSpace(params["health_path"]); hp != "" {
		probe.HttpPath = hp
	} else if len(spec.Ports) > 0 {
		if spec.Ports[0].GetProtocol() == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
			probe.Udp = true
		} else {
			probe.Tcp = true
		}
	} else {
		probe.ProcessMs = 250
	}
	spec.Lifecycle.Ready = probe
	if ss := params["stop_stdin"]; ss != "" {
		if !strings.HasSuffix(ss, "\n") {
			ss += "\n"
		}
		spec.Lifecycle.Stop = &v1.CustomStop{Stdin: ss, GraceMs: 15000}
		spec.Launch.Stdin = true
	}
	return spec
}

func (c Custom) Launch(in Launch) (*Command, error) {
	spec := c.EffectiveSpec(paramsToStrings(in.Params))
	return launchCustomSpec(spec, c.Params(), "", in)
}

func (c Custom) Health() Health {
	return Health{Path: "/health", Interval: time.Second, SlowAfter: 2 * time.Minute}
}

func (c Custom) LaunchSeat(in Launch) (*Command, error) { return seatLaunch(c, in, false) }

func (c Custom) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	return customInventory(c.EffectiveSpec(params), "", in, params)
}

func (Custom) PortRule() triage.Rule { return customPortRule() }

func (Custom) NamesPort() bool { return true }

// CustomSpecRuntime adapts a declarative CustomRuntimeSpec into a first-class Runtime.
type CustomSpecRuntime struct {
	BaseRuntime
	spec      *v1.CustomRuntimeSpec
	bundleDir string
}

// NewCustomSpecRuntime constructs a Runtime from a validated CustomRuntimeSpec and its bundle directory.
func NewCustomSpecRuntime(spec *v1.CustomRuntimeSpec, bundleDir string) (*CustomSpecRuntime, error) {
	if spec == nil {
		return nil, fmt.Errorf("%w: custom runtime spec is required", ErrParam)
	}
	errs, _ := ValidateCustomSpec(spec)
	if len(errs) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrParam, strings.Join(errs, "; "))
	}
	return &CustomSpecRuntime{
		spec:      proto.Clone(spec).(*v1.CustomRuntimeSpec),
		bundleDir: bundleDir,
	}, nil
}

func (r *CustomSpecRuntime) ID() string   { return r.spec.GetId() }
func (r *CustomSpecRuntime) Name() string { return cmp.Or(r.spec.GetName(), r.spec.GetId()) }
func (r *CustomSpecRuntime) Description() string {
	return cmp.Or(r.spec.GetDescription(), "Custom black-box runtime")
}
func (r *CustomSpecRuntime) Formats() []string        { return nil }
func (r *CustomSpecRuntime) Kind() v1.ModelKind       { return v1.ModelKind_MODEL_KIND_UNSPECIFIED }
func (r *CustomSpecRuntime) Policy() *estimate.Policy { return nil }
func (r *CustomSpecRuntime) Opaque() bool             { return true }
func (r *CustomSpecRuntime) BundleDir() string        { return r.bundleDir }
func (r *CustomSpecRuntime) CustomSpec() *v1.CustomRuntimeSpec {
	return proto.Clone(r.spec).(*v1.CustomRuntimeSpec)
}
func (r *CustomSpecRuntime) EffectiveSpec(_ map[string]string) *v1.CustomRuntimeSpec {
	return r.CustomSpec()
}

func (r *CustomSpecRuntime) API() v1.ApiFlavor {
	for _, ex := range r.spec.GetExpose() {
		if ex.GetModelRoute() && ex.GetWireFlavor() != v1.ApiFlavor_API_FLAVOR_UNSPECIFIED {
			return ex.GetWireFlavor()
		}
	}
	return v1.ApiFlavor_API_FLAVOR_OPAQUE
}

func (r *CustomSpecRuntime) Requirements() []string { return slices.Clone(r.spec.GetRequirements()) }

func (r *CustomSpecRuntime) Methods() []Method {
	bins := r.spec.GetLaunch().GetInstallBinaries()
	if len(bins) == 0 {
		return nil
	}
	return []Method{{
		ID:          "adopt",
		Description: "Use an installed binary on this host",
		Kind:        v1.InstallKind_INSTALL_KIND_ADOPTED,
		Binaries:    slices.Clone(bins),
	}}
}

func (r *CustomSpecRuntime) Params() []*v1.Param {
	out := make([]*v1.Param, len(r.spec.GetParams()))
	for i, p := range r.spec.GetParams() {
		out[i] = proto.Clone(p).(*v1.Param)
	}
	return out
}

func (r *CustomSpecRuntime) Prepares(_ string) bool {
	return EffectiveCustomPrepare(r.spec) != nil
}

func (r *CustomSpecRuntime) Prepare(in Launch) (*Command, error) {
	cmd, _, err := RenderCustomPrepare(r.spec, r.Params(), r.bundleDir, in)
	return cmd, err
}

func (r *CustomSpecRuntime) PrepareTimeout() time.Duration {
	if ms := EffectiveCustomPrepare(r.spec).GetTimeoutMs(); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return time.Hour
}

func (r *CustomSpecRuntime) Health() Health {
	probe := r.spec.GetLifecycle().GetHealth()
	if probe == nil {
		probe = r.spec.GetLifecycle().GetReady()
	}
	interval := time.Duration(probe.GetIntervalMs()) * time.Millisecond
	if interval <= 0 {
		interval = time.Second
	}
	slow := time.Duration(probe.GetSlowAfterMs()) * time.Millisecond
	if slow <= 0 {
		slow = 2 * time.Minute
	}
	return Health{
		Path:      cmp.Or(probe.GetHttpPath(), "/health"),
		Interval:  interval,
		SlowAfter: slow,
	}
}

func (r *CustomSpecRuntime) StopGrace() time.Duration {
	if ms := r.spec.GetLifecycle().GetStop().GetGraceMs(); ms > 0 {
		return time.Duration(ms) * time.Millisecond
	}
	return DefaultStopGrace
}

func (r *CustomSpecRuntime) Metrics() *v1.MetricNames {
	var out *v1.MetricNames
	if m := r.spec.GetLifecycle().GetMetrics(); m != nil {
		out = proto.Clone(m).(*v1.MetricNames)
	}
	if out.GetHealthPath() == "" {
		if _, hp, ok := CustomHTTPHealthProbe(r.spec); ok {
			if out == nil {
				out = &v1.MetricNames{}
			}
			out.HealthPath = hp
		}
	}
	return out
}

func (r *CustomSpecRuntime) AppProtocol(_ map[string]string) v1.AppProtocol {
	for _, p := range r.spec.GetPorts() {
		switch p.GetProtocol() {
		case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C:
			return v1.AppProtocol_APP_PROTOCOL_H2C
		case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC:
			return v1.AppProtocol_APP_PROTOCOL_GRPC
		case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP, v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UNSPECIFIED:
			return v1.AppProtocol_APP_PROTOCOL_HTTP
		}
	}
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (r *CustomSpecRuntime) Capacity(_ map[string]string) uint32 {
	return r.spec.GetLifecycle().GetConcurrency()
}

func (r *CustomSpecRuntime) PortSpan(_ Launch) int {
	n := 0
	for _, p := range r.spec.GetPorts() {
		if p.GetBind() != v1.CustomBindMode_CUSTOM_BIND_MODE_FIXED && p.GetBind() != v1.CustomBindMode_CUSTOM_BIND_MODE_EPHEMERAL {
			n++
		}
	}
	return n
}

func (r *CustomSpecRuntime) NamesPort() bool {
	if len(r.spec.GetPorts()) == 0 {
		return true
	}
	return r.spec.GetPorts()[0].GetBind() != v1.CustomBindMode_CUSTOM_BIND_MODE_EPHEMERAL
}

func (r *CustomSpecRuntime) Launch(in Launch) (*Command, error) {
	return launchCustomSpec(r.spec, r.Params(), r.bundleDir, in)
}

func (r *CustomSpecRuntime) LaunchSeat(in Launch) (*Command, error) {
	return seatLaunch(r, in, false)
}

func (r *CustomSpecRuntime) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	return customInventory(r.spec, r.bundleDir, in, params)
}

func (r *CustomSpecRuntime) PortRule() triage.Rule { return customPortRule() }

// ValidateCustomSpec validates a CustomRuntimeSpec and returns hard errors and non-fatal warnings.
func ValidateCustomSpec(spec *v1.CustomRuntimeSpec) (errs []string, warnings []string) {
	if spec == nil {
		return []string{"spec is required"}, nil
	}
	id := strings.TrimSpace(spec.GetId())
	if id == "" {
		errs = append(errs, "id is required")
	} else if !CustomIDPattern.MatchString(id) {
		errs = append(errs, fmt.Sprintf("id %q must match %s", id, CustomIDPattern.String()))
	}
	launch := spec.GetLaunch()
	if launch == nil {
		errs = append(errs, "launch section is required")
	} else {
		switch launch.GetDriver() {
		case v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER:
			if strings.TrimSpace(launch.GetImage()) == "" {
				errs = append(errs, "launch.image is required when driver is container")
			}
		default:
			if strings.TrimSpace(launch.GetCommand()) == "" && len(launch.GetInstallBinaries()) == 0 {
				errs = append(errs, "launch.command is required")
			}
		}
		if launch.GetCommand() != "" {
			if _, err := argTemplate(launch.GetCommand()); err != nil {
				errs = append(errs, fmt.Sprintf("launch.command: %v", err))
			}
		}
		for i, a := range launch.GetArgs() {
			if _, err := argTemplate(a); err != nil {
				errs = append(errs, fmt.Sprintf("launch.args[%d]: %v", i, err))
			}
		}
		if launch.GetWorkdir() != "" {
			if _, err := argTemplate(launch.GetWorkdir()); err != nil {
				errs = append(errs, fmt.Sprintf("launch.workdir: %v", err))
			}
		}
		for k, v := range launch.GetEnv() {
			if err := checkEnv(k, v); err != nil {
				errs = append(errs, fmt.Sprintf("launch.env.%s: %v", k, err))
			}
		}
		if launch.GetPrepareCommand() != "" {
			if _, err := argTemplate(launch.GetPrepareCommand()); err != nil {
				errs = append(errs, fmt.Sprintf("launch.prepare_command: %v", err))
			}
		}
		for i, a := range launch.GetPrepareArgs() {
			if _, err := argTemplate(a); err != nil {
				errs = append(errs, fmt.Sprintf("launch.prepare_args[%d]: %v", i, err))
			}
		}
	}

	portByName := map[string]*v1.CustomPort{}
	for i, p := range spec.GetPorts() {
		name := strings.TrimSpace(p.GetName())
		if name == "" {
			errs = append(errs, fmt.Sprintf("ports[%d]: name is required", i))
			continue
		}
		if !customPortNamePattern.MatchString(name) {
			errs = append(errs, fmt.Sprintf("ports[%d]: invalid port name %q", i, name))
		}
		if _, dup := portByName[name]; dup {
			errs = append(errs, fmt.Sprintf("ports: duplicate port name %q", name))
		}
		portByName[name] = p
		if p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_FIXED && p.GetPort() == 0 {
			errs = append(errs, fmt.Sprintf("ports.%s: fixed bind requires a non-zero port number", name))
		}
	}

	seenListen := map[string]bool{}
	for i, ex := range spec.GetExpose() {
		pname := strings.TrimSpace(ex.GetPort())
		if pname == "" && len(spec.GetPorts()) > 0 {
			pname = spec.GetPorts()[0].GetName()
		}
		if pname == "" {
			errs = append(errs, fmt.Sprintf("expose[%d]: references no port and runtime declares none", i))
		} else if _, ok := portByName[pname]; !ok {
			errs = append(errs, fmt.Sprintf("expose[%d]: unknown port %q", i, pname))
		}
		if ex.GetHttpPath() == "" && ex.GetHttpHost() == "" && ex.GetListen() == "" && !ex.GetModelRoute() {
			errs = append(errs, fmt.Sprintf("expose[%d]: set at least one of http_path, http_host, listen, or model_route", i))
		}
		if p := strings.TrimSpace(ex.GetHttpPath()); p != "" && !strings.HasPrefix(p, "/") {
			errs = append(errs, fmt.Sprintf("expose[%d]: http_path %q must start with /", i, p))
		}
		if addr := strings.TrimSpace(ex.GetListen()); addr != "" {
			if _, _, err := net.SplitHostPort(addr); err != nil {
				errs = append(errs, fmt.Sprintf("expose[%d]: listen %q must be host:port (%v)", i, addr, err))
			}
			if seenListen[addr] {
				errs = append(errs, fmt.Sprintf("expose[%d]: duplicate listen address %q", i, addr))
			}
			seenListen[addr] = true
			if ex.GetAuth() == v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE {
				host, _, _ := net.SplitHostPort(addr)
				if host == "" || host == "0.0.0.0" || host == "::" {
					warnings = append(warnings, fmt.Sprintf("expose[%d]: listen %s has auth=none on a non-loopback address", i, addr))
				}
			}
		}
	}

	checkProbe := func(label string, pr *v1.CustomProbe, lifecycleStartupMs uint32) {
		if pr == nil {
			return
		}
		if lm := pr.GetLogMatch(); lm != "" {
			if _, err := regexp.Compile(lm); err != nil {
				errs = append(errs, fmt.Sprintf("%s.log_match: %v", label, err))
			}
		}
		if pn := strings.TrimSpace(pr.GetPort()); pn != "" && portByName[pn] == nil {
			errs = append(errs, fmt.Sprintf("%s.port: unknown port %q", label, pn))
		}
		if pr.GetFile() != "" {
			if _, err := argTemplate(pr.GetFile()); err != nil {
				errs = append(errs, fmt.Sprintf("%s.file: %v", label, err))
			}
		}
		for i, part := range pr.GetExec() {
			if _, err := argTemplate(part); err != nil {
				errs = append(errs, fmt.Sprintf("%s.exec[%d]: %v", label, i, err))
			}
		}
		if pr.GetTimeoutMs() > 0 && pr.GetStartupTimeoutMs() == 0 && lifecycleStartupMs == 0 {
			hasIO := pr.GetHttpPath() != "" || pr.GetTcp() || pr.GetGrpc() || len(pr.GetExec()) > 0
			if !hasIO && (pr.GetLogMatch() != "" || pr.GetFile() != "" || pr.GetProcessMs() > 0) {
				warnings = append(warnings, fmt.Sprintf("%s.timeout_ms acts as startup_timeout_ms for non-network probes; prefer startup_timeout_ms", label))
			} else if pr.GetTimeoutMs() > 30000 {
				warnings = append(warnings, fmt.Sprintf("%s.timeout_ms (%dms) is a per-probe check timeout; set startup_timeout_ms (or lifecycle.prepare.timeout_ms for first-launch setup) to bound overall startup time", label, pr.GetTimeoutMs()))
			}
		}
	}
	if lc := spec.GetLifecycle(); lc != nil {
		if prep := lc.GetPrepare(); prep != nil {
			if strings.TrimSpace(prep.GetCommand()) == "" {
				errs = append(errs, "lifecycle.prepare.command is required")
			} else if _, err := argTemplate(prep.GetCommand()); err != nil {
				errs = append(errs, fmt.Sprintf("lifecycle.prepare.command: %v", err))
			}
			for i, a := range prep.GetArgs() {
				if _, err := argTemplate(a); err != nil {
					errs = append(errs, fmt.Sprintf("lifecycle.prepare.args[%d]: %v", i, err))
				}
			}
			if prep.GetWorkdir() != "" {
				if _, err := argTemplate(prep.GetWorkdir()); err != nil {
					errs = append(errs, fmt.Sprintf("lifecycle.prepare.workdir: %v", err))
				}
			}
			if prep.GetMarker() != "" {
				if _, err := argTemplate(prep.GetMarker()); err != nil {
					errs = append(errs, fmt.Sprintf("lifecycle.prepare.marker: %v", err))
				}
			}
			for k, v := range prep.GetEnv() {
				if err := checkEnv(k, v); err != nil {
					errs = append(errs, fmt.Sprintf("lifecycle.prepare.env.%s: %v", k, err))
				}
			}
			if prep.GetDriver() == v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER && strings.TrimSpace(launch.GetImage()) == "" {
				errs = append(errs, "lifecycle.prepare.driver=container requires launch.image")
			}
			if strings.TrimSpace(launch.GetPrepareCommand()) != "" {
				warnings = append(warnings, "both lifecycle.prepare and launch.prepare_command are set; lifecycle.prepare takes precedence")
			}
		}
		checkProbe("lifecycle.ready", lc.GetReady(), lc.GetStartupTimeoutMs())
		checkProbe("lifecycle.health", lc.GetHealth(), lc.GetStartupTimeoutMs())
		if stop := lc.GetStop(); stop != nil && stop.GetStdin() != "" && !launch.GetStdin() {
			warnings = append(warnings, "lifecycle.stop.stdin is set while launch.stdin is false; stdin will be enabled automatically")
		}
	}

	if iface := spec.GetInterface(); iface != nil {
		seenOp := map[string]bool{}
		for i, op := range iface.GetOperations() {
			name := strings.TrimSpace(op.GetName())
			if name == "" {
				errs = append(errs, fmt.Sprintf("interface.operations[%d]: name is required", i))
				continue
			}
			if seenOp[name] {
				errs = append(errs, fmt.Sprintf("interface.operations: duplicate name %q", name))
			}
			seenOp[name] = true
			if s := strings.TrimSpace(op.GetInputSchema()); s != "" {
				var js any
				if err := json.Unmarshal([]byte(s), &js); err != nil {
					errs = append(errs, fmt.Sprintf("interface.operations.%s.input_schema: invalid JSON: %v", name, err))
				}
			}
			hasHTTP := strings.TrimSpace(op.GetPath()) != ""
			hasStdin := strings.TrimSpace(op.GetStdinTemplate()) != ""
			hasExec := len(op.GetExec()) > 0
			if !hasHTTP && !hasStdin && !hasExec {
				errs = append(errs, fmt.Sprintf("interface.operations.%s: must specify path (HTTP), stdin_template, or exec", name))
			}
			if op.GetUntilRegex() != "" {
				if _, err := regexp.Compile(op.GetUntilRegex()); err != nil {
					errs = append(errs, fmt.Sprintf("interface.operations.%s.until_regex: %v", name, err))
				}
			}
		}
	}

	seenParam := map[string]bool{}
	for _, p := range spec.GetParams() {
		if p.GetName() == "" {
			errs = append(errs, "params: parameter without name")
			continue
		}
		if seenParam[p.GetName()] {
			errs = append(errs, fmt.Sprintf("params: duplicate param %q", p.GetName()))
		}
		seenParam[p.GetName()] = true
		if _, err := convert(p, p.GetDefault()); err != nil {
			errs = append(errs, err.Error())
		}
		if err := checkRule(p); err != nil {
			errs = append(errs, err.Error())
		}
		if err := checkForm(p); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if err := checkRefs(spec.GetParams()); err != nil {
		errs = append(errs, err.Error())
	}
	return errs, warnings
}

func launchCustomSpec(spec *v1.CustomRuntimeSpec, declaredParams []*v1.Param, bundleDir string, in Launch) (*Command, error) {
	return launchCustomSpecMode(spec, declaredParams, bundleDir, in, false)
}

func launchCustomSpecMode(spec *v1.CustomRuntimeSpec, declaredParams []*v1.Param, bundleDir string, in Launch, prepareMode bool) (*Command, error) {
	if spec == nil || spec.GetLaunch() == nil {
		return nil, fmt.Errorf("%w: custom runtime launch spec is missing", ErrParam)
	}
	launch := spec.GetLaunch()
	if bundleDir == "" {
		bundleDir = in.BundleDir
	}

	// Merge declared defaults under explicit overrides so templates like {{.Params.heap}} always resolve.
	paramStrings := map[string]string{}
	for _, p := range declaredParams {
		if def := strings.TrimSpace(p.GetDefault()); def != "" {
			paramStrings[p.GetName()] = def
		}
	}
	flagArgs, flagEnv, emitted := Flags(declaredParams, in.Params)
	maps.Copy(paramStrings, emitted)
	for k, v := range in.Params {
		if _, isEnv := envParam(k); isEnv {
			continue
		}
		if _, exists := paramStrings[k]; !exists && v != nil {
			paramStrings[k] = fmt.Sprint(v)
		}
	}

	// Build named port map.
	ports := make(map[string]int, len(spec.GetPorts()))
	primaryPort := in.Port
	nextPort := in.Port
	for i, p := range spec.GetPorts() {
		var assigned int
		if in.Ports != nil && in.Ports[p.GetName()] > 0 {
			assigned = in.Ports[p.GetName()]
		} else if p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_FIXED && p.GetPort() > 0 {
			assigned = int(p.GetPort())
		} else if p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_EPHEMERAL {
			assigned = 0
		} else if nextPort > 0 {
			assigned = nextPort
			nextPort++
		}
		ports[p.GetName()] = assigned
		if i == 0 && assigned > 0 {
			primaryPort = assigned
		}
	}

	devices, err := launchDevices(in)
	if err != nil {
		return nil, err
	}

	workDir := in.StateDir
	if workDir == "" {
		workDir = cmp.Or(bundleDir, in.Install.Dir)
	}
	tmpCmd := &Command{Params: paramStrings, Devices: devices, Port: primaryPort, WorkDir: workDir, Ports: ports}
	inCopy := in
	inCopy.BundleDir = bundleDir
	scope := ScopeOf(inCopy, tmpCmd)

	renderText := func(label, tpl string) (string, error) {
		t, err := argTemplate(tpl)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrParam, label, err)
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, scope); err != nil {
			return "", fmt.Errorf("%w: %s: %v", ErrParam, label, err)
		}
		return buf.String(), nil
	}

	if wd := strings.TrimSpace(launch.GetWorkdir()); wd != "" {
		resolvedWD, err := renderText("launch.workdir", wd)
		if err != nil {
			return nil, err
		}
		workDir = resolvedWD
		scope.WorkDir = workDir
	}

	env := map[string]string{}
	if in.Placement == v1.Placement_PLACEMENT_HOST {
		hideDevices(env)
		env["HIP_VISIBLE_DEVICES"] = ""
	} else if len(devices) > 0 {
		pinEnv(env, devices)
		setEnv(env, "HIP_VISIBLE_DEVICES", visible(devices, "amd", true))
	}

	// Inject standardized NEBU_* runtime contract environment variables.
	if in.Host != "" {
		env["NEBU_HOST"] = in.Host
	}
	if primaryPort > 0 {
		env["NEBU_PORT"] = strconv.Itoa(primaryPort)
	}
	if in.Name != "" {
		env["NEBU_ROUTE_NAME"] = in.Name
		env["NEBU_INSTANCE_NAME"] = in.Name
	}
	if in.InstanceID != "" {
		env["NEBU_INSTANCE_ID"] = in.InstanceID
	}
	if in.SlotID != "" {
		env["NEBU_SLOT_ID"] = in.SlotID
	}
	if bundleDir != "" {
		env["NEBU_BUNDLE_DIR"] = bundleDir
	}
	if in.StateDir != "" {
		env["NEBU_STATE_DIR"] = in.StateDir
	}
	if in.CacheDir != "" {
		env["NEBU_CACHE_DIR"] = in.CacheDir
	}
	if in.TmpDir != "" {
		env["NEBU_TMP_DIR"] = in.TmpDir
	}
	if scope.Model != "" {
		env["NEBU_MODEL_FILE"] = scope.Model
	}
	if wd := in.Artifacts["weights_dir"]; wd != "" {
		env["NEBU_MODEL_DIR"] = wd
	}
	if len(in.Artifacts) > 0 {
		if raw, err := json.Marshal(in.Artifacts); err == nil {
			env["NEBU_ARTIFACTS_JSON"] = string(raw)
		}
	}
	if len(scope.Devices) > 0 {
		env["NEBU_DEVICES"] = strings.Join(scope.Devices, ",")
	}
	for _, pname := range sortedKeys(ports) {
		if pnum := ports[pname]; pnum > 0 {
			env["NEBU_PORT_"+sanitizeEnvKey(pname)] = strconv.Itoa(pnum)
		}
	}
	for k, v := range in.RuntimeEnv {
		env[k] = v
	}
	for k, v := range flagEnv {
		env[k] = v
	}
	for _, k := range sortedKeys(launch.GetEnv()) {
		rendered, err := renderText("launch.env."+k, launch.GetEnv()[k])
		if err != nil {
			return nil, err
		}
		env[k] = rendered
	}

	renderedArgs := make([]string, 0, len(launch.GetArgs())+len(flagArgs))
	for i, a := range launch.GetArgs() {
		v, err := renderText(fmt.Sprintf("launch.args[%d]", i), a)
		if err != nil {
			return nil, err
		}
		renderedArgs = append(renderedArgs, v)
	}
	if !prepareMode {
		renderedArgs = append(renderedArgs, flagArgs...)
	}

	stdinOn := false
	if !prepareMode {
		stdinOn = launch.GetStdin() || spec.GetLifecycle().GetStop().GetStdin() != ""
		for _, op := range spec.GetInterface().GetOperations() {
			if op.GetStdinTemplate() != "" {
				stdinOn = true
				break
			}
		}
	}

	if launch.GetDriver() == v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER {
		return buildContainerCommand(spec, launch, scope, env, renderedArgs, ports, devices, primaryPort, workDir, stdinOn, prepareMode, in)
	}

	cmdText := strings.TrimSpace(launch.GetCommand())
	if cmdText == "" {
		cmdText = in.Install.Path
	} else {
		var err error
		cmdText, err = renderText("launch.command", cmdText)
		if err != nil {
			return nil, err
		}
	}
	if cmdText == "" {
		return nil, fmt.Errorf("%w: no command configured for custom runtime %s", ErrParam, spec.GetId())
	}
	// Resolve relative paths inside bundleDir when present.
	if !filepath.IsAbs(cmdText) && strings.ContainsRune(cmdText, filepath.Separator) && bundleDir != "" {
		cmdText = filepath.Join(bundleDir, cmdText)
	}

	return &Command{
		Command: cmdText,
		Args:    renderedArgs,
		Env:     env,
		Params:  paramStrings,
		Devices: devices,
		Port:    primaryPort,
		WorkDir: workDir,
		Stdin:   stdinOn,
		Ports:   ports,
	}, nil
}

func buildContainerCommand(spec *v1.CustomRuntimeSpec, launch *v1.CustomLaunchSpec, scope ArgScope, env map[string]string, args []string, ports map[string]int, devices []*v1.Device, primaryPort int, workDir string, stdinOn, prepareMode bool, in Launch) (*Command, error) {
	cli := findContainerCLI()
	if cli == "" {
		return nil, fmt.Errorf("%w: container driver requires podman, docker, or nerdctl on PATH", ErrParam)
	}
	image := strings.TrimSpace(launch.GetImage())
	if image == "" {
		return nil, fmt.Errorf("%w: launch.image is required for container driver", ErrParam)
	}
	runArgs := []string{"run", "--rm", "--init"}
	if stdinOn {
		runArgs = append(runArgs, "-i")
	}
	if in.InstanceID != "" {
		name := "nebu-" + in.InstanceID
		if prepareMode {
			name += "-prep"
		}
		runArgs = append(runArgs, "--name", name)
	}
	wantGPU := true
	if launch.Gpu != nil {
		wantGPU = launch.GetGpu()
	}
	if wantGPU && in.Placement != v1.Placement_PLACEMENT_HOST {
		if nv := visible(devices, "nvidia", false); nv != "" {
			runArgs = append(runArgs, "--gpus", "device="+nv)
		} else if len(devices) == 0 && hasVendor(in.Profile, "nvidia") {
			runArgs = append(runArgs, "--gpus", "all")
		}
		if amd := visible(devices, "amd", true); amd != "" || (len(devices) == 0 && hasVendor(in.Profile, "amd")) {
			runArgs = append(runArgs, "--device", "/dev/kfd", "--device", "/dev/dri")
		}
	}
	// Bind ports onto loopback so nebu's gateway/proxy controls exposure.
	if !prepareMode {
		for _, p := range spec.GetPorts() {
			hostPort := ports[p.GetName()]
			if hostPort <= 0 {
				continue
			}
			containerPort := int(p.GetPort())
			if containerPort <= 0 {
				containerPort = hostPort
			}
			protoSuffix := ""
			if p.GetProtocol() == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
				protoSuffix = "/udp"
			}
			bindIP := cmp.Or(in.Host, "127.0.0.1")
			if p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_HOST {
				bindIP = "0.0.0.0"
			}
			runArgs = append(runArgs, "-p", fmt.Sprintf("%s:%d:%d%s", bindIP, hostPort, containerPort, protoSuffix))
		}
	}
	// Standard read-only & writable mounts.
	if wd := in.Artifacts["weights_dir"]; wd != "" {
		runArgs = append(runArgs, "-v", wd+":/nebu/model:ro")
		env["NEBU_MODEL_DIR"] = "/nebu/model"
	}
	if scope.BundleDir != "" {
		runArgs = append(runArgs, "-v", scope.BundleDir+":/nebu/bundle:ro")
		env["NEBU_BUNDLE_DIR"] = "/nebu/bundle"
	}
	if scope.StateDir != "" {
		runArgs = append(runArgs, "-v", scope.StateDir+":/nebu/state")
		env["NEBU_STATE_DIR"] = "/nebu/state"
	}
	if scope.CacheDir != "" {
		runArgs = append(runArgs, "-v", scope.CacheDir+":/nebu/cache")
		env["NEBU_CACHE_DIR"] = "/nebu/cache"
	}
	if scope.TmpDir != "" {
		runArgs = append(runArgs, "-v", scope.TmpDir+":/nebu/tmp")
		env["NEBU_TMP_DIR"] = "/nebu/tmp"
	}
	for _, m := range launch.GetMounts() {
		if m = strings.TrimSpace(m); m != "" {
			runArgs = append(runArgs, "-v", m)
		}
	}
	for _, k := range sortedKeys(env) {
		runArgs = append(runArgs, "-e", k+"="+env[k])
	}
	runArgs = append(runArgs, launch.GetContainerArgs()...)
	runArgs = append(runArgs, image)
	if cmd := strings.TrimSpace(launch.GetCommand()); cmd != "" {
		runArgs = append(runArgs, cmd)
	}
	runArgs = append(runArgs, args...)
	return &Command{
		Command: cli,
		Args:    runArgs,
		Env:     map[string]string{},
		Params:  scope.Params,
		Devices: devices,
		Port:    primaryPort,
		WorkDir: workDir,
		Stdin:   stdinOn,
		Ports:   ports,
	}, nil
}

func findContainerCLI() string {
	if env := strings.TrimSpace(os.Getenv("NEBU_CONTAINER_CLI")); env != "" {
		if p, err := exec.LookPath(env); err == nil {
			return p
		}
	}
	for _, name := range []string{"podman", "docker", "nerdctl"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

func hasVendor(profile *v1.HostProfile, vendor string) bool {
	if profile == nil {
		return false
	}
	for _, d := range profile.GetDevices() {
		if strings.EqualFold(d.GetVendor(), vendor) {
			return true
		}
	}
	return false
}

func customInventory(spec *v1.CustomRuntimeSpec, bundleDir string, in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	acc := acceleratorCPU
	if in.Profile != nil || len(in.Devices) > 0 {
		if got, err := acceleratorOf(in); err == nil && got != "" {
			acc = got
		}
	}
	ci := &v1.CustomInventory{
		Stdin:     spec.GetLaunch().GetStdin() || spec.GetLifecycle().GetStop().GetStdin() != "",
		BundleDir: cmp.Or(bundleDir, in.BundleDir),
		StateDir:  in.StateDir,
	}
	for _, p := range spec.GetPorts() {
		pnum := in.Ports[p.GetName()]
		if pnum == 0 && p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_FIXED {
			pnum = int(p.GetPort())
		}
		if pnum == 0 && len(spec.GetPorts()) == 1 {
			pnum = in.Port
		}
		host := cmp.Or(in.Host, "127.0.0.1")
		ci.Ports = append(ci.Ports, &v1.CustomPortBinding{
			Name:     p.GetName(),
			Protocol: customPortProtocolString(p.GetProtocol()),
			Address:  host,
			Port:     uint32(max(pnum, 0)),
		})
	}
	for _, ex := range spec.GetExpose() {
		pname := ex.GetPort()
		if pname == "" && len(spec.GetPorts()) > 0 {
			pname = spec.GetPorts()[0].GetName()
		}
		auth := customAuthString(ex.GetAuth(), portProtocolOf(spec, pname))
		if ex.GetModelRoute() {
			ci.ModelRoute = true
			if ex.GetWireFlavor() != v1.ApiFlavor_API_FLAVOR_UNSPECIFIED {
				ci.WireFlavor = ex.GetWireFlavor()
			}
			ci.Exposures = append(ci.Exposures, &v1.CustomExposureStatus{
				Port: pname, Kind: "model_route", Target: in.Name, Auth: auth,
			})
		}
		if ex.GetHttpPath() != "" {
			ci.Exposures = append(ci.Exposures, &v1.CustomExposureStatus{
				Port: pname, Kind: "http_path", Target: ex.GetHttpPath(), Auth: auth, StripPrefix: ex.GetStripPrefix(),
			})
		}
		if ex.GetHttpHost() != "" {
			ci.Exposures = append(ci.Exposures, &v1.CustomExposureStatus{
				Port: pname, Kind: "http_host", Target: ex.GetHttpHost(), Auth: auth,
			})
		}
		if ex.GetListen() != "" {
			ci.Exposures = append(ci.Exposures, &v1.CustomExposureStatus{
				Port: pname, Kind: "listen", Target: ex.GetListen(), Auth: auth,
			})
		}
	}
	for _, op := range spec.GetInterface().GetOperations() {
		transport := "http"
		switch {
		case op.GetStdinTemplate() != "":
			transport = "stdin"
			ci.Stdin = true
		case len(op.GetExec()) > 0:
			transport = "exec"
		}
		ci.Operations = append(ci.Operations, &v1.CustomOperationInfo{
			Name:            op.GetName(),
			Description:     op.GetDescription(),
			InputSchema:     op.GetInputSchema(),
			ReadOnly:        op.GetReadOnly(),
			Transport:       transport,
			Method:          cmp.Or(strings.ToUpper(op.GetMethod()), "POST"),
			Path:            op.GetPath(),
			OutputMediaType: op.GetOutputMediaType(),
		})
	}
	return &v1.RuntimeInventory{
		Accelerator: acc,
		Custom:      ci,
	}, nil
}

func customPortRule() triage.Rule {
	return triage.Rule{
		ID:      portRuleID,
		Summary: "the custom runtime found a port it binds taken by another process",
		Hint:    "reserve another port or update the fixed/listen port and launch again",
		Match: func(line string) (map[string]string, bool) {
			low := strings.ToLower(line)
			if strings.Contains(low, "address already in use") || strings.Contains(low, "failed to bind to port") {
				return nil, true
			}
			return nil, false
		},
	}
}

func portProtocolOf(spec *v1.CustomRuntimeSpec, name string) v1.CustomPortProtocol {
	for _, p := range spec.GetPorts() {
		if p.GetName() == name {
			return p.GetProtocol()
		}
	}
	return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP
}

func customPortProtocolString(p v1.CustomPortProtocol) string {
	switch p {
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C:
		return "h2c"
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC:
		return "grpc"
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP:
		return "tcp"
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP:
		return "udp"
	default:
		return "http"
	}
}

func customAuthString(auth v1.CustomAuthMode, proto v1.CustomPortProtocol) string {
	switch auth {
	case v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE:
		return "none"
	case v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY:
		return "gateway"
	default:
		if proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP || proto == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
			return "none"
		}
		return "gateway"
	}
}

func sanitizeEnvKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func paramsToStrings(p estimate.Params) map[string]string {
	out := make(map[string]string, len(p))
	for k, v := range p {
		if v == nil {
			continue
		}
		out[k] = fmt.Sprint(v)
	}
	return out
}

func parseCustomDriver(s string) v1.CustomLaunchDriver {
	if strings.EqualFold(strings.TrimSpace(s), "container") {
		return v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER
	}
	return v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_PROCESS
}

func parseCustomModelMode(s string) v1.CustomModelMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "required":
		return v1.CustomModelMode_CUSTOM_MODEL_MODE_REQUIRED
	case "none":
		return v1.CustomModelMode_CUSTOM_MODEL_MODE_NONE
	default:
		return v1.CustomModelMode_CUSTOM_MODEL_MODE_OPTIONAL
	}
}

func parseCustomPortProtocol(s string) v1.CustomPortProtocol {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "h2c":
		return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C
	case "grpc":
		return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC
	case "tcp":
		return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP
	case "udp":
		return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP
	default:
		return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP
	}
}

func parseCustomAuth(s string) v1.CustomAuthMode {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "none":
		return v1.CustomAuthMode_CUSTOM_AUTH_MODE_NONE
	case "gateway":
		return v1.CustomAuthMode_CUSTOM_AUTH_MODE_GATEWAY
	default:
		return v1.CustomAuthMode_CUSTOM_AUTH_MODE_UNSPECIFIED
	}
}

func parseCustomRestartPolicy(s string) v1.CustomRestartPolicy {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "always":
		return v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_ALWAYS
	case "never":
		return v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_NEVER
	default:
		return v1.CustomRestartPolicy_CUSTOM_RESTART_POLICY_ON_FAILURE
	}
}

func parseWireFlavor(s string) v1.ApiFlavor {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "openai":
		return v1.ApiFlavor_API_FLAVOR_OPENAI
	case "anthropic":
		return v1.ApiFlavor_API_FLAVOR_ANTHROPIC
	case "ollama":
		return v1.ApiFlavor_API_FLAVOR_OLLAMA
	case "sdcpp":
		return v1.ApiFlavor_API_FLAVOR_SDCPP
	default:
		return v1.ApiFlavor_API_FLAVOR_OPAQUE
	}
}
