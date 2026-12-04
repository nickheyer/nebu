package triage

import (
	"strings"
	"testing"
)

// Every line here is one vLLM-Omni 0.32.0 logged serving OmniVoice, with the launch directory's path made neutral
func TestVLLMOmniRulesReadItsOwnLines(t *testing.T) {
	scan := func(lines ...string) map[string]string {
		out := map[string]string{}
		for _, h := range Scan([]Set{VLLMOmni{}}, lines) {
			out[h.GetId()] = h.GetSummary()
		}
		return out
	}
	// Two failed executions in a row, here a clip sent without its words to a server launched offline
	breaker := scan(
		"(APIServer pid=2004395) ERROR 11-30 23:27:28 [inline_stage_diffusion_client.py:193] RuntimeError: Failed to load OmniVoice ASR model 'openai/whisper-large-v3-turbo' on device cuda:0: We couldn't connect to 'https://huggingface.co' to load the files, and couldn't find them in the cached files.",
		"(APIServer pid=2004395) WARNING 11-30 23:27:28 [stage_pool.py:213] Stage-0 failed 2 consecutive stage executions; the stage worker is likely corrupted. Rejecting further requests until the engine is restarted.",
	)
	if len(breaker) != 2 || !strings.Contains(breaker["engine-refuses"], "two consecutive engine requests failed") || breaker["clip-without-words"] != "the reference clip had no transcript. The server tried to load openai/whisper-large-v3-turbo for transcription." {
		t.Fatalf("the breaker and what tripped it, the hub line standing behind the clip's: %v", breaker)
	}
	// The same breaker tripped by two requests for no steps, as the server nebu launched logged it
	steps := scan(
		"(APIServer pid=2269039) ERROR 12-01 00:21:25 [async_omni_base.py:268] [AsyncOmni] Orchestrator error for req=speech-bffc7d4b8ba9ce2e-88406cc9 stage-0: Diffusion request speech-bffc7d4b8ba9ce2e-88406cc9 must have positive total_steps, got 0",
		"(APIServer pid=2269039) WARNING 12-01 00:21:25 [stage_pool.py:213] Stage-0 failed 2 consecutive stage executions; the stage worker is likely corrupted. Rejecting further requests until the engine is restarted.",
		"(APIServer pid=2269039) ERROR 12-01 00:21:25 [serving_speech.py:2699] RuntimeError: Diffusion request speech-822c1083ddc229f5-a4dbc880 must have positive total_steps, got -3",
	)
	if len(steps) != 2 || steps["steps-not-positive"] != "Invalid denoising step count: 0" || steps["engine-refuses"] == "" {
		t.Fatalf("the breaker tripped by a step count: %v", steps)
	}
	// A launch directory without the part the checkpoint loads
	part := scan(
		"OSError: Repo id must be in the form 'repo_name' or 'namespace/repo_name': '/data/store/prepared/hf/k2-fsa/OmniVoice/default/vllm-omni/model/audio_tokenizer'. Use `repo_type` argument if needed.",
		"(APIServer pid=2061638) ERROR 11-30 23:38:05 [multiproc_executor.py:420] Rank 0 scheduler is dead. Please check if there are relevant logs.",
		"(APIServer pid=2061638) ERROR 11-30 23:38:06 [stage_runtime.py:313] [StageRuntime] Stage initialization failed; shutting down 0 initialized client(s)",
		"RuntimeError: Orchestrator initialization failed: ",
	)
	if len(part) != 1 || part["part-missing"] != "the checkpoint loads a part from audio_tokenizer/, which is not in its launch directory" {
		t.Fatalf("a missing part stands for the stage that failed on it: %v", part)
	}
	// A device without room for the weights
	oom := scan(
		"torch.OutOfMemoryError: CUDA out of memory. Tried to allocate 12.00 MiB. GPU 0 has a total capacity of 11.65 GiB of which 40.31 MiB is free. Process 2086 has 304.55 MiB memory in use.",
		"(APIServer pid=1972376) ERROR 11-30 23:21:44 [stage_runtime.py:313] [StageRuntime] Stage initialization failed; shutting down 0 initialized client(s)",
		"RuntimeError: Orchestrator initialization failed: ",
	)
	if len(oom) != 1 || oom["device-oom"] != "device ran out of memory" {
		t.Fatalf("out of memory at start: %v", oom)
	}
	// One request too long for what the device has left, as its answer and the log both put it
	if hits := scan("(APIServer pid=1783819) ERROR 11-30 23:07:37 [serving_speech.py:2699] RuntimeError: CUDA error: out of memory"); hits["device-oom"] == "" {
		t.Fatalf("out of memory in a request: %v", hits)
	}
	// A stage setting the stage's engine does not take
	field := scan("ValueError: Unknown diffusion config field(s) for stage 0: 'default_sampling_params'")
	if len(field) != 1 || field["stage-setting"] != "stage 0 does not support setting 'default_sampling_params'" {
		t.Fatalf("an unknown stage setting: %v", field)
	}
	// Per step execution with no step count
	if hits := scan("(APIServer pid=2025850) ERROR 11-30 23:30:22 [inline_stage_diffusion_client.py:193]     assert sampling.num_inference_steps is not None"); hits["steps-unset"] == "" {
		t.Fatalf("no step count: %v", hits)
	}
	// A stage that failed with no cause this set knows is still named
	if hits := scan("RuntimeError: Orchestrator initialization failed: "); len(hits) != 1 || hits["stage-failed"] == "" {
		t.Fatalf("a bare stage failure: %v", hits)
	}
	// A repository's name in the same error is no path, so it names no part
	if hits := scan("OSError: Repo id must be in the form 'repo_name' or 'namespace/repo_name': 'not a repo'. Use `repo_type` argument if needed."); hits["part-missing"] != "" {
		t.Fatalf("a bad repository name is not a missing part: %v", hits)
	}
	// A server that started and served logs nothing a rule takes for a failure
	if hits := scan(
		"(APIServer pid=1783819) INFO 11-30 23:01:19 [api_server.py:902] Detected diffusion mode (1 diffusion stage(s))",
		"(APIServer pid=1783819) INFO 11-30 23:01:19 [api_server.py:992] Pure diffusion API server initialized for model: omnivoice",
		"(APIServer pid=1783819) INFO 11-30 23:01:44 [stats.py:947] [OmniTiming] req=speech-88e52546889e6349-8e6c0ce2 total=0.63s engine=0.63s stages=[0:0.63s]",
		"(APIServer pid=2004395) INFO 11-30 23:29:32 [orchestrator.py:679] [Orchestrator] Aborted request(s) ['speech-b2eb701f3b3f11c3-a8bf29f6']",
		`INFO:     127.0.0.1:53198 - "POST /v1/audio/speech HTTP/1.1" 400 Bad Request`,
	); len(hits) != 0 {
		t.Fatalf("a healthy log has no hits: %v", hits)
	}
}
