package speech

import (
	"slices"
	"testing"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// The table answers a family by its id, nothing for an id it does not hold, and the fallback under any id
func TestFamiliesByID(t *testing.T) {
	omni := Get("omnivoice")
	if omni == nil || !omni.Clones || !omni.Transcript || !omni.Designs || omni.Presets || omni.Streams || omni.Rate != 24000 || omni.MaxInput != 500 || omni.Steps != 32 {
		t.Fatalf("omnivoice %+v", omni)
	}
	omni.Sounds[0], omni.Attributes[0].Choices[0] = "changed", "changed"
	if again := Get("omnivoice"); again.Sounds[0] != "[laughter]" || again.Attributes[0].Choices[0] != "male" {
		t.Fatalf("a family handed out has lists of its own: %v %v", again.Sounds[0], again.Attributes[0].Choices)
	}
	if Get("no such family") != nil {
		t.Fatal("an id the table does not hold has no family")
	}
	other := Of("moshi")
	if other.ID != "moshi" || !other.Clones || !other.Designs || !other.Presets || other.Streams || other.Rate != 0 || other.MaxInput != 0 || other.Task != "" {
		t.Fatalf("a family of no row is tried at everything, streams nothing and names no rate: %+v", other)
	}
	if Fallback().ID != "" || Of("omnivoice").Name != "OmniVoice" {
		t.Fatal("Of answers the table's row when it has one")
	}
	if len(All()) != len(families) {
		t.Fatalf("All lists %d of %d families", len(All()), len(families))
	}
}

// A Qwen3-TTS checkpoint does one task, which every request to it names
func TestQwen3Variants(t *testing.T) {
	for id, want := range map[string]struct {
		task                     string
		clones, designs, presets bool
	}{
		"qwen3_tts_base":         {"Base", true, false, false},
		"qwen3_tts_voice_design": {"VoiceDesign", false, true, false},
		"qwen3_tts_custom_voice": {"CustomVoice", false, false, true},
		"qwen3_tts":              {"", true, true, true},
	} {
		f := Get(id)
		if f == nil || f.Task != want.task || f.Clones != want.clones || f.Designs != want.designs || f.Presets != want.presets || !f.Streams || f.Rate != 24000 {
			t.Fatalf("%s: %+v", id, f)
		}
	}
}

// What a form that makes an OmniVoice voice is given: the six things a design may say with the words for each,
// the thirteen sounds, and the clip lengths
func TestOmniVoiceProto(t *testing.T) {
	p := Get("omnivoice").Proto()
	if p.GetId() != "omnivoice" || p.GetName() != "OmniVoice" || !p.GetClones() || !p.GetDesigns() || p.GetPresets() || p.GetClipMinSeconds() != 3 || p.GetClipMaxSeconds() != 10 {
		t.Fatalf("proto %v", p)
	}
	if len(p.GetSounds()) != 13 || p.GetSounds()[0] != "[laughter]" || p.GetSounds()[12] != "[dissatisfaction-hnn]" {
		t.Fatalf("sounds %v", p.GetSounds())
	}
	choices := map[string]int{"gender": 2, "age": 5, "pitch": 5, "style": 1, "accent": 10, "dialect": 12}
	notes := map[string]string{"accent": "English text only", "dialect": "Chinese text only"}
	if len(p.GetAttributes()) != len(choices) {
		t.Fatalf("attributes %v", p.GetAttributes())
	}
	for _, a := range p.GetAttributes() {
		if len(a.GetChoices()) != choices[a.GetId()] || a.GetNote() != notes[a.GetId()] || a.GetLabel() == "" {
			t.Fatalf("attribute %v", a)
		}
	}
	accents := p.GetAttributes()[4].GetChoices()
	if !slices.Contains(accents, "british accent") || !slices.Contains(p.GetAttributes()[5].GetChoices(), "东北话") {
		t.Fatalf("the words are the ones the model takes: %v", accents)
	}
	p.Sounds[0] = "changed"
	if Get("omnivoice").Sounds[0] != "[laughter]" {
		t.Fatal("a proto's lists are its own")
	}
	var none *Family
	if none.Proto() != nil {
		t.Fatal("no family has no proto")
	}
	if fb := Fallback().Proto(); fb.GetId() != "" || !fb.GetClones() || len(fb.GetAttributes()) != 0 {
		t.Fatalf("fallback proto %v", fb)
	}
}

// A hub hit speaks by its task, by a library that publishes speech models, or by a tag naming a family
func TestHubSignals(t *testing.T) {
	for _, task := range []string{"text-to-speech", "Text-To-Audio", " audio-to-audio "} {
		if !Task(task) {
			t.Fatalf("%q answers in audio", task)
		}
	}
	for _, task := range []string{"", "automatic-speech-recognition", "audio-text-to-text", "any-to-any", "text-generation"} {
		if Task(task) {
			t.Fatalf("%q does not say the model speaks", task)
		}
	}
	for _, c := range []struct {
		library string
		tags    []string
		speaks  bool
	}{
		{"omnivoice", nil, true},
		{"qwen-tts", nil, true},
		{"voxcpm", nil, true},
		{"kokoro", nil, true},
		// Qwen3-TTS Base as the hub lists it: no task, no library, its model type as a tag
		{"", []string{"safetensors", "qwen3_tts"}, true},
		{"espnet", []string{"text-to-speech"}, true},
		{"espnet", []string{"automatic-speech-recognition"}, false},
		{"transformers", []string{"qwen2_audio", "audio-text-to-text"}, false},
		{"transformers", []string{"text-to-speech"}, false},
		{"", nil, false},
	} {
		if got := Hub(c.library, c.tags); got != c.speaks {
			t.Fatalf("Hub(%q, %v) = %v", c.library, c.tags, got)
		}
	}
}

// A part's descriptor is a component that remembers its checkpoint, a checkpoint's names its parts, and a rebuilt
// descriptor keeps either
func TestPartBookkeeping(t *testing.T) {
	part := &v1.Descriptor{Group: "audio_tokenizer", Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}
	made := AsPart(part, "default")
	if made == part || made.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || made.GetMetadata()[KeyPartOf] != "default" || part.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE {
		t.Fatalf("a part is made on a copy: %v from %v", made, part)
	}
	if AsPart(made, "default") != made || AsPart(nil, "default") != nil {
		t.Fatal("a part already made is left as it is")
	}
	checkpoint := &v1.Descriptor{Group: "default", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Metadata: map[string]string{KeyFamily: "omnivoice"}}
	told := WithParts(checkpoint, []string{"speech_tokenizer", "audio_tokenizer"})
	if told == checkpoint || !slices.Equal(PartsOf(told.GetMetadata()), []string{"audio_tokenizer", "speech_tokenizer"}) || len(PartsOf(checkpoint.GetMetadata())) != 0 {
		t.Fatalf("parts are named in order on a copy: %v", told)
	}
	if WithParts(told, []string{"audio_tokenizer", "speech_tokenizer"}) != told || WithParts(checkpoint, nil) != checkpoint {
		t.Fatal("a descriptor that already says the same is left as it is")
	}
	if cleared := WithParts(told, nil); len(PartsOf(cleared.GetMetadata())) != 0 {
		t.Fatalf("a checkpoint whose listing shows no part names none: %v", cleared)
	}
	rebuilt := &v1.Descriptor{Group: "default", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Metadata: map[string]string{KeyFamily: "omnivoice"}}
	if kept := Kept(rebuilt, told); !slices.Equal(PartsOf(kept.GetMetadata()), []string{"audio_tokenizer", "speech_tokenizer"}) {
		t.Fatalf("a rebuilt checkpoint keeps its parts: %v", kept)
	}
	again := &v1.Descriptor{Group: "audio_tokenizer", Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}
	if kept := Kept(again, made); kept.GetKind() != v1.ModelKind_MODEL_KIND_COMPONENT || kept.GetMetadata()[KeyPartOf] != "default" {
		t.Fatalf("a rebuilt part stays one: %v", kept)
	}
	plain := &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}
	if Kept(plain, &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}) != plain || Kept(plain, nil) != plain || Kept(nil, made) != nil {
		t.Fatal("any other descriptor is rebuilt as it is")
	}
}
