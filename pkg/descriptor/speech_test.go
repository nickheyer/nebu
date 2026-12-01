package descriptor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/formats"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/sources"
	"github.com/nickheyer/nebu/pkg/speech"
	"github.com/nickheyer/nebu/pkg/text"
)

// Where the fixtures of published speech checkpoints are kept
const speechData = "../speech/testdata"

type fixtureBlob struct{ *bytes.Reader }

func (fixtureBlob) Close() error { return nil }

// The OmniVoice repository as the hub lists it, classified into groups, and an opener that serves the real
// configs and, for each weight file, the real header with no tensor data behind it
func omniVoice(t *testing.T, b *Builder) (*v1.Model, formats.Opener) {
	t.Helper()
	root := filepath.Join(speechData, "omnivoice")
	var listing struct {
		Repo  string `json:"repo"`
		Files []struct {
			Path string `json:"path"`
			Size uint64 `json:"size"`
		} `json:"files"`
	}
	data, err := os.ReadFile(filepath.Join(root, "listing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &listing); err != nil {
		t.Fatal(err)
	}
	m := &v1.Model{Repo: listing.Repo}
	for _, f := range listing.Files {
		m.Artifacts = append(m.Artifacts, &v1.Artifact{Path: f.Path, SizeBytes: f.Size})
	}
	b.Formats.Classify(m)
	open := func(_ context.Context, a *v1.Artifact) (sources.Blob, error) {
		if strings.HasSuffix(a.GetPath(), ".safetensors") {
			header, err := os.ReadFile(filepath.Join(root, a.GetPath()+".header.json"))
			if err != nil {
				return nil, err
			}
			var buf bytes.Buffer
			binary.Write(&buf, binary.LittleEndian, uint64(len(header)))
			buf.Write(header)
			return fixtureBlob{bytes.NewReader(buf.Bytes())}, nil
		}
		body, err := os.ReadFile(filepath.Join(root, a.GetPath()))
		if err != nil {
			return nil, err
		}
		return fixtureBlob{bytes.NewReader(body)}, nil
	}
	return m, open
}

// OmniVoice's own files make one speech model and one component: the checkpoint is speech by its config though
// every weight in it is a language model's, and the codec in its subdirectory is a part no runtime serves alone
func TestOmniVoiceIsASpeechModelAndACodec(t *testing.T) {
	b := builder(t)
	m, open := omniVoice(t, b)
	groups := b.Formats.Groups(m)
	if len(groups) != 2 {
		t.Fatalf("the repository holds two weight groups, got %d", len(groups))
	}
	built := map[string]*v1.Descriptor{}
	for _, g := range groups {
		raw, err := b.Formats.Get(g.FormatID).Read(context.Background(), open, g)
		if err != nil {
			t.Fatalf("%s: %v", g.Name, err)
		}
		d, err := b.Build(raw)
		if err != nil {
			t.Fatalf("%s: %v", g.Name, err)
		}
		built[g.Name] = d
	}
	voice := built["default"]
	if voice.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH || voice.GetArchitecture() != "OmniVoice" || voice.GetFormatId() != "safetensors" {
		t.Fatalf("checkpoint kind %s architecture %q", voice.GetKind(), voice.GetArchitecture())
	}
	meta := voice.GetMetadata()
	if speech.FamilyOf(meta) != "omnivoice" || speech.RateOf(meta) != 24000 || meta["model_type"] != "omnivoice" || meta[speech.KeyCodec] != "" || meta[RevisionKey] != "4" || !Current(voice) {
		t.Fatalf("checkpoint metadata %v", meta)
	}
	// The language model that writes the audio tokens sits under llm_config, which the params are read through
	if p := formats.ParamsOf(voice.GetParams()); p.Layers != 28 || p.Embedding != 1024 || p.Heads != 16 || p.Vocab != 151676 {
		t.Fatalf("checkpoint params %+v", p)
	}
	if voice.GetTotalBytes() != 2450309184 {
		t.Fatalf("checkpoint weights %d", voice.GetTotalBytes())
	}
	codec := built["audio_tokenizer"]
	if codec.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || codec.GetMetadata()[speech.KeyCodec] != "true" || speech.FamilyOf(codec.GetMetadata()) != "" || codec.GetTotalBytes() != 805602212 {
		t.Fatalf("codec kind %s metadata %v bytes %d", codec.GetKind(), codec.GetMetadata(), codec.GetTotalBytes())
	}
}

// A published config of a model that only listens, with weights named as its checkpoint names them
func listener(t *testing.T, file string, tensors ...string) *v1.RawModel {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(speechData, "configs", file))
	if err != nil {
		t.Fatal(err)
	}
	raw := &v1.RawModel{FormatId: "safetensors", Group: "default", Metadata: map[string]string{}}
	if err := text.FlattenJSON(data, "", raw.Metadata); err != nil {
		t.Fatal(err)
	}
	for _, name := range tensors {
		raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: name, Dtype: "F16", Shape: []uint64{8, 8}, Bytes: 128, Elements: 64})
	}
	return raw
}

// A language model with an audio tower stays a language model: it hears and answers in text, and vLLM serves it
func TestAudioTowersStayLanguageModels(t *testing.T) {
	b := builder(t)
	for _, c := range []struct {
		file    string
		tensors []string
	}{
		{"qwen2_audio.json", []string{"audio_tower.layers.0.self_attn.q_proj.weight", "multi_modal_projector.linear.weight", "language_model.model.layers.0.self_attn.q_proj.weight", "language_model.model.embed_tokens.weight", "language_model.lm_head.weight"}},
		{"gemma3n.json", []string{"model.audio_tower.conformer.0.attention.attn.q_proj.weight", "model.vision_tower.timm_model.conv_stem.conv.weight", "model.language_model.layers.0.self_attn.q_proj.weight", "model.language_model.embed_tokens.weight"}},
		{"voxtral.json", []string{"audio_tower.layers.0.self_attn.q_proj.weight", "language_model.model.layers.0.self_attn.q_proj.weight"}},
		{"whisper.json", []string{"model.encoder.layers.0.self_attn.q_proj.weight", "model.decoder.layers.0.self_attn.q_proj.weight"}},
		{"kyutai_stt.json", []string{"model.layers.0.self_attn.q_proj.weight", "codec_model.encoder.layers.0.conv.weight"}},
	} {
		d, err := b.Build(listener(t, c.file, c.tensors...))
		if err != nil {
			t.Fatalf("%s: %v", c.file, err)
		}
		if d.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE || speech.FamilyOf(d.GetMetadata()) != "" || d.GetMetadata()[speech.KeyCodec] != "" {
			t.Fatalf("%s: kind %s metadata %v", c.file, d.GetKind(), d.GetMetadata())
		}
	}
	// The first two do carry audio weights, which is what a rule on tensors alone would have taken for speech
	d, err := b.Build(listener(t, "qwen2_audio.json", "audio_tower.layers.0.self_attn.q_proj.weight", "language_model.model.layers.0.self_attn.q_proj.weight"))
	if err != nil {
		t.Fatal(err)
	}
	heard := false
	for _, g := range d.GetGroups() {
		heard = heard || g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO
	}
	if !heard {
		t.Fatalf("the audio tower is counted as audio weights: %v", d.GetGroups())
	}
}

// Checkpoints of other speech families and omni models that talk are speech by their published configs
func TestSpeechCheckpointsByTheirConfigs(t *testing.T) {
	b := builder(t)
	for file, want := range map[string]string{
		"qwen3_tts_custom_voice.json": "qwen3_tts_custom_voice",
		"qwen3_tts_base.json":         "qwen3_tts_base",
		"higgs_audio_v2.json":         "higgs_audio",
		"voxcpm2.json":                "voxcpm2",
		"qwen2_5_omni.json":           "qwen2_5_omni",
		"qwen3_omni_moe.json":         "qwen3_omni_moe",
	} {
		d, err := b.Build(listener(t, file, "talker.model.layers.0.self_attn.q_proj.weight", "thinker.model.layers.0.self_attn.q_proj.weight"))
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH || speech.FamilyOf(d.GetMetadata()) != want {
			t.Fatalf("%s: kind %s family %q", file, d.GetKind(), speech.FamilyOf(d.GetMetadata()))
		}
	}
	d, err := b.Build(listener(t, "qwen3_tts_tokenizer.json", "decoder.layers.0.conv.weight"))
	if err != nil {
		t.Fatal(err)
	}
	if d.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT {
		t.Fatalf("a speech tokenizer alone is a component, got %s", d.GetKind())
	}
}
