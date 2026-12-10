package triage

import "strings"

// The failures llama-server prints
type LlamaCpp struct{}

func (LlamaCpp) ID() string          { return "llamacpp" }
func (LlamaCpp) Description() string { return "Failure patterns of llama-server" }

func (LlamaCpp) Rules() []Rule {
	return []Rule{
		{
			ID:      "cache-type-unsupported",
			Summary: "this model cannot use a quantized ${side} cache",
			Hint:    "set ${param} to f16. Quantized types, including q8_0, are not supported.",
			Match: func(line string) (map[string]string, bool) {
				side, ok := tailAfter(line, "does not support a quantized ")
				if !ok || side == "" {
					return nil, false
				}
				side = strings.Fields(side)[0]
				return map[string]string{"side": side, "param": "cache_type_" + strings.ToLower(side)}, true
			},
		},
		{
			ID:      "compute-oom",
			Summary: "the compute buffers do not fit on the device",
			Hint:    "lower n_ubatch and set n_batch to match. Buffer sizes grow with n_ubatch and, for some models, n_ctx. Changing n_cpu_moe or cache settings does not reduce them. Set log_verbosity to 4 to see buffer sizes.",
			Match:   anyOf("failed to allocate compute"),
			Over:    []string{"device-oom"},
		},
		{
			ID:      "cache-oom",
			Summary: "the context cache does not fit on the device",
			Hint:    "lower n_ctx, quantize the cache with cache_type_k and cache_type_v, or keep it in system memory with kv_offload off",
			Match:   anyOf("failed to allocate buffer for kv cache"),
			Over:    []string{"device-oom"},
		},
		{
			ID:      "weights-oom",
			Summary: "the weights placed on the device do not fit in it",
			Hint:    "put fewer layers on the device with n_gpu_layers, keep expert weights in system memory with n_cpu_moe, or leave both unset for the plan to place them",
			Match:   allOf("error loading model", "unable to allocate", "buffer"),
			Over:    []string{"device-oom"},
		},
		{
			ID:      "device-oom",
			Summary: "device ran out of memory",
			Hint:    "check nearby log lines for the failed allocation. Adjust n_gpu_layers or n_cpu_moe for weights, n_ctx or cache_type_k/cache_type_v for cache, and n_ubatch for compute buffers.",
			Match:   anyOf("out of memory", "failed to allocate", "cudaMalloc failed", "alloc_buffer: allocating", "not enough space in the buffer"),
		},
		{
			ID:      "unknown-arch",
			Summary: "this build does not support architecture ${arch}",
			Hint:    "adopt or build a newer runtime that supports ${arch}",
			Match: func(line string) (map[string]string, bool) {
				arch, ok := quotedAfter(line, "unknown model architecture: '", "'")
				if !ok {
					return nil, false
				}
				return map[string]string{"arch": arch}, true
			},
		},
		{
			ID:      "unknown-projector",
			Summary: "this build does not support projector type ${type}",
			Hint:    "clear mmproj to serve text only, or adopt or build a llama.cpp that supports ${type}",
			Match: func(line string) (map[string]string, bool) {
				kind, ok := tailAfter(line, "unknown projector type: ")
				if !ok || kind == "" {
					return nil, false
				}
				return map[string]string{"type": strings.Fields(kind)[0]}, true
			},
		},
		{
			ID:      "projector-load",
			Summary: "the projector failed to load",
			Hint:    "clear mmproj to serve text only, or name a projector made for this model and this llama.cpp build",
			Match:   anyOf("failed to load multimodal model", "Failed to load CLIP model"),
		},
		{
			ID:      "unknown-pretokenizer",
			Summary: "the tokenizer is newer than this build",
			Hint:    "adopt or build a newer runtime",
			Match:   anyOf("unknown pre-tokenizer type"),
		},
		{
			ID:      "assert",
			Summary: "runtime assertion failed",
			Hint:    "check the runtime issue tracker for this error",
			Match: func(line string) (map[string]string, bool) {
				return nil, contains(line, "GGML_ASSERT")
			},
		},
		{
			ID:      "cache-quant-needs-flash",
			Summary: "a quantized V cache needs flash attention",
			Hint:    "set flash_attn on or use cache_type_v f16",
			Match:   anyOf("V cache quantization requires flash_attn", "quantized V cache requires flash attention"),
		},
		{
			ID:      "port-in-use",
			Summary: "the port is taken",
			Hint:    "free the port or rerun the model to use another port",
			Match:   anyOf("address already in use", "couldn't bind to server socket", "couldn’t bind to server socket"),
		},
		{
			ID:      "gguf-hparams",
			Summary: "this build cannot read the model's hyperparameters${detail}",
			Hint:    "this GGUF targets a different llama.cpp version. Use a compatible runtime or pull an upstream-compatible GGUF, for example from Hugging Face",
			Match: func(line string) (map[string]string, bool) {
				if !contains(line, "error loading model hyperparameters") {
					return nil, false
				}
				names := map[string]string{"detail": ""}
				key, hasKey := quotedAfter(line, "key ", " has wrong array length")
				want, hasWant := quotedAfter(line, "expected ", ",")
				got, hasGot := tailAfter(line, "got ")
				if hasKey && hasWant && hasGot {
					names["detail"] = ", " + key + " holds " + got + " values where it wants " + want
				}
				return names, true
			},
		},
		{
			ID:      "unknown-tensor-type",
			Summary: "the GGUF uses a tensor type this build does not support${detail}",
			Hint:    "the file was quantized by a fork of llama.cpp with its own types. Run it with the build that made it, or pull a GGUF quantized with upstream types",
			Match: func(line string) (map[string]string, bool) {
				if !contains(line, "invalid ggml type") {
					return nil, false
				}
				names := map[string]string{"detail": ""}
				if tensor, ok := quotedAfter(line, "tensor '", "'"); ok {
					names["detail"] = ": " + tensor
					if kind, ok := quotedAfter(line, "invalid ggml type ", "."); ok {
						names["detail"] += " is type " + kind
					}
				}
				return names, true
			},
		},
		{
			ID:      "not-gguf",
			Summary: "the file is not a GGUF model",
			Hint:    "llama.cpp only loads GGUF files. Pull a GGUF quantization, or use a runtime that reads this model's format such as vLLM or SGLang",
			Match:   allOf("invalid magic characters", "expected 'gguf'"),
		},
		{
			// llama.cpp closes every failed load with these lines, whatever stopped it, so a rule that named the cause stands alone
			ID:       "model-load",
			Summary:  "the model failed to load",
			Hint:     "run nebu store verify and check the preceding log lines",
			Match:    anyOf("error loading model", "failed to load model", "unable to load model"),
			Fallback: true,
		},
		{
			ID:      "unknown-device",
			Summary: "this build has no device named ${device}",
			Hint:    "run llama-server --list-devices for this installation. Reprobe the runtime if the listed devices differ from the saved device information.",
			Match: func(line string) (map[string]string, bool) {
				for _, phrase := range []string{"unknown device: ", "invalid device: "} {
					if device, ok := tailAfter(line, phrase); ok && device != "" {
						return map[string]string{"device": device}, true
					}
				}
				return nil, false
			},
		},
		{
			ID:      "bad-flag",
			Summary: "llama.cpp rejected ${flag}",
			Hint:    "${hint}",
			Match: func(line string) (map[string]string, bool) {
				names := map[string]string{
					"flag": "a launch argument",
					"hint": "check the argument and its value against the options this build lists",
				}
				if flag, ok := quotedAfter(line, `error while handling argument "`, `"`); ok {
					names["flag"] = flag
					if replacement, ok := tailAfter(line, "the argument has been removed. use "); ok && replacement != "" {
						names["hint"] = "use " + strings.TrimSuffix(replacement, ".")
					}
					return names, true
				}
				_, ok := anyOf("error: invalid argument", "error: unknown argument", "error: unrecognized argument")(line)
				if !ok {
					return nil, false
				}
				for _, word := range strings.Fields(line) {
					word = strings.Trim(word, `"':,.`)
					if strings.HasPrefix(word, "-") {
						names["flag"], _, _ = strings.Cut(word, "=")
						break
					}
				}
				return names, true
			},
		},
		{
			ID:      "missing-file",
			Summary: "a file the runtime needs is missing",
			Hint:    "run nebu store verify and pull again",
			Match:   anyOf("no such file or directory", "failed to open"),
		},
		{
			ID:      "rpc-graph-leak",
			Summary: "CUDA graph execution failed on a worker",
			Hint:    "enable cuda_disable_graphs on the affected worker",
			Match:   anyOf("cudaGraphInstantiate", "cudaGraphLaunch", "cudaGraphExecUpdate", "CUDA graph update failed", "graph capture failed", "cudaErrorGraphExecUpdateFailure"),
		},
		{
			ID:      "rpc-share-mmap",
			Summary: "the primary node could not map the model file",
			Hint:    "set load_mode to dio on the primary node to read model weights without memory mapping",
			Match:   anyOf("mmap failed:", "MapViewOfFile failed:", "CreateFileMappingA failed:"),
		},
	}
}
