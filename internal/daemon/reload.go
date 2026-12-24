package daemon

import (
	"context"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/lotekrelay/nebu/pkg/config"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
)

// Swaps the gateway keys and default policy to what a loaded config names, and every setting the web UI leaves unset to the config's
func (d *Daemon) Reload(cfg *v1.Config) {
	base, err := settingsBase(cfg)
	if err == nil {
		err = d.Settings.Rebase(base)
	}
	if err != nil {
		d.Log.Error("config reload refused, the running settings stay", "err", err)
		return
	}
	if changed := restartOnlyChanges(d.Config, cfg); len(changed) > 0 {
		d.Log.Warn("config reload ignored restart-required changes; restart nebu to apply them", "sections", changed)
	}
	gw := cfg.GetGateway()
	d.Gateway.Reload(gw.GetApiKeys(), gw.GetPolicy())
	d.Log.Info("config reloaded", "keys", len(gw.GetApiKeys()), "level", d.LogLevel.Level())
}

// Reports config sections that changed relative to the running daemon config but are only wired at startup.
func restartOnlyChanges(cur, next *v1.Config) []string {
	if cur == nil || next == nil {
		return nil
	}
	var out []string
	if cur.GetListen() != next.GetListen() {
		out = append(out, "listen")
	}
	if cur.GetDataDir() != next.GetDataDir() {
		out = append(out, "data_dir")
	}
	if cur.GetCacheDir() != next.GetCacheDir() {
		out = append(out, "cache_dir")
	}
	if cur.GetStoreDir() != next.GetStoreDir() {
		out = append(out, "store_dir")
	}
	if !protoSliceEqual(cur.GetSources(), next.GetSources()) {
		out = append(out, "sources")
	}
	cgw, ngw := cur.GetGateway(), next.GetGateway()
	if cgw.GetListen() != ngw.GetListen() {
		out = append(out, "gateway.listen")
	}
	if !slices.Equal(cgw.GetCorsOrigins(), ngw.GetCorsOrigins()) {
		out = append(out, "gateway.cors_origins")
	}
	if !proto.Equal(cgw.GetFlowControl(), ngw.GetFlowControl()) {
		out = append(out, "gateway.flow_control")
	}
	if !proto.Equal(cgw.GetRealtime(), ngw.GetRealtime()) {
		out = append(out, "gateway.realtime")
	}
	if cgw.GetTraceRetention() != ngw.GetTraceRetention() ||
		cgw.GetTraceBodyRetention() != ngw.GetTraceBodyRetention() ||
		cgw.GetTraceMaxBytes() != ngw.GetTraceMaxBytes() ||
		cgw.GetTraceBodyCap() != ngw.GetTraceBodyCap() ||
		cgw.GetTraceRing() != ngw.GetTraceRing() {
		out = append(out, "gateway.traces")
	}
	if cgw.GetRequestChain() != ngw.GetRequestChain() {
		out = append(out, "gateway.request_chain")
	}
	if !proto.Equal(cur.GetAuth(), next.GetAuth()) {
		out = append(out, "auth")
	}
	if !proto.Equal(cur.GetTls(), next.GetTls()) {
		out = append(out, "tls")
	}
	if !proto.Equal(cur.GetBuilds(), next.GetBuilds()) {
		out = append(out, "builds")
	}
	if !proto.Equal(cur.GetMesh(), next.GetMesh()) {
		out = append(out, "mesh")
	}
	if !proto.Equal(cur.GetTelemetry(), next.GetTelemetry()) {
		out = append(out, "telemetry")
	}
	if !proto.Equal(cur.GetMetrics(), next.GetMetrics()) {
		out = append(out, "metrics")
	}
	if !proto.Equal(cur.GetScheduler(), next.GetScheduler()) {
		out = append(out, "scheduler")
	}
	if !proto.Equal(cur.GetBenchmarks(), next.GetBenchmarks()) {
		out = append(out, "benchmarks")
	}
	return out
}

func protoSliceEqual[M proto.Message](a, b []M) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !proto.Equal(a[i], b[i]) {
			return false
		}
	}
	return true
}

// Reloads the config file on SIGHUP, on a kick, and whenever the file changes, until ctx ends
func (d *Daemon) watchConfig(ctx context.Context) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	kick := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
			case <-d.reloads:
			}
			select {
			case kick <- struct{}{}:
			default:
			}
		}
	}()
	config.Watch(ctx, d.ConfigPath, d.reloadEvery, kick, func(cfg *v1.Config, err error) {
		if err != nil {
			d.Log.Error("config reload refused, the running settings stay", "err", err)
			return
		}
		d.Reload(cfg)
	})
}
