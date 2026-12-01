package formats

import (
	"math"
	"strconv"
	"strings"
)

// Architecture parameters from headers. Zero means unknown. Derive infers missing KV head count,
// head width, and layer count when possible.
type Params struct {
	Layers            float64
	Embedding         float64
	Heads             float64
	HeadsKV           float64
	HeadDim           float64
	HeadDimV          float64
	ContextTrain      float64
	AttentionInterval float64
	Vocab             float64
	Experts           float64
	ExpertsUsed       float64
	DraftLayers       float64
	KVLoraRank        float64
	RopeDim           float64
	SlidingWindow     float64
	SlidingPattern    float64
	// Whether the header sets its sliding window to zero, which turns the windows of its architecture off
	NoSliding bool
	// Key and value width of a head on a sliding window layer, the full attention widths when the header gives none
	HeadDimSWA  float64
	HeadDimVSWA float64
	// The layers a loop runs again, from LoopStart up to LoopEnd, LoopCount passes in all, each pass keeping a cache of its own
	LoopStart float64
	LoopEnd   float64
	LoopCount float64
	// Elements of the word embedding, for headers that count no vocabulary
	EmbeddingElements float64
	// KV heads of each layer when the header counts them per layer, zero on a layer without attention
	HeadsKVLayers []float64
	// Whether each layer keeps a sliding window, when the header marks them layer by layer
	SlidingLayers []bool
}

// Fills the parameters that follow from others, layersSeen being the layers counted among the tensors
func (p *Params) Derive(layersSeen float64) {
	if p.Layers == 0 {
		p.Layers = layersSeen
	}
	if p.HeadsKV == 0 {
		p.HeadsKV = p.Heads
	}
	if p.HeadDim == 0 && p.Heads > 0 {
		p.HeadDim = p.Embedding / p.Heads
	}
	if p.HeadDimV == 0 {
		p.HeadDimV = p.HeadDim
	}
	if p.Vocab == 0 && p.Embedding > 0 && p.EmbeddingElements > 0 {
		p.Vocab = p.EmbeddingElements / p.Embedding
	}
}

// The parameters by the names the API and its clients read them under, zeros left out
func (p Params) Map() map[string]float64 {
	out := map[string]float64{}
	put := func(name string, v float64) {
		if v != 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			out[name] = v
		}
	}
	put("n_layer", p.Layers)
	put("n_embd", p.Embedding)
	put("n_head", p.Heads)
	put("n_head_kv", p.HeadsKV)
	put("head_dim", p.HeadDim)
	put("head_dim_v", p.HeadDimV)
	put("n_ctx_train", p.ContextTrain)
	put("attn_interval", p.AttentionInterval)
	put("n_vocab", p.Vocab)
	put("n_expert", p.Experts)
	put("n_expert_used", p.ExpertsUsed)
	put("n_layer_draft", p.DraftLayers)
	put("kv_lora_rank", p.KVLoraRank)
	put("rope_dim", p.RopeDim)
	put("n_swa", p.SlidingWindow)
	put("swa_pattern", p.SlidingPattern)
	if p.NoSliding {
		put("no_swa", 1)
	}
	put("head_dim_swa", p.HeadDimSWA)
	put("head_dim_v_swa", p.HeadDimVSWA)
	put("loop_start", p.LoopStart)
	put("loop_end", p.LoopEnd)
	put("loop_count", p.LoopCount)
	put("n_head_kv_layers", float64(len(p.HeadsKVLayers)))
	for il, n := range p.HeadsKVLayers {
		put(headsKVKey+strconv.Itoa(il), n)
	}
	put("n_swa_layers", float64(len(p.SlidingLayers)))
	for il, swa := range p.SlidingLayers {
		if swa {
			put(slidingKey+strconv.Itoa(il), 1)
		}
	}
	return out
}

// Prefix of the per layer KV head counts in the map, one key per layer that has attention
const headsKVKey = "n_head_kv."

// Prefix of the per layer sliding window marks in the map, one key per layer that keeps a window
const slidingKey = "swa."

// Reads the parameters back from the map a descriptor carries
func ParamsOf(m map[string]float64) Params {
	return Params{
		Layers:            m["n_layer"],
		Embedding:         m["n_embd"],
		Heads:             m["n_head"],
		HeadsKV:           m["n_head_kv"],
		HeadDim:           m["head_dim"],
		HeadDimV:          m["head_dim_v"],
		ContextTrain:      m["n_ctx_train"],
		AttentionInterval: m["attn_interval"],
		Vocab:             m["n_vocab"],
		Experts:           m["n_expert"],
		ExpertsUsed:       m["n_expert_used"],
		DraftLayers:       m["n_layer_draft"],
		KVLoraRank:        m["kv_lora_rank"],
		RopeDim:           m["rope_dim"],
		SlidingWindow:     m["n_swa"],
		SlidingPattern:    m["swa_pattern"],
		NoSliding:         m["no_swa"] != 0,
		HeadDimSWA:        m["head_dim_swa"],
		HeadDimVSWA:       m["head_dim_v_swa"],
		LoopStart:         m["loop_start"],
		LoopEnd:           m["loop_end"],
		LoopCount:         m["loop_count"],
		HeadsKVLayers:     headsKVLayers(m),
		SlidingLayers:     slidingLayers(m),
	}
}

// Rebuilds the per layer sliding window marks, layers absent from the map keeping the full context
func slidingLayers(m map[string]float64) []bool {
	n := int(m["n_swa_layers"])
	if n <= 0 {
		return nil
	}
	out := make([]bool, n)
	for k, v := range m {
		if rest, ok := strings.CutPrefix(k, slidingKey); ok {
			if il, err := strconv.Atoi(rest); err == nil && il >= 0 && il < n {
				out[il] = v != 0
			}
		}
	}
	return out
}

// Rebuilds the per layer KV head counts, layers absent from the map holding none
func headsKVLayers(m map[string]float64) []float64 {
	n := int(m["n_head_kv_layers"])
	if n <= 0 {
		return nil
	}
	out := make([]float64, n)
	for k, v := range m {
		if rest, ok := strings.CutPrefix(k, headsKVKey); ok {
			if il, err := strconv.Atoi(rest); err == nil && il >= 0 && il < n {
				out[il] = v
			}
		}
	}
	return out
}

// Per layer counts from a header list, nil when the header gives one count for every layer
func PerLayer(list string) []float64 {
	if !strings.Contains(list, ",") {
		return nil
	}
	parts := strings.Split(list, ",")
	out := make([]float64, len(parts))
	for i, part := range parts {
		n, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil {
			return nil
		}
		out[i] = n
	}
	for _, n := range out[1:] {
		if n != out[0] {
			return out
		}
	}
	return nil
}

// Per layer marks from a header list of booleans or of zeros and ones, nil when the header gives one value or none
func Marks(list string) []bool {
	if !strings.Contains(list, ",") {
		return nil
	}
	parts := strings.Split(list, ",")
	out := make([]bool, len(parts))
	for i, part := range parts {
		switch strings.TrimSpace(part) {
		case "true", "1":
			out[i] = true
		case "false", "0":
		default:
			return nil
		}
	}
	return out
}
