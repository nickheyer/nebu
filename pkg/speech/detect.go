package speech

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
)

// Descriptor metadata of a speech checkpoint and its parts.
const (
	// The model type the checkpoint's config names, else Unknown.
	KeyFamily = "speech.family"
	// Output sample rate the config names.
	KeySampleRate = "speech.sample_rate"
	// Language names accepted by the checkpoint's codec language table.
	KeyLanguages = "speech.languages"
	// Groups of the repository the checkpoint loads beside its own, comma separated.
	KeyParts = "speech.parts"
	// Set on a checkpoint that is speech by its repository's listing, not by its own files.
	KeyFiled = "speech.filed"
	// On a part, the group of the checkpoint that loads it.
	KeyPartOf = "speech.part_of"
	// Set on an audio codec.
	KeyCodec = "speech.codec"
	// Set on a checkpoint that transcribes: by its own config, or filed for one its repository's listing says is.
	KeyHears = "speech.hears"
)

// What KeyHears holds for a checkpoint whose own files say it transcribes, and for one only its repository says is.
const (
	hearsOwn   = "true"
	hearsFiled = "filed"
)

// Config keys only a model that answers in audio holds, each a scalar or the head of a nested block.
var marks = []string{
	"num_audio_codebook", "audio_vocab_size", "audio_codebook_weights", "talker_config", "code2wav_config",
	"vocoder_config", "speech_tokenizer_config", "codec_config", "audio_tokenizer_config", "audio_vae_config",
}

// Words in a model type or class of a model that only listens.
var listeners = []string{"speech_to_text", "speechtotext", "speechseq2seq", "forctc", "transcri", "whisper"}

// Words in a model type or class of a codec.
var codecs = []string{"tokenizer", "codec", "vocoder"}

var codecRates = []string{"sample_rate", "sampling_rate", "output_sample_rate", "input_sample_rate"}

var rateKeys = []string{"output_sample_rate", "out_sample_rate", "audio_vae_config.out_sample_rate"}

// Whether a flattened config holds a key, as a scalar or as the head of a nested block.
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

// The first architecture class a flattened config names.
func class(config map[string]string) string {
	v := strings.TrimSpace(config["architectures"])
	if i := strings.Index(v, ","); i >= 0 {
		v = v[:i]
	}
	return v
}

// Whether a model type or class says text to speech by name.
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

func says(kind, lowered string, words []string) bool {
	for _, word := range words {
		if strings.Contains(kind, word) || strings.Contains(lowered, word) {
			return true
		}
	}
	return false
}

// Codec reports whether a flattened config is an audio codec's: its type or class says so and it names a sample rate.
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

// Detect reads a flattened config: whether the checkpoint answers in audio, and the model type it names.
func Detect(config map[string]string) (family string, speaks bool) {
	kind := strings.ToLower(strings.TrimSpace(config["model_type"]))
	first := class(config)
	lowered := strings.ToLower(first)
	if says(kind, lowered, listeners) || says(kind, lowered, codecs) {
		return "", false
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
	for _, name := range []string{kind, lowered, strings.ToLower(strings.TrimSpace(config["architecture"]))} {
		if name != "" {
			return name, true
		}
	}
	return Unknown, true
}

// Hears reports whether a flattened config is a transcription model's: its type or class says it only listens.
func Hears(config map[string]string) bool {
	kind := strings.ToLower(strings.TrimSpace(config["model_type"]))
	lowered := strings.ToLower(class(config))
	return says(kind, lowered, listeners) && !says(kind, lowered, codecs)
}

// Metadata is what a descriptor keeps of a flattened config: a speech checkpoint its family, languages and rate, a
// transcription checkpoint that it hears, nil for any other model.
func Metadata(config map[string]string) map[string]string {
	family, speaks := Detect(config)
	if !speaks {
		if Hears(config) {
			return map[string]string{KeyHears: hearsOwn}
		}
		return nil
	}
	out := map[string]string{KeyFamily: family}
	var languages []string
	for key := range config {
		if _, name, ok := strings.Cut(key, "codec_language_id."); ok && name != "" && !strings.Contains(name, ".") {
			languages = append(languages, name)
		}
	}
	if len(languages) > 0 {
		sort.Strings(languages)
		out[KeyLanguages] = strings.Join(languages, ",")
	}
	for _, key := range rateKeys {
		if n, err := strconv.Atoi(strings.TrimSpace(config[key])); err == nil && n > 0 {
			out[KeySampleRate] = strconv.Itoa(n)
			break
		}
	}
	return out
}

// The model type a speech descriptor keeps, empty for a model that does not speak.
func FamilyOf(metadata map[string]string) string { return metadata[KeyFamily] }

func LanguagesOf(metadata map[string]string) []string {
	if names := metadata[KeyLanguages]; names != "" {
		return strings.Split(names, ",")
	}
	return nil
}

// The sample rate a descriptor keeps, zero for none.
func RateOf(metadata map[string]string) int {
	n, _ := strconv.Atoi(metadata[KeySampleRate])
	return max(n, 0)
}

// The directory a group's files sit in, empty for the repository's root.
func dirOf(group string) string {
	if group == "default" {
		return ""
	}
	return strings.Trim(group, "/")
}

// PartOf reports whether a group sits in a subdirectory of a checkpoint, and the directory below the checkpoint's own.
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

// Holder is the one group every other group sits in a subdirectory of.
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

// The groups a checkpoint loads beside its own.
func PartsOf(metadata map[string]string) []string {
	v := metadata[KeyParts]
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

// WithParts returns a checkpoint's descriptor naming the groups it loads beside its own.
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

// AsPart returns a group's descriptor as a component of a speech checkpoint.
func AsPart(d *v1.Descriptor, checkpoint string) *v1.Descriptor {
	if d == nil || d.GetKind() == v1.ModelKind_MODEL_KIND_COMPONENT && d.GetMetadata()[KeyPartOf] == checkpoint {
		return d
	}
	out := proto.Clone(d).(*v1.Descriptor)
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	out.Metadata[KeyPartOf] = checkpoint
	WithKinds(out, []v1.ModelKind{v1.ModelKind_MODEL_KIND_COMPONENT})
	return out
}

// AsFiled returns a group's descriptor as a speech checkpoint, for weights whose repository says so and whose own files do not.
func AsFiled(d *v1.Descriptor) *v1.Descriptor {
	if d == nil || d.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH && d.GetMetadata()[KeyFiled] != "" {
		return d
	}
	out := proto.Clone(d).(*v1.Descriptor)
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	if out.Metadata[KeyFamily] == "" {
		out.Metadata[KeyFamily] = Unknown
	}
	out.Metadata[KeyFiled] = "true"
	delete(out.Metadata, KeyPartOf)
	// One that transcribes by its own files goes on doing so
	kinds := []v1.ModelKind{v1.ModelKind_MODEL_KIND_SPEECH}
	if slices.Contains(Kinds(d), v1.ModelKind_MODEL_KIND_TRANSCRIPTION) {
		kinds = append(kinds, v1.ModelKind_MODEL_KIND_TRANSCRIPTION)
	}
	WithKinds(out, kinds)
	return out
}

// Kinds is every kind a descriptor says its model is: the ones it names, else its kind alone.
func Kinds(d *v1.Descriptor) []v1.ModelKind {
	if len(d.GetKinds()) > 0 {
		return d.GetKinds()
	}
	return []v1.ModelKind{d.GetKind()}
}

// WithKinds gives a descriptor its kinds as it keeps them: the first as its kind, all of them named when more than one.
func WithKinds(d *v1.Descriptor, kinds []v1.ModelKind) {
	d.Kind, d.Kinds = kinds[0], nil
	if len(kinds) > 1 {
		d.Kinds = kinds
	}
}

// AsHearing returns a group's descriptor as a transcription model, for weights whose repository says so and whose own
// files do not. A speech model stays one and transcribes too. A denoiser or a component is neither.
func AsHearing(d *v1.Descriptor) *v1.Descriptor {
	if d == nil || slices.Contains(Kinds(d), v1.ModelKind_MODEL_KIND_TRANSCRIPTION) {
		return d
	}
	var kinds []v1.ModelKind
	switch d.GetKind() {
	case v1.ModelKind_MODEL_KIND_UNSPECIFIED, v1.ModelKind_MODEL_KIND_LANGUAGE:
		kinds = []v1.ModelKind{v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
	case v1.ModelKind_MODEL_KIND_SPEECH:
		kinds = []v1.ModelKind{v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
	default:
		return d
	}
	out := proto.Clone(d).(*v1.Descriptor)
	if out.Metadata == nil {
		out.Metadata = map[string]string{}
	}
	out.Metadata[KeyHears] = hearsFiled
	WithKinds(out, kinds)
	return out
}

// Kept carries what a repository's listing said of a descriptor over to its rebuild.
func Kept(rebuilt, old *v1.Descriptor) *v1.Descriptor {
	if rebuilt == nil || old == nil {
		return rebuilt
	}
	if of := old.GetMetadata()[KeyPartOf]; of != "" {
		return AsPart(rebuilt, of)
	}
	if old.GetMetadata()[KeyFiled] != "" && rebuilt.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH {
		rebuilt = AsFiled(rebuilt)
	}
	if old.GetMetadata()[KeyHears] == hearsFiled {
		rebuilt = AsHearing(rebuilt)
	}
	if rebuilt.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
		return WithParts(rebuilt, PartsOf(old.GetMetadata()))
	}
	return rebuilt
}
