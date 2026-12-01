package runtimes

import (
	"slices"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// What a launch may say it serves beside chat, as a route's capabilities name them
const (
	// Text in, audio out, at /v1/audio/speech
	CapabilitySpeech = "speech"
	// A spoken conversation over the runtime's own /v1/realtime
	CapabilityRealtime = "realtime"
)

// The modality of a launch that speaks, alone for one that does nothing else
const ModalitySpeech = "speech"

// The modality of a launch, or of a pool of servers joined by address, that writes out what is said in a recording
const ModalityTranscription = "transcription"

// What a speech endpoint takes beyond a text and a voice's name, which is all OpenAI's takes
type SpeechTraits struct {
	// A clip and its transcript ride with the request as ref_audio and ref_text, so a voice needs no registering
	Reference bool
	// instructions describe or style the voice
	Instructions bool
	// language names what is spoken
	Language bool
	// pcm and wav are answered in chunks as they are made, so a long text needs no cutting up
	Streams bool
	// seed is taken
	Seeds bool
	// extra_params are passed through to the model, the settings a voice carries for it
	Extras bool
	// The most characters one request may hold, zero for an endpoint that cuts a long text itself. A runtime that
	// speaks a text as one sequence runs out of memory on a long one, so a longer text is cut before it gets there
	MaxInput int
	// A clip needs its words: ref_audio without ref_text is refused, or would send the runtime to a transcriber of its own
	Transcript bool
	// A voice name it does not list is still its own to judge, as OpenAI's are. Unset, its presets are all it speaks in
	AnyVoice bool
	// The response formats it encodes
	Formats []string
	// Samples a second it answers pcm in, zero when only its answers say
	Rate int
	// The names it speaks in by itself, empty when it lists none
	Presets []string
	// Members every request to it carries, whatever the caller sent: the task_type of a checkpoint that does one of
	// its family's tasks alone and refuses a request naming another
	Always map[string]string
	// The least each setting in extra_params may be. A runtime that fails on a smaller one, where it should refuse
	// it, says so here, and the request is refused before it gets there: a failure counts against the model, a
	// refusal does not
	Least map[string]float64
}

// The response formats OpenAI's speech endpoint answers
var OpenAISpeechFormats = []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}

// What an endpoint that says nothing of itself is taken to be: OpenAI's own, voices by name and a stream of its own
func OpenAISpeech() *SpeechTraits {
	return &SpeechTraits{Instructions: true, Streams: true, AnyVoice: true, Formats: slices.Clone(OpenAISpeechFormats), Rate: 24000}
}

// Whether the endpoint encodes a response format
func (t *SpeechTraits) Encodes(format string) bool {
	return t != nil && slices.Contains(t.Formats, format)
}

// A runtime whose launches may speak
type SpeechServer interface {
	// What the launch's speech endpoint takes, nil when the launch serves none
	Speech(params map[string]string, d *v1.Descriptor) *SpeechTraits
}
