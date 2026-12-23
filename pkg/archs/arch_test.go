package archs

import (
	"math"
	"slices"
	"testing"

	"github.com/lotekrelay/nebu/pkg/formats"
)

func params(layers, interval float64) formats.Params {
	return formats.Params{Layers: layers, HeadsKV: 8, HeadDim: 128, HeadDimV: 128, AttentionInterval: interval}
}

// A hybrid model keeps a full cache on the last layer of each attention interval and none on the
// recurrent layers between; a dense one keeps it on every layer
func TestDefaultCacheLayers(t *testing.T) {
	full := 8.0 * 256
	got, err := Default{}.CacheLayers(params(8, 4), Run{})
	if err != nil || !slices.Equal(got, []float64{0, 0, 0, full, 0, 0, 0, full}) {
		t.Fatalf("interval 4: %v %v", got, err)
	}
	got, err = Default{}.CacheLayers(params(3, 0), Run{})
	if err != nil || !slices.Equal(got, []float64{full, full, full}) {
		t.Fatalf("dense: %v %v", got, err)
	}
	if per, err := CachePerToken(Default{}, params(10, 4), Run{}); err != nil || per != 2*full {
		t.Fatalf("ten layers at interval 4 hold two full caches: %v %v", per, err)
	}
	dense := Default{}
	if _, err := dense.CacheLayers(formats.Params{Layers: 4}, Run{}); err == nil {
		t.Fatal("heads and head width are needed")
	}
}

// A header counting KV heads per layer gives each layer its own cache, none where a layer has no attention
func TestPerLayerKVHeads(t *testing.T) {
	p := params(5, 4)
	p.HeadsKV, p.HeadsKVLayers = 2, []float64{0, 0, 2, 0, 2}
	got, err := Default{}.CacheLayers(p, Run{})
	if err != nil || !slices.Equal(got, []float64{0, 0, 512, 0, 512}) {
		t.Fatalf("per layer heads outrank the interval: %v %v", got, err)
	}
	p.SlidingWindow = 1024
	got, err = family(t, "lfm2").CacheLayers(p, Run{Context: 4096})
	if err != nil || !slices.Equal(got, []float64{0, 0, 128, 0, 128}) {
		t.Fatalf("a window layer keeps its own heads' share: %v %v", got, err)
	}
}

func family(t *testing.T, id string) Arch {
	t.Helper()
	r, err := New(All())
	if err != nil {
		t.Fatal(err)
	}
	a := r.Get(id)
	if a == nil {
		t.Fatalf("no family %s", id)
	}
	return a
}

// Sliding window families keep the full context on the last layer of each pattern and the window
// plus a batch on the others
func TestSlidingWindowCacheLayers(t *testing.T) {
	p := formats.Params{Layers: 12, HeadsKV: 16, HeadDim: 128, HeadDimV: 128, SlidingWindow: 1024}
	run := Run{Context: 32768, UBatch: 512}
	full := 16.0 * 256
	window := full * (1024 + 512) / 32768
	gemma3 := family(t, "gemma3")
	got, err := gemma3.CacheLayers(p, run)
	if err != nil {
		t.Fatal(err)
	}
	for il, c := range got {
		want := window
		if (il+1)%6 == 0 {
			want = full
		}
		if math.Abs(c-want) > 1e-9 {
			t.Fatalf("layer %d holds %v, want %v", il, c, want)
		}
	}
	// The header's own period wins over the family's, and its layer by layer marks over both
	p.SlidingPattern = 3
	got, _ = gemma3.CacheLayers(p, run)
	if got[2] != full || got[1] != window || got[5] != full {
		t.Fatalf("pattern 3: %v", got)
	}
	p.SlidingLayers = []bool{false, true, true, true, true, true, true, true, true, true, true, false}
	got, _ = gemma3.CacheLayers(p, run)
	if got[0] != full || got[2] != window || got[5] != window || got[11] != full {
		t.Fatalf("marked layers: %v", got)
	}
	// Without a context every layer counts as full
	got, _ = gemma3.CacheLayers(formats.Params{Layers: 2, HeadsKV: 16, HeadDim: 128, HeadDimV: 128, SlidingWindow: 2048}, Run{})
	if !slices.Equal(got, []float64{full, full}) {
		t.Fatalf("no context: %v", got)
	}
}

// Each family lays its windows out as llama.cpp's loader does for its architecture
func TestSlidingFamilies(t *testing.T) {
	run := Run{Context: 65536, UBatch: 512}
	base := formats.Params{Layers: 8, HeadsKV: 8, HeadDim: 128, HeadDimV: 128}
	full := 8.0 * 256
	share := func(window float64) float64 { return full * math.Ceil((window+512)/256) * 256 / 65536 }
	windowed := func(p formats.Params, window float64) formats.Params { p.SlidingWindow = window; return p }
	layers := func(p formats.Params, n float64) formats.Params { p.Layers = n; return p }
	for _, c := range []struct {
		arch string
		p    formats.Params
		// The window share a window layer keeps, and the layers that keep the full context
		window float64
		dense  []int
	}{
		{"gemma2", base, share(4096), []int{1, 3, 5, 7}},
		{"gemma2", windowed(base, 2048), share(2048), []int{1, 3, 5, 7}},
		{"gemma3", windowed(base, 1024), share(1024), []int{5}},
		{"gemma3", base, 0, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{"gpt-oss", windowed(base, 128), share(128), []int{1, 3, 5, 7}},
		{"llama4", base, share(8192), []int{3, 7}},
		{"llama4", windowed(base, 4096), share(8192), []int{3, 7}},
		{"llama4", formats.Params{Layers: 8, HeadsKV: 8, HeadDim: 128, HeadDimV: 128, NoSliding: true}, 0, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{"cohere2", windowed(base, 4096), share(4096), []int{3, 7}},
		{"cohere2moe", windowed(base, 4096), share(4096), []int{0, 4}},
		{"exaone4", base, 0, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{"exaone-moe", windowed(base, 128), share(128), []int{3, 7}},
		{"olmo2", base, 0, []int{0, 1, 2, 3, 4, 5, 6, 7}},
		{"olmo2", windowed(base, 4096), share(4096), []int{3, 7}},
		{"laguna", windowed(base, 512), share(512), []int{0, 4}},
		{"plamo3", windowed(base, 2048), share(2048), []int{7}},
		{"smallthinker", windowed(base, 1024), share(4096), []int{0, 4}},
		// Phi 3 carries a window llama.cpp does not run, so every layer keeps the full context
		{"phi3", windowed(base, 2047), 0, []int{0, 1, 2, 3, 4, 5, 6, 7}},
	} {
		r, _ := New(All())
		got, err := r.Pick(c.arch, c.p).CacheLayers(c.p, run)
		if err != nil {
			t.Fatalf("%s: %v", c.arch, err)
		}
		for il, have := range got {
			want := c.window
			if slices.Contains(c.dense, il) {
				want = full
			}
			if math.Abs(have-want) > 1e-9 {
				t.Fatalf("%s with window %v: layer %d holds %v, want %v", c.arch, c.p.SlidingWindow, il, have, want)
			}
		}
	}
	if phi3 := family(t, "phi3"); phi3.ID() != "phi3" {
		t.Fatal("phi3 has a family of its own, so its unused window is known and not a gap")
	}
	// EXAONE 4 runs windows at 64 layers alone
	got, _ := family(t, "exaone4").CacheLayers(layers(base, 64), run)
	if got[0] != share(4096) || got[3] != full {
		t.Fatalf("exaone4 at 64 layers: %v", got[:4])
	}
	// Gemma 3n keeps a cache on its first twenty layers, the later ones reading theirs
	got, _ = family(t, "gemma3n").CacheLayers(windowed(layers(base, 30), 512), run)
	if got[4] != full || got[19] != full || got[18] != share(512) || got[20] != 0 || got[29] != 0 {
		t.Fatalf("gemma3n: %v", got)
	}
}

// A window layer keeps each sequence's window and one compute pass, in steps of 256 cells and
// never more than the sequence's cells, as llama.cpp allocates it
func TestWindowTokens(t *testing.T) {
	for _, c := range []struct {
		name string
		run  Run
		want float64
	}{
		{"one sequence", Run{Context: 32768, UBatch: 512}, 1536},
		{"rounded up to the cell step", Run{Context: 32768, UBatch: 100}, 1280},
		{"a unified pool holds every sequence's window in one run", Run{Context: 1048576, UBatch: 512, Sequences: 4, Unified: true}, 4608},
		{"a split pool holds a window and a pass for each sequence", Run{Context: 32768, UBatch: 512, Sequences: 4}, 4 * 1536},
		{"never past the pool", Run{Context: 1024, UBatch: 512}, 1024},
		{"never past a sequence's share", Run{Context: 4096, UBatch: 512, Sequences: 4}, 4096},
		{"full windows", Run{Context: 32768, UBatch: 512, FullWindows: true}, 32768},
		{"no context yet", Run{}, 0},
	} {
		if got := windowTokens(c.run, 1024); got != c.want {
			t.Fatalf("%s: %v tokens, want %v", c.name, got, c.want)
		}
	}
}

// The cache llama.cpp itself projects for Gemma 3 4B, read from llama-fit-params --fit-print, which
// loads the header and sizes every buffer without allocating: 34 layers of 4 KV heads at 256 wide,
// a 1024 token window on all but every sixth
func TestGemma3AgainstLlamaCpp(t *testing.T) {
	p := formats.Params{Layers: 34, HeadsKV: 4, HeadDim: 256, HeadDimV: 256, SlidingWindow: 1024}
	gemma3 := family(t, "gemma3")
	for _, c := range []struct {
		name string
		run  Run
		mib  uint64
	}{
		{"-c 32768 -np 1", Run{Context: 32768, UBatch: 512, Sequences: 1}, 814},
		{"-c 32768 -np 1 --swa-full", Run{Context: 32768, UBatch: 512, Sequences: 1, FullWindows: true}, 4352},
		{"-c 32768 -np 1 -ub 100", Run{Context: 32768, UBatch: 100, Sequences: 1}, 785},
		{"-c 32768 -np 4", Run{Context: 32768, UBatch: 512, Sequences: 4}, 1336},
		{"-c 32768 -np 2", Run{Context: 32768, UBatch: 512, Sequences: 2}, 988},
		{"-c 4096 -np 4", Run{Context: 4096, UBatch: 512, Sequences: 4}, 544},
		{"-c 131072 -np 1", Run{Context: 131072, UBatch: 512, Sequences: 1}, 2734},
		{"-c 1024 -np 1", Run{Context: 1024, UBatch: 512, Sequences: 1}, 136},
	} {
		per, err := CachePerToken(gemma3, p, c.run)
		if err != nil {
			t.Fatal(err)
		}
		// Keys and values at llama.cpp's f16, two bytes an element
		if got := uint64(per*c.run.Context*2) >> 20; got != c.mib {
			t.Fatalf("%s: %d MiB, llama.cpp projects %d", c.name, got, c.mib)
		}
	}
}

// Inkling 2 Mini as its header describes it: 24 layers of 8 KV heads at 128 wide, every sixth one
// full attention and the rest a 1024 token window, layers 6 to 17 run three times with a cache
// for each pass. llama.cpp allocates 8 full caches and 40 window caches of 4608 cells for it at
// 1048576 tokens over 4 unified sequences, which is 35114713088 bytes of f16 keys and values
func TestHeaderMarkedWindowsAndLoop(t *testing.T) {
	p := formats.Params{
		Layers: 24, HeadsKV: 8, HeadDim: 128, HeadDimV: 128, HeadDimSWA: 128, HeadDimVSWA: 128,
		SlidingWindow: 1024, LoopStart: 6, LoopEnd: 18, LoopCount: 3,
	}
	for il := 0; il < 24; il++ {
		p.SlidingLayers = append(p.SlidingLayers, il%6 != 5)
	}
	r, _ := New(All())
	picked := r.Pick("inkling2_loop", p)
	if picked.ID() != "default" {
		t.Fatalf("picked %s", picked.ID())
	}
	const ctx = 1048576
	run := Run{Context: ctx, UBatch: 512, Sequences: 4, Unified: true}
	per, err := CachePerToken(picked, p, run)
	if err != nil {
		t.Fatal(err)
	}
	if got := uint64(per * ctx * 2); got != 8*ctx*4096+40*4608*4096 {
		t.Fatalf("cache of %d bytes, want %d", got, 8*ctx*4096+40*4608*4096)
	}
	layers, _ := picked.CacheLayers(p, run)
	window := 2048.0 * 4608 / ctx
	if layers[0] != window || layers[5] != 2048 || layers[6] != 3*window || layers[11] != 3*2048 || layers[17] != 3*2048 || layers[18] != window || layers[23] != 2048 {
		t.Fatalf("per layer: %v", layers)
	}
	// A header giving a sliding window period works in Default without a hardcoded family
	patterned := formats.Params{Layers: 8, HeadsKV: 8, HeadDim: 128, HeadDimV: 128, SlidingWindow: 1024, SlidingPattern: 4}
	patLayers, err := Default{}.CacheLayers(patterned, run)
	if err != nil {
		t.Fatal(err)
	}
	if patLayers[0] != window || patLayers[3] != 2048 || patLayers[4] != window || patLayers[7] != 2048 {
		t.Fatalf("patterned default layers: %v", patLayers)
	}
	patterned.NoSliding = true
	noSwa, err := Default{}.CacheLayers(patterned, run)
	if err != nil || noSwa[0] != 2048 || noSwa[3] != 2048 {
		t.Fatalf("no_swa disables sliding windows: %v %v", noSwa, err)
	}
	// A header that marks no layer and loops none keeps the full context on every layer
	plain := formats.Params{Layers: 24, HeadsKV: 8, HeadDim: 128, HeadDimV: 128, SlidingWindow: 1024}
	if per, _ := CachePerToken(Default{}, plain, run); per != 24*2048 {
		t.Fatalf("unmarked: %v", per)
	}
}

// Latent attention stores the same compressed cache on every layer
func TestMLACacheLayers(t *testing.T) {
	got, err := MLA{}.CacheLayers(formats.Params{Layers: 3, KVLoraRank: 512, RopeDim: 64}, Run{})
	if err != nil || !slices.Equal(got, []float64{576, 576, 576}) {
		t.Fatalf("%v %v", got, err)
	}
}
