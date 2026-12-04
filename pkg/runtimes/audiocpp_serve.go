package runtimes

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/triage"
)

func (AudioCpp) Metrics() *v1.MetricNames { return &v1.MetricNames{HealthPath: "/health"} }

func (AudioCpp) MetricsPort(_ map[string]string, port int) int { return port }
func (AudioCpp) GRPCPort(map[string]string, int) int           { return 0 }

func (AudioCpp) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (AudioCpp) PortSpan(Launch) int { return 1 }

func (AudioCpp) Ranks(map[string]string) int          { return 1 }
func (AudioCpp) ExpertParallel(map[string]string) int { return 1 }

// The server runs a model's requests one after another.
func (AudioCpp) Capacity(map[string]string) uint32                   { return 1 }
func (AudioCpp) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }
func (AudioCpp) Adapters(string, map[string]string) AdapterClient    { return nil }
func (AudioCpp) Sleeper(string, map[string]string) SleepClient       { return nil }

// Whether a launch's task is one the speech route answers.
func audioSpeaks(params map[string]string) bool {
	return slices.Contains([]string{"", "tts", "clon", "vdes"}, params["task"])
}

func (AudioCpp) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	switch {
	case params["task"] == audioHearTask:
		inv.Modalities = []string{ModalityTranscription}
	case audioSpeaks(params):
		inv.Modalities = []string{ModalitySpeech}
	}
	if params["backend"] == audioCPU {
		inv.Accelerator, inv.ThroughputClass = acceleratorCPU, ThroughputHost
	}
	return inv, nil
}

var audioBindRe = regexp.MustCompile(`could not (?:bind|listen on) \S*:(\d+)`)

func (AudioCpp) PortRule() triage.Rule {
	return triage.Rule{
		ID:      portRuleID,
		Summary: "audio.cpp found its port taken by another process",
		Hint:    "reserve another port and launch again",
		Match: func(line string) (map[string]string, bool) {
			m := audioBindRe.FindStringSubmatch(line)
			if m == nil {
				return nil, false
			}
			return map[string]string{"port": m[1]}, true
		},
	}
}

func (AudioCpp) Shapes(*v1.Install) []v1.Shape {
	return []v1.Shape{v1.Shape_SHAPE_SOLO, v1.Shape_SHAPE_REPLICAS}
}

func (AudioCpp) Roles(shape v1.Shape) []Role {
	switch shape {
	case v1.Shape_SHAPE_REPLICAS:
		return replicaRoles()
	case v1.Shape_SHAPE_SOLO:
		return soloRoles()
	}
	return nil
}

func (AudioCpp) Transport([]string) string { return "" }

func (r AudioCpp) LaunchSeat(in Launch) (*Command, error) {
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

func (AudioCpp) Audio(_ map[string]string, inv *v1.RuntimeInventory) ([]string, bool) {
	switch modalities := inv.GetModalities(); {
	case slices.Contains(modalities, ModalityTranscription):
		return []string{CapabilityTranscription}, false
	case slices.Contains(modalities, ModalitySpeech):
		return []string{CapabilitySpeech}, false
	}
	return nil, false
}

// The spec a launch kept of its model's header, nil when it kept none.
func audioSpecOf(params map[string]string) *audioSpec {
	raw, err := os.ReadFile(params["model_spec"])
	if err != nil {
		return nil
	}
	spec := &audioSpec{}
	if json.Unmarshal(raw, spec) != nil {
		return nil
	}
	return spec
}

// Spec options the gateway carries in members of its own.
var audioOwnMembers = []string{"voice_id", "seed", "instruct", "reference_text", "language"}

// One spec option as a setting.
func audioSetting(o audioOption) *v1.Param {
	p := &v1.Param{Name: o.Name, Label: strings.ReplaceAll(o.Name, "_", " "), Type: v1.ParamType_PARAM_TYPE_STRING, Min: o.Min, Max: o.Max,
		Group: "Generation", Advanced: !o.Required, Description: o.Description, Choices: o.Values, Default: scalarText(o.Default)}
	switch o.Type {
	case "int":
		p.Type, p.Step = v1.ParamType_PARAM_TYPE_INT, 1
	case "float":
		p.Type = v1.ParamType_PARAM_TYPE_FLOAT
	case "bool":
		p.Type = v1.ParamType_PARAM_TYPE_BOOL
	}
	return p
}

// The endpoint answers one whole WAV and refuses an option the model's spec does not list, so what a launch takes
// is read from the spec. A model whose spec was not kept is offered everything.
func (AudioCpp) Speech(params map[string]string, _ *v1.Descriptor) *SpeechTraits {
	if !audioSpeaks(params) {
		return nil
	}
	traits := &SpeechTraits{Reference: true, Instructions: true, Language: true, Seeds: true, Extras: true, AnyVoice: true, Formats: []string{"wav"},
		Queries: []SpeechQuery{VoicesAt(voicesPath)}, Wire: audioWire(true)}
	spec := audioSpecOf(params)
	if spec == nil {
		return traits
	}
	clones := func(task string) bool { return slices.Contains(spec.Capabilities[task], "speaker_reference") }
	traits.Reference = slices.Contains(spec.Tasks, "clone") || clones("tts") || clones("clone")
	traits.Languages = spec.Languages
	traits.Instructions, traits.Seeds, traits.Extras = false, false, len(spec.Options.Request) > 0
	words := false
	names := spec.UI.Voices
	// A spec that lists no voices and no option naming one takes no voice by name
	traits.AnyVoice = len(names) > 0
	for _, o := range spec.Options.Request {
		switch o.Name {
		case "instruct":
			traits.Instructions = true
		case "seed":
			traits.Seeds = true
		case "reference_text":
			traits.Transcript, words = o.Required, true
		case "voice_id":
			traits.AnyVoice = len(o.Values) == 0
			if len(o.Values) > 0 {
				names = o.Values
			}
		}
		if !slices.Contains(audioOwnMembers, o.Name) {
			traits.Params = append(traits.Params, audioSetting(o))
		}
	}
	traits.Wire = audioWire(words)
	// The model's default voice first, which a request naming none is spoken in
	if first := spec.UI.Default; slices.Contains(names, first) {
		names = append([]string{first}, slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == first })...)
	}
	for _, name := range names {
		traits.Voices = append(traits.Voices, &v1.ModelVoice{Name: name, Label: name})
	}
	return traits
}

// Settings go in options, a clip as voice_ref, its words as reference_text for a model that reads them, and
// instructions as instruct.
func audioWire(words bool) func(*SpeechTraits, map[string]json.RawMessage) map[string]json.RawMessage {
	return func(_ *SpeechTraits, fields map[string]json.RawMessage) map[string]json.RawMessage {
		out := maps.Clone(fields)
		var options, own map[string]json.RawMessage
		if json.Unmarshal(out["extra_params"], &options) == nil && len(options) > 0 {
			if json.Unmarshal(out["options"], &own) == nil {
				maps.Copy(options, own)
			}
			out["options"], _ = json.Marshal(options)
		}
		delete(out, "extra_params")
		if clip, held := out["ref_audio"]; held {
			delete(out, "ref_audio")
			out["voice_ref"], _ = json.Marshal(map[string]json.RawMessage{"type": json.RawMessage(`"base64"`), "data": clip})
		}
		said, held := out["ref_text"]
		delete(out, "ref_text")
		if held && words {
			out["reference_text"] = said
		}
		if v, held := out["instructions"]; held {
			delete(out, "instructions")
			if _, named := out["instruct"]; !named {
				out["instruct"] = v
			}
		}
		return out
	}
}

// The endpoint reads WAV and answers json. A launch in streaming mode streams.
func (AudioCpp) Transcription(params map[string]string, _ *v1.Descriptor) *TranscriptionTraits {
	if params["task"] != audioHearTask {
		return nil
	}
	return &TranscriptionTraits{Streams: params["mode"] == "streaming", WAV: true, Formats: []string{"json"}}
}
