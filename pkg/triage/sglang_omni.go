package triage

// Failures sgl-omni serve prints.
type SGLangOmni struct{}

func (SGLangOmni) ID() string          { return "sglang-omni" }
func (SGLangOmni) Description() string { return "Failure patterns of sgl-omni serve" }

func (SGLangOmni) Rules() []Rule {
	return []Rule{
		{
			ID:      "stage-failed",
			Summary: "a stage of the pipeline failed to start",
			Hint:    "check the first preceding error for the cause",
			Match:   anyOf("Stage process failure during startup", "Stage process(es) died during startup"),
		},
		{
			ID:      "port-in-use",
			Summary: "the port is taken",
			Hint:    "free the port or rerun the model to use another port",
			Match:   anyOf("SGLANG_OMNI_STRICT_PORT=1 forbids falling back"),
		},
	}
}
