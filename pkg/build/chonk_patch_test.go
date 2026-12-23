package build

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
)

func TestLlamaCppPatchesAllParseUnified(t *testing.T) {
	patches := (recipes.LlamaCpp{}).Patches()
	if len(patches) < 10 {
		t.Fatalf("expected default and opt-in patches, got %d", len(patches))
	}
	seen := map[string]bool{}
	for _, p := range patches {
		if p.ID == "" || p.Description == "" {
			t.Fatalf("patch missing id or description: %+v", p)
		}
		if seen[p.ID] {
			t.Fatalf("duplicate patch id %q", p.ID)
		}
		seen[p.ID] = true
		for i, form := range forms(p) {
			parsed, err := parseUnified(form)
			if err != nil {
				t.Fatalf("patch %s form %d failed parseUnified: %v", p.ID, i, err)
			}
			if len(parsed) == 0 {
				t.Fatalf("patch %s form %d parsed zero files", p.ID, i)
			}
		}
	}
	for _, id := range []string{
		"server-empty-slot-first",
		"server-resident-idle-slots",
		"llama-mmap-prefetch",
		"llama-cuda-int64-offsets",
		"chonk-argmax-parity",
		"chonk-lightning-indexer-f32",
		"chonk-cache-fill",
		"chonk-v1-core",
		"chonk-v2-broadening",
		"chonk-v2-sniper-strikes",
		"chonk-low-ram",
	} {
		if !seen[id] {
			t.Errorf("missing expected patch %q", id)
		}
	}
}

func TestLlamaCppOptInPatchSelection(t *testing.T) {
	rc := recipes.LlamaCpp{}
	host := &v1.HostProfile{Os: "linux", Arch: "amd64"}

	sel, err := Select(rc, host, Options{Variant: "cpu"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sel.Patches, []string{"server-empty-slot-first", "server-resident-idle-slots"}) {
		t.Fatalf("default selection included unexpected patches: %v", sel.Patches)
	}

	optIn, err := Select(rc, host, Options{
		Variant: "cpu",
		Patches: []*v1.Patch{{Id: "llama-mmap-prefetch"}, {Id: "chonk-argmax-parity"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(optIn.Patches, []string{
		"server-empty-slot-first",
		"server-resident-idle-slots",
		"llama-mmap-prefetch",
		"chonk-argmax-parity",
	}) {
		t.Fatalf("opt-in selection patches = %v", optIn.Patches)
	}

	skipped, err := Select(rc, host, Options{
		Variant:     "cpu",
		Patches:     []*v1.Patch{{Id: "llama-mmap-prefetch"}},
		SkipPatches: []string{"llama-mmap-prefetch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(skipped.Patches, "llama-mmap-prefetch") {
		t.Fatalf("skip must exclude opted-in patch: %v", skipped.Patches)
	}

	for name, tc := range map[string]struct {
		patches []*v1.Patch
		wantErr string
	}{
		"opt-in with content":  {[]*v1.Patch{{Id: "chonk-v1-core", Content: "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n"}}, "built in and takes no url or content"},
		"opt-in with url":      {[]*v1.Patch{{Id: "chonk-v1-core", Url: "https://example.invalid/p.patch"}}, "built in and takes no url or content"},
		"duplicate opt-in":     {[]*v1.Patch{{Id: "chonk-v1-core"}, {Id: "chonk-v1-core"}}, "two patches are named"},
		"default patch opt-in": {[]*v1.Patch{{Id: "server-empty-slot-first"}}, "two patches are named"},
	} {
		if _, err := Select(rc, host, Options{Variant: "cpu", Patches: tc.patches}); !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: got %v, want ErrSelection containing %q", name, err, tc.wantErr)
		}
	}
}

func TestLlamaMmapPrefetchPatchApplies(t *testing.T) {
	patch := recipePatch(t, recipes.LlamaCpp{}, "llama-mmap-prefetch")
	const rel = "src/llama-model-loader.cpp"
	indented := `bool llama_model_loader::load_all_data() {
                mmap_used.first  = std::min(mmap_used.first,  weight->offs);
                mmap_used.second = std::max(mmap_used.second, weight->offs + n_size);
            } else {
                ggml_backend_tensor_set(cur, data, 0, n_size);
            }
        } else {
`
	got := applyInline(t, patch, rel, indented)
	wantCounts(t, patch.ID, got, map[string]int{
		"llama_prefetch({ { data, n_size } });":          1,
		"ggml_backend_tensor_set(cur, data, 0, n_size);": 1,
	})
	if strings.Index(got, "llama_prefetch") > strings.Index(got, "ggml_backend_tensor_set") {
		t.Fatalf("llama_prefetch must run before ggml_backend_tensor_set:\n%s", got)
	}
}

func TestChonkArgmaxParityPatchApplies(t *testing.T) {
	patch := recipePatch(t, recipes.LlamaCpp{}, "chonk-argmax-parity")
	const rel = "ggml/src/ggml-cuda/argmax.cu"
	excerpt := `static __global__ void argmax_f32() {
    const float * rowx = x + row * s01;

    for (int32_t col = threadIdx.x; col < ncols; col += blockDim.x) {
        const float val = rowx[col * s00];
        if (val > maxval || (argmax < 0 && val == maxval)) {
            maxval = val;
            argmax = col;
        }
    }

    for (int offset = WARP_SIZE/2; offset > 0; offset >>= 1) {
        const float val = ggml_cuda_shfl_xor(maxval, offset, WARP_SIZE);
        const int   col = ggml_cuda_shfl_xor(argmax, offset, WARP_SIZE);
        if (val > maxval) {
            maxval = val;
            argmax = col;
        }
    }

    if (warp_id == 0) {
        if (threadIdx.x < 32) {
            for (int offset = WARP_SIZE/2; offset > 0; offset >>= 1) {
                const float val = ggml_cuda_shfl_xor(maxval, offset, WARP_SIZE);
                const int   col = ggml_cuda_shfl_xor(argmax, offset, WARP_SIZE);
                if (val > maxval) {
                    maxval = val;
                    argmax = col;
                }
            }
        }
    }
}
`
	got := applyInline(t, patch, rel, excerpt)
	wantCounts(t, patch.ID, got, map[string]int{
		"const float val = col == 0 && isnan(xcol) ? INFINITY : xcol;":                       1,
		"if (val > maxval || (val == maxval && col >= 0 && (argmax < 0 || col < argmax))) {": 2,
		"const float val = rowx[col * s00];":                                                 0,
	})
}

func TestLlamaCudaInt64OffsetsPatchApplies(t *testing.T) {
	patch := recipePatch(t, recipes.LlamaCpp{}, "llama-cuda-int64-offsets")
	root := t.TempDir()

	files := map[string]string{
		"ggml/src/ggml-cuda/mmq.cuh": `// dst is a tensor of type type_dst, offset_dst is the offset of the tile in its values.
template <ggml_type type, int J, bool fallback, bool fixup, ggml_prec prec_src1, bool has_fusion>
static __device__ __forceinline__ void mul_mat_q_process_tile(
        const char * __restrict__ x, const char * __restrict__ x_gate, const int offset_x, const int * __restrict__ y,
        const int * __restrict__ ids_dst, void * __restrict__ dst, const int64_t offset_dst, float * __restrict__ tmp_fixup,
        const float * __restrict__ y_scale, const ggml_glu_op glu_op, const float glu_limit,
        const float * __restrict__ x_scale, const float * __restrict__ gate_scale,
        const int stride_row_x, const int ncols_y, const int stride_col_dst,
        const int tile_x_i_max, const int tile_y_j_sup, const int kb0_start, const int kb0_stop, const ggml_type type_dst) {

    constexpr int sz = sizeof(block_q8_1_mmq) / sizeof(int);

    for (int kb0 = kb0_start; kb0 < kb0_stop; kb0 += blocks_per_iter) {
        load_tiles(x, x_gate, tile_x, offset_x + kb0, tile_x_i_max, stride_row_x);
        {
            const int * by0 = y + ncols_y * (kb0 * qk / ne_block) * sz;
#pragma unroll
        }
    }
}

static __global__ void mul_mat_q() {
    {

        const int tile_x_i_max = nrows_x - it*I_dst - 1;

        const int offset_x = fastdiv(wt, sample_ratio)*stride_sample_x + fastdiv(zt, channel_ratio)*stride_channel_x + it*I_dst*stride_row_x;

        // With ids the NVFP4 weight scales are per expert.
        const float * x_scale_tile    = x_scale    && ids_dst ? x_scale    + zt : x_scale;
        const float * gate_scale_tile = gate_scale && ids_dst ? gate_scale + zt : gate_scale;
    }
    while (true) {

        const int tile_x_i_max = nrows_x - it*I - 1;

        const int offset_x = fastdiv(wt, sample_ratio)*stride_sample_x + fastdiv(zt, channel_ratio)*stride_channel_x + it*I*stride_row_x;

        const float * x_scale_tile = x_scale && ids_dst ? x_scale + zt : x_scale;

    }

    const int tile_x_i_max = nrows_x - it*I - 1;

    const int offset_x = fastdiv(wt, sample_ratio)*stride_sample_x + fastdiv(zt, channel_ratio)*stride_channel_x + it*I*stride_row_x;

    const float * x_scale_tile = x_scale && ids_dst ? x_scale + zt : x_scale;

}
`,
		"ggml/src/ggml-cuda/mmvq.cu": `static __global__ void mul_mat_vec_q() {
    float tmp_gate[ncols_dst][rows_per_cuda_block] = {{0.0f}};

    const block_q8_1 * y = ((const block_q8_1 *) vy) + sample_y*stride_sample_y + channel_y*stride_channel_y;
    const int kbx_offset = sample_x*stride_sample_x + channel_x*stride_channel_x + row0*stride_row_x;

    for (int kbx = tid / (qi/vdr); kbx < blocks_per_row_x; kbx += blocks_per_iter) {
        const int kby = kbx * (qk/QK8_1); // y block index that aligns with kbx

#if __CUDA_ARCH__ == GGML_CUDA_CC_GB10
        if constexpr (mmvq_should_prefetch(type)) {
            if (kbx_pf < blocks_per_row_x) {
#pragma unroll
                for (int i = 0; i < rows_per_cuda_block; ++i) {
                    const size_t off = (size_t)(kbx_offset + i*stride_row_x + kbx_pf) * ggml_cuda_type_traits<type>::bs;
                    ggml_cuda_prefetch_l2((const char *) vx + off);
                    if constexpr (has_fusion) {
                        if (use_gate) {
                            ggml_cuda_prefetch_l2((const char *) vgate + off);
                        }
                    }
                }
            }
        }
#endif

#pragma unroll
        for (int j = 0; j < ncols_dst; ++j) {
#pragma unroll
            for (int i = 0; i < rows_per_cuda_block; ++i) {
                tmp[j][i] += vec_dot_q_cuda(
                    vx, &y[j*stride_col_y + kby], kbx_offset + i*stride_row_x + kbx, kqs);
                if constexpr (has_fusion) {
                    if (use_gate) {
                        tmp_gate[j][i] += vec_dot_q_cuda(
                            vgate, &y[j*stride_col_y + kby], kbx_offset + i*stride_row_x + kbx, kqs);
                    }
                }
            }
        }
    }
}

static __global__ void mul_mat_vec_q_moe() {
    const uint32_t channel_y = fastmodulo(channel_dst, nchannels_y);

    const block_q8_1 * y = ((const block_q8_1 *) vy) + channel_y*stride_channel_y + token_idx*stride_col_y;
    const int kbx_offset  = channel_x*stride_channel_x + row0*stride_row_x;

    // partial sum for each thread
    float tmp[c_rows_per_block] = {0.0f};
    float tmp_gate[c_rows_per_block] = {0.0f};

    for (int kbx = threadIdx.x / (qi/vdr); kbx < blocks_per_row_x; kbx += blocks_per_iter) {
        const int kby = kbx * (qk/QK8_1);
        const int kqs = vdr * (threadIdx.x % (qi/vdr));

#pragma unroll
        for (int i = 0; i < c_rows_per_block; ++i) {
            tmp[i] += vec_dot_q_cuda(vx, &y[kby], kbx_offset + i*stride_row_x + kbx, kqs);
            if constexpr (has_fusion) {
                if (use_gate) {
                    tmp_gate[i] += vec_dot_q_cuda(vgate, &y[kby], kbx_offset + i*stride_row_x + kbx, kqs);
                }
            }
        }
    }
}
`,
	}

	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	wantTouched := []string{"ggml/src/ggml-cuda/mmq.cuh", "ggml/src/ggml-cuda/mmvq.cu"}
	for round := range 2 {
		touched, form, err := applyForms(root, forms(patch), 1)
		if err != nil || form != 0 || !slices.Equal(touched, wantTouched) {
			t.Fatalf("%s round %d: touched=%v form=%d err=%v", patch.ID, round, touched, form, err)
		}
	}

	mmqOut, err := os.ReadFile(filepath.Join(root, "ggml/src/ggml-cuda/mmq.cuh"))
	if err != nil {
		t.Fatal(err)
	}
	wantCounts(t, patch.ID+" mmq.cuh", string(mmqOut), map[string]int{
		"const int64_t offset_x":                        4,
		"const int64_t x_byte_offset = offset_x *":      1,
		"load_tiles(x, x_gate, tile_x, kb0,":            1,
		"load_tiles(x, x_gate, tile_x, offset_x + kb0,": 0,
		"const int offset_x":                            0,
	})

	mmvqOut, err := os.ReadFile(filepath.Join(root, "ggml/src/ggml-cuda/mmvq.cu"))
	if err != nil {
		t.Fatal(err)
	}
	wantCounts(t, patch.ID+" mmvq.cu", string(mmvqOut), map[string]int{
		"const int64_t kbx_offset":    2,
		"const int64_t x_byte_offset": 2,
		"kbx_offset + i*stride_row_x": 0,
		"const int kbx_offset":        0,
	})
}

func applyInline(t *testing.T, p recipes.Patch, rel, src string) string {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	for round := range 2 {
		touched, form, err := applyForms(root, forms(p), 1)
		if err != nil || form != 0 || !slices.Equal(touched, []string{rel}) {
			t.Fatalf("%s round %d: touched=%v form=%d err=%v", p.ID, round, touched, form, err)
		}
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
