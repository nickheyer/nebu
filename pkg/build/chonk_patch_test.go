package build

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/recipes"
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
