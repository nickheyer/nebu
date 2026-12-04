package runtimes

import (
	"encoding/json"
	"fmt"
	"slices"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
	"github.com/nickheyer/nebu/pkg/triage"
)

func (SGLangOmni) Metrics() *v1.MetricNames { return &v1.MetricNames{HealthPath: "/health"} }

func (SGLangOmni) MetricsPort(_ map[string]string, port int) int { return port }
func (SGLangOmni) GRPCPort(map[string]string, int) int           { return 0 }

func (SGLangOmni) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (SGLangOmni) PortSpan(Launch) int { return 1 }

// The server sends its warmup requests to the port it was asked for.
func (SGLangOmni) NamesPort() bool { return true }

func (SGLangOmni) Ranks(map[string]string) int          { return 1 }
func (SGLangOmni) ExpertParallel(map[string]string) int { return 1 }

func (SGLangOmni) Capacity(map[string]string) uint32                   { return 0 }
func (SGLangOmni) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }
func (SGLangOmni) Adapters(string, map[string]string) AdapterClient    { return nil }
func (SGLangOmni) Sleeper(string, map[string]string) SleepClient       { return nil }

// The server mounts every route and logs no task, so a launch is taken to do what its model is: a transcription
// checkpoint, or a language one, transcribes, any other speaks, and one that is both does both.
func sglOmniHears(d *v1.Descriptor) bool {
	return slices.Contains(speech.Kinds(d), v1.ModelKind_MODEL_KIND_TRANSCRIPTION) || d.GetKind() == v1.ModelKind_MODEL_KIND_LANGUAGE
}

func sglOmniSpeaks(d *v1.Descriptor) bool {
	return slices.Contains(speech.Kinds(d), v1.ModelKind_MODEL_KIND_SPEECH) || !sglOmniHears(d)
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

func (SGLangOmni) Shapes(in *v1.Install) []v1.Shape { return VLLMOmni{}.Shapes(in) }
func (SGLangOmni) Roles(shape v1.Shape) []Role      { return VLLMOmni{}.Roles(shape) }
func (SGLangOmni) Transport([]string) string        { return "" }

func (r SGLangOmni) LaunchSeat(in Launch) (*Command, error) {
	if in.Seat == nil {
		return nil, fmt.Errorf("%w: a seat launch needs a seat block", ErrParam)
	}
	if _, err := RoleOf(r, in.Seat); err != nil {
		return nil, err
	}
	if in.Seat.GetShape() == v1.Shape_SHAPE_REPLICAS {
		return r.Launch(exposedLaunch(in))
	}
	return r.Launch(in)
}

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
