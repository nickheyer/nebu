package instances

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/launch"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
	"google.golang.org/protobuf/proto"
)

const (
	defaultCustomProbeInterval  = 250 * time.Millisecond
	defaultCustomProbeTimeout   = 2 * time.Second
	defaultCustomProbeSlowAfter = 2 * time.Minute
	defaultCustomProcessReady   = 200 * time.Millisecond
	maxStdinWait                = 60 * time.Second
)

// SendStdin writes text to a running instance's standard input and optionally captures
// output lines written afterward until waitMs elapses or untilRegex matches.
func (m *Manager) SendStdin(ctx context.Context, id, input string, waitMs uint32, untilRegex string) ([]string, bool, error) {
	in, err := m.find(id)
	if err != nil {
		return nil, false, err
	}
	rec := in.snapshot()
	if Terminal(rec.GetState()) {
		return nil, false, fmt.Errorf("%w: instance %s is not running", runtimes.ErrParam, rec.GetName())
	}
	h := in.handle()
	if h == nil {
		return nil, false, fmt.Errorf("%w: instance %s has no active process", runtimes.ErrParam, rec.GetName())
	}
	var re *regexp.Regexp
	if untilRegex != "" {
		if re, err = regexp.Compile(untilRegex); err != nil {
			return nil, false, fmt.Errorf("%w: invalid until_regex: %v", runtimes.ErrParam, err)
		}
	}
	log := h.Log()
	cursor := 0
	if log != nil {
		h.Sync()
		cursor = log.Cursor()
	}
	sw, ok := h.(launch.StdinWriter)
	if !ok {
		return nil, false, fmt.Errorf("%w: instance %s does not have stdin enabled", runtimes.ErrParam, rec.GetName())
	}
	if err := sw.WriteStdin([]byte(input)); err != nil {
		if errors.Is(err, launch.ErrNoStdin) {
			return nil, false, fmt.Errorf("%w: instance %s does not have stdin enabled", runtimes.ErrParam, rec.GetName())
		}
		return nil, false, err
	}
	if waitMs == 0 && re == nil {
		return nil, false, nil
	}
	if log == nil {
		return nil, false, nil
	}
	wait := time.Duration(waitMs) * time.Millisecond
	if wait <= 0 {
		wait = 2 * time.Second
	}
	if wait > maxStdinWait {
		wait = maxStdinWait
	}
	wctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	var captured []string
	matched := false
	errStop := errors.New("matched")
	_ = log.FollowFrom(wctx, cursor, func(lines []string) error {
		for _, line := range lines {
			captured = append(captured, line)
			if re != nil && re.MatchString(line) {
				matched = true
				return errStop
			}
		}
		return nil
	})
	return captured, matched, nil
}

// customRuntimeSpec returns the effective CustomRuntimeSpec for an instance, or nil for built-in runtimes.
func customRuntimeSpec(rt runtimes.Runtime, rec *v1.Instance) *v1.CustomRuntimeSpec {
	if !runtimes.IsOpaque(rt) {
		return nil
	}
	params := rec.GetParams()
	if len(params) == 0 {
		params = rec.GetRequest().GetParams()
	}
	return runtimes.EffectiveCustomSpec(rt, params)
}

func (m *Manager) stdinPath(id string) string {
	return filepath.Join(m.Dir, id+".stdin")
}

func (m *Manager) launchManifestPath(id string) string {
	return filepath.Join(m.Dir, id+".launch.json")
}

func (m *Manager) tmpDirFor(id string) string {
	return filepath.Join(m.Dir, id+".tmp")
}

func (m *Manager) stateDirFor(slotID, name, id string) string {
	key := sanitizeCustomSegment(cmp.Or(slotID, name, id))
	root := m.StateDir
	if root == "" && m.Dir != "" {
		root = filepath.Join(filepath.Dir(m.Dir), "state")
	}
	if root == "" {
		return ""
	}
	return filepath.Join(root, key)
}

func (m *Manager) cacheDirFor(stateDir, id string) string {
	if m.CacheDir != "" {
		return filepath.Join(m.CacheDir, sanitizeCustomSegment(id))
	}
	if stateDir != "" {
		return filepath.Join(stateDir, ".nebu-cache")
	}
	return ""
}

func (m *Manager) cleanupCustomFiles(id string) {
	if m.Dir == "" || id == "" {
		return
	}
	_ = os.Remove(m.stdinPath(id))
	_ = os.Remove(m.launchManifestPath(id))
	_ = os.RemoveAll(m.tmpDirFor(id))
}

func sanitizeCustomSegment(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), ".")
	if out == "" {
		return "default"
	}
	return out
}

// allocateCustomPorts reserves or pins every named port declared by spec and returns the
// resolved port map, primary host/port, primary endpoint URL, and any ephemeral port name.
func (m *Manager) allocateCustomPorts(in *instance, spec *v1.CustomRuntimeSpec) (ports map[string]int, hosts map[string]string, primaryHost string, primaryPort int, endpoint string, ephemeralPort string, err error) {
	declared := spec.GetPorts()
	ports = make(map[string]int, len(declared))
	hosts = make(map[string]string, len(declared))
	primaryHost = bindHost
	if len(declared) == 0 {
		return ports, hosts, primaryHost, 0, "", "", nil
	}

	// Track non-direct gateway listener ports so a proxied child does not collide on the same host port.
	proxyListenPorts := map[int]bool{}
	for _, ex := range spec.GetExpose() {
		if ex.GetListen() != "" && !ex.GetDirect() {
			if _, pText, splitErr := net.SplitHostPort(ex.GetListen()); splitErr == nil {
				if pn, convErr := strconv.Atoi(pText); convErr == nil && pn > 0 {
					proxyListenPorts[pn] = true
				}
			}
		}
	}

	isContainer := spec.GetLaunch().GetDriver() == v1.CustomLaunchDriver_CUSTOM_LAUNCH_DRIVER_CONTAINER
	for _, p := range declared {
		name := cmp.Or(strings.TrimSpace(p.GetName()), "main")
		bindAddr := bindHost
		if p.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_HOST {
			bindAddr = "0.0.0.0"
		}
		var chosen int
		switch p.GetBind() {
		case v1.CustomBindMode_CUSTOM_BIND_MODE_FIXED:
			chosen = int(p.GetPort())
			if chosen <= 0 {
				return nil, nil, "", 0, "", "", fmt.Errorf("%w: port %q has bind=fixed with port=0", runtimes.ErrParam, name)
			}
		case v1.CustomBindMode_CUSTOM_BIND_MODE_EPHEMERAL:
			chosen = 0
			ephemeralPort = name
		case v1.CustomBindMode_CUSTOM_BIND_MODE_HOST:
			if !isContainer && p.GetPort() > 0 && !proxyListenPorts[int(p.GetPort())] {
				chosen = int(p.GetPort())
			} else {
				chosen, err = m.reserve(in, bindHost, 1)
				if err != nil {
					return nil, nil, "", 0, "", "", err
				}
			}
		default:
			chosen, err = m.reserve(in, bindHost, 1)
			if err != nil {
				return nil, nil, "", 0, "", "", err
			}
		}
		ports[name] = chosen
		hosts[name] = bindAddr
	}

	// Select primary port: prefer first HTTP/H2C/gRPC port so pool routing works naturally; else first declared port.
	primarySpec := declared[0]
	for _, p := range declared {
		switch p.GetProtocol() {
		case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UNSPECIFIED,
			v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP,
			v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_H2C,
			v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_GRPC:
			primarySpec = p
			goto picked
		}
	}
picked:
	pName := cmp.Or(strings.TrimSpace(primarySpec.GetName()), "main")
	primaryPort = ports[pName]
	primaryHost = hosts[pName]
	dialHost := primaryHost
	if dialHost == "" || dialHost == "0.0.0.0" || dialHost == "::" {
		dialHost = bindHost
	}
	if primaryPort > 0 {
		endpoint = customEndpointURL(primarySpec.GetProtocol(), dialHost, primaryPort)
	}
	return ports, hosts, primaryHost, primaryPort, endpoint, ephemeralPort, nil
}

func customEndpointURL(proto v1.CustomPortProtocol, host string, port int) string {
	switch proto {
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_TCP:
		return fmt.Sprintf("tcp://%s", hostPort(host, port))
	case v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP:
		return fmt.Sprintf("udp://%s", hostPort(host, port))
	default:
		return fmt.Sprintf("http://%s", hostPort(host, port))
	}
}

func (m *Manager) writeLaunchManifest(rec *v1.Instance, input runtimes.Launch, ports map[string]int, env map[string]string) (string, error) {
	if m.Dir == "" {
		return "", nil
	}
	if err := os.MkdirAll(m.Dir, 0o755); err != nil {
		return "", err
	}
	safeEnv := make(map[string]string, len(env))
	for k, v := range env {
		if strings.HasPrefix(k, "NEBU_") && k != "NEBU_RUNTIME_TOKEN" {
			safeEnv[k] = v
		}
	}
	manifest := map[string]any{
		"instance_id": rec.GetId(),
		"name":        rec.GetName(),
		"slot_id":     rec.GetSlotId(),
		"runtime_id":  rec.GetRuntimeId(),
		"ports":       ports,
		"bundle_dir":  input.BundleDir,
		"state_dir":   input.StateDir,
		"cache_dir":   input.CacheDir,
		"tmp_dir":     input.TmpDir,
		"artifacts":   input.Artifacts,
		"params":      stringParams(input.Params),
		"env":         safeEnv,
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return "", err
	}
	path := m.launchManifestPath(rec.GetId())
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// launchCustom runs a black-box custom runtime instance with multi-port allocation,
// persistent workspace dirs, optional outbound runtime bridge injection, and pluggable readiness probes.
func (m *Manager) launchCustom(ctx context.Context, h *tasks.Handle, in *instance, p *prepared) error {
	rec := in.snapshot()
	rt, stored, install := p.rt, p.stored, p.install
	spec := runtimes.EffectiveCustomSpec(rt, p.layered)
	if spec == nil {
		spec = &v1.CustomRuntimeSpec{Id: rt.ID()}
	}

	var artifacts map[string]string
	if stored != nil {
		key := store.Key(stored.GetSourceId(), stored.GetRepo(), stored.GetGroup())
		unlock := m.Store.Lock(key)
		touched, err := m.Store.Touch(stored.GetSourceId(), stored.GetRepo(), stored.GetGroup())
		unlock()
		if err != nil {
			return fmt.Errorf("%s %s is no longer stored, pull it again: %w", stored.GetRepo(), stored.GetGroup(), err)
		}
		m.Events.Publish(v1.EventKind_EVENT_KIND_MODEL, v1.EventAction_EVENT_ACTION_UPDATED, key, touched)
		artifacts = m.artifacts(stored, rt)
	} else {
		artifacts = map[string]string{}
	}

	stateDir := m.stateDirFor(rec.GetSlotId(), rec.GetName(), rec.GetId())
	cacheDir := m.cacheDirFor(stateDir, rec.GetId())
	tmpDir := m.tmpDirFor(rec.GetId())
	for _, d := range []string{stateDir, cacheDir, tmpDir} {
		if d != "" {
			if err := os.MkdirAll(d, 0o755); err != nil {
				return fmt.Errorf("create runtime directory %s: %w", d, err)
			}
		}
	}
	bundleDir := ""
	if o, ok := rt.(runtimes.OpaqueRuntime); ok {
		bundleDir = o.BundleDir()
	}

	input := p.input()
	input.InstanceID = rec.GetId()
	input.SlotID = rec.GetSlotId()
	input.Artifacts = artifacts
	input.BundleDir = bundleDir
	input.StateDir = stateDir
	input.CacheDir = cacheDir
	input.TmpDir = tmpDir

	// Optional custom prepare phase (lifecycle.prepare or legacy launch.prepare_command).
	if prep := runtimes.EffectiveCustomPrepare(spec); prep != nil {
		prepRendered, markerPath, err := runtimes.RenderCustomPrepare(spec, rt.Params(), bundleDir, input)
		if err != nil {
			return err
		}
		if prepRendered != nil {
			prepTimeout := time.Duration(prep.GetTimeoutMs()) * time.Millisecond
			workDir := cmp.Or(prepRendered.WorkDir, stateDir, bundleDir, install.GetDir())
			if err := m.runPrepareStep(ctx, h, in, prepRendered, workDir, prepareOptions{
				once:    runtimes.CustomPrepareOnce(prep),
				marker:  markerPath,
				timeout: prepTimeout,
			}); err != nil {
				return err
			}
		}
	}

	// Mint outbound runtime bridge env (NEBU_RUNTIME_TOKEN, NEBU_GATEWAY_URL, NEBU_TOOLS_*, NEBU_BLOBS_URL).
	var runtimeEnv map[string]string
	var revoke func()
	if m.RuntimeEnv != nil && (spec.GetInject().GetGateway() || spec.GetInject().GetTools() || spec.GetInject().GetBlobs()) {
		runtimeEnv, revoke = m.RuntimeEnv(ctx, rec, spec)
	}
	in.setCustomRevoke(revoke)

	var handle launch.Handle
	var ports map[string]int
	var hosts map[string]string
	var rendered *runtimes.Command
	var ephemeralPort string

	for try := 1; ; try++ {
		var primaryHost string
		var primaryPort int
		var endpoint string
		var err error
		ports, hosts, primaryHost, primaryPort, endpoint, ephemeralPort, err = m.allocateCustomPorts(in, spec)
		if err != nil {
			in.revokeCustom()
			return err
		}
		input.Host = primaryHost
		input.Port = primaryPort
		input.Ports = maps.Clone(ports)
		input.RuntimeEnv = maps.Clone(runtimeEnv)

		if spec.GetInject().GetLaunchManifest() {
			manifestPath, merr := m.writeLaunchManifest(rec, input, ports, runtimeEnv)
			if merr != nil {
				m.release(in)
				in.revokeCustom()
				return fmt.Errorf("write launch manifest: %w", merr)
			}
			if manifestPath != "" {
				if input.RuntimeEnv == nil {
					input.RuntimeEnv = map[string]string{}
				}
				input.RuntimeEnv["NEBU_LAUNCH_FILE"] = manifestPath
			}
		}

		cmds, err := renderRanks(input, 1, rt.Launch, func(lin runtimes.Launch, cmd *runtimes.Command) error {
			return runtimes.Extend(lin, cmd, p.args())
		})
		if err != nil {
			m.release(in)
			in.revokeCustom()
			return err
		}
		rendered = cmds[0]
		inv, _ := rt.Inventory(input, rendered.Params)
		if inv == nil {
			inv = &v1.RuntimeInventory{}
		}
		inv.Custom = buildCustomInventory(spec, ports, hosts, bundleDir, stateDir, rendered.Stdin, nil, nil)

		in.setCustomRuntime(spec, ports, hosts, rendered.WorkDir, rendered.Env)
		in.setHealth(customRoleHealth(spec))
		in.update(func(r *v1.Instance) {
			r.Params = rendered.Params
			r.Command = append([]string{rendered.Command}, rendered.Args...)
			r.Endpoint = endpoint
			r.Ranks = nil
			r.InstallId = install.GetId()
			r.Inventory = inv
		})
		m.yield(in)
		workDir := cmp.Or(rendered.WorkDir, stateDir, bundleDir, install.GetDir())
		if handle, err = m.startRanks(ctx, h, in, p, cmds, workDir); err != nil {
			m.release(in)
			in.revokeCustom()
			return err
		}
		err = m.waitCustomReady(ctx, h, in, handle, spec, ports, hosts, ephemeralPort, input, workDir, rendered.Env)
		if err == nil {
			break
		}
		if cancelled(ctx, err) {
			in.revokeCustom()
			return errStopped
		}
		m.release(in)
		in.revokeCustom()
		err = m.launchError(in, err)
		logHits(h, in)
		return err
	}

	m.confirm(in)
	return m.becomeReady(ctx, h, in, p, handle, "", false)
}

func effectiveReadyProbe(spec *v1.CustomRuntimeSpec) *v1.CustomProbe {
	lc := spec.GetLifecycle()
	if lc == nil {
		return nil
	}
	ready := lc.GetReady()
	health := lc.GetHealth()
	if hasExplicitProbe(ready) {
		return ready
	}
	if hasExplicitProbe(health) {
		if ready == nil {
			return health
		}
		merged := proto.Clone(health).(*v1.CustomProbe)
		if ready.GetIntervalMs() > 0 {
			merged.IntervalMs = ready.GetIntervalMs()
		}
		if ready.GetSlowAfterMs() > 0 {
			merged.SlowAfterMs = ready.GetSlowAfterMs()
		}
		if ready.GetTimeoutMs() > 0 {
			merged.TimeoutMs = ready.GetTimeoutMs()
		}
		if ready.GetStartupTimeoutMs() > 0 {
			merged.StartupTimeoutMs = ready.GetStartupTimeoutMs()
		}
		return merged
	}
	return ready
}

func hasIOProbe(p *v1.CustomProbe) bool {
	if p == nil {
		return false
	}
	return p.GetHttpPath() != "" || p.GetTcp() || p.GetGrpc() || len(p.GetExec()) > 0
}

func describeCustomProbe(probe *v1.CustomProbe, targetPortName string, ports map[string]int, implicitTCP bool, implicitProcessMs time.Duration) string {
	var parts []string
	if path := probe.GetHttpPath(); path != "" {
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		if pnum := ports[targetPortName]; pnum > 0 {
			parts = append(parts, fmt.Sprintf("http://%s%s", hostPort(bindHost, pnum), path))
		} else {
			parts = append(parts, "HTTP "+path)
		}
	}
	if probe.GetTcp() || probe.GetGrpc() || implicitTCP {
		if pnum := ports[targetPortName]; pnum > 0 {
			parts = append(parts, fmt.Sprintf("TCP %s", hostPort(bindHost, pnum)))
		} else {
			parts = append(parts, "TCP port "+targetPortName)
		}
	}
	if probe.GetLogMatch() != "" {
		parts = append(parts, "log match")
	}
	if probe.GetFile() != "" {
		parts = append(parts, "sentinel file")
	}
	if len(probe.GetExec()) > 0 {
		parts = append(parts, "exec probe")
	}
	if probe.GetUdp() {
		parts = append(parts, "UDP socket")
	}
	if len(parts) == 0 {
		if implicitProcessMs > 0 {
			return "process startup"
		}
		return "readiness"
	}
	return strings.Join(parts, " + ")
}

func streamHandleLogToTask(ctx context.Context, handle launch.Handle, h *tasks.Handle, lastOutput *atomic.Int64) func(waitForClose bool) {
	log := handle.Log()
	if log == nil || h == nil {
		return func(bool) {}
	}
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var prev string
		_ = log.FollowFrom(sctx, 0, func(lines []string) error {
			now := time.Now().UnixNano()
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				if trimmed == "" || trimmed == prev {
					continue
				}
				prev = trimmed
				lastOutput.Store(now)
				h.Logf("%s", line)
			}
			return nil
		})
	}()
	var once sync.Once
	return func(waitForClose bool) {
		once.Do(func() {
			if !waitForClose {
				handle.Sync()
				cancel()
			}
			<-done
			cancel()
		})
	}
}

func customRoleHealth(spec *v1.CustomRuntimeSpec) runtimes.RoleHealth {
	probe := spec.GetLifecycle().GetHealth()
	if probe == nil {
		probe = spec.GetLifecycle().GetReady()
	}
	interval := defaultCustomProbeInterval
	if ms := probe.GetIntervalMs(); ms > 0 {
		interval = time.Duration(ms) * time.Millisecond
	}
	slow := defaultCustomProbeSlowAfter
	if ms := probe.GetSlowAfterMs(); ms > 0 {
		slow = time.Duration(ms) * time.Millisecond
	}
	return runtimes.RoleHealth{
		Kind:      runtimes.HealthProcess,
		Path:      probe.GetHttpPath(),
		Interval:  interval,
		SlowAfter: slow,
	}
}

func buildCustomInventory(spec *v1.CustomRuntimeSpec, ports map[string]int, hosts map[string]string, bundleDir, stateDir string, stdin bool, exposures []*v1.CustomExposureStatus, ops []*v1.CustomOperationInfo) *v1.CustomInventory {
	inv := &v1.CustomInventory{
		Stdin:      stdin,
		BundleDir:  bundleDir,
		StateDir:   stateDir,
		Exposures:  exposures,
		Operations: ops,
	}
	if spec != nil {
		for _, p := range spec.GetPorts() {
			name := cmp.Or(strings.TrimSpace(p.GetName()), "main")
			h := cmp.Or(hosts[name], bindHost)
			pnum := ports[name]
			addr := h
			if pnum > 0 {
				addr = hostPort(h, pnum)
			}
			inv.Ports = append(inv.Ports, &v1.CustomPortBinding{
				Name:     name,
				Protocol: strings.ToLower(strings.TrimPrefix(p.GetProtocol().String(), "CUSTOM_PORT_PROTOCOL_")),
				Address:  addr,
				Port:     uint32(pnum),
			})
		}
		for _, ex := range spec.GetExpose() {
			if ex.GetModelRoute() {
				inv.ModelRoute = true
				if ex.GetWireFlavor() != v1.ApiFlavor_API_FLAVOR_UNSPECIFIED {
					inv.WireFlavor = ex.GetWireFlavor()
				}
			}
		}
	}
	return inv
}

func (m *Manager) waitCustomReady(ctx context.Context, h *tasks.Handle, in *instance, handle launch.Handle, spec *v1.CustomRuntimeSpec, ports map[string]int, hosts map[string]string, ephemeralPort string, input runtimes.Launch, workDir string, env map[string]string) error {
	probe := effectiveReadyProbe(spec)
	rec := in.snapshot()

	interval := defaultCustomProbeInterval
	if ms := probe.GetIntervalMs(); ms > 0 {
		interval = time.Duration(ms) * time.Millisecond
	}
	timeout := defaultCustomProbeTimeout
	if ms := probe.GetTimeoutMs(); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	slowAfter := defaultCustomProbeSlowAfter
	if ms := probe.GetSlowAfterMs(); ms > 0 {
		slowAfter = time.Duration(ms) * time.Millisecond
	}
	var startupTimeout time.Duration
	if ms := probe.GetStartupTimeoutMs(); ms > 0 {
		startupTimeout = time.Duration(ms) * time.Millisecond
	} else if ms := spec.GetLifecycle().GetStartupTimeoutMs(); ms > 0 {
		startupTimeout = time.Duration(ms) * time.Millisecond
	} else if !hasIOProbe(probe) && probe.GetTimeoutMs() > 0 {
		startupTimeout = time.Duration(probe.GetTimeoutMs()) * time.Millisecond
	}
	if startupTimeout > 0 && timeout > startupTimeout {
		timeout = startupTimeout
	}

	var logRe *regexp.Regexp
	if pat := probe.GetLogMatch(); pat != "" {
		var err error
		if logRe, err = regexp.Compile(pat); err != nil {
			return fmt.Errorf("ready.log_match: %w", err)
		}
	}

	// Render file & exec templates once against the resolved launch scope.
	scope := runtimes.ScopeOf(input, &runtimes.Command{Params: stringParams(input.Params)})
	var sentinelFile string
	if f := probe.GetFile(); f != "" {
		var err error
		if sentinelFile, err = runtimes.RenderTemplate(f, scope); err != nil {
			return fmt.Errorf("ready.file: %w", err)
		}
	}
	var execCmd []string
	if len(probe.GetExec()) > 0 {
		execCmd = make([]string, len(probe.GetExec()))
		for i, part := range probe.GetExec() {
			v, err := runtimes.RenderTemplate(part, scope)
			if err != nil {
				return fmt.Errorf("ready.exec[%d]: %w", i, err)
			}
			execCmd[i] = v
		}
	}

	// Determine default readiness strategy when probe is empty.
	implicitTCP := false
	implicitProcessMs := time.Duration(0)
	if !hasExplicitProbe(probe) {
		if len(spec.GetPorts()) == 0 {
			implicitProcessMs = defaultCustomProcessReady
		} else {
			p := spec.GetPorts()[0]
			if p.GetProtocol() == v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_UDP {
				implicitProcessMs = defaultCustomProcessReady
			} else {
				implicitTCP = true
			}
		}
	}
	if ms := probe.GetProcessMs(); ms > 0 {
		implicitProcessMs = time.Duration(ms) * time.Millisecond
	}

	targetPortName := probePortName(spec, probe)
	probeDesc := describeCustomProbe(probe, targetPortName, ports, implicitTCP, implicitProcessMs)
	h.Message("starting: waiting for " + probeDesc)

	var lastOutput atomic.Int64
	stopStream := streamHandleLogToTask(ctx, handle, h, &lastOutput)
	defer stopStream(false)

	start := time.Now()
	warn := time.NewTicker(slowAfter)
	defer warn.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var deadlineCh <-chan time.Time
	if startupTimeout > 0 {
		deadline := time.NewTimer(startupTimeout)
		defer deadline.Stop()
		deadlineCh = deadline.C
	}

	client := &http.Client{Timeout: timeout}
	for {
		// Discover ephemeral port if needed.
		if ephemeralPort != "" && ports[ephemeralPort] == 0 {
			if bound, err := m.listening(handle.Pid()); err == nil && len(bound) > 0 {
				ports[ephemeralPort] = bound[0]
				ep := customEndpointURL(portProtocol(spec, ephemeralPort), bindHost, bound[0])
				in.setCustomRuntime(spec, ports, hosts, workDir, env)
				in.update(func(r *v1.Instance) {
					if r.Endpoint == "" {
						r.Endpoint = ep
					}
					if ci := r.GetInventory().GetCustom(); ci != nil {
						for _, pb := range ci.GetPorts() {
							if pb.GetName() == ephemeralPort {
								pb.Port = uint32(bound[0])
							}
						}
					}
				})
				h.Logf("%s bound ephemeral port %s=%d", rec.GetName(), ephemeralPort, bound[0])
				probeDesc = describeCustomProbe(probe, targetPortName, ports, implicitTCP, implicitProcessMs)
				h.Message("starting: waiting for " + probeDesc)
			}
		}

		ready := true
		if implicitProcessMs > 0 && time.Since(start) < implicitProcessMs {
			ready = false
		}
		if ready && logRe != nil {
			handle.Sync()
			if !matchesAnyLine(handle.Log().Tail(0), logRe) {
				ready = false
			}
		}
		if ready && sentinelFile != "" {
			if _, err := os.Stat(sentinelFile); err != nil {
				ready = false
			}
		}
		if ready && probe.GetHttpPath() != "" {
			pnum := ports[targetPortName]
			if pnum <= 0 || !customHTTPCheck(client, bindHost, pnum, probe.GetHttpPath(), probe.GetHttpStatuses()) {
				ready = false
			}
		}
		if ready && (probe.GetTcp() || probe.GetGrpc() || implicitTCP) {
			pnum := ports[targetPortName]
			if pnum <= 0 || !tcpDialOK(bindHost, pnum, timeout) {
				ready = false
			}
		}
		if ready && probe.GetUdp() {
			if exitedNow(handle) {
				ready = false
			}
		}
		if ready && len(execCmd) > 0 {
			if !execProbeOK(ctx, execCmd, workDir, env, timeout) {
				ready = false
			}
		}

		if ready && !exitedNow(handle) {
			stopStream(false)
			return nil
		}

		select {
		case <-ctx.Done():
			stopStream(false)
			h.Logf("stop requested before custom runtime was ready")
			in.stopProcess(handle, watchExit(handle), ReasonStopRequested)
			return errStopped
		case <-handle.Done():
			stopStream(true)
			return fmt.Errorf("process exited before becoming ready: %v", exitDetail(handle.Err()))
		case <-deadlineCh:
			stopStream(false)
			h.Logf("%s did not become ready within %s (waiting for %s)", rec.GetName(), startupTimeout, probeDesc)
			in.stopProcess(handle, watchExit(handle), ReasonLaunchFailed)
			return fmt.Errorf("timed out after %s waiting for readiness (%s)", startupTimeout, probeDesc)
		case <-warn.C:
			waited := time.Since(start).Round(time.Second)
			if ts := lastOutput.Load(); ts > 0 && time.Since(time.Unix(0, ts)) < slowAfter {
				h.Logf("%s still starting after %s (waiting for %s; process alive and producing output)", rec.GetName(), waited, probeDesc)
			} else if ts > 0 {
				silentFor := time.Since(time.Unix(0, ts)).Round(time.Second)
				h.Logf("%s still starting after %s (waiting for %s; process alive, no output for %s)", rec.GetName(), waited, probeDesc, silentFor)
			} else {
				h.Logf("%s still starting after %s (waiting for %s; process alive)", rec.GetName(), waited, probeDesc)
			}
			if m.Log != nil {
				m.Log.Warn("custom instance still starting", "name", rec.GetName(), "waited", waited, "probe", probeDesc)
			}
		case <-tick.C:
		}
	}
}

func (in *instance) customProbeOnce() bool {
	h := in.handle()
	if h == nil || exitedNow(h) {
		return false
	}
	in.mu.Lock()
	spec := in.customSpec
	ports := maps.Clone(in.customPorts)
	workDir := in.customWorkDir
	env := maps.Clone(in.customEnv)
	in.mu.Unlock()
	if spec == nil {
		return true
	}
	probe := spec.GetLifecycle().GetHealth()
	if probe == nil {
		// Fall back to repeatable probes from ready (never log_match or process_ms).
		if r := spec.GetLifecycle().GetReady(); r != nil && (r.GetHttpPath() != "" || r.GetTcp() || r.GetGrpc() || r.GetFile() != "" || len(r.GetExec()) > 0) {
			probe = r
		}
	}
	if probe == nil {
		return !exitedNow(h)
	}
	timeout := defaultCustomProbeTimeout
	if ms := probe.GetTimeoutMs(); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	targetPortName := probePortName(spec, probe)
	if probe.GetHttpPath() != "" {
		pnum := ports[targetPortName]
		if pnum <= 0 || !customHTTPCheck(&http.Client{Timeout: timeout}, bindHost, pnum, probe.GetHttpPath(), probe.GetHttpStatuses()) {
			return false
		}
	}
	if probe.GetTcp() || probe.GetGrpc() {
		pnum := ports[targetPortName]
		if pnum <= 0 || !tcpDialOK(bindHost, pnum, timeout) {
			return false
		}
	}
	if probe.GetFile() != "" {
		if _, err := os.Stat(probe.GetFile()); err != nil {
			return false
		}
	}
	if len(probe.GetExec()) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if !execProbeOK(ctx, probe.GetExec(), workDir, env, timeout) {
			return false
		}
	}
	return true
}

// customStop attempts any declared custom graceful stop hook (stdin, HTTP, exec, custom signal)
// before falling back to the standard process termination path. Returns true if the process exited cleanly.
func (in *instance) customStop(ctx context.Context, h launch.Handle, exit <-chan struct{}) bool {
	in.mu.Lock()
	spec := in.customSpec
	ports := maps.Clone(in.customPorts)
	workDir := in.customWorkDir
	env := maps.Clone(in.customEnv)
	in.mu.Unlock()
	stop := spec.GetLifecycle().GetStop()
	if stop == nil {
		return false
	}
	grace := in.grace()
	if ms := stop.GetGraceMs(); ms > 0 {
		grace = time.Duration(ms) * time.Millisecond
	}
	triggered := false
	if text := stop.GetStdin(); text != "" {
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if sw, ok := h.(launch.StdinWriter); ok {
			if err := sw.WriteStdin([]byte(text)); err == nil {
				triggered = true
			}
		}
	}
	if !triggered && stop.GetHttpPath() != "" {
		pName := cmp.Or(strings.TrimSpace(stop.GetPort()), firstPortName(spec))
		if pnum := ports[pName]; pnum > 0 {
			method := cmp.Or(strings.TrimSpace(stop.GetHttpMethod()), http.MethodPost)
			reqURL := fmt.Sprintf("http://%s%s", hostPort(bindHost, pnum), stop.GetHttpPath())
			rctx, cancel := context.WithTimeout(ctx, min(grace, 10*time.Second))
			if req, err := http.NewRequestWithContext(rctx, method, reqURL, nil); err == nil {
				if resp, err := (&http.Client{}).Do(req); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					triggered = true
				}
			}
			cancel()
		}
	}
	if !triggered && len(stop.GetExec()) > 0 {
		if execProbeOK(ctx, stop.GetExec(), workDir, env, min(grace, 15*time.Second)) {
			triggered = true
		}
	}
	if !triggered && stop.GetSignal() != "" {
		if proc.SignalName(h.Pid(), stop.GetSignal()) {
			triggered = true
		}
	}
	if !triggered {
		return false
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-exit:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func customRestartPolicy(in *instance) v1.CustomRestartPolicy {
	in.mu.Lock()
	spec := in.customSpec
	in.mu.Unlock()
	if spec == nil && in.rt != nil && runtimes.IsOpaque(in.rt) {
		spec = customRuntimeSpec(in.rt, in.snapshot())
	}
	return spec.GetLifecycle().GetRestartPolicy()
}

func (in *instance) setCustomRuntime(spec *v1.CustomRuntimeSpec, ports map[string]int, hosts map[string]string, workDir string, env map[string]string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if spec != nil {
		in.customSpec = proto.Clone(spec).(*v1.CustomRuntimeSpec)
	} else {
		in.customSpec = nil
	}
	in.customPorts = maps.Clone(ports)
	in.customHosts = maps.Clone(hosts)
	in.customWorkDir = workDir
	in.customEnv = maps.Clone(env)
}

func (in *instance) customRuntimeInfo() (*v1.CustomRuntimeSpec, map[string]int, map[string]string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	var spec *v1.CustomRuntimeSpec
	if in.customSpec != nil {
		spec = proto.Clone(in.customSpec).(*v1.CustomRuntimeSpec)
	}
	return spec, maps.Clone(in.customPorts), maps.Clone(in.customHosts)
}

func (in *instance) setCustomRevoke(fn func()) {
	in.mu.Lock()
	old := in.customRevoke
	in.customRevoke = fn
	in.mu.Unlock()
	if old != nil {
		old()
	}
}

func (in *instance) revokeCustom() {
	in.mu.Lock()
	fn := in.customRevoke
	in.customRevoke = nil
	in.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// customSleeper calls HTTP sleep/wake hooks declared in CustomLifecycle.Sleep.
type customSleeper struct {
	base        string
	sleepMethod string
	sleepPath   string
	wakeMethod  string
	wakePath    string
}

func (s *customSleeper) Sleep(ctx context.Context) error {
	return s.do(ctx, s.sleepMethod, s.sleepPath)
}

func (s *customSleeper) Wake(ctx context.Context) error {
	return s.do(ctx, s.wakeMethod, s.wakePath)
}

func (s *customSleeper) do(ctx context.Context, method, path string) error {
	req, err := http.NewRequestWithContext(ctx, cmp.Or(method, http.MethodPost), s.base+path, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%s %s returned %d", req.Method, path, resp.StatusCode)
	}
	return nil
}

func customSleeperOf(in *instance) runtimes.SleepClient {
	spec, ports, _ := in.customRuntimeInfo()
	sl := spec.GetLifecycle().GetSleep()
	if sl == nil || sl.GetSleepPath() == "" || sl.GetWakePath() == "" {
		return nil
	}
	pName := cmp.Or(strings.TrimSpace(sl.GetPort()), firstPortName(spec))
	pnum := ports[pName]
	if pnum <= 0 {
		return nil
	}
	return &customSleeper{
		base:        fmt.Sprintf("http://%s", hostPort(bindHost, pnum)),
		sleepMethod: sl.GetSleepMethod(),
		sleepPath:   sl.GetSleepPath(),
		wakeMethod:  sl.GetWakeMethod(),
		wakePath:    sl.GetWakePath(),
	}
}

func hasExplicitProbe(p *v1.CustomProbe) bool {
	if p == nil {
		return false
	}
	return p.GetHttpPath() != "" || p.GetTcp() || p.GetUdp() || p.GetGrpc() ||
		p.GetLogMatch() != "" || len(p.GetExec()) > 0 || p.GetFile() != "" || p.GetProcessMs() > 0
}

func firstPortName(spec *v1.CustomRuntimeSpec) string {
	if spec == nil || len(spec.GetPorts()) == 0 {
		return "main"
	}
	return cmp.Or(strings.TrimSpace(spec.GetPorts()[0].GetName()), "main")
}

func probePortName(spec *v1.CustomRuntimeSpec, p *v1.CustomProbe) string {
	if p != nil && strings.TrimSpace(p.GetPort()) != "" {
		return strings.TrimSpace(p.GetPort())
	}
	return firstPortName(spec)
}

func portProtocol(spec *v1.CustomRuntimeSpec, name string) v1.CustomPortProtocol {
	for _, p := range spec.GetPorts() {
		if cmp.Or(strings.TrimSpace(p.GetName()), "main") == name {
			return p.GetProtocol()
		}
	}
	return v1.CustomPortProtocol_CUSTOM_PORT_PROTOCOL_HTTP
}

func matchesAnyLine(lines []string, re *regexp.Regexp) bool {
	for _, l := range lines {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func customHTTPCheck(client *http.Client, host string, port int, path string, statuses []uint32) bool {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	resp, err := client.Get(fmt.Sprintf("http://%s%s", hostPort(host, port), path))
	if err != nil {
		return false
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if len(statuses) == 0 {
		return resp.StatusCode >= 200 && resp.StatusCode < 300
	}
	return slices.Contains(statuses, uint32(resp.StatusCode))
}

func tcpDialOK(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", hostPort(host, port), timeout)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

func execProbeOK(ctx context.Context, argv []string, workDir string, env map[string]string, timeout time.Duration) bool {
	if len(argv) == 0 {
		return false
	}
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ectx, argv[0], argv[1:]...)
	if workDir != "" {
		cmd.Dir = workDir
	}
	cmd.Env = proc.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	return cmd.Run() == nil
}
