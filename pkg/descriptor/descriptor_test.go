package descriptor

import (
	"strconv"
	"testing"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/all"
	"github.com/lotekrelay/nebu/pkg/formats/diffusion"
	"github.com/lotekrelay/nebu/pkg/precision"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func builder(t *testing.T) *Builder {
	t.Helper()
	fmts, err := all.Registry()
	if err != nil {
		t.Fatal(err)
	}
	families, err := archs.New(archs.All())
	if err != nil {
		t.Fatal(err)
	}
	return &Builder{Formats: fmts, Archs: families, Scale: precision.Bits{}}
}

func moeRaw(arch string) *v1.RawModel {
	raw := &v1.RawModel{FormatId: "gguf", Group: "Q4", Metadata: map[string]string{
		"general.architecture":            arch,
		arch + ".block_count":             "2",
		arch + ".embedding_length":        "1024",
		arch + ".attention.head_count":    "16",
		arch + ".attention.head_count_kv": "4",
		arch + ".context_length":          "4096",
		arch + ".expert_count":            "8",
		arch + ".attention.kv_lora_rank":  "512",
		arch + ".rope.dimension_count":    "64",
		"tokenizer.ggml.tokens.length":    "1000",
		"general.name":                    "Test Model",
	}}
	raw.Tensors = []*v1.TensorInfo{
		{Name: "token_embd.weight", Bytes: 1000, Elements: 100},
		{Name: "blk.0.attn_q.weight", Bytes: 200, Elements: 20},
		{Name: "blk.0.ffn_up_exps.weight", Bytes: 800, Elements: 80},
		{Name: "blk.1.attn_q.weight", Bytes: 200, Elements: 20},
		{Name: "blk.1.ffn_up_exps.weight", Bytes: 800, Elements: 80},
		{Name: "output_norm.weight", Bytes: 10, Elements: 1},
		{Name: "output.weight", Bytes: 1000, Elements: 100},
		{Name: "weird.tensor", Bytes: 5, Elements: 1},
	}
	return raw
}

// The cache per token of a descriptor's family at no particular context
func perToken(t *testing.T, b *Builder, d *v1.Descriptor) float64 {
	t.Helper()
	family := b.Family(d)
	if family == nil {
		t.Fatalf("no family for %q", d.GetFamily())
	}
	v, err := archs.CachePerToken(family, formats.ParamsOf(d.GetParams()), archs.Run{})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBuild(t *testing.T) {
	d, err := builder(t).Build(moeRaw("qwen3moe"))
	if err != nil {
		t.Fatal(err)
	}
	p := d.GetParams()
	if d.GetArchitecture() != "qwen3moe" || p["n_layer"] != 2 || p["n_head_kv"] != 4 || p["head_dim"] != 64 || p["head_dim_v"] != 64 || p["n_vocab"] != 1000 || p["n_expert"] != 8 {
		t.Fatalf("params %v", p)
	}
	if d.GetFamily() != "default" || d.GetMetadata()["general.name"] != "Test Model" {
		t.Fatalf("family %q metadata %v", d.GetFamily(), d.GetMetadata())
	}
	kinds := map[string]uint64{}
	for _, g := range d.GetGroups() {
		kinds[g.GetId()] = g.GetBytes()
	}
	want := map[string]uint64{"embedding": 1000, "layer.0": 200, "experts.0": 800, "layer.1": 200, "experts.1": 800, "output": 1010, "other": 5}
	for k, v := range want {
		if kinds[k] != v {
			t.Errorf("%s=%d want %d (%v)", k, kinds[k], v, kinds)
		}
	}
	if d.GetTotalBytes() != 4015 || d.GetParameterCount() != 402 {
		t.Fatalf("totals %d %d", d.GetTotalBytes(), d.GetParameterCount())
	}
}

func TestArchMatchAndDerive(t *testing.T) {
	b := builder(t)
	raw := moeRaw("deepseek2")
	delete(raw.Metadata, "deepseek2.block_count")
	d, err := b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.GetFamily() != "mla" || d.GetParams()["n_layer"] != 2 {
		t.Fatalf("family %q params %v", d.GetFamily(), d.GetParams())
	}
	if v := perToken(t, b, d); v != 2*(512+64) {
		t.Fatalf("mla cache per token %v", v)
	}
	if _, err := b.Build(&v1.RawModel{FormatId: "nope"}); err == nil {
		t.Fatal("unknown format should fail")
	}
}

func TestArchClaimsOnlyWhatItsFormulasCover(t *testing.T) {
	b := builder(t)
	raw := func(extra map[string]string) *v1.RawModel {
		r := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{
			"model_type": "deepseek_v4", "num_hidden_layers": "4", "hidden_size": "1024", "num_attention_heads": "16", "num_key_value_heads": "1", "head_dim": "512", "qk_rope_head_dim": "64",
		}, Tensors: []*v1.TensorInfo{{Name: "model.layers.0.attn.weight", Bytes: 8, Elements: 2}}}
		for k, v := range extra {
			r.Metadata[k] = v
		}
		return r
	}
	// Missing latent rank falls back from MLA to standard attention.
	d, err := b.Build(raw(nil))
	if err != nil || d.GetFamily() != "default" {
		t.Fatalf("without kv_lora_rank got %q %v", d.GetFamily(), err)
	}
	if v := perToken(t, b, d); v != 4*1*(512+512) {
		t.Fatalf("default cache per token %v", v)
	}
	d, err = b.Build(raw(map[string]string{"kv_lora_rank": "512"}))
	if err != nil || d.GetFamily() != "mla" {
		t.Fatalf("with kv_lora_rank got %q %v", d.GetFamily(), err)
	}
	d, err = b.Build(raw(map[string]string{"text_config.kv_lora_rank": "512"}))
	if err != nil || d.GetFamily() != "mla" || d.GetParams()["kv_lora_rank"] != 512 {
		t.Fatalf("nested kv_lora_rank got %q %v %v", d.GetFamily(), d.GetParams(), err)
	}
}

func fp8Raw() *v1.RawModel {
	raw := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{
		"architectures":                    "DeepseekV4ForCausalLM",
		"torch_dtype":                      "bfloat16",
		"quantization_config.quant_method": "fp8",
		"expert_dtype":                     "fp4",
		"num_hidden_layers":                "1",
		"hidden_size":                      "8",
		"num_attention_heads":              "2",
	}}
	raw.Tensors = []*v1.TensorInfo{
		{Name: "embed_tokens.weight", Dtype: "BF16", Bytes: 32, Elements: 16},
		{Name: "layers.0.attn.wq.weight", Dtype: "F8_E4M3", Bytes: 64, Elements: 64},
		{Name: "layers.0.ffn.experts.0.w1.weight", Dtype: "I8", Bytes: 64, Elements: 64},
		{Name: "layers.0.ffn.experts.0.w1.scale", Dtype: "F8_E8M0", Bytes: 2, Elements: 2},
		{Name: "layers.0.ffn.shared_experts.w1.weight", Dtype: "F8_E4M3", Bytes: 16, Elements: 16},
	}
	return raw
}

func TestPackedExpertsAndQuantPrecision(t *testing.T) {
	d, err := builder(t).Build(fp8Raw())
	if err != nil {
		t.Fatal(err)
	}
	// FP4 experts pack two weights per byte.
	if d.GetParameterCount() != 16+64+128+2+16 || d.GetTotalBytes() != 178 {
		t.Fatalf("params %d bytes %d", d.GetParameterCount(), d.GetTotalBytes())
	}
	p := d.GetPrecision()
	if p.GetBits() != 6 || p.GetLabel() != "6-bit fp8, fp4 experts" || p.GetLevel() != 4 {
		t.Fatalf("precision %v", p)
	}
	// Use dtype when quantization config is absent.
	raw := fp8Raw()
	delete(raw.Metadata, "quantization_config.quant_method")
	delete(raw.Metadata, "expert_dtype")
	if d, err = builder(t).Build(raw); err != nil {
		t.Fatal(err)
	}
	if d.GetParameterCount() != 162 || d.GetPrecision().GetLabel() != "16-bit bfloat16" {
		t.Fatalf("params %d precision %v", d.GetParameterCount(), d.GetPrecision())
	}
	raw.Metadata["quantization_config.bits"] = "4"
	raw.Metadata["quantization_config.quant_method"] = "gptq"
	raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: "layers.0.attn.wk.qweight", Dtype: "I32", Bytes: 64, Elements: 16})
	if d, err = builder(t).Build(raw); err != nil {
		t.Fatal(err)
	}
	if d.GetParameterCount() != 162+128 || d.GetPrecision().GetLabel() != "4-bit gptq" {
		t.Fatalf("params %d precision %v", d.GetParameterCount(), d.GetPrecision())
	}
}

func TestPerLayerEmbeddingAndHybridInterval(t *testing.T) {
	b := builder(t)
	raw := moeRaw("qwen3next")
	raw.Metadata["qwen3next.full_attention_interval"] = "4"
	raw.Metadata["qwen3next.block_count"] = "8"
	raw.Tensors = append(raw.Tensors,
		&v1.TensorInfo{Name: "per_layer_token_embd.weight", Bytes: 5000, Elements: 500},
		&v1.TensorInfo{Name: "output_hc_norm.weight", Bytes: 40, Elements: 4},
		&v1.TensorInfo{Name: "output_hc_up.weight", Bytes: 60, Elements: 6},
	)
	d, err := b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]uint64{}
	for _, g := range d.GetGroups() {
		kinds[g.GetId()] = g.GetBytes()
	}
	if kinds["embedding"] != 6000 || kinds["output"] != 1110 || kinds["other"] != 5 {
		t.Fatalf("per layer embedding and hyper connection output misplaced: %v", kinds)
	}
	if d.GetParams()["attn_interval"] != 4 || d.GetFamily() != "default" {
		t.Fatalf("params %v family %q", d.GetParams(), d.GetFamily())
	}
	// Two of eight layers keep cache: 2 * 4 heads * (64 + 64).
	if v := perToken(t, b, d); v != 1024 {
		t.Fatalf("cache_per_token %v", v)
	}
	// Without the interval every layer keeps a cache
	delete(raw.Metadata, "qwen3next.full_attention_interval")
	d, err = b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	if v := perToken(t, b, d); v != 4096 {
		t.Fatalf("cache_per_token %v", v)
	}
}

// A hybrid header counting KV heads per layer, as Nemotron-H does, keeps a cache on its attention layers alone
func TestPerLayerKVHeadsAndRevision(t *testing.T) {
	b := builder(t)
	raw := moeRaw("nemotron_h_moe")
	raw.Metadata["nemotron_h_moe.block_count"] = "5"
	raw.Metadata["nemotron_h_moe.attention.head_count_kv"] = "0,0,2,0,2"
	raw.Metadata["nemotron_h_moe.nextn_predict_layers"] = "1"
	raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: "blk.4.nextn.eh_proj.weight", Bytes: 64, Elements: 8})
	d, err := b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := formats.ParamsOf(d.GetParams())
	if len(p.HeadsKVLayers) != 5 || p.HeadsKVLayers[2] != 2 || p.HeadsKVLayers[0] != 0 || p.HeadsKV != 2 {
		t.Fatalf("per layer heads %v", p.HeadsKVLayers)
	}
	// Two attention layers of 2 heads at 64 wide keys and values
	if v := perToken(t, b, d); v != 512 {
		t.Fatalf("cache_per_token %v", v)
	}
	if !Current(d) || d.GetMetadata()[RevisionKey] != Revision {
		t.Fatalf("the builder stamps its revision: %v", d.GetMetadata())
	}
	if Current(&v1.Descriptor{}) || Current(&v1.Descriptor{Metadata: map[string]string{RevisionKey: "1"}}) {
		t.Fatal("an older descriptor is not current")
	}
}

// The header of Inkling 2 Mini as its GGUF carries it: windows marked layer by layer, window head
// widths of their own, and a loop over layers 6 to 17. The descriptor keeps all of it, and its
// family sizes the cache llama.cpp allocates: 8 full caches and 40 windows
func TestHeaderMarkedWindowsAndLoop(t *testing.T) {
	b := builder(t)
	const arch = "inkling2_loop"
	raw := &v1.RawModel{FormatId: "gguf", Group: "Q8_0", Metadata: map[string]string{
		"general.architecture":                     arch,
		arch + ".block_count":                      "24",
		arch + ".context_length":                   "1048576",
		arch + ".embedding_length":                 "2304",
		arch + ".attention.head_count":             "24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24,24",
		arch + ".attention.head_count_kv":          "8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8,8",
		arch + ".attention.key_length":             "128",
		arch + ".attention.value_length":           "128",
		arch + ".attention.key_length_swa":         "128",
		arch + ".attention.value_length_swa":       "128",
		arch + ".attention.sliding_window":         "1024",
		arch + ".attention.sliding_window_pattern": "true,true,true,true,true,false,true,true,true,true,true,false,true,true,true,true,true,false,true,true,true,true,true,false",
		arch + ".loop.start":                       "6",
		arch + ".loop.end":                         "18",
		arch + ".loop.count":                       "3",
		arch + ".vocab_size":                       "201024",
	}}
	for il := 0; il < 24; il++ {
		raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: "blk." + strconv.Itoa(il) + ".attn_q.weight", Bytes: 64, Elements: 8})
	}
	d, err := b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	p := formats.ParamsOf(d.GetParams())
	if d.GetFamily() != "default" || len(p.SlidingLayers) != 24 || !p.SlidingLayers[0] || p.SlidingLayers[5] || p.SlidingLayers[23] || p.SlidingPattern != 0 {
		t.Fatalf("family %q, window marks %v, period %v", d.GetFamily(), p.SlidingLayers, p.SlidingPattern)
	}
	if p.SlidingWindow != 1024 || p.HeadDimSWA != 128 || p.LoopStart != 6 || p.LoopEnd != 18 || p.LoopCount != 3 || p.HeadsKV != 8 {
		t.Fatalf("params %+v", p)
	}
	const ctx = 1048576
	per, err := archs.CachePerToken(b.Family(d), p, archs.Run{Context: ctx, UBatch: 512, Sequences: 4, Unified: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := uint64(per*ctx*2), uint64(8*ctx*4096+40*4608*4096); got != want {
		t.Fatalf("cache of %d bytes at f16, want %d", got, want)
	}
	// An explicit zero window is kept apart from a header that names none
	raw.Metadata[arch+".attention.sliding_window"] = "0"
	if d, err = b.Build(raw); err != nil || !formats.ParamsOf(d.GetParams()).NoSliding {
		t.Fatalf("zero window: %v %v", d.GetParams(), err)
	}
	// A header that gives its windows a period keeps the period and marks no layer
	raw.Metadata[arch+".attention.sliding_window_pattern"] = "6"
	d, _ = b.Build(raw)
	if p := formats.ParamsOf(d.GetParams()); p.SlidingPattern != 6 || p.SlidingLayers != nil {
		t.Fatalf("period: %+v", p)
	}
}

func TestEncodersAndDraftHeads(t *testing.T) {
	b := builder(t)
	raw := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{
		"architectures":            "DeepseekV4ForCausalLM",
		"num_hidden_layers":        "2",
		"num_nextn_predict_layers": "1",
		"hidden_size":              "1024",
		"num_attention_heads":      "16",
		"num_key_value_heads":      "1",
		"head_dim":                 "64",
		"vocab_size":               "1000",
		"torch_dtype":              "bfloat16",
	}}
	names := map[string]string{
		"embed.weight":                                 "embedding",
		"layers.0.attn.wq_a.weight":                    "layer.0",
		"layers.0.ffn.shared_experts.w1.weight":        "layer.0",
		"layers.0.ffn.experts.0.w1.weight":             "experts.0",
		"layers.0.ffn.experts.1.w1.weight":             "experts.0",
		"layers.1.attn.wq_a.weight":                    "layer.1",
		"layers.1.ffn.experts.0.w1.weight":             "experts.1",
		"layers.2.attn.wq_a.weight":                    "draft.2",
		"layers.2.ffn.experts.0.w1.weight":             "draft.2",
		"mtp.0.attn.wq_a.weight":                       "draft.0",
		"mtp.0.ffn.experts.3.w1.weight":                "draft.0",
		"vision.blocks.0.attn.wqkv.weight":             "vision",
		"vision.patch_embed.proj.weight":               "vision",
		"vision_tower.vision_model.encoder.layers.3.x": "vision",
		"multi_modal_projector.linear_1.weight":        "vision",
		"aligner.w1.weight":                            "vision",
		"image_newline":                                "vision",
		"audio_tower.layers.0.self_attn.k_proj.weight": "audio",
		"head.weight":                                  "output",
		"norm.weight":                                  "output",
		"hc_head_base":                                 "output",
	}
	for name := range names {
		raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: name, Bytes: 8, Elements: 4})
	}
	d, err := b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]uint64{}
	for _, g := range d.GetGroups() {
		got[g.GetId()] = g.GetBytes()
	}
	want := map[string]uint64{}
	for _, id := range names {
		want[id] += 8
	}
	for id, bytes := range want {
		if got[id] != bytes {
			t.Errorf("%s=%d want %d", id, got[id], bytes)
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("unexpected group %s", id)
		}
	}
	if d.GetParams()["n_layer"] != 2 || d.GetParams()["n_layer_draft"] != 1 {
		t.Fatalf("params %v", d.GetParams())
	}
	// Without a configured layer count, numbered layers cannot be identified as heads.
	delete(raw.Metadata, "num_hidden_layers")
	d, err = b.Build(raw)
	if err != nil {
		t.Fatal(err)
	}
	if d.GetParams()["n_layer"] != 3 {
		t.Fatalf("expected only numbered layers, got %v", d.GetParams()["n_layer"])
	}
	for _, g := range d.GetGroups() {
		if g.GetId() == "draft.2" {
			t.Fatal("a layer past an unknown count cannot be a draft")
		}
	}

	// A GGUF block count includes the prediction heads, which sit in the last blocks
	gg := &v1.RawModel{FormatId: "gguf", Group: "Q4_K_M", Metadata: map[string]string{
		"general.architecture":            "glm4moe",
		"glm4moe.block_count":             "3",
		"glm4moe.nextn_predict_layers":    "1",
		"glm4moe.embedding_length":        "1024",
		"glm4moe.attention.head_count":    "16",
		"glm4moe.attention.head_count_kv": "4",
		"glm4moe.context_length":          "4096",
		"tokenizer.ggml.tokens.length":    "1000",
	}}
	gnames := map[string]string{
		"token_embd.weight":          "embedding",
		"blk.0.attn_q.weight":        "layer.0",
		"blk.0.ffn_up_exps.weight":   "experts.0",
		"blk.1.attn_q.weight":        "layer.1",
		"blk.2.attn_q.weight":        "draft.2",
		"blk.2.ffn_up_exps.weight":   "draft.2",
		"blk.2.nextn.eh_proj.weight": "draft.2",
		"v.blk.0.attn_q.weight":      "vision",
		"mm.0.weight":                "vision",
		"a.blk.0.attn_q.weight":      "audio",
		"mm.a.mlp.0.weight":          "audio",
		"output.weight":              "output",
	}
	for name := range gnames {
		gg.Tensors = append(gg.Tensors, &v1.TensorInfo{Name: name, Bytes: 8, Elements: 4})
	}
	d, err = b.Build(gg)
	if err != nil {
		t.Fatal(err)
	}
	got = map[string]uint64{}
	for _, g := range d.GetGroups() {
		got[g.GetId()] = g.GetBytes()
	}
	want = map[string]uint64{}
	for _, id := range gnames {
		want[id] += 8
	}
	for id, bytes := range want {
		if got[id] != bytes {
			t.Errorf("gguf %s=%d want %d", id, got[id], bytes)
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			t.Errorf("gguf unexpected group %s", id)
		}
	}
	if d.GetPrecision().GetBits() != 4 || d.GetPrecision().GetLabel() != "4-bit Q4_K_M" {
		t.Fatalf("gguf precision %v", d.GetPrecision())
	}
}

func TestKindFollowsTheTensors(t *testing.T) {
	b := builder(t)
	audio := &v1.RawModel{FormatId: "safetensors", Group: "audio_vae", Metadata: map[string]string{"_class_name": "AutoencoderKLMiniMaxH3Audio"}, Tensors: []*v1.TensorInfo{
		{Name: "encoder.layers.0.conv.weight", Bytes: 8, Elements: 2, Shape: []uint64{2}},
		{Name: "decoder.layers.0.conv.weight", Bytes: 8, Elements: 2, Shape: []uint64{2}},
	}}
	d, err := b.Build(audio)
	if err != nil {
		t.Fatal(err)
	}
	if d.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || diffusion.PartOf(d) != "audio_vae" {
		t.Fatalf("audio vae %v %s", d.GetKind(), diffusion.PartOf(d))
	}
	video := &v1.RawModel{FormatId: "safetensors", Group: "transformer", Metadata: map[string]string{"_class_name": "MiniMaxH3Transformer3DModel"}, Tensors: []*v1.TensorInfo{
		{Name: "video_patch_proj.weight", Bytes: 8, Elements: 2, Shape: []uint64{2}},
		{Name: "audio_patch_proj.weight", Bytes: 8, Elements: 2, Shape: []uint64{2}},
		{Name: "blocks.0.attn.to_q.weight", Bytes: 8, Elements: 4, Shape: []uint64{2, 2}},
	}}
	if d, err = b.Build(video); err != nil {
		t.Fatal(err)
	}
	if d.GetKind() != v1.ModelKind_MODEL_KIND_DIFFUSION || diffusion.FamilyOf(d) != "minimax_h3" || len(d.GetGenerates()) != 1 || d.GetGenerates()[0] != "video" {
		t.Fatalf("minimax %v %s %v", d.GetKind(), diffusion.FamilyOf(d), d.GetGenerates())
	}
	// Text encoder placement preserves the language model kind.
	llm := &v1.RawModel{FormatId: "safetensors", Group: "text_encoder", Metadata: map[string]string{"architectures": "Qwen3VLForConditionalGeneration", "num_hidden_layers": "1", "hidden_size": "8", "num_attention_heads": "1", "vocab_size": "10", "max_position_embeddings": "16"}, Tensors: []*v1.TensorInfo{
		{Name: "model.embed_tokens.weight", Bytes: 160, Elements: 80, Shape: []uint64{10, 8}},
		{Name: "model.layers.0.self_attn.q_proj.weight", Bytes: 128, Elements: 64, Shape: []uint64{8, 8}},
	}}
	if d, err = b.Build(llm); err != nil {
		t.Fatal(err)
	}
	if d.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE {
		t.Fatalf("text encoder %v", d.GetKind())
	}
}

func TestExpertLayersFromTensorsAndMetadataFallback(t *testing.T) {
	b := builder(t)

	// Indexed expert tensors take precedence and produce sorted unique layer indices.
	sparse := &v1.RawModel{FormatId: "gguf", Group: "Q4_K_M", Metadata: map[string]string{
		"general.architecture":                     "nemotron_h_moe",
		"nemotron_h_moe.block_count":               "6",
		"nemotron_h_moe.embedding_length":          "1024",
		"nemotron_h_moe.attention.head_count":      "8",
		"nemotron_h_moe.attention.head_count_kv":   "0,2,0,2,0,2",
		"nemotron_h_moe.feed_forward_length":       "0,2688,0,2688,0,2688",
		"nemotron_h_moe.expert_count":              "64",
		"nemotron_h_moe.leading_dense_block_count": "0",
	}, Tensors: []*v1.TensorInfo{
		{Name: "blk.5.ffn_up_exps.weight", Bytes: 800, Elements: 80},
		{Name: "blk.1.ffn_up_exps.weight", Bytes: 800, Elements: 80},
		{Name: "blk.3.ffn_gate_exps.weight", Bytes: 800, Elements: 80},
		{Name: "blk.1.ffn_down_exps.weight", Bytes: 800, Elements: 80},
		{Name: "blk.0.attn_q.weight", Bytes: 200, Elements: 20},
	}}
	d, err := b.Build(sparse)
	if err != nil {
		t.Fatal(err)
	}
	want := []int32{1, 3, 5}
	if len(d.GetExpertLayers()) != len(want) {
		t.Fatalf("indexed expert_layers = %v, want %v", d.GetExpertLayers(), want)
	}
	for i := range want {
		if d.GetExpertLayers()[i] != want[i] {
			t.Fatalf("indexed expert_layers = %v, want %v", d.GetExpertLayers(), want)
		}
	}
	p := formats.ParamsOf(d.GetParams())
	if len(p.FeedForwardLayers) != 6 || p.FeedForwardLayers[0] != 0 || p.FeedForwardLayers[1] != 2688 {
		t.Fatalf("feed_forward_layers = %v", p.FeedForwardLayers)
	}

	// GGUF metadata fallback when expert tensors are absent or unindexed: leading dense + per-layer FFN.
	ggFallback := &v1.RawModel{FormatId: "gguf", Group: "Q4_K_M", Metadata: map[string]string{
		"general.architecture":                     "deepseek2",
		"deepseek2.block_count":                    "6",
		"deepseek2.embedding_length":               "1024",
		"deepseek2.attention.head_count":           "8",
		"deepseek2.attention.head_count_kv":        "2",
		"deepseek2.expert_count":                   "64",
		"deepseek2.leading_dense_block_count":      "2",
		"deepseek2.interleave_moe_layer_step":      "2",
	}, Tensors: []*v1.TensorInfo{
		{Name: "blk.0.attn_q.weight", Bytes: 200, Elements: 20},
	}}
	d, err = b.Build(ggFallback)
	if err != nil {
		t.Fatal(err)
	}
	// Layers 0..1 leading dense; remaining layers 2,3,4,5 with step 2 ((i+1)%2==0) -> 3, 5.
	wantGG := []int32{3, 5}
	if len(d.GetExpertLayers()) != len(wantGG) || d.GetExpertLayers()[0] != 3 || d.GetExpertLayers()[1] != 5 {
		t.Fatalf("gguf fallback expert_layers = %v, want %v", d.GetExpertLayers(), wantGG)
	}

	// Safetensors metadata fallback: first_k_dense_replace + mlp_only_layers + decoder_sparse_step.
	stFallback := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{
		"model_type":            "qwen3_moe",
		"num_hidden_layers":     "8",
		"hidden_size":           "1024",
		"num_attention_heads":   "8",
		"num_key_value_heads":   "2",
		"num_experts":           "64",
		"first_k_dense_replace": "2",
		"decoder_sparse_step":   "1",
		"mlp_only_layers":       "4,6",
	}, Tensors: []*v1.TensorInfo{
		{Name: "model.layers.0.self_attn.q_proj.weight", Bytes: 200, Elements: 20},
	}}
	d, err = b.Build(stFallback)
	if err != nil {
		t.Fatal(err)
	}
	wantST := []int32{2, 3, 5, 7}
	if len(d.GetExpertLayers()) != len(wantST) {
		t.Fatalf("safetensors fallback expert_layers = %v, want %v", d.GetExpertLayers(), wantST)
	}
	for i := range wantST {
		if d.GetExpertLayers()[i] != wantST[i] {
			t.Fatalf("safetensors fallback expert_layers = %v, want %v", d.GetExpertLayers(), wantST)
		}
	}
	p = formats.ParamsOf(d.GetParams())
	if p.LeadingDenseBlocks != 2 || p.MoeLayerStep != 1 || len(p.MLPOnlyLayers) != 2 || p.MLPOnlyLayers[0] != 4 || p.MLPOnlyLayers[1] != 6 {
		t.Fatalf("safetensors params roundtrip: %+v", p)
	}

	// Zero-indexed moe_layer_freq selects layers where i%freq == 0 (distinct from 1-indexed decoder_sparse_step),
	// and GGUF draft layers beyond draftFrom are excluded from ExpertLayers.
	ggFreqDraft := &v1.RawModel{FormatId: "gguf", Group: "Q4_K_M", Metadata: map[string]string{
		"general.architecture":            "deepseek2",
		"deepseek2.block_count":           "8",
		"deepseek2.embedding_length":      "1024",
		"deepseek2.attention.head_count":  "8",
		"deepseek2.attention.head_count_kv": "2",
		"deepseek2.expert_count":          "64",
		"deepseek2.leading_dense_block_count": "1",
		"deepseek2.moe_layer_freq":        "2",
		"deepseek2.nextn_predict_layers":  "2",
	}, Tensors: []*v1.TensorInfo{
		{Name: "blk.0.attn_q.weight", Bytes: 200, Elements: 20},
	}}
	d, err = b.Build(ggFreqDraft)
	if err != nil {
		t.Fatal(err)
	}
	// Main stack has 6 layers (0..5; layers 6..7 are MTP draft blocks).
	// Leading dense skips 0; 0-indexed moe_layer_freq=2 picks i%2==0 -> 2, 4.
	wantFreq := []int32{2, 4}
	if len(d.GetExpertLayers()) != len(wantFreq) || d.GetExpertLayers()[0] != 2 || d.GetExpertLayers()[1] != 4 {
		t.Fatalf("gguf moe_layer_freq + draftFrom expert_layers = %v, want %v", d.GetExpertLayers(), wantFreq)
	}

	// Nested safetensors config prefixes (text_config / llm_config / talker_config) populate Experts.
	nestedST := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{
		"model_type":                      "qwen3_vl_moe",
		"text_config.num_hidden_layers":   "4",
		"text_config.hidden_size":         "1024",
		"text_config.num_attention_heads": "8",
		"text_config.num_key_value_heads": "2",
		"text_config.num_experts":         "64",
		"text_config.first_k_dense_replace": "1",
	}, Tensors: []*v1.TensorInfo{
		{Name: "model.layers.0.self_attn.q_proj.weight", Bytes: 200, Elements: 20},
	}}
	d, err = b.Build(nestedST)
	if err != nil {
		t.Fatal(err)
	}
	wantNested := []int32{1, 2, 3}
	if len(d.GetExpertLayers()) != len(wantNested) || d.GetExpertLayers()[0] != 1 || d.GetExpertLayers()[2] != 3 {
		t.Fatalf("nested safetensors expert_layers = %v, want %v", d.GetExpertLayers(), wantNested)
	}
}
