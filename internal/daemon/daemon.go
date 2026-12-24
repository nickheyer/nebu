// Package daemon wires every manager and serves the API, gateway and metrics listeners
package daemon

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/bots"
	"github.com/lotekrelay/nebu/internal/calibrate"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/doctor"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/inspect"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mcpserver"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/internal/morpheus"
	"github.com/lotekrelay/nebu/internal/notify"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/pull"
	"github.com/lotekrelay/nebu/internal/rpc"
	"github.com/lotekrelay/nebu/internal/settings"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/sso"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/cache"
	"github.com/lotekrelay/nebu/pkg/datalayer/scrape"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/flowcontrol"
	"github.com/lotekrelay/nebu/pkg/formats"
	formatsall "github.com/lotekrelay/nebu/pkg/formats/all"
	"github.com/lotekrelay/nebu/pkg/health"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	"github.com/lotekrelay/nebu/pkg/metrics"
	"github.com/lotekrelay/nebu/pkg/perf"
	"github.com/lotekrelay/nebu/pkg/precision"
	"github.com/lotekrelay/nebu/pkg/probes"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"github.com/lotekrelay/nebu/pkg/transfer"
	web "github.com/lotekrelay/nebu/web/nebu"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Daemon version, supplied by CLI build info
var Version = "dev"

const (
	profileTTL        = 30 * time.Second
	liveProbeInterval = 5 * time.Second
	shutdownTimeout   = 10 * time.Second
	readHeaderTimeout = 10 * time.Second
	// How long a kept alive connection may sit between requests before it is closed
	idleTimeout = 2 * time.Minute
	// Seals single sign-on cookies, kept in the data directory
	sessionKeyFile = "session.key"
	// The service name spans are exported under
	serviceName = "nebu"
	// How often queued gateway requests are placed again without a release, and the longest wait for a sample before admission
	flowTick = 50 * time.Millisecond
	// Samples of an endpoint with requests on it per staleness window, so three failures in a row leave it stale
	workingSamples = 4
	// Waits refused clients are told to take, shed by policy and with no ready endpoint
	retryShed        = time.Second
	retryUnavailable = 5 * time.Second
	// Time between gateway gauge mirrors and gRPC health probes
	gatewayInterval = 5 * time.Second
	// How often the config file is checked for a change
	reloadInterval = 2 * time.Second
)

// Daemon managers and API handler
type Daemon struct {
	Config     *v1.Config
	DB         *db.DB
	Host       *host.Prober
	Settings   *settings.Manager
	Sources    *sources.Manager
	Inspector  *inspect.Inspector
	Doctor     *doctor.Doctor
	Store      *store.Store
	Tasks      *tasks.Manager
	Puller     *pull.Puller
	Custom     *custom.Manager
	Installs   *installs.Manager
	Instances  *instances.Manager
	Slots      *slots.Manager
	Benchmarks *bench.Manager
	Notifier   *notify.Notifier
	// Pools, routes, objectives and scheduler configurations every owner publishes into
	Pools   *pools.Manager
	Gateway *gateway.Gateway
	// Prometheus families, liveness and readiness checks, and the tracer provider
	Metrics   *metrics.Registry
	Health    *health.Registry
	Telemetry *telemetry.Provider
	Bots      *bots.Manager
	// Saved web chat conversations
	Chats *chats.Manager
	// Daemon-managed Morpheus operator sessions
	Morpheus *morpheus.Manager
	// Voices, each account's own and the ones shared with everyone
	Voices *voices.Manager
	// Browser sessions, nil when auth.disabled is set
	Sessions *auth.Sessions
	// Local accounts, nil when single sign-on replaces them or auth is off
	Users *auth.Users
	// API tokens users make, nil when auth is off
	Tokens *auth.Tokens
	// Credentials callers keep for providers serving models
	Credentials *auth.Credentials
	// Checks every API and gateway request's credential
	Guard *auth.Guard
	// Single sign-on, nil when auth.oidc is unset
	SSO *sso.Service
	// Built-in OAuth 2.1 authorization server for MCP clients, nil when auth.disabled is set
	OAuth *auth.OAuth
	// The tool servers Settings hold, run for models by the gateway
	Tools *tools.Registry
	// The mesh this node belongs to, the conductor of formations, and the numbers they learn
	Mesh       *mesh.Manager
	Formations *formations.Manager
	Perf       *perf.Table
	Log        *slog.Logger
	// The level every log line is filtered by, set again on each config reload
	LogLevel *slog.LevelVar
	// The config file a reload reads, the search path when empty
	ConfigPath string
	// Kicks a reload the way SIGHUP does, and how often the file is polled for a change
	reloads     chan struct{}
	reloadEvery time.Duration

	tls      *tls.Config
	handler  http.Handler
	registry *prometheus.Registry
	// Flushes and stops the span exporters
	stopTelemetry func(context.Context) error
	cancel        context.CancelFunc
	closeOnce     sync.Once
	drainOnce     sync.Once
	// The notifier, host watch, descriptor refresh and gateway loops, waited for on close
	background sync.WaitGroup
	// Dynamic "route:<name>" virtual tool server names registered per custom instance ID
	customTools sync.Map
	base        context.Context
	addr       string
	secure     bool
}

// Builds every manager from config in dependency order, nothing started until Serve
func New(cfg *v1.Config, log *slog.Logger, level *slog.LevelVar, recent *launch.Log) (d *Daemon, err error) {
	for _, dir := range []string{cfg.GetDataDir(), cfg.GetCacheDir(), cfg.GetStoreDir()} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	base, cancel := context.WithCancel(context.Background())
	d = &Daemon{Config: cfg, Log: log, LogLevel: level, cancel: cancel, base: base, reloads: make(chan struct{}, 1), reloadEvery: reloadInterval}
	defer func() {
		if err != nil {
			d.abandon()
		}
	}()
	probeOpts := probes.Options{
		PerfBin:      cfg.GetBenchmarks().GetPerfBin(),
		NvidiaSMIBin: cfg.GetBenchmarks().GetNvidiaSmiBin(),
	}
	prober := host.New(probes.AllWithOptions(probeOpts), []host.Use{{Role: "store", Path: cfg.GetStoreDir()}, {Role: "data", Path: cfg.GetDataDir()}, {Role: "cache", Path: cfg.GetCacheDir()}}, profileTTL)
	d.Host = prober
	fmts, err := formatsall.Registry()
	if err != nil {
		return nil, err
	}
	families, err := archs.New(archs.All())
	if err != nil {
		return nil, err
	}
	builder := &descriptor.Builder{Formats: fmts, Archs: families, Scale: precision.Bits{}}
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		return nil, err
	}
	builder.ArchKinds = rts.ArchKinds()
	recipeBook, err := build.New(recipes.All())
	if err != nil {
		return nil, err
	}
	for _, rt := range rts.List() {
		for _, id := range runtimes.RecipeIDs(rt) {
			rc, err := recipeBook.Get(id)
			if err != nil {
				return nil, fmt.Errorf("runtime %s: %w", rt.ID(), err)
			}
			if rc.RuntimeID() != rt.ID() {
				return nil, fmt.Errorf("runtime %s: recipe %s builds %s", rt.ID(), id, rc.RuntimeID())
			}
		}
	}
	cacheStore, err := cache.Open(cfg.GetCacheDir())
	if err != nil {
		return nil, err
	}
	blobStore, err := store.Open(cfg.GetStoreDir())
	if err != nil {
		return nil, err
	}
	blobStore.MaxBytes.Store(cfg.GetStore().GetMaxBytes())
	d.Store = blobStore
	tr := cfg.GetTransfer()
	fetcher := transfer.New(int(tr.GetWorkers()), int64(tr.GetChunkBytes()), int(tr.GetRetries()), log)
	if fetcher.Schedule, err = transfer.NewSchedule(tr.GetMaxBytesPerSecond(), tr.GetWindows()); err != nil {
		return nil, fmt.Errorf("transfer windows: %w", err)
	}
	if d.DB, err = db.Open(filepath.Join(cfg.GetDataDir(), "nebu.db")); err != nil {
		return nil, err
	}
	// What the content store keeps through a sweep beside the models: every chat's files and every voice's clip
	blobStore.Refs = func() ([]string, error) {
		files, err := d.DB.ChatFileDigests(context.Background())
		if err != nil {
			return nil, err
		}
		clips, err := d.DB.VoiceDigests(context.Background())
		return append(files, clips...), err
	}
	if d.DB.Upgraded != "" {
		log.Warn("a database from before the atlas migrations was upgraded in place", "upgrade", d.DB.Upgraded)
	}
	if d.DB.Baselined != "" {
		log.Warn("database revisions no longer matched the migration directory", "baseline", d.DB.Baselined)
	}
	if d.DB.Backup != "" {
		log.Info("database copied aside before its pending migrations ran", "copy", d.DB.Backup)
	}
	if d.DB.Exposed != "" {
		log.Warn("the database holds credentials and is readable beyond its owner, its mode could not be set to 0600", "err", d.DB.Exposed)
	}
	for _, line := range d.DB.Drift {
		log.Warn("schema drift, the database and schema.sql disagree, run make migrate-reset", "change", line)
	}
	bus := events.New()
	d.Custom = &custom.Manager{
		Dir:          cfg.GetCustom().GetDir(),
		WatchDirs:    cfg.GetCustom().GetWatchDirs(),
		ReadOnlyDirs: cfg.GetCustom().GetReadOnlyDirs(),
		StateDir:     cfg.GetCustom().GetStateDir(),
		MaxFileBytes: cfg.GetCustom().GetMaxFileBytes(),
		Runtimes:     rts,
		Events:       bus,
		Log:          log,
	}
	if err = d.Custom.Load(context.Background()); err != nil {
		return nil, fmt.Errorf("custom runtimes: %w", err)
	}
	if err = d.openObservability(); err != nil {
		return nil, err
	}
	// Seed source rows from defaults and config, then load the registry from storage
	d.Sources = sources.NewManager(d.DB, bus, log, filepath.Join(cfg.GetCacheDir(), "sources"))
	if err = d.Sources.Load(context.Background(), cfg.GetSources()); err != nil {
		return nil, err
	}
	srcs := d.Sources.Registry
	// Publish probe results to update UI device meters
	prober.OnProbe = func(profile *v1.HostProfile) {
		bus.Publish(v1.EventKind_EVENT_KIND_HOST, v1.EventAction_EVENT_ACTION_UPDATED, profile.GetHostname(), profile)
	}
	d.Tasks = tasks.New(base, log, d.DB, bus)
	if d.tls, err = d.tlsConfig(); err != nil {
		return nil, err
	}
	d.Settings = &settings.Manager{DB: d.DB, Events: bus}
	if err = d.Settings.Load(context.Background()); err != nil {
		return nil, err
	}
	calibration, err := calibrate.Open(context.Background(), d.DB)
	if err != nil {
		return nil, err
	}
	// Use the same calibration for estimates and launches
	d.Inspector = &inspect.Inspector{
		Sources:     srcs,
		Formats:     fmts,
		Builder:     builder,
		Runtimes:    rts,
		Host:        prober,
		Cache:       cacheStore,
		Calibration: calibration,
		Contexts:    cfg.GetContexts(),
		Defaults:    d.Settings.Defaults,
		Log:         log,
		Stored:      blobStore.ListManifests,
	}
	d.Puller = &pull.Puller{Inspector: d.Inspector, Store: blobStore, Fetcher: fetcher, Tasks: d.Tasks, Events: bus}
	d.Puller.MinFree.Store(cfg.GetMinFreeBytes())
	d.Installs = &installs.Manager{
		DB:          d.DB,
		RuntimesDir: filepath.Join(cfg.GetDataDir(), "runtimes"),
		Runtimes:    rts,
		Recipes:     recipeBook,
		Engine:      &build.Engine{Root: cfg.GetBuilds().GetDir(), Jobs: int(cfg.GetBuilds().GetJobs()), Sources: srcs, Fetcher: fetcher, Log: log},
		Defaults:    cfg.GetBuilds(),
		Host:        prober,
		Tasks:       d.Tasks,
		Fetcher:     fetcher,
		Sources:     srcs,
		Events:      bus,
		Log:         log,
	}
	d.Inspector.Installed = func(runtimeID string) bool {
		list, err := d.Installs.List(context.Background(), runtimeID)
		return err == nil && len(list) > 0
	}
	// A plan is sized by the tool of the install its launch runs, the runtime's newest when it names none
	d.Inspector.Install = func(ctx context.Context, runtimeID, installID string) (*v1.Install, error) {
		if installID != "" {
			return d.Installs.Get(ctx, installID)
		}
		return d.Installs.Default(ctx, runtimeID)
	}
	if err = d.openAuth(d.DB); err != nil {
		return nil, err
	}
	// Tool servers follow Settings, and a server a route or persona attaches stays until they let go
	d.Tools = tools.New(log, bus)
	d.Tools.Apply(base, d.Settings.GetRaw().GetToolServers())
	d.Settings.OnUpdate = func(ctx context.Context, s *v1.Settings) { d.Tools.Apply(base, s.GetToolServers()) }
	nodeID, err := mesh.NodeID(context.Background(), d.DB)
	if err != nil {
		return nil, err
	}
	log.Info("node identity", "node", nodeID)
	d.Credentials = auth.NewCredentials(d.DB, srcs, log, hostID(nodeID))
	// The mesh opens after the pools, so its dialer is reached through the daemon at call time
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return d.Mesh.DialEndpoint(ctx, network, addr)
	}
	staleness := time.Duration(cfg.GetGateway().GetFlowControl().GetMetricsStalenessMs()) * time.Millisecond
	pace := scrape.Pace{Deciding: flowTick, Working: max(staleness/workingSamples, flowTick)}
	if d.Pools, err = pools.New(context.Background(), pools.Options{DB: d.DB, Events: bus, NodeID: nodeID, Log: log, Scrape: pace, Scrapes: d.Metrics, Dial: dial, SkipManagedProbe: true}); err != nil {
		return nil, err
	}
	drain := time.Duration(cfg.GetGateway().GetDrainTimeoutMs()) * time.Millisecond
	d.Instances = &instances.Manager{
		DB:           d.DB,
		Dir:          filepath.Join(cfg.GetDataDir(), "instances"),
		StateDir:     d.Custom.StateDir,
		Store:        blobStore,
		Runtimes:     rts,
		Installs:     d.Installs,
		Inspector:    d.Inspector,
		Launcher:     &launch.ProcessLauncher{Log: log},
		Tasks:        d.Tasks,
		Host:         prober,
		Calibration:  calibration,
		Registrar:    d.Pools,
		DrainTimeout: drain,
		Defaults:     d.Settings.Defaults,
		Events:       bus,
		Log:          log,
	}
	d.Slots = &slots.Manager{DB: d.DB, Instances: d.Instances, Registrar: d.Pools, Routes: d.Pools, Tasks: d.Tasks, Host: prober, Events: bus, Log: log}
	d.Custom.InUse = d.customRuntimeUsers
	if err = d.Slots.Load(context.Background()); err != nil {
		return nil, err
	}
	d.Instances.Slots = d.Slots
	d.Inspector.Constrain = d.Instances
	d.Pools.SetWaker(d.Slots)
	// Protect running models and slot relaunch targets from eviction
	d.Puller.Keep = d.keeps
	d.Notifier = &notify.Notifier{Events: bus, Log: log, Host: d.hostLabel}
	if err = d.openMesh(context.Background(), rts, calibration, bus); err != nil {
		return nil, err
	}
	// Voices are kept before the gateway opens, which speaks with them, and made through it once it has
	d.Voices = &voices.Manager{DB: d.DB, Blobs: blobStore, Log: log, Events: bus, Decode: audio.FFmpeg(), Defaults: func() *v1.VoiceDefaults { return d.Settings.Effective().GetVoice() }}
	if err = d.openGateway(rts, bus); err != nil {
		return nil, err
	}
	d.Voices.Speech = d.Gateway.VoicesSpeech()
	d.Pools.SetIndexer(d.Gateway.Index())
	d.Benchmarks = &bench.Manager{
		DB:           d.DB,
		Slots:        d.Slots,
		Instances:    d.Instances,
		Installs:     d.Installs,
		Store:        blobStore,
		Host:         prober,
		Tasks:        d.Tasks,
		Events:       bus,
		Gateway:      d.Gateway,
		Log:          log,
		NvidiaSMIBin: cfg.GetBenchmarks().GetNvidiaSmiBin(),
		PerfBin:      cfg.GetBenchmarks().GetPerfBin(),
	}
	if err = d.Benchmarks.Recover(context.Background()); err != nil {
		return nil, err
	}
	// Load bots now and connect enabled bots when serving starts
	d.Bots = bots.New(base, d.DB, d.Gateway, d.Pools, bus, log, cfg.GetDiscord().GetFfmpeg())
	d.Bots.Tools = d.Tools
	if err = d.Bots.Load(context.Background()); err != nil {
		return nil, err
	}
	d.Settings.Referenced = d.toolServerUsers
	d.Chats = &chats.Manager{DB: d.DB, Blobs: blobStore, Log: log}
	d.Doctor = &doctor.Doctor{Host: prober, Runtimes: rts, Sources: srcs, Store: blobStore, DB: d.DB, Installs: d.Installs, Tasks: d.Tasks}
	d.Doctor.MinFree.Store(cfg.GetMinFreeBytes())
	d.Instances.Probe = reprobe(prober, log)
	prober.Decorate = d.Instances.Attribute
	if err = d.openHandlers(fmts, rts, recent, bus); err != nil {
		return nil, err
	}
	// Settings saved in the web UI stand over the config file from the first request on
	settingsFloor, err := settingsBase(cfg)
	if err != nil {
		return nil, err
	}
	d.Settings.Check, d.Settings.Apply = d.checkSettings, d.applySettings
	if err = d.Settings.Rebase(settingsFloor); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	return d, nil
}

// The opaque id a provider sign-in names this host by, a version 4 UUID drawn from the node id
func hostID(nodeID string) string {
	sum := sha256.Sum256([]byte("provider sign-in host " + nodeID))
	b := sum[:16]
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Probes the host again after a runtime exits, the doctor's searches left to its own runs
func reprobe(prober *host.Prober, log *slog.Logger) func() {
	return func() {
		if _, err := prober.Profile(context.Background(), true); err != nil {
			log.Warn("host not probed again after a runtime exit", "err", err)
		}
	}
}

// Builds the metrics registry with process collectors, the health registry and the tracer provider
func (d *Daemon) openObservability() error {
	d.registry = prometheus.NewRegistry()
	for _, c := range []prometheus.Collector{collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{})} {
		if err := d.registry.Register(c); err != nil {
			return err
		}
	}
	var err error
	if d.Metrics, err = metrics.New(d.registry); err != nil {
		return err
	}
	d.Health = health.NewRegistry()
	t := d.Config.GetTelemetry()
	d.Telemetry, d.stopTelemetry, err = telemetry.Setup(context.Background(), telemetry.Config{Endpoint: t.GetEndpoint(), ServiceName: serviceName, Insecure: t.GetInsecure(), SampleRatio: t.GetSampleRatio()})
	if err != nil {
		return fmt.Errorf("telemetry: %w", err)
	}
	return nil
}

// Opens the mesh identity, the conductor, and the learned tables, wiring them to the managers that reach other members
func (d *Daemon) openMesh(ctx context.Context, rts *runtimes.Registry, calibration *calibrate.Table, bus *events.Bus) error {
	table, err := perf.Open(ctx, d.DB)
	if err != nil {
		return err
	}
	table.Log = d.Log
	d.Perf = table
	d.Mesh = &mesh.Manager{
		DB:           d.DB,
		Config:       d.Config.GetMesh(),
		Host:         d.Host,
		Installs:     d.Installs,
		Runtimes:     rts,
		Store:        d.Store,
		Perf:         table,
		Pools:        d.Pools,
		Registrar:    d.Pools,
		Settings:     d.Settings,
		Events:       bus,
		Guard:        d.Guard,
		Log:          d.Log,
		Version:      Version,
		DrainTimeout: time.Duration(d.Config.GetGateway().GetDrainTimeoutMs()) * time.Millisecond,
	}
	if err := d.Mesh.Open(ctx); err != nil {
		return err
	}
	d.Formations = &formations.Manager{
		DB:           d.DB,
		Mesh:         d.Mesh,
		Instances:    d.Instances,
		Registrar:    d.Pools,
		Tasks:        d.Tasks,
		Inspector:    d.Inspector,
		Runtimes:     rts,
		Installs:     d.Installs,
		Store:        d.Store,
		Puller:       d.Puller,
		Credentials:  d.Credentials,
		Perf:         table,
		Calibration:  calibration,
		Events:       bus,
		Log:          d.Log,
		CacheDir:     filepath.Join(d.Config.GetCacheDir(), "rpc"),
		SlotView:     d.Slots,
		DrainTimeout: time.Duration(d.Config.GetGateway().GetDrainTimeoutMs()) * time.Millisecond,
	}
	if err := d.Formations.Open(ctx); err != nil {
		return err
	}
	d.Mesh.Formations = d.Formations
	d.Slots.Formations = d.Formations
	d.Instances.Formations = d.Formations
	d.Instances.MeshPorts = d.Mesh.Ports
	d.Store.CacheDir, d.Store.KeepCache = d.Formations.CacheDir, d.Formations.Live
	d.Puller.Mesh = mesh.Source{Mesh: d.Mesh}
	d.Tools.SetPeers(d.Formations)
	return nil
}

// A flow control quota from its configured limits and window
func quotaOf(q *v1.Quota) flowcontrol.Quota {
	return flowcontrol.Quota{Tokens: int64(q.GetTokens()), Requests: int64(q.GetRequests()), Window: time.Duration(q.GetWindowMs()) * time.Millisecond}
}

// Per fairness id quotas from the configured map, nil when none is set
func quotasOf(qs map[string]*v1.Quota) map[string]flowcontrol.Quota {
	if len(qs) == 0 {
		return nil
	}
	out := make(map[string]flowcontrol.Quota, len(qs))
	for id, q := range qs {
		out[id] = quotaOf(q)
	}
	return out
}

// Builds the gateway over the pools manager and hands its counters to the managers that drain, idle and canary through it
func (d *Daemon) openGateway(rts *runtimes.Registry, bus *events.Bus) error {
	gw := d.Config.GetGateway()
	fc := gw.GetFlowControl()
	realtime := gateway.RealtimeLimits{MaxSessions: int(gw.GetRealtime().GetMaxSessions())}
	for name, into := range map[string]struct {
		text string
		to   *time.Duration
	}{"max_session": {gw.GetRealtime().GetMaxSession(), &realtime.MaxSession}, "max_buffer": {gw.GetRealtime().GetMaxBuffer(), &realtime.MaxBuffer}, "idle": {gw.GetRealtime().GetIdle(), &realtime.Idle}} {
		if into.text == "" {
			continue
		}
		d, err := time.ParseDuration(into.text)
		if err != nil || d <= 0 {
			return fmt.Errorf("gateway.realtime.%s %q must be a positive duration such as 10m", name, into.text)
		}
		*into.to = d
	}
	retention, err := time.ParseDuration(gw.GetTraceRetention())
	if err != nil || retention <= 0 {
		return fmt.Errorf("gateway.trace_retention %q must be a positive duration such as 168h", gw.GetTraceRetention())
	}
	var bodyRetention time.Duration
	if raw := strings.TrimSpace(gw.GetTraceBodyRetention()); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return fmt.Errorf("gateway.trace_body_retention %q must be a non-negative duration such as 24h or 0s", raw)
		}
		if d == 0 {
			bodyRetention = -1
		} else {
			bodyRetention = d
		}
	}
	var chain []byte
	if path := gw.GetRequestChain(); path != "" {
		if chain, err = os.ReadFile(path); err != nil {
			return fmt.Errorf("gateway.request_chain: %w", err)
		}
	}
	d.Gateway, err = gateway.New(gateway.Deps{
		Cache:       d.Inspector.Cache,
		Pools:       d.Pools,
		Resolver:    d.Pools,
		Manager:     d.Pools,
		Store:       d.Pools.Store(),
		Sampler:     d.Pools.Sampler(),
		DB:          d.DB,
		Events:      bus,
		Guard:       d.Guard,
		Tools:       d.Tools,
		Peers:       d.Formations,
		Dial:        d.Mesh.DialEndpoint,
		Runtimes:    runtimeReader{rts},
		Instances:   d.Instances,
		Credentials: d.Credentials,
		Adapters:    storeAdapters{d.Store},
		Voices:      d.Voices,
		VoiceDefaults: func() *v1.VoiceDefaults {
			return d.Settings.Effective().GetVoice()
		},
		Metrics:   d.Metrics,
		Telemetry: d.Telemetry,
		Health:    d.Health,
		Logger:    d.Log,
		Config: gateway.Config{
			Keys:         gw.GetApiKeys(),
			Origins:      gw.GetCorsOrigins(),
			Policy:       gw.GetPolicy(),
			OutputTokens: int(gw.GetDefaultOutputTokens()),
			Flow: flowcontrol.Config{
				QueueCapacity:  int(fc.GetQueueCapacity()),
				QueueTimeout:   time.Duration(fc.GetQueueTimeoutMs()) * time.Millisecond,
				SheddableBelow: int(fc.GetSheddableBelow()),
				Tick:           flowTick,
				Quota:          quotaOf(fc.GetQuota()),
				Quotas:         quotasOf(fc.GetQuotas()),
			},
			Retry:              gateway.Retry{Shed: retryShed, Unavailable: retryUnavailable},
			TraceRetention:     retention,
			TraceBodyRetention: bodyRetention,
			TraceMaxBytes:      gw.GetTraceMaxBytes(),
			TraceBodyCap:       int(gw.GetTraceBodyCap()),
			TraceRing:          int(gw.GetTraceRing()),
			Realtime:       realtime,
			Version:        Version,
			Interval:       gatewayInterval,
			SchedulerCert:  d.Config.GetTls().GetCertFile(),
			Chain:          chain,
		},
	})
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	d.Instances.InFlight, d.Instances.Dispatched = d.Gateway.InFlight, d.Gateway.Dispatched
	d.Instances.Load = instances.ScrapedLoad(d.Pools.Store(), d.Pools.Sampler(), time.Duration(fc.GetMetricsStalenessMs())*time.Millisecond)
	d.Instances.RuntimeEnv = d.mintCustomRuntimeEnv
	d.Instances.OnCustomReady = d.onCustomReady
	d.Instances.OnCustomStop = d.onCustomStop
	d.Slots.Outcomes = d.Gateway
	d.Formations.InFlight, d.Formations.Gateway = d.Gateway.InFlight, d.Gateway
	d.Mesh.InFlight = d.Gateway.InFlight
	return nil
}

// Builds the API handler, nebu's MCP server, and the handler members reach on the mesh listener
func (d *Daemon) openHandlers(fmts *formats.Registry, rts *runtimes.Registry, recent *launch.Log, bus *events.Bus) error {
	var ui http.Handler
	if !d.Config.GetWeb().GetDisabled() {
		ui = web.Handler()
	}
	deps := rpc.Deps{
		Host:       d.Host,
		Doctor:     d.Doctor,
		Settings:   d.Settings,
		Notifier:   d.Notifier,
		Sources:    d.Sources,
		Formats:    fmts,
		Runtimes:   rts,
		Custom:     d.Custom,
		Inspector:  d.Inspector,
		Store:      d.Store,
		Puller:     d.Puller,
		Tasks:      d.Tasks,
		Installs:   d.Installs,
		Instances:  d.Instances,
		Slots:      d.Slots,
		Benchmarks: d.Benchmarks,
		Pools:      d.Pools,
		Gateway:    d.Gateway,
		Bots:       d.Bots,
		Chats:      d.Chats,
		Voices:     d.Voices,
		// The gateway shares the API listener unless config gives it one
		GatewayShared: d.Config.GetGateway().GetListen() == "",
		Events:        bus,
		Snapshot:      d.snapshot,
		Web:           ui,
		Guard:         d.Guard,
		Sessions:      d.Sessions,
		Users:         d.Users,
		Tokens:        d.Tokens,
		Credentials:   d.Credentials,
		SSO:           d.SSO,
		OAuth:         d.OAuth,
		Recent:        recent,
		Log:           d.Log,
		Mesh:          d.Mesh,
		Formations:    d.Formations,
		Perf:          d.Perf,
		CacheDir:      d.Formations.CacheDir,
		Tools:         d.Tools,
	}
	mcpSrv := mcpserver.New(mcpserver.Deps{Host: d.Host, Doctor: d.Doctor, Sources: d.Sources, Inspector: d.Inspector, Formats: fmts, Runtimes: rts, Custom: d.Custom, Store: d.Store, Puller: d.Puller, Tasks: d.Tasks, Installs: d.Installs, Instances: d.Instances, Slots: d.Slots, Benchmarks: d.Benchmarks, Pools: d.Pools, Gateway: d.Gateway, Mesh: d.Mesh, Formations: d.Formations, Perf: d.Perf, Guard: d.Guard, Credentials: d.Credentials, Tools: d.Tools, Voices: d.Voices, Events: bus, Version: Version, Log: d.Log})
	deps.MCP = mcpserver.HandlerFor(mcpSrv, d.Guard.Enabled(), d.Log)
	d.Morpheus = morpheus.New(morpheus.Deps{
		DB:        d.DB,
		Events:    bus,
		Gateway:   d.Gateway,
		MCP:       mcpSrv,
		Tools:     d.Tools,
		Tasks:     d.Tasks,
		Instances: d.Instances,
		Host:      d.Host,
		Slots:     d.Slots,
		Settings:  d.Settings,
		Mesh:      d.Mesh,
		Log:       d.Log,
	})
	deps.Morpheus = d.Morpheus
	var err error
	if d.handler, err = rpc.NewHandler(deps); err != nil {
		return err
	}
	// Node traffic gets only what members call each other through, the gateway mounted whatever it listens on
	meshDeps := deps
	meshDeps.MeshSurface = true
	d.Mesh.Handler, err = rpc.NewHandler(meshDeps)
	return err
}
