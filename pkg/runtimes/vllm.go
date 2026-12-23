package runtimes

import (
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
)

// vLLM, serving safetensors checkpoints at high throughput on NVIDIA and AMD GPUs
type VLLM struct{ BaseRuntime }

func (VLLM) ID() string   { return "vllm" }
func (VLLM) Name() string { return "vLLM" }
func (VLLM) Description() string {
	return "Serves safetensors checkpoints at high throughput on NVIDIA and AMD GPUs"
}
func (VLLM) Formats() []string  { return []string{"safetensors"} }
func (VLLM) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_LANGUAGE }

// It serves transcription checkpoints through the same server.
func (VLLM) Kinds() []v1.ModelKind {
	return []v1.ModelKind{v1.ModelKind_MODEL_KIND_LANGUAGE, v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
}
func (VLLM) API() v1.ApiFlavor { return v1.ApiFlavor_API_FLAVOR_OPENAI }
func (VLLM) Requirements() []string {
	return []string{"an NVIDIA or AMD GPU"}
}

func (VLLM) Unmet(h *v1.HostProfile) []string {
	if host.HasVendor(h, "nvidia") || host.HasVendor(h, "amd") {
		return nil
	}
	return []string{"an NVIDIA or AMD GPU"}
}

func (VLLM) Methods() []Method {
	return []Method{
		{ID: "adopt", Description: "Use an installed vllm", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"vllm"}},
		{ID: "source", Description: "Install vllm from its wheel index in a virtual environment", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "vllm"},
	}
}

// The cache data types --kv-cache-dtype takes, as vLLM lists them
var vllmCacheDTypes = []string{"auto", "float16", "bfloat16", "fp8", "fp8_e4m3", "fp8_e5m2", "fp8_inc", "fp8_ds_mla", "nvfp4_ds_mla", "turboquant_k8v4", "turboquant_4bit_nc", "turboquant_k3v4_nc", "turboquant_3bit_nc", "octave_k3v4", "octave_k3v3", "octave_k3v3_compact", "ultraquant_4bit", "int4_per_token_head", "int8_per_token_head", "fp8_per_token_head", "nvfp4", "nvfp4_4over6"}

// Bytes per cache element of each type, the key and value averaged where they differ
var vllmCacheBytes = map[string]float64{
	"auto": 2, "float16": 2, "bfloat16": 2,
	"fp8": 1, "fp8_e4m3": 1, "fp8_e5m2": 1, "fp8_inc": 1, "fp8_ds_mla": 1, "fp8_per_token_head": 1, "int8_per_token_head": 1,
	"nvfp4": 0.5625, "nvfp4_ds_mla": 0.5625, "nvfp4_4over6": 0.5625, "int4_per_token_head": 0.5, "ultraquant_4bit": 0.5, "turboquant_4bit_nc": 0.5,
	"turboquant_k8v4": 0.75, "turboquant_k3v4_nc": 0.4375, "octave_k3v4": 0.4375, "turboquant_3bit_nc": 0.375, "octave_k3v3": 0.375, "octave_k3v3_compact": 0.375,
}

// The switches vllm serve spells as --flag and --no-flag, by param name
var vllmSwitches = map[string]string{
	"enable_prefix_caching":  "--enable-prefix-caching",
	"enable_chunked_prefill": "--enable-chunked-prefill",
	"async_scheduling":       "--async-scheduling",
}

func (VLLM) Params() []*v1.Param {
	const (
		groupContext     = "Context"
		groupMemory      = "Memory"
		groupParallel    = "Parallelism"
		groupModel       = "Model"
		groupIdentity    = "Identity"
		groupChat        = "Chat"
		groupAdapters    = "Adapters"
		groupSpeculative = GroupSpeculative
		groupDiagnostics = "Diagnostics"
		groupServing     = "Serving"
	)
	intParam := func(name, label, group, flag, def, unit, description string, min, max, step float64, advanced bool) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_INT, Default: def, Unit: unit, Min: min, Max: max, Step: step, Group: group, Flag: flag, Advanced: advanced, Description: description}
	}
	boolParam := func(name, label, group, flag, description string) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: group, Flag: flag, Advanced: true, Description: description}
	}
	strParam := func(name, label, group, flag, def, description string, choices []string, advanced bool) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_STRING, Default: def, Choices: choices, Group: group, Flag: flag, Advanced: advanced, Description: description}
	}
	switchParam := func(name, label, group, description string) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_STRING, Choices: switchChoices, Group: group, Advanced: true, Description: description}
	}
	mambaTypes := []string{"auto", "float32", "float16", "bfloat16"}
	return []*v1.Param{
		{Name: "n_ctx", Label: "Context length", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "tokens", Min: 256, Max: contextSpan, Step: 256, Group: groupContext, Flag: "--max-model-len",
			Description: "Maximum context length in tokens",
			Rule:        contextRule},
		placeholder("by device memory", intParam("max_num_seqs", "Max sequences", groupContext, "--max-num-seqs", "", "sequences", "Concurrent requests per scheduler step", 1, 0, 1, false)),
		placeholder("2048", intParam("max_num_batched_tokens", "Max batched tokens", groupContext, "--max-num-batched-tokens", "", "tokens", "Maximum tokens batched per scheduler step", 1, 0, 256, true)),
		{Name: "enable_prefix_caching", Label: "Prefix caching", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "on", Choices: switchChoices, Group: groupContext, Advanced: true,
			Description: "Reuse KV cache blocks for shared prompt prefixes"},
		placeholder("on", switchParam("enable_chunked_prefill", "Chunked prefill", groupContext, "Split long prompts into chunks batched with decode")),
		placeholder("Runtime default", switchParam("async_scheduling", "Async scheduling", groupContext, "Overlap scheduling with model forward pass")),
		{Name: "gpu_memory_utilization", Label: "GPU memory fraction", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0.05, Max: 1, Step: 0.01, Group: groupMemory, Flag: "--gpu-memory-utilization",
			Placeholder: "0.92", Description: "Fraction of GPU memory reserved for model and cache"},
		strParam("kv_cache_memory_bytes", "Cache memory", groupMemory, "--kv-cache-memory-bytes", "", "Fixed KV cache size per device (e.g. 4GiB)", nil, true),
		{Name: "kv_cache_dtype", Label: "KV cache type", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "auto", Choices: vllmCacheDTypes, Group: groupMemory, Flag: "--kv-cache-dtype",
			Description: "KV cache data type; auto matches weights"},
		placeholder("by backend", intParam("block_size", "Cache block size", groupMemory, "--block-size", "", "tokens", "Tokens per KV cache block", 1, 0, 16, true)),
		{Name: "cpu_offload_gb", Label: "Weights offloaded to host", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0, Step: 1, Group: groupMemory, Flag: "--cpu-offload-gb", Advanced: true, Unit: "GiB",
			Placeholder: "0", Description: "Model weights kept in RAM and streamed each step"},
		placeholder("auto", strParam("mamba_cache_dtype", "Mamba cache type", groupMemory, "--mamba-cache-dtype", "", "State data type for Mamba layers", append([]string{""}, mambaTypes...), true)),
		placeholder("as Mamba cache", strParam("mamba_ssm_cache_dtype", "Mamba SSM cache type", groupMemory, "--mamba-ssm-cache-dtype", "", "Data type for Mamba SSM state", append([]string{""}, mambaTypes...), true)),
		{Name: "tensor_parallel_size", Label: "Tensor parallel", Type: v1.ParamType_PARAM_TYPE_INT, Default: "1", Unit: "devices", Min: 1, Step: 1, Group: groupParallel, Flag: "--tensor-parallel-size",
			Description: "GPUs used for tensor parallelism"},
		placeholder("1", intParam("pipeline_parallel_size", "Pipeline parallel", groupParallel, "--pipeline-parallel-size", "", "stages", "Pipeline stages across devices or nodes", 1, 0, 1, true)),
		placeholder("1", intParam("data_parallel_size", "Data parallel", groupParallel, "--data-parallel-size", "", "ranks", "Independent data-parallel ranks across GPUs", 1, 0, 1, true)),
		boolParam("enable_expert_parallel", "Expert parallel", groupParallel, "--enable-expert-parallel", "Shard MoE experts across tensor-parallel GPUs"),
		placeholder("Runtime default", strParam("distributed_executor_backend", "Executor backend", groupParallel, "--distributed-executor-backend", "", "Worker process backend (mp, ray, uni)", []string{"", "mp", "ray", "uni", "external_launcher"}, true)),
		placeholder("auto", strParam("dtype", "Weight type", groupModel, "--dtype", "", "Data type for weights and activations", []string{"", "auto", "half", "float16", "bfloat16", "float", "float32"}, false)),
		placeholder("Model default", strParam("quantization", "Quantization", groupModel, "--quantization", "", "Weight quantization method (awq, gptq, fp8)", nil, true)),
		placeholder("auto", strParam("load_format", "Load format", groupModel, "--load-format", "", "Weight file format to load", nil, true)),
		placeholder("auto", strParam("tokenizer_mode", "Tokenizer mode", groupModel, "--tokenizer-mode", "", "Tokenizer loader (auto, hf, slow, mistral)", nil, true)),
		placeholder("by architecture", strParam(vllmRunner, "Model runner", groupModel, "--runner", "", "Engine runner mode (generate, pooling, draft)", []string{"", "generate", "pooling", "draft"}, true)),
		placeholder("by architecture", strParam(vllmConvert, "Model conversion", groupModel, "--convert", "", "Pooling conversion mode (none, embed, classify)", []string{"", "none", "embed", "classify"}, true)),
		boolParam("trust_remote_code", "Trust remote code", groupModel, "--trust-remote-code", "Run model code included with checkpoint"),
		boolParam("enforce_eager", "Eager execution", groupModel, "--enforce-eager", "Disable CUDA graphs for faster startup"),
		placeholder("0", intParam("seed", "Seed", groupModel, "--seed", "", "", "Random sampling seed", 0, 0, 1, true)),
		placeholder("20", intParam("max_logprobs", "Max logprobs", groupModel, "--max-logprobs", "", "", "Maximum log probabilities returned per token", 0, 0, 1, true)),
		strParam("hf_overrides", "Config overrides", groupModel, "--hf-overrides", "", "JSON overrides for Hugging Face model config", nil, true),
		strParam("limit_mm_per_prompt", "Media per prompt", groupModel, "--limit-mm-per-prompt", "", "JSON per-modality media limits per prompt", nil, true),
		boolParam("enable_prompt_embeds", "Prompt embeddings", groupModel, "--enable-prompt-embeds", "Accept prompts provided as embedding tensors"),
		boolParam("disable_sliding_window", "Disable sliding window", groupModel, "--disable-sliding-window", "Cap context at sliding window length"),
		boolParam("enable_sleep_mode", "Sleep mode", groupModel, "--enable-sleep-mode", "Enable sleep and wake endpoints to free VRAM"),
		strParam("compilation_config", "Compilation config", groupModel, "--compilation-config", "", "torch.compile level (0-3) or JSON config", nil, true),
		{Name: "served_model_name", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Advanced: true, Flag: "--served-model-name", Placeholder: "Launch name",
			Description: "Model name exposed by the API"},
		placeholder("auto", strParam("generation_config", "Generation config", groupChat, "--generation-config", "", "Sampling config source (auto, vllm, or path)", nil, true)),
		strParam("override_generation_config", "Generation overrides", groupChat, "--override-generation-config", "", "JSON sampling defaults overriding generation config", nil, true),
		placeholder("reasoning in content", strParam("reasoning_parser", "Reasoning parser", groupChat, "--reasoning-parser", "", "Parser extracting reasoning from responses", nil, true)),
		placeholder("by model family", strParam("tool_call_parser", "Tool call parser", groupChat, "", "", "Parser extracting tool calls from responses", nil, true)),
		boolParam("enable_lora", "LoRA adapters", groupAdapters, "--enable-lora", "Allow runtime LoRA adapters on requests"),
		fileList(strParam("lora_modules", "Adapters at launch", groupAdapters, "", "", "Comma-separated name=path LoRA modules loaded at startup", nil, true), v1.ParamList_PARAM_LIST_NAMED),
		placeholder("1", intParam("max_loras", "Max adapters per batch", groupAdapters, "--max-loras", "", "adapters", "Maximum distinct LoRAs in one batch", 1, 0, 1, true)),
		placeholder("16", intParam("max_lora_rank", "Max adapter rank", groupAdapters, "--max-lora-rank", "", "", "Maximum LoRA rank supported", 1, 0, 8, true)),
		placeholder("same as max_loras", intParam("max_cpu_loras", "Adapters held in host memory", groupAdapters, "--max-cpu-loras", "", "adapters", "Maximum LoRAs cached in host RAM", 1, 0, 1, true)),
		strParam("speculative_config", "Speculative config", groupSpeculative, "--speculative-config", "", "JSON config for speculative decoding", nil, true),
		boolParam("disable_log_stats", "Disable stats", groupDiagnostics, "--disable-log-stats", "Disable periodic engine statistics logging"),
		boolParam("grpc", "gRPC server", groupServing, "", "Serve gRPC inference API alongside HTTP"),
	}
}

func (r VLLM) Launch(in Launch) (*Command, error) {
	dir := in.Artifacts["weights_dir"]
	if dir == "" {
		dir = in.Model.GetPath()
	}
	p := in.Params.Clone()
	if p.Str("served_model_name") == "" {
		p["served_model_name"] = in.Name
	}
	parser := p.Str("tool_call_parser")
	delete(p, "tool_call_parser")
	if parser == "" {
		parser = vllmToolParser(in)
	}
	ranks := launchRanks(p, "data_parallel_size")
	launched, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	devices, err := rankPins(in, launched, ranks, int(max(p.Int("tensor_parallel_size"), 1)*max(p.Int("pipeline_parallel_size"), 1)))
	if err != nil {
		return nil, err
	}
	port := in.Port + in.Rank*rankSpan(p)
	// Ranks of a dense model serve as independent servers, so vLLM is told of no data parallel group
	experts := ranks > 1 && mixtureOfExperts(in.Descriptor)
	if ranks > 1 && !experts {
		delete(p, "data_parallel_size")
	}
	modules := loraPairs(p.Str("lora_modules"))
	if len(modules) > 0 {
		p["enable_lora"] = true
	}
	args := []string{"serve", dir, "--host", in.Host, "--port", strconv.Itoa(port), "--enable-auto-tool-choice", "--tool-call-parser", parser}
	switches, switchEmitted := switchFlags(p, vllmSwitches)
	flags, env, emitted := Flags(r.Params(), p)
	flags = append(flags, switches...)
	for k, v := range switchEmitted {
		emitted[k] = v
	}
	emitted["tool_call_parser"] = parser
	if ranks > 1 {
		emitted["data_parallel_size"] = strconv.Itoa(ranks)
	}
	// Ranks sharing expert layers run vLLM's external load balancing, rank 0 hosting the coordinator after every rank's ports
	if experts {
		rpc := strconv.Itoa(in.Port + ranks*rankSpan(p))
		flags = append(flags, "--data-parallel-rank", strconv.Itoa(in.Rank), "--data-parallel-size-local", "1", "--data-parallel-address", in.Host, "--data-parallel-rpc-port", rpc)
		emitted["data_parallel_rpc_port"] = rpc
	}
	if len(modules) > 0 {
		flags = append(append(flags, "--lora-modules"), modules...)
	}
	if kv := vllmKVEventsConfig(in, p, emitted, ranks, experts); kv != "" {
		flags = append(flags, "--kv-events-config", kv)
	}
	if p.Bool("enable_lora") {
		env["VLLM_ALLOW_RUNTIME_LORA_UPDATING"] = "True"
	}
	// The sleep and wake endpoints exist only in dev mode
	if p.Bool("enable_sleep_mode") {
		env["VLLM_SERVER_DEV_MODE"] = "1"
	}
	if p.Bool("grpc") {
		flag := in.InstallRecord.GetFacts()[factGRPCPort]
		if flag == "" {
			flag = "--grpc-port"
		}
		grpc := strconv.Itoa(port + 1)
		flags = append(flags, flag, grpc)
		env["VLLM_USE_RUST_FRONTEND"] = "1"
		emitted["grpc_port"] = grpc
	}
	pinEnv(env, devices)
	return &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted, Devices: devices, Port: port}, nil
}

// Splits comma separated name=path pairs, each pair one argument
func loraPairs(value string) []string {
	var out []string
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		if name, path, ok := strings.Cut(pair, "="); ok {
			pair = strings.TrimSpace(name) + "=" + strings.TrimSpace(path)
		}
		out = append(out, pair)
	}
	return out
}

func (VLLM) Health() Health {
	return Health{Path: "/health", Interval: 2 * time.Second, SlowAfter: 30 * time.Minute}
}
func (VLLM) StopGrace() time.Duration { return 30 * time.Second }
func (VLLM) Triage() []triage.Set     { return []triage.Set{triage.VLLM{}} }

// The shape probes import the engine, which takes longer than a binary's help
func (VLLM) Probes() []Probe {
	nnodes := flagProbe(factNNodes, []string{"serve", "--help"}, "--nnodes")
	nnodes.Timeout = time.Minute
	parsers := choicesProbe(factToolParsers, []string{"serve", "--help"}, "--tool-call-parser")
	parsers.Timeout = time.Minute
	grpc := flagProbe(factGRPCPort, []string{"serve", "--help"}, "--grpc-port")
	grpc.Timeout = time.Minute
	return []Probe{
		{Key: "version", Args: []string{"--version"}, Parse: versionField},
		nnodes,
		parsers,
		nixlConnectorProbe(),
		grpc,
	}
}

// vLLM logs the weights it loaded as one line, Model loading took 12.34 GiB, and NCCL names the net
// its ranks took, NET/IB or NET/Socket, which is a measurement too
func (VLLM) Measure(lines []string) []*v1.Measurement {
	var m measurements
	for _, line := range lines {
		if n, ok := bytesAfter(line, "Model loading took "); ok {
			m.add("device.weights", n, line)
		}
	}
	return append(m.list, transportMeasurement(lines)...)
}

func (VLLM) Policy() *estimate.Policy {
	device := v1.PoolKind_POOL_KIND_DEVICE
	return &estimate.Policy{
		States: func(s *estimate.Scope) []*v1.ParamState {
			gpus := float64(len(host.Kind(s.Host, v1.DeviceKind_DEVICE_KIND_GPU)))
			return []*v1.ParamState{
				bounds("n_ctx", 256, s.Model.ContextTrain, 256),
				bounds("gpu_memory_utilization", 0.05, 1, 0.01),
				bounds("tensor_parallel_size", 1, gpus, 1),
				bounds("pipeline_parallel_size", 1, max(gpus, 1), 1),
				bounds("data_parallel_size", 1, max(gpus, 1), 1),
			}
		},
		// Ranks pass half precision activations rank to rank, and the NIXL connector streams the
		// cache layer by layer over the RDMA device when the link has one.
		Shapes: &estimate.ShapeFacts{Ring: true, ActivationBytes: 2, ChunksInFlight: 1, RelayOverlap: true, RelayRDMA: true, ReductionsPerLayer: 2, ChainAggregate: true, ChainSpeculative: false, Handoff: estimate.HandoffNIXL},
		Groups: []estimate.GroupRule{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, Pool: device, Loaded: func(s *estimate.Scope, _ *v1.TensorGroup) bool { return s.Params.Str("speculative_config") != "" }},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Pool: device},
		},
		CacheBytes: func(s *estimate.Scope) uint64 {
			w := vllmCacheBytes[s.Params.Str("kv_cache_dtype")]
			if w <= 0 {
				w = 2
			}
			return uint64(float64(s.Params.Int("n_ctx")) * s.CachePerToken * w)
		},
		OverheadBytes: func(*estimate.Scope) uint64 { return 2 << 30 },
		Margin:        0.1,
		ContextParam:  "n_ctx",
		ContextMin:    256,
		ContextStep:   256,
		ContextMax:    func(s *estimate.Scope) int64 { return int64(s.Model.ContextTrain) },
		Deferred:      VLLMResolved(),
		DevicesParam:  "tensor_parallel_size",
		RanksParam:    "data_parallel_size",
		// Ranks of a mixture of experts shard its experts over every rank's devices
		RankSplit: func(_ *estimate.Scope, g *v1.TensorGroup) bool {
			return g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS
		},
		Shape: func(p estimate.Params) archs.Run { return archs.Run{Context: float64(p.Int("n_ctx"))} },
	}
}
