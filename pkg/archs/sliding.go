package archs

import (
	"strconv"

	"github.com/lotekrelay/nebu/pkg/formats"
)

// An architecture llama.cpp lays out as full attention layers among sliding windows when its header
// marks no layer: every Period-th layer keeps the full context, the last of each group or the
// first when DenseFirst, and a period of zero leaves every layer a window. A header that marks its
// layers or gives its own period outranks the family's, as llama.cpp's loader reads them
type Sliding struct {
	Name string
	// Architecture names a header may carry, the family's own name when empty
	Names []string
	Label string
	// Layers between two full ones, counting the full one
	Period     int
	DenseFirst bool
	// The window llama.cpp takes when the header gives none, zero when the header must give it
	Window float64
	// Whether llama.cpp takes Window whatever the header says
	FixedWindow bool
	// Whether the layers keep windows only when the header gives a window, a header without one
	// leaving every layer full
	NeedsWindow bool
	// The layer count the layout holds for, any when zero
	OnlyLayers float64
	// Layers from the start that keep a cache of their own, the later ones reading an earlier layer's, all when zero
	CacheLayersFromStart int
	// Whether llama.cpp runs no window at all, every layer keeping the full context whatever the header gives
	Full bool
}

// The sliding window architectures of llama.cpp that take their layout from a default, as its
// loaders set them: load_swa_pattern's period and order, the window each falls back to, and the
// headers each leaves without windows
var slidingFamilies = []Sliding{
	{Name: "gemma2", Label: "Gemma 2", Period: 2, Window: 4096},
	{Name: "gemma3", Label: "Gemma 3", Period: 6, NeedsWindow: true},
	{Name: "gemma3n", Label: "Gemma 3n", Period: 5, CacheLayersFromStart: 20},
	{Name: "gptoss", Names: []string{"gpt-oss", "gptoss", "gpt_oss"}, Label: "GPT-OSS", Period: 2},
	{Name: "llama4", Label: "Llama 4", Period: 4, Window: 8192, FixedWindow: true},
	{Name: "cohere2", Label: "Command R7B", Period: 4},
	{Name: "cohere2moe", Label: "Command A", Period: 4, DenseFirst: true},
	{Name: "afmoe", Label: "Arcee AFM", Period: 4, NeedsWindow: true},
	{Name: "exaone4", Label: "EXAONE 4 32B", Period: 4, Window: 4096, OnlyLayers: 64},
	{Name: "exaone-moe", Label: "EXAONE MoE", Period: 4, Window: 128},
	{Name: "limite", Label: "Limite", Period: 4},
	{Name: "mellum", Label: "Mellum", Period: 4, NeedsWindow: true},
	{Name: "laguna", Label: "Laguna", Period: 4, DenseFirst: true, NeedsWindow: true},
	{Name: "olmo2", Label: "OLMo 2", Period: 4, NeedsWindow: true},
	{Name: "muse-glimmer", Label: "Muse Glimmer", Period: 4},
	{Name: "plamo3", Label: "PLaMo 3", Period: 8, NeedsWindow: true},
	{Name: "smallthinker", Label: "SmallThinker", Period: 4, DenseFirst: true, Window: 4096, FixedWindow: true, NeedsWindow: true},
	{Name: "lfm2", Label: "LFM2", Period: 0, NeedsWindow: true},
	{Name: "phi3", Label: "Phi 3", Full: true},
}

func (f Sliding) ID() string { return f.Name }

func (f Sliding) Description() string {
	var layout string
	switch {
	case f.Full:
		layout = "every layer keeps the full cache, the window its header gives is not run"
	case f.Period == 0:
		layout = "every attention layer keeps a sliding window"
	case f.DenseFirst:
		layout = "the first layer of every " + ordinal(f.Period) + " keeps the full cache, the rest a sliding window"
	default:
		layout = "every " + ordinal(f.Period) + " layer keeps the full cache, the rest a sliding window"
	}
	return f.Label + ", " + layout
}

func (Sliding) Priority() int { return 5 }

func (f Sliding) Matches(architecture string) bool {
	if len(f.Names) == 0 {
		return is(architecture, f.Name)
	}
	for _, n := range f.Names {
		if is(architecture, n) {
			return true
		}
	}
	return false
}

// The window llama.cpp runs the family's window layers with, zero when it runs none
func (f Sliding) window(p formats.Params) float64 {
	switch {
	case f.Full, p.NoSliding, f.OnlyLayers > 0 && p.Layers != f.OnlyLayers, f.NeedsWindow && p.SlidingWindow <= 0:
		return 0
	case f.FixedWindow:
		return f.Window
	}
	return orElse(p.SlidingWindow, f.Window)
}

// Whether a layer keeps a window: as the header marks it, else by the header's period, else by the family's
func (f Sliding) slides(p formats.Params, il int) bool {
	if len(p.SlidingLayers) > 0 {
		return il < len(p.SlidingLayers) && p.SlidingLayers[il]
	}
	period := f.Period
	if p.SlidingPattern > 0 {
		period = int(p.SlidingPattern)
	}
	switch {
	case period == 0:
		return true
	case f.DenseFirst:
		return il%period != 0
	}
	return il%period < period-1
}

func (f Sliding) CacheLayers(p formats.Params, run Run) ([]float64, error) {
	layers, err := layout(p, run, f.window(p), func(il int) bool { return f.slides(p, il) })
	if err != nil {
		return nil, err
	}
	if f.CacheLayersFromStart > 0 {
		for il := f.CacheLayersFromStart; il < len(layers); il++ {
			layers[il] = 0
		}
	}
	return layers, nil
}

// A period in words, as a description counts layers
func ordinal(n int) string {
	words := map[int]string{2: "second", 3: "third", 4: "fourth", 5: "fifth", 6: "sixth", 8: "eighth"}
	if w, ok := words[n]; ok {
		return w
	}
	return strconv.Itoa(n) + "th"
}
