package triage

import "testing"

func TestLlamaCppNotGGUFBeatsFallback(t *testing.T) {
	lines := []string{
		"0.00.074.033 I srv    load_model: loading model '/store/model-00001-of-00065.safetensors'",
		"0.00.074.181 E gguf_init_from_reader: invalid magic characters: '????', expected 'GGUF'",
		"0.00.074.310 E llama_model_load: error loading model: llama_model_loader: failed to load model from /store/model-00001-of-00065.safetensors",
		"0.00.074.324 E llama_model_load_from_file_impl: failed to load model",
	}
	hits := Scan([]Set{LlamaCpp{}}, lines)
	if len(hits) != 1 || hits[0].GetId() != "not-gguf" {
		t.Fatalf("expected sole not-gguf hit suppressing model-load fallback, got %+v", hits)
	}
}
