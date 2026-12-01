package inspect

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/blueprint"
	"github.com/nickheyer/nebu/pkg/formats"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
)

// The k2-fsa/OmniVoice repository as the hub lists it: its real configs, and for each weight file its real header,
// which the fake hub sizes at what the header declares. The files no loader reads hold a line of text
func omniVoiceRepo(t *testing.T) map[string][]byte {
	t.Helper()
	root := filepath.Join("..", "..", "pkg", "speech", "testdata", "omnivoice")
	var listing struct {
		Files []struct {
			Path string `json:"path"`
			Size int    `json:"size"`
		} `json:"files"`
	}
	data, err := os.ReadFile(filepath.Join(root, "listing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &listing); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range listing.Files {
		switch {
		case strings.HasSuffix(f.Path, ".safetensors"):
			header, err := os.ReadFile(filepath.Join(root, f.Path+".header.json"))
			if err != nil {
				t.Fatal(err)
			}
			body := make([]byte, 8, 8+len(header))
			binary.LittleEndian.PutUint64(body, uint64(len(header)))
			files[f.Path] = append(body, header...)
			if got := declared(files[f.Path]); got != f.Size {
				t.Fatalf("%s: the header declares %d bytes and the hub lists %d", f.Path, got, f.Size)
			}
		case strings.HasSuffix(f.Path, "config.json"):
			if files[f.Path], err = os.ReadFile(filepath.Join(root, f.Path)); err != nil {
				t.Fatal(err)
			}
		default:
			files[f.Path] = []byte("a file of " + f.Path + "\n")
		}
	}
	return files
}

// OmniVoice's repository is one speech model with one part: the checkpoint at its root, and the codec in
// audio_tokenizer, which is a component by where it sits and comes with a pull of the checkpoint
func TestSpeechCheckpointHasItsSubdirectoriesForParts(t *testing.T) {
	ctx := context.Background()
	srv := hub(t, map[string]map[string][]byte{"k2-fsa/OmniVoice": omniVoiceRepo(t)})
	i := hubInspector(t, srv, nil)
	src, model, err := i.Resolve(ctx, "hf", "k2-fsa/OmniVoice", "")
	if err != nil {
		t.Fatal(err)
	}
	groups := i.Formats.Groups(model)
	if len(groups) != 2 {
		t.Fatalf("two weight groups, got %d", len(groups))
	}
	kinds := map[string]v1.ModelKind{}
	described := map[string]*v1.Descriptor{}
	for _, g := range groups {
		d, err := i.Describe(ctx, src, model, g)
		if err != nil {
			t.Fatalf("%s: %v", g.Name, err)
		}
		kinds[g.Name], described[g.Name] = d.GetKind(), d
	}
	if kinds["default"] != v1.ModelKind_MODEL_KIND_SPEECH || kinds["audio_tokenizer"] != v1.ModelKind_MODEL_KIND_COMPONENT {
		t.Fatalf("one speech model and one component, got %v", kinds)
	}
	voice, codec := described["default"], described["audio_tokenizer"]
	if speech.FamilyOf(voice.GetMetadata()) != "omnivoice" || speech.RateOf(voice.GetMetadata()) != 24000 || !slices.Equal(speech.PartsOf(voice.GetMetadata()), []string{"audio_tokenizer"}) {
		t.Fatalf("the checkpoint is told its family, its rate and where its part sits: %v", voice.GetMetadata())
	}
	if codec.GetMetadata()[speech.KeyPartOf] != "default" {
		t.Fatalf("the part remembers its checkpoint: %v", codec.GetMetadata())
	}
	plan, err := i.PartsOf(ctx, "hf", "k2-fsa/OmniVoice", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Family == nil || plan.Family.ID != blueprint.Speech || plan.Unfilled() != nil {
		t.Fatalf("plan family %+v unfilled %v", plan.Family, plan.Unfilled())
	}
	picks := byslot(plan)
	if !picks[blueprint.SlotWeights].Bundled || !picks[blueprint.SlotConfig].Bundled || !picks[blueprint.SlotTokenizer].Bundled {
		t.Fatalf("the checkpoint's own files are in its group: %+v", picks)
	}
	pulls := plan.Pulls()
	if len(pulls) != 1 {
		t.Fatalf("one part to pull, got %d", len(pulls))
	}
	part := pulls[0]
	// The weights and the two configs beside them, and none of the files no loader reads
	want := uint64(805665628 + 2531 + 206)
	if part.Fill.Slot != blueprint.SlotPart || part.Fill.Name != "audio_tokenizer" || !part.Fill.Required || part.Subfolder != "audio_tokenizer" || part.Group.Name != "audio_tokenizer" || part.Files != nil || part.Bytes() != want {
		t.Fatalf("part %+v bytes %d", part.Fill, part.Bytes())
	}
	if part.Descriptor.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || part.Descriptor.GetMetadata()[speech.KeyPartOf] != "default" {
		t.Fatalf("the part lands as a component of its checkpoint: %v", part.Descriptor.GetMetadata())
	}
	proto := plan.Proto()
	var listed *v1.Part
	for _, p := range proto.GetParts() {
		if p.GetSlot() == blueprint.SlotPart {
			listed = p
		}
	}
	if listed == nil || listed.GetBundled() || listed.GetStored() || listed.GetSubfolder() != "audio_tokenizer" || listed.GetRepo() != "k2-fsa/OmniVoice" || listed.GetGroup() != "audio_tokenizer" || listed.GetSizeBytes() != want || !listed.GetRequired() || proto.GetPullBytes() != want {
		t.Fatalf("the part as the API lists it: %v, pull %d", listed, proto.GetPullBytes())
	}
	// The part alone is a component and plans no parts of its own
	alone, err := i.PartsOf(ctx, "hf", "k2-fsa/OmniVoice", "", "audio_tokenizer")
	if err != nil {
		t.Fatal(err)
	}
	if alone.Family != nil || len(alone.Picks) != 0 {
		t.Fatalf("a part has no blueprint: %+v", alone)
	}
}

// A part the store already holds is named as stored and pulled no more
func TestSpeechPartStoredIsNotPulledAgain(t *testing.T) {
	held := &v1.StoredModel{SourceId: "hf", Repo: "k2-fsa/OmniVoice", Group: "audio_tokenizer", FormatId: "safetensors", Bytes: 805668365,
		Descriptor_: &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_COMPONENT, Metadata: map[string]string{speech.KeyPartOf: "default"}}}
	srv := hub(t, map[string]map[string][]byte{"k2-fsa/OmniVoice": omniVoiceRepo(t)})
	i := hubInspector(t, srv, func() ([]*v1.StoredModel, error) { return []*v1.StoredModel{held}, nil })
	plan, err := i.PartsOf(context.Background(), "hf", "k2-fsa/OmniVoice", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Pulls()) != 0 || plan.Bytes() != 0 {
		t.Fatalf("nothing is left to pull: %d parts, %d bytes", len(plan.Pulls()), plan.Bytes())
	}
	part := byslot(plan)[blueprint.SlotPart]
	if part.Stored != held || part.Subfolder != "audio_tokenizer" {
		t.Fatalf("the stored part fills the slot: %+v", part)
	}
	if p := part.Proto(); !p.GetStored() || p.GetBundled() || p.GetSubfolder() != "audio_tokenizer" || p.GetSizeBytes() != 805668365 {
		t.Fatalf("stored part as the API lists it: %v", p)
	}
}

// A plan made before a pull counts the parts the listing shows at the size of their weights, and a part already
// stored stands for itself
func TestListedPartsStandInUntilStored(t *testing.T) {
	ctx := context.Background()
	srv := hub(t, map[string]map[string][]byte{"k2-fsa/OmniVoice": omniVoiceRepo(t)})
	i := hubInspector(t, srv, nil)
	src, model, err := i.Resolve(ctx, "hf", "k2-fsa/OmniVoice", "")
	if err != nil {
		t.Fatal(err)
	}
	groups := i.Formats.Groups(model)
	own, err := formats.FindGroup(groups, "default")
	if err != nil {
		t.Fatal(err)
	}
	d, err := i.Describe(ctx, src, model, own)
	if err != nil {
		t.Fatal(err)
	}
	other := &v1.StoredModel{SourceId: "hf", Repo: "someone/else", Group: "default"}
	beside := withListedParts([]*v1.StoredModel{other}, model, groups, own, d)
	if len(beside) != 2 || beside[0] != other || beside[1].GetGroup() != "audio_tokenizer" || beside[1].GetRepo() != "k2-fsa/OmniVoice" || beside[1].GetBytes() != 805665628 {
		t.Fatalf("the listed part stands in at its weights' size: %v", beside)
	}
	held := &v1.StoredModel{SourceId: "hf", Repo: "k2-fsa/OmniVoice", Group: "audio_tokenizer", Bytes: 7}
	if kept := withListedParts([]*v1.StoredModel{held}, model, groups, own, d); len(kept) != 1 || kept[0] != held {
		t.Fatalf("a stored part is not doubled: %v", kept)
	}
	part, err := formats.FindGroup(groups, "audio_tokenizer")
	if err != nil {
		t.Fatal(err)
	}
	pd, err := i.Describe(ctx, src, model, part)
	if err != nil {
		t.Fatal(err)
	}
	if same := withListedParts([]*v1.StoredModel{other}, model, groups, part, pd); len(same) != 1 {
		t.Fatalf("only a speech checkpoint has listed parts: %v", same)
	}
}

// A weight group in a subdirectory of a language model is no part of anything: the rule is a speech checkpoint's
func TestSubdirectoryOfALanguageModelIsNoPart(t *testing.T) {
	ctx := context.Background()
	srv := hub(t, map[string]map[string][]byte{
		"someone/tiny": {
			"model.safetensors":            safetensors(tensor{"model.embed_tokens.weight", "F16", []uint64{100, 8}}, tensor{"model.layers.0.self_attn.q_proj.weight", "F16", []uint64{8, 8}}, tensor{"audio_tower.layers.0.self_attn.q_proj.weight", "F16", []uint64{8, 8}}),
			"config.json":                  []byte(`{"architectures":["Qwen2AudioForConditionalGeneration"],"model_type":"qwen2_audio","audio_config":{"model_type":"qwen2_audio_encoder"},"text_config":{"num_hidden_layers":1,"hidden_size":8,"num_attention_heads":1,"max_position_embeddings":16,"vocab_size":100}}`),
			"extra/model.safetensors":      safetensors(tensor{"model.layers.0.self_attn.q_proj.weight", "F16", []uint64{8, 8}}),
			"extra/config.json":            []byte(`{"architectures":["LlamaForCausalLM"],"num_hidden_layers":1,"hidden_size":8,"num_attention_heads":1,"max_position_embeddings":16,"vocab_size":100}`),
			"tokenizer.json":               []byte(`{}`),
			"extra/tokenizer.json":         []byte(`{}`),
			"extra/generation_config.json": []byte(`{}`),
		},
	})
	i := hubInspector(t, srv, nil)
	src, model, err := i.Resolve(ctx, "hf", "someone/tiny", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range i.Formats.Groups(model) {
		d, err := i.Describe(ctx, src, model, g)
		if err != nil {
			t.Fatalf("%s: %v", g.Name, err)
		}
		if d.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE || d.GetMetadata()[speech.KeyPartOf] != "" || d.GetMetadata()[speech.KeyParts] != "" {
			t.Fatalf("%s: kind %s metadata %v", g.Name, d.GetKind(), d.GetMetadata())
		}
	}
	plan, err := i.PartsOf(ctx, "hf", "someone/tiny", "", "default")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Family == nil || plan.Family.ID != blueprint.Language || len(plan.Pulls()) != 0 {
		t.Fatalf("a language model with an audio tower plans as a language model: %+v", plan.Family)
	}
	// Two weight groups of a language model are two models, and a request must say which it means
	if _, err := i.Group(ctx, src, model, ""); !errors.Is(err, formats.ErrUnknownGroup) || !strings.Contains(err.Error(), "choose one of default, extra") {
		t.Fatalf("an unnamed group of a language repository: %v", err)
	}
	if _, err := i.PartsOf(ctx, "hf", "someone/tiny", "", ""); !errors.Is(err, formats.ErrUnknownGroup) {
		t.Fatalf("parts of an unnamed group: %v", err)
	}
}

// A speech checkpoint and its parts are one model: a request that names no group means the checkpoint, where the
// same request of any other repository with several groups must name one
func TestUnnamedGroupOfASpeechRepositoryIsItsCheckpoint(t *testing.T) {
	ctx := context.Background()
	srv := hub(t, map[string]map[string][]byte{"k2-fsa/OmniVoice": omniVoiceRepo(t)})
	i := hubInspector(t, srv, nil)
	src, model, err := i.Resolve(ctx, "hf", "k2-fsa/OmniVoice", "")
	if err != nil {
		t.Fatal(err)
	}
	g, err := i.Group(ctx, src, model, "")
	if err != nil || g.Name != "default" {
		t.Fatalf("group %v err %v", g, err)
	}
	if part, err := i.Group(ctx, src, model, "audio_tokenizer"); err != nil || part.Name != "audio_tokenizer" {
		t.Fatalf("a part is still found by its name: %v %v", part, err)
	}
	if _, err := i.Group(ctx, src, model, "nope"); !errors.Is(err, formats.ErrUnknownGroup) {
		t.Fatalf("a group the repository lacks: %v", err)
	}
	plan, err := i.PartsOf(ctx, "hf", "k2-fsa/OmniVoice", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Family == nil || plan.Family.ID != blueprint.Speech || len(plan.Pulls()) != 1 {
		t.Fatalf("the parts of the repository are the checkpoint's: %+v", plan.Family)
	}
	// An estimate that names no group finds its group the same way
	if _, _, eg, err := i.remote(ctx, &v1.EstimateRequest{SourceId: "hf", Repo: "k2-fsa/OmniVoice", RuntimeId: "vllm-omni"}); err != nil || eg.Name != "default" {
		t.Fatalf("an estimate naming no group plans the checkpoint: %v %v", eg, err)
	}
}
