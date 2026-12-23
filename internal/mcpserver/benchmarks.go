package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	defaultBenchmarkLimit         = 50
	defaultLeanTelemetryMaxPoints = 200
	mcpExportJSONInlineLimit      = 64 << 10
)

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

type onlineCandidateIn struct {
	Name      string            `json:"name,omitempty" jsonschema:"display name for this candidate configuration (defaults to candidate-1, ...)"`
	InstallID string            `json:"install_id,omitempty" jsonschema:"optional runtime install ID override for this candidate"`
	Params    map[string]string `json:"params,omitempty" jsonschema:"runtime parameter overrides merged onto the slot's saved settings (empty value removes a param)"`
	Args      string            `json:"args,omitempty" jsonschema:"optional server CLI args override for this candidate"`
	Affinity  *affinityIn       `json:"affinity,omitempty" jsonschema:"optional CPU, NUMA, and CCD affinity override for this candidate"`
}

type onlineBenchmarkIn struct {
	Target         string              `json:"target" jsonschema:"target slot ID/name, instance ID/name, or route name"`
	Direct         bool                `json:"direct,omitempty" jsonschema:"send requests directly to the instance endpoint rather than through the gateway"`
	Cases          []promptCaseIn      `json:"cases,omitempty" jsonschema:"prompt cases to execute; omitted runs the default decode and prefill suite"`
	ProfilePath    string              `json:"profile_path,omitempty" jsonschema:"optional relative HTTP path on the runtime server returning JSON profiler counters, such as /profile"`
	Uncached       bool                `json:"uncached,omitempty" jsonschema:"disable prompt/KV prefix caching via cache_prompt=false and unique per-request nonces"`
	Candidates     []onlineCandidateIn `json:"candidates,omitempty" jsonschema:"candidate slot configurations to launch sequentially against the target slot with uncached prompts; original slot settings and running state are automatically restored"`
	DrainFirst     bool                `json:"drain_first,omitempty" jsonschema:"drain and stop the active occupant before starting each online sweep candidate"`
	VerifyParity   bool                `json:"verify_parity,omitempty" jsonschema:"verify greedy token-level output parity against the baseline at temperature 0 with a fixed seed"`
	AbbaInterleave bool                `json:"abba_interleave,omitempty" jsonschema:"interleave baseline and candidate evaluations in ABBA order to reduce thermal drift bias"`
	PromoteWinner  bool                `json:"promote_winner,omitempty" jsonschema:"promote the verified winning candidate's parameters onto the target slot when parity and statistical significance pass"`
}

type offlineSweepIn struct {
	SourceID          string      `json:"source_id,omitempty" jsonschema:"model source, such as huggingface"`
	Repo              string      `json:"repo,omitempty" jsonschema:"repository to sweep; inherits from slot_id when omitted"`
	Group             string      `json:"group,omitempty" jsonschema:"weight group in the repo; inherits from slot_id when omitted"`
	RuntimeID         string      `json:"runtime_id,omitempty" jsonschema:"runtime ID to benchmark (defaults to slot runtime or llamacpp)"`
	InstallID         string      `json:"install_id,omitempty" jsonschema:"install ID providing llama-bench (defaults to slot install or runtime default)"`
	SlotID            string      `json:"slot_id,omitempty" jsonschema:"slot ID or name to inherit model, install, devices, params, env, args, and affinity from"`
	InheritSlot       *bool       `json:"inherit_slot,omitempty" jsonschema:"inherit compatible params, environment variables, and args from slot_id; defaults to true when slot_id is set"`
	BorrowSlot        bool        `json:"borrow_slot,omitempty" jsonschema:"when true and slot_id is running, cleanly stop the slot before sweeping and relaunch it afterward"`
	AllowBusy         bool        `json:"allow_busy,omitempty" jsonschema:"skip GPU occupancy preflight check and launch even when target GPUs hold active processes"`
	DeviceIDs         []string    `json:"device_ids,omitempty" jsonschema:"target device IDs; inherits from slot_id or uses probed host GPUs when empty"`
	Affinity          *affinityIn `json:"affinity,omitempty" jsonschema:"CPU, NUMA, and CCD/L3 cache domain affinity; inherits from slot_id when omitted"`
	PromptTokens      []uint32    `json:"prompt_tokens,omitempty" jsonschema:"prompt token counts to sweep (-p)"`
	GenTokens         []uint32    `json:"gen_tokens,omitempty" jsonschema:"generation token counts to sweep (-n)"`
	DepthTokens       []uint32    `json:"depth_tokens,omitempty" jsonschema:"context depth offsets to sweep (-d)"`
	Ubatches          []uint32    `json:"ubatches,omitempty" jsonschema:"micro-batch sizes to sweep (-ub)"`
	Batches           []uint32    `json:"batches,omitempty" jsonschema:"logical batch sizes to sweep (-b)"`
	Threads           []uint32    `json:"threads,omitempty" jsonschema:"CPU thread counts to sweep (-t)"`
	CPUMoELayers      []uint32    `json:"cpu_moe_layers,omitempty" jsonschema:"CPU MoE layer cutoffs to sweep (-ncmoe)"`
	GPULayers         []uint32    `json:"gpu_layers,omitempty" jsonschema:"GPU offloaded layer counts to sweep (-ngl)"`
	MoECacheMiB       []uint32    `json:"moe_cache_mib,omitempty" jsonschema:"device MoE expert cache sizes in MiB to sweep (--moe-cache-mib)"`
	Repetitions       uint32      `json:"repetitions,omitempty" jsonschema:"repetitions per sweep point (-r), up to 100"`
	WarmupRepetitions uint32      `json:"warmup_repetitions,omitempty" jsonschema:"unmeasured warmup repetitions to execute or discard before recording statistics, up to 20"`
	WarmupDurationMs  uint32      `json:"warmup_duration_ms,omitempty" jsonschema:"unmeasured warmup duration in milliseconds before recording measured sweep points, up to 600000"`
	FlashAttn         bool        `json:"flash_attn,omitempty" jsonschema:"enable flash attention (-fa 1)"`
	FlashAttnMode     string      `json:"flash_attn_mode,omitempty" jsonschema:"flash attention tristate override: on or off (takes precedence over flash_attn and slot inheritance)"`
	KVOffload         string      `json:"kv_offload,omitempty" jsonschema:"KV cache device offload override: on or off (inherits from slot_id when empty)"`
	OpOffload         string      `json:"op_offload,omitempty" jsonschema:"host operation offload override: on or off (inherits from slot_id when empty)"`
	Repack            string      `json:"repack,omitempty" jsonschema:"CPU weight repacking override: on or off (inherits from slot_id when empty)"`
	CacheTypeK        string      `json:"cache_type_k,omitempty" jsonschema:"KV cache K quantization type (-ctk)"`
	CacheTypeV        string      `json:"cache_type_v,omitempty" jsonschema:"KV cache V quantization type (-ctv)"`
	LoadMode          string      `json:"load_mode,omitempty" jsonschema:"weight loading mode: auto, none (no mmap), mmap, mlock, mmap+mlock, or dio; inherits from slot_id when empty"`
	LoadModes         []string    `json:"load_modes,omitempty" jsonschema:"weight loading modes to sweep (auto, none, mmap, mlock, mmap+mlock, dio); overrides load_mode when non-empty"`
	ExtraArgs         string      `json:"extra_args,omitempty" jsonschema:"additional CLI flags appended to the benchmark command"`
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

type previewBenchmarkIn struct {
	runBenchmarkIn
	fullIn
}

type compareBenchmarksIn struct {
	BaselineID      string            `json:"baseline_id" jsonschema:"baseline benchmark run ID"`
	CandidateID     string            `json:"candidate_id" jsonschema:"candidate benchmark run ID"`
	Fields          []string          `json:"fields,omitempty" jsonschema:"optional sections to return (baseline, candidate, summary, param_diffs, trials, compatibility, reliability); omitted returns all sections"`
	MatchDimensions []string          `json:"match_dimensions,omitempty" jsonschema:"explicit normalized point parameter keys used to match trials across runs"`
	IgnoreParams    []string          `json:"ignore_params,omitempty" jsonschema:"normalized point parameter keys to ignore when matching trials"`
	BaselineFilter  map[string]string `json:"baseline_filter,omitempty" jsonschema:"filter baseline trials by normalized point params, workload, or trial name"`
	CandidateFilter map[string]string `json:"candidate_filter,omitempty" jsonschema:"filter candidate trials by normalized point params, workload, or trial name"`
	fullIn
}

type rankWeightsIn struct {
	DecodeTPS      float64 `json:"decode_tps,omitempty" jsonschema:"weight for decode tokens/sec (higher is better)"`
	PrefillTPS     float64 `json:"prefill_tps,omitempty" jsonschema:"weight for prefill tokens/sec (higher is better)"`
	TTFTMs         float64 `json:"ttft_ms,omitempty" jsonschema:"weight for TTFT in ms (lower is better)"`
	EnergyPerToken float64 `json:"energy_per_token,omitempty" jsonschema:"weight for GPU energy in J/token (lower is better)"`
}

type rankBenchmarksIn struct {
	BenchmarkIDs            []string       `json:"benchmark_ids" jsonschema:"one or more benchmark run IDs to evaluate (up to 64)"`
	Objective               string         `json:"objective,omitempty" jsonschema:"ranking objective: decode_tps (default), prefill_tps, ttft_ms, energy_per_token, or weighted"`
	MinContextCapacity      uint32         `json:"min_context_capacity,omitempty" jsonschema:"minimum required allocated context capacity in tokens"`
	MinVramHeadroomBytes    uint64         `json:"min_vram_headroom_bytes,omitempty" jsonschema:"minimum required remaining GPU VRAM headroom in bytes"`
	MaxCV                   float64        `json:"max_cv,omitempty" jsonschema:"maximum allowed coefficient of variation (for example 0.05 for 5%)"`
	MinPrefillTPS           float64        `json:"min_prefill_tps,omitempty" jsonschema:"minimum required prefill throughput in tokens/sec"`
	MinDecodeTPS            float64        `json:"min_decode_tps,omitempty" jsonschema:"minimum required decode throughput in tokens/sec"`
	MaxTTFTMs               float64        `json:"max_ttft_ms,omitempty" jsonschema:"maximum allowed time to first token in milliseconds"`
	RequireAffinityAchieved bool           `json:"require_affinity_achieved,omitempty" jsonschema:"require verified CPU/NUMA affinity achievement"`
	ExcludeUnreliable       bool           `json:"exclude_unreliable,omitempty" jsonschema:"exclude configurations with warning or critical statistical reliability warnings"`
	Weights                 *rankWeightsIn `json:"weights,omitempty" jsonschema:"metric weights used when objective is weighted"`
	Limit                   uint32         `json:"limit,omitempty" jsonschema:"maximum ranked configurations to return"`
	IncludeRejected         bool           `json:"include_rejected,omitempty" jsonschema:"include constraint-rejected configurations with their violation reasons"`
	fullIn
}

type exportBenchmarkIn struct {
	ID               string `json:"id" jsonschema:"benchmark run ID to export"`
	CompareWithID    string `json:"compare_with_id,omitempty" jsonschema:"optional candidate benchmark run ID to include an A/B comparison in the bundle"`
	Format           string `json:"format,omitempty" jsonschema:"bundle format: json (default) or zip"`
	IncludeTelemetry *bool  `json:"include_telemetry,omitempty" jsonschema:"include persisted hardware telemetry samples (defaults to false in MCP unless full=true or explicitly set)"`
	fullIn
}

type getBenchmarkTelemetryIn struct {
	ID        string `json:"id" jsonschema:"benchmark run ID"`
	Phase     string `json:"phase,omitempty" jsonschema:"optional phase filter: loading, warmup, prefill, decode, idle, or mixed"`
	DeviceID  string `json:"device_id,omitempty" jsonschema:"optional GPU device ID or index filter"`
	MaxPoints uint32 `json:"max_points,omitempty" jsonschema:"maximum samples to return (default 200 unless full=true)"`
	fullIn
}

func benchmarkPhaseOf(name string) (v1.BenchmarkPhase, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, nil
	case "loading", "benchmark_phase_loading":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, nil
	case "warmup", "benchmark_phase_warmup":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, nil
	case "prefill", "benchmark_phase_prefill":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL, nil
	case "decode", "benchmark_phase_decode":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, nil
	case "idle", "benchmark_phase_idle":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, nil
	case "mixed", "benchmark_phase_mixed":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED, nil
	default:
		return 0, fmt.Errorf("phase %q is not loading, warmup, prefill, decode, idle, or mixed", name)
	}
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

func benchmarkRankObjectiveOf(name string) (v1.BenchmarkRankObjective, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_UNSPECIFIED, nil
	case "decode", "decode_tps", "benchmark_rank_objective_decode_tps":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS, nil
	case "prefill", "prefill_tps", "benchmark_rank_objective_prefill_tps":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS, nil
	case "ttft", "ttft_ms", "benchmark_rank_objective_ttft_ms":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS, nil
	case "energy", "energy_per_token", "benchmark_rank_objective_energy_per_token":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN, nil
	case "weighted", "benchmark_rank_objective_weighted":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED, nil
	default:
		return 0, fmt.Errorf("objective %q is not decode_tps, prefill_tps, ttft_ms, energy_per_token, or weighted", name)
	}
}

func benchmarkExportFormatOf(name string) (v1.BenchmarkExportFormat, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "", "json", "benchmark_export_format_json":
		return v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON, nil
	case "zip", "benchmark_export_format_zip":
		return v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP, nil
	default:
		return 0, fmt.Errorf("format %q is not json or zip", name)
	}
}

func (in runBenchmarkIn) buildSpecs() (*v1.OnlineBenchmarkSpec, *v1.OfflineSweepSpec, *v1.BenchmarkHardwareOptions, error) {
	var hw *v1.BenchmarkHardwareOptions
	if in.SampleGPU || in.SamplePerf || in.SampleIntervalMs > 0 {
		hw = &v1.BenchmarkHardwareOptions{
			SampleGpu:        in.SampleGPU,
			SamplePerf:       in.SamplePerf,
			SampleIntervalMs: in.SampleIntervalMs,
		}
	}
	var online *v1.OnlineBenchmarkSpec
	if in.Online != nil {
		spec := &v1.OnlineBenchmarkSpec{
			Target:         in.Online.Target,
			Direct:         in.Online.Direct,
			ProfilePath:    in.Online.ProfilePath,
			Uncached:       in.Online.Uncached,
			DrainFirst:     in.Online.DrainFirst,
			VerifyParity:   in.Online.VerifyParity,
			AbbaInterleave: in.Online.AbbaInterleave,
			PromoteWinner:  in.Online.PromoteWinner,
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
		for _, cand := range in.Online.Candidates {
			aff, err := cand.Affinity.apply(nil)
			if err != nil {
				return nil, nil, nil, err
			}
			spec.Candidates = append(spec.Candidates, &v1.OnlineSweepCandidate{
				Name:      cand.Name,
				InstallId: cand.InstallID,
				Params:    cand.Params,
				Args:      cand.Args,
				Affinity:  aff,
			})
		}
		online = spec
	}
	var offline *v1.OfflineSweepSpec
	if in.Offline != nil {
		aff, err := in.Offline.Affinity.apply(nil)
		if err != nil {
			return nil, nil, nil, err
		}
		offline = &v1.OfflineSweepSpec{
			SourceId:          in.Offline.SourceID,
			Repo:              in.Offline.Repo,
			Group:             in.Offline.Group,
			RuntimeId:         in.Offline.RuntimeID,
			InstallId:         in.Offline.InstallID,
			SlotId:            in.Offline.SlotID,
			InheritSlot:       in.Offline.InheritSlot,
			BorrowSlot:        in.Offline.BorrowSlot,
			AllowBusy:         in.Offline.AllowBusy,
			DeviceIds:         in.Offline.DeviceIDs,
			Affinity:          aff,
			PromptTokens:      in.Offline.PromptTokens,
			GenTokens:         in.Offline.GenTokens,
			DepthTokens:       in.Offline.DepthTokens,
			Ubatches:          in.Offline.Ubatches,
			Batches:           in.Offline.Batches,
			Threads:           in.Offline.Threads,
			CpuMoeLayers:      in.Offline.CPUMoELayers,
			GpuLayers:         in.Offline.GPULayers,
			MoeCacheMib:       in.Offline.MoECacheMiB,
			Repetitions:       in.Offline.Repetitions,
			WarmupRepetitions: in.Offline.WarmupRepetitions,
			WarmupDurationMs:  in.Offline.WarmupDurationMs,
			FlashAttn:         in.Offline.FlashAttn,
			FlashAttnMode:     strings.ToLower(strings.TrimSpace(in.Offline.FlashAttnMode)),
			KvOffload:         strings.ToLower(strings.TrimSpace(in.Offline.KVOffload)),
			OpOffload:         strings.ToLower(strings.TrimSpace(in.Offline.OpOffload)),
			Repack:            strings.ToLower(strings.TrimSpace(in.Offline.Repack)),
			CacheTypeK:        in.Offline.CacheTypeK,
			CacheTypeV:        in.Offline.CacheTypeV,
			LoadMode:          in.Offline.LoadMode,
			LoadModes:         in.Offline.LoadModes,
			ExtraArgs:         in.Offline.ExtraArgs,
		}
	}
	return online, offline, hw, nil
}

func (in runBenchmarkIn) request() (*v1.RunBenchmarkRequest, error) {
	online, offline, hw, err := in.buildSpecs()
	if err != nil {
		return nil, err
	}
	return &v1.RunBenchmarkRequest{
		Name:     in.Name,
		Tags:     in.Tags,
		Online:   online,
		Offline:  offline,
		Hardware: hw,
	}, nil
}

func (in runBenchmarkIn) previewRequest() (*v1.PreviewBenchmarkRequest, error) {
	online, offline, hw, err := in.buildSpecs()
	if err != nil {
		return nil, err
	}
	return &v1.PreviewBenchmarkRequest{
		Name:     in.Name,
		Tags:     in.Tags,
		Online:   online,
		Offline:  offline,
		Hardware: hw,
	}, nil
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
		Description: "Starts an online prompt suite (or online parameter sweep with automatic slot restoration) against a target, or an offline llama-bench parameter sweep as a background task, returning the benchmark record and its task. Follow progress with get_task and inspect results with get_benchmark.",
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
		Name:        "preview_benchmark",
		Description: "Resolves an online benchmark or offline llama-bench sweep without persisting a run, stopping a slot, or executing anything. Returns the exact redacted command(s), inherited slot settings, effective defaults, expanded sweep matrix, repetition counts, device selection, affinity preview, and compatibility/occupancy warnings.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in previewBenchmarkIn) (*mcp.CallToolResult, any, error) {
		msg, err := in.previewRequest()
		if err != nil {
			return nil, nil, err
		}
		req, err := checked(msg)
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.PreviewBenchmark(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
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
		Description: "Returns one benchmark run with its immutable provenance, slot parity audit, live progress, warmup strategy, warnings, failure diagnostics, affinity report (peak and steady-state NUMA residency), summary, trials (with per-repetition sample stats, context capacity, KV footprint, and per-trial hardware/residency), hardware telemetry, and profiler counters. Set full=true for untruncated raw_profile_json, failure stdout/stderr, and >20 repetition samples.",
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
		Description: "Compares a baseline and candidate benchmark run by normalized workload and point parameters, computing headline deltas only over matched comparable points while flagging unmatched configurations, incompatibilities, and statistical reliability/significance (Welch's t-test and overlapping distributions). Supports match_dimensions, ignore_params, baseline_filter, candidate_filter, compact headers (default), fields, or full=true.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in compareBenchmarksIn) (*mcp.CallToolResult, any, error) {
		req, err := checked(&v1.CompareBenchmarksRequest{
			BaselineId:      in.BaselineID,
			CandidateId:     in.CandidateID,
			Compact:         !in.Full,
			Fields:          in.Fields,
			MatchDimensions: in.MatchDimensions,
			IgnoreParams:    in.IgnoreParams,
			BaselineFilter:  in.BaselineFilter,
			CandidateFilter: in.CandidateFilter,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.CompareBenchmarks(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "rank_benchmarks",
		Description: "Ranks benchmark configurations across one or more runs by decode_tps, prefill_tps, ttft_ms, energy_per_token, or weighted normalized objectives while enforcing constraints on context capacity, VRAM headroom, variance (max_cv), prefill/decode throughput, TTFT, affinity achievement, and statistical reliability.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in rankBenchmarksIn) (*mcp.CallToolResult, any, error) {
		obj, err := benchmarkRankObjectiveOf(in.Objective)
		if err != nil {
			return nil, nil, err
		}
		var constraints *v1.BenchmarkRankConstraints
		if in.MinContextCapacity > 0 || in.MinVramHeadroomBytes > 0 || in.MaxCV > 0 ||
			in.MinPrefillTPS > 0 || in.MinDecodeTPS > 0 || in.MaxTTFTMs > 0 ||
			in.RequireAffinityAchieved || in.ExcludeUnreliable {
			constraints = &v1.BenchmarkRankConstraints{
				MinContextCapacity:      in.MinContextCapacity,
				MinVramHeadroomBytes:    in.MinVramHeadroomBytes,
				MaxCv:                   in.MaxCV,
				MinPrefillTps:           in.MinPrefillTPS,
				MinDecodeTps:            in.MinDecodeTPS,
				MaxTtftMs:               in.MaxTTFTMs,
				RequireAffinityAchieved: in.RequireAffinityAchieved,
				ExcludeUnreliable:       in.ExcludeUnreliable,
			}
		}
		var weights *v1.BenchmarkRankWeights
		if in.Weights != nil {
			weights = &v1.BenchmarkRankWeights{
				DecodeTps:      in.Weights.DecodeTPS,
				PrefillTps:     in.Weights.PrefillTPS,
				TtftMs:         in.Weights.TTFTMs,
				EnergyPerToken: in.Weights.EnergyPerToken,
			}
		}
		req, err := checked(&v1.RankBenchmarksRequest{
			BenchmarkIds:    in.BenchmarkIDs,
			Objective:       obj,
			Constraints:     constraints,
			Weights:         weights,
			Limit:           in.Limit,
			IncludeRejected: in.IncludeRejected,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.RankBenchmarks(ctx, req)
		return n.as(in.Full)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "export_benchmark",
		Description: "Exports a reproducible, redacted benchmark bundle containing configuration, command, hardware inventory, per-repetition samples, affinity reports, provenance, optional telemetry, and optional A/B comparison. Omits persisted telemetry by default in MCP unless include_telemetry=true or full=true, and caps inline JSON at 64 KiB unless full=true. Format zip returns metadata and SHA-256 (pass full=true for base64 ZIP bytes).",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in exportBenchmarkIn) (*mcp.CallToolResult, any, error) {
		format, err := benchmarkExportFormatOf(in.Format)
		if err != nil {
			return nil, nil, err
		}
		includeTel := in.Full
		if in.IncludeTelemetry != nil {
			includeTel = *in.IncludeTelemetry
		}
		req, err := checked(&v1.ExportBenchmarkRequest{
			Id:               in.ID,
			CompareWithId:    in.CompareWithID,
			Format:           format,
			IncludeTelemetry: &includeTel,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.ExportBenchmark(ctx, req)
		if err != nil {
			return nil, nil, unwrap(err)
		}
		resp := r.Msg
		if format == v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON {
			if len(resp.GetData()) <= mcpExportJSONInlineLimit || in.Full {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: string(resp.GetData())}},
				}, nil, nil
			}
			var meta struct {
				SchemaVersion string `json:"schema_version"`
				Benchmark     struct {
					Trials []json.RawMessage `json:"trials"`
				} `json:"benchmark"`
				Telemetry *struct {
					SampleCount uint32 `json:"sample_count"`
				} `json:"telemetry"`
				Comparison json.RawMessage `json:"comparison"`
			}
			_ = json.Unmarshal(resp.GetData(), &meta)
			telCount := uint32(0)
			if meta.Telemetry != nil {
				telCount = meta.Telemetry.SampleCount
			}
			return parts(
				"filename", resp.GetFilename(),
				"content_type", resp.GetContentType(),
				"sha256", resp.GetSha256(),
				"size_bytes", resp.GetSizeBytes(),
				"schema_version", meta.SchemaVersion,
				"include_telemetry", includeTel,
				"trial_count", len(meta.Benchmark.Trials),
				"telemetry_sample_count", telCount,
				"has_comparison", len(meta.Comparison) > 0,
				"truncated", true,
				"note", fmt.Sprintf("exported JSON bundle (%d bytes) exceeds %d-byte MCP inline cap; pass full=true for complete inline JSON, set include_telemetry=false, or run 'nebu bench export %s --out FILE'", resp.GetSizeBytes(), mcpExportJSONInlineLimit, in.ID),
			), nil, nil
		}
		if in.Full {
			return parts(
				"filename", resp.GetFilename(),
				"content_type", resp.GetContentType(),
				"sha256", resp.GetSha256(),
				"size_bytes", resp.GetSizeBytes(),
				"data_base64", base64.StdEncoding.EncodeToString(resp.GetData()),
			), nil, nil
		}
		return parts(
			"filename", resp.GetFilename(),
			"content_type", resp.GetContentType(),
			"sha256", resp.GetSha256(),
			"size_bytes", resp.GetSizeBytes(),
			"note", "binary ZIP payload omitted; pass full=true for data_base64 or format=\"json\" for inline redacted JSON",
		), nil, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_benchmark_telemetry",
		Description: "Returns persisted timestamped hardware telemetry samples (GPU power, clocks, P-state, utilization, temp, VRAM, PCIe gen/width and RX/TX throughput, and CPU metrics) plus benchmark phase spans. Downsamples to 200 points by default unless max_points or full=true is specified.",
		Annotations: ro,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in getBenchmarkTelemetryIn) (*mcp.CallToolResult, any, error) {
		phase, err := benchmarkPhaseOf(in.Phase)
		if err != nil {
			return nil, nil, err
		}
		maxPts := in.MaxPoints
		if !in.Full && maxPts == 0 {
			maxPts = defaultLeanTelemetryMaxPoints
		}
		req, err := checked(&v1.GetBenchmarkTelemetryRequest{
			Id:        in.ID,
			Phase:     phase,
			DeviceId:  in.DeviceID,
			MaxPoints: maxPts,
		})
		if err != nil {
			return nil, nil, err
		}
		r, err := n.benchmarks.GetBenchmarkTelemetry(ctx, req)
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
