package triage

// Failures sgl-omni serve prints.
type SGLangOmni struct{}

func (SGLangOmni) ID() string          { return "sglang-omni" }
func (SGLangOmni) Description() string { return "Failure patterns of sgl-omni serve" }

func (SGLangOmni) Rules() []Rule {
	return []Rule{
		{
			ID:      "device-oom",
			Summary: "device ran out of memory while loading or running a stage",
			Hint:    "free device memory or pick a smaller model or precision",
			Match:   anyOf("CUDA out of memory", "OutOfMemoryError", "not enough memory"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "missing-module",
			Summary: "the sglang-omni environment is missing a required Python package",
			Hint:    "reinstall or rebuild sglang-omni with the missing dependency",
			Match:   anyOf("ModuleNotFoundError", "ImportError:"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "unsupported-model",
			Summary: "sglang-omni does not support this model architecture",
			Hint:    "check the model card or try another runtime such as vllm-omni or audiocpp",
			Match:   anyOf("Unsupported model", "is not supported", "Unknown pipeline", "KeyError: 'model_type'"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "port-in-use",
			Summary: "the port is taken",
			Hint:    "free the port or rerun the model to use another port",
			Match:   anyOf("SGLANG_OMNI_STRICT_PORT=1 forbids falling back", "address already in use"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:       "stage-failed",
			Summary:  "a stage of the pipeline failed to start",
			Hint:     "check the first preceding error for the cause",
			Match:    anyOf("Stage process failure during startup", "Stage process(es) died during startup"),
			Fallback: true,
		},
	}
}
