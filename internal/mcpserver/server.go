// Package mcpserver offers models, runtimes, builds, pools, routes, objectives, scheduler configs, traces, mesh and tools to MCP clients
package mcpserver

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/custom"
	"github.com/lotekrelay/nebu/internal/doctor"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/inspect"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/pull"
	"github.com/lotekrelay/nebu/internal/rpc/services"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/perf"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Everything the server answers with
type Deps struct {
	Host       *host.Prober
	Doctor     *doctor.Doctor
	Sources    *sources.Manager
	Inspector  *inspect.Inspector
	Formats    *formats.Registry
	Runtimes   *runtimes.Registry
	Custom     *custom.Manager
	Store      *store.Store
	Puller     *pull.Puller
	Tasks      *tasks.Manager
	Installs   *installs.Manager
	Instances  *instances.Manager
	Slots      *slots.Manager
	Benchmarks *bench.Manager
	Pools      *pools.Manager
	Gateway    *gateway.Gateway
	Mesh       *mesh.Manager
	Formations *formations.Manager
	Perf       *perf.Table
	Guard      *auth.Guard
	// The provider credentials callers keep, signing what a tool reaches of provider sources for whoever calls it
	Credentials *auth.Credentials
	Tools       *tools.Registry
	// The voices each account keeps, none on a server that speaks through routes alone
	Voices  *voices.Manager
	Events  *events.Bus
	Version string
	Log     *slog.Logger
}

// The services the tools wrap, called in process
type nebu struct {
	d          Deps
	host       *services.HostService
	sources    *services.SourceService
	runtimes   *services.RuntimeService
	custom     *services.CustomRuntimeService
	builds     *services.BuildService
	store      *services.StoreService
	instance   *services.InstanceService
	estimate   *services.EstimateService
	slots      *services.SlotService
	benchmarks *services.BenchmarkService
	gateway    *services.GatewayService
	imports    *services.PoolImportService
	tasks      *services.TaskService
	mesh       *services.MeshService
	tools      *services.ToolService
	voices     *services.VoiceService
	// Each runtime's param defaults by name, kept from the first plan trimmed for it
	defaults sync.Map
}

// What every MCP client is told at initialize about using nebu's tools
//
//go:embed instructions.md
var instructions string

// The streamable HTTP handler of nebu's MCP server, one server for every session
func Handler(d Deps) http.Handler { return streamable(New(d), d.Guard.Enabled(), d.Log) }

// Serves one server over streamable HTTP, refusing loopback requests naming another host unless every request has already shown a credential
func streamable(server *mcp.Server, credentialed bool, log *slog.Logger) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Logger: log, DisableLocalhostProtection: credentialed})
}

// Builds the server with every tool and resource
func New(d Deps) *mcp.Server {
	n := &nebu{
		d:          d,
		host:       services.NewHostService(d.Host, d.Doctor, nil, d.Store),
		sources:    services.NewSourceService(d.Sources, d.Inspector, d.Formats, d.Runtimes),
		runtimes:   services.NewRuntimeService(d.Runtimes, d.Host, d.Installs, d.Formats),
		custom:     services.NewCustomRuntimeService(d.Custom, d.Slots, d.Gateway),
		builds:     services.NewBuildService(d.Installs),
		store:      services.NewStoreService(d.Store, d.Puller, d.Events, d.Formations.PullTo, d.Runtimes),
		instance:   services.NewInstanceService(d.Instances),
		estimate:   services.NewEstimateService(d.Inspector),
		slots:      services.NewSlotService(d.Slots),
		benchmarks: services.NewBenchmarkService(d.Benchmarks),
		gateway:    services.NewGatewayService(d.Gateway, d.Pools, d.Guard),
		imports:    services.NewPoolImportService(d.Mesh, d.Events),
		tasks:      services.NewTaskService(d.Tasks),
		mesh:       services.NewMeshService(d.Mesh, d.Formations, d.Puller, d.Tasks, d.Store, d.Perf, d.Instances, d.Guard),
		tools:      services.NewToolService(d.Tools, d.Mesh, d.Log),
		voices:     services.NewVoiceService(d.Voices, d.Gateway, d.Guard),
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "nebu", Title: "Nebu", Version: d.Version, Description: "Model weights, inference runtimes, routes, and the mesh they run on"}, &mcp.ServerOptions{
		Instructions: instructions,
		Logger:       d.Log,
	})
	// The services are called in process, past the interceptor that signs calls over the API, so each is signed here
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if extra := req.GetExtra(); hasHeaders(extra) {
				ctx = d.Credentials.SignCaller(ctx, d.Guard, extra.Header)
			} else if id, ok := IdentityFrom(ctx); ok {
				ctx = d.Credentials.Sign(ctx, auth.CredentialOwner(id))
			} else if extra != nil {
				ctx = d.Credentials.SignCaller(ctx, d.Guard, extra.Header)
			}
			return next(ctx, method, req)
		}
	})
	n.addTools(s)
	n.addResources(s)
	return s
}

// The JSON of a protobuf message as every tool and resource answers it
func protoJSON(msg proto.Message) []byte {
	data, _ := protojson.MarshalOptions{UseProtoNames: true}.Marshal(sanitizeMessage(msg))
	return data
}

// A tool answering with the JSON of a protobuf message
func text(msg proto.Message) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(protoJSON(msg))}}}
}

// The error of a Connect call as the tool reports it
func unwrap(err error) error {
	if ce, ok := err.(*connect.Error); ok {
		return fmt.Errorf("%s", ce.Message())
	}
	return err
}

type listModelsIn struct{ fullIn }

type getModelIn struct {
	modelRef
	fullIn
}

type resolveIn struct {
	repoIn
	fullIn
}

type getRuntimeIn struct {
	ID string `json:"id"`
	fullIn
}

type listInstallsIn struct {
	RuntimeID string `json:"runtime_id,omitempty"`
	fullIn
}

type inspectInstallIn struct {
	InstallID string `json:"install_id,omitempty" jsonschema:"install id to inspect; uses the newest install for runtime_id when empty"`
	RuntimeID string `json:"runtime_id,omitempty" jsonschema:"runtime id when install_id is omitted, such as llamacpp"`
	Target    string `json:"target,omitempty" jsonschema:"binary target to inspect, such as server, bench, rpc, fit, or cli (default server)"`
	Query     string `json:"query,omitempty" jsonschema:"allowlisted read-only query: capabilities (default, no subprocess), help, version, list_devices, or list_loaders"`
	fullIn
}

type searchModelsIn struct {
	Query    string `json:"query" jsonschema:"what to search for"`
	SourceID string `json:"source_id,omitempty" jsonschema:"source to search"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max results (default 20)"`
}

type modelRef struct {
	SourceID string `json:"source_id" jsonschema:"model source, such as huggingface"`
	Repo     string `json:"repo" jsonschema:"repository, such as Qwen/Qwen3-8B"`
	Group    string `json:"group,omitempty" jsonschema:"weight group in the repo"`
}

type repoIn struct {
	SourceID string `json:"source_id" jsonschema:"model source, such as huggingface"`
	Repo     string `json:"repo" jsonschema:"repository, such as Qwen/Qwen3-8B"`
	Revision string `json:"revision,omitempty" jsonschema:"branch, tag, or commit"`
}

type inspectModelIn struct {
	repoIn
	Groups     []string          `json:"groups,omitempty" jsonschema:"weight groups to plan"`
	RuntimeIDs []string          `json:"runtime_ids,omitempty" jsonschema:"runtimes to plan on"`
	Contexts   []uint32          `json:"contexts,omitempty" jsonschema:"context lengths to plan at"`
	Params     map[string]string `json:"params,omitempty" jsonschema:"runtime parameters to plan with"`
	SlotID     string            `json:"slot_id,omitempty" jsonschema:"slot to plan for"`
	fullIn
}

type pullModelIn struct {
	modelRef
	Revision string   `json:"revision,omitempty"`
	NodeID   string   `json:"node_id,omitempty" jsonschema:"mesh member to pull onto"`
	Paths    []string `json:"paths,omitempty" jsonschema:"files of the repository to download on their own, such as a vision projector, each joining the group it belongs to"`
	Alone    bool     `json:"alone,omitempty" jsonschema:"download the group without the other parts its pipeline needs"`
	Slot     string   `json:"slot,omitempty" jsonschema:"the part of a pipeline the files fill, such as vae"`
	Raw      bool     `json:"raw,omitempty" jsonschema:"download repository files verbatim as format_id=raw with no weight classification or header parsing"`
}

type removeModelIn struct {
	modelRef
	Gc bool `json:"gc,omitempty" jsonschema:"also delete blobs nothing else uses"`
}

type runtimeIn struct {
	RuntimeID string `json:"runtime_id,omitempty"`
}

type installRuntimeIn struct {
	RuntimeID string            `json:"runtime_id" jsonschema:"runtime to install, such as llamacpp"`
	Method    string            `json:"method" jsonschema:"install method, such as adopt or release"`
	Settings  map[string]string `json:"settings,omitempty" jsonschema:"values for the method's fields, by field name"`
}

type runModelIn struct {
	SourceID          string            `json:"source_id,omitempty" jsonschema:"model source, such as huggingface (optional for model-less custom runtimes)"`
	Repo              string            `json:"repo,omitempty" jsonschema:"repository, such as Qwen/Qwen3-8B (optional for model-less custom runtimes)"`
	Group             string            `json:"group,omitempty" jsonschema:"weight group in the repo"`
	RuntimeID         string            `json:"runtime_id,omitempty" jsonschema:"runtime to serve with"`
	InstallID         string            `json:"install_id,omitempty" jsonschema:"install of the runtime to launch, its newest when empty"`
	Name              string            `json:"name,omitempty" jsonschema:"model name clients send"`
	SlotID            string            `json:"slot_id,omitempty" jsonschema:"slot to run in"`
	Params            map[string]string `json:"params,omitempty" jsonschema:"runtime parameters by name, such as n_ctx, and environment variables of the server process as env.NAME"`
	Args              string            `json:"args,omitempty" jsonschema:"extra arguments for the runtime's server command, split like a shell, in place of the slot's"`
	Exact             bool              `json:"exact,omitempty" jsonschema:"launch with these settings alone and none of the slot's"`
	Span              []string          `json:"span,omitempty" jsonschema:"mesh nodes or node/device ids the run may use"`
	Shape             string            `json:"shape,omitempty" jsonschema:"solo, chain, lockstep, relay, replicas, draft, or stages"`
	IdleUnloadSeconds uint32            `json:"idle_unload_seconds,omitempty" jsonschema:"seconds without requests after which the model unloads, never when empty"`
	Snapshot          bool              `json:"snapshot,omitempty" jsonschema:"snapshot the process once ready, so later launches of the same run restore it instead of starting cold"`
}

// The run request a tool call describes
func (in runModelIn) request() (*v1.RunRequest, error) {
	shape, err := shapeOf(in.Shape)
	if err != nil {
		return nil, err
	}
	return &v1.RunRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group, RuntimeId: in.RuntimeID, InstallId: in.InstallID, Name: in.Name, SlotId: in.SlotID, Params: in.Params, Args: in.Args, Exact: in.Exact, Span: in.Span, Shape: shape, IdleUnloadSeconds: in.IdleUnloadSeconds, Snapshot: in.Snapshot}, nil
}

type idIn struct {
	ID string `json:"id"`
}

type swapSlotIn struct {
	SlotID     string            `json:"slot_id" jsonschema:"slot id or name"`
	SourceID   string            `json:"source_id,omitempty" jsonschema:"model source, the slot's own model when no repo is named"`
	Repo       string            `json:"repo,omitempty" jsonschema:"repository to put in the slot, the model it holds when empty"`
	Group      string            `json:"group,omitempty" jsonschema:"weight group in the repo"`
	RuntimeID  string            `json:"runtime_id,omitempty"`
	InstallID  string            `json:"install_id,omitempty" jsonschema:"install of the runtime to launch, the slot's when empty"`
	Params     map[string]string `json:"params,omitempty" jsonschema:"runtime parameters by name, and environment variables of the server process as env.NAME"`
	Args       string            `json:"args,omitempty" jsonschema:"extra arguments for the runtime's server command, in place of the slot's"`
	DrainFirst bool              `json:"drain_first,omitempty" jsonschema:"finish in-flight requests before stopping the current model"`
}

type nameIn struct {
	Name string `json:"name"`
}

type listTracesIn struct {
	Route string `json:"route,omitempty"`
	Limit int    `json:"limit,omitempty" jsonschema:"max traces (default 50)"`
}

type hostProfileIn struct {
	Refresh bool     `json:"refresh,omitempty" jsonschema:"probe the host again instead of using the last probe, for the memory free right now"`
	Fields  []string `json:"fields,omitempty" jsonschema:"optional top-level sections to return (devices, pools, storage, facts, probes, processes, numa, memory, gpu_topology, telemetry); omitted returns all sections"`
	fullIn
}

type emptyIn struct{}

type listTasksIn struct {
	ActiveOnly bool `json:"active_only,omitempty"`
}

type getTaskIn struct {
	ID   string `json:"id"`
	Tail uint32 `json:"tail,omitempty" jsonschema:"lines from the end of the log (default 200)"`
	fullIn
}

type formationIn struct {
	modelRef
	RuntimeID string            `json:"runtime_id,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
	Span      []string          `json:"span,omitempty" jsonschema:"mesh nodes or node/device ids the formation may use"`
	Shape     string            `json:"shape,omitempty" jsonschema:"chain, lockstep, relay, replicas, draft, or stages"`
}

type listFormationsIn struct {
	RunningOnly bool `json:"running_only,omitempty"`
}

type imageIn struct {
	Model  string `json:"model" jsonschema:"image route name"`
	Prompt string `json:"prompt"`
	Size   string `json:"size,omitempty" jsonschema:"WIDTHxHEIGHT"`
	N      int    `json:"n,omitempty" jsonschema:"number of images (default 1)"`
}

type listToolServersIn struct {
	Mesh bool `json:"mesh,omitempty" jsonschema:"include every mesh member's servers"`
	fullIn
}

type callToolIn struct {
	Name      string         `json:"name" jsonschema:"tool name as listed by list_tool_servers, such as web_search or github__get_file_contents"`
	Arguments map[string]any `json:"arguments,omitempty" jsonschema:"JSON object of arguments matching the tool's input schema"`
	NodeID    string         `json:"node_id,omitempty"`
}

// Adds every tool, each one a call of the service behind the API
func (n *nebu) addTools(s *mcp.Server) {
	ro := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(s, &mcp.Tool{Name: "list_models", Description: "Lists stored models with formats, sizes, architectures and file paths", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in listModelsIn) (*mcp.CallToolResult, any, error) {
		r, err := n.store.ListModels(ctx, connect.NewRequest(&v1.ListModelsRequest{}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_model", Description: "Returns a stored model with its files and header metadata. Set full to include tensor groups for each layer.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in getModelIn) (*mcp.CallToolResult, any, error) {
		r, err := n.store.GetModel(ctx, connect.NewRequest(&v1.GetModelRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "search_models", Description: "Searches the model sources, such as Hugging Face, for repositories to pull", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchModelsIn) (*mcp.CallToolResult, any, error) {
		limit := uint32(in.Limit)
		if limit == 0 {
			limit = 20
		}
		r, err := n.sources.Search(ctx, connect.NewRequest(&v1.SearchRequest{Query: in.Query, SourceId: in.SourceID, Limit: limit}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_model_card", Description: "Gets a repository's model card, tags, license, and README", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoIn) (*mcp.CallToolResult, any, error) {
		r, err := n.sources.GetModelCard(ctx, connect.NewRequest(&v1.GetModelCardRequest{SourceId: in.SourceID, Repo: in.Repo, Revision: in.Revision}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "resolve_model", Description: "Lists a repository's weight groups with their formats and sizes", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in resolveIn) (*mcp.CallToolResult, any, error) {
		r, err := n.sources.Resolve(ctx, connect.NewRequest(&v1.ResolveRequest{SourceId: in.SourceID, Repo: in.Repo, Revision: in.Revision}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "inspect_model", Description: "Estimates which repository weight groups fit in host memory for each runtime and context length. Estimates use file headers. Actual memory use is measured after launch.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in inspectModelIn) (*mcp.CallToolResult, any, error) {
		r, err := n.estimate.Inspect(ctx, connect.NewRequest(&v1.InspectRequest{SourceId: in.SourceID, Repo: in.Repo, Revision: in.Revision, Groups: in.Groups, RuntimeIds: in.RuntimeIDs, Contexts: in.Contexts, Params: in.Params, SlotId: in.SlotID}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "pull_model", Description: "Downloads a model (or raw repository artifacts when raw=true) and returns its task"}, func(ctx context.Context, _ *mcp.CallToolRequest, in pullModelIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.PullRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group, Revision: in.Revision, NodeId: in.NodeID, Paths: in.Paths, Alone: in.Alone, Slot: in.Slot, Raw: in.Raw})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.store.Pull(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "remove_model", Description: "Removes a stored model", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)}}, func(ctx context.Context, _ *mcp.CallToolRequest, in removeModelIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.RemoveModelRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group, Gc: in.Gc})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.store.RemoveModel(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_runtimes", Description: "Lists runtimes with host compatibility, missing requirements and installation methods", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in fullIn) (*mcp.CallToolResult, any, error) {
		r, err := n.runtimes.ListRuntimes(ctx, connect.NewRequest(&v1.ListRuntimesRequest{}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_runtime", Description: "Returns runtime compatibility, missing requirements and installation methods with their settings. Use list_params for launch parameters.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in getRuntimeIn) (*mcp.CallToolResult, any, error) {
		r, err := n.runtimes.GetRuntime(ctx, connect.NewRequest(&v1.GetRuntimeRequest{Id: in.ID}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_installs", Description: "Lists installed runtimes with binary paths, versions and detected capabilities", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in listInstallsIn) (*mcp.CallToolResult, any, error) {
		r, err := n.runtimes.ListInstalls(ctx, connect.NewRequest(&v1.ListInstallsRequest{RuntimeId: in.RuntimeID}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "inspect_install", Description: "Runs a read-only allowlisted diagnostic query (capabilities, help, version, list_devices, list_loaders) against an installed runtime binary without launching a model or benchmark. Returns raw stdout/stderr, exit code, persisted facts, and available targets.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in inspectInstallIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.InspectInstallRequest{
			InstallId: in.InstallID,
			RuntimeId: in.RuntimeID,
			Target:    in.Target,
			Query:     in.Query,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.runtimes.InspectInstall(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "install_runtime", Description: "Installs a runtime by one of its methods, a binary already on the host or a published build, and returns its task. To build one from source, use build_runtime"}, func(ctx context.Context, _ *mcp.CallToolRequest, in installRuntimeIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.InstallRequest{RuntimeId: in.RuntimeID, Method: in.Method, Settings: in.Settings})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.runtimes.Install(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	n.addBuildTools(s, ro)
	n.addInstanceTools(s, ro)
	n.addSpeechTools(s, ro)
	n.addCustomTools(s, ro)
	mcp.AddTool(s, &mcp.Tool{Name: "run_model", Description: "Starts a stored model and returns the instance and its startup task"}, func(ctx context.Context, _ *mcp.CallToolRequest, in runModelIn) (*mcp.CallToolResult, any, error) {
		run, err := in.request()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(run)
		if err != nil {
			return nil, nil, err
		}
		r, err := n.instance.Run(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "preview_run", Description: "Previews the launch command, resolved parameters, and memory plan without starting a model", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in runModelIn) (*mcp.CallToolResult, any, error) {
		run, err := in.request()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.PreviewRunRequest{Run: run})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.instance.PreviewRun(ctx, req)
		if err != nil {
			return n.as(false)(msgOf(r, err))
		}
		out := proto.Clone(r.Msg).(*v1.PreviewRunResponse)
		if rtID := n.previewRuntimeID(ctx, run); rtID != "" {
			n.trimPlan(out.GetPlan(), rtID)
		}
		return n.as(false)(out, nil)
	})
	mcp.AddTool(s, &mcp.Tool{Name: "stop_model", Description: "Stops a running or starting instance by id or name, which stays stopped until start_model starts it again"}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.StopInstanceRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.instance.StopInstance(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "start_model", Description: "Restarts a stopped or failed instance with the same ID, replanning for currently available memory. Returns the instance and startup task. Use relaunch_slot for instances assigned to a slot."}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.StartInstanceRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.instance.StartInstance(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_slots", Description: "Lists slots with launch settings, assigned models and states", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in fullIn) (*mcp.CallToolResult, any, error) {
		r, err := n.slots.ListSlots(ctx, connect.NewRequest(&v1.ListSlotsRequest{}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "swap_slot", Description: "Replaces the model in a slot, or relaunches the current model if repo is omitted. Returns the slot, instance and task. Supplied params and args are saved to the slot after the model starts serving."}, func(ctx context.Context, _ *mcp.CallToolRequest, in swapSlotIn) (*mcp.CallToolResult, any, error) {
		run := &v1.RunRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group, RuntimeId: in.RuntimeID, InstallId: in.InstallID, Params: in.Params, Args: in.Args}
		if run.GetRepo() == "" {
			cur, err := n.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: in.SlotID}))
			if err != nil {
				return nil, nil, unwrap(err)
			}
			held := cur.Msg.GetSlot().GetRequest()
			if held.GetRepo() == "" {
				return nil, nil, fmt.Errorf("slot %s holds no model, name the one to run", cur.Msg.GetSlot().GetName())
			}
			run.SourceId, run.Repo, run.Group = held.GetSourceId(), held.GetRepo(), held.GetGroup()
		}
		req, err := checked(&v1.SwapRequest{SlotId: in.SlotID, DrainFirst: in.DrainFirst, Run: run})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.slots.Swap(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "evict_slot", Description: "Stops the model in a slot and clears it from the slot, keeping the slot and its settings"}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.EvictSlotRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.slots.EvictSlot(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "stop_slot", Description: "Stops the model in a slot and keeps it as the slot's model, so relaunch_slot starts it again"}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.StopSlotRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.slots.StopSlot(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	n.addSlotTools(s)
	n.addBenchmarkTools(s, ro)
	mcp.AddTool(s, &mcp.Tool{Name: "list_routes", Description: "Lists served model names, route targets and tool settings", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
		r, err := n.gateway.ListRoutes(ctx, connect.NewRequest(&v1.ListRoutesRequest{}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_route", Description: "Reads one route with its rules, weighted pool targets, policy, objective and conditions", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in nameIn) (*mcp.CallToolResult, any, error) {
		r, err := n.gateway.GetRoute(ctx, connect.NewRequest(&v1.GetRouteRequest{Name: in.Name}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "put_route", Description: "Creates or replaces a route that splits a model name across weighted pools or tries them in order. On a route owned by a slot or instance, sets its policy, tools, objective, and balance"}, func(ctx context.Context, _ *mcp.CallToolRequest, in putRouteIn) (*mcp.CallToolResult, any, error) {
		spec, err := n.routeSpec(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.PutRouteRequest{Name: in.Name, Spec: spec})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.gateway.PutRoute(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "delete_route", Description: "Removes a model name the gateway serves", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)}}, func(ctx context.Context, _ *mcp.CallToolRequest, in nameIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.DeleteRouteRequest{Name: in.Name})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.gateway.DeleteRoute(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	n.addPoolTools(s, ro)
	mcp.AddTool(s, &mcp.Tool{Name: "list_traces", Description: "Lists recent gateway requests newest first, with timings, tokens, tool calls, the endpoint and pool that served each, the scheduler profile and score, queue wait, priority, objective outcome, fallbacks and request id", Annotations: ro}, func(ctx context.Context, req *mcp.CallToolRequest, in listTracesIn) (*mcp.CallToolResult, any, error) {
		limit := uint32(in.Limit)
		if limit == 0 {
			limit = 50
		}
		return n.as(false)(n.listTraces(ctx, req.Extra, in.Route, limit))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_trace", Description: "Reads one gateway request with its bodies, the tools the gateway ran, and the scheduler decision that placed it", Annotations: ro}, func(ctx context.Context, req *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		return n.as(false)(n.getTrace(ctx, req.Extra, in.ID))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "host_profile", Description: "Reads the host's devices, memory pools, NUMA topology, physical memory subsystem, GPU PCIe topology, telemetry capabilities, storage, and active device processes. Compact by default (compressed CPU ranges, summary counts); pass fields to select specific sections or full=true for complete CPU ID arrays, DIMMs, and probes.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in hostProfileIn) (*mcp.CallToolResult, any, error) {
		r, err := n.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{
			Refresh: in.Refresh,
			Compact: !in.Full,
			Fields:  in.Fields,
		}))
		// GetProfile already applies compaction while preserving explicitly requested fields (such as "probes").
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "doctor", Description: "Probes the host and checks its dependencies. Returns a task whose log lists each check"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
		r, err := n.host.Doctor(ctx, connect.NewRequest(&v1.DoctorRequest{}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_tasks", Description: "Lists long running tasks, such as pulls, installs, and launches", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in listTasksIn) (*mcp.CallToolResult, any, error) {
		r, err := n.tasks.ListTasks(ctx, connect.NewRequest(&v1.ListTasksRequest{ActiveOnly: in.ActiveOnly}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_task", Description: "Returns a task with its state, progress, error and log tail. Set full to include the entire log.", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in getTaskIn) (*mcp.CallToolResult, any, error) {
		r, err := n.tasks.GetTask(ctx, connect.NewRequest(&v1.GetTaskRequest{Id: in.ID}))
		tail := int(in.Tail)
		if tail == 0 && !in.Full {
			tail = tailDefault
		}
		if err == nil && tail > 0 && len(r.Msg.GetLogs()) > tail {
			r.Msg.Logs = r.Msg.GetLogs()[len(r.Msg.GetLogs())-tail:]
		}
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "cancel_task", Description: "Cancels a running task"}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.CancelTaskRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.tasks.CancelTask(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "mesh_status", Description: "Reads this node's mesh, nearby nodes, and pending admissions", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
		r, err := n.mesh.GetMesh(ctx, connect.NewRequest(&v1.GetMeshRequest{}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_nodes", Description: "Lists the mesh members with their devices, links, and stored models", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyIn) (*mcp.CallToolResult, any, error) {
		r, err := n.mesh.ListNodes(ctx, connect.NewRequest(&v1.ListNodesRequest{}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "plan_formation", Description: "Plans how a model would run across mesh members and returns every candidate", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in formationIn) (*mcp.CallToolResult, any, error) {
		run, err := formationRun(in)
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.PlanFormationRequest{Run: run})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.mesh.PlanFormation(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "run_formation", Description: "Plans and launches a model across mesh members and returns the formation and its task"}, func(ctx context.Context, _ *mcp.CallToolRequest, in formationIn) (*mcp.CallToolResult, any, error) {
		run, err := formationRun(in)
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(&v1.RunFormationRequest{Run: run})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.mesh.RunFormation(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "stop_formation", Description: "Stops a formation on every member"}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.StopFormationRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.mesh.StopFormation(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_formations", Description: "Lists formations, models running across mesh members", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in listFormationsIn) (*mcp.CallToolResult, any, error) {
		r, err := n.mesh.ListFormations(ctx, connect.NewRequest(&v1.ListFormationsRequest{RunningOnly: in.RunningOnly}))
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "chat", Description: "Sends a prompt to a served model. Returns the response, prompt and completion token counts, time to first token, and prompt and generation throughput. Use pad_tokens to measure long-prompt performance.", Annotations: ro}, n.chat)
	mcp.AddTool(s, &mcp.Tool{Name: "generate_image", Description: "Makes images with a diffusion model the gateway serves"}, n.image)
	mcp.AddTool(s, &mcp.Tool{Name: "list_tool_servers", Description: "Lists the configured tool servers with their states and tools", Annotations: ro}, func(ctx context.Context, _ *mcp.CallToolRequest, in listToolServersIn) (*mcp.CallToolResult, any, error) {
		r, err := n.tools.ListToolServers(ctx, connect.NewRequest(&v1.ListToolServersRequest{Mesh: in.Mesh}))
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "call_tool", Description: "Runs one tool from nebu's configured tool servers (MCP servers, web_search, or web_fetch). Pass arguments as a JSON object matching the tool's schema from list_tool_servers."}, func(ctx context.Context, _ *mcp.CallToolRequest, in callToolIn) (*mcp.CallToolResult, any, error) {
		argsJSON := "{}"
		if len(in.Arguments) > 0 {
			raw, err := json.Marshal(in.Arguments)
			if err != nil {
				return nil, nil, fmt.Errorf("encode arguments: %w", err)
			}
			argsJSON = string(raw)
		}
		req, err := checked(&v1.CallToolRequest{Name: in.Name, Arguments: argsJSON, NodeId: in.NodeID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.tools.CallTool(ctx, req)
		if err != nil {
			return nil, nil, unwrap(err)
		}
		out := &mcp.CallToolResult{IsError: r.Msg.GetFailed()}
		for _, p := range r.Msg.GetParts() {
			switch p.GetType() {
			case "image":
				data, _ := base64.StdEncoding.DecodeString(p.GetData())
				out.Content = append(out.Content, &mcp.ImageContent{MIMEType: p.GetMediaType(), Data: data})
			case "audio":
				data, _ := base64.StdEncoding.DecodeString(p.GetData())
				out.Content = append(out.Content, &mcp.AudioContent{MIMEType: p.GetMediaType(), Data: data})
			default:
				out.Content = append(out.Content, &mcp.TextContent{Text: p.GetText()})
			}
		}
		return out, nil, nil
	})
}

func ptr[T any](v T) *T { return &v }

// The shape a name stands for, auto when empty
func shapeOf(name string) (v1.Shape, error) {
	if name == "" {
		return v1.Shape_SHAPE_UNSPECIFIED, nil
	}
	if shape, ok := v1.Shape_value["SHAPE_"+strings.ToUpper(name)]; ok {
		return v1.Shape(shape), nil
	}
	return 0, fmt.Errorf("shape %q is not solo, chain, lockstep, relay, replicas, draft, or stages", name)
}

// The run request a formation tool describes
func formationRun(in formationIn) (*v1.RunRequest, error) {
	shape, err := shapeOf(in.Shape)
	if err != nil {
		return nil, err
	}
	return &v1.RunRequest{SourceId: in.SourceID, Repo: in.Repo, Group: in.Group, RuntimeId: in.RuntimeID, Params: in.Params, Span: in.Span, Shape: shape}, nil
}

// Makes images through the gateway in process as the MCP caller, answering each as image content
func (n *nebu) image(ctx context.Context, call *mcp.CallToolRequest, in imageIn) (*mcp.CallToolResult, any, error) {
	req := map[string]any{"model": in.Model, "prompt": in.Prompt, "response_format": "b64_json"}
	if in.Size != "" {
		req["size"] = in.Size
	}
	if in.N > 0 {
		req["n"] = in.N
	}
	body, _ := json.Marshal(req)
	var extra *mcp.RequestExtra
	if call != nil {
		extra = call.Extra
	}
	raw, err := n.post(ctx, extra, "/v1/images/generations", body)
	if err != nil {
		return nil, nil, err
	}
	var resp struct {
		Data []struct {
			B64JSON string `json:"b64_json"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, nil, fmt.Errorf("the gateway answered in a shape the server could not read: %w", err)
	}
	out := &mcp.CallToolResult{}
	for _, img := range resp.Data {
		data, err := base64.StdEncoding.DecodeString(img.B64JSON)
		if err != nil {
			return nil, nil, fmt.Errorf("the gateway answered an image that is not base64: %w", err)
		}
		out.Content = append(out.Content, &mcp.ImageContent{MIMEType: http.DetectContentType(data), Data: data})
	}
	if len(out.Content) == 0 {
		return nil, nil, fmt.Errorf("the gateway answered no image")
	}
	return out, nil, nil
}

// Posts to the gateway in process as the MCP caller and answers its response for the caller to read and close, its error message on failure
func (n *nebu) send(ctx context.Context, extra *mcp.RequestExtra, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.d.Gateway.LocalBase()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.gatewayClient(ctx, extra).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < http.StatusMultipleChoices {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	message := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(raw)
	if message == "" {
		message = strings.TrimSpace(string(raw))
	}
	return nil, fmt.Errorf("%s", message)
}

// Posts to the gateway in process as the MCP caller and reads the whole answer
func (n *nebu) post(ctx context.Context, extra *mcp.RequestExtra, path string, body []byte) ([]byte, error) {
	resp, err := n.send(ctx, extra, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// Adds the resources, the lists a client reads whole and traces by id
func (n *nebu) addResources(s *mcp.Server) {
	read := func(uri, name, description string, fetch func(context.Context) (proto.Message, error)) {
		s.AddResource(&mcp.Resource{URI: uri, Name: name, Description: description, MIMEType: "application/json"}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			msg, err := fetch(ctx)
			if err != nil {
				return nil, unwrap(err)
			}
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(protoJSON(msg))}}}, nil
		})
	}
	read("nebu://routes", "routes", "The model names the gateway serves", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.gateway.ListRoutes(ctx, connect.NewRequest(&v1.ListRoutesRequest{})))
	})
	read("nebu://models", "models", "The models stored on this node", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.store.ListModels(ctx, connect.NewRequest(&v1.ListModelsRequest{})))
	})
	read("nebu://instances", "instances", "Running and past model instances", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.instance.ListInstances(ctx, connect.NewRequest(&v1.ListInstancesRequest{})))
	})
	read("nebu://slots", "slots", "The slots models run in", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.slots.ListSlots(ctx, connect.NewRequest(&v1.ListSlotsRequest{})))
	})
	read("nebu://host", "host", "The host's devices, memory pools, and storage", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{})))
	})
	read("nebu://mesh", "mesh", "The mesh this node belongs to", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.mesh.GetMesh(ctx, connect.NewRequest(&v1.GetMeshRequest{})))
	})
	read("nebu://tools", "tool servers", "The tool servers Settings hold and the tools they offer", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.tools.ListToolServers(ctx, connect.NewRequest(&v1.ListToolServersRequest{})))
	})
	read("nebu://custom-runtimes", "custom runtimes", "Declarative black-box custom runtimes loaded from the drop-in directory", func(ctx context.Context) (proto.Message, error) {
		return msgOf(n.custom.ListCustomRuntimes(ctx, connect.NewRequest(&v1.ListCustomRuntimesRequest{})))
	})
	n.addPoolResources(s, read)
	n.template(s, "nebu://traces/{id}", "trace", "One gateway request with its bodies, tool calls and scheduler decision", func(ctx context.Context, req *mcp.ReadResourceRequest, id string) (proto.Message, error) {
		return n.getTrace(ctx, req.Extra, id)
	})
}
