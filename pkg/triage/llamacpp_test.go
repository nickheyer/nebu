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

func TestLlamaCppCudaIllegalMemoryAccess(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{
			name: "driver message",
			line: "ggml_cuda_compute_forward: CUDA error: an illegal memory access was encountered",
		},
		{
			name: "illegal address symbol",
			line: "CUDA error cudaErrorIllegalAddress while executing graph",
		},
		{
			name: "misaligned address symbol",
			line: "backend failed: cudaerrorMisalignedAddress",
		},
		{
			name: "misaligned address phrase",
			line: "CUDA error: misaligned address in copy",
		},
		{
			name: "driver illegal address enum",
			line: "cuStreamSynchronize returned CUDA_ERROR_ILLEGAL_ADDRESS",
		},
		{
			name: "driver misaligned address enum",
			line: "cuLaunchKernel returned CUDA_ERROR_MISALIGNED_ADDRESS",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines := []string{
				tc.line,
				"0.00.074.324 E llama_model_load_from_file_impl: failed to load model",
			}
			hits := Scan([]Set{LlamaCpp{}}, lines)
			if len(hits) != 1 || hits[0].GetId() != "cuda-illegal-memory-access" {
				t.Fatalf("expected sole cuda-illegal-memory-access hit, got %+v", hits)
			}
		})
	}
}

func TestLlamaCppCPUSigill(t *testing.T) {
	want := []struct {
		name string
		line string
	}{
		{
			name: "signal name",
			line: "runtime exited with signal SIGILL",
		},
		{
			name: "illegal instruction",
			line: "llama-server: illegal instruction (core dumped)",
		},
		{
			name: "illegal instruction from cuda-named binary path",
			line: "/opt/nebu/runtimes/llama-cuda/llama-server: Illegal instruction",
		},
	}
	for _, tc := range want {
		t.Run(tc.name, func(t *testing.T) {
			hits := Scan([]Set{LlamaCpp{}}, []string{tc.line})
			if len(hits) != 1 || hits[0].GetId() != "cpu-sigill" {
				t.Fatalf("expected sole cpu-sigill hit, got %+v", hits)
			}
		})
	}

	skip := []struct {
		name string
		line string
	}{
		{
			name: "cuda illegal instruction message",
			line: "CUDA error: an illegal instruction was encountered",
		},
		{
			name: "cuda error illegal instruction",
			line: "CUDA error: illegal instruction",
		},
		{
			name: "cuda error symbol",
			line: "cudaErrorIllegalInstruction in kernel launch",
		},
		{
			name: "cuda runtime error illegal instruction",
			line: "CUDA runtime error: illegal instruction",
		},
		{
			name: "cuda driver error illegal instruction",
			line: "CUDA driver error: illegal instruction",
		},
		{
			name: "ggml cuda error illegal instruction",
			line: "ggml_cuda_error: illegal instruction",
		},
		{
			name: "unrelated line",
			line: "srv  load_model: model loaded successfully",
		},
	}
	for _, tc := range skip {
		t.Run(tc.name, func(t *testing.T) {
			hits := Scan([]Set{LlamaCpp{}}, []string{tc.line})
			if len(hits) != 0 {
				t.Fatalf("expected no hits for %q, got %+v", tc.line, hits)
			}
		})
	}
}

func TestLlamaCppMoEPrefetchInactive(t *testing.T) {
	want := []struct {
		name string
		line string
	}{
		{
			name: "compact json",
			line: `MOE_CACHE_STATS {"hits":120,"misses":8,"prefetch_issued":0,"prefetch_hit":0}`,
		},
		{
			name: "spaced json",
			line: `MOE_CACHE_STATS {"hits": 120, "misses": 8, "prefetch_issued": 0}`,
		},
		{
			name: "multi-space json",
			line: `MOE_CACHE_STATS "prefetch_issued":  0`,
		},
		{
			name: "spaced text format",
			line: "MOE_CACHE_STATS prefetch_issued = 0",
		},
		{
			name: "text format",
			line: "MOE_CACHE_STATS hits=120 misses=8 prefetch_issued=0",
		},
		{
			name: "trailing sentence period",
			line: "MOE_CACHE_STATS prefetch_issued=0.",
		},
		{
			name: "quoted zero value",
			line: `MOE_CACHE_STATS "prefetch_issued":"0"`,
		},
	}
	for _, tc := range want {
		t.Run(tc.name, func(t *testing.T) {
			hits := Scan([]Set{LlamaCpp{}}, []string{tc.line})
			if len(hits) != 1 || hits[0].GetId() != "moe-prefetch-inactive" {
				t.Fatalf("expected sole moe-prefetch-inactive hit, got %+v", hits)
			}
		})
	}

	skip := []struct {
		name string
		line string
	}{
		{
			name: "nonzero json",
			line: `MOE_CACHE_STATS {"hits":120,"misses":8,"prefetch_issued":128}`,
		},
		{
			name: "nonzero spaced json",
			line: `MOE_CACHE_STATS {"hits": 120, "misses": 8, "prefetch_issued": 128}`,
		},
		{
			name: "nonzero text",
			line: "MOE_CACHE_STATS hits=120 misses=8 prefetch_issued=128",
		},
		{
			name: "prefixed key text",
			line: "MOE_CACHE_STATS max_prefetch_issued=0",
		},
		{
			name: "prefixed key json",
			line: `MOE_CACHE_STATS {"max_prefetch_issued":0}`,
		},
		{
			name: "leading zero multi-digit text",
			line: "MOE_CACHE_STATS hits=120 misses=8 prefetch_issued=01",
		},
		{
			name: "fractional zero",
			line: `MOE_CACHE_STATS {"prefetch_issued":0.5}`,
		},
		{
			name: "missing marker",
			line: `debug stats {"prefetch_issued":0}`,
		},
		{
			name: "unrelated line",
			line: "llama_kv_cache_init: kv size = 8192",
		},
	}
	for _, tc := range skip {
		t.Run(tc.name, func(t *testing.T) {
			hits := Scan([]Set{LlamaCpp{}}, []string{tc.line})
			if len(hits) != 0 {
				t.Fatalf("expected no hits for %q, got %+v", tc.line, hits)
			}
		})
	}

	t.Run("suppressed by concrete rule", func(t *testing.T) {
		lines := []string{
			`MOE_CACHE_STATS {"prefetch_issued":0}`,
			"ggml_cuda_compute_forward: CUDA error: an illegal memory access was encountered",
		}
		hits := Scan([]Set{LlamaCpp{}}, lines)
		if len(hits) != 1 || hits[0].GetId() != "cuda-illegal-memory-access" {
			t.Fatalf("expected sole cuda-illegal-memory-access hit, got %+v", hits)
		}
	})

	t.Run("does not suppress model-load fallback", func(t *testing.T) {
		lines := []string{
			`MOE_CACHE_STATS {"prefetch_issued":0}`,
			"0.00.074.324 E llama_model_load_from_file_impl: failed to load model",
		}
		hits := Scan([]Set{LlamaCpp{}}, lines)
		if len(hits) != 2 || hits[0].GetId() != "model-load" || hits[1].GetId() != "moe-prefetch-inactive" {
			t.Fatalf("expected model-load and moe-prefetch-inactive hits, got %+v", hits)
		}
	})
}
