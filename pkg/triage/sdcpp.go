package triage

import "strings"

// The failures sd-server prints
type SDCpp struct{}

func (SDCpp) ID() string          { return "sdcpp" }
func (SDCpp) Description() string { return "Failure patterns of stable-diffusion.cpp's server" }

func (SDCpp) Rules() []Rule {
	return []Rule{
		{
			ID:      "device-oom",
			Summary: "device ran out of memory while loading or sampling",
			Hint:    "turn offload on to keep the weights in system memory, set a smaller width and height, turn vae_tiling on, keep flash_attn on, or pick a smaller weight_type",
			Match: anyMatcher(
				anyOf("out of memory", "failed to allocate", "cannot make enough memory available", "alloc params backend buffer failed", "cudaMalloc failed", "not enough space in the buffer"),
				allOf("needs", "is available under current VRAM limits"),
			),
		},
		{
			ID:      "missing-part",
			Summary: "a required pipeline component is missing",
			Hint:    "set the missing VAE or encoder path under Model files",
			Match:   anyOf("no text encoder", "no vae", "vae is required", "text encoder is required", "missing text encoder", "missing vae", "clip_vision is required", "requires a clip vision", "t5xxl is required", "llm is required"),
		},
		{
			ID:      "unknown-model",
			Summary: "sd-server recognized none of the model's tensor names",
			Hint:    "sd-server identifies a model by its tensor names, not its config. Pull the checkpoint in the layout stable-diffusion.cpp loads, published at the family's sources, or update the runtime when the family is newer than this build",
			Match:   anyOf("unknown model", "unsupported model", "get sd version from file failed", "cannot identify updated diffusion model", "model type not supported", "unsupported sd version"),
		},
		{
			ID:      "tensor-missing",
			Summary: "sd-server found no ${component} tensor named ${tensor} in the model files",
			Hint:    "this sd-server build does not support the tensor layout in ${component}. Rebuild sdcpp to include nebu layout patches, upgrade the runtime, or download a checkpoint published for stable-diffusion.cpp.",
			Match:   tensorLine("' not in model metadata"),
		},
		{
			ID:      "tensor-shape",
			Summary: "the ${component} tensor ${tensor} has a different shape than sd-server expects",
			Hint:    "the ${component} variant does not match this model family. Download the text encoder or VAE provided by the family sources.",
			Match:   tensorLine("' has wrong shape in model metadata"),
		},
		{
			ID:      "unknown-tensor-type",
			Summary: "the GGUF uses a tensor type this build does not support",
			Hint:    "the file was quantized by a fork with its own types. Run it with the build that made it, or pull a GGUF quantized with upstream types",
			Match:   anyOf("invalid ggml type"),
		},
		{
			ID:       "model-load",
			Summary:  "the model failed to load",
			Hint:     "run nebu store verify and check the preceding log lines",
			Match:    anyOf("new_sd_ctx_t failed", "load tensors from model loader failed", "init model loader from file failed", "failed to load model", "failed to load", "load weights from file failed"),
			Fallback: true,
		},
		{
			ID:      "missing-file",
			Summary: "a file the runtime needs is missing",
			Hint:    "run nebu store verify and pull again, or point the model files params at files that exist",
			Match:   anyOf("no such file or directory", "failed to open", "cannot open file", "cannot inspect model source"),
		},
		{
			ID:      "bad-flag",
			Summary: "this build rejected a flag nebu passed",
			Hint:    "set the rejected parameter to a supported value or update the runtime",
			Match:   anyOf("unknown argument", "invalid argument", "unrecognized argument", "error: unknown option", "requires an argument"),
		},
		{
			ID:      "assert",
			Summary: "runtime assertion failed",
			Hint:    "check the runtime issue tracker for this error",
			Match: func(line string) (map[string]string, bool) {
				return nil, contains(line, "GGML_ASSERT")
			},
		},
	}
}

// Matches sd-server's metadata validation lines, which read
// "<component> tensor '<name>' <problem>", and extracts both.
func tensorLine(problem string) func(string) (map[string]string, bool) {
	return func(line string) (map[string]string, bool) {
		if !contains(line, problem) {
			return nil, false
		}
		tensor, ok := quotedAfter(line, " tensor '", "'")
		if !ok {
			return nil, false
		}
		// The component follows the log prefix, "[ERROR  ] file.cpp:761  - ".
		component := line[:strings.Index(line, " tensor '")]
		if rest, ok := tailAfter(component, " - "); ok {
			component = rest
		}
		return map[string]string{"component": strings.TrimSpace(component), "tensor": tensor}, true
	}
}
