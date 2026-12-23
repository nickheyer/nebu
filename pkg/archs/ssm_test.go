package archs_test

import (
	"math"
	"slices"
	"testing"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/gguf"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const mib = 1 << 20

func sumUint64(values []uint64) uint64 {
	var total uint64
	for _, v := range values {
		total += v
	}
	return total
}

func TestNonSSMReturnsZero(t *testing.T) {
	cases := []struct {
		name string
		p    formats.Params
	}{
		{"empty", formats.Params{Layers: 32, HeadsKV: 8, HeadDim: 128}},
		{"missing inner size", formats.Params{Layers: 24, SSMStateSize: 128, SSMGroupCount: 32}},
		{"missing state size", formats.Params{Layers: 24, SSMInnerSize: 2048, SSMGroupCount: 32}},
		{"negative state size", formats.Params{Layers: 24, SSMStateSize: -128, SSMInnerSize: 2048}},
		{"nan inner size", formats.Params{Layers: 24, SSMStateSize: 128, SSMInnerSize: math.NaN()}},
		{"inf state size", formats.Params{Layers: 24, SSMStateSize: math.Inf(1), SSMInnerSize: 2048}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if archs.HasRecurrentState(tc.p) {
				t.Fatalf("HasRecurrentState(%+v) = true, want false", tc.p)
			}
			if got := archs.RecurrentStateBytes(tc.p, archs.Run{Sequences: 4}, archs.RecurrentOptions{RollbackDepth: 2}); got != 0 {
				t.Fatalf("RecurrentStateBytes = %d, want 0", got)
			}
			if got := archs.RecurrentStatePerLayer(tc.p, archs.RecurrentOptions{}); got != nil {
				t.Fatalf("RecurrentStatePerLayer = %v, want nil", got)
			}
		})
	}
}

func TestSSMParamsRoundTripAndGGUF(t *testing.T) {
	raw := &v1.RawModel{
		FormatId: "gguf",
		Metadata: map[string]string{
			"general.architecture":                 "nemotron_h_moe",
			"nemotron_h_moe.block_count":           "52",
			"nemotron_h_moe.ssm.state_size":        "128",
			"nemotron_h_moe.ssm.inner_size":        "2048",
			"nemotron_h_moe.ssm.group_count":       "32",
			"nemotron_h_moe.ssm.householder_count": "3",
		},
	}
	got := gguf.Format{}.Params(raw)
	if got.SSMStateSize != 128 || got.SSMInnerSize != 2048 || got.SSMGroupCount != 32 || got.SSMHouseholderCount != 3 {
		t.Fatalf("gguf params = %+v", got)
	}
	m := got.Map()
	if m["ssm_state_size"] != 128 || m["ssm_inner_size"] != 2048 || m["ssm_group_count"] != 32 || m["ssm_householder_count"] != 3 {
		t.Fatalf("map missing SSM keys: %v", m)
	}
	back := formats.ParamsOf(m)
	if back.SSMStateSize != 128 || back.SSMInnerSize != 2048 || back.SSMGroupCount != 32 || back.SSMHouseholderCount != 3 {
		t.Fatalf("ParamsOf round-trip = %+v", back)
	}

	emptyMap := formats.Params{}.Map()
	for _, k := range []string{"ssm_state_size", "ssm_inner_size", "ssm_group_count", "ssm_householder_count"} {
		if _, ok := emptyMap[k]; ok {
			t.Fatalf("zero field %q unexpectedly present in map", k)
		}
	}
}

func TestRecurrentLayerCounting(t *testing.T) {
	base := formats.Params{
		Layers:       8,
		SSMStateSize: 128,
		SSMInnerSize: 2048,
	}
	const layerBytes = 128 * 2048 * 4 // 1 MiB at float32.

	// Pure SSM model (no HeadsKVLayers or AttentionInterval) puts state on every layer.
	pureLayers := archs.RecurrentStatePerLayer(base, archs.RecurrentOptions{})
	if len(pureLayers) != 8 || sumUint64(pureLayers) != 8*layerBytes {
		t.Fatalf("pure SSM layers = %v", pureLayers)
	}
	if got := archs.RecurrentStateBytes(base, archs.Run{}, archs.RecurrentOptions{}); got != 8*layerBytes {
		t.Fatalf("pure SSM bytes = %d, want %d", got, 8*layerBytes)
	}

	// AttentionInterval=4 leaves layers 3 and 7 as full attention (6 recurrent layers).
	byInterval := base
	byInterval.AttentionInterval = 4
	wantInterval := []uint64{layerBytes, layerBytes, layerBytes, 0, layerBytes, layerBytes, layerBytes, 0}
	gotInterval := archs.RecurrentStatePerLayer(byInterval, archs.RecurrentOptions{})
	if !slices.Equal(gotInterval, wantInterval) {
		t.Fatalf("interval 4 layers = %v, want %v", gotInterval, wantInterval)
	}
	if got := archs.RecurrentStateBytes(byInterval, archs.Run{}, archs.RecurrentOptions{}); got != 6*layerBytes {
		t.Fatalf("interval 4 bytes = %d, want %d", got, 6*layerBytes)
	}

	// AttentionInterval=1 means every layer uses attention (0 recurrent layers).
	allAttn := base
	allAttn.AttentionInterval = 1
	if got := archs.RecurrentStateBytes(allAttn, archs.Run{}, archs.RecurrentOptions{}); got != 0 {
		t.Fatalf("interval 1 bytes = %d, want 0", got)
	}

	// HeadsKVLayers zero entries outrank AttentionInterval.
	byHeads := byInterval
	byHeads.HeadsKVLayers = []float64{0, 0, 8, 0, 8, 0, 8, 0}
	wantHeads := []uint64{layerBytes, layerBytes, 0, layerBytes, 0, layerBytes, 0, layerBytes}
	gotHeads := archs.RecurrentStatePerLayer(byHeads, archs.RecurrentOptions{})
	if !slices.Equal(gotHeads, wantHeads) {
		t.Fatalf("HeadsKVLayers = %v, want %v", gotHeads, wantHeads)
	}
	if got := archs.RecurrentStateBytes(byHeads, archs.Run{}, archs.RecurrentOptions{}); got != 5*layerBytes {
		t.Fatalf("HeadsKVLayers bytes = %d, want %d", got, 5*layerBytes)
	}

	// HeadsKVLayers shorter than Layers treats trailing layers as recurrent.
	shortHeads := base
	shortHeads.Layers = 5
	shortHeads.HeadsKVLayers = []float64{8, 0, 8}
	gotShort := archs.RecurrentStatePerLayer(shortHeads, archs.RecurrentOptions{})
	wantShort := []uint64{0, layerBytes, 0, layerBytes, layerBytes}
	if !slices.Equal(gotShort, wantShort) {
		t.Fatalf("short HeadsKVLayers = %v, want %v", gotShort, wantShort)
	}

	// Explicit RecurrentLayers overrides inferred count and matches HeadsKVLayers when equal.
	overrideMatch := archs.RecurrentStatePerLayer(byHeads, archs.RecurrentOptions{RecurrentLayers: 5})
	if !slices.Equal(overrideMatch, wantHeads) {
		t.Fatalf("matching override = %v, want %v", overrideMatch, wantHeads)
	}
	overrideDiff := archs.RecurrentStatePerLayer(byHeads, archs.RecurrentOptions{RecurrentLayers: 3})
	if len(overrideDiff) != 8 || sumUint64(overrideDiff) != 3*layerBytes {
		t.Fatalf("different override = %v", overrideDiff)
	}
	if got := archs.RecurrentStateBytes(byHeads, archs.Run{}, archs.RecurrentOptions{RecurrentLayers: 24}); got != 24*layerBytes {
		t.Fatalf("override 24 bytes = %d, want %d", got, 24*layerBytes)
	}
	if got := archs.RecurrentStatePerLayer(formats.Params{SSMStateSize: 128, SSMInnerSize: 2048}, archs.RecurrentOptions{RecurrentLayers: 3}); len(got) != 3 || sumUint64(got) != 3*layerBytes {
		t.Fatalf("override without Layers = %v", got)
	}
}

func TestCompactGDPStateHalving(t *testing.T) {
	// NemoChonk-style GDP3: 24 recurrent layers, S_k=128, 32 heads, v_head_dim=64 (inner_size=2048), R=3.
	nemo := formats.Params{
		Layers:              24,
		SSMStateSize:        128,
		SSMInnerSize:        2048,
		SSMGroupCount:       32,
		SSMHouseholderCount: 3,
	}
	square := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 1}, archs.RecurrentOptions{})
	compact := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 1}, archs.RecurrentOptions{CompactGDP: true})
	if square != 48*mib || compact != 24*mib || compact*2 != square {
		t.Fatalf("NemoChonk GDP3: square=%d compact=%d, want %d and %d", square, compact, uint64(48*mib), uint64(24*mib))
	}

	// Missing group_count falls back to 2x square padding vs rectangular compact state.
	noGroup := nemo
	noGroup.SSMGroupCount = 0
	squareFallback := archs.RecurrentStateBytes(noGroup, archs.Run{Sequences: 1}, archs.RecurrentOptions{})
	compactFallback := archs.RecurrentStateBytes(noGroup, archs.Run{Sequences: 1}, archs.RecurrentOptions{CompactGDP: true})
	if squareFallback != 48*mib || compactFallback != 24*mib {
		t.Fatalf("no group_count GDP3: square=%d compact=%d, want %d and %d", squareFallback, compactFallback, uint64(48*mib), uint64(24*mib))
	}

	// Smaller v_head_dim (32 < 128) pads up to S_k x S_k per head when uncompacted.
	narrow := nemo
	narrow.SSMInnerSize = 1024
	if got := archs.RecurrentStateBytes(narrow, archs.Run{}, archs.RecurrentOptions{}); got != 48*mib {
		t.Fatalf("narrow GDP3 square = %d, want %d", got, uint64(48*mib))
	}
	if got := archs.RecurrentStateBytes(narrow, archs.Run{}, archs.RecurrentOptions{CompactGDP: true}); got != 12*mib {
		t.Fatalf("narrow GDP3 compact = %d, want %d", got, uint64(12*mib))
	}

	// Already-square GDP3 (v_head_dim == S_k == 128) needs no padding.
	alreadySquare := nemo
	alreadySquare.SSMInnerSize = 4096
	if gotS, gotC := archs.RecurrentStateBytes(alreadySquare, archs.Run{}, archs.RecurrentOptions{}), archs.RecurrentStateBytes(alreadySquare, archs.Run{}, archs.RecurrentOptions{CompactGDP: true}); gotS != 48*mib || gotC != 48*mib {
		t.Fatalf("already-square GDP3: square=%d compact=%d, want both %d", gotS, gotC, uint64(48*mib))
	}

	// Standard SSM (no Householder reflections) ignores CompactGDP.
	standard := nemo
	standard.SSMHouseholderCount = 0
	if gotS, gotC := archs.RecurrentStateBytes(standard, archs.Run{}, archs.RecurrentOptions{}), archs.RecurrentStateBytes(standard, archs.Run{}, archs.RecurrentOptions{CompactGDP: true}); gotS != 24*mib || gotC != 24*mib {
		t.Fatalf("standard SSM: square=%d compact=%d, want both %d", gotS, gotC, uint64(24*mib))
	}

	// Mamba2-style group_count where inner/group > state_size does not shrink below rectangular size.
	mamba2 := formats.Params{
		Layers:              24,
		SSMStateSize:        128,
		SSMInnerSize:        4096,
		SSMGroupCount:       8,
		SSMHouseholderCount: 3,
	}
	if got := archs.RecurrentStateBytes(mamba2, archs.Run{}, archs.RecurrentOptions{}); got != 48*mib {
		t.Fatalf("v_head_dim > S_k bytes = %d, want %d", got, uint64(48*mib))
	}
}

func TestRecurrentScaling(t *testing.T) {
	nemo := formats.Params{
		Layers:              24,
		SSMStateSize:        128,
		SSMInnerSize:        2048,
		SSMGroupCount:       32,
		SSMHouseholderCount: 3,
	}

	// Zero Sequences and zero RollbackDepth default to 1; zero ElementBytes defaults to 4.
	base := archs.RecurrentStateBytes(nemo, archs.Run{}, archs.RecurrentOptions{})
	if base != 48*mib {
		t.Fatalf("base = %d, want %d", base, uint64(48*mib))
	}
	if got := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 4}, archs.RecurrentOptions{}); got != 4*48*mib {
		t.Fatalf("n_parallel=4 bytes = %d, want %d", got, uint64(4*48*mib))
	}
	if got := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 4}, archs.RecurrentOptions{RollbackDepth: 2}); got != 8*48*mib {
		t.Fatalf("n_parallel=4 rollback=2 bytes = %d, want %d", got, uint64(8*48*mib))
	}
	if got := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 4}, archs.RecurrentOptions{CompactGDP: true, RollbackDepth: 3}); got != 12*24*mib {
		t.Fatalf("compact n_parallel=4 rollback=3 bytes = %d, want %d", got, uint64(12*24*mib))
	}
	if got := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: 2}, archs.RecurrentOptions{ElementBytes: 2, RollbackDepth: 2}); got != 2*48*mib {
		t.Fatalf("fp16 n_parallel=2 rollback=2 bytes = %d, want %d", got, uint64(2*48*mib))
	}

	// NaN, +Inf, and negative Sequences default to 1.
	for _, seq := range []float64{math.NaN(), math.Inf(1), -3} {
		if got := archs.RecurrentStateBytes(nemo, archs.Run{Sequences: seq}, archs.RecurrentOptions{}); got != base {
			t.Fatalf("Sequences=%v bytes = %d, want %d", seq, got, base)
		}
	}

	// Overflow saturates to math.MaxUint64 instead of wrapping or producing undefined conversion.
	huge := formats.Params{Layers: 1, SSMStateSize: 1e12, SSMInnerSize: 1e12}
	if got := archs.RecurrentStateBytes(huge, archs.Run{Sequences: 1}, archs.RecurrentOptions{}); got != math.MaxUint64 {
		t.Fatalf("overflow RecurrentStateBytes = %d, want MaxUint64", got)
	}
	if got := archs.RecurrentStatePerLayer(huge, archs.RecurrentOptions{}); !slices.Equal(got, []uint64{math.MaxUint64}) {
		t.Fatalf("overflow RecurrentStatePerLayer = %v, want [%d]", got, uint64(math.MaxUint64))
	}
}
