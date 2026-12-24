// Package rpc mounts Connect handlers on an HTTP handler
package rpc

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"

	"connectrpc.com/connect"
	"connectrpc.com/grpcreflect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/bots"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/doctor"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/inspect"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/internal/morpheus"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/pull"
	"github.com/lotekrelay/nebu/internal/rpc/services"
	"github.com/lotekrelay/nebu/internal/settings"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/sso"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	"github.com/lotekrelay/nebu/pkg/perf"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/scheduling/remote"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
)

// Everything the handlers need
type Deps struct {
	Host     *host.Prober
	Doctor   *doctor.Doctor
	Settings *settings.Manager
	// Posts the sample a webhook is tested with
	Notifier services.WebhookTester
	Sources  *sources.Manager
	// Formats in priority order for search labels and UI display
	Formats    *formats.Registry
	Runtimes   *runtimes.Registry
	Custom     *custom.Manager
	Inspector  *inspect.Inspector
	Store      *store.Store
	Puller     *pull.Puller
	Tasks      *tasks.Manager
	Installs   *installs.Manager
	Instances  *instances.Manager
	Slots      *slots.Manager
	Benchmarks *bench.Manager
	// Pools, routes, objectives and scheduler configurations the gateway routes over
	Pools   *pools.Manager
	Gateway *gateway.Gateway
	Bots    *bots.Manager
	// Saved web chat conversations, one store per account
	Chats *chats.Manager
	// Daemon-managed Morpheus operator sessions
	Morpheus *morpheus.Manager
	// Voices, each account's own and the shared ones
	Voices *voices.Manager
	// Mounts /v1/ when the gateway shares the API listener
	GatewayShared bool
	// Builds the mesh listener's handler, holding the services and paths members call each other through and nothing else
	MeshSurface bool
	Events      *events.Bus
	Snapshot    services.Snapshotter
	Web         http.Handler
	// Checks every call's credential, the daemon token, a user's API token, or a browser session
	Guard *auth.Guard
	// Browser sessions, nil when auth.disabled is set
	Sessions *auth.Sessions
	// Local accounts, nil when single sign-on replaces them or auth is off
	Users *auth.Users
	// API tokens users make, nil when auth is off
	Tokens *auth.Tokens
	// Credentials callers keep for providers serving models, kept whether auth is on or off
	Credentials *auth.Credentials
	// Single sign-on, nil when auth.oidc is unset
	SSO *sso.Service
	// Built-in OAuth 2.1 authorization server for MCP clients, nil when account auth is off
	OAuth *auth.OAuth
	// Recent daemon logs streamed to the Host page
	Recent *launch.Log
	Log    *slog.Logger
	// The mesh, the conductor, and the learned tables
	Mesh       *mesh.Manager
	Formations *formations.Manager
	Perf       *perf.Table
	// Where formation stages and relay seats keep their files
	CacheDir string
	// The tool servers Settings hold
	Tools *tools.Registry
	// Nebu's own MCP server, mounted for MCP clients
	MCP http.Handler
}

// Builds the h2c handler serving every service, or on the mesh surface only what members call each other through
func NewHandler(d Deps) (http.Handler, error) {
	valid, err := newValidating()
	if err != nil {
		return nil, err
	}
	// Every call past the guard is signed with its caller's provider credentials, whichever service it reaches a provider source through
	opts := connect.WithInterceptors(logging{log: d.Log}, d.Guard.Interceptor(), d.Credentials.Interceptor(d.Guard), valid)
	mux := http.NewServeMux()
	mux.Handle(nebuv1connect.NewMeshServiceHandler(services.NewMeshService(d.Mesh, d.Formations, d.Puller, d.Tasks, d.Store, d.Perf, d.Instances, d.Guard), opts))
	mux.Handle(nebuv1connect.NewToolServiceHandler(services.NewToolService(d.Tools, d.Mesh, d.Log), opts))
	mountMesh(mux, d.Guard, d.Store, d.CacheDir)
	if d.MeshSurface {
		if d.Gateway != nil {
			d.Gateway.Mount(mux)
			mux.Handle(remote.SchedulePath, d.Gateway.ScheduleHandler())
		}
		return mux, nil
	}
	mux.Handle(nebuv1connect.NewHostServiceHandler(services.NewHostService(d.Host, d.Doctor, d.Recent, d.Store), opts))
	mux.Handle(nebuv1connect.NewSettingsServiceHandler(services.NewSettingsService(d.Settings, d.Notifier), opts))
	mux.Handle(nebuv1connect.NewSourceServiceHandler(services.NewSourceService(d.Sources, d.Inspector, d.Formats, d.Runtimes), opts))
	mux.Handle(nebuv1connect.NewRuntimeServiceHandler(services.NewRuntimeService(d.Runtimes, d.Host, d.Installs, d.Formats), opts))
	mux.Handle(nebuv1connect.NewCustomRuntimeServiceHandler(services.NewCustomRuntimeService(d.Custom, d.Slots, d.Gateway), opts))
	mux.Handle(nebuv1connect.NewInstanceServiceHandler(services.NewInstanceService(d.Instances), opts))
	mux.Handle(nebuv1connect.NewEstimateServiceHandler(services.NewEstimateService(d.Inspector), opts))
	mux.Handle(nebuv1connect.NewStoreServiceHandler(services.NewStoreService(d.Store, d.Puller, d.Events, d.Formations.PullTo, d.Runtimes), opts))
	mux.Handle(nebuv1connect.NewTaskServiceHandler(services.NewTaskService(d.Tasks), opts))
	mux.Handle(nebuv1connect.NewBuildServiceHandler(services.NewBuildService(d.Installs), opts))
	mux.Handle(nebuv1connect.NewSlotServiceHandler(services.NewSlotService(d.Slots), opts))
	mux.Handle(nebuv1connect.NewBenchmarkServiceHandler(services.NewBenchmarkService(d.Benchmarks), opts))
	mux.Handle(nebuv1connect.NewGatewayServiceHandler(services.NewGatewayService(d.Gateway, d.Pools, d.Guard), opts))
	mux.Handle(nebuv1connect.NewPoolImportServiceHandler(services.NewPoolImportService(d.Mesh, d.Events), opts))
	mux.Handle(nebuv1connect.NewEventServiceHandler(services.NewEventService(d.Events, d.Snapshot), opts))
	mux.Handle(nebuv1connect.NewBotServiceHandler(services.NewBotService(d.Bots), opts))
	mux.Handle(nebuv1connect.NewAuthServiceHandler(services.NewAuthService(d.Users, d.Tokens, d.Credentials, d.Guard), opts))
	// A nil gateway stays a nil interface, so the chat service knows it has no video store or trace recorder to reach
	var videos services.Videos
	var traces services.Traces
	if d.Gateway != nil {
		videos = d.Gateway
		if t := d.Gateway.Traces(); t != nil {
			traces = t
		}
	}
	mux.Handle(nebuv1connect.NewChatServiceHandler(services.NewChatService(d.Chats, d.Guard, videos, traces), opts))
	mux.Handle(nebuv1connect.NewMorpheusServiceHandler(services.NewMorpheusService(d.Morpheus, d.Guard), opts))
	mux.Handle(nebuv1connect.NewVoiceServiceHandler(services.NewVoiceService(d.Voices, d.Gateway, d.Guard), opts))
	reflector := grpcreflect.NewStaticReflector(
		nebuv1connect.HostServiceName,
		nebuv1connect.SettingsServiceName,
		nebuv1connect.SourceServiceName,
		nebuv1connect.RuntimeServiceName,
		nebuv1connect.CustomRuntimeServiceName,
		nebuv1connect.EstimateServiceName,
		nebuv1connect.StoreServiceName,
		nebuv1connect.TaskServiceName,
		nebuv1connect.InstanceServiceName,
		nebuv1connect.BuildServiceName,
		nebuv1connect.SlotServiceName,
		nebuv1connect.BenchmarkServiceName,
		nebuv1connect.GatewayServiceName,
		nebuv1connect.EventServiceName,
		nebuv1connect.BotServiceName,
		nebuv1connect.AuthServiceName,
		nebuv1connect.ChatServiceName,
		nebuv1connect.MorpheusServiceName,
		nebuv1connect.VoiceServiceName,
		nebuv1connect.MeshServiceName,
		nebuv1connect.ToolServiceName,
		nebuv1connect.PoolImportServiceName,
	)
	reflectV1, reflectV1Handler := grpcreflect.NewHandlerV1(reflector)
	mux.Handle(reflectV1, &credentialed{guard: d.Guard, scope: v1.Scope_SCOPE_READ, next: reflectV1Handler})
	reflectAlpha, reflectAlphaHandler := grpcreflect.NewHandlerV1Alpha(reflector)
	mux.Handle(reflectAlpha, &credentialed{guard: d.Guard, scope: v1.Scope_SCOPE_READ, next: reflectAlphaHandler})
	mux.Handle(filesPath, &files{inspector: d.Inspector, auth: d.Guard, credentials: d.Credentials, log: d.Log})
	entry := auth.Options{Sessions: d.Sessions, Users: d.Users, Log: d.Log}
	if d.SSO != nil {
		entry.SSO, entry.SSOHandler = d.SSO.Name(), sso.Handler(d.SSO)
	}
	mux.Handle(auth.BasePath, auth.Handler(entry))
	if d.OAuth != nil {
		d.OAuth.Mount(mux)
	}
	if d.MCP != nil {
		mux.Handle(mcpPath, &credentialed{guard: d.Guard, scope: v1.Scope_SCOPE_OPERATE, oauth: d.OAuth, next: d.MCP})
	}
	switch {
	case d.Gateway != nil && d.GatewayShared:
		d.Gateway.Mount(mux)
	case d.Gateway != nil:
		d.Gateway.MountHealth(mux)
		mux.Handle("/_runtime/", d.Gateway.RuntimeBridgeHandler())
		fallthrough
	default:
		// Prevent gateway paths from reaching the SPA fallback
		for _, path := range []string{"/v1/", "/api/", "/health"} {
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "the gateway listens on its own address, see nebu gateway", http.StatusNotFound)
			})
		}
	}
	if d.Web != nil {
		mux.Handle("/", d.Web)
	}
	if d.Gateway != nil && d.GatewayShared {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if d.Gateway.ServeCustom(w, r) {
				return
			}
			mux.ServeHTTP(w, r)
		}), nil
	}
	return mux, nil
}

// Where MCP clients reach nebu's own tool server
const mcpPath = "/mcp"

// Serves requests carrying a credential that opens the scope and refuses the rest in JSON
type credentialed struct {
	guard *auth.Guard
	scope v1.Scope
	oauth *auth.OAuth
	next  http.Handler
}

func (c *credentialed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !c.guard.Scoped(r.Header, c.scope) {
		code, err := http.StatusUnauthorized, c.guard.Err()
		insufficient := false
		if _, ok := c.guard.Identify(r.Header); ok {
			code, err = http.StatusForbidden, fmt.Errorf("%s needs the %s scope, which this credential does not hold", r.URL.Path, auth.ScopeName(c.scope))
			insufficient = true
		}
		challenge := `Bearer realm="nebu"`
		if c.oauth != nil {
			meta := c.oauth.Origin(r) + auth.OAuthProtectedResourcePath
			scope := auth.ScopeName(c.scope)
			if insufficient {
				challenge = fmt.Sprintf(`Bearer realm="nebu", error="insufficient_scope", scope="%s", resource_metadata="%s"`, scope, meta)
			} else {
				challenge = fmt.Sprintf(`Bearer realm="nebu", resource_metadata="%s", scope="%s"`, meta, scope)
			}
		}
		w.Header().Set("WWW-Authenticate", challenge)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	c.next.ServeHTTP(w, r)
}
