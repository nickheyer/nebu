// Package archs calculates cache requirements by attention family.
package archs

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/lotekrelay/nebu/pkg/formats"
)

// Run dimensions used for cache sizing.
type Run struct {
	// Tokens of context the whole pool holds, zero while unknown
	Context float64
	// Tokens per compute pass, which a sliding window keeps beside its window
	UBatch float64
	// Sequences the pool serves at once, one when unset
	Sequences float64
	// Whether the sequences draw from one pool instead of each holding an equal share of it
	Unified bool
	// Whether window layers keep the whole context too
	FullWindows bool
}

// Attention family and cache formula.
type Arch interface {
	ID() string
	Description() string
	// Families claim architectures in priority order, highest first, the default last
	Priority() int
	// Whether the family covers an architecture as a header names it
	Matches(architecture string) bool
	// Cache elements per token of context on each layer, in layer order, an error naming what
	// the header lacked. A layer without a per token cache, one holding a recurrent state, is zero
	CacheLayers(p formats.Params, run Run) ([]float64, error)
}

// Cache elements per token of context over every layer of a family's model
func CachePerToken(a Arch, p formats.Params, run Run) (float64, error) {
	layers, err := a.CacheLayers(p, run)
	if err != nil {
		return 0, err
	}
	var total float64
	for _, l := range layers {
		total += l
	}
	return total, nil
}

// Every family, in priority order
type Registry struct {
	list []Arch
	byID map[string]Arch
}

func New(archs []Arch) (*Registry, error) {
	r := &Registry{byID: map[string]Arch{}}
	for _, a := range archs {
		if a.ID() == "" {
			return nil, fmt.Errorf("arch without id")
		}
		if _, dup := r.byID[a.ID()]; dup {
			return nil, fmt.Errorf("arch %s: duplicate id", a.ID())
		}
		r.byID[a.ID()] = a
		r.list = append(r.list, a)
	}
	sort.SliceStable(r.list, func(i, j int) bool {
		if r.list[i].Priority() != r.list[j].Priority() {
			return r.list[i].Priority() > r.list[j].Priority()
		}
		return r.list[i].ID() < r.list[j].ID()
	})
	return r, nil
}

func (r *Registry) List() []Arch { return r.list }

// Returns a family by id, nil when unknown
func (r *Registry) Get(id string) Arch { return r.byID[id] }

// Selects the first matching family with sufficient parameters, falling back to the last match if
// none can be sized.
func (r *Registry) Pick(architecture string, p formats.Params) Arch {
	var last Arch
	for _, a := range r.list {
		if !a.Matches(architecture) {
			continue
		}
		last = a
		if _, err := a.CacheLayers(p, Run{}); err == nil {
			return a
		}
	}
	return last
}

// Every family nebu knows
func All() []Arch {
	out := []Arch{Default{}, MLA{}}
	for _, f := range slidingFamilies {
		out = append(out, f)
	}
	return out
}

// Whether an architecture name is the id, case insensitively
func is(architecture, id string) bool { return strings.EqualFold(architecture, id) }

// Says which parameters a family needed that the header did not give
type Needs struct {
	Names []string
}

func (e *Needs) Error() string { return "needs " + strings.Join(e.Names, ", ") }

// The parameters among the value and name pairs that the header left at zero, nil when none did
func missing(pairs ...any) error {
	var names []string
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i].(float64) <= 0 {
			names = append(names, pairs[i+1].(string))
		}
	}
	if len(names) == 0 {
		return nil
	}
	return &Needs{Names: names}
}

// KV heads on one layer, from the per layer counts when the header gives them
func kvHeads(p formats.Params, il int) float64 {
	if len(p.HeadsKVLayers) == 0 {
		return p.HeadsKV
	}
	if il < len(p.HeadsKVLayers) {
		return p.HeadsKVLayers[il]
	}
	return 0
}

// Caches one layer keeps, one for each pass of a loop that runs it again
func passes(p formats.Params, il int) float64 {
	if p.LoopCount > 1 && p.LoopEnd > p.LoopStart && float64(il) >= p.LoopStart && float64(il) < p.LoopEnd {
		return p.LoopCount
	}
	return 1
}

// The cache of every layer of a model by its index, a layer a loop runs again holding one for each pass
func eachLayer(p formats.Params, cache func(il int) float64) []float64 {
	out := make([]float64, int(p.Layers))
	for il := range out {
		out[il] = cache(il) * passes(p, il)
	}
	return out
}

// The step llama.cpp rounds the cells of a cache up to
const cellStep = 256

// Tokens a window layer keeps over the whole pool, as llama.cpp sizes its window cache: each
// sequence's window plus one compute pass, rounded up to the cell step and never past the cells
// the sequence has. A split pool keeps that for every sequence, a unified one a single run of it
func windowTokens(run Run, window float64) float64 {
	if run.Context <= 0 || window <= 0 || run.FullWindows {
		return run.Context
	}
	seqs := math.Max(run.Sequences, 1)
	streams, held := seqs, 1.0
	if run.Unified {
		streams, held = 1, seqs
	}
	cells := run.Context / streams
	return streams * math.Min(cells, math.Ceil(math.Min(cells, window*held+run.UBatch)/cellStep)*cellStep)
}

// Cache elements per token of context on each layer of a model that mixes full attention with
// sliding windows: a full layer keeps every token, a window layer the window's tokens at the
// widths the header gives window layers, both by the layer's own KV heads. A layer without
// attention keeps none, which a per layer KV head count says, else the attention interval of a hybrid
func layout(p formats.Params, run Run, window float64, slides func(il int) bool) ([]float64, error) {
	if needs := missing(p.Layers, "n_layer", p.HeadsKV, "n_head_kv", p.HeadDim, "head_dim"); needs != nil {
		return nil, needs
	}
	interval := int(p.AttentionInterval)
	if interval <= 0 {
		interval = 1
	}
	share := 1.0
	if run.Context > 0 {
		share = windowTokens(run, window) / run.Context
	}
	full := p.HeadDim + p.HeadDimV
	slid := orElse(p.HeadDimSWA, p.HeadDim) + orElse(p.HeadDimVSWA, p.HeadDimV)
	return eachLayer(p, func(il int) float64 {
		switch {
		case len(p.HeadsKVLayers) == 0 && (il+1)%interval != 0:
			return 0
		case window > 0 && slides(il):
			return kvHeads(p, il) * slid * share
		}
		return kvHeads(p, il) * full
	}), nil
}

func orElse(v, fallback float64) float64 {
	if v > 0 {
		return v
	}
	return fallback
}
