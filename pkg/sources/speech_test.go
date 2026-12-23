package sources

import (
	"slices"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Search hits as the hub lists the models named: a model that answers in audio is speech by its task, its library
// or a tag naming its family, one filed as transcribing is a transcription model, and one that hears as it chats
// stays a language model
func TestKindOfSpeechHits(t *testing.T) {
	for _, c := range []struct {
		name string
		hit  *v1.SearchHit
		want v1.ModelKind
	}{
		{"k2-fsa/OmniVoice", &v1.SearchHit{Task: "text-to-speech", Library: "omnivoice", Tags: []string{"omnivoice", "safetensors", "voice-cloning", "text-to-speech"}}, v1.ModelKind_MODEL_KIND_SPEECH},
		{"Qwen3-TTS CustomVoice", &v1.SearchHit{Task: "text-to-speech", Tags: []string{"safetensors", "qwen3_tts", "text-to-speech"}}, v1.ModelKind_MODEL_KIND_SPEECH},
		// Listed with no task and no library, its model type the only word of what it is
		{"openbmb/VoxCPM2", &v1.SearchHit{Task: "text-to-speech", Library: "voxcpm", Tags: []string{"voxcpm", "safetensors"}}, v1.ModelKind_MODEL_KIND_SPEECH},
		{"hexgrad/Kokoro-82M", &v1.SearchHit{Task: "text-to-speech"}, v1.ModelKind_MODEL_KIND_SPEECH},
		// An omni model filed under any-to-any and tagged with what it answers in
		{"Qwen3-Omni", &v1.SearchHit{Task: "any-to-any", Library: "transformers", Tags: []string{"transformers", "qwen3_omni_moe", "text-to-audio", "any-to-any"}}, v1.ModelKind_MODEL_KIND_SPEECH},
		// The same family's elder says nothing of talking in its listing, so the search cannot know and its config will
		{"Qwen2.5-Omni", &v1.SearchHit{Task: "any-to-any", Library: "transformers", Tags: []string{"transformers", "qwen2_5_omni", "multimodal", "any-to-any"}}, v1.ModelKind_MODEL_KIND_LANGUAGE},
		{"Qwen2-Audio", &v1.SearchHit{Task: "audio-text-to-text", Library: "transformers", Tags: []string{"transformers", "qwen2_audio", "audio", "audio-text-to-text"}}, v1.ModelKind_MODEL_KIND_LANGUAGE},
		{"Whisper", &v1.SearchHit{Task: "automatic-speech-recognition", Library: "transformers", Tags: []string{"transformers", "whisper", "audio"}}, v1.ModelKind_MODEL_KIND_TRANSCRIPTION},
		{"a transcriber listed with no task", &v1.SearchHit{Tags: []string{"onnx", "automatic-speech-recognition"}}, v1.ModelKind_MODEL_KIND_TRANSCRIPTION},
		{"Gemma 3n", &v1.SearchHit{Task: "image-text-to-text", Library: "transformers", Tags: []string{"gemma3n", "conversational"}}, v1.ModelKind_MODEL_KIND_LANGUAGE},
		{"a text model tagged text-to-speech", &v1.SearchHit{Task: "text-generation", Library: "transformers", Tags: []string{"text-to-speech"}}, v1.ModelKind_MODEL_KIND_LANGUAGE},
		{"a diffusion model", &v1.SearchHit{Task: "text-to-image", Tags: []string{"text-to-audio"}}, v1.ModelKind_MODEL_KIND_DIFFUSION},
	} {
		if got := Kind(c.hit); got != c.want {
			t.Fatalf("%s: kind %s, want %s", c.name, got, c.want)
		}
	}
}

// Speech and transcription are kinds apart: a hit is both only where its listing files it under both
func TestHitKindsKeepSpeechAndTranscriptionApart(t *testing.T) {
	speech, hears := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION
	for _, c := range []struct {
		name string
		hit  *v1.SearchHit
		want []v1.ModelKind
	}{
		{"speaks", &v1.SearchHit{Task: "text-to-speech", Tags: []string{"text-to-speech"}}, []v1.ModelKind{speech}},
		{"transcribes", &v1.SearchHit{Task: "automatic-speech-recognition", Tags: []string{"audio"}}, []v1.ModelKind{hears}},
		{"speaks and transcribes", &v1.SearchHit{Task: "text-to-speech", Tags: []string{"text-to-speech", "automatic-speech-recognition"}}, []v1.ModelKind{speech, hears}},
		{"transcribes and speaks", &v1.SearchHit{Task: "automatic-speech-recognition", Tags: []string{"text-to-speech"}}, []v1.ModelKind{hears, speech}},
		{"a text model tagged with both", &v1.SearchHit{Task: "text-generation", Tags: []string{"text-to-speech", "automatic-speech-recognition"}}, []v1.ModelKind{v1.ModelKind_MODEL_KIND_LANGUAGE}},
	} {
		if got := HitKinds(c.hit); !slices.Equal(got, c.want) {
			t.Fatalf("%s: kinds %v, want %v", c.name, got, c.want)
		}
	}
	if !slices.Equal(KindTasks(hears), []string{"automatic-speech-recognition"}) {
		t.Fatalf("transcription is asked of a catalog by %v", KindTasks(hears))
	}
}

// The kind facet takes speech by name, and names it the way the column shows it
func TestKindFacetTakesSpeech(t *testing.T) {
	req := &v1.SearchRequest{Filters: map[string]string{FacetKind: "speech"}}
	kinds, err := Kinds(req)
	if err != nil || len(kinds) != 1 || kinds[0] != v1.ModelKind_MODEL_KIND_SPEECH {
		t.Fatalf("kinds %v %v", kinds, err)
	}
	if !AdmitsKind(req, v1.ModelKind_MODEL_KIND_SPEECH) || AdmitsKind(req, v1.ModelKind_MODEL_KIND_LANGUAGE) {
		t.Fatal("a search for speech admits speech alone")
	}
	if KindName(v1.ModelKind_MODEL_KIND_SPEECH) != "speech" {
		t.Fatalf("the kind is named %q", KindName(v1.ModelKind_MODEL_KIND_SPEECH))
	}
}
