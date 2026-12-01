package pull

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

	"github.com/nickheyer/nebu/pkg/formats"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
)

// A whole safetensors file of float16 tensors, 64 values each, zero filled
func weights(t *testing.T, names ...string) []byte {
	t.Helper()
	header := map[string]any{}
	var off uint64
	for _, name := range names {
		header[name] = map[string]any{"dtype": "F16", "shape": []uint64{8, 8}, "data_offsets": []uint64{off, off + 128}}
		off += 128
	}
	js, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 8, 8+len(js)+int(off))
	binary.LittleEndian.PutUint64(out, uint64(len(js)))
	out = append(out, js...)
	return append(out, make([]byte, off)...)
}

// A repository laid out as k2-fsa/OmniVoice is, with its published configs and weights small enough to pull
func omniVoiceMirror(t *testing.T) map[string][]byte {
	t.Helper()
	root := filepath.Join("..", "..", "pkg", "speech", "testdata", "omnivoice")
	read := func(name string) []byte {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	return map[string][]byte{
		"config.json":                              read("config.json"),
		"tokenizer_config.json":                    read("tokenizer_config.json"),
		"tokenizer.json":                           []byte(`{}`),
		"chat_template.jinja":                      []byte("{{ messages }}"),
		"model.safetensors":                        weights(t, "llm.embed_tokens.weight", "llm.layers.0.self_attn.q_proj.weight", "audio_embeddings.weight", "audio_heads.weight"),
		"audio_tokenizer/config.json":              read("audio_tokenizer/config.json"),
		"audio_tokenizer/preprocessor_config.json": read("audio_tokenizer/preprocessor_config.json"),
		"audio_tokenizer/model.safetensors":        weights(t, "acoustic_decoder.conv1.weight", "quantizer.quantizers.0.codebook.embed"),
		"audio_tokenizer/README.md":                []byte("# codec"),
		"README.md":                                []byte("# OmniVoice"),
	}
}

// A pull of a speech checkpoint brings the part in its subdirectory with it, each as a group of its own: the
// checkpoint a speech model the speech runtime serves, the part a component no runtime serves alone
func TestPullBringsASpeechCheckpointsParts(t *testing.T) {
	ctx := context.Background()
	files := omniVoiceMirror(t)
	site := newMirror(t, "k2-fsa/OmniVoice", files)
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "k2-fsa/OmniVoice", Group: "default"})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetTitle() != "pull k2-fsa/OmniVoice default and 1 part" || done.GetLabels()["parts"] != "1" {
		t.Fatalf("task %q %v", done.GetTitle(), done.GetLabels())
	}
	voice, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", "default")
	if err != nil {
		t.Fatal(err)
	}
	d := voice.GetDescriptor_()
	if d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH || speech.FamilyOf(d.GetMetadata()) != "omnivoice" || !slices.Equal(speech.PartsOf(d.GetMetadata()), []string{"audio_tokenizer"}) {
		t.Fatalf("checkpoint kind %s metadata %v", d.GetKind(), d.GetMetadata())
	}
	omni, err := p.Inspector.Runtimes.Get("vllm-omni")
	if err != nil {
		t.Fatal(err)
	}
	if mask := p.Inspector.Runtimes.Mask("safetensors", v1.ModelKind_MODEL_KIND_SPEECH); voice.GetRuntimes() != mask || mask == 0 || !runtimes.Accepts(omni, "safetensors", v1.ModelKind_MODEL_KIND_SPEECH) {
		t.Fatalf("the checkpoint runs on the speech runtime: mask %b, want %b", voice.GetRuntimes(), mask)
	}
	held := map[string]bool{}
	for _, sa := range voice.GetArtifacts() {
		held[sa.GetArtifact().GetPath()] = true
	}
	for _, want := range []string{"model.safetensors", "config.json", "tokenizer.json", "tokenizer_config.json", "chat_template.jinja"} {
		if !held[want] {
			t.Fatalf("the checkpoint holds %s: %v", want, held)
		}
	}
	if held["audio_tokenizer/model.safetensors"] || held["README.md"] {
		t.Fatalf("the checkpoint's group holds its own files alone: %v", held)
	}
	part, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", "audio_tokenizer")
	if err != nil {
		t.Fatalf("the part landed beside it: %v", err)
	}
	pd := part.GetDescriptor_()
	if pd.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || pd.GetMetadata()[speech.KeyPartOf] != "default" || part.GetRuntimes() != 0 {
		t.Fatalf("part kind %s metadata %v runtimes %b", pd.GetKind(), pd.GetMetadata(), part.GetRuntimes())
	}
	var names []string
	for _, sa := range part.GetArtifacts() {
		// The part's files sit at the root of its own group, where a launch links them under its subdirectory
		rel, err := filepath.Rel(part.GetPath(), sa.GetPath())
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, rel)
		if !p.Store.HasBlob(sa.GetDigest()) {
			t.Fatalf("%s is not in the store", sa.GetArtifact().GetPath())
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"config.json", "model.safetensors", "preprocessor_config.json"}) {
		t.Fatalf("the part holds its weights and configs: %v", names)
	}
	if p.Store.HasBlob(digestOf(files["audio_tokenizer/README.md"])) {
		t.Fatal("a file no loader reads does not land")
	}
}

// A pull that names no group of a speech repository means its checkpoint, and brings the part as one naming it does
func TestPullOfASpeechRepositoryNamesItsCheckpoint(t *testing.T) {
	ctx := context.Background()
	site := newMirror(t, "k2-fsa/OmniVoice", omniVoiceMirror(t))
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "k2-fsa/OmniVoice"})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetTitle() != "pull k2-fsa/OmniVoice default and 1 part" {
		t.Fatalf("task %q", done.GetTitle())
	}
	for _, group := range []string{"default", "audio_tokenizer"} {
		if _, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", group); err != nil {
			t.Fatalf("%s: %v", group, err)
		}
	}
}

// Members holding a speech checkpoint with its part hold one model: a pull naming no group takes the checkpoint,
// where two groups of anything else must be named
func TestMeshHoldersNameTheSpeechCheckpoint(t *testing.T) {
	ctx := context.Background()
	a := newMember(t, "a")
	a.hold(t, "hf", "k2-fsa/OmniVoice", "default", map[string][]byte{"model.safetensors": fixture(40)}, &v1.Descriptor{FormatId: "safetensors", Group: "default", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Metadata: map[string]string{speech.KeyFamily: "omnivoice", speech.KeyParts: "audio_tokenizer"}})
	a.hold(t, "hf", "k2-fsa/OmniVoice", "audio_tokenizer", map[string][]byte{"audio_tokenizer/model.safetensors": fixture(48)}, &v1.Descriptor{FormatId: "safetensors", Group: "audio_tokenizer", Kind: v1.ModelKind_MODEL_KIND_COMPONENT, Metadata: map[string]string{speech.KeyPartOf: "default"}})
	p := testPuller(t, ctx, nil)
	p.Mesh = &fakeMesh{members: []*member{a}}
	named, holders, err := p.meshHolders(ctx, &v1.PullRequest{Repo: "k2-fsa/OmniVoice"})
	if err != nil || len(holders) != 1 || named.GetGroup() != "default" || named.GetSourceId() != "hf" {
		t.Fatalf("named %v holders %d err %v", named, len(holders), err)
	}
	if named, _, err = p.meshHolders(ctx, &v1.PullRequest{Repo: "k2-fsa/OmniVoice", Group: "audio_tokenizer"}); err != nil || named.GetGroup() != "audio_tokenizer" {
		t.Fatalf("a part named is the part taken: %v %v", named, err)
	}
	// The same layout of a language model is two models
	a.hold(t, "hf", "org/model", "default", map[string][]byte{"model.safetensors": fixture(40)}, llamaDescriptor("default"))
	a.hold(t, "hf", "org/model", "extra", map[string][]byte{"extra/model.safetensors": fixture(48)}, llamaDescriptor("extra"))
	if _, _, err := p.meshHolders(ctx, &v1.PullRequest{Repo: "org/model"}); !errors.Is(err, formats.ErrUnknownGroup) || !strings.Contains(err.Error(), "hf default, hf extra") {
		t.Fatalf("two groups of a language model must be named: %v", err)
	}
}

// Pulled alone, the checkpoint lands without its part, and still says which part it loads
func TestPullAloneLeavesASpeechCheckpointsParts(t *testing.T) {
	ctx := context.Background()
	site := newMirror(t, "k2-fsa/OmniVoice", omniVoiceMirror(t))
	p := testPuller(t, ctx, []*v1.Source{{Id: "mirror", Kind: v1.SourceKind_SOURCE_KIND_MIRROR, Config: map[string]string{"endpoint": site.srv.URL}}})
	task, err := p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "k2-fsa/OmniVoice", Group: "default", Alone: true})
	done, logs := finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	if done.GetTitle() != "pull k2-fsa/OmniVoice default" {
		t.Fatalf("task %q", done.GetTitle())
	}
	voice, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", "default")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(speech.PartsOf(voice.GetDescriptor_().GetMetadata()), []string{"audio_tokenizer"}) {
		t.Fatalf("the checkpoint names the part a launch will ask for: %v", voice.GetDescriptor_().GetMetadata())
	}
	if _, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", "audio_tokenizer"); err == nil {
		t.Fatal("a pull alone brings no part")
	}
	// The part pulled by itself afterwards lands as the component of the checkpoint it is
	task, err = p.Pull(ctx, &v1.PullRequest{SourceId: "mirror", Repo: "k2-fsa/OmniVoice", Group: "audio_tokenizer", Alone: true})
	done, logs = finish(t, ctx, p, task, err)
	if done.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("%s\n%s", done.GetError(), strings.Join(logs, "\n"))
	}
	part, err := p.Store.ReadManifest("mirror", "k2-fsa/OmniVoice", "audio_tokenizer")
	if err != nil {
		t.Fatal(err)
	}
	if part.GetDescriptor_().GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || part.GetDescriptor_().GetMetadata()[speech.KeyPartOf] != "default" || part.GetRuntimes() != 0 {
		t.Fatalf("part %v", part.GetDescriptor_())
	}
}
