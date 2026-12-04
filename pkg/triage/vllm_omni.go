package triage

import (
	"path"
	"regexp"
	"strings"
)

// The failures vllm serve --omni prints, as vLLM-Omni 0.32.0 serving a speech checkpoint printed them
type VLLMOmni struct{}

func (VLLMOmni) ID() string          { return "vllm-omni" }
func (VLLMOmni) Description() string { return "Failure patterns of vllm serve --omni" }

var (
	// A loader given a directory that is not there takes its path for a repository's name and says so
	omniPartRe = regexp.MustCompile(`Repo id must be in the form 'repo_name' or 'namespace/repo_name': '([^']+)'`)
	// The transcriber a speech model loads when a reference clip comes without its words
	omniASRRe = regexp.MustCompile(`Failed to load \S+ ASR model '([^']+)'`)
	// A stage setting the stage's engine does not take
	omniFieldRe = regexp.MustCompile(`Unknown \w+ config field\(s\) for stage (\d+): (.+)$`)
	// A request whose step count the denoiser cannot run
	omniStepsRe = regexp.MustCompile(`must have positive total_steps, got (-?\d+)`)
)

func (VLLMOmni) Rules() []Rule {
	return []Rule{
		{
			ID:      "engine-refuses",
			Summary: "two consecutive engine requests failed. vLLM-Omni will fail health checks until it restarts.",
			Hint:    "nebu will relaunch the server. Check preceding errors for the cause: text exceeding device memory, zero denoising steps, or a reference clip without a transcript on a server that processes whole requests.",
			Match:   anyOf("Rejecting further requests until the engine is restarted"),
		},
		{
			ID:      "device-oom",
			Summary: "device ran out of memory",
			Hint:    "Reduce concurrency, free GPU memory, or split long input into shorter sentences. For multiple stages, check each stage GPU memory fraction.",
			Match:   anyOf("torch.OutOfMemoryError", "CUDA out of memory", "CUDA error: out of memory"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "part-missing",
			Summary: "the checkpoint loads a part from ${part}/, which is not in its launch directory",
			Hint:    "download the model again without alone to include its repository components",
			Match: func(line string) (map[string]string, bool) {
				m := omniPartRe.FindStringSubmatch(line)
				if m == nil || !strings.HasPrefix(m[1], "/") {
					return nil, false
				}
				return map[string]string{"part": path.Base(m[1])}, true
			},
			Over: []string{"stage-failed"},
		},
		{
			ID:      "clip-without-words",
			Summary: "the reference clip had no transcript. The server tried to load ${model} for transcription.",
			Hint:    "send ref_text with ref_audio",
			Match: func(line string) (map[string]string, bool) {
				if m := omniASRRe.FindStringSubmatch(line); m != nil {
					return map[string]string{"model": m[1]}, true
				}
				return nil, false
			},
			Over: []string{"hub-offline"},
		},
		{
			ID:      "hub-offline",
			Summary: "the server could not connect to Hugging Face to download a required file",
			Hint:    "a required file is missing from the model directory. Download the model components.",
			Match:   anyOf("couldn't connect to 'https://huggingface.co'"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "stage-setting",
			Summary: "stage ${stage} does not support setting ${fields}",
			Hint:    "remove it from stage_overrides or from the deploy config",
			Match: func(line string) (map[string]string, bool) {
				if m := omniFieldRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
					return map[string]string{"stage": m[1], "fields": m[2]}, true
				}
				return nil, false
			},
			Over: []string{"stage-failed"},
		},
		{
			ID:      "steps-not-positive",
			Summary: "Invalid denoising step count: ${steps}",
			Hint:    "set extra_params.num_inference_steps to at least 1 or omit it. Two consecutive requests with an invalid step count prevent the engine from accepting further requests.",
			Match: func(line string) (map[string]string, bool) {
				if m := omniStepsRe.FindStringSubmatch(line); m != nil {
					return map[string]string{"steps": m[1]}, true
				}
				return nil, false
			},
		},
		{
			ID:      "steps-unset",
			Summary: "step execution is enabled without a step count",
			Hint:    "set num_inference_steps, or turn step_execution off",
			Match:   anyOf("assert sampling.num_inference_steps is not None"),
		},
		{
			ID:      "stage-failed",
			Summary: "a stage failed to start",
			Hint:    "check the first preceding error for the cause",
			Match:   anyOf("Stage initialization failed", "Orchestrator initialization failed"),
		},
		{
			ID:      "port-in-use",
			Summary: "the port is taken",
			Hint:    "free the port or rerun the model to use another port",
			Match:   anyOf("address already in use"),
		},
	}
}
