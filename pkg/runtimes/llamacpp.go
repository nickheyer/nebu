package runtimes

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"github.com/lotekrelay/nebu/pkg/triage"
	"google.golang.org/protobuf/proto"
)

// LlamaCpp serves GGUF models on CPU and supported GPU backends.
type LlamaCpp struct{ BaseRuntime }

func (LlamaCpp) ID() string   { return "llamacpp" }
func (LlamaCpp) Name() string { return "llama.cpp" }
func (LlamaCpp) Description() string {
	return "Serves GGUF models on CPU, CUDA, ROCm, Vulkan, and Metal"
}
func (LlamaCpp) Formats() []string  { return []string{"gguf"} }
func (LlamaCpp) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_LANGUAGE }
func (LlamaCpp) API() v1.ApiFlavor  { return v1.ApiFlavor_API_FLAVOR_OPENAI }

func (r LlamaCpp) Loads(formatID string, d *v1.Descriptor) bool {
	if Accepts(r, formatID, d.GetKind()) {
		return true
	}
	// Repository tags can classify a backbone as speech. Its projector header
	// establishes whether this GGUF can generate audio in llama.cpp.
	return formatID == "gguf" && d.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH && d.GetMetadata()[llamaWritesAudioKey] == "true"
}

func (LlamaCpp) Requirements() []string {
	return []string{"at least one probed device"}
}

func (LlamaCpp) Unmet(h *v1.HostProfile) []string {
	if len(h.GetDevices()) == 0 {
		return []string{"at least one probed device"}
	}
	return nil
}

// Published builds by platform and device. CUDA builds ship with a cudart archive beside them,
// the CUDA 13 ones needing a 580 driver. SYCL builds run on Intel GPUs with the oneAPI runtime
func (LlamaCpp) Methods() []Method {
	linux := func(arch string, more func(*v1.HostProfile) bool) func(*v1.HostProfile) bool {
		return func(h *v1.HostProfile) bool { return host.Is(h, "linux", arch) && (more == nil || more(h)) }
	}
	windows := func(arch string, more func(*v1.HostProfile) bool) func(*v1.HostProfile) bool {
		return func(h *v1.HostProfile) bool { return host.Is(h, "windows", arch) && (more == nil || more(h)) }
	}
	amd := func(h *v1.HostProfile) bool { return host.HasVendor(h, "amd") }
	nvidia := func(h *v1.HostProfile) bool { return host.HasVendor(h, "nvidia") }
	intel := func(h *v1.HostProfile) bool { return host.HasVendor(h, "intel") }
	nvidia580 := func(h *v1.HostProfile) bool {
		return nvidia(h) && text.CompareVersions(driverVersion(h, "nvidia"), "580") >= 0
	}
	tar := func(contains string) Asset { return Asset{Prefix: "llama-b", Contains: contains, Suffix: ".tar.gz"} }
	zip := func(contains, suffix string) Asset {
		return Asset{Prefix: "llama-b", Contains: contains, Suffix: suffix}
	}
	cudart := func(contains, suffix string) Asset {
		return Asset{Prefix: "cudart-llama-b", Contains: contains, Suffix: suffix}
	}
	return []Method{
		{ID: "adopt", Description: "Use an installed llama-server", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"llama-server"}},
		{
			ID: "release", Description: "Download llama-server from GitHub releases", Kind: v1.InstallKind_INSTALL_KIND_PREBUILT, Releases: "ggml-org/llama.cpp",
			Rules: []PrebuiltRule{
				{ID: "linux-cuda13", Applies: linux("amd64", nvidia580), Assets: []Asset{zip("-bin-ubuntu-cuda-13.", "-x64.tar.gz"), cudart("-bin-ubuntu-cuda-13.", "-x64.tar.gz")}, Binary: "llama-server"},
				{ID: "linux-cuda12", Applies: linux("amd64", nvidia), Assets: []Asset{zip("-bin-ubuntu-cuda-12.", "-x64.tar.gz"), cudart("-bin-ubuntu-cuda-12.", "-x64.tar.gz")}, Binary: "llama-server"},
				{ID: "linux-rocm", Applies: linux("amd64", amd), Assets: []Asset{zip("-bin-ubuntu-rocm-", "-x64.tar.gz")}, Binary: "llama-server"},
				{ID: "linux-sycl", Applies: linux("amd64", intel), Assets: []Asset{tar("-bin-ubuntu-sycl-fp16-x64")}, Binary: "llama-server"},
				{ID: "linux-vulkan", Applies: linux("amd64", host.HasGPU), Assets: []Asset{tar("-bin-ubuntu-vulkan-x64")}, Binary: "llama-server"},
				{ID: "linux-cpu", Applies: linux("amd64", nil), Assets: []Asset{tar("-bin-ubuntu-x64")}, Binary: "llama-server"},
				{ID: "linux-arm64-cuda13", Applies: linux("arm64", nvidia580), Assets: []Asset{zip("-bin-ubuntu-cuda-13.", "-arm64.tar.gz"), cudart("-bin-ubuntu-cuda-13.", "-arm64.tar.gz")}, Binary: "llama-server"},
				{ID: "linux-arm64-vulkan", Applies: linux("arm64", host.HasGPU), Assets: []Asset{tar("-bin-ubuntu-vulkan-arm64")}, Binary: "llama-server"},
				{ID: "linux-arm64-cpu", Applies: linux("arm64", nil), Assets: []Asset{tar("-bin-ubuntu-arm64")}, Binary: "llama-server"},
				{ID: "macos-arm64", Applies: func(h *v1.HostProfile) bool { return host.Is(h, "darwin", "arm64") }, Assets: []Asset{tar("-bin-macos-arm64")}, Binary: "llama-server"},
				{ID: "macos-x64", Applies: func(h *v1.HostProfile) bool { return host.Is(h, "darwin", "amd64") }, Assets: []Asset{tar("-bin-macos-x64")}, Binary: "llama-server"},
				{ID: "windows-cuda13", Applies: windows("amd64", nvidia580), Assets: []Asset{zip("-bin-win-cuda-13.", "-x64.zip"), {Prefix: "cudart-llama-bin-win-cuda-13.", Suffix: "-x64.zip"}}, Binary: "llama-server.exe"},
				{ID: "windows-cuda12", Applies: windows("amd64", nvidia), Assets: []Asset{zip("-bin-win-cuda-12.", "-x64.zip"), {Prefix: "cudart-llama-bin-win-cuda-12.", Suffix: "-x64.zip"}}, Binary: "llama-server.exe"},
				{ID: "windows-arm64-cuda", Applies: windows("arm64", nvidia), Assets: []Asset{zip("-bin-win-cuda-", "-arm64.zip"), {Prefix: "cudart-llama-bin-win-cuda-", Suffix: "-arm64.zip"}}, Binary: "llama-server.exe"},
				{ID: "windows-rocm", Applies: windows("amd64", amd), Assets: []Asset{zip("-bin-win-rocm-", "-x64.zip")}, Binary: "llama-server.exe"},
				{ID: "windows-sycl", Applies: windows("amd64", intel), Assets: []Asset{zip("-bin-win-sycl-x64", ".zip")}, Binary: "llama-server.exe"},
				{ID: "windows-vulkan", Applies: windows("amd64", host.HasGPU), Assets: []Asset{zip("-bin-win-vulkan-x64", ".zip")}, Binary: "llama-server.exe"},
				{ID: "windows-cpu", Applies: windows("amd64", nil), Assets: []Asset{zip("-bin-win-cpu-x64", ".zip")}, Binary: "llama-server.exe"},
				{ID: "windows-arm64-vulkan", Applies: windows("arm64", host.HasGPU), Assets: []Asset{zip("-bin-win-vulkan-arm64", ".zip")}, Binary: "llama-server.exe"},
				{ID: "windows-arm64-cpu", Applies: windows("arm64", nil), Assets: []Asset{zip("-bin-win-cpu-arm64", ".zip")}, Binary: "llama-server.exe"},
			},
		},
		{
			ID: "chonk-release", Description: "Download chonk.cpp patched llama-server", Kind: v1.InstallKind_INSTALL_KIND_PREBUILT, Releases: "V3sr/chonk.cpp",
			Rules: []PrebuiltRule{
				{ID: "linux-cuda", Applies: linux("amd64", nvidia), Assets: []Asset{{Prefix: "chonk-", Suffix: "-linux-x64-cuda.tar.gz"}}, Binary: "llama-server"},
				{ID: "linux-vulkan", Applies: linux("amd64", host.HasGPU), Assets: []Asset{{Prefix: "chonk-", Suffix: "-linux-x64-vulkan.tar.gz"}}, Binary: "llama-server"},
				{ID: "windows-cuda", Applies: windows("amd64", nvidia), Assets: []Asset{{Prefix: "chonk-", Suffix: "-windows-x64-cuda.zip"}}, Binary: "llama-server.exe"},
				{ID: "windows-vulkan", Applies: windows("amd64", host.HasGPU), Assets: []Asset{{Prefix: "chonk-", Suffix: "-windows-x64-vulkan.zip"}}, Binary: "llama-server.exe"},
			},
		},
		{ID: "source", Description: "Build llama-server for this host", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "llamacpp"},
	}
}

// The cache types llama.cpp takes for --cache-type-k and --cache-type-v
var llamaCacheTypes = []string{"f32", "f16", "bf16", "q8_0", "q4_0", "q4_1", "iq4_nl", "q5_0", "q5_1"}

// Cache type choices, empty leaving llama.cpp's own f16
var llamaCacheChoices = append([]string{""}, llamaCacheTypes...)

// The speculative methods --spec-type takes, as llama.cpp names them
var llamaSpecTypes = []string{"none", "draft-simple", "draft-eagle3", "draft-mtp", "draft-dflash", "draft-dspark", "ngram-simple", "ngram-map-k", "ngram-map-k4v", "ngram-mod", "ngram-cache"}

// Speculative methods that draft with the model's own MTP heads
var llamaMTPMethods = []string{"draft-mtp"}

// Speculative methods that draft with a draft model or heads, whose draft params then apply
var llamaDraftMethods = []string{"draft-simple", "draft-eagle3", "draft-mtp", "draft-dflash", "draft-dspark"}

// Draft architectures whose layers read the target's cache instead of keeping their own
var llamaSharedCacheArchs = []string{"gemma4-assistant"}

// Explicit draft architectures that are MTP head files without draft tensors, in addition to header-based detection
var llamaHeadArchs = []string{"gemma4-assistant"}

// Ids of the groups Solve adds for the projector and draft files the params name
const (
	llamaProjectorGroup = "mmproj"
	// The launch artifact a group's own projector file is under
	llamaProjectorArtifact = "projector"
	llamaDraftGroup        = "draft_model"
)

// Bytes per element of a draft or MTP context's cache, f16 as llama.cpp keeps it by default
const llamaDraftCacheBytes = 2.0

// Smallest context llama.cpp's fit cuts an unset context to per sequence, its --fit-ctx default
const llamaFitContext = 4096

// What llama.cpp makes of an unset context, which the plan reckons and no launch passes
const llamaContextRule = "llama.cpp starts with the trained context length per parallel sequence and reduces it to fit free device memory. The minimum is fit_ctx, which defaults to 4096 tokens."

// What llama.cpp makes of unset layer counts, which the plan reckons and no launch passes
const (
	llamaLayersRule  = "llama.cpp fits as many layers as possible in free device memory at the selected context length. Remaining layers stay in system memory."
	llamaExpertsRule = "llama.cpp chooses which expert layers remain in system memory when fitting the model."
)

// MiB of host memory llama.cpp lets its prompt cache fill when cache_ram is unset
const llamaPromptCacheMiB = 8192

// The modes --load-mode takes, empty leaving llama.cpp's auto
var llamaLoadModes = []string{"", "auto", "none", "mmap", "mlock", "mmap+mlock", "dio"}

var llamaCacheBytes = map[string]float64{"f32": 4, "f16": 2, "bf16": 2, "q8_0": 1.0625, "q5_1": 0.75, "q5_0": 0.6875, "q4_1": 0.625, "q4_0": 0.5625, "iq4_nl": 0.5625}

// The switches llama-server spells as --flag and --no-flag, by param name
var llamaSwitches = map[string]string{
	"kv_unified":             "--kv-unified",
	"cache_idle_slots":       "--cache-idle-slots",
	"context_shift":          "--context-shift",
	"kv_offload":             "--kv-offload",
	"repack":                 "--repack",
	"op_offload":             "--op-offload",
	"cont_batching":          "--cont-batching",
	"cache_prompt":           "--cache-prompt",
	"mmproj_auto":            "--mmproj-auto",
	"mmproj_offload":         "--mmproj-offload",
	"jinja":                  "--jinja",
	"reasoning_preserve":     "--reasoning-preserve",
	"skip_chat_parsing":      "--skip-chat-parsing",
	"prefill_assistant":      "--prefill-assistant",
	"draft_backend_sampling": "--spec-draft-backend-sampling",
	"log_prefix":             "--log-prefix",
	"log_timestamps":         "--log-timestamps",
}

// Draft model params whose flag spelling the install's help decides, with the fact naming it
var llamaDraftFlags = []struct{ param, fact string }{
	{"draft_max", factDraftMax},
	{"draft_min", factDraftMin},
	{"draft_p_min", factDraftPMin},
	{"draft_p_split", factDraftPSplit},
	{"draft_layers", factDraftLayers},
	{"draft_device", factDraftDevice},
	{"draft_cache_type_k", factDraftCacheK},
	{"draft_cache_type_v", factDraftCacheV},
	{"draft_threads", factDraftThreads},
	{"draft_threads_batch", factDraftThreadsBatch},
	{"draft_cpu_moe", factDraftCPUMoE},
	{"draft_n_cpu_moe", factDraftNCPUMoE},
	{"draft_override_tensor", factDraftOverride},
}

func (LlamaCpp) Params() []*v1.Param {
	const (
		groupContext     = "Context"
		groupPlacement   = "Placement"
		groupCache       = "Cache"
		groupBatching    = "Batching"
		groupIdentity    = "Identity"
		groupChat        = "Chat"
		groupEmbeddings  = "Embeddings"
		groupAdapters    = "Adapters"
		groupRope        = "RoPE"
		groupSpeculative = GroupSpeculative
		groupDraft       = GroupDraft
		groupServer      = "Server"
		groupDiagnostics = "Diagnostics"
	)
	intParam := func(name, label, group, flag, def, unit, description string, min, max, step float64, advanced bool) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_INT, Default: def, Unit: unit, Min: min, Max: max, Step: step, Group: group, Flag: flag, Advanced: advanced, Description: description}
	}
	floatParam := func(name, label, group, flag, description string, min, max, step float64) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: min, Max: max, Step: step, Group: group, Flag: flag, Advanced: true, Description: description}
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
	envStrParam := func(name, label, group, env, description string, choices []string) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_STRING, Choices: choices, Group: group, Env: env, Advanced: true, Description: description}
	}
	envIntParam := func(name, label, group, env, description string, min, max, step float64) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_INT, Min: min, Max: max, Step: step, Group: group, Env: env, Advanced: true, Description: description}
	}
	toggleChoices := []string{"", "0", "1"}
	// Offers a param only while the speculative method is the one named
	method := func(name string, p *v1.Param) *v1.Param {
		p.When = []*v1.ParamWhen{{Param: "spec_type", Values: []string{name}}}
		return p
	}
	// Offers a param once a draft method is chosen or a draft model is named
	drafting := func(group string, p *v1.Param) *v1.Param {
		p.Group = group
		p.When = []*v1.ParamWhen{{Param: "spec_type", Values: llamaDraftMethods}, {Param: "draft_model", Set: true}}
		return p
	}
	// Offers a param once either of two list params names a file
	listed := func(a, b string, p *v1.Param) *v1.Param {
		p.When = []*v1.ParamWhen{{Param: a, Set: true}, {Param: b, Set: true}}
		return p
	}
	ngram := func(of, name, label, flag, description string) *v1.Param {
		return method(of, intParam(name, label, groupSpeculative, flag, "", "", description, 1, 1024, 1, true))
	}
	return []*v1.Param{
		{Name: "n_ctx", Label: "Context length", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "tokens", Min: 256, Max: contextSpan, Step: 256, Group: groupContext, Flag: "--ctx-size",
			Description: "Total KV cache capacity in tokens",
			Rule:        llamaContextRule},
		named("-1", "auto", intParam("n_parallel", "Parallel sequences", groupContext, "--parallel", "-1", "sequences", "Concurrent server slots; -1 lets llama.cpp choose", 1, 256, 1, false)),
		placeholder("auto", switchParam("kv_unified", "Unified cache pool", groupContext, "Share one KV cache pool across sequences")),
		placeholder("no limit", intParam("kv_unified_per_slot", "Context per slot", groupContext, "--kv-unified-per-slot", "", "tokens", "Maximum context tokens per parallel slot", 0, contextSpan, 256, true)),
		{Name: "slot_prompt_similarity", Label: "Slot reuse similarity", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0, Max: 1, Step: 0.05, Group: groupContext, Flag: "--slot-prompt-similarity", Advanced: true,
			Placeholder: "0.10", Description: "Minimum shared prefix fraction to reuse idle slot"},
		named("-1", "no limit", placeholder("-1", intParam("n_predict", "Generation limit", groupContext, "--n-predict", "", "tokens", "Maximum generated tokens per request; -1 unlimited", 1, 0, 1, true))),
		placeholder("off", switchParam("context_shift", "Context shift", groupContext, "Drop oldest tokens when generation fills context")),
		boolParam("swa_full", "Full sliding window cache", groupContext, "--swa-full", "Keep full cache for sliding window layers"),
		placeholder("on", strParam("fit", "Fit to memory", groupPlacement, "--fit", "", "Fit unset context and layers to free VRAM", []string{"", "on", "off"}, true)),
		{Name: "n_gpu_layers", Label: "GPU layers", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "layers", Min: 0, Step: 1, Group: groupPlacement, Flag: "--n-gpu-layers",
			Description: "Transformer layers offloaded to GPU memory",
			Rule:        llamaLayersRule},
		{Name: "n_cpu_moe", Label: "Expert layers on CPU", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "layers", Min: 0, Step: 1, Group: groupPlacement, Flag: "--n-cpu-moe",
			Description: "First N MoE expert layers kept on CPU",
			Rule:        llamaExpertsRule},
		boolParam("cpu_moe", "Every expert on CPU", groupPlacement, "--cpu-moe", "Keep all MoE expert weights in system memory"),
		intParam("n_cpu_ffn", "Dense FFN layers on CPU", groupPlacement, "--n-cpu-ffn", "", "layers", "Keep first N dense FFN layers on CPU", 0, 0, 1, true),
		named("0", "none", placeholder("0", intParam("moe_cache_mib", "Expert cache on device", groupPlacement, "--moe-cache-mib", "", "MiB", "Device cache in MiB for CPU expert weights", 0, 0, 256, true))),
		boolParam("moe_cache_fit", "Auto-fit MoE cache", groupPlacement, "--moe-cache-fit", "Auto-fit GPU MoE cache to free VRAM"),
		floatParam("moe_cache_cpu_share", "MoE cache CPU share", groupPlacement, "--moe-cache-cpu-share", "Fraction of MoE cache misses run on CPU", 0, 1, 0.05),
		envStrParam("chonk_moe_prefetch", "MoE expert prefetch", groupPlacement, "LLAMA_CHONK_MOE_PREFETCH", "Prefetch routed MoE experts during graph execution", toggleChoices),
		envIntParam("moe_cache_fill_ctas", "MoE cache fill CTAs", groupPlacement, "LLAMA_MOE_CACHE_FILL_CTAS", "CUDA CTAs used to fill MoE cache", 2, 64, 1),
		envStrParam("moe_cache_borrow", "MoE cache borrow", groupPlacement, "LLAMA_MOE_CACHE_BORROW", "Allow MoE cache to borrow unused slots", toggleChoices),
		envIntParam("moe_cache_max_in_graph", "MoE cache graph batch cap", groupPlacement, "LLAMA_MOE_CACHE_MAX_IN_GRAPH", "Max tokens using in-graph MoE cache lookup", 1, 32, 1),
		envStrParam("moe_prefill_stream", "MoE prefill streaming", groupPlacement, "LLAMA_MOE_PREFILL_STREAM", "Stream host MoE experts during prompt prefill", toggleChoices),
		envStrParam("moe_prefill_stream_selective", "Selective prefill streaming", groupPlacement, "LLAMA_MOE_PREFILL_STREAM_SELECTIVE", "Stage only routed experts during prefill streaming", toggleChoices),
		envIntParam("moe_prefill_stream_min_tokens", "Prefill stream min tokens", groupPlacement, "LLAMA_MOE_PREFILL_STREAM_MIN_TOKENS", "Minimum prompt tokens before streaming prefill experts", 1, 0, 32),
		envStrParam("moe_prefill_stream_lookahead", "Prefill stream lookahead", groupPlacement, "LLAMA_MOE_PREFILL_STREAM_LOOKAHEAD", "Prefetch upcoming MoE layers during prefill streaming", toggleChoices),
		envIntParam("moe_prefill_lookahead_k", "Prefill lookahead depth", groupPlacement, "LLAMA_MOE_PREFILL_LOOKAHEAD_K", "Layers prefetched ahead during prefill streaming", 0, 64, 1),
		envStrParam("moe_cache_split_join", "MoE cache split join", groupPlacement, "LLAMA_MOE_CACHE_SPLIT_JOIN", "Overlap CPU misses with GPU cache hits", toggleChoices),
		envStrParam("nemochonk_gdp3", "NemoChonk GDP3 mode", groupPlacement, "LLAMA_NEMOCHONK_GDP3", "Select GDP3 kernel mode or compact state", []string{"", "0", "1", "compact"}),
		envStrParam("moe_pin_experts", "Pin MoE experts", groupPlacement, "LLAMA_MOE_PIN_EXPERTS", "Pin only MoE expert tensors in RAM", toggleChoices),
		envStrParam("moe_cache_willneed", "MoE cache readahead", groupPlacement, "LLAMA_MOE_CACHE_WILLNEED", "Issue readahead hints for mmap MoE experts", toggleChoices),
		strParam("override_tensor", "Tensor buffer overrides", groupPlacement, "--override-tensor", "", "Comma-separated tensor pattern=buffer overrides", nil, true),
		{Name: "device", Label: "Devices", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupPlacement, Advanced: true, Flag: "--device",
			Description: "Target backend devices (e.g. CUDA0,CUDA1, or none)"},
		placeholder("layer", strParam("split_mode", "Split mode", groupPlacement, "--split-mode", "", "How layers split across multiple devices", []string{"", "none", "layer", "row", "tensor"}, true)),
		placeholder("0", intParam("main_gpu", "Main device", groupPlacement, "--main-gpu", "", "", "Primary GPU index for model or cache", 0, 0, 1, true)),
		strParam("tensor_split", "Tensor split", groupPlacement, "--tensor-split", "", "Comma-separated layer proportions across devices", nil, true),
		{Name: "threads", Label: "CPU threads", Type: v1.ParamType_PARAM_TYPE_INT, Default: "-1", Unit: "threads", Min: 1, Step: 1, Group: groupPlacement, Advanced: true, Flag: "--threads",
			Names: []*v1.ParamName{{Value: "-1", Label: "every core"}}, Description: "CPU threads for generation; -1 uses all cores"},
		placeholder("same as threads", intParam("threads_batch", "Batch threads", groupPlacement, "--threads-batch", "", "threads", "CPU threads used for prompt processing", 1, 0, 1, true)),
		strParam("numa", "NUMA strategy", groupPlacement, "--numa", "", "NUMA memory and thread placement strategy", []string{"", "distribute", "isolate", "numactl"}, true),
		placeholder("auto", strParam("load_mode", "Weight loading", groupPlacement, "--load-mode", "", "Weight loading strategy (mmap, mlock, dio, none)", llamaLoadModes, true)),
		placeholder("auto", strParam("lazy_mode", "Lazy tensor reads", groupPlacement, "--lazy-mode", "", "Read embedding rows from disk on demand", []string{"", "on", "auto", "off"}, true)),
		placeholder("on", switchParam("kv_offload", "Cache on device", groupPlacement, "Keep KV cache buffers on device")),
		placeholder("on", switchParam("op_offload", "Offload host operations", groupPlacement, "Run host tensor operations on device")),
		placeholder("on", switchParam("repack", "Weight repacking", groupPlacement, "Repack weights for CPU backend kernels")),
		boolParam("no_host", "Bypass host buffers", groupPlacement, "--no-host", "Bypass host buffer to use extra buffer types"),
		placeholder("4096", intParam("fit_ctx", "Fit context floor", groupPlacement, "--fit-ctx", "", "tokens", "Minimum context length floor when fitting memory", 256, contextSpan, 256, true)),
		placeholder("1024", strParam("fit_target", "Fit margin", groupPlacement, "--fit-target", "", "Free VRAM margin in MiB per device", nil, true)),
		{Name: "cache_type_k", Label: "Key cache type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaCacheChoices, Group: groupCache, Flag: "--cache-type-k",
			Placeholder: "f16", Description: "Data type for KV key cache"},
		{Name: "cache_type_v", Label: "Value cache type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaCacheChoices, Group: groupCache, Flag: "--cache-type-v",
			Placeholder: "f16", Description: "Value cache type; quantized needs flash attention"},
		{Name: "flash_attn", Label: "Flash attention", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "auto", Choices: []string{"auto", "on", "off"}, Group: groupCache, Flag: "--flash-attn",
			Description: "Use flash attention kernels"},
		{Name: "cache_ram", Label: "Prompt cache in RAM", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "MiB", Min: 0, Step: 1024, Group: groupCache, Advanced: true, Flag: "--cache-ram",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}, {Value: "-1", Label: "no limit"}}, Placeholder: "8192", Description: "Host RAM limit for prompt cache; 0 off"},
		placeholder("on", switchParam("cache_idle_slots", "Save idle slots", groupCache, "Save idle slot KV states to RAM cache")),
		{Name: "cache_prompt", Label: "Prompt caching", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "on", Choices: switchChoices, Group: groupCache, Advanced: true,
			Description: "Reuse cached prompt prefixes across requests"},
		{Name: "ctx_checkpoints", Label: "Context checkpoints", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "per slot", Min: 0, Max: 256, Step: 1, Group: groupCache, Advanced: true, Flag: "--ctx-checkpoints",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}}, Placeholder: "32", Description: "KV state checkpoints per slot; 0 off"},
		{Name: "checkpoint_min_step", Label: "Checkpoint spacing", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 0, Step: 256, Group: groupCache, Advanced: true, Flag: "--checkpoint-min-step",
			Placeholder: "8192", Description: "Minimum tokens between slot state checkpoints"},
		{Name: "cache_reuse", Label: "Cache reuse chunk", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 0, Step: 32, Group: groupCache, Advanced: true, Flag: "--cache-reuse",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}}, Placeholder: "0", Description: "Minimum chunk size for KV shifting; 0 off"},
		{Name: "n_batch", Label: "Batch size", Type: v1.ParamType_PARAM_TYPE_INT, Default: "2048", Unit: "tokens", Min: 32, Step: 32, Group: groupBatching, Advanced: true, Flag: "--batch-size",
			Description: "Logical prompt batch size; at least n_ubatch"},
		{Name: "n_ubatch", Label: "Micro-batch size", Type: v1.ParamType_PARAM_TYPE_INT, Default: "512", Unit: "tokens", Min: 32, Step: 32, Group: groupBatching, Advanced: true, Flag: "--ubatch-size",
			Description: "Physical micro-batch tokens per forward pass"},
		placeholder("on", switchParam("cont_batching", "Continuous batching", groupBatching, "Decode active slots together in one batch")),
		{Name: "alias", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Advanced: true, Flag: "--alias", Placeholder: "Launch name", Description: "Comma-separated model names accepted by API"},
		{Name: "mmproj", Label: "Projector", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupIdentity, Advanced: true, Flag: "--mmproj", Picks: "projector",
			Description: "Multimodal vision or audio projector file"},
		placeholder("on", switchParam("mmproj_auto", "Projector lookup", groupIdentity, "Load projector file found beside model")),
		placeholder("on", switchParam("mmproj_offload", "Projector on device", groupIdentity, "Run multimodal projector on GPU device")),
		placeholder("the model's own GPU", strParam("mmproj_device", "Projector GPU", groupIdentity, "--mmproj-device", "", "Device for multimodal projector, or none for CPU", nil, true)),
		placeholder("on", switchParam("jinja", "Jinja templates", groupChat, "Enable Jinja chat templates for tool calls")),
		placeholder("Model default", strParam("chat_template", "Chat template", groupChat, "--chat-template", "", "Built-in chat template name or Jinja text", nil, true)),
		{Name: "chat_template_file", Label: "Chat template file", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupChat, Advanced: true, Flag: "--chat-template-file",
			Description: "Path to custom Jinja chat template file"},
		strParam("chat_template_kwargs", "Template arguments", groupChat, "--chat-template-kwargs", "", "JSON object passed to chat template", nil, true),
		placeholder("auto", strParam("reasoning", "Reasoning", groupChat, "--reasoning", "", "Enable reasoning output; auto follows template", []string{"", "auto", "on", "off"}, true)),
		placeholder("auto", strParam("reasoning_format", "Reasoning format", groupChat, "--reasoning-format", "", "How reasoning content is formatted in responses", []string{"", "auto", "none", "deepseek", "deepseek-legacy"}, true)),
		placeholder("the template's default", strParam("reasoning_effort", "Reasoning effort", groupChat, "--reasoning-effort", "", "Reasoning effort level passed to template", nil, true)),
		named("-1", "no limit", placeholder("-1", intParam("reasoning_budget", "Reasoning budget", groupChat, "--reasoning-budget", "", "tokens", "Max thinking tokens; 0 disables, -1 unlimited", 0, 0, 1, true))),
		strParam("reasoning_budget_message", "Budget message", groupChat, "--reasoning-budget-message", "", "Text injected when reasoning budget runs out", nil, true),
		placeholder("on", switchParam("reasoning_preserve", "Preserve reasoning", groupChat, "Keep prior reasoning turns in chat history")),
		placeholder("off", switchParam("skip_chat_parsing", "Skip chat parsing", groupChat, "Leave reasoning and tool calls unparsed")),
		placeholder("on", switchParam("prefill_assistant", "Prefill assistant", groupChat, "Continue a trailing assistant message directly")),
		{Name: ParamStripBillingHeader, Label: "Strip Claude Code billing header", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Group: groupChat, Advanced: true,
			Description: "Strip Claude Code billing header for prefix reuse"},
		boolParam("embedding", "Embeddings only", groupEmbeddings, "--embedding", "Serve embeddings endpoint only"),
		boolParam("reranking", "Reranking", groupEmbeddings, "--reranking", "Serve rerank endpoint for reranker models"),
		placeholder("Model default", strParam("pooling", "Pooling", groupEmbeddings, "--pooling", "", "How token embeddings pool into one vector", []string{"", "none", "mean", "cls", "last", "rank"}, true)),
		scaledIn("lora_scaled", fileList(strParam("lora", "LoRA adapters", groupAdapters, "--lora", "", "Comma-separated LoRA adapter files", nil, true), v1.ParamList_PARAM_LIST_FILES)),
		fileList(strParam("lora_scaled", "Scaled LoRA adapters", groupAdapters, "--lora-scaled", "", "Comma-separated file:scale LoRA adapter pairs", nil, true), v1.ParamList_PARAM_LIST_SCALED),
		listed("lora", "lora_scaled", boolParam("lora_init_without_apply", "Load adapters unapplied", groupAdapters, "--lora-init-without-apply", "Load LoRAs unapplied for per-request selection")),
		scaledIn("control_vector_scaled", fileList(strParam("control_vector", "Control vectors", groupAdapters, "--control-vector", "", "Comma-separated steering control vector files", nil, true), v1.ParamList_PARAM_LIST_FILES)),
		fileList(strParam("control_vector_scaled", "Scaled control vectors", groupAdapters, "--control-vector-scaled", "", "Comma-separated file:scale control vector pairs", nil, true), v1.ParamList_PARAM_LIST_SCALED),
		listed("control_vector", "control_vector_scaled", strParam("control_vector_layer_range", "Control vector layers", groupAdapters, "", "", "Layer range start,end for control vectors", nil, true)),
		placeholder("Model default", strParam("rope_scaling", "RoPE scaling", groupRope, "--rope-scaling", "", "RoPE context scaling method", []string{"", "none", "linear", "yarn"}, true)),
		floatParam("rope_scale", "RoPE scale", groupRope, "--rope-scale", "RoPE context scaling factor", 0, 0, 0.5),
		placeholder("Model default", floatParam("rope_freq_base", "RoPE base", groupRope, "--rope-freq-base", "RoPE base frequency for NTK scaling", 0, 0, 1000)),
		floatParam("rope_freq_scale", "RoPE frequency scale", groupRope, "--rope-freq-scale", "RoPE frequency scaling factor", 0, 0, 0.05),
		placeholder("trained length", intParam("yarn_orig_ctx", "YaRN original context", groupRope, "--yarn-orig-ctx", "", "tokens", "Original training context for YaRN scaling", 0, contextSpan, 256, true)),
		named("-1", "Model default", placeholder("-1", floatParam("yarn_ext_factor", "YaRN extrapolation", groupRope, "--yarn-ext-factor", "YaRN extrapolation factor; 0 full, -1 default", 0, 1, 0.05))),
		placeholder("1", floatParam("yarn_attn_factor", "YaRN attention factor", groupRope, "--yarn-attn-factor", "YaRN attention magnitude scale", 0, 0, 0.05)),
		placeholder("1", floatParam("yarn_beta_slow", "YaRN beta slow", groupRope, "--yarn-beta-slow", "YaRN high-frequency correction dimension", 0, 0, 0.5)),
		placeholder("32", floatParam("yarn_beta_fast", "YaRN beta fast", groupRope, "--yarn-beta-fast", "YaRN low-frequency correction dimension", 0, 0, 0.5)),
		{Name: "spec_type", Label: "Speculative method", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaSpecTypes, Group: groupSpeculative, Advanced: true,
			Placeholder: "from draft header", Description: "Speculative decoding method (draft or n-gram)"},
		{Name: "draft_model", Label: "Draft model", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Picks: "draft",
			Description: "Smaller draft model or MTP head file"},
		drafting(groupSpeculative, &v1.Param{Name: "draft_max", Label: "Draft tokens per round", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 1, Max: 64, Step: 1, Advanced: true,
			Placeholder: "3", Description: "Maximum draft tokens per verification round"}),
		drafting(groupSpeculative, placeholder("0", intParam("draft_min", "Fewest draft tokens", "", "", "", "tokens", "Minimum draft tokens per round", 0, 64, 1, true))),
		drafting(groupSpeculative, placeholder("0", floatParam("draft_p_min", "Draft probability floor", "", "", "Stop drafting below this token probability", 0, 1, 0.05))),
		drafting(groupSpeculative, placeholder("0.1", floatParam("draft_p_split", "Draft split probability", "", "", "Probability threshold for draft tree splits", 0, 1, 0.05))),
		drafting(groupDraft, placeholder("auto", strParam("draft_layers", "Draft GPU layers", "", "", "", "Draft layers on GPU (number, auto, or all)", nil, true))),
		drafting(groupDraft, placeholder("same as device", strParam("draft_device", "Draft devices", "", "", "", "Comma-separated devices for draft model, or none", nil, true))),
		drafting(groupDraft, placeholder("f16", strParam("draft_cache_type_k", "Draft key cache type", "", "", "", "Key cache type for draft model", llamaCacheChoices, true))),
		drafting(groupDraft, placeholder("f16", strParam("draft_cache_type_v", "Draft value cache type", "", "", "", "Value cache type for draft model", llamaCacheChoices, true))),
		drafting(groupDraft, placeholder("same as threads", intParam("draft_threads", "Draft threads", "", "", "", "threads", "CPU threads for draft generation", 1, 0, 1, true))),
		drafting(groupDraft, placeholder("as draft threads", intParam("draft_threads_batch", "Draft batch threads", "", "", "", "threads", "CPU threads for draft prompt processing", 1, 0, 1, true))),
		drafting(groupDraft, placeholder("same as n_ubatch", intParam("draft_n_ubatch", "Draft micro-batch", "", "--spec-draft-n-ubatch", "", "tokens", "Physical micro-batch size for draft context", 0, 0, 32, true))),
		drafting(groupSpeculative, placeholder("greedy", strParam("draft_sampling", "Draft sampling", "", "--spec-draft-sampling", "", "Draft token selection (greedy or probabilistic)", []string{"", "greedy", "probabilistic"}, true))),
		drafting(groupDraft, placeholder("on", switchParam("draft_backend_sampling", "Draft sampling on device", "", "Run draft sampling on accelerator backend"))),
		drafting(groupDraft, boolParam("draft_cpu_moe", "Draft experts on CPU", "", "", "Keep all draft MoE experts in RAM")),
		drafting(groupDraft, intParam("draft_n_cpu_moe", "Draft expert layers on CPU", "", "", "", "layers", "First N draft MoE layers kept on CPU", 0, 0, 1, true)),
		drafting(groupDraft, strParam("draft_override_tensor", "Draft tensor overrides", "", "", "", "Comma-separated pattern=buffer overrides for draft model", nil, true)),
		envStrParam("target_greedy_argmax", "Target greedy argmax", groupSpeculative, "LLAMA_TARGET_GREEDY_ARGMAX", "Run target greedy argmax verification on GPU", toggleChoices),
		envStrParam("draft_gpu_argmax", "Draft GPU argmax", groupDraft, "LLAMA_DRAFT_GPU_ARGMAX", "Run draft greedy token argmax on GPU", toggleChoices),
		envStrParam("spec_verify_buckets", "Speculative verify buckets", groupSpeculative, "LLAMA_SPEC_VERIFY_BUCKETS", "Token batch buckets for speculative verification graphs", nil),
		placeholder("48", ngram("ngram-mod", "ngram_mod_n_min", "N-gram mod fewest tokens", "--spec-ngram-mod-n-min", "Fewest tokens ngram-mod drafts")),
		placeholder("64", ngram("ngram-mod", "ngram_mod_n_max", "N-gram mod most tokens", "--spec-ngram-mod-n-max", "Most tokens ngram-mod drafts")),
		placeholder("24", ngram("ngram-mod", "ngram_mod_n_match", "N-gram mod lookup length", "--spec-ngram-mod-n-match", "Lookup length for ngram-mod")),
		placeholder("12", ngram("ngram-simple", "ngram_simple_size_n", "N-gram simple lookup length", "--spec-ngram-simple-size-n", "Lookup n-gram length for ngram-simple")),
		placeholder("48", ngram("ngram-simple", "ngram_simple_size_m", "N-gram simple draft length", "--spec-ngram-simple-size-m", "Draft m-gram length for ngram-simple")),
		placeholder("1", ngram("ngram-simple", "ngram_simple_min_hits", "N-gram simple fewest hits", "--spec-ngram-simple-min-hits", "Fewest hits before ngram-simple drafts")),
		placeholder("12", ngram("ngram-map-k", "ngram_map_k_size_n", "N-gram map-k lookup length", "--spec-ngram-map-k-size-n", "Lookup n-gram length for ngram-map-k")),
		placeholder("48", ngram("ngram-map-k", "ngram_map_k_size_m", "N-gram map-k draft length", "--spec-ngram-map-k-size-m", "Draft m-gram length for ngram-map-k")),
		placeholder("1", ngram("ngram-map-k", "ngram_map_k_min_hits", "N-gram map-k fewest hits", "--spec-ngram-map-k-min-hits", "Fewest hits before ngram-map-k drafts")),
		placeholder("12", ngram("ngram-map-k4v", "ngram_map_k4v_size_n", "N-gram map-k4v lookup length", "--spec-ngram-map-k4v-size-n", "Lookup n-gram length for ngram-map-k4v")),
		placeholder("48", ngram("ngram-map-k4v", "ngram_map_k4v_size_m", "N-gram map-k4v draft length", "--spec-ngram-map-k4v-size-m", "Draft m-gram length for ngram-map-k4v")),
		placeholder("1", ngram("ngram-map-k4v", "ngram_map_k4v_min_hits", "N-gram map-k4v fewest hits", "--spec-ngram-map-k4v-min-hits", "Fewest hits before ngram-map-k4v drafts")),
		method("ngram-cache", &v1.Param{Name: "lookup_cache_static", Label: "Static lookup cache", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Flag: "--lookup-cache-static", Description: "Read-only n-gram cache file for ngram-cache"}),
		method("ngram-cache", &v1.Param{Name: "lookup_cache_dynamic", Label: "Dynamic lookup cache", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Flag: "--lookup-cache-dynamic", Description: "Writable n-gram cache updated during generation"}),
		placeholder("600", intParam("timeout", "Request timeout", groupServer, "--timeout", "", "seconds", "Server read and write timeout in seconds", 0, 0, 30, true)),
		named("-1", "every core", placeholder("-1", intParam("threads_http", "HTTP threads", groupServer, "--threads-http", "", "threads", "HTTP server threads; -1 uses core count", 1, 0, 1, true))),
		named("-1", "never", placeholder("-1", intParam("sleep_idle_seconds", "Sleep when idle", groupServer, "--sleep-idle-seconds", "", "seconds", "Idle seconds before unloading model; -1 never", 0, 0, 60, true))),
		boolParam("props", "Settings changes over the API", groupServer, "--props", "Allow clients to modify settings via /props"),
		{Name: "media_path", Label: "Media directory", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupServer, Advanced: true, Flag: "--media-path", Directory: true,
			Description: "Local directory for relative media file URLs"},
		{Name: "log_verbosity", Label: "Log level", Type: v1.ParamType_PARAM_TYPE_INT, Default: "3", Min: 0, Max: 5, Step: 1, Group: groupDiagnostics, Advanced: true, Flag: "--log-verbosity",
			Description: "Log verbosity (0 generic to 5 debug)"},
		placeholder("auto", strParam("log_colors", "Log colors", groupDiagnostics, "--log-colors", "", "ANSI color output mode for server logs", []string{"", "auto", "on", "off"}, true)),
		placeholder("on", switchParam("log_prefix", "Log prefix", groupDiagnostics, "Prefix each log line with severity level")),
		placeholder("on", switchParam("log_timestamps", "Log timestamps", groupDiagnostics, "Add timestamps to each log line")),
		boolParam("verbose_prompt", "Log prompts", groupDiagnostics, "--verbose-prompt", "Log every prompt and its token IDs"),
		boolParam("no_warmup", "Skip warmup", groupDiagnostics, "--no-warmup", "Skip empty warmup pass at startup"),
		boolParam("no_perf", "Skip timings", groupDiagnostics, "--no-perf", "Omit performance timings from server logs"),
		boolParam("check_tensors", "Check tensors", groupDiagnostics, "--check-tensors", "Validate tensor values for NaNs during loading"),
		strParam("override_kv", "Metadata overrides", groupDiagnostics, "--override-kv", "", "Comma-separated key=type:value GGUF metadata overrides", nil, true),
		named("-1", "random", placeholder("-1", intParam("seed", "Seed", groupDiagnostics, "--seed", "", "", "Sampling seed; -1 for random", 0, 0, 1, true))),
		boolParam("offline", "Offline", groupDiagnostics, "--offline", "Disable network access; use local cache only"),
		{Name: "cuda_disable_graphs", Label: "Disable CUDA graphs", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupDiagnostics, Advanced: true, Env: "GGML_CUDA_DISABLE_GRAPHS",
			Description: "Disable CUDA graphs (slower decode, avoids driver crashes)"},
		envStrParam("chonk_graph_cache", "Chonk graph cache", groupDiagnostics, "LLAMA_CHONK_GRAPH_CACHE", "Enable persistent CUDA graph cache for MoE", toggleChoices),
		envIntParam("cuda_graph_slots", "CUDA graph slots", groupDiagnostics, "LLAMA_CUDA_GRAPH_SLOTS", "Maximum cached CUDA graph slots", 1, 128, 1),
		envStrParam("moe_cache_stats", "MoE cache stats", groupDiagnostics, "LLAMA_MOE_CACHE_STATS", "Emit MOE_CACHE_STATS telemetry lines to logs", toggleChoices),
		envStrParam("chonk_profile", "Chonk graph profile", groupDiagnostics, "LLAMA_CHONK_PROFILE", "Emit CHONK_PROFILE graph cache statistics to logs", toggleChoices),
	}
}

// Params llama.cpp took once and the launch now sets itself
func (LlamaCpp) Retired() []string { return []string{"metrics"} }

func (r LlamaCpp) Launch(in Launch) (*Command, error) {
	weights := in.Artifacts["weights"]
	if weights == "" {
		weights = in.Model.GetPath()
	}
	p := in.Params.Clone()
	if p.Str("alias") == "" {
		p["alias"] = in.Name
	}
	// A stored projector that writes audio loads with its model, which serves nothing without it
	if own := in.Artifacts[llamaProjectorArtifact]; own != "" && llamaOwnProjector(p) {
		if speaks, _ := projectorSpeech(own); speaks {
			p["mmproj"] = own
		}
	}
	// Host placement hides accelerators and leaves the device list to the params
	hostOnly := in.Placement == v1.Placement_PLACEMENT_HOST
	if hostOnly && p.Str("device") == "" {
		p["device"] = "none"
	}
	if err := validateChonkLaunch(in, p); err != nil {
		return nil, err
	}
	var mmprojDev string
	if switchOn(p, "mmproj_offload", true) {
		mmprojDev = p.Str("mmproj_device")
	}
	draftDev := p.Str("draft_device")
	args := []string{"--model", weights, "--host", in.Host, "--port", strconv.Itoa(in.Port)}
	spec, specEmitted := llamaSpeculative(in, p)
	switches, switchEmitted := switchFlags(p, llamaSwitches)
	layers, layersEmitted := llamaControlLayers(p)
	loadMode, loadModeEmitted, err := llamaLoadMode(in, p)
	if err != nil {
		return nil, err
	}
	flags, env, emitted := Flags(r.Params(), p)
	mirrorNemochonkPrefetch(env, in.Params, in.Descriptor)
	// The metrics endpoint the gateway reads queued and running requests from
	flags = append(flags, "--metrics")
	emitted["metrics"] = "true"
	flags = append(flags, spec...)
	flags = append(flags, switches...)
	flags = append(flags, layers...)
	flags = append(flags, loadMode...)
	maps.Copy(emitted, specEmitted)
	maps.Copy(emitted, switchEmitted)
	maps.Copy(emitted, layersEmitted)
	maps.Copy(emitted, loadModeEmitted)
	// A slot count set to llama.cpp's own pick is no count, so its log gives the one picked
	if p.Int("n_parallel") < 0 {
		delete(emitted, "n_parallel")
	}
	// The slot listing the router sums KV use from, on builds that serve it only when asked
	if has(in.InstallRecord, factSlotsFlag) {
		flags = append(flags, in.InstallRecord.GetFacts()[factSlotsFlag])
		emitted["slots"] = "on"
	}
	cmd := &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted}
	if hostOnly {
		hideDevices(env)
		return cmd, nil
	}
	if err := pinLlamaDevices(cmd, in, mmprojDev, draftDev); err != nil {
		return nil, err
	}
	autoFillCTAs(in, in.Params, cmd.Devices, env, emitted)
	return cmd, nil
}

// llamaLoadMode removes load_mode from p and renders the weight loading arguments for this install.
func llamaLoadMode(in Launch, p estimate.Params) ([]string, map[string]string, error) {
	mode := strings.TrimSpace(p.Str("load_mode"))
	delete(p, "load_mode")
	if mode == "" {
		return nil, map[string]string{}, nil
	}
	if !slices.Contains(llamaLoadModes, mode) {
		return nil, nil, fmt.Errorf("%w: unsupported load_mode %q", ErrParam, mode)
	}
	args, err := loadModeArgs(in.InstallRecord, mode)
	if err != nil {
		return nil, nil, err
	}
	return args, map[string]string{"load_mode": mode}, nil
}

// The control vector layer range as its two arguments, start and end, from the one param
func llamaControlLayers(p estimate.Params) ([]string, map[string]string) {
	v := strings.TrimSpace(p.Str("control_vector_layer_range"))
	delete(p, "control_vector_layer_range")
	ends := strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' })
	if len(ends) == 0 {
		return nil, map[string]string{}
	}
	return append([]string{"--control-vector-layer-range"}, ends...), map[string]string{"control_vector_layer_range": strings.Join(ends, ",")}
}

// Speculative flags as the params say them and this install spells them, an unset method left to llama.cpp
func llamaSpeculative(in Launch, p estimate.Params) ([]string, map[string]string) {
	method, draft := p.Str("spec_type"), llamaFile(p, "draft_model")
	delete(p, "spec_type")
	delete(p, "draft_model")
	var args []string
	emitted := map[string]string{}
	if method != "" {
		args = append(args, "--spec-type", method)
		emitted["spec_type"] = method
	}
	if draft != "" {
		args = append(args, flagOf(in.InstallRecord, factDraftModel), draft)
		emitted["draft_model"] = draft
	}
	for _, f := range llamaDraftFlags {
		value, ok := p[f.param]
		delete(p, f.param)
		if !ok || value == nil {
			continue
		}
		switch v := value.(type) {
		case bool:
			if v {
				args = append(args, flagOf(in.InstallRecord, f.fact))
				emitted[f.param] = "true"
			}
		case string:
			if strings.TrimSpace(v) == "" {
				continue
			}
			args = append(args, flagOf(in.InstallRecord, f.fact), v)
			emitted[f.param] = v
		default:
			text := fmt.Sprint(v)
			args = append(args, flagOf(in.InstallRecord, f.fact), text)
			emitted[f.param] = text
		}
	}
	return args, emitted
}

// The method llama.cpp reads from a named draft file's header, draft-mtp for an MTP head file, none for any other
func llamaDraftMethod(s *estimate.Scope) string {
	d := s.Draft
	if d == nil || llamaFile(s.Params, "draft_model") == "" {
		return ""
	}
	if llamaHeads(d) || llamaHeadSidecar(d) {
		return "draft-mtp"
	}
	return ""
}

// Whether the model's file carries MTP heads, either past its trunk or as a standalone head file
func llamaHeads(d *v1.Descriptor) bool {
	draftLayers := formats.ParamsOf(d.GetParams()).DraftLayers > 0
	if llamaHasDraftGroup(d) {
		return draftLayers || !llamaTrunk(d)
	}
	return draftLayers && !llamaTrunk(d)
}

// Whether d contains draft tensor groups read from its own file
func llamaHasDraftGroup(d *v1.Descriptor) bool {
	for _, g := range d.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT && g.GetId() != llamaDraftGroup {
			return true
		}
	}
	return false
}

// Whether d's architecture or metadata identifies an MTP or assistant head file
func llamaHeadSidecar(d *v1.Descriptor) bool {
	arch := strings.ToLower(strings.TrimSpace(d.GetArchitecture()))
	if slices.Contains(llamaHeadArchs, arch) || strings.Contains(arch, "mtp") || strings.HasSuffix(arch, "-assistant") || strings.HasSuffix(arch, "_assistant") {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(d.GetMetadata()["general.type"]), "mtp")
}

// The file a path param names, empty when it names none
func llamaFile(p estimate.Params, name string) string {
	if v := strings.TrimSpace(p.Str(name)); !strings.EqualFold(v, None) {
		return v
	}
	return ""
}

func (LlamaCpp) Health() Health {
	return Health{Path: "/health", Interval: time.Second, SlowAfter: 10 * time.Minute}
}
func (LlamaCpp) StopGrace() time.Duration { return 15 * time.Second }
func (LlamaCpp) Triage() []triage.Set     { return []triage.Set{triage.LlamaCpp{}} }

func (LlamaCpp) Probes() []Probe {
	return append([]Probe{
		{Key: "version", Args: []string{"--version"}, Parse: func(out string) (string, bool) {
			for _, line := range strings.Split(out, "\n") {
				if i := strings.Index(line, "version:"); i >= 0 {
					if f := strings.Fields(line[i+len("version:"):]); len(f) > 0 {
						return f[0], true
					}
				}
			}
			return "", false
		}},
		{Key: "devices", Args: []string{"--list-devices"}, Parse: func(out string) (string, bool) {
			var names []string
			for _, line := range strings.Split(out, "\n") {
				// Indented device lines start with a backend ID, such as CUDA0.
				if !strings.HasPrefix(line, "  ") {
					continue
				}
				name, _, ok := strings.Cut(strings.TrimSpace(line), ": ")
				if ok && name != "" && !strings.ContainsAny(name, " \t") {
					names = append(names, name)
				}
			}
			return strings.Join(names, ","), len(names) > 0
		}},
	}, llamaShapeProbes()...)
}

// Parses model, KV cache, and compute buffer allocations for device and host backends. Buffers on
// RPC backends are the tensors the head streamed to stages. The transport a seat negotiated, when
// a line names it, is a measurement too.
// What a llama.cpp log says about memory: the weight, cache, and compute buffers it allocated on
// each side, summed per side; the allocations that failed, summed per side under <side>.failed;
// and from the memory breakdown it prints, each device side's total, free, and unaccounted bytes
// as of the latest print. The side is the process's own device, its host, or an rpc device
func (LlamaCpp) Measure(lines []string) []*v1.Measurement {
	var m measurements
	// The bytes of the device allocation a backend last logged as refused
	var refused uint64
	breakdowns := map[string]breakdownEntry{}
	var breakdownKeys []string
	for _, line := range lines {
		for _, b := range llamaBuffers {
			i := strings.Index(line, b.phrase)
			if i < 0 {
				continue
			}
			fields := strings.Fields(line[:i])
			if len(fields) == 0 {
				continue
			}
			n, ok := bytesAfter(line, b.phrase)
			if !ok {
				continue
			}
			m.add(memorySide(fields[len(fields)-1])+"."+b.what, n, line)
		}
		if n, ok := bytesAfter(line, ": allocating "); ok && strings.Contains(line, " failed") {
			m.add("device.failed", n, line)
			refused = n
		}
		if i := strings.Index(line, "failed to allocate "); i >= 0 {
			fields := strings.Fields(line[i+len("failed to allocate "):])
			if len(fields) >= 5 && fields[1] == "buffer" && fields[2] == "of" && fields[3] == "size" {
				n, err := strconv.ParseUint(strings.TrimRight(fields[4], ",.;"), 10, 64)
				side := memorySide(fields[0])
				// The allocator names the buffer its backend just refused, the same bytes a second time
				again := side == "device" && refused > 0 && max(n, refused)-min(n, refused) < 1<<20
				if err == nil && !again {
					m.add(side+".failed", n, line)
				}
				refused = 0
			}
		}
		if entry, ok := breakdownRow(line); ok {
			key := entry.side + "\x00" + entry.device
			if _, seen := breakdowns[key]; !seen {
				breakdownKeys = append(breakdownKeys, key)
			}
			breakdowns[key] = entry
		}
	}
	if len(breakdownKeys) > 0 {
		type sideSum struct {
			hasTotals                                         bool
			total, free, self, model, context, compute, unacc uint64
			line                                              string
		}
		sums := map[string]*sideSum{}
		var sides []string
		for _, key := range breakdownKeys {
			e := breakdowns[key]
			sum, ok := sums[e.side]
			if !ok {
				sum = &sideSum{}
				sums[e.side] = sum
				sides = append(sides, e.side)
			}
			if e.hasTotals {
				sum.hasTotals = true
				sum.total += e.total
				sum.free += e.free
				sum.unacc += e.unaccounted
			}
			sum.self += e.self
			sum.model += e.model
			sum.context += e.context
			sum.compute += e.compute
			sum.line = e.line
		}
		for _, side := range sides {
			sum := sums[side]
			if sum.hasTotals {
				m.set(side+".total", sum.total<<20, sum.line)
				m.set(side+".free", sum.free<<20, sum.line)
				m.set(side+".unaccounted", sum.unacc<<20, sum.line)
			}
			if sum.self > 0 {
				m.set(side+".self", sum.self<<20, sum.line)
			}
			for _, part := range []struct {
				what string
				mib  uint64
			}{
				{"weights", sum.model},
				{"cache", sum.context},
				{"compute", sum.compute},
			} {
				if part.mib == 0 {
					continue
				}
				if _, exists := m.byKey[side+"."+part.what]; !exists {
					m.set(side+"."+part.what, part.mib<<20, sum.line)
				}
			}
		}
	}
	appendChonkMeasurements(&m, lines)
	return append(m.list, transportMeasurement(lines)...)
}

type breakdownEntry struct {
	side        string
	device      string
	hasTotals   bool
	total       uint64
	free        uint64
	self        uint64
	model       uint64
	context     uint64
	compute     uint64
	unaccounted uint64
	line        string
}

// The buffer allocation phrases llama.cpp logs and what each one measures
var llamaBuffers = []struct{ phrase, what string }{
	{" model buffer size = ", "weights"},
	{" KV buffer size = ", "cache"},
	{" RS buffer size = ", "cache"},
	{" compute buffer size = ", "compute"},
}

// The side a ggml backend or device name belongs to
func memorySide(backend string) string {
	switch {
	case strings.HasPrefix(backend, "CPU"), strings.HasSuffix(backend, "_Host"), backend == "Host":
		return "host"
	case strings.HasPrefix(backend, "RPC"):
		return "rpc"
	}
	return "device"
}

// Parses one row of llama.cpp's memory breakdown table: a 7-number device row
// (total = free + (self = model + context + compute) + unaccounted) or a 4-number host row
// (self = model + context + compute), in MiB. Negative unaccounted values clamp to zero.
func breakdownRow(line string) (breakdownEntry, bool) {
	if !strings.Contains(line, "memory_breakdown") {
		return breakdownEntry{}, false
	}
	cells := strings.Split(line, "|")
	if len(cells) < 3 {
		return breakdownEntry{}, false
	}
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cells[1]), "-"))
	if name == "" {
		return breakdownEntry{}, false
	}
	var numbers []uint64
	for _, f := range strings.FieldsFunc(cells[2], func(r rune) bool { return r == ' ' || r == '=' || r == '+' || r == '(' || r == ')' }) {
		n, err := strconv.ParseInt(f, 10, 64)
		if err != nil {
			return breakdownEntry{}, false
		}
		if n < 0 {
			n = 0
		}
		numbers = append(numbers, uint64(n))
	}
	side := memorySide(strings.Fields(name)[0])
	switch len(numbers) {
	case 7:
		return breakdownEntry{
			side:        side,
			device:      name,
			hasTotals:   true,
			total:       numbers[0],
			free:        numbers[1],
			self:        numbers[2],
			model:       numbers[3],
			context:     numbers[4],
			compute:     numbers[5],
			unaccounted: numbers[6],
			line:        line,
		}, true
	case 4:
		return breakdownEntry{
			side:    side,
			device:  name,
			self:    numbers[0],
			model:   numbers[1],
			context: numbers[2],
			compute: numbers[3],
			line:    line,
		}, true
	default:
		return breakdownEntry{}, false
	}
}

// A cache type param's value, llama.cpp's own f16 when it is empty
func llamaCacheType(p estimate.Params, name string) string {
	if t := p.Str(name); t != "" {
		return t
	}
	return "f16"
}

// Bytes per cache element for a llama.cpp cache type, defaulting to f16 for unrecognized types
func llamaCacheWidth(name string) float64 {
	if w, ok := llamaCacheBytes[name]; ok {
		return w
	}
	return 2
}

// Whether the speculative method drafts with MTP heads, which llama.cpp then loads
func llamaMTP(p estimate.Params) bool { return slices.Contains(llamaMTPMethods, p.Str("spec_type")) }

// Cache elements per token the draft model keeps, its trunk's layers or the heads of a heads only file.
// Returns zero without erroring when the draft architecture's cache cannot be sized from its header.
func llamaDraftElements(s *estimate.Scope, run archs.Run) (float64, error) {
	d := s.Draft
	if d == nil || slices.Contains(llamaSharedCacheArchs, strings.ToLower(d.GetArchitecture())) || s.DraftFamily == nil {
		return 0, nil
	}
	p := formats.ParamsOf(d.GetParams())
	if llamaTrunk(d) {
		layers, err := s.DraftFamily.CacheLayers(p, run)
		if err != nil {
			return 0, nil
		}
		var total float64
		for _, g := range d.GetGroups() {
			if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER && g.GetLayer() >= 0 && int(g.GetLayer()) < len(layers) && layers[g.GetLayer()] > 0 {
				total += layers[g.GetLayer()]
			}
		}
		return total, nil
	}
	var numbered []int32
	hasLayerless := false
	for _, g := range d.GetGroups() {
		if g.GetKind() != v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT || g.GetId() == llamaDraftGroup {
			continue
		}
		if g.GetLayer() >= 0 {
			numbered = append(numbered, g.GetLayer())
		} else {
			hasLayerless = true
		}
	}
	if len(numbered) == 0 && !hasLayerless {
		return 0, nil
	}
	if !(p.Layers >= 1) {
		switch {
		case int(p.DraftLayers) > 0:
			p.Layers = float64(int(p.DraftLayers))
		case len(numbered) > 0:
			p.Layers = float64(len(numbered))
		default:
			p.Layers = 1
		}
	}
	layers, err := s.DraftFamily.CacheLayers(p, run)
	if err != nil || len(layers) == 0 {
		return 0, nil
	}
	var total float64
	if len(numbered) > 0 {
		for i, layer := range numbered {
			idx := int(layer)
			if idx >= len(layers) {
				idx = min(i, len(layers)-1)
			}
			if v := layers[idx]; v > 0 {
				total += v
			}
		}
		return total, nil
	}
	count := 1
	if n := int(p.DraftLayers); n > 0 {
		count = min(n, len(layers))
	}
	for _, v := range layers[len(layers)-count:] {
		if v > 0 {
			total += v
		}
	}
	return total, nil
}

// Whether a draft file holds trunk layers, a model of its own rather than heads alone
func llamaTrunk(d *v1.Descriptor) bool {
	for _, g := range d.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER {
			return true
		}
	}
	return false
}

// Bytes the draft model loads, its heads left on disk unless the method drafts with them
func llamaDraftWeights(s *estimate.Scope) uint64 {
	d := s.Draft
	if d == nil {
		return 0
	}
	trunk := llamaTrunk(d)
	var total uint64
	for _, g := range d.GetGroups() {
		if trunk && g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT && !llamaMTP(s.Params) {
			continue
		}
		total += g.GetBytes()
	}
	return total
}

// Adds the projector and draft files the params name to the descriptor, each as one group
func llamaWiden(s *estimate.Scope) {
	widened := proto.Clone(s.Descriptor).(*v1.Descriptor)
	add := func(id string, kind v1.TensorGroupKind, bytes uint64) {
		widened.Groups = append(widened.Groups, &v1.TensorGroup{Id: id, Kind: kind, Layer: -1, Bytes: bytes})
		widened.TotalBytes += bytes
	}
	if path := llamaFile(s.Params, "mmproj"); path != "" {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			add(llamaProjectorGroup, v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, uint64(info.Size()))
		}
	}
	if path := llamaFile(s.Params, "draft_model"); path != "" {
		var bytes uint64
		if s.Draft != nil {
			bytes = llamaDraftWeights(s)
		}
		if bytes == 0 {
			if info, err := os.Stat(path); err == nil && !info.IsDir() {
				bytes = uint64(info.Size())
			}
		}
		if s.Draft != nil || bytes > 0 {
			add(llamaDraftGroup, v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, bytes)
		}
	}
	s.Descriptor = widened
}

func (LlamaCpp) Policy() *estimate.Policy {
	device := v1.PoolKind_POOL_KIND_DEVICE
	return &estimate.Policy{
		// The head carries every crossing itself in float32, the prompt goes through the stages in one
		// pass, and a relay writes the cache to disk on one seat and reads it on the other.
		Shapes: &estimate.ShapeFacts{Ring: false, ActivationBytes: 4, ChunksInFlight: 1, RelayOverlap: false, RelayDisk: true, ReductionsPerLayer: 2, ChainAggregate: false, ChainSpeculative: true, Handoff: estimate.HandoffLlamaSlot, DraftTokens: 3},
		Groups: []estimate.GroupRule{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Pool: v1.PoolKind_POOL_KIND_HOST},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Pool: device, Param: "n_gpu_layers", SpillPriority: 10},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, Pool: device, Param: "n_gpu_layers", SpillPriority: 10},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Pool: device, Param: "n_cpu_moe", ParamCountsHost: true, ParamIndexesLayer: true, SpillPriority: 1, Requires: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER},
			// Only the projector file the param names loads, whole and on device unless offloaded to host
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, Pool: device, Loaded: llamaProjectorLoads, PoolOf: llamaProjectorPool},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Pool: device, Loaded: llamaProjectorLoads, PoolOf: llamaProjectorPool},
			// MTP heads load with draft-mtp, a named draft model always
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, Pool: device, PoolOf: llamaDraftPool, Loaded: func(s *estimate.Scope, g *v1.TensorGroup) bool {
				return g.GetId() == llamaDraftGroup || llamaMTP(s.Params)
			}},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Pool: device},
		},
		CacheBytes: func(s *estimate.Scope) uint64 {
			k, v := llamaCacheWidth(llamaCacheType(s.Params, "cache_type_k")), llamaCacheWidth(llamaCacheType(s.Params, "cache_type_v"))
			return uint64(float64(s.Params.Int("n_ctx")) * s.CachePerToken * (k + v) / 2)
		},
		// A draft or MTP context holds the whole context in f16 over the layers it runs
		GroupCache: func(s *estimate.Scope, g *v1.TensorGroup) (uint64, error) {
			if g.GetKind() != v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT {
				return 0, nil
			}
			run := llamaRun(s.Params)
			if g.GetId() == llamaDraftGroup {
				elems, err := llamaDraftElements(s, run)
				return uint64(run.Context * elems * llamaDraftCacheBytes), err
			}
			if g.GetLayer() < 0 || int(g.GetLayer()) >= len(s.CacheLayers) {
				return 0, nil
			}
			return uint64(run.Context * s.CacheLayers[g.GetLayer()] * llamaDraftCacheBytes), nil
		},
		// The cache stays in system memory under --no-kv-offload, whichever layers the device holds
		CacheOnHost: func(s *estimate.Scope) bool { return s.Params.Str("kv_offload") == "off" },
		// Compute scratch buffers scaling with context and micro-batch size, included in OverheadBytes.
		ComputeBytes: llamaComputeBytes,
		// Device context, compute buffer, and expert cache estimate, fitted to CUDA runs with flash attention.
		OverheadBytes: func(s *estimate.Scope) uint64 {
			moeCache := uint64(max(s.Params.Int("moe_cache_mib"), 0)) << 20
			return 384*(1<<20) + llamaComputeBytes(s) + moeCache
		},
		Margin: llamaMargin,
		RecurrentBytes: func(s *estimate.Scope) uint64 {
			return archs.RecurrentStateBytes(s.Model, llamaRun(s.Params), archs.RecurrentOptions{
				CompactGDP:    strings.EqualFold(strings.TrimSpace(s.Params.Str("nemochonk_gdp3")), "compact"),
				RollbackDepth: llamaRollbackDepth(s.Params),
			})
		},
		Analyze:      llamaAnalyze,
		ContextParam: "n_ctx",
		ContextMin:   llamaFitContext,
		ContextFloor: func(s *estimate.Scope) int64 { return s.Params.Int("fit_ctx") },
		ContextStep:  256,
		ContextMax:   func(s *estimate.Scope) int64 { return int64(s.Model.ContextTrain) },
		// Parallel sequences each get the trained length, as llama.cpp splits an unset context over them, one shared pool when unified
		ContextScale: llamaSequences,
		ContextFits:  llamaFits,
		Deferred:     map[string]func([]string) (string, bool){"n_ctx": llamaContext, "n_parallel": llamaSlots, "kv_unified": llamaUnified},
		Stated:       map[string]func([]string) (string, bool){"n_gpu_layers": llamaOffloaded, "n_cpu_moe": llamaCPUMoE},
		HostReserve:  llamaPromptCache,
		States: func(s *estimate.Scope) []*v1.ParamState {
			threads := cpuThreads(s.Host)
			gpus := float64(len(host.Kind(s.Host, v1.DeviceKind_DEVICE_KIND_GPU)))
			// The trained length for each parallel sequence, the most llama.cpp keeps per sequence
			trained := s.Model.ContextTrain * float64(llamaSequences(s))
			ctx := float64(s.Params.Int("n_ctx"))
			expertLayers := llamaExpertLayers(s.Descriptor)
			hasExperts := llamaHasExperts(s.Descriptor) || len(expertLayers) > 0
			moeMax := s.Model.Layers
			if len(expertLayers) > 0 {
				moeMax = float64(expertLayers[len(expertLayers)-1] + 1)
			}
			states := []*v1.ParamState{
				bounds("n_ctx", 256, trained, 256),
				bounds("n_parallel", 1, 256, 1),
				bounds("kv_unified_per_slot", 0, s.Model.ContextTrain, 256),
				bounds("slot_prompt_similarity", 0, 1, 0.05),
				bounds("n_predict", 1, ctx, 1),
				bounds("cache_ram", 0, float64(hostMemory(s.Host)>>20), 1024),
				bounds("ctx_checkpoints", 0, 256, 1),
				bounds("checkpoint_min_step", 0, ctx, 256),
				bounds("cache_reuse", 0, ctx, 32),
				bounds("n_gpu_layers", 0, s.Model.Layers, 1),
				bounds("n_cpu_ffn", 0, s.Model.Layers, 1),
				bounds("main_gpu", 0, max(gpus-1, 0), 1),
				bounds("threads", 1, threads, 1),
				bounds("threads_batch", 1, threads, 1),
				bounds("threads_http", 1, threads, 1),
				bounds("fit_ctx", 256, s.Model.ContextTrain, 256),
				bounds("n_batch", 32, ctx, 32),
				bounds("n_ubatch", 32, float64(s.Params.Int("n_batch")), 32),
				bounds("draft_n_ubatch", 0, float64(s.Params.Int("n_batch")), 32),
				bounds("yarn_orig_ctx", 0, s.Model.ContextTrain, 256),
				bounds("reasoning_budget", 0, ctx, 1),
				bounds("log_verbosity", 0, 5, 1),
				bounds("draft_max", 1, 64, 1),
				bounds("draft_min", 0, 64, 1),
				bounds("draft_threads", 1, threads, 1),
				bounds("draft_threads_batch", 1, threads, 1),
			}
			// Omit n_cpu_moe when the descriptor confirms a dense model with no expert layers.
			if hasExperts {
				states = append(states, bounds("n_cpu_moe", 0, moeMax, 1))
			}
			return states
		},
		Shape:   llamaRun,
		Warning: llamaWarning,
		Solve: func(s *estimate.Scope) {
			if method := llamaDraftMethod(s); method != "" && s.Params.Str("spec_type") == "" {
				s.Params["spec_type"] = method
			}
			// --cpu-moe keeps every routed expert on host even when fit is off.
			if s.Params.Bool("cpu_moe") {
				s.Params["n_cpu_moe"] = llamaMaxExpertCutoff(s)
			}
			// With its fit off llama.cpp offloads every layer and keeps every expert beside it unless --cpu-moe is set.
			if !llamaFits(s) {
				if s.Params.IsAuto("n_gpu_layers") {
					s.Params["n_gpu_layers"] = int64(s.Model.Layers) + 1
				}
				if s.Params.IsAuto("n_cpu_moe") && !s.Params.Bool("cpu_moe") {
					s.Params["n_cpu_moe"] = int64(0)
				}
			}
			if !s.Part {
				llamaWiden(s)
			}
		},
	}
}

const (
	// Default micro-batch size used as the baseline for compute-buffer warnings.
	llamaDefaultUBatch = 512
	// Compute buffer thresholds (4 GiB or 15% of device capacity) that trigger an n_ubatch advisory under VRAM pressure.
	llamaComputeWarnBytes = 4 << 30
	llamaComputeWarnShare = 0.15
)

// llamaComputeBytes estimates the n_ubatch-dependent compute scratch buffers.
func llamaComputeBytes(s *estimate.Scope) uint64 {
	ctx, ubatch := float64(max(s.Params.Int("n_ctx"), 0)), float64(max(s.Params.Int("n_ubatch"), 0))
	return uint64(ctx*ubatch*10 + ubatch*s.Model.Embedding*16)
}

// llamaWarning reports unaccounted cache layouts, oversized compute buffers, and unmodeled placement overrides.
func llamaWarning(s *estimate.Scope) string {
	var warnings []string
	if w := llamaSlidingWarning(s); w != "" {
		warnings = append(warnings, w)
	}
	if w := llamaUBatchWarning(s); w != "" {
		warnings = append(warnings, w)
	}
	if w := llamaPlacementOverrideWarning(s); w != "" {
		warnings = append(warnings, w)
	}
	warnings = append(warnings, llamaChonkWarnings(s)...)
	return strings.Join(warnings, ". ")
}

func llamaPlacementOverrideWarning(s *estimate.Scope) string {
	hasOverride := strings.TrimSpace(s.Params.Str("override_tensor")) != ""
	hasCPUFFN := s.Params.Int("n_cpu_ffn") > 0
	switch {
	case hasOverride && hasCPUFFN:
		return "override_tensor and n_cpu_ffn alter tensor placement beyond n_cpu_moe, so planned device and host memory may differ from actual allocation"
	case hasOverride:
		return "override_tensor alters tensor placement beyond n_cpu_moe, so planned device and host memory may differ from actual allocation"
	case hasCPUFFN:
		return "n_cpu_ffn moves dense FFN weights to host memory beyond n_cpu_moe, so planned device and host memory may differ from actual allocation"
	default:
		return ""
	}
}

func llamaExpertLayers(d *v1.Descriptor) []int32 {
	if layers := d.GetExpertLayers(); len(layers) > 0 {
		out := slices.Clone(layers)
		slices.Sort(out)
		return slices.Compact(out)
	}
	var out []int32
	for _, g := range d.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && g.GetLayer() >= 0 {
			out = append(out, g.GetLayer())
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func llamaMaxExpertCutoff(s *estimate.Scope) int64 {
	if layers := llamaExpertLayers(s.Descriptor); len(layers) > 0 {
		return int64(layers[len(layers)-1]) + 1
	}
	var expertGroups int64
	for _, g := range s.Descriptor.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			expertGroups++
		}
	}
	return max(int64(s.Model.Layers), expertGroups, 1)
}

// llamaSlidingWarning reports an unmarked sliding window on unprojected, uncalibrated plans.
func llamaSlidingWarning(s *estimate.Scope) string {
	if s.Projected || (s.CacheRatio > 0 && s.CacheRatio != 1) {
		return ""
	}
	m := s.Model
	if m.SlidingWindow <= 0 || m.NoSliding || m.SlidingPattern > 0 || len(m.SlidingLayers) > 0 || s.Descriptor.GetFamily() != (archs.Default{}).ID() {
		return ""
	}
	return fmt.Sprintf("the header gives %s a sliding window of %d tokens without marking which layers use it, so this uncalibrated estimate sizes every layer at full context", s.Descriptor.GetArchitecture(), int64(m.SlidingWindow))
}

// llamaUBatchWarning advises lowering n_ubatch to 512 when oversized compute buffers coincide with host spill or draft overflow.
func llamaUBatchWarning(s *estimate.Scope) string {
	ubatch := s.Params.Int("n_ubatch")
	if ubatch <= llamaDefaultUBatch {
		return ""
	}
	computeBytes := s.Plan.GetComputeBytes()
	if computeBytes == 0 {
		computeBytes = llamaComputeBytes(s)
	}
	if computeBytes == 0 {
		return ""
	}
	devCap := llamaDeviceCapacity(s)
	if devCap == 0 {
		return ""
	}
	if computeBytes < llamaComputeWarnBytes && float64(computeBytes) < llamaComputeWarnShare*float64(devCap) {
		return ""
	}
	if !llamaUnderPressure(s) {
		return ""
	}
	reclaim := uint64(float64(computeBytes) * float64(ubatch-llamaDefaultUBatch) / float64(ubatch))
	if blocks := llamaReclaimableExpertBlocks(s.Descriptor, reclaim); blocks > 0 {
		unit := "expert blocks"
		if blocks == 1 {
			unit = "expert block"
		}
		return fmt.Sprintf("compute buffers take %s at n_ubatch=%d; lowering n_ubatch to %d reclaims about %s (~%d %s) of device memory", estimate.Human(computeBytes), ubatch, llamaDefaultUBatch, estimate.Human(reclaim), blocks, unit)
	}
	return fmt.Sprintf("compute buffers take %s at n_ubatch=%d; lowering n_ubatch to %d reclaims about %s of device memory", estimate.Human(computeBytes), ubatch, llamaDefaultUBatch, estimate.Human(reclaim))
}

// llamaDeviceCapacity returns the total capacity of primary device or unified pools.
func llamaDeviceCapacity(s *estimate.Scope) uint64 {
	var total uint64
	if s.Plan != nil && len(s.Plan.GetPools()) > 0 {
		for _, pu := range s.Plan.GetPools() {
			if pu.GetKind() == v1.PoolKind_POOL_KIND_DEVICE || pu.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED {
				total += pu.GetCapacityBytes()
			}
		}
		return total
	}
	var unified uint64
	for _, pl := range s.Host.GetPools() {
		switch pl.GetKind() {
		case v1.PoolKind_POOL_KIND_DEVICE:
			total += pl.GetTotalBytes()
		case v1.PoolKind_POOL_KIND_UNIFIED:
			unified += pl.GetTotalBytes()
		}
	}
	if total > 0 {
		return total
	}
	return unified
}

// llamaUnderPressure reports whether weights spill to host or a draft model fails to fit.
func llamaUnderPressure(s *estimate.Scope) bool {
	if s.Plan == nil {
		return (s.Params.Int("n_cpu_moe") > 0 || s.Params.Bool("cpu_moe")) && llamaHasExperts(s.Descriptor)
	}
	if len(s.Plan.GetHostExpertLayers()) > 0 || s.Plan.GetVerdict() == v1.FitVerdict_FIT_VERDICT_PARTIAL {
		return true
	}
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	hasDraft := llamaFile(s.Params, "draft_model") != "" || s.Draft != nil || llamaMTP(s.Params)
	if hasDraft && s.Plan.GetVerdict() == v1.FitVerdict_FIT_VERDICT_NO {
		return true
	}
	for _, pl := range s.Plan.GetPlacements() {
		if pl.GetPoolId() != hostPool || pl.GetBytes() == 0 {
			continue
		}
		if pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS || pl.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT {
			return true
		}
	}
	return false
}

// llamaHasExperts reports whether d declares any expert groups, or assumes true when d has no groups.
func llamaHasExperts(d *v1.Descriptor) bool {
	groups := d.GetGroups()
	if len(groups) == 0 {
		return true
	}
	for _, g := range groups {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			return true
		}
	}
	return false
}

// llamaReclaimableExpertBlocks estimates how many average expert groups fit into reclaim bytes.
func llamaReclaimableExpertBlocks(d *v1.Descriptor, reclaim uint64) uint64 {
	var totalBytes, count uint64
	for _, g := range d.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			totalBytes += g.GetBytes()
			count++
		}
	}
	if count == 0 || totalBytes == 0 {
		return 0
	}
	perBlock := totalBytes / count
	if perBlock == 0 {
		return 0
	}
	return reclaim / perBlock
}

// Slots llama.cpp serves when it picks the count itself
const llamaAutoSlots = 4

// The dimensions llama.cpp sizes its cache by: the pool, the sequences that share or split it, and
// the compute pass a sliding window keeps beside itself, which it caps at the batch and the context
func llamaRun(p estimate.Params) archs.Run {
	ctx, parallel := p.Int("n_ctx"), p.Int("n_parallel")
	ubatch := p.Int("n_ubatch")
	for _, limit := range []int64{p.Int("n_batch"), ctx} {
		if limit > 0 && (ubatch == 0 || ubatch > limit) {
			ubatch = limit
		}
	}
	sequences := parallel
	if sequences < 0 {
		sequences = llamaAutoSlots
	}
	return archs.Run{
		Context:     float64(ctx),
		UBatch:      float64(ubatch),
		Sequences:   float64(max(sequences, 1)),
		Unified:     switchOn(p, "kv_unified", parallel < 0),
		FullWindows: p.Bool("swa_full"),
	}
}

// Host bytes the prompt cache may fill, unset as much of llama.cpp's own limit as the host has left
func llamaPromptCache(p estimate.Params, plan *v1.MemoryPlan, room uint64) uint64 {
	n, set := p["cache_ram"].(int64)
	switch {
	case !set:
		return min(llamaPromptCacheMiB<<20, room)
	case n > 0:
		return uint64(n) << 20
	case n < 0:
		// llama.cpp then keeps as many tokens as the context holds, which weigh what the cache pool weighs
		return plan.GetCacheBytes()
	}
	return 0
}

// Whether llama.cpp fits unset context and layers to free memory, as it does unless fit is set off
func llamaFits(s *estimate.Scope) bool { return switchOn(s.Params, "fit", true) }

// Bytes of system memory the host profile reports across its host pools
func hostMemory(h *v1.HostProfile) uint64 {
	var total uint64
	for _, p := range h.GetPools() {
		if p.GetKind() == v1.PoolKind_POOL_KIND_HOST {
			total += p.GetTotalBytes()
		}
	}
	return total
}

// Sequences the cache pool is split over, one when every sequence draws from a unified pool,
// which llama.cpp turns on itself when it picks the slot count
func llamaSequences(s *estimate.Scope) int64 {
	parallel := s.Params.Int("n_parallel")
	if switchOn(s.Params, "kv_unified", parallel < 0) {
		return 1
	}
	return max(parallel, 1)
}

// Whether a vision or audio group loads: the projector file the param names, else the model's own when it writes audio
func llamaProjectorLoads(s *estimate.Scope, g *v1.TensorGroup) bool {
	return g.GetId() == llamaProjectorGroup || llamaOwnProjector(s.Params) && s.Descriptor.GetMetadata()[llamaWritesAudioKey] == "true"
}

// Whether a launch may load the projector stored with its model: none is named and the lookup is on
func llamaOwnProjector(p estimate.Params) bool {
	return strings.TrimSpace(p.Str("mmproj")) == "" && switchOn(p, "mmproj_auto", true)
}

// Whether llama.cpp unified its cache pool, from the line it logs as it initializes its slots
func llamaUnified(lines []string) (string, bool) {
	for _, line := range lines {
		if !strings.Contains(line, "initializing") {
			continue
		}
		switch {
		case strings.Contains(line, "kv_unified = 'true'"):
			return "on", true
		case strings.Contains(line, "kv_unified = 'false'"):
			return "off", true
		}
	}
	return "", false
}

// Layers llama.cpp put on the device, from the line its loader logs at trace verbosity
func llamaOffloaded(lines []string) (string, bool) {
	const said = "offloaded "
	for _, line := range lines {
		i := strings.Index(line, said)
		if i < 0 || !strings.Contains(line, "layers to GPU") {
			continue
		}
		count, _, ok := strings.Cut(line[i+len(said):], "/")
		if _, err := strconv.ParseUint(count, 10, 64); ok && err == nil {
			return count, true
		}
	}
	return "", false
}

// llamaCPUMoE reads the MoE CPU offload cutoff chosen by llama.cpp --fit or tensor overrides.
func llamaCPUMoE(lines []string) (string, bool) {
	var direct string
	var directDebug string
	maxHostExpertLayer := -1
	maxHostExpertLayerDebug := -1

	for _, line := range lines {
		isDebug := false
		if idx := strings.Index(line, "llama_params_fit"); idx > 0 && slices.Contains(strings.Fields(line[:idx]), "D") {
			isDebug = true
		}
		if n, ok := llamaLogged(line, "n_cpu_moe"); ok {
			val := strconv.FormatUint(n, 10)
			if isDebug {
				directDebug = val
			} else {
				direct = val
			}
			continue
		}
		if val, ok := llamaFlagUint(line, "--n-cpu-moe", "-ncmoe"); ok {
			if isDebug {
				directDebug = val
			} else {
				direct = val
			}
			continue
		}
		if layer, ok := llamaCPUExpertOverrideLayer(line); ok {
			if isDebug {
				if layer > maxHostExpertLayerDebug {
					maxHostExpertLayerDebug = layer
				}
			} else if layer > maxHostExpertLayer {
				maxHostExpertLayer = layer
			}
		}
	}
	if direct != "" {
		return direct, true
	}
	if maxHostExpertLayer >= 0 {
		return strconv.Itoa(maxHostExpertLayer + 1), true
	}
	if directDebug != "" {
		return directDebug, true
	}
	if maxHostExpertLayerDebug >= 0 {
		return strconv.Itoa(maxHostExpertLayerDebug + 1), true
	}
	return "", false
}

func llamaFlagUint(line string, flags ...string) (string, bool) {
	fields := strings.Fields(line)
	for i, f := range fields {
		for _, flag := range flags {
			if f == flag && i+1 < len(fields) {
				v := strings.Trim(fields[i+1], `",.;`)
				if n, err := strconv.ParseUint(v, 10, 64); err == nil {
					return strconv.FormatUint(n, 10), true
				}
			}
			if rest, ok := strings.CutPrefix(f, flag+"="); ok {
				v := strings.Trim(rest, `",.;`)
				if n, err := strconv.ParseUint(v, 10, 64); err == nil {
					return strconv.FormatUint(n, 10), true
				}
			}
		}
	}
	return "", false
}

func llamaCPUExpertOverrideLayer(line string) (int, bool) {
	if !strings.Contains(line, "_exps") {
		return 0, false
	}
	cpuAssigned := strings.Contains(line, " to CPU") ||
		strings.Contains(line, "=CPU") ||
		strings.Contains(line, "-> CPU") ||
		strings.Contains(line, "device CPU")
	if !cpuAssigned {
		return 0, false
	}
	best := -1
	// Literal per-tensor log line: "... blk.35.ffn_gate_exps.weight ... overriden to CPU"
	for rest := line; ; {
		idx := strings.Index(rest, "blk.")
		if idx < 0 {
			break
		}
		rest = rest[idx+len("blk."):]
		if num, _, ok := strings.Cut(rest, "."); ok {
			if layer, err := strconv.Atoi(num); err == nil && layer > best {
				best = layer
			}
		}
	}
	// Escaped regex override patterns:
	//   blk\.35\.ffn_.*_exps\.=CPU
	//   blk\.(0|1|...|35)\.ffn_.*_exps.=CPU
	//   blk\.([0-9]|[12][0-9]|3[0-5])\.ffn_.*_exps.=CPU
	//   blk\.[0-9]\.ffn_.*_exps.=CPU
	for rest := line; ; {
		idx := strings.Index(rest, `blk\.`)
		if idx < 0 {
			break
		}
		rest = rest[idx+len(`blk\.`):]
		if expr, _, ok := strings.Cut(rest, `\.`); ok {
			if layer, ok := maxRegexLayer(expr); ok && layer > best {
				best = layer
			}
		}
	}
	if best >= 0 {
		return best, true
	}
	return 0, false
}

// maxRegexLayer returns the largest non-negative layer index matched by a simple numeric regex
// expression such as "35", "(0|1|35)", "(?:[0-9]|[12][0-9]|3[0-5])", or "[0-9]".
func maxRegexLayer(expr string) (int, bool) {
	expr = strings.TrimSpace(expr)
	if strings.HasPrefix(expr, "(?:") && strings.HasSuffix(expr, ")") {
		expr = expr[3 : len(expr)-1]
	} else if strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")") {
		expr = expr[1 : len(expr)-1]
	}
	best := -1
	for _, branch := range strings.Split(expr, "|") {
		if n, ok := maxDigitPattern(strings.TrimSpace(branch)); ok && n > best {
			best = n
		}
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

func maxDigitPattern(pattern string) (int, bool) {
	if pattern == "" {
		return 0, false
	}
	value := 0
	digits := 0
	for i := 0; i < len(pattern); {
		c := pattern[i]
		switch {
		case c >= '0' && c <= '9':
			value = value*10 + int(c-'0')
			digits++
			i++
		case c == '\\' && i+1 < len(pattern) && pattern[i+1] == 'd':
			value = value*10 + 9
			digits++
			i += 2
		case c == '[':
			closeIdx := strings.IndexByte(pattern[i+1:], ']')
			if closeIdx <= 0 {
				return 0, false
			}
			cls := pattern[i+1 : i+1+closeIdx]
			if cls[0] == '^' {
				return 0, false
			}
			hi, ok := maxDigitClass(cls)
			if !ok {
				return 0, false
			}
			value = value*10 + hi
			digits++
			i += closeIdx + 2
		default:
			return 0, false
		}
	}
	if digits == 0 {
		return 0, false
	}
	return value, true
}

func maxDigitClass(cls string) (int, bool) {
	best := -1
	for i := 0; i < len(cls); {
		c := cls[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		if i+2 < len(cls) && cls[i+1] == '-' {
			end := cls[i+2]
			if end < '0' || end > '9' || end < c {
				return 0, false
			}
			if d := int(end - '0'); d > best {
				best = d
			}
			i += 3
			continue
		}
		if d := int(c - '0'); d > best {
			best = d
		}
		i++
	}
	if best < 0 {
		return 0, false
	}
	return best, true
}

// Slot count llama.cpp logs as it initializes its slots
func llamaSlots(lines []string) (string, bool) {
	for _, line := range lines {
		if !strings.Contains(line, "initializing") {
			continue
		}
		if n, ok := llamaLogged(line, "n_slots"); ok && n > 0 {
			return strconv.FormatUint(n, 10), true
		}
	}
	return "", false
}

// The whole number a log line gives a name, written name = number or name=number
func llamaLogged(line, name string) (uint64, bool) {
	for _, sep := range []string{" =", "="} {
		i := strings.Index(line, name+sep)
		if i < 0 {
			continue
		}
		if i > 0 {
			prev := line[i-1]
			if prev == '_' || (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
				continue
			}
		}
		f := strings.Fields(line[i+len(name)+len(sep):])
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(strings.TrimRight(f[0], ",.;)"), 10, 64)
		if err == nil {
			return n, true
		}
	}
	return 0, false
}

// The context the slot line implies, a slot's uncapped context times the slots unless they share one pool
func llamaSlotPool(lines []string) (string, bool) {
	const capped = "the slot context ("
	var uncapped uint64
	for _, line := range lines {
		if i := strings.Index(line, capped); i >= 0 {
			if digits, _, ok := strings.Cut(line[i+len(capped):], ")"); ok {
				uncapped, _ = strconv.ParseUint(digits, 10, 64)
			}
			continue
		}
		unified, split := strings.Contains(line, "kv_unified = 'true'"), strings.Contains(line, "kv_unified = 'false'")
		if !strings.Contains(line, "initializing") || unified == split {
			continue
		}
		slots, counted := llamaLogged(line, "n_slots")
		per, sized := llamaLogged(line, "n_ctx_slot")
		if !counted || !sized || slots == 0 || per == 0 {
			continue
		}
		if uncapped > 0 {
			per = uncapped
		}
		if split {
			per *= slots
		}
		return strconv.FormatUint(per, 10), true
	}
	return "", false
}

// Context size llama.cpp built, from its context line past the fit's debug trials or else its slot line
func llamaContext(lines []string) (string, bool) {
	for _, line := range lines {
		for _, prefix := range []string{"llama_context:", "llama_new_context_with_model:"} {
			i := strings.Index(line, prefix)
			if i < 0 || slices.Contains(strings.Fields(line[:i]), "D") {
				continue
			}
			name, value, ok := strings.Cut(line[i+len(prefix):], "=")
			if !ok || strings.TrimSpace(name) != "n_ctx" {
				continue
			}
			if n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64); err == nil {
				return strconv.FormatUint(n, 10), true
			}
		}
	}
	return llamaSlotPool(lines)
}
