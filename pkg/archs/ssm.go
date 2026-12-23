package archs

import (
	"math"

	"github.com/lotekrelay/nebu/pkg/formats"
)

// RecurrentOptions configures recurrent state sizing for SSM and GDP layers.
// The zero value selects square-padded GDP3 state, one snapshot per sequence,
// float32 elements, and layer counts inferred from [formats.Params].
type RecurrentOptions struct {
	// CompactGDP selects rectangular GDP state (for example,
	// LLAMA_NEMOCHONK_GDP3=compact), avoiding square padding of each head's
	// value dimension up to SSMStateSize.
	CompactGDP bool
	// RollbackDepth sets the number of rollback snapshots kept per sequence for
	// speculative decoding (for example, MTP-2). Values <= 0 default to 1.
	RollbackDepth int
	// ElementBytes sets bytes per recurrent state element. Values <= 0 default
	// to 4 (float32).
	ElementBytes float64
	// RecurrentLayers overrides the inferred recurrent layer count when > 0.
	// Otherwise, layers are inferred from zero entries in HeadsKVLayers,
	// AttentionInterval, or Layers.
	RecurrentLayers int
}

// HasRecurrentState reports whether p specifies valid SSM or GDP recurrent
// state dimensions.
func HasRecurrentState(p formats.Params) bool {
	return finitePos(p.SSMStateSize) && finitePos(p.SSMInnerSize)
}

// RecurrentStateBytes returns total recurrent state bytes across recurrent
// layers, parallel sequences, and rollback snapshots. It returns 0 when
// [HasRecurrentState] is false or no layers hold recurrent state.
//
// Per-layer element count uses SSMStateSize * SSMInnerSize (rectangular state,
// matching group_count * S_k * v_head_dim) for standard SSM/Delta layers and
// compact GDP layers. When SSMHouseholderCount > 0 and CompactGDP is false,
// GDP3 pads each head's value dimension up to S_k = SSMStateSize when
// v_head_dim < S_k (group_count * S_k * S_k), or doubles
// SSMStateSize * SSMInnerSize when SSMGroupCount is unset (modeling 64->128
// square padding).
func RecurrentStateBytes(p formats.Params, run Run, opts RecurrentOptions) uint64 {
	if !HasRecurrentState(p) {
		return 0
	}
	count := recurrentLayerCount(p, opts)
	if count == 0 {
		return 0
	}
	seqs := run.Sequences
	if !finitePos(seqs) || seqs < 1 {
		seqs = 1
	}
	elems := recurrentLayerElements(p, opts)
	total := elems * elementBytes(opts) * rollbackDepth(opts) * seqs * float64(count)
	return floatToUint64(total)
}

// RecurrentStatePerLayer returns per-layer recurrent state bytes for a single
// sequence, or nil when [HasRecurrentState] is false or no layers exist.
// Non-recurrent attention layers hold 0.
func RecurrentStatePerLayer(p formats.Params, opts RecurrentOptions) []uint64 {
	if !HasRecurrentState(p) {
		return nil
	}
	mask := recurrentLayerMask(p, opts)
	if len(mask) == 0 {
		return nil
	}
	perLayer := floatToUint64(recurrentLayerElements(p, opts) * elementBytes(opts) * rollbackDepth(opts))
	out := make([]uint64, len(mask))
	for il, recurrent := range mask {
		if recurrent {
			out[il] = perLayer
		}
	}
	return out
}

func recurrentLayerElements(p formats.Params, opts RecurrentOptions) float64 {
	sK := p.SSMStateSize
	inner := p.SSMInnerSize
	rect := sK * inner
	if !finitePos(p.SSMHouseholderCount) || opts.CompactGDP {
		return rect
	}
	if finitePos(p.SSMGroupCount) {
		vHeadDim := inner / p.SSMGroupCount
		if vHeadDim < sK {
			return p.SSMGroupCount * sK * sK
		}
		return rect
	}
	return rect * 2
}

func recurrentLayerCount(p formats.Params, opts RecurrentOptions) int {
	if opts.RecurrentLayers > 0 {
		return opts.RecurrentLayers
	}
	count := 0
	for _, recurrent := range recurrentLayerMask(p, opts) {
		if recurrent {
			count++
		}
	}
	return count
}

func recurrentLayerMask(p formats.Params, opts RecurrentOptions) []bool {
	if opts.RecurrentLayers > 0 {
		total := int(p.Layers)
		if total < opts.RecurrentLayers {
			total = opts.RecurrentLayers
		}
		mask := make([]bool, total)
		if len(p.HeadsKVLayers) > 0 {
			zeros := 0
			for il := range mask {
				if kvHeads(p, il) <= 0 {
					mask[il] = true
					zeros++
				}
			}
			if zeros == opts.RecurrentLayers {
				return mask
			}
			clear(mask)
		}
		for il := 0; il < opts.RecurrentLayers; il++ {
			mask[il] = true
		}
		return mask
	}
	if len(p.HeadsKVLayers) > 0 {
		total := int(p.Layers)
		if total <= 0 {
			total = len(p.HeadsKVLayers)
		}
		mask := make([]bool, total)
		for il := range mask {
			mask[il] = kvHeads(p, il) <= 0
		}
		return mask
	}
	total := int(p.Layers)
	if total <= 0 {
		return nil
	}
	mask := make([]bool, total)
	interval := int(p.AttentionInterval)
	if interval <= 0 {
		for il := range mask {
			mask[il] = true
		}
		return mask
	}
	for il := range mask {
		mask[il] = (il+1)%interval != 0
	}
	return mask
}

func rollbackDepth(opts RecurrentOptions) float64 {
	if opts.RollbackDepth <= 0 {
		return 1
	}
	return float64(opts.RollbackDepth)
}

func elementBytes(opts RecurrentOptions) float64 {
	if !finitePos(opts.ElementBytes) {
		return defaultStateElementBytes
	}
	return opts.ElementBytes
}

const defaultStateElementBytes = 4

func floatToUint64(v float64) uint64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if math.IsInf(v, 1) || v >= 0x1p64 {
		return math.MaxUint64
	}
	return uint64(math.Round(v))
}

func finitePos(v float64) bool {
	return v > 0 && !math.IsInf(v, 0)
}
