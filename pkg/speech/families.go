package speech

import (
	"slices"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// One thing a designed voice may say of itself, with the words a family takes for it
type Attribute struct {
	ID    string
	Label string
	// The words, one at most taken from each attribute
	Choices []string
	// What the choices apply to when not every text, such as English text only
	Note string
}

// What one family of speech models takes, as its checkpoints are published and served
type Family struct {
	ID   string
	Name string
	// The config model types, architecture classes and hub tags that are the family, lowercase
	Types []string
	// The hub libraries whose models are the family, lowercase
	Libraries []string
	// A voice is cloned from a clip
	Clones bool
	// A clone takes the clip's transcript with it, and makes one itself or fails when it is left out
	Transcript bool
	// A voice is designed by describing it
	Designs bool
	// The family speaks in names of its own
	Presets bool
	// pcm and wav are answered as they are made
	Streams bool
	// Samples a second it answers in, zero when only its answers say
	Rate int
	// The task_type every request names, for a checkpoint that does one of its family's tasks alone
	Task string
	// The most characters one request may hold, zero for a family that takes a long text. A family that speaks a
	// text as one sequence loses its words and then its memory as the sequence grows
	MaxInput int
	// The denoising steps a request runs when it names none, zero for a family that takes no steps
	Steps int
	// The words a design may hold, none for a family that takes any description
	Attributes []Attribute
	// The sounds a text may hold in brackets
	Sounds []string
	// The shortest and the longest clip a clone is best made from, in seconds
	ClipMin, ClipMax float64
	// The length past which a clip costs memory and likeness, in seconds, zero when the family names none
	ClipLimit float64
}

// The metadata value of a checkpoint that speaks and is of no family the table holds, when its config names no type
const Unknown = "speech"

// Qwen3-TTS checkpoints each do one task, which their config names and every request repeats
const (
	qwen3TTS            = "qwen3_tts"
	qwen3TTSBase        = "qwen3_tts_base"
	qwen3TTSVoiceDesign = "qwen3_tts_voice_design"
	qwen3TTSCustomVoice = "qwen3_tts_custom_voice"
)

// The tts_model_type a Qwen3-TTS config holds, by the family of the checkpoint that holds it
var qwen3Variants = map[string]string{"base": qwen3TTSBase, "voice_design": qwen3TTSVoiceDesign, "custom_voice": qwen3TTSCustomVoice}

var omniVoiceAttributes = []Attribute{
	{ID: "gender", Label: "Gender", Choices: []string{"male", "female"}},
	{ID: "age", Label: "Age", Choices: []string{"child", "teenager", "young adult", "middle-aged", "elderly"}},
	{ID: "pitch", Label: "Pitch", Choices: []string{"very low pitch", "low pitch", "moderate pitch", "high pitch", "very high pitch"}},
	{ID: "style", Label: "Style", Choices: []string{"whisper"}},
	{ID: "accent", Label: "Accent", Note: "English text only", Choices: []string{"american accent", "british accent", "australian accent", "canadian accent", "indian accent", "chinese accent", "korean accent", "japanese accent", "portuguese accent", "russian accent"}},
	{ID: "dialect", Label: "Dialect", Note: "Chinese text only", Choices: []string{"河南话", "陕西话", "四川话", "贵州话", "云南话", "桂林话", "济南话", "石家庄话", "甘肃话", "宁夏话", "青岛话", "东北话"}},
}

var omniVoiceSounds = []string{"[laughter]", "[sigh]", "[confirmation-en]", "[question-en]", "[question-ah]", "[question-oh]", "[question-ei]", "[question-yi]", "[surprise-ah]", "[surprise-oh]", "[surprise-wa]", "[surprise-yo]", "[dissatisfaction-hnn]"}

// The families the table knows, a checkpoint of none of them running as Fallback says
var families = []Family{
	// OmniVoice speaks a text as one sequence, and one sequence has a length it stops working at. Measured on
	// vLLM-Omni 0.32.0 with plain prose, a transcriber gets back all but one word in twenty up to 720 characters, 43
	// seconds of speech, half of them at 1,080 and none from 1,550 on, and the memory one request holds goes from
	// 0.2 GiB at 500 characters to 1.2 GiB at 1,000 and 3.2 GiB at 2,100. 500 is inside both, and is answered in 4 seconds
	{ID: "omnivoice", Name: "OmniVoice", Types: []string{"omnivoice"}, Libraries: []string{"omnivoice"},
		Clones: true, Transcript: true, Designs: true, Rate: 24000, MaxInput: 500, Steps: 32,
		Attributes: omniVoiceAttributes, Sounds: omniVoiceSounds, ClipMin: 3, ClipMax: 10, ClipLimit: 20},
	{ID: qwen3TTS, Name: "Qwen3-TTS", Types: []string{"qwen3_tts", "qwen3ttsforconditionalgeneration"}, Libraries: []string{"qwen-tts", "qwen_tts"},
		Clones: true, Transcript: true, Designs: true, Presets: true, Streams: true, Rate: 24000, ClipMin: 3, ClipMax: 10},
	{ID: qwen3TTSBase, Name: "Qwen3-TTS Base", Clones: true, Transcript: true, Streams: true, Rate: 24000, Task: "Base", ClipMin: 3, ClipMax: 10},
	{ID: qwen3TTSVoiceDesign, Name: "Qwen3-TTS VoiceDesign", Designs: true, Streams: true, Rate: 24000, Task: "VoiceDesign"},
	{ID: qwen3TTSCustomVoice, Name: "Qwen3-TTS CustomVoice", Presets: true, Streams: true, Rate: 24000, Task: "CustomVoice"},
	{ID: "cosyvoice3", Name: "CosyVoice 3", Types: []string{"cosyvoice3", "cosyvoice"}, Libraries: []string{"cosyvoice"}, Clones: true, Presets: true},
	{ID: "chatterbox", Name: "Chatterbox", Types: []string{"chatterbox"}, Libraries: []string{"chatterbox"}, Clones: true, Presets: true},
	{ID: "higgs_audio", Name: "Higgs Audio", Types: []string{"higgs_audio", "higgs_audio_v2", "higgsaudiov2forconditionalgeneration"}, Clones: true, Presets: true},
	{ID: "voxcpm2", Name: "VoxCPM2", Types: []string{"voxcpm2", "voxcpm"}, Libraries: []string{"voxcpm"}, Clones: true, Presets: true},
	{ID: "index_tts", Name: "IndexTTS", Types: []string{"index_tts", "indextts", "indextts2"}, Libraries: []string{"index-tts", "indextts"}, Clones: true, Presets: true},
}

// The hub libraries that publish speech models of no family in the table
var libraries = []string{"f5-tts", "fish-speech", "kokoro", "coqui"}

// The hub library that publishes speech models and other audio models alike, speech when a tag says so
const mixedLibrary = "espnet"

// The tasks a hub hit carries that answer in audio
var tasks = []string{"text-to-speech", "text-to-audio", "audio-to-audio"}

// A family of the table with lists of its own, so nothing a caller does to one reaches the table
func (f Family) clone() *Family {
	f.Types, f.Libraries, f.Sounds = slices.Clone(f.Types), slices.Clone(f.Libraries), slices.Clone(f.Sounds)
	attributes := make([]Attribute, len(f.Attributes))
	for i, a := range f.Attributes {
		a.Choices = slices.Clone(a.Choices)
		attributes[i] = a
	}
	f.Attributes = attributes
	return &f
}

// Returns the family of an id, nil for one the table does not hold
func Get(id string) *Family {
	for i := range families {
		if families[i].ID == id {
			return families[i].clone()
		}
	}
	return nil
}

// The family of an id, the fallback under that id when the table does not hold it
func Of(id string) *Family {
	if f := Get(id); f != nil {
		return f
	}
	f := Fallback()
	f.ID = id
	return f
}

// What a checkpoint of no known family is taken to do: everything is tried, the runtime's refusal being the answer,
// a description is passed as instructions, a voice by its name, and the rate is read from its first answer
func Fallback() *Family {
	return &Family{Name: "Speech model", Clones: true, Designs: true, Presets: true}
}

// Every family the table holds, in its order
func All() []*Family {
	out := make([]*Family, 0, len(families))
	for i := range families {
		out = append(out, families[i].clone())
	}
	return out
}

// The family a config's model type, architecture class or hub tag names, empty for one that names none
func named(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return ""
	}
	for i := range families {
		if slices.Contains(families[i].Types, name) {
			return families[i].ID
		}
	}
	return ""
}

// Whether a hub hit's task answers in audio
func Task(task string) bool {
	return slices.Contains(tasks, strings.ToLower(strings.TrimSpace(task)))
}

// Whether a hub hit is a speech model by its library and tags: a library that publishes speech models, a tag that
// names a family, or a library of every kind of audio model with a tag for a task that speaks
func Hub(library string, tags []string) bool {
	library = strings.ToLower(strings.TrimSpace(library))
	known := func(name string) bool {
		if name == "" {
			return false
		}
		if slices.Contains(libraries, name) {
			return true
		}
		for i := range families {
			if slices.Contains(families[i].Libraries, name) {
				return true
			}
		}
		return false
	}
	if known(library) {
		return true
	}
	speaks := false
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if known(t) || named(t) != "" {
			return true
		}
		if Task(t) {
			speaks = true
		}
	}
	return library == mixedLibrary && speaks
}

// The family as the API lists it, for the forms that make a voice
func (f *Family) Proto() *v1.SpeechFamily {
	if f == nil {
		return nil
	}
	out := &v1.SpeechFamily{
		Id: f.ID, Name: f.Name, Clones: f.Clones, Designs: f.Designs, Presets: f.Presets,
		Sounds: slices.Clone(f.Sounds), ClipMinSeconds: f.ClipMin, ClipMaxSeconds: f.ClipMax,
	}
	for _, a := range f.Attributes {
		out.Attributes = append(out.Attributes, &v1.VoiceAttribute{Id: a.ID, Label: a.Label, Choices: slices.Clone(a.Choices), Note: a.Note})
	}
	return out
}
