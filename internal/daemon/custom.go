package daemon

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strings"

	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// customRuntimeUsers reports every slot or live instance currently referencing runtimeID.
func (d *Daemon) customRuntimeUsers(runtimeID string) []string {
	var users []string
	if d.Slots != nil {
		for _, s := range d.Slots.List() {
			if s.GetRuntimeId() == runtimeID || s.GetRequest().GetRuntimeId() == runtimeID {
				users = append(users, "slot:"+s.GetName())
			}
		}
	}
	if d.Instances != nil {
		for _, in := range d.Instances.List(true) {
			if in.GetRuntimeId() == runtimeID && !instances.Terminal(in.GetState()) {
				users = append(users, "instance:"+in.GetName())
			}
		}
	}
	return users
}

// loopbackDaemonBaseURL returns the local loopback HTTP(S) base URL where the daemon's
// /_runtime/* bridge endpoints are reachable by child processes.
func (d *Daemon) loopbackDaemonBaseURL() string {
	addr := cmp.Or(d.addr, d.Config.GetListen())
	if addr == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	scheme := "http"
	if d.secure {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(host, port))
}

// mintCustomRuntimeEnv mints an ephemeral scoped NEBU_RUNTIME_TOKEN and NEBU_* bridge URLs
// for a custom runtime instance, inheriting tool server grants from its slot or route profile.
func (d *Daemon) mintCustomRuntimeEnv(_ context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec) (map[string]string, func()) {
	if d.Gateway == nil || spec == nil || spec.GetInject() == nil {
		return nil, nil
	}
	baseURL := d.loopbackDaemonBaseURL()
	if baseURL == "" {
		return nil, nil
	}
	var (
		toolServers   []string
		mutatingTools bool
	)
	if profile := rec.GetRequest().GetRouteProfile(); profile != nil {
		toolServers = append(toolServers, profile.GetToolServers()...)
		mutatingTools = profile.GetMutatingTools()
	}
	if len(toolServers) == 0 && rec.GetSlotId() != "" && d.Slots != nil {
		if sl, _, err := d.Slots.Get(rec.GetSlotId()); err == nil {
			if p := sl.GetProfile(); p != nil {
				toolServers = append(toolServers, p.GetToolServers()...)
				mutatingTools = p.GetMutatingTools()
			}
		}
	}
	return d.Gateway.MintRuntimeEnv(rec, spec, baseURL, toolServers, mutatingTools)
}

// onCustomReady registers dynamic HTTP/host/path/L4 exposures in the gateway and bridges
// discovered MCP, OpenAPI, and declarative operations into a live virtual "route:<name>" tool server.
func (d *Daemon) onCustomReady(ctx context.Context, rec *v1.Instance, spec *v1.CustomRuntimeSpec, ports map[string]int) ([]*v1.CustomExposureStatus, []*v1.CustomOperationInfo, error) {
	var (
		exposures []*v1.CustomExposureStatus
		err       error
	)
	if d.Gateway != nil {
		exposures, err = d.Gateway.RegisterCustom(ctx, rec, spec, ports)
		if err != nil {
			return nil, nil, err
		}
	}
	stateDir := ""
	if d.Custom != nil {
		stateDir = d.Custom.SlotStateDir(cmp.Or(rec.GetSlotId(), rec.GetName(), rec.GetId()))
	}
	rs, ops, derr := tools.DiscoverCustomInterface(ctx, tools.RouteDiscoveryOptions{
		RouteName:  rec.GetName(),
		InstanceID: rec.GetId(),
		Spec:       spec,
		Ports:      ports,
		StateDir:   stateDir,
		SendStdin:  d.Instances.SendStdin,
	})
	if derr != nil && d.Log != nil {
		d.Log.Warn("custom interface discovery failed", "instance", rec.GetName(), "err", derr)
	}
	if old, loaded := d.customTools.LoadAndDelete(rec.GetId()); loaded && d.Tools != nil {
		d.Tools.UnregisterDynamic(old.(string))
	}
	if rs != nil && d.Tools != nil {
		d.Tools.RegisterDynamic(rs.Name(), rs)
		d.customTools.Store(rec.GetId(), rs.Name())
		if d.Log != nil {
			d.Log.Info("custom route tool server registered", "server", rs.Name(), "tools", len(rs.Tools()))
		}
	}
	return exposures, ops, nil
}

// onCustomStop removes dynamic gateway exposures and virtual route tool servers for an instance.
func (d *Daemon) onCustomStop(instanceID string) {
	if d.Gateway != nil {
		d.Gateway.UnregisterCustom(instanceID)
	}
	if v, ok := d.customTools.LoadAndDelete(instanceID); ok && d.Tools != nil {
		name := strings.TrimSpace(v.(string))
		if name != "" {
			d.Tools.UnregisterDynamic(name)
		}
	}
}
