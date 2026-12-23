package runtimes

import (
	"slices"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Speech and transcription are kinds apart: each runtime serves the ones it says, its own first, and lists itself for
// a model of neither. A model that is both is listed by the runtimes of either
func TestSpeechAndTranscriptionAreKindsApart(t *testing.T) {
	speaks, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	for _, c := range []struct {
		rt            Runtime
		speaks, hears bool
	}{
		{Hear{}, false, true}, {VLLMOmni{}, true, false}, {AudioCpp{}, true, true}, {SGLangOmni{}, true, true}, {VLLM{}, false, true},
		{LlamaCpp{}, false, false}, {SGLang{}, false, false}, {NeMo{}, false, false}, {SDCpp{}, false, false},
	} {
		kinds := Kinds(c.rt)
		if kinds[0] != c.rt.Kind() || slices.Contains(kinds, speaks) != c.speaks || slices.Contains(kinds, hears) != c.hears {
			t.Fatalf("%s serves %v", c.rt.ID(), kinds)
		}
		if got := Describe(c.rt).GetKinds(); !slices.Equal(got, kinds) {
			t.Fatalf("%s is described as serving %v", c.rt.ID(), got)
		}
	}
	// A speech model in the transcriber's own format is none of its models
	if Loads(Hear{}, "onnx", &v1.Descriptor{FormatId: "onnx", Kind: speaks}) || Accepts(Hear{}, "onnx", speaks) {
		t.Fatal("the transcriber lists itself for a speech model")
	}
	if !Loads(Hear{}, "onnx", &v1.Descriptor{FormatId: "onnx", Kind: hears, Architecture: Hear{}.Architectures()[0]}) {
		t.Fatal("the transcriber does not list itself for a transcription model of its own")
	}
	// A transcription model is none of a speech runtime's, nor a language runtime's that transcribes nothing
	listens := &v1.Descriptor{FormatId: "safetensors", Kind: hears}
	if Loads(VLLMOmni{}, "safetensors", listens) || Loads(SGLang{}, "safetensors", listens) || !Loads(VLLM{}, "safetensors", listens) || !Loads(SGLangOmni{}, "safetensors", listens) {
		t.Fatal("a transcription model is listed by the wrong runtimes")
	}
	both := &v1.Descriptor{FormatId: "safetensors", Kind: speaks, Kinds: []v1.ModelKind{speaks, hears}}
	if !Loads(VLLMOmni{}, "safetensors", both) || !Loads(VLLM{}, "safetensors", both) || Loads(SGLang{}, "safetensors", both) {
		t.Fatal("a model that speaks and transcribes is listed by the runtimes of either kind")
	}
	r := registry(t)
	if mask := r.MaskOf([]string{"onnx"}, speaks); mask&r.Bit(Hear{}.ID()) != 0 {
		t.Fatal("the transcriber is in the mask of a speech model")
	}
	if mask := r.MaskOf([]string{"onnx"}, speaks, hears); mask&r.Bit(Hear{}.ID()) == 0 {
		t.Fatal("the transcriber is not in the mask of a model that is both")
	}
}

// audio.cpp reads what a GGUF is from the tasks of the spec in its header, and a header without one does not say
func TestAudioHeaderKinds(t *testing.T) {
	speaks, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	header := func(tasks string) map[string]string {
		return map[string]string{audioSpecKey: `{"family":"example","tasks":[` + tasks + `]}`}
	}
	for tasks, want := range map[string][]v1.ModelKind{`"tts","clone"`: {speaks}, `"design"`: {speaks}, `"asr"`: {hears}, `"tts","asr"`: {speaks, hears}, `"vad"`: nil} {
		if got := (AudioCpp{}).HeaderKinds(header(tasks)); !slices.Equal(got, want) {
			t.Fatalf("tasks %s: kinds %v, want %v", tasks, got, want)
		}
	}
	if (AudioCpp{}).HeaderKinds(nil) != nil {
		t.Fatal("a header with no spec names kinds")
	}
	// A file of the runtime's architecture is what its header says, else the runtime's own kind
	kinds := registry(t).ArchKinds()[AudioCpp{}.Architectures()[0]]
	if got := kinds(header(`"asr"`)); !slices.Equal(got, []v1.ModelKind{hears}) {
		t.Fatalf("a transcribing GGUF is %v", got)
	}
	if got := kinds(nil); !slices.Equal(got, []v1.ModelKind{speaks}) {
		t.Fatalf("a GGUF with no spec is %v", got)
	}
	if got := registry(t).ArchKinds()[Hear{}.Architectures()[0]](nil); !slices.Equal(got, []v1.ModelKind{hears}) {
		t.Fatalf("an export of the transcriber's architecture is %v", got)
	}
}

// SGLang-Omni launches a model as what it is: a speech model speaks, a transcription model transcribes, one that is
// both does both
func TestSGLangOmniServesWhatTheModelIs(t *testing.T) {
	speaks, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	for _, c := range []struct {
		name          string
		d             *v1.Descriptor
		speaks, hears bool
	}{
		{"speech", &v1.Descriptor{Kind: speaks}, true, false},
		{"transcription", &v1.Descriptor{Kind: hears}, false, true},
		{"both", &v1.Descriptor{Kind: speaks, Kinds: []v1.ModelKind{speaks, hears}}, true, true},
		{"language", &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}, false, true},
	} {
		rt := SGLangOmni{}
		if (rt.Speech(nil, c.d) != nil) != c.speaks || (rt.Transcription(nil, c.d) != nil) != c.hears {
			t.Fatalf("%s: speaks %v, transcribes %v", c.name, rt.Speech(nil, c.d) != nil, rt.Transcription(nil, c.d) != nil)
		}
		inv := &v1.RuntimeInventory{}
		if c.speaks {
			inv.Modalities = append(inv.Modalities, ModalitySpeech)
		}
		if c.hears {
			inv.Modalities = append(inv.Modalities, ModalityTranscription)
		}
		caps, _ := rt.Audio(nil, inv)
		if slices.Contains(caps, CapabilitySpeech) != c.speaks || slices.Contains(caps, CapabilityTranscription) != c.hears {
			t.Fatalf("%s: capabilities %v", c.name, caps)
		}
	}
}
