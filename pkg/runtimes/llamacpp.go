package runtimes

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/archs"
	"github.com/nickheyer/nebu/pkg/estimate"
	"github.com/nickheyer/nebu/pkg/formats"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/text"
	"github.com/nickheyer/nebu/pkg/triage"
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
			Description: "Total cache capacity. Each parallel sequence gets n_ctx / n_parallel tokens unless kv_unified is enabled.",
			Rule:        llamaContextRule},
		named("-1", "auto", intParam("n_parallel", "Parallel sequences", groupContext, "--parallel", "-1", "sequences", "Number of server slots. Extra requests wait for a free slot. Set -1 to let llama.cpp choose the count and use a unified cache pool.", 1, 256, 1, false)),
		placeholder("auto", switchParam("kv_unified", "Unified cache pool", groupContext, "Share the cache pool across sequences. Each sequence can use up to n_ctx tokens. Enabled when n_parallel is -1, disabled otherwise.")),
		placeholder("no limit", intParam("kv_unified_per_slot", "Context per slot", groupContext, "--kv-unified-per-slot", "", "tokens", "Token limit per parallel slot. When n_ctx is unset, the shared pool size is this limit multiplied by n_parallel.", 0, contextSpan, 256, true)),
		{Name: "slot_prompt_similarity", Label: "Slot reuse similarity", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0, Max: 1, Step: 0.05, Group: groupContext, Flag: "--slot-prompt-similarity",
			Placeholder: "0.10", Description: "Minimum shared prefix fraction needed to prefer an idle cached slot over an empty slot. Set 0 to always use an empty slot or the least recently used slot."},
		named("-1", "no limit", placeholder("-1", intParam("n_predict", "Generation limit", groupContext, "--n-predict", "", "tokens", "Maximum generated tokens per request. Requests can specify a lower limit. Set -1 for no limit.", 1, 0, 1, true))),
		placeholder("off", switchParam("context_shift", "Context shift", groupContext, "drop the oldest tokens when a generation fills the context instead of stopping")),
		boolParam("swa_full", "Full sliding window cache", groupContext, "--swa-full", "Keep the full cache for sliding window attention layers. Uses more memory and allows cache reuse beyond the window."),
		placeholder("on", strParam("fit", "Fit to memory", groupPlacement, "--fit", "", "Let llama.cpp fit the model to free memory by adjusting unset context length and layer placement. Explicit placement settings stay as set.", []string{"", "on", "off"}, false)),
		{Name: "n_gpu_layers", Label: "GPU layers", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "layers", Min: 0, Step: 1, Group: groupPlacement, Flag: "--n-gpu-layers",
			Rule: llamaLayersRule},
		{Name: "n_cpu_moe", Label: "Expert layers on CPU", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Unit: "layers", Min: 0, Step: 1, Group: groupPlacement, Flag: "--n-cpu-moe",
			Rule: llamaExpertsRule},
		boolParam("cpu_moe", "Every expert on CPU", groupPlacement, "--cpu-moe", "keep every mixture of experts weight in system memory"),
		intParam("n_cpu_ffn", "Dense FFN layers on CPU", groupPlacement, "--n-cpu-ffn", "", "layers", "keep the dense feed forward weights of the first N layers in system memory", 0, 0, 1, true),
		named("0", "none", placeholder("0", intParam("moe_cache_mib", "Expert cache on device", groupPlacement, "--moe-cache-mib", "", "MiB", "Device cache for CPU expert weights, distributed like the model layers. Set 0 to disable.", 0, 0, 256, true))),
		strParam("override_tensor", "Tensor buffer overrides", groupPlacement, "--override-tensor", "", "pattern=buffer type pairs, comma separated, such as blk\\.[0-9]+\\.ffn_.*_exps=CPU", nil, true),
		{Name: "device", Label: "Devices", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupPlacement, Advanced: true, Flag: "--device",
			Description: "CUDA0,CUDA1, or none"},
		placeholder("layer", strParam("split_mode", "Split mode", groupPlacement, "--split-mode", "", "how layers spread over several devices", []string{"", "none", "layer", "row", "tensor"}, true)),
		placeholder("0", intParam("main_gpu", "Main device", groupPlacement, "--main-gpu", "", "", "device index that holds the model with split mode none and the cache with split mode row", 0, 0, 1, true)),
		strParam("tensor_split", "Tensor split", groupPlacement, "--tensor-split", "", "share of the layers each device takes, comma separated proportions such as 3,1", nil, true),
		{Name: "threads", Label: "CPU threads", Type: v1.ParamType_PARAM_TYPE_INT, Default: "-1", Unit: "threads", Min: 1, Step: 1, Group: groupPlacement, Advanced: true, Flag: "--threads",
			Names: []*v1.ParamName{{Value: "-1", Label: "every core"}}, Description: "-1 for the core count"},
		placeholder("same as threads", intParam("threads_batch", "Batch threads", groupPlacement, "--threads-batch", "", "threads", "threads for prompt processing", 1, 0, 1, true)),
		strParam("numa", "NUMA strategy", groupPlacement, "--numa", "", "", []string{"", "distribute", "isolate", "numactl"}, true),
		placeholder("auto", strParam("load_mode", "Weight loading", groupPlacement, "", "", "Weight loading method. dio bypasses the page cache, mlock pins weights in memory, and none loads them into private memory.", llamaLoadModes, true)),
		placeholder("auto", strParam("lazy_mode", "Lazy tensor reads", groupPlacement, "--lazy-mode", "", "read per layer embedding rows from disk on demand, auto for tensors over 4 GiB", []string{"", "on", "auto", "off"}, true)),
		placeholder("on", switchParam("kv_offload", "Cache on device", groupPlacement, "keep the cache on the device")),
		placeholder("on", switchParam("op_offload", "Offload host operations", groupPlacement, "run operations on host tensors on the device")),
		placeholder("on", switchParam("repack", "Weight repacking", groupPlacement, "repack weights for the CPU backend's kernels")),
		boolParam("no_host", "Bypass host buffers", groupPlacement, "--no-host", "skip the host buffer so extra buffer types are used"),
		placeholder("4096", intParam("fit_ctx", "Fit context floor", groupPlacement, "--fit-ctx", "", "tokens", "Minimum context length allowed when fitting the model", 256, contextSpan, 256, true)),
		placeholder("1024", strParam("fit_target", "Fit margin", groupPlacement, "--fit-target", "", "Memory to leave free on each device, in MiB. Use one value for all devices or one per device.", nil, true)),
		{Name: "cache_type_k", Label: "Key cache type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaCacheChoices, Group: groupCache, Flag: "--cache-type-k",
			Placeholder: "f16"},
		{Name: "cache_type_v", Label: "Value cache type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaCacheChoices, Group: groupCache, Flag: "--cache-type-v",
			Placeholder: "f16", Description: "a quantized type needs flash attention"},
		{Name: "flash_attn", Label: "Flash attention", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "auto", Choices: []string{"auto", "on", "off"}, Group: groupCache, Flag: "--flash-attn"},
		{Name: "cache_ram", Label: "Prompt cache in RAM", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "MiB", Min: 0, Step: 1024, Group: groupCache, Flag: "--cache-ram",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}, {Value: "-1", Label: "no limit"}}, Placeholder: "8192", Description: "Host memory for cached conversation states after slot eviction. Set -1 to cache n_ctx tokens regardless of memory use, or 0 to disable."},
		placeholder("on", switchParam("cache_idle_slots", "Save idle slots", groupCache, "Copy idle slot states to the RAM cache when a request starts. With a unified pool on a nebu-patched build, states move only when space is needed.")),
		{Name: "cache_prompt", Label: "Prompt caching", Type: v1.ParamType_PARAM_TYPE_STRING, Default: "on", Choices: switchChoices, Group: groupCache, Advanced: true,
			Description: "Reuse cached prompt prefixes across requests. Required for routing based on prefix reuse."},
		{Name: "ctx_checkpoints", Label: "Context checkpoints", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "per slot", Min: 0, Max: 256, Step: 1, Group: groupCache, Advanced: true, Flag: "--ctx-checkpoints",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}}, Placeholder: "32", Description: "State snapshots to keep per slot. Edited prompts resume prefill from the nearest snapshot. Set 0 to disable."},
		{Name: "checkpoint_min_step", Label: "Checkpoint spacing", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 0, Step: 256, Group: groupCache, Advanced: true, Flag: "--checkpoint-min-step",
			Placeholder: "8192", Description: "Minimum tokens between checkpoints. Smaller intervals use more memory but reduce repeated prefill work."},
		{Name: "cache_reuse", Label: "Cache reuse chunk", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 0, Step: 32, Group: groupCache, Advanced: true, Flag: "--cache-reuse",
			Names: []*v1.ParamName{{Value: "0", Label: "off"}}, Placeholder: "0", Description: "Minimum chunk size for KV cache reuse through shifting. Set 0 to disable. Has no effect on hybrid or recurrent models."},
		{Name: "n_batch", Label: "Batch size", Type: v1.ParamType_PARAM_TYPE_INT, Default: "2048", Unit: "tokens", Min: 32, Step: 32, Group: groupBatching, Advanced: true, Flag: "--batch-size",
			Description: "Maximum prompt tokens per decode call. Must be at least n_ubatch."},
		{Name: "n_ubatch", Label: "Micro-batch size", Type: v1.ParamType_PARAM_TYPE_INT, Default: "512", Unit: "tokens", Min: 32, Step: 32, Group: groupBatching, Advanced: true, Flag: "--ubatch-size",
			Description: "Tokens per forward pass. Other slots wait while a prefill chunk runs. Compute buffer size scales with n_ubatch times n_ctx and is much larger without flash attention. Lower this value to reduce memory use, or raise it for faster prefill."},
		placeholder("on", switchParam("cont_batching", "Continuous batching", groupBatching, "decode every slot's sequence in one batch")),
		{Name: "alias", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Flag: "--alias", Placeholder: "Launch name", Description: "Model names accepted by the API, separated by commas"},
		{Name: "mmproj", Label: "Projector", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupIdentity, Advanced: true, Flag: "--mmproj", Picks: "projector",
			Description: "image and audio input, and audio output"},
		placeholder("on", switchParam("mmproj_auto", "Projector lookup", groupIdentity, "load a projector found beside the model")),
		placeholder("on", switchParam("mmproj_offload", "Projector on device", groupIdentity, "run the projector on the device")),
		placeholder("the model's own GPU", strParam("mmproj_device", "Projector GPU", groupIdentity, "--mmproj-device", "", "Device for the image and audio projector. Use a llama.cpp device name such as CUDA0, or none for the CPU.", nil, true)),
		placeholder("on", switchParam("jinja", "Jinja templates", groupChat, "Use the Jinja template engine, required for tool calls")),
		placeholder("Model default", strParam("chat_template", "Chat template", groupChat, "--chat-template", "", "a built in template name or jinja text", nil, true)),
		{Name: "chat_template_file", Label: "Chat template file", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupChat, Advanced: true, Flag: "--chat-template-file"},
		strParam("chat_template_kwargs", "Template arguments", groupChat, "--chat-template-kwargs", "", "a JSON object of values the template reads", nil, true),
		placeholder("auto", strParam("reasoning", "Reasoning", groupChat, "--reasoning", "", "Enable reasoning before the response. auto uses the template setting.", []string{"", "auto", "on", "off"}, true)),
		placeholder("auto", strParam("reasoning_format", "Reasoning format", groupChat, "--reasoning-format", "", "How reasoning is included in the response", []string{"", "auto", "none", "deepseek", "deepseek-legacy"}, true)),
		placeholder("the template's default", strParam("reasoning_effort", "Reasoning effort", groupChat, "--reasoning-effort", "", "Reasoning level passed to the template, such as low, medium or high", nil, true)),
		named("-1", "no limit", placeholder("-1", intParam("reasoning_budget", "Reasoning budget", groupChat, "--reasoning-budget", "", "tokens", "tokens the model may think for, 0 ends thinking at once, -1 for no limit", 0, 0, 1, true))),
		strParam("reasoning_budget_message", "Budget message", groupChat, "--reasoning-budget-message", "", "text injected before the end of thinking when the budget runs out", nil, true),
		placeholder("on", switchParam("reasoning_preserve", "Preserve reasoning", groupChat, "keep every turn's reasoning in the history on templates that support it")),
		placeholder("off", switchParam("skip_chat_parsing", "Skip chat parsing", groupChat, "leave reasoning and tool calls unparsed in the content")),
		placeholder("on", switchParam("prefill_assistant", "Prefill assistant", groupChat, "continue a trailing assistant message instead of answering it")),
		{Name: ParamStripBillingHeader, Label: "Strip Claude Code billing header", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Group: groupChat, Advanced: true,
			Description: "Remove the x-anthropic-billing-header line from Claude Code system prompts. Its value changes with every request and prevents prompt prefix reuse."},
		boolParam("embedding", "Embeddings only", groupEmbeddings, "--embedding", "serve embeddings alone, for embedding models"),
		boolParam("reranking", "Reranking", groupEmbeddings, "--reranking", "serve the rerank endpoint, for reranker models"),
		placeholder("Model default", strParam("pooling", "Pooling", groupEmbeddings, "--pooling", "", "how token states pool into one embedding", []string{"", "none", "mean", "cls", "last", "rank"}, true)),
		scaledIn("lora_scaled", fileList(strParam("lora", "LoRA adapters", groupAdapters, "--lora", "", "adapter files applied over the model, comma separated", nil, true), v1.ParamList_PARAM_LIST_FILES)),
		fileList(strParam("lora_scaled", "Scaled LoRA adapters", groupAdapters, "--lora-scaled", "", "adapter files applied at a strength other than one, file:scale pairs, comma separated", nil, true), v1.ParamList_PARAM_LIST_SCALED),
		listed("lora", "lora_scaled", boolParam("lora_init_without_apply", "Load adapters unapplied", groupAdapters, "--lora-init-without-apply", "load the adapters without applying them, so each request switches on the ones it names")),
		scaledIn("control_vector_scaled", fileList(strParam("control_vector", "Control vectors", groupAdapters, "--control-vector", "", "steering vector files added to the model's activations, comma separated", nil, true), v1.ParamList_PARAM_LIST_FILES)),
		fileList(strParam("control_vector_scaled", "Scaled control vectors", groupAdapters, "--control-vector-scaled", "", "steering vector files added at a strength other than one, file:scale pairs, comma separated", nil, true), v1.ParamList_PARAM_LIST_SCALED),
		listed("control_vector", "control_vector_scaled", strParam("control_vector_layer_range", "Control vector layers", groupAdapters, "", "", "first and last layer the control vectors apply to, as start,end", nil, true)),
		placeholder("Model default", strParam("rope_scaling", "RoPE scaling", groupRope, "--rope-scaling", "", "Linear unless the model specifies another method", []string{"", "none", "linear", "yarn"}, true)),
		floatParam("rope_scale", "RoPE scale", groupRope, "--rope-scale", "context scaling factor, the inverse of the frequency scale", 0, 0, 0.5),
		placeholder("Model default", floatParam("rope_freq_base", "RoPE base", groupRope, "--rope-freq-base", "base frequency for NTK aware scaling", 0, 0, 1000)),
		floatParam("rope_freq_scale", "RoPE frequency scale", groupRope, "--rope-freq-scale", "frequency scaling factor, the inverse of the context scale", 0, 0, 0.05),
		placeholder("trained length", intParam("yarn_orig_ctx", "YaRN original context", groupRope, "--yarn-orig-ctx", "", "tokens", "", 0, contextSpan, 256, true)),
		named("-1", "Model default", placeholder("-1", floatParam("yarn_ext_factor", "YaRN extrapolation", groupRope, "--yarn-ext-factor", "extrapolation mix factor, 0 for full interpolation, -1 for the model's", 0, 1, 0.05))),
		placeholder("1", floatParam("yarn_attn_factor", "YaRN attention factor", groupRope, "--yarn-attn-factor", "attention magnitude scale", 0, 0, 0.05)),
		placeholder("1", floatParam("yarn_beta_slow", "YaRN beta slow", groupRope, "--yarn-beta-slow", "high correction dimension", 0, 0, 0.5)),
		placeholder("32", floatParam("yarn_beta_fast", "YaRN beta fast", groupRope, "--yarn-beta-fast", "low correction dimension", 0, 0, 0.5)),
		{Name: "spec_type", Label: "Speculative method", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: llamaSpecTypes, Group: groupSpeculative, Advanced: true,
			Placeholder: "from draft header", Description: "Use draft-mtp for MTP heads, or draft-simple or draft-eagle3 with a draft model. N-gram methods need no draft model."},
		{Name: "draft_model", Label: "Draft model", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Picks: "draft",
			Description: "a smaller model of the same family, or MTP heads"},
		drafting(groupSpeculative, &v1.Param{Name: "draft_max", Label: "Draft tokens per round", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "tokens", Min: 1, Max: 64, Step: 1, Advanced: true,
			Placeholder: "3"}),
		drafting(groupSpeculative, placeholder("0", intParam("draft_min", "Fewest draft tokens", "", "", "", "tokens", "Minimum draft tokens per round", 0, 64, 1, true))),
		drafting(groupSpeculative, placeholder("0", floatParam("draft_p_min", "Draft probability floor", "", "", "Stop drafting below this probability", 0, 1, 0.05))),
		drafting(groupSpeculative, placeholder("0.1", floatParam("draft_p_split", "Draft split probability", "", "", "", 0, 1, 0.05))),
		drafting(groupDraft, placeholder("auto", strParam("draft_layers", "Draft GPU layers", "", "", "", "layers of the draft model on the device, a number, auto, or all", nil, true))),
		drafting(groupDraft, placeholder("same as device", strParam("draft_device", "Draft devices", "", "", "", "devices the draft model runs on, comma separated, none for the host", nil, true))),
		drafting(groupDraft, placeholder("f16", strParam("draft_cache_type_k", "Draft key cache type", "", "", "", "", llamaCacheChoices, true))),
		drafting(groupDraft, placeholder("f16", strParam("draft_cache_type_v", "Draft value cache type", "", "", "", "", llamaCacheChoices, true))),
		drafting(groupDraft, placeholder("same as threads", intParam("draft_threads", "Draft threads", "", "", "", "threads", "", 1, 0, 1, true))),
		drafting(groupDraft, placeholder("as draft threads", intParam("draft_threads_batch", "Draft batch threads", "", "", "", "threads", "", 1, 0, 1, true))),
		drafting(groupDraft, placeholder("same as n_ubatch", intParam("draft_n_ubatch", "Draft micro-batch", "", "--spec-draft-n-ubatch", "", "tokens", "physical batch of the draft context", 0, 0, 32, true))),
		drafting(groupSpeculative, placeholder("greedy", strParam("draft_sampling", "Draft sampling", "", "--spec-draft-sampling", "", "greedy chooses the highest-probability draft token. probabilistic samples draft tokens and verifies them with rejection sampling.", []string{"", "greedy", "probabilistic"}, true))),
		drafting(groupDraft, placeholder("on", switchParam("draft_backend_sampling", "Draft sampling on device", "", "sample the draft on the backend"))),
		drafting(groupDraft, boolParam("draft_cpu_moe", "Draft experts on CPU", "", "", "keep every expert weight of the draft model in system memory")),
		drafting(groupDraft, intParam("draft_n_cpu_moe", "Draft expert layers on CPU", "", "", "", "layers", "keep the expert weights of the draft model's first N layers in system memory", 0, 0, 1, true)),
		drafting(groupDraft, strParam("draft_override_tensor", "Draft tensor overrides", "", "", "", "pattern=buffer type pairs for the draft model, comma separated", nil, true)),
		placeholder("48", ngram("ngram-mod", "ngram_mod_n_min", "N-gram mod fewest tokens", "--spec-ngram-mod-n-min", "fewest tokens ngram-mod drafts")),
		placeholder("64", ngram("ngram-mod", "ngram_mod_n_max", "N-gram mod most tokens", "--spec-ngram-mod-n-max", "most tokens ngram-mod drafts")),
		placeholder("24", ngram("ngram-mod", "ngram_mod_n_match", "N-gram mod lookup length", "--spec-ngram-mod-n-match", "lookup length of ngram-mod")),
		placeholder("12", ngram("ngram-simple", "ngram_simple_size_n", "N-gram simple lookup length", "--spec-ngram-simple-size-n", "lookup n-gram length of ngram-simple")),
		placeholder("48", ngram("ngram-simple", "ngram_simple_size_m", "N-gram simple draft length", "--spec-ngram-simple-size-m", "draft m-gram length of ngram-simple")),
		placeholder("1", ngram("ngram-simple", "ngram_simple_min_hits", "N-gram simple fewest hits", "--spec-ngram-simple-min-hits", "fewest hits before ngram-simple drafts")),
		placeholder("12", ngram("ngram-map-k", "ngram_map_k_size_n", "N-gram map-k lookup length", "--spec-ngram-map-k-size-n", "lookup n-gram length of ngram-map-k")),
		placeholder("48", ngram("ngram-map-k", "ngram_map_k_size_m", "N-gram map-k draft length", "--spec-ngram-map-k-size-m", "draft m-gram length of ngram-map-k")),
		placeholder("1", ngram("ngram-map-k", "ngram_map_k_min_hits", "N-gram map-k fewest hits", "--spec-ngram-map-k-min-hits", "fewest hits before ngram-map-k drafts")),
		placeholder("12", ngram("ngram-map-k4v", "ngram_map_k4v_size_n", "N-gram map-k4v lookup length", "--spec-ngram-map-k4v-size-n", "lookup n-gram length of ngram-map-k4v")),
		placeholder("48", ngram("ngram-map-k4v", "ngram_map_k4v_size_m", "N-gram map-k4v draft length", "--spec-ngram-map-k4v-size-m", "draft m-gram length of ngram-map-k4v")),
		placeholder("1", ngram("ngram-map-k4v", "ngram_map_k4v_min_hits", "N-gram map-k4v fewest hits", "--spec-ngram-map-k4v-min-hits", "fewest hits before ngram-map-k4v drafts")),
		method("ngram-cache", &v1.Param{Name: "lookup_cache_static", Label: "Static lookup cache", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Flag: "--lookup-cache-static", Description: "Read-only n-gram cache file for ngram-cache"}),
		method("ngram-cache", &v1.Param{Name: "lookup_cache_dynamic", Label: "Dynamic lookup cache", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupSpeculative, Advanced: true, Flag: "--lookup-cache-dynamic", Description: "N-gram cache file that ngram-cache updates during generation"}),
		placeholder("600", intParam("timeout", "Request timeout", groupServer, "--timeout", "", "seconds", "read and write timeout of the server", 0, 0, 30, true)),
		named("-1", "every core", placeholder("-1", intParam("threads_http", "HTTP threads", groupServer, "--threads-http", "", "threads", "-1 for the core count", 1, 0, 1, true))),
		named("-1", "never", placeholder("-1", intParam("sleep_idle_seconds", "Sleep when idle", groupServer, "--sleep-idle-seconds", "", "seconds", "idle time after which the server frees the model until the next request, -1 for never", 0, 0, 60, true))),
		boolParam("props", "Settings changes over the API", groupServer, "--props", "let any client change server wide settings, such as the chat template and sampling defaults, by posting to /props"),
		{Name: "media_path", Label: "Media directory", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupServer, Advanced: true, Flag: "--media-path", Directory: true,
			Description: "Directory for local media accessed through relative file URLs"},
		{Name: "log_verbosity", Label: "Log level", Type: v1.ParamType_PARAM_TYPE_INT, Default: "3", Min: 0, Max: 5, Step: 1, Group: groupDiagnostics, Advanced: true, Flag: "--log-verbosity",
			Description: "0: generic, 1: errors, 2: warnings, 3: info, 4: trace, 5: debug. Levels 4 and above include layer placement and buffer sizes used for memory reporting and cache calibration."},
		placeholder("auto", strParam("log_colors", "Log colors", groupDiagnostics, "--log-colors", "", "", []string{"", "auto", "on", "off"}, true)),
		placeholder("on", switchParam("log_prefix", "Log prefix", groupDiagnostics, "prefix every log line with its level")),
		placeholder("on", switchParam("log_timestamps", "Log timestamps", groupDiagnostics, "timestamp every log line")),
		boolParam("verbose_prompt", "Log prompts", groupDiagnostics, "--verbose-prompt", "print every prompt and its tokens"),
		boolParam("no_warmup", "Skip warmup", groupDiagnostics, "--no-warmup", "skip the empty run that warms the model up at start"),
		boolParam("no_perf", "Skip timings", groupDiagnostics, "--no-perf", "leave performance timings out of the log"),
		boolParam("check_tensors", "Check tensors", groupDiagnostics, "--check-tensors", "check every tensor for invalid values while loading"),
		strParam("override_kv", "Metadata overrides", groupDiagnostics, "--override-kv", "", "key=type:value pairs, comma separated, such as tokenizer.ggml.add_bos_token=bool:false", nil, true),
		named("-1", "random", placeholder("-1", intParam("seed", "Seed", groupDiagnostics, "--seed", "", "", "sampling seed, -1 for random", 0, 0, 1, true))),
		boolParam("offline", "Offline", groupDiagnostics, "--offline", "never reach the network, every download comes from the cache"),
		{Name: "cuda_disable_graphs", Label: "Disable CUDA graphs", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupDiagnostics, Advanced: true, Env: "GGML_CUDA_DISABLE_GRAPHS",
			Description: "Disable ggml CUDA graphs. This slows decoding. Use only for drivers where cudaGraphLaunch fails under the RPC server."},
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
	args := []string{"--model", weights, "--host", in.Host, "--port", strconv.Itoa(in.Port)}
	spec, specEmitted := llamaSpeculative(in, p)
	switches, switchEmitted := switchFlags(p, llamaSwitches)
	layers, layersEmitted := llamaControlLayers(p)
	flags, env, emitted := Flags(r.Params(), p)
	// The metrics endpoint the gateway reads queued and running requests from
	flags = append(flags, "--metrics")
	emitted["metrics"] = "true"
	flags = append(flags, spec...)
	flags = append(flags, switches...)
	flags = append(flags, layers...)
	maps.Copy(emitted, specEmitted)
	maps.Copy(emitted, switchEmitted)
	maps.Copy(emitted, layersEmitted)
	// A slot count set to llama.cpp's own pick is no count, so its log gives the one picked
	if p.Int("n_parallel") < 0 {
		delete(emitted, "n_parallel")
	}
	if mode := p.Str("load_mode"); mode != "" {
		flags = append(flags, loadModeArgs(in.InstallRecord, mode)...)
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
	if err := pinDevices(cmd, in); err != nil {
		return nil, err
	}
	return cmd, nil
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
		if side, numbers, ok := breakdownRow(line); ok {
			m.set(side+".total", numbers[0]<<20, line)
			m.set(side+".free", numbers[1]<<20, line)
			m.set(side+".unaccounted", numbers[6]<<20, line)
		}
	}
	return append(m.list, transportMeasurement(lines)...)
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

// A device row of llama.cpp's memory breakdown table, "| - <device> | total = free + (self = model
// + context + compute) + unaccounted |" in MiB: the side and the seven numbers, unaccounted read
// as zero when llama.cpp prints it negative. The host row carries four numbers and is no device row
func breakdownRow(line string) (string, []uint64, bool) {
	if !strings.Contains(line, "memory_breakdown") {
		return "", nil, false
	}
	cells := strings.Split(line, "|")
	if len(cells) < 3 {
		return "", nil, false
	}
	name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cells[1]), "-"))
	if name == "" {
		return "", nil, false
	}
	var numbers []uint64
	for _, f := range strings.FieldsFunc(cells[2], func(r rune) bool { return r == ' ' || r == '=' || r == '+' || r == '(' || r == ')' }) {
		if strings.HasPrefix(f, "-") {
			numbers = append(numbers, 0)
			continue
		}
		n, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return "", nil, false
		}
		numbers = append(numbers, n)
	}
	if len(numbers) != 7 {
		return "", nil, false
	}
	return memorySide(strings.Fields(name)[0]), numbers, true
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
			// Only the projector file the param names loads, whole and on device
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, Pool: device, Loaded: llamaProjectorLoads},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Pool: device, Loaded: llamaProjectorLoads},
			// MTP heads load with draft-mtp, a named draft model always
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, Pool: device, Loaded: func(s *estimate.Scope, g *v1.TensorGroup) bool {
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
		Margin:       0.05,
		ContextParam: "n_ctx",
		ContextMin:   llamaFitContext,
		ContextFloor: func(s *estimate.Scope) int64 { return s.Params.Int("fit_ctx") },
		ContextStep:  256,
		ContextMax:   func(s *estimate.Scope) int64 { return int64(s.Model.ContextTrain) },
		// Parallel sequences each get the trained length, as llama.cpp splits an unset context over them, one shared pool when unified
		ContextScale: llamaSequences,
		ContextFits:  llamaFits,
		Deferred:     map[string]func([]string) (string, bool){"n_ctx": llamaContext, "n_parallel": llamaSlots, "kv_unified": llamaUnified},
		Stated:       map[string]func([]string) (string, bool){"n_gpu_layers": llamaOffloaded},
		HostReserve:  llamaPromptCache,
		States: func(s *estimate.Scope) []*v1.ParamState {
			threads := cpuThreads(s.Host)
			gpus := float64(len(host.Kind(s.Host, v1.DeviceKind_DEVICE_KIND_GPU)))
			// The trained length for each parallel sequence, the most llama.cpp keeps per sequence
			trained := s.Model.ContextTrain * float64(llamaSequences(s))
			ctx := float64(s.Params.Int("n_ctx"))
			return []*v1.ParamState{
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
				bounds("n_cpu_moe", 0, s.Model.Layers, 1),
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
		},
		Shape:   llamaRun,
		Warning: llamaWarning,
		Solve: func(s *estimate.Scope) {
			if method := llamaDraftMethod(s); method != "" && s.Params.Str("spec_type") == "" {
				s.Params["spec_type"] = method
			}
			// With its fit off llama.cpp offloads every layer and keeps every expert beside it
			if !llamaFits(s) {
				if s.Params.IsAuto("n_gpu_layers") {
					s.Params["n_gpu_layers"] = int64(s.Model.Layers) + 1
				}
				if s.Params.IsAuto("n_cpu_moe") {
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

// llamaWarning reports unaccounted cache layouts and oversized compute buffers under device memory pressure.
func llamaWarning(s *estimate.Scope) string {
	var warnings []string
	if w := llamaSlidingWarning(s); w != "" {
		warnings = append(warnings, w)
	}
	if w := llamaUBatchWarning(s); w != "" {
		warnings = append(warnings, w)
	}
	return strings.Join(warnings, ". ")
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
	if s.Params.Int("n_cpu_moe") > 0 && llamaHasExperts(s.Descriptor) {
		return true
	}
	if s.Plan == nil {
		return false
	}
	if s.Plan.GetVerdict() == v1.FitVerdict_FIT_VERDICT_PARTIAL {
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

// The whole number a log line gives a name, written name = number
func llamaLogged(line, name string) (uint64, bool) {
	i := strings.Index(line, name+" =")
	if i < 0 {
		return 0, false
	}
	f := strings.Fields(line[i+len(name)+2:])
	if len(f) == 0 {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimRight(f[0], ","), 10, 64)
	return n, err == nil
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
