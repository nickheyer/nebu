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
			Summary: "two requests in a row failed inside the engine, after which vLLM-Omni answers its health with a failure until it is restarted",
			Hint:    "nebu relaunches it. The errors before this line say what failed: a text too long for the device's memory, a request for no denoising steps, or on a server that runs requests whole a reference clip sent without its transcript",
			Match:   anyOf("Rejecting further requests until the engine is restarted"),
		},
		{
			ID:      "device-oom",
			Summary: "device ran out of memory",
			Hint:    "lower max_num_seqs, set dtype to float16, or free the device. One long text takes far more than several short ones, so cut it into sentences",
			Match:   anyOf("torch.OutOfMemoryError", "CUDA out of memory", "CUDA error: out of memory"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "part-missing",
			Summary: "the checkpoint loads a part from ${part}/, which is not in its launch directory",
			Hint:    "pull the model again without alone, so the parts in its repository come with it",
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
			Summary: "a reference clip came without its transcript, so the server tried to load ${model} to write one",
			Hint:    "send ref_text with ref_audio. nebu launches the server offline, so it loads nothing it was not given",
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
			Summary: "the server reached for a file on the Hugging Face hub, which nebu launches it without",
			Hint:    "the model's directory lacks a file its loader wants. Pull the model again, with its parts",
			Match:   anyOf("couldn't connect to 'https://huggingface.co'"),
			Over:    []string{"stage-failed"},
		},
		{
			ID:      "stage-setting",
			Summary: "stage ${stage} takes no setting named ${fields}",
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
			Summary: "a request asked for ${steps} denoising steps",
			Hint:    "send extra_params.num_inference_steps of one or more, or leave it out. Two such requests in a row make the engine refuse every request after them",
			Match: func(line string) (map[string]string, bool) {
				if m := omniStepsRe.FindStringSubmatch(line); m != nil {
					return map[string]string{"steps": m[1]}, true
				}
				return nil, false
			},
		},
		{
			ID:      "steps-unset",
			Summary: "requests run step by step with no step count to run",
			Hint:    "set num_inference_steps, or turn step_execution off",
			Match:   anyOf("assert sampling.num_inference_steps is not None"),
		},
		{
			ID:      "stage-failed",
			Summary: "a stage failed to start",
			Hint:    "the first error above this line says why",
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
