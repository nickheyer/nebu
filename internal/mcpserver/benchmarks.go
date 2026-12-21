package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const defaultBenchmarkLimit = 50

type promptCaseIn struct {
	Name        string  `json:"name,omitempty" jsonschema:"label identifying this case in results and A/B comparisons"`
	System      string  `json:"system,omitempty" jsonschema:"optional system prompt"`
	Prompt      string  `json:"prompt,omitempty" jsonschema:"user prompt text; defaults to a built-in decode or prefill prompt when omitted"`
	PadTokens   uint32  `json:"pad_tokens,omitempty" jsonschema:"approximate filler tokens prepended before prompt to evaluate long-context prefill and decode"`
	MaxTokens   uint32  `json:"max_tokens,omitempty" jsonschema:"maximum completion tokens per trial (default 128)"`
	Repeats     uint32  `json:"repeats,omitempty" jsonschema:"measured trials per case, up to 100 (default 3)"`
	Warmup      uint32  `json:"warmup,omitempty" jsonschema:"unmeasured warmup trials before recording measurements, up to 20"`
	Seed        int32   `json:"seed,omitempty" jsonschema:"sampling seed; negative requests random sampling"`
	Temperature float64 `json:"temperature,omitempty" jsonschema:"sampling temperature; 0 samples greedily"`
	Concurrency uint32  `json:"concurrency,omitempty" jsonschema:"concurrent requests per trial, up to 256 (0 or 1 runs single-user latency mode)"`
}

type onlineBenchmarkIn struct {
	Target      string         `json:"target" jsonschema:"target slot ID/name, instance ID/name, or route name"`
	Direct      bool           `json:"direct,omitempty" jsonschema:"send requests directly to the instance endpoint rather than through the gateway"`
	Cases       []promptCaseIn `json:"cases,omitempty" jsonschema:"prompt cases to execute; omitted runs the default decode and prefill suite"`
	ProfilePath string         `json:"profile_path,omitempty" jsonschema:"optional relative HTTP path on the runtime server returning JSON profiler counters, such as /profile"`
}

type offlineSweepIn struct {
	SourceID     string      `json:"source_id,omitempty" jsonschema:"model source, such as huggingface"`
	Repo         string      `json:"repo,omitempty" jsonschema:"repository to sweep; inherits from slot_id when omitted"`
	Group        string      `json:"group,omitempty" jsonschema:"weight group in the repo; inherits from slot_id when omitted"`
	RuntimeID    string      `json:"runtime_id,omitempty" jsonschema:"runtime ID to benchmark (defaults to slot runtime or llamacpp)"`
	InstallID    string      `json:"install_id,omitempty" jsonschema:"install ID providing llama-bench (defaults to slot install or runtime default)"`
	SlotID       string      `json:"slot_id,omitempty" jsonschema:"slot ID or name to inherit model, install, devices, and affinity from"`
	BorrowSlot   bool        `json:"borrow_slot,omitempty" jsonschema:"when true and slot_id is running, cleanly stop the slot before sweeping and relaunch it afterward"`
	AllowBusy    bool        `json:"allow_busy,omitempty" jsonschema:"skip GPU occupancy preflight check and launch even when target GPUs hold active processes"`
	DeviceIDs    []string    `json:"device_ids,omitempty" jsonschema:"target device IDs; inherits from slot_id or uses probed host GPUs when empty"`
	Affinity     *affinityIn `json:"affinity,omitempty" jsonschema:"CPU, NUMA, and CCD/L3 cache domain affinity; inherits from slot_id when omitted"`
	PromptTokens []uint32    `json:"prompt_tokens,omitempty" jsonschema:"prompt token counts to sweep (-p)"`
	GenTokens    []uint32    `json:"gen_tokens,omitempty" jsonschema:"generation token counts to sweep (-n)"`
	DepthTokens  []uint32    `json:"depth_tokens,omitempty" jsonschema:"context depth offsets to sweep (-d)"`
	Ubatches     []uint32    `json:"ubatches,omitempty" jsonschema:"micro-batch sizes to sweep (-ub)"`
	Batches      []uint32    `json:"batches,omitempty" jsonschema:"logical batch sizes to sweep (-b)"`
	Threads      []uint32    `json:"threads,omitempty" jsonschema:"CPU thread counts to sweep (-t)"`
	CPUMoELayers []uint32    `json:"cpu_moe_layers,omitempty" jsonschema:"CPU MoE layer cutoffs to sweep (-ncmoe)"`
	GPULayers    []uint32    `json:"gpu_layers,omitempty" jsonschema:"GPU offloaded layer counts to sweep (-ngl)"`
	MoECacheMiB  []uint32    `json:"moe_cache_mib,omitempty" jsonschema:"device MoE expert cache sizes in MiB to sweep (--moe-cache-mib)"`
	Repetitions  uint32      `json:"repetitions,omitempty" jsonschema:"repetitions per sweep point (-r), up to 100"`
	FlashAttn    bool        `json:"flash_attn,omitempty" jsonschema:"enable flash attention (-fa 1)"`
	CacheTypeK   string      `json:"cache_type_k,omitempty" jsonschema:"KV cache K quantization type (-ctk)"`
	CacheTypeV   string      `json:"cache_type_v,omitempty" jsonschema:"KV cache V quantization type (-ctv)"`
	LoadMode     string      `json:"load_mode,omitempty" jsonschema:"weight loading mode: auto, none (no mmap), mmap, mlock, mmap+mlock, or dio; inherits from slot_id when empty"`
	ExtraArgs    string      `json:"extra_args,omitempty" jsonschema:"additional CLI flags appended to the benchmark command"`
}

type runBenchmarkIn struct {
	Name             string             `json:"name,omitempty" jsonschema:"optional display name for the benchmark run"`
	Tags             []string           `json:"tags,omitempty" jsonschema:"optional tags for categorizing and filtering runs (up to 16)"`
	Online           *onlineBenchmarkIn `json:"online,omitempty" jsonschema:"online prompt suite against a running slot, instance, or route (mutually exclusive with offline)"`
	Offline          *offlineSweepIn    `json:"offline,omitempty" jsonschema:"offline llama-bench parameter sweep (mutually exclusive with online)"`
	SampleGPU        bool               `json:"sample_gpu,omitempty" jsonschema:"poll GPU utilization, active-compute window stats, memory utilization, peak VRAM, power, and PCIe TX/RX throughput via NVML (falling back to nvidia-smi)"`
	SamplePerf       bool               `json:"sample_perf,omitempty" jsonschema:"collect CPU PMU counters (cycles, instructions, IPC, cache/LLC misses) via Linux perf or native perf_event_open when host permissions allow"`
	SampleIntervalMs uint32             `json:"sample_interval_ms,omitempty" jsonschema:"hardware telemetry polling interval in milliseconds (default 500, max 60000)"`
}

type listBenchmarksIn struct {
	SlotID     string `json:"slot_id,omitempty" jsonschema:"filter by slot ID"`
	InstanceID string `json:"instance_id,omitempty" jsonschema:"filter by instance ID"`
	Repo       string `json:"repo,omitempty" jsonschema:"filter by model repository"`
	Group      string `json:"group,omitempty" jsonschema:"filter by weight group"`
	InstallID  string `json:"install_id,omitempty" jsonschema:"filter by runtime install ID"`
	Kind       string `json:"kind,omitempty" jsonschema:"filter by execution kind: online or offline"`
	Query      string `json:"query,omitempty" jsonschema:"match every word against id, name, repo, group, runtime, install, or slot"`
	Cursor     string `json:"cursor,omitempty" jsonschema:"pagination cursor returned by a previous list_benchmarks call"`
	Limit      uint32 `json:"limit,omitempty" jsonschema:"maximum runs to return (default 50, max 1000)"`
	fullIn
}

type getBenchmarkIn struct {
	ID string `json:"id" jsonschema:"benchmark run ID"`
	fullIn
}

type compareBenchmarksIn struct {
	BaselineID  string `json:"baseline_id" jsonschema:"baseline benchmark run ID"`
	CandidateID string `json:"candidate_id" jsonschema:"candidate benchmark run ID"`
	fullIn
}

func benchmarkKindOf(name string) (v1.BenchmarkKind, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED, nil
	case "online", "benchmark_kind_online":
		return v1.BenchmarkKind_BENCHMARK_KIND_ONLINE, nil
	case "offline", "benchmark_kind_offline":
		return v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE, nil
	default:
		return 0, fmt.Errorf("kind %q is not online or offline", name)
	}
}

func (in runBenchmarkIn) request() (*v1.RunBenchmarkRequest, error) {
	req := &v1.RunBenchmarkRequest{
		Name: in.Name,
		Tags: in.Tags,
	}
	if in.SampleGPU || in.SamplePerf || in.SampleIntervalMs > 0 {
		req.Hardware = &v1.BenchmarkHardwareOptions{
			SampleGpu:        in.SampleGPU,
			SamplePerf:       in.SamplePerf,
			SampleIntervalMs: in.SampleIntervalMs,
		}
	}
	if in.Online != nil {
		spec := &v1.OnlineBenchmarkSpec{
			Target:      in.Online.Target,
			Direct:      in.Online.Direct,
			ProfilePath: in.Online.ProfilePath,
		}
		for _, c := range in.Online.Cases {
			spec.Cases = append(spec.Cases, &v1.BenchmarkPromptCase{
				Name:        c.Name,
				System:      c.System,
				Prompt:      c.Prompt,
				PadTokens:   c.PadTokens,
				MaxTokens:   c.MaxTokens,
				Repeats:     c.Repeats,
				Warmup:      c.Warmup,
				Seed:        c.Seed,
				Temperature: c.Temperature,
				Concurrency: c.Concurrency,
			})
		}
		req.Online = spec
	}
	if in.Offline != nil {
		aff, err := in.Offline.Affinity.apply(nil)
		if err != nil {
			return nil, err
		}
		req.Offline = &v1.OfflineSweepSpec{
			SourceId:     in.Offline.SourceID,
			Repo:         in.Offline.Repo,
			Group:        in.Offline.Group,
			RuntimeId:    in.Offline.RuntimeID,
			InstallId:    in.Offline.InstallID,
			SlotId:       in.Offline.SlotID,
			BorrowSlot:   in.Offline.BorrowSlot,
			AllowBusy:    in.Offline.AllowBusy,
			DeviceIds:    in.Offline.DeviceIDs,
			Affinity:     aff,
			PromptTokens: in.Offline.PromptTokens,
			GenTokens:    in.Offline.GenTokens,
			DepthTokens:  in.Offline.DepthTokens,
			Ubatches:     in.Offline.Ubatches,
			Batches:      in.Offline.Batches,
			Threads:      in.Offline.Threads,
			CpuMoeLayers: in.Offline.CPUMoELayers,
			GpuLayers:    in.Offline.GPULayers,
			MoeCacheMib:  in.Offline.MoECacheMiB,
			Repetitions:  in.Offline.Repetitions,
			FlashAttn:    in.Offline.FlashAttn,
			CacheTypeK:   in.Offline.CacheTypeK,
			CacheTypeV:   in.Offline.CacheTypeV,
			LoadMode:     in.Offline.LoadMode,
			ExtraArgs:    in.Offline.ExtraArgs,
		}
	}
	return req, nil
}

func filterBenchmarks(runs []*v1.BenchmarkRun, instanceID, repo, group string) []*v1.BenchmarkRun {
	if instanceID == "" && repo == "" && group == "" {
		return runs
	}
	out := make([]*v1.BenchmarkRun, 0, len(runs))
	for _, run := range runs {
		if instanceID != "" && run.GetInstanceId() != instanceID {
			continue
		}
		if repo != "" && run.GetRepo() != repo {
			continue
		}
		if group != "" && run.GetGroup() != group {
			continue
		}
		out = append(out, run)
	}
	return out
}

// addBenchmarkTools registers MCP tools for running, listing, inspecting, comparing, and deleting benchmarks.
func (n *nebu) addBenchmarkTools(s *mcp.Server, ro *mcp.ToolAnnotations) {
	destructive := &mcp.ToolAnnotations{DestructiveHint: ptr(true)}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "run_benchmark",
		Description: "Starts an online prompt suite against a running target or an offline llama-bench parameter sweep as a background task, returning the benchmark record and its task. Follow progress with get_task and inspect results with get_benchmark.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in runBenchmarkIn) (*mcp.CallToolResult, any, error) {
		msg, err := in.request()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(msg)
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.RunBenchmark(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_benchmarks",
		Description: "Lists persisted benchmark runs newest first with optional filters for slot, instance, repo, group, install, kind, or search query.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listBenchmarksIn) (*mcp.CallToolResult, any, error) {
		kind, err := benchmarkKindOf(in.Kind)
		if err != nil {
			return nil, nil, err
		}
		limit := in.Limit
		if limit == 0 {
			limit = defaultBenchmarkLimit
		}
		instanceID := strings.TrimSpace(in.InstanceID)
		repo := strings.TrimSpace(in.Repo)
		group := strings.TrimSpace(in.Group)
		postFilter := instanceID != "" || repo != "" || group != ""
		queryParts := []string{}
		if q := strings.TrimSpace(in.Query); q != "" {
			queryParts = append(queryParts, q)
		}
		if repo != "" {
			queryParts = append(queryParts, repo)
		}
		if group != "" {
			queryParts = append(queryParts, group)
		}
		reqLimit := limit
		if postFilter {
			reqLimit = 0
		}
		req, err := checked(&v1.ListBenchmarksRequest{
			SlotId:    in.SlotID,
			InstallId: in.InstallID,
			Kind:      kind,
			Query:     strings.Join(queryParts, " "),
			Cursor:    in.Cursor,
			Limit:     reqLimit,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.ListBenchmarks(ctx, req)
		if err != nil {
			return nil, nil, unwrap(err)
		}
		resp := r.Msg
		if postFilter {
			filtered := filterBenchmarks(resp.GetBenchmarks(), instanceID, repo, group)
			if len(filtered) > int(limit) {
				filtered = filtered[:limit]
			}
			resp = &v1.ListBenchmarksResponse{Benchmarks: filtered}
		}
		return n.as(in.Full)(resp, nil)
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_benchmark",
		Description: "Returns one benchmark run with its provenance, affinity report, summary, trials, hardware telemetry, and profiler counters. Set full to include untruncated raw_profile_json.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getBenchmarkIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.GetBenchmarkRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.GetBenchmark(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "compare_benchmarks",
		Description: "Compares a baseline and candidate benchmark run, returning decode and prompt speedups, ms/token delta, device VRAM delta, parameter/install/affinity diffs, and matched per-trial diffs.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in compareBenchmarksIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.CompareBenchmarksRequest{BaselineId: in.BaselineID, CandidateId: in.CandidateID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.CompareBenchmarks(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "delete_benchmark",
		Description: "Deletes a finished benchmark run by ID. Refuses to delete a benchmark that is still running.",
		Annotations: destructive,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in idIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.DeleteBenchmarkRequest{Id: in.ID})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.DeleteBenchmark(ctx, req)
		return n.as(false)(msgOf(r, err))
	})
}
