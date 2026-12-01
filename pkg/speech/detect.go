package speech

import (
	"sort"
	"strconv"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
)

// What a speech checkpoint's descriptor keeps of its config, and what a part of one keeps of its checkpoint
const (
	// The family of the checkpoint, an id of the table, else the model type its config names, else Unknown
	KeyFamily = "speech.family"
	// Samples a second the checkpoint answers in, as its config or its family says, absent when neither does
	KeySampleRate = "speech.sample_rate"
	// The names the checkpoint's config lists as voices of its own, comma separated
	KeyPresets = "speech.presets"
	// The directories below the checkpoint's own that hold the parts it loads, comma separated, as its repository
	// lists them. A listing says it, never the checkpoint's own files, so a rebuilt descriptor keeps what it was told
	KeyParts = "speech.parts"
	// On a part, the group of the checkpoint that loads it
	KeyPartOf = "speech.part_of"
	// On an audio codec, the weights a speech model turns its tokens into sound with, by its own config
	KeyCodec = "speech.codec"
	// On a checkpoint that answers in text as well as audio, an omni model with a thinker beside its talker
	KeyChats = "speech.chats"
)

// The config block of the model that writes an omni checkpoint's text, beside the talker that speaks it
const thinker = "thinker_config"

// Config keys only a model that answers in audio holds, each a scalar or the head of a nested block
var marks = []string{
	"num_audio_codebook", "audio_vocab_size", "audio_codebook_weights", "talker_config", "code2wav_config",
	"vocoder_config", "speech_tokenizer_config", "codec_config", "audio_tokenizer_config",
}

// What a model type or an architecture class holds when the model only listens: a transcriber carries a codec and
// an audio vocabulary as a speaker does, and answers in text
var listeners = []string{"speech_to_text", "speechtotext", "speechseq2seq", "forctc", "transcri", "whisper"}

// What a model type or an architecture class holds when the weights are the codec a speech model loads, not one
var codecs = []string{"tokenizer", "codec", "vocoder"}

// The config keys a codec names a rate with
var codecRates = []string{"sample_rate", "sampling_rate", "output_sample_rate", "input_sample_rate"}

// The config keys that name the rate a checkpoint answers in, none of them the rate it listens at
var rateKeys = []string{"output_sample_rate", "out_sample_rate", "audio_vae_config.out_sample_rate"}

// Where a Qwen3-TTS config lists the voices a CustomVoice checkpoint speaks in
const presetPrefix = "talker_config.spk_id."

// Whether a flattened config holds a key, as a scalar or as the head of a nested block
func holds(config map[string]string, key string) bool {
	if _, ok := config[key]; ok {
		return true
	}
	head := key + "."
	for k := range config {
		if strings.HasPrefix(k, head) {
			return true
		}
	}
	return false
}

// The first architecture class a flattened config names
func class(config map[string]string) string {
	v := strings.TrimSpace(config["architectures"])
	if i := strings.Index(v, ","); i >= 0 {
		v = v[:i]
	}
	return v
}

// Whether a model type or class says text to speech by name, as SpeechT5ForTextToSpeech and parler_tts do
func speaksByName(kind, class string) bool {
	if strings.Contains(class, "TextToSpeech") || strings.Contains(class, "TTS") {
		return true
	}
	for _, word := range strings.FieldsFunc(kind, func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		if word == "tts" {
			return true
		}
	}
	return strings.Contains(kind, "text_to_speech")
}

// Whether a model type or a lowercase class holds one of the words
func says(kind, lowered string, words []string) bool {
	for _, word := range words {
		if strings.Contains(kind, word) || strings.Contains(lowered, word) {
			return true
		}
	}
	return false
}

// Codec reports whether a flattened config is that of an audio codec, the weights a speech model decodes its
// tokens to sound with: its type or class says tokenizer, codec or vocoder, and it names a sample rate, which no
// tokenizer of text does
func Codec(config map[string]string) bool {
	kind := strings.ToLower(strings.TrimSpace(config["model_type"]))
	if !says(kind, strings.ToLower(class(config)), codecs) {
		return false
	}
	for _, key := range codecRates {
		if _, ok := config[key]; ok {
			return true
		}
	}
	return false
}

// Detect reads a checkpoint's flattened config and answers the family it is of and whether it answers in audio.
// The family is the table's when its model type, first architecture or architecture key is one the table knows,
// else the model type the config names. A model that only listens is none, and neither is a codec.
func Detect(config map[string]string) (family string, speaks bool) {
	kind := strings.ToLower(strings.TrimSpace(config["model_type"]))
	first := class(config)
	lowered := strings.ToLower(first)
	if says(kind, lowered, listeners) || says(kind, lowered, codecs) {
		return "", false
	}
	for _, name := range []string{kind, lowered, config["architecture"]} {
		if id := named(name); id != "" {
			if id == qwen3TTS {
				if variant, ok := qwen3Variants[strings.ToLower(strings.TrimSpace(config["tts_model_type"]))]; ok {
					id = variant
				}
			}
			return id, true
		}
	}
	marked := speaksByName(kind, first)
	for _, key := range marks {
		if marked {
			break
		}
		marked = holds(config, key)
	}
	if !marked {
		return "", false
	}
	switch {
	case kind != "":
		return kind, true
	case lowered != "":
		return lowered, true
	}
	return Unknown, true
}

// Metadata is what a speech checkpoint's descriptor keeps of its flattened config, nil for a config of any other model
func Metadata(config map[string]string) map[string]string {
	family, speaks := Detect(config)
	if !speaks {
		return nil
	}
	out := map[string]string{KeyFamily: family}
	rate := 0
	for _, key := range rateKeys {
		if n, err := strconv.Atoi(strings.TrimSpace(config[key])); err == nil && n > 0 {
			rate = n
			break
		}
	}
	if rate == 0 {
		rate = Of(family).Rate
	}
	if rate > 0 {
		out[KeySampleRate] = strconv.Itoa(rate)
	}
	if names := presets(config); len(names) > 0 {
		out[KeyPresets] = strings.Join(names, ",")
	}
	if holds(config, thinker) {
		out[KeyChats] = "true"
	}
	return out
}

// The voices a config lists, lowercase as a request names them, in name order
func presets(config map[string]string) []string {
	var out []string
	for k := range config {
		name, ok := strings.CutPrefix(k, presetPrefix)
		if !ok || name == "" || strings.Contains(name, ".") {
			continue
		}
		out = append(out, strings.ToLower(name))
	}
	sort.Strings(out)
	return out
}

// The family id a descriptor's metadata keeps, empty for a model that does not speak
func FamilyOf(metadata map[string]string) string { return metadata[KeyFamily] }

// The rate a descriptor's metadata keeps, zero when it keeps none
func RateOf(metadata map[string]string) int {
	n, _ := strconv.Atoi(metadata[KeySampleRate])
	return max(n, 0)
}

// The voices a descriptor's metadata keeps, none when it keeps none
func PresetsOf(metadata map[string]string) []string {
	v := metadata[KeyPresets]
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// The directory a group's files sit in, empty for the repository's root
func dirOf(group string) string {
	if group == "default" {
		return ""
	}
	return strings.Trim(group, "/")
}

// PartOf is the one rule of parts: a weight group in a subdirectory of a speech checkpoint is a part of it. It answers
// the directory the part sits in below the checkpoint's own, and whether the group is such a part at all.
func PartOf(checkpoint, group string) (sub string, ok bool) {
	root, dir := dirOf(checkpoint), dirOf(group)
	if dir == "" || dir == root {
		return "", false
	}
	if root == "" {
		return dir, true
	}
	if sub, ok = strings.CutPrefix(dir, root+"/"); ok && sub != "" {
		return sub, true
	}
	return "", false
}

// Holder is the group a repository's other groups would all be parts of, by where they sit: the one group every other
// is in a subdirectory of. Whether it is a speech checkpoint, and they its parts, is its descriptor's to say
func Holder(groups []string) (string, bool) {
	if len(groups) < 2 {
		return "", false
	}
	for _, checkpoint := range groups {
		holds := true
		for _, group := range groups {
			if group == checkpoint {
				continue
			}
			if _, ok := PartOf(checkpoint, group); !ok {
				holds = false
				break
			}
		}
		if holds {
			return checkpoint, true
		}
	}
	return "", false
}

// The directories a checkpoint's metadata says its parts sit in, none when it names none
func PartsOf(metadata map[string]string) []string {
	v := metadata[KeyParts]
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// WithParts returns a checkpoint's descriptor naming the directories its parts sit in, the descriptor itself when
// it already says the same
func WithParts(d *v1.Descriptor, subs []string) *v1.Descriptor {
	subs = append([]string(nil), subs...)
	sort.Strings(subs)
	joined := strings.Join(subs, ",")
	if d == nil || d.GetMetadata()[KeyParts] == joined {
		return d
	}
	out := proto.Clone(d).(*v1.Descriptor)
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	if joined == "" {
		delete(out.Metadata, KeyParts)
	} else {
		out.Metadata[KeyParts] = joined
	}
	return out
}

// AsPart returns a group's descriptor as that of a part of a speech checkpoint: a component no runtime serves alone,
// which remembers the checkpoint that loads it
func AsPart(d *v1.Descriptor, checkpoint string) *v1.Descriptor {
	if d == nil || d.GetKind() == v1.ModelKind_MODEL_KIND_COMPONENT && d.GetMetadata()[KeyPartOf] == checkpoint {
		return d
	}
	out := proto.Clone(d).(*v1.Descriptor)
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	out.Metadata[KeyPartOf] = checkpoint
	out.Kind = v1.ModelKind_MODEL_KIND_COMPONENT
	return out
}

// Kept returns a rebuilt descriptor with what the one it replaces was told by its repository's listing: the parts a
// checkpoint loads, and the checkpoint a part belongs to
func Kept(rebuilt, old *v1.Descriptor) *v1.Descriptor {
	if rebuilt == nil || old == nil {
		return rebuilt
	}
	if of := old.GetMetadata()[KeyPartOf]; of != "" {
		return AsPart(rebuilt, of)
	}
	if rebuilt.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
		return WithParts(rebuilt, PartsOf(old.GetMetadata()))
	}
	return rebuilt
}
