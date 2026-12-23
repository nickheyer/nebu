package runtimes

import (
	"testing"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/gguf"
	"github.com/lotekrelay/nebu/pkg/precision"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func mtpDescriptorBuilder(t *testing.T) *descriptor.Builder {
	t.Helper()
	fmts, err := formats.New([]formats.Format{gguf.Format{}})
	if err != nil {
		t.Fatal(err)
	}
	families, err := archs.New(archs.All())
	if err != nil {
		t.Fatal(err)
	}
	return &descriptor.Builder{Formats: fmts, Archs: families, Scale: precision.Bits{}}
}

func TestLlamaDraftMethodHeaderDetection(t *testing.T) {
	b := mtpDescriptorBuilder(t)
	build := func(raw *v1.RawModel) *v1.Descriptor {
		t.Helper()
		d, err := b.Build(raw)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	// NemoChonk-style standalone MXFP4 MTP sidecar with layerless mtp.* tensors and no nextn_predict_layers.
	nemoLayerless := build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-MXFP4",
		Metadata: map[string]string{
			"general.architecture":                   "nemotron_h_moe",
			"nemotron_h_moe.block_count":             "52",
			"nemotron_h_moe.embedding_length":        "4096",
			"nemotron_h_moe.attention.head_count":    "32",
			"nemotron_h_moe.attention.head_count_kv": "8",
			"nemotron_h_moe.attention.key_length":    "128",
			"nemotron_h_moe.attention.value_length":  "128",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "mtp.fc.weight", Bytes: 32 << 20, Elements: 8 << 20},
			{Name: "mtp.norm.weight", Bytes: 1 << 20, Elements: 256 << 10},
		},
	})

	// Standalone NemoChonk-style sidecar with numbered blk.0.mtp.* tensors and mtp.layer_count.
	nemoNumbered := build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-MXFP4",
		Metadata: map[string]string{
			"general.architecture":                   "nemotron_h_moe",
			"nemotron_h_moe.mtp.layer_count":         "1",
			"nemotron_h_moe.embedding_length":        "4096",
			"nemotron_h_moe.attention.head_count":    "32",
			"nemotron_h_moe.attention.head_count_kv": "8",
			"nemotron_h_moe.attention.key_length":    "128",
			"nemotron_h_moe.attention.value_length":  "128",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "blk.0.mtp.attn_q.weight", Bytes: 24 << 20, Elements: 6 << 20},
			{Name: "blk.0.mtp.ffn_gate_exps.weight", Bytes: 40 << 20, Elements: 10 << 20},
		},
	})

	// DeepSeek MLA MTP sidecar with blk.61.nextn.* and block_count=1.
	deepseekSidecar := build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-Q8_0",
		Metadata: map[string]string{
			"general.architecture":             "deepseek2",
			"deepseek2.block_count":            "1",
			"deepseek2.nextn_predict_layers":   "1",
			"deepseek2.attention.kv_lora_rank": "512",
			"deepseek2.rope.dimension_count":   "64",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "blk.61.nextn.eh_proj.weight", Bytes: 50 << 20, Elements: 12 << 20},
		},
	})

	// Standalone small draft model with trunk layers must not be detected as draft-mtp.
	smallDraft := build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "Q4_K_M",
		Metadata: map[string]string{
			"general.architecture":          "llama",
			"llama.block_count":             "2",
			"llama.embedding_length":        "512",
			"llama.attention.head_count":    "8",
			"llama.attention.head_count_kv": "4",
			"llama.attention.key_length":    "64",
			"llama.attention.value_length":  "64",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "token_embd.weight", Bytes: 4 << 20, Elements: 1 << 20},
			{Name: "blk.0.attn_q.weight", Bytes: 8 << 20, Elements: 2 << 20},
			{Name: "blk.1.attn_q.weight", Bytes: 8 << 20, Elements: 2 << 20},
			{Name: "output.weight", Bytes: 4 << 20, Elements: 1 << 20},
		},
	})

	cases := []struct {
		name  string
		draft *v1.Descriptor
		want  string
	}{
		{name: "nemochonk layerless mtp sidecar", draft: nemoLayerless, want: "draft-mtp"},
		{name: "nemochonk numbered mtp sidecar", draft: nemoNumbered, want: "draft-mtp"},
		{name: "deepseek nextn sidecar", draft: deepseekSidecar, want: "draft-mtp"},
		{name: "gemma4-assistant", draft: &v1.Descriptor{Architecture: "gemma4-assistant"}, want: "draft-mtp"},
		{name: "generic assistant arch", draft: &v1.Descriptor{Architecture: "qwen3-assistant"}, want: "draft-mtp"},
		{name: "mtp architecture name", draft: &v1.Descriptor{Architecture: "nemotron_h_moe_mtp"}, want: "draft-mtp"},
		{name: "general.type mtp metadata", draft: &v1.Descriptor{Architecture: "custom", Metadata: map[string]string{"general.type": "mtp"}}, want: "draft-mtp"},
		{name: "standard small llama draft", draft: smallDraft, want: ""},
		{name: "dflash draft model", draft: &v1.Descriptor{Architecture: "dflash", Kind: v1.ModelKind_MODEL_KIND_COMPONENT}, want: ""},
		{name: "eagle3 draft model", draft: &v1.Descriptor{Architecture: "eagle3", Groups: []*v1.TensorGroup{{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 10 << 20}}}, want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scope := &estimate.Scope{
				Params: estimate.Params{"draft_model": "/models/sidecar.gguf"},
				Draft:  tc.draft,
			}
			if got := llamaDraftMethod(scope); got != tc.want {
				t.Fatalf("llamaDraftMethod = %q, want %q", got, tc.want)
			}
		})
	}

	// Without draft_model set, llamaDraftMethod returns empty even when Draft is present.
	if got := llamaDraftMethod(&estimate.Scope{Params: estimate.Params{}, Draft: nemoLayerless}); got != "" {
		t.Fatalf("without draft_model got %q, want empty", got)
	}
}

func TestLlamaDraftElementsMTPSidecars(t *testing.T) {
	b := mtpDescriptorBuilder(t)
	run := archs.Run{Context: 8192, UBatch: 512, Sequences: 1, Unified: true}

	// Layerless MTP sidecar carrying parent block_count=52 sizes one layer, not all 52.
	layerlessParentBlocks, err := b.Build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-MXFP4",
		Metadata: map[string]string{
			"general.architecture":                   "nemotron_h_moe",
			"nemotron_h_moe.block_count":             "52",
			"nemotron_h_moe.embedding_length":        "4096",
			"nemotron_h_moe.attention.head_count":    "32",
			"nemotron_h_moe.attention.head_count_kv": "8",
			"nemotron_h_moe.attention.key_length":    "128",
			"nemotron_h_moe.attention.value_length":  "128",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "mtp.fc.weight", Bytes: 32 << 20, Elements: 8 << 20},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	elems, err := llamaDraftElements(&estimate.Scope{Draft: layerlessParentBlocks, DraftFamily: b.Family(layerlessParentBlocks)}, run)
	wantOneLayer := float64(8 * (128 + 128))
	if err != nil || elems != wantOneLayer {
		t.Fatalf("layerless with parent block_count: got (%v, %v), want (%v, nil)", elems, err, wantOneLayer)
	}

	// Layerless MTP sidecar with block_count=0 and mtp.layer_count=2 sizes 2 layers cleanly.
	layerlessTwoHeads, err := b.Build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-MXFP4",
		Metadata: map[string]string{
			"general.architecture":                   "nemotron_h_moe",
			"nemotron_h_moe.mtp.layer_count":         "2",
			"nemotron_h_moe.embedding_length":        "4096",
			"nemotron_h_moe.attention.head_count":    "32",
			"nemotron_h_moe.attention.head_count_kv": "4",
			"nemotron_h_moe.attention.key_length":    "64",
			"nemotron_h_moe.attention.value_length":  "64",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "mtp.proj.weight", Bytes: 16 << 20, Elements: 4 << 20},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	elems, err = llamaDraftElements(&estimate.Scope{Draft: layerlessTwoHeads, DraftFamily: b.Family(layerlessTwoHeads)}, run)
	if err != nil || elems != float64(2*4*(64+64)) {
		t.Fatalf("layerless two heads: got (%v, %v), want (%v, nil)", elems, err, float64(2*4*(64+64)))
	}

	// DeepSeek MLA sidecar with layer index 61 and block_count=1 maps to the single MLA layer cleanly.
	deepseek61, err := b.Build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-Q8_0",
		Metadata: map[string]string{
			"general.architecture":             "deepseek2",
			"deepseek2.block_count":            "1",
			"deepseek2.nextn_predict_layers":   "1",
			"deepseek2.attention.kv_lora_rank": "512",
			"deepseek2.rope.dimension_count":   "64",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "blk.61.nextn.eh_proj.weight", Bytes: 50 << 20, Elements: 12 << 20},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	elems, err = llamaDraftElements(&estimate.Scope{Draft: deepseek61, DraftFamily: b.Family(deepseek61)}, run)
	if err != nil || elems != float64(512+64) {
		t.Fatalf("deepseek blk.61 sidecar: got (%v, %v), want (%v, nil)", elems, err, float64(512+64))
	}

	// Numbered draft group plus layerless shared norm does not double-count cache layers.
	mixed, err := b.Build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-Q8_0",
		Metadata: map[string]string{
			"general.architecture":           "qwen35",
			"qwen35.mtp.layer_count":         "1",
			"qwen35.embedding_length":        "1024",
			"qwen35.attention.head_count":    "16",
			"qwen35.attention.head_count_kv": "4",
			"qwen35.attention.key_length":    "64",
			"qwen35.attention.value_length":  "64",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "mtp.enorm.weight", Bytes: 1 << 20, Elements: 256 << 10},
			{Name: "mtp.0.attn_q.weight", Bytes: 16 << 20, Elements: 4 << 20},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	elems, err = llamaDraftElements(&estimate.Scope{Draft: mixed, DraftFamily: b.Family(mixed)}, run)
	if err != nil || elems != float64(4*(64+64)) {
		t.Fatalf("mixed layerless + numbered draft: got (%v, %v), want (%v, nil)", elems, err, float64(4*(64+64)))
	}

	// Sidecar without KV params returns zero without error.
	noKV, err := b.Build(&v1.RawModel{
		FormatId: "gguf",
		Group:    "MTP-MXFP4",
		Metadata: map[string]string{
			"general.architecture": "nemotron_h_moe_mtp",
		},
		Tensors: []*v1.TensorInfo{
			{Name: "mtp.fc.weight", Bytes: 16 << 20, Elements: 4 << 20},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	elems, err = llamaDraftElements(&estimate.Scope{Draft: noKV, DraftFamily: b.Family(noKV)}, run)
	if err != nil || elems != 0 {
		t.Fatalf("sidecar without KV params: got (%v, %v), want (0, nil)", elems, err)
	}

	// gemma4-assistant shares target cache.
	assistant := &v1.Descriptor{
		Architecture: "gemma4-assistant",
		Params:       map[string]float64{"n_layer": 2, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64},
		Groups:       []*v1.TensorGroup{{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 10 << 20}},
	}
	elems, err = llamaDraftElements(&estimate.Scope{Draft: assistant, DraftFamily: archs.Default{}}, run)
	if err != nil || elems != 0 {
		t.Fatalf("gemma4-assistant: got (%v, %v), want (0, nil)", elems, err)
	}

	// Draft weights sum all tensors of a draft-only sidecar regardless of spec_type.
	if got := llamaDraftWeights(&estimate.Scope{Draft: mixed, Params: estimate.Params{}}); got != (17 << 20) {
		t.Fatalf("llamaDraftWeights(mixed) = %d, want %d", got, 17<<20)
	}

	// Full memory plan auto-selects draft-mtp and adds sidecar weight + 1-layer cache.
	target := &v1.Descriptor{
		FormatId:     "gguf",
		Architecture: "nemotron_h_moe",
		Family:       "default",
		Params:       map[string]float64{"n_layer": 2, "n_embd": 1024, "n_head": 16, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64, "n_ctx_train": 8192},
		Groups: []*v1.TensorGroup{
			{Id: "embedding", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 100 << 20},
			{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 100 << 20},
			{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 100 << 20},
			{Id: "output", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, Layer: -1, Bytes: 100 << 20},
		},
		TotalBytes: 400 << 20,
	}
	hp := &v1.HostProfile{
		Pools: []*v1.MemoryPool{
			{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30, FreeBytes: 24 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 64 << 30, FreeBytes: 64 << 30},
		},
	}
	rt := LlamaCpp{}
	params, err := Assume(rt, map[string]string{"n_ctx": "8192", "draft_model": "/models/NemoChonk-MTP-MXFP4.gguf"})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := rt.Policy().Plan(estimate.Input{
		Descriptor:  target,
		Family:      archs.Default{},
		Host:        hp,
		Params:      params,
		Draft:       layerlessParentBlocks,
		DraftFamily: b.Family(layerlessParentBlocks),
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.GetParams()["spec_type"] != "draft-mtp" {
		t.Fatalf("plan spec_type = %q, want draft-mtp", plan.GetParams()["spec_type"])
	}
	wantWeights := uint64(400<<20 + 32<<20)
	targetCache := uint64(8192 * 2 * 4 * (64 + 64) * 2)
	draftCache := uint64(8192 * wantOneLayer * 2)
	if plan.GetWeightsBytes() != wantWeights || plan.GetCacheBytes() != targetCache+draftCache {
		t.Fatalf("plan weights=%d (want %d) cache=%d (want %d)", plan.GetWeightsBytes(), wantWeights, plan.GetCacheBytes(), targetCache+draftCache)
	}
}
