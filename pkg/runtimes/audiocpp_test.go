package runtimes

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// The spec audio.cpp 0.9.7 ships for ZONOS3, cut to what a launch reads
const zonosSpec = `{"schema_version":1,"family":"zonos3","display_name":"ZONOS3-Mini","tasks":["tts","clone"],"languages":["en","fr"],
"sources":[{"format":"gguf"}],
"capabilities":{"tts":["long_form"],"clone":["speaker_reference","long_form"]},
"options":{"request":[{"name":"seed","type":"int","required":false,"min":0},{"name":"temperature","type":"float","required":false,"min":0,"default":0.75},
{"name":"speaker_mode","type":"enum","values":["embedding","reference"],"required":false,"default":"embedding"}]},
"package_defaults":{"download":{"kind":"huggingface_snapshot","repo":"Zyphra/ZONOS3-Mini"}},
"packages":[{"id":"zonos3_mini_ptq","files":["gguf/backbone-ptq.gguf","gguf/zac-keep2.gguf","gguf/spk-encoder.gguf"]},
{"id":"zonos3_mini_ptq_raw_reference","files":["gguf/backbone-ptq.gguf","gguf/zac-keep2.gguf","gguf/spk-encoder.gguf","gguf/zac-encoder.gguf","gguf/ssl-teacher.gguf"]}]}`

// Two families published in one repository, each a file of its own
const kokoroSpec = `{"family":"kokoro_tts","display_name":"Kokoro 82M","tasks":["tts"],"package_defaults":{"download":{"repo":"audio-cpp/audio.cpp-gguf"}},
"packages":[{"files":["Kokoro-82M-GGUF/kokoro-82m-q8_0.gguf"]}]}`
const kaleSpec = `{"family":"kale_tts","display_name":"Kale","tasks":["tts"],"package_defaults":{"download":{"repo":"audio-cpp/audio.cpp-gguf"}},
"packages":[{"files":["Kale-GGUF/kale-q8_0.gguf"]}]}`

// A synthetic catalog entry for testing source-file discovery. This is not
// evidence that any audio.cpp release supports this fictional family.
const exampleSpec = `{"family":"example_tts","display_name":"Example-TTS","tasks":["tts"],"package_defaults":{"download":{"repo":"audio-cpp/audio.cpp-gguf"}},
"packages":[{"files":["Example-TTS-GGUF/example-tts-q8_0.gguf"]}],
"sources":[{"format":"gguf","roots":{"model":".","weights":"$gguf"},"files":{"config":"model:config.json"},"tensors":{"model_weights":{"source":"weights:","prefix":"model"}}},
{"format":"safetensors","roots":{"model":"."},"files":{"config":"model:config.json","tokenizer":"model:tokenizer.json"},"optional_files":{"en_lexicon":"model:frontend/en_lexicon.tsv"},
"tensors":{"model_weights":"model:model.safetensors","codec_weights":"model:codec.safetensors"}}]}`

// An install as a release unpacks: the server with its catalog beside it
func audioInstall(t *testing.T, families string) (Install, *v1.Install) {
	t.Helper()
	dir := t.TempDir()
	for name, spec := range map[string]string{"zonos3": zonosSpec, "kokoro_tts": kokoroSpec, "kale_tts": kaleSpec, "example_tts": exampleSpec} {
		file := filepath.Join(dir, audioSpecsDir, name+".json")
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(spec), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	server := filepath.Join(dir, "audiocpp_server")
	return Install{Path: server, Dir: dir}, &v1.Install{Id: "audio", Path: server, Facts: map[string]string{factAudioBackends: "cpu,vulkan", factAudioFamilies: families}}
}

// The launch of a stored group on that install
func audioLaunch(t *testing.T, model *v1.StoredModel, d *v1.Descriptor, families string, beside ...*v1.StoredModel) Launch {
	t.Helper()
	install, record := audioInstall(t, families)
	params, err := Resolve(AudioCpp{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return Launch{
		Name: "voice", Params: params, Artifacts: map[string]string{"weights_dir": model.GetPath(), "prepared_dir": t.TempDir()},
		Host: "127.0.0.1", Install: install, InstallRecord: record, Descriptor: d, Model: model, Stored: beside, Placement: v1.Placement_PLACEMENT_HOST,
	}
}

// The value a command gives a flag, empty for a flag it does not carry
func audioFlag(cmd *Command, flag string) string {
	if at := slices.Index(cmd.Args, flag); at >= 0 && at+1 < len(cmd.Args) {
		return cmd.Args[at+1]
	}
	return ""
}

// A group stored from a path of its repository
func storedAt(t *testing.T, root, repo, group, format, at string) *v1.StoredModel {
	t.Helper()
	m := storedGroup(t, root, repo, group, filepath.Base(at))
	m.FormatId = format
	m.Artifacts[0].Artifact.Path = at
	m.Artifacts[0].Artifact.Role = v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS
	return m
}

// Zyphra's own GGUF names no family in its header, and the install's catalog files its repository under zonos3:
// the launch loads the backbone as that family, at its place in the repository with its decoder beside it
func TestAudioLaunchTakesTheFamilyOfTheRepository(t *testing.T) {
	root := t.TempDir()
	backbone := storedAt(t, root, "Zyphra/ZONOS3-Mini", "backbone-ptq", "gguf", "gguf/backbone-ptq.gguf")
	decoder := storedAt(t, root, "Zyphra/ZONOS3-Mini", "zac-keep2", "gguf", "gguf/zac-keep2.gguf")
	in := audioLaunch(t, backbone, &v1.Descriptor{FormatId: "gguf", Architecture: "zonos3", Kind: v1.ModelKind_MODEL_KIND_SPEECH}, "kokoro_tts,zonos3", decoder)
	cmd, err := (AudioCpp{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(in.Artifacts["prepared_dir"], omniModelDir, "gguf")
	if audioFlag(cmd, "--family") != "zonos3" || audioFlag(cmd, "--task") != "tts" || audioFlag(cmd, "--model") != filepath.Join(dir, "backbone-ptq.gguf") {
		t.Fatalf("command %v", cmd.Args)
	}
	if _, err := os.Stat(filepath.Join(dir, "zac-keep2.gguf")); err != nil {
		t.Fatalf("the decoder sits beside the backbone: %v", err)
	}
	// What the route takes is read from the catalog's spec, the header holding none
	traits := (AudioCpp{}).Speech(cmd.Params, in.Descriptor)
	if traits == nil || !traits.Reference || !traits.Seeds || !slices.Equal(traits.Languages, []string{"en", "fr"}) || len(traits.Params) != 2 {
		t.Fatalf("traits %+v", traits)
	}
	// It lists no voices and no option that names one, so a voice's name is not its to take
	if traits.AnyVoice || len(traits.Voices) != 0 || traits.Instructions {
		t.Fatalf("traits %+v", traits)
	}
}

// A file of a repository several families are published in is the family whose package holds it
func TestAudioFamilyByThePackageHoldingTheFile(t *testing.T) {
	model := storedAt(t, t.TempDir(), "audio-cpp/audio.cpp-gguf", "kale-q8_0", "gguf", "Kale-GGUF/kale-q8_0.gguf")
	in := audioLaunch(t, model, &v1.Descriptor{FormatId: "gguf", Architecture: "audiocpp"}, "")
	cmd, err := (AudioCpp{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	if audioFlag(cmd, "--family") != "kale_tts" {
		t.Fatalf("command %v", cmd.Args)
	}
}

// What the install's catalog packs with a file is the rest of the smallest package holding it
func TestAudioBesideIsTheSmallestPackage(t *testing.T) {
	_, record := audioInstall(t, "")
	got := (AudioCpp{}).Beside(record, "Zyphra/ZONOS3-Mini", "gguf/backbone-ptq.gguf")
	if !slices.Equal(got, []string{"gguf/zac-keep2.gguf", "gguf/spk-encoder.gguf"}) {
		t.Fatalf("beside %v", got)
	}
	if got := (AudioCpp{}).Beside(record, "audio-cpp/audio.cpp-gguf", "Kale-GGUF/kale-q8_0.gguf"); got == nil || len(got) != 0 {
		t.Fatalf("a file that is its whole package loads nothing beside it: %v", got)
	}
	if (AudioCpp{}).Beside(record, "Zyphra/ZONOS3-Mini", "lm/zonos3_mini/model.pth") != nil || (AudioCpp{}).Beside(nil, "Zyphra/ZONOS3-Mini", "gguf/backbone-ptq.gguf") != nil {
		t.Fatal("a file no package holds, and a host with no install, name nothing")
	}
}

// A checkpoint in its publisher's own repository, which no package is published in, loads with the files its
// family reads from a model of its format, wherever in the repository the model sits
func TestAudioBesideIsWhatTheFamilyReads(t *testing.T) {
	_, record := audioInstall(t, "")
	got := (AudioCpp{}).Beside(record, "example/Example-TTS", "model.safetensors")
	if !slices.Equal(got, []string{"config.json", "tokenizer.json", "frontend/en_lexicon.tsv", "codec.safetensors"}) {
		t.Fatalf("beside %v", got)
	}
	got = (AudioCpp{}).Beside(record, "someone/Example-TTS", "v2/codec.safetensors")
	if !slices.Equal(got, []string{"v2/config.json", "v2/tokenizer.json", "v2/frontend/en_lexicon.tsv", "v2/model.safetensors"}) {
		t.Fatalf("beside a model below the root %v", got)
	}
	if got := (AudioCpp{}).Beside(record, "someone/Example-TTS", "example.gguf"); !slices.Equal(got, []string{"config.json"}) {
		t.Fatalf("beside a GGUF of the family %v", got)
	}
	if (AudioCpp{}).Beside(record, "someone/unlisted", "model.safetensors") != nil || (AudioCpp{}).Beside(record, "example/Example-TTS", "onnx/talker.onnx") != nil {
		t.Fatal("a repository no family is listed under, and a format the family does not load, name nothing")
	}
}

// Nothing stands between a model and the server: a checkpoint in a format the server names no loader for, of a
// family the install does not list, and a model that says nothing of itself are each handed to the server as they
// are, which answers for them
func TestAudioLaunchHandsTheServerAnyModel(t *testing.T) {
	unlisted := &v1.Descriptor{FormatId: "diffusion", Architecture: "example-tts", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Metadata: map[string]string{"model_type": "example-tts"}}
	model := storedAt(t, t.TempDir(), "example/Example-TTS", "model", "diffusion", "lm/model.pth")
	cmd, err := (AudioCpp{}).Launch(audioLaunch(t, model, unlisted, "kokoro_tts"))
	if err != nil || cmd == nil || !strings.HasSuffix(audioFlag(cmd, "--model"), "model.pth") || audioFlag(cmd, "--family") != "example_tts" {
		t.Fatalf("command %v, err %v", cmd, err)
	}
	in := audioLaunch(t, &v1.StoredModel{SourceId: "hf", Repo: "someone/empty", Group: "model", Path: "/store/someone/empty/model"}, &v1.Descriptor{}, "")
	in.Artifacts = nil
	if cmd, err = (AudioCpp{}).Launch(in); err != nil || cmd == nil || audioFlag(cmd, "--family") != "" || audioFlag(cmd, "--model") != "/store/someone/empty/model" {
		t.Fatalf("command %v, err %v", cmd, err)
	}
}
