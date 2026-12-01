package speech

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/text"
)

// A config file of the fixtures, flattened the way the safetensors format reads one
func config(t *testing.T, parts ...string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	if err := text.FlattenJSON(data, "", out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Every config here is the file its repository publishes. A checkpoint that answers in audio is speech and of its
// family, a model that only listens is not whatever its config holds, and neither is the codec a speech model loads
func TestDetectReadsPublishedConfigs(t *testing.T) {
	for _, c := range []struct {
		file   []string
		family string
		speaks bool
		codec  bool
	}{
		{[]string{"omnivoice", "config.json"}, "omnivoice", true, false},
		{[]string{"configs", "qwen3_tts_base.json"}, "qwen3_tts_base", true, false},
		{[]string{"configs", "qwen3_tts_voice_design.json"}, "qwen3_tts_voice_design", true, false},
		{[]string{"configs", "qwen3_tts_custom_voice.json"}, "qwen3_tts_custom_voice", true, false},
		{[]string{"configs", "higgs_audio_v2.json"}, "higgs_audio", true, false},
		{[]string{"configs", "voxcpm2.json"}, "voxcpm2", true, false},
		// Omni models that talk, of no family the table holds, known by the talker their config carries
		{[]string{"configs", "qwen2_5_omni.json"}, "qwen2_5_omni", true, false},
		{[]string{"configs", "qwen3_omni_moe.json"}, "qwen3_omni_moe", true, false},
		// Language models with an audio tower: they listen
		{[]string{"configs", "qwen2_audio.json"}, "", false, false},
		{[]string{"configs", "gemma3n.json"}, "", false, false},
		{[]string{"configs", "voxtral.json"}, "", false, false},
		{[]string{"configs", "whisper.json"}, "", false, false},
		// A transcriber that carries a codec_config, the key the others hold only when they speak
		{[]string{"configs", "kyutai_stt.json"}, "", false, false},
		// The codecs two speech checkpoints load from a subdirectory
		{[]string{"omnivoice", "audio_tokenizer", "config.json"}, "", false, true},
		{[]string{"configs", "qwen3_tts_tokenizer.json"}, "", false, true},
	} {
		cfg := config(t, c.file...)
		family, speaks := Detect(cfg)
		if family != c.family || speaks != c.speaks {
			t.Fatalf("%s: family %q speaks %v, want %q %v", strings.Join(c.file, "/"), family, speaks, c.family, c.speaks)
		}
		if got := Codec(cfg); got != c.codec {
			t.Fatalf("%s: codec %v, want %v", strings.Join(c.file, "/"), got, c.codec)
		}
		if meta := Metadata(cfg); (meta != nil) != c.speaks || meta[KeyFamily] != c.family {
			t.Fatalf("%s: metadata %v", strings.Join(c.file, "/"), meta)
		}
	}
}

// The transcriber's config is what makes the key list alone wrong: it holds one of the marks
func TestAListenerHoldsASpeakersKey(t *testing.T) {
	cfg := config(t, "configs", "kyutai_stt.json")
	if !holds(cfg, "codec_config") {
		t.Fatal("the fixture no longer holds codec_config, so it proves nothing")
	}
	delete(cfg, "model_type")
	delete(cfg, "architectures")
	if _, speaks := Detect(cfg); !speaks {
		t.Fatal("without the type and class that say it listens, the mark makes it speech")
	}
}

// A descriptor keeps the rate its config names for its answers, else its family's, the voices a config lists, and
// that an omni checkpoint also answers in text
func TestMetadataKeepsRateVoicesAndChat(t *testing.T) {
	omni := Metadata(config(t, "omnivoice", "config.json"))
	if RateOf(omni) != 24000 || len(PresetsOf(omni)) != 0 || omni[KeyChats] != "" {
		t.Fatalf("omnivoice takes its family's rate and lists no voice: %v", omni)
	}
	vox := Metadata(config(t, "configs", "voxcpm2.json"))
	if RateOf(vox) != 48000 {
		t.Fatalf("voxcpm2 answers at the rate its config names for output, not the 16 kHz it listens at: %v", vox)
	}
	custom := Metadata(config(t, "configs", "qwen3_tts_custom_voice.json"))
	want := []string{"aiden", "dylan", "eric", "ono_anna", "ryan", "serena", "sohee", "uncle_fu", "vivian"}
	if got := PresetsOf(custom); !slices.Equal(got, want) || RateOf(custom) != 24000 {
		t.Fatalf("custom voice presets %v rate %d", got, RateOf(custom))
	}
	if base := Metadata(config(t, "configs", "qwen3_tts_base.json")); len(PresetsOf(base)) != 0 {
		t.Fatalf("a base checkpoint lists no voice: %v", base)
	}
	if talks := Metadata(config(t, "configs", "qwen3_omni_moe.json")); talks[KeyChats] != "true" || RateOf(talks) != 0 {
		t.Fatalf("an omni checkpoint chats, and one of no known family names no rate: %v", talks)
	}
	if RateOf(nil) != 0 || FamilyOf(nil) != "" || PresetsOf(nil) != nil || PartsOf(nil) != nil {
		t.Fatal("a descriptor that keeps nothing answers nothing")
	}
}

// The group a repository's others all sit below is the one that could hold them as parts, and there is one or none
func TestHolder(t *testing.T) {
	for _, c := range []struct {
		groups []string
		want   string
	}{
		{[]string{"audio_tokenizer", "default"}, "default"},
		{[]string{"default", "speech_tokenizer", "speech_tokenizer/decoder"}, "default"},
		{[]string{"v2", "v2/codec"}, "v2"},
		{[]string{"default"}, ""},
		{nil, ""},
		// Two groups side by side hold nothing of each other, and neither do two checkpoints with a part each
		{[]string{"q4", "q8"}, ""},
		{[]string{"v1", "v1/codec", "v2", "v2/codec"}, ""},
	} {
		got, ok := Holder(c.groups)
		if got != c.want || ok != (c.want != "") {
			t.Fatalf("Holder(%v) = %q %v, want %q", c.groups, got, ok, c.want)
		}
	}
}

// A weight group in a subdirectory of a checkpoint is a part of it, wherever the checkpoint itself sits
func TestPartOf(t *testing.T) {
	for _, c := range []struct {
		checkpoint, group, sub string
		ok                     bool
	}{
		{"default", "audio_tokenizer", "audio_tokenizer", true},
		{"default", "speech_tokenizer/decoder", "speech_tokenizer/decoder", true},
		{"default", "default", "", false},
		{"audio_tokenizer", "default", "", false},
		{"v2", "v2/codec", "codec", true},
		{"v2", "v2", "", false},
		{"v2", "v20/codec", "", false},
		{"v2", "codec", "", false},
		{"v2/base", "v2", "", false},
	} {
		sub, ok := PartOf(c.checkpoint, c.group)
		if sub != c.sub || ok != c.ok {
			t.Fatalf("PartOf(%q, %q) = %q %v, want %q %v", c.checkpoint, c.group, sub, ok, c.sub, c.ok)
		}
	}
}
