package runtimes

import (
	"encoding/json"
	"slices"

	"github.com/lotekrelay/nebu/pkg/descriptor"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/speech"
	"github.com/lotekrelay/nebu/pkg/triage"
)

// The server sends its warmup requests to the port it was asked for.
func (SGLangOmni) NamesPort() bool { return true }

// The server mounts every route and logs no task, so a launch is taken to do what its model is: a transcription
// checkpoint, or a language one, transcribes, any other speaks, and one that is both does both.
func sglOmniHears(d *v1.Descriptor) bool {
	return slices.Contains(descriptor.Kinds(d), v1.ModelKind_MODEL_KIND_TRANSCRIPTION) || d.GetKind() == v1.ModelKind_MODEL_KIND_LANGUAGE
}

func sglOmniSpeaks(d *v1.Descriptor) bool {
	return slices.Contains(descriptor.Kinds(d), v1.ModelKind_MODEL_KIND_SPEECH) || !sglOmniHears(d)
}

func (SGLangOmni) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	inv.Modalities = nil
	if sglOmniSpeaks(in.Descriptor) {
		inv.Modalities = append(inv.Modalities, ModalitySpeech)
	}
	if sglOmniHears(in.Descriptor) {
		inv.Modalities = append(inv.Modalities, ModalityTranscription)
	}
	return inv, nil
}

// The server publishes no schema for its speech request, so its settings are the install's request model.
func (SGLangOmni) InstallSpeech(in *v1.Install, t *SpeechTraits) {
	t.takes(requestParams([]byte(in.GetFacts()[factSGLSpeech])))
}

func (SGLangOmni) PortRule() triage.Rule { return pythonPortRule("SGLang-Omni") }

func (SGLangOmni) Shapes(in *v1.Install) []v1.Shape     { return VLLMOmni{}.Shapes(in) }
func (SGLangOmni) Roles(shape v1.Shape) []Role          { return VLLMOmni{}.Roles(shape) }
func (r SGLangOmni) LaunchSeat(in Launch) (*Command, error) { return seatLaunch(r, in, true) }

func (SGLangOmni) Audio(_ map[string]string, inv *v1.RuntimeInventory) ([]string, bool) {
	hears := slices.Contains(inv.GetModalities(), ModalityTranscription)
	var caps []string
	if !hears || slices.Contains(inv.GetModalities(), ModalitySpeech) {
		caps = append(caps, CapabilitySpeech)
	}
	if hears {
		caps = append(caps, CapabilityTranscription)
	}
	return caps, false
}

// One endpoint for every model, which refuses what a model has no use for. It names the rate of pcm in a header
// the gateway does not read, so pcm is not listed.
func (SGLangOmni) Speech(_ map[string]string, d *v1.Descriptor) *SpeechTraits {
	if !sglOmniSpeaks(d) {
		return nil
	}
	return &SpeechTraits{
		Reference: true, Instructions: true, Language: true, Seeds: true, Extras: true, AnyVoice: true,
		Formats:   []string{"wav", "mp3", "flac", "aac", "opus"},
		Languages: speech.LanguagesOf(d.GetMetadata()),
		Queries:   []SpeechQuery{VoicesAt(voicesPath)},
		WireName:  WireLiftAll,
		Wire: func(_ *SpeechTraits, fields map[string]json.RawMessage) map[string]json.RawMessage {
			return liftAll(fields)
		},
	}
}

func (SGLangOmni) Transcription(_ map[string]string, d *v1.Descriptor) *TranscriptionTraits {
	if !sglOmniHears(d) {
		return nil
	}
	return &TranscriptionTraits{Streams: true, Timestamps: true}
}
