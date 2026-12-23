package gguf

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/diffusion"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// GGUF, the GGML universal file format, one file per precision with the whole model inside
type Format struct{}

func (Format) ID() string          { return "gguf" }
func (Format) Description() string { return "GGML universal file format" }
func (Format) Blurb() string {
	return "GGUF model weights and metadata, often quantized to reduce memory use"
}
func (Format) Priority() int               { return 10 }
func (Format) Requires() []v1.ArtifactRole { return nil }
func (Format) SelfContained() bool         { return true }

// Classifies projectors, MTP and draft heads, and importance matrices separately from model
// weights.
func (Format) Classify(p string) (formats.Claim, bool) {
	_, base := formats.Split(p)
	lower := strings.ToLower(base)
	if !strings.HasSuffix(lower, ".gguf") {
		return formats.Claim{}, false
	}
	switch {
	case strings.HasPrefix(lower, "mmproj"):
		return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_PROJECTOR}, true
	case headFile(lower):
		return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_DRAFT}, true
	case strings.Contains(lower, "imatrix"):
		return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_OTHER}, true
	}
	stem, index, count, _ := formats.Shard(base[:len(base)-len(".gguf")])
	return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Group: groupName(p, stem), ShardIndex: index, ShardCount: count}, true
}

// Whether a file name says it holds a prediction head: mtp or draft followed by a separator
func headFile(lower string) bool {
	for _, word := range []string{"mtp", "draft"} {
		if strings.HasPrefix(lower, word) && len(lower) > len(word) && strings.ContainsRune("-_.", rune(lower[len(word)])) {
			return true
		}
	}
	return false
}

// Groups by the quantization token and its suffix. Files without one use their directory, or
// default at the repository root.
func groupName(p, stem string) string {
	if q, ok := quantOf(stem); ok {
		return q
	}
	if dir, _ := formats.Split(p); dir != "" {
		return dir
	}
	return "default"
}

// The group a file's stem names, the quant token onward with an Unsloth dynamic prefix kept
func quantOf(stem string) (string, bool) {
	for i := 0; i < len(stem); i++ {
		if i > 0 && !strings.ContainsRune("-_./", rune(stem[i-1])) {
			continue
		}
		n, ok := quantToken(stem[i:])
		if !ok {
			continue
		}
		if i+n < len(stem) && stem[i+n] != '-' {
			continue
		}
		if i >= 3 && strings.EqualFold(stem[i-3:i], "UD-") {
			return stem[i-3:], true
		}
		return stem[i:], true
	}
	return "", false
}

// Matches a quantization token prefix without case sensitivity: Q, IQ, TQ, BF16, F16, F32, or
// MXFP4.
func quantToken(s string) (int, bool) {
	upper := strings.ToUpper(s)
	for _, fixed := range []string{"BF16", "F16", "F32", "MXFP4"} {
		if strings.HasPrefix(upper, fixed) {
			return len(fixed), true
		}
	}
	if len(upper) >= 5 && strings.HasPrefix(upper, "TQ") && digit(upper[2]) && upper[3] == '_' && digit(upper[4]) {
		return 5, true
	}
	n := 0
	switch {
	case strings.HasPrefix(upper, "IQ"):
		n = 2
	case strings.HasPrefix(upper, "Q"):
		n = 1
	default:
		return 0, false
	}
	if n >= len(upper) || !digit(upper[n]) {
		return 0, false
	}
	n++
	for n < len(upper) && upper[n] == '_' {
		m := n + 1
		for m < len(upper) && alnum(upper[m]) {
			m++
		}
		if m == n+1 {
			break
		}
		n = m
	}
	return n, true
}

func digit(c byte) bool { return c >= '0' && c <= '9' }
func alnum(c byte) bool { return digit(c) || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

// KeyWritesAudio is the header key of a projector that writes audio.
const KeyWritesAudio = "clip.has_gen_audio_encoder"

func (f Format) Read(ctx context.Context, open formats.Opener, group *formats.Group) (*v1.RawModel, error) {
	raw, err := formats.EachWeight(ctx, open, group, parse)
	if err != nil {
		return nil, err
	}
	// Includes tensors from the selected projector, excluding its encoder-specific metadata.
	if files := group.Files[v1.ArtifactRole_ARTIFACT_ROLE_PROJECTOR]; len(files) > 0 {
		blob, err := open(ctx, files[0])
		if err != nil {
			return nil, err
		}
		meta, tensors, err := parse(blob, blob.Size())
		blob.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", files[0].GetPath(), err)
		}
		raw.Tensors = append(raw.Tensors, tensors...)
		if v, ok := meta[KeyWritesAudio]; ok {
			raw.Metadata[KeyWritesAudio] = v
		}
	}
	return raw, nil
}

// Infers diffusion architecture from tensors. Other models use the header architecture.
func (Format) Architecture(raw *v1.RawModel) string {
	if family := diffusion.Scan(raw.GetTensors(), raw.GetGroup()).Family; family != "" {
		return family
	}
	if arch := formats.First(raw.GetMetadata(), "general.architecture"); arch != "" {
		return arch
	}
	return diffusion.Architecture(raw)
}

func (Format) Params(raw *v1.RawModel) formats.Params {
	m := raw.GetMetadata()
	arch := formats.First(m, "general.architecture")
	key := func(suffix string) string { return arch + "." + suffix }
	// A header marks its window layers one by one or gives the period they repeat with, never both
	sliding := formats.Marks(m[key("attention.sliding_window_pattern")])
	var pattern float64
	if sliding == nil {
		pattern = formats.Num(m, key("attention.sliding_window_pattern"))
	}
	window, windowed := m[key("attention.sliding_window")]
	return formats.Params{
		Layers:            formats.Num(m, key("block_count")),
		Embedding:         formats.Num(m, key("embedding_length")),
		Heads:             formats.Num(m, key("attention.head_count")),
		HeadsKV:           formats.Num(m, key("attention.head_count_kv")),
		HeadDim:           formats.Num(m, key("attention.key_length")),
		HeadDimV:          formats.Num(m, key("attention.value_length")),
		ContextTrain:      formats.Num(m, key("context_length")),
		AttentionInterval: formats.Num(m, key("full_attention_interval")),
		Vocab:             formats.Num(m, key("vocab_size"), "tokenizer.ggml.tokens.length"),
		Experts:           formats.Num(m, key("expert_count")),
		ExpertsUsed:       formats.Num(m, key("expert_used_count")),
		DraftLayers: formats.Num(m,
			key("nextn_predict_layers"),
			key("mtp.layer_count"),
			key("mtp_layers"),
			key("num_nextn_predict_layers"),
			"mtp.layer_count",
			"mtp_layers",
			"num_nextn_predict_layers",
			"nextn_predict_layers",
		),
		KVLoraRank:          formats.Num(m, key("attention.kv_lora_rank")),
		RopeDim:             formats.Num(m, key("rope.dimension_count")),
		SlidingWindow:       formats.Num(m, key("attention.sliding_window")),
		SlidingPattern:      pattern,
		NoSliding:           windowed && strings.TrimSpace(window) == "0",
		HeadDimSWA:          formats.Num(m, key("attention.key_length_swa")),
		HeadDimVSWA:         formats.Num(m, key("attention.value_length_swa")),
		LoopStart:           formats.Num(m, key("loop.start")),
		LoopEnd:             formats.Num(m, key("loop.end")),
		LoopCount:           formats.Num(m, key("loop.count")),
		HeadsKVLayers:       formats.PerLayer(m[key("attention.head_count_kv")]),
		SlidingLayers:       sliding,
		LeadingDenseBlocks:  formats.Num(m, key("leading_dense_block_count")),
		MoeLayerFreq:        formats.Num(m, key("moe_layer_freq")),
		MoeLayerStep:        formats.Num(m, key("interleave_moe_layer_step")),
		FeedForwardLayers:   formats.PerLayer(m[key("feed_forward_length")]),
		SSMStateSize:        formats.Num(m, key("ssm.state_size")),
		SSMInnerSize:        formats.Num(m, key("ssm.inner_size")),
		SSMGroupCount:       formats.Num(m, key("ssm.group_count")),
		SSMHouseholderCount: formats.Num(m, key("ssm.householder_count")),
	}
}

// Classifies numbered blocks, nextn and mtp prediction heads, _exps experts, and projector tensors.
func (Format) Tensor(name string) (v1.TensorGroupKind, int32) {
	if rest, ok := strings.CutPrefix(name, "blk."); ok {
		if n, tail, ok := strings.Cut(rest, "."); ok {
			if layer, err := strconv.Atoi(n); err == nil {
				switch {
				case strings.HasPrefix(tail, "nextn.") || strings.HasPrefix(tail, "mtp."):
					return v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, int32(layer)
				case strings.Contains(tail, "_exps."):
					return v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, int32(layer)
				}
				return v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, int32(layer)
			}
		}
	}
	if strings.HasPrefix(name, "mtp.") {
		layer := formats.LayerAfter(formats.Segments(name), "blk", "layers", "mtp")
		if layer < 0 {
			layer = -1
		}
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, layer
	}
	switch {
	case strings.HasPrefix(name, "enc.blk.") || strings.HasPrefix(name, "enc.output_norm"):
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_TEXT_ENCODER, -1
	case strings.HasPrefix(name, "a.") || strings.HasPrefix(name, "mm.a."):
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, -1
	case strings.HasPrefix(name, "v.") || strings.HasPrefix(name, "mm.") || strings.HasPrefix(name, "resampler."):
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, -1
	case strings.HasPrefix(name, "token_embd.") || strings.HasPrefix(name, "per_layer_token_embd."):
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, -1
	case strings.HasPrefix(name, "output.") || strings.HasPrefix(name, "output_norm.") || strings.HasPrefix(name, "output_hc_"):
		return v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, -1
	}
	// A diffusion model converted to GGUF keeps the names of its checkpoint, and no language model GGUF shares them
	if kind, ok := diffusion.Any(name); ok {
		return kind, -1
	}
	return v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, -1
}

// The block count includes the prediction heads, which sit in the last blocks
func (Format) DraftFrom(p formats.Params) int32 {
	if p.Layers <= 0 {
		return -1
	}
	return int32(p.Layers - p.DraftLayers)
}

func (Format) Elements(t *v1.TensorInfo, _ *v1.RawModel) uint64 { return t.GetElements() }

// Groups by the quantization token and its suffix. Files without one use their directory, or
// default at the repository root.
func (Format) Precision(_ *v1.RawModel, group string) formats.Words {
	var w formats.Words
	q, ok := quantOf(group)
	if !ok {
		return w
	}
	token := q
	if i := strings.Index(token, "-"); i > 0 && !strings.EqualFold(token[:3], "UD-") {
		token = token[:i]
	} else if strings.HasPrefix(strings.ToUpper(token), "UD-") {
		if i := strings.Index(token[3:], "-"); i > 0 {
			token = token[:3+i]
		}
	}
	upper := strings.ToUpper(token)
	name := strings.TrimPrefix(upper, "UD-")
	w.Labels = append(w.Labels, token)
	switch {
	case strings.HasPrefix(name, "IQ") && len(name) > 2 && digit(name[2]):
		w.Bits = uint32(name[2] - '0')
	case strings.HasPrefix(name, "Q") && len(name) > 1 && digit(name[1]):
		w.Bits = uint32(name[1] - '0')
	case strings.HasPrefix(name, "TQ") && len(name) > 2 && digit(name[2]):
		w.Bits = uint32(name[2] - '0')
	case name == "MXFP4":
		w.Bits = 4
	case name == "F32":
		w.Bits = 32
	case name == "BF16":
		w.Bits = 16
		w.Notes = append(w.Notes, "bfloat16, the training format on modern GPUs")
	case name == "F16":
		w.Bits = 16
		w.Notes = append(w.Notes, "float16, the training format on older GPUs")
	}
	if strings.HasPrefix(upper, "UD-") {
		w.Notes = append(w.Notes, "Unsloth dynamic, key layers kept at higher precision")
	}
	if strings.HasPrefix(name, "IQ") {
		w.Notes = append(w.Notes, "importance-matrix quant, better quality than plain quants at the same bits")
	}
	switch {
	case strings.HasSuffix(name, "_K_XL"):
		w.Notes = append(w.Notes, "extra-large K-quant with the highest precision at this bit width")
	case strings.HasSuffix(name, "_K_L"):
		w.Notes = append(w.Notes, "large K-quant with higher precision for more sensitive layers")
	case strings.HasSuffix(name, "_K_M"):
		w.Notes = append(w.Notes, "medium K-quant, the recommended balance")
	case strings.HasSuffix(name, "_K_S"):
		w.Notes = append(w.Notes, "small K-quant, a bit smaller and a bit rougher")
	case len(name) == 4 && name[0] == 'Q' && digit(name[1]) && name[2] == '_' && (name[3] == '0' || name[3] == '1'):
		w.Notes = append(w.Notes, "older quant scheme, a K-quant at the same bits is usually better")
	}
	return w
}

// The general keys and the block count, which the descriptor shows beside the architecture
func (Format) Metadata(raw *v1.RawModel) map[string]string {
	m := raw.GetMetadata()
	arch := formats.First(m, "general.architecture")
	out := map[string]string{}
	for _, k := range []string{"general.type", "general.name", "general.basename", "general.size_label", "general.file_type", "general.quantization_version", "general.finetune", arch + ".block_count", KeyWritesAudio} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	// A diffusion model converted to GGUF keeps its checkpoint's names, which say the family and the parts it bundles
	for k, v := range diffusion.Metadata(raw) {
		out[k] = v
	}
	return out
}
