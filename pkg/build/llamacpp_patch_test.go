package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/recipes"
)

// A recipe patch by id
func recipePatch(t *testing.T, rc recipes.Recipe, id string) recipes.Patch {
	t.Helper()
	for _, p := range rc.Patches() {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("recipe %s carries no patch %s", rc.ID(), id)
	return recipes.Patch{}
}

// Every form a patch may land in, the one for the source as it is now first
func forms(p recipes.Patch) [][]byte { return append([][]byte{p.Content}, p.Older...) }

// A tree holding one excerpt of upstream at the path the patch names
func excerptTree(t *testing.T, excerpt, rel string) (root, path string) {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("testdata", excerpt))
	if err != nil {
		t.Fatal(err)
	}
	root = t.TempDir()
	path = filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, src, 0o644); err != nil {
		t.Fatal(err)
	}
	return root, path
}

// Applies a patch twice to an excerpt
func applyTo(t *testing.T, p recipes.Patch, excerpt, rel string, want int) string {
	t.Helper()
	root, path := excerptTree(t, excerpt, rel)
	for round := range 2 {
		touched, form, err := applyForms(root, forms(p), 1)
		if err != nil || len(touched) != 1 || touched[0] != rel {
			t.Fatalf("%s on %s, round %d: touched %v: %v", p.ID, excerpt, round, touched, err)
		}
		if form != want {
			t.Fatalf("%s on %s, round %d: form %d fits, want form %d", p.ID, excerpt, round, form, want)
		}
	}
	for i, form := range forms(p) {
		if i == want {
			continue
		}
		other, _ := excerptTree(t, excerpt, rel)
		if _, _, err := applyForms(other, [][]byte{form}, 1); err == nil {
			t.Fatalf("%s on %s: form %d fits a layout it was not written for", p.ID, excerpt, i)
		}
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Counts of the text a patched source must and must not hold
func wantCounts(t *testing.T, what, got string, counts map[string]int) {
	t.Helper()
	for text, want := range counts {
		if n := strings.Count(got, text); n != want {
			t.Errorf("%s: %q appears %d times, want %d", what, text, n, want)
		}
	}
	if t.Failed() {
		t.Fatalf("%s, the patched source:\n%s", what, got)
	}
}

// The slot patch lands on every layout of slot selection upstream has had since it was written: in
// server-slot-sched.cpp since ggml-org/llama.cpp#32154, in server-context.cpp before
func TestLlamaCppEmptySlotPatchApplies(t *testing.T) {
	patch := recipePatch(t, recipes.LlamaCpp{}, "server-empty-slot-first")
	for _, layout := range []struct {
		excerpt, rel string
		form         int
		// The pick that runs once the weak match yields
		lru string
	}{
		{"llamacpp_slot_sched.cpp", "tools/server/server-slot-sched.cpp", 0, "get_free_slot_infos(slots, 1, -1)"},
		{"llamacpp_get_available_slot.cpp", "tools/server/server-context.cpp", 1, "get_free_slots(1, -1)"},
	} {
		got := applyTo(t, patch, layout.excerpt, layout.rel, layout.form)
		wantCounts(t, layout.excerpt, got, map[string]int{"selected empty slot over a weak match": 1, "ret = nullptr;": 2})
		// The yield sits after the weak match is saved to the prompt cache and before the LRU pick runs
		save, yield, lru := strings.Index(got, "update_cache = true;"), strings.Index(got, "selected empty slot over a weak match"), strings.Index(got, layout.lru)
		if !(save >= 0 && save < yield && yield < lru) {
			t.Fatalf("%s: yield at %d is not between the cache save at %d and the LRU pick at %d", layout.excerpt, yield, save, lru)
		}
	}
}

// The idle slot patch lands on every layout of idle slot caching upstream has had since it was written: the launch
// calling cache_idle_slots since ggml-org/llama.cpp#30997, the launch saving them itself between #32154 and that, and
// get_available_slot loading the prompt cache before #32154
func TestLlamaCppResidentIdleSlotsPatchApplies(t *testing.T) {
	patch := recipePatch(t, recipes.LlamaCpp{}, "server-resident-idle-slots")
	const rel = "tools/server/server-context.cpp"
	// What every form leaves: the slot used longest ago gives up its cells, saved first, and nothing is purged unsaved
	shared := map[string]int{
		"bool try_clear_idle_slots(const server_slot * keep = nullptr) {": 1,
		"lru->prompt_save(*prompt_cache)":                                 1,
		"lru->prompt_clear();":                                            1,
		"purging slot":                                                    0,
	}
	for _, layout := range []struct {
		excerpt string
		form    int
		counts  map[string]int
	}{
		{"llamacpp_idle_slots_since_30997.cpp", 0, map[string]int{
			// The launch saves idle slots only where clearing them frees nothing, and room is made before the cached state returns
			"if (!params_base.kv_unified) {\n                        cache_idle_slots();": 1,
			"try_clear_idle_slots(&slot)": 1,
		}},
		{"llamacpp_idle_slots_before_30997.cpp", 1, map[string]int{
			"params_base.cache_idle_slots && !params_base.kv_unified": 1,
			"try_clear_idle_slots(&slot)":                             1,
		}},
		{"llamacpp_idle_slots.cpp", 2, map[string]int{
			"params_base.cache_idle_slots && !params_base.kv_unified": 1,
			"try_clear_idle_slots(ret)":                               2,
			"slot.prompt_clear();":                                    0,
		}},
	} {
		got := applyTo(t, patch, layout.excerpt, rel, layout.form)
		wantCounts(t, layout.excerpt, got, shared)
		wantCounts(t, layout.excerpt, got, layout.counts)
		// The state is saved before the slot's cells are cleared
		if save, clear := strings.Index(got, "lru->prompt_save(*prompt_cache)"), strings.Index(got, "lru->prompt_clear();"); save > clear {
			t.Fatalf("%s: the slot is cleared at %d before its state is saved at %d", layout.excerpt, clear, save)
		}
		// Room is made before the prompt cache is asked for the prompt's state
		if layout.form < 2 {
			if room, load := strings.Index(got, "try_clear_idle_slots(&slot)"), strings.Index(got, "slot.prompt_load(*prompt_cache"); !(room >= 0 && room < load) {
				t.Fatalf("%s: room is made at %d, after the cached state loads at %d", layout.excerpt, room, load)
			}
		}
	}
}
