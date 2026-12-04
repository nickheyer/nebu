package runtimes

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/nebu/pkg/formats/gguf"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/triage"
)

// Queue and running gauges from the metrics endpoint, KV use and cells from the slot listing, adapters from their listing
func (LlamaCpp) Metrics() *v1.MetricNames {
	return &v1.MetricNames{
		QueuedRequests:  "llamacpp:requests_deferred",
		RunningRequests: "llamacpp:requests_processing",
		SlotsPath:       "/slots",
		AdaptersPath:    "/lora-adapters",
		AdaptersFormat:  "llamacpp",
		WorkCounter:     "llamacpp:n_decode_total",
		MetricsPath:     "/metrics",
		HealthPath:      "/health",
	}
}

func (LlamaCpp) MetricsPort(_ map[string]string, port int) int { return port }

func (LlamaCpp) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (LlamaCpp) GRPCPort(map[string]string, int) int { return 0 }

func (LlamaCpp) PortSpan(Launch) int { return 1 }

// One rank, llama.cpp serving its slots from one process
func (LlamaCpp) Ranks(map[string]string) int { return 1 }

// One, llama.cpp keeping every expert of a layer on the devices the layer splits over
func (LlamaCpp) ExpertParallel(map[string]string) int { return 1 }

// Server slots, zero until the count llama.cpp picked for n_parallel -1 is read from its log
func (LlamaCpp) Capacity(params map[string]string) uint32 {
	if n := paramInt(params, "n_parallel"); n > 0 {
		return uint32(n)
	}
	return 0
}

// Cells of the whole pool, unified or split into slot shares, which no llama.cpp response states
func (LlamaCpp) KVCapacity(params map[string]string, plan *v1.MemoryPlan) uint32 {
	if n := paramInt(params, "n_ctx"); n > 0 {
		return uint32(n)
	}
	if n := paramInt(plan.GetParams(), "n_ctx"); n > 0 {
		return uint32(n)
	}
	if per, slots := paramInt(params, "kv_unified_per_slot"), paramInt(params, "n_parallel"); paramOn(params, "kv_unified") && per > 0 && slots > 0 {
		return uint32(per * slots)
	}
	return 0
}

// Switches the adapters loaded at launch when the launch loaded any
func (LlamaCpp) Adapters(endpoint string, params map[string]string) AdapterClient {
	if strings.TrimSpace(params["lora"]) == "" && strings.TrimSpace(params["lora_scaled"]) == "" {
		return nil
	}
	return llamaAdapters{base: endpoint}
}

func (LlamaCpp) Sleeper(string, map[string]string) SleepClient { return nil }

// The template file or text the params name, or the renderer llama.cpp falls back to with jinja off
func (LlamaCpp) TemplateOverride(params map[string]string) (string, string) {
	if params["jinja"] == "off" {
		return "llama.cpp's renderer without jinja", ""
	}
	if file := strings.TrimSpace(params["chat_template_file"]); file != "" {
		return "", file
	}
	return strings.TrimSpace(params["chat_template"]), ""
}

// Context one slot holds, the whole pool when unified, rerank or embedding alone for those modes, else the projector's modalities
func (LlamaCpp) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	inv.ContextLength = llamaSlotContext(in, params)
	switch {
	case paramOn(params, "reranking"), paramOn(params, "embedding") && strings.TrimSpace(params["pooling"]) == "rank":
		inv.Modalities = []string{ModalityRerank}
		return inv, nil
	case paramOn(params, "embedding"):
		inv.Modalities = []string{ModalityEmbedding}
		return inv, nil
	}
	inv.Modalities = []string{"text"}
	if mmproj := strings.TrimSpace(params["mmproj"]); mmproj != "" {
		more, err := projectorModalities(mmproj)
		if err != nil {
			return nil, err
		}
		inv.Modalities = append(inv.Modalities, more...)
		// The server answers chat only for a model with a chat template
		if speaks, _ := projectorSpeech(mmproj); speaks {
			if !llamaTemplated(in) {
				inv.Modalities = nil
			}
			inv.Modalities = append(inv.Modalities, ModalitySpeech)
		}
	}
	return inv, nil
}

// GGUF keys: a projector that writes audio, one that hears, and a model's chat template.
const (
	llamaWritesAudioKey = gguf.KeyWritesAudio
	llamaHearsKey       = "clip.has_audio_encoder"
	llamaTemplateKey    = "tokenizer.chat_template"
)

// Whether a projector file writes audio and whether it hears.
func projectorSpeech(path string) (speaks, hears bool) {
	meta, _ := ggufMetadata(path)
	return meta[llamaWritesAudioKey] == "true", meta[llamaHearsKey] == "true"
}

// Whether the launch's model carries a chat template, true when its header cannot be read.
func llamaTemplated(in Launch) bool {
	for _, sa := range in.Model.GetArtifacts() {
		if sa.GetArtifact().GetRole() != v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			continue
		}
		meta, err := ggufMetadata(sa.GetPath())
		return err != nil || meta[llamaTemplateKey] != ""
	}
	return true
}

func (LlamaCpp) Audio(_ map[string]string, inv *v1.RuntimeInventory) ([]string, bool) {
	modalities := inv.GetModalities()
	speaks := slices.Contains(modalities, ModalitySpeech)
	var caps []string
	if speaks {
		caps = append(caps, CapabilitySpeech)
	}
	if slices.Contains(modalities, "audio") {
		caps = append(caps, CapabilityTranscription)
	}
	return caps, !speaks || slices.Contains(modalities, "text")
}

// A speech setting, listed as a launch param is.
func speechSetting(name, label string, typ v1.ParamType, min, max, step float64, description string) *v1.Param {
	return &v1.Param{Name: name, Label: label, Type: typ, Min: min, Max: max, Step: step, Group: "Generation", Description: description}
}

// The members llama-server's speech request reads for every model.
func llamaSpeechSettings() []*v1.Param {
	return []*v1.Param{
		speechSetting("temperature", "Temperature", v1.ParamType_PARAM_TYPE_FLOAT, 0, 2, 0.05, "0 samples greedily"),
		speechSetting("top_p", "Top p", v1.ParamType_PARAM_TYPE_FLOAT, 0, 1, 0.01, ""),
		speechSetting("top_k", "Top k", v1.ParamType_PARAM_TYPE_INT, 0, 0, 1, ""),
		speechSetting("repeat_penalty", "Repeat penalty", v1.ParamType_PARAM_TYPE_FLOAT, 0, 0, 0.01, ""),
		speechSetting("n_predict", "Max frames", v1.ParamType_PARAM_TYPE_INT, 1, 0, 1, "Maximum audio frames per request"),
		speechSetting("loudness", "Loudness", v1.ParamType_PARAM_TYPE_FLOAT, 0, 0, 1, "target loudness in LUFS, below zero"),
		speechSetting("cfg_scale", "Guidance scale", v1.ParamType_PARAM_TYPE_FLOAT, 0, 0, 0.1, ""),
		speechSetting("flow_steps", "Flow steps", v1.ParamType_PARAM_TYPE_INT, 1, 1024, 1, ""),
		speechSetting("raw_prompt", "Raw prompt", v1.ParamType_PARAM_TYPE_BOOL, 0, 0, 0, "give the model the text as written, skipping its template"),
	}
}

// A launch whose projector writes audio speaks. The server encodes wav and pcm, and names pcm's rate only in a
// Content-Type the gateway does not read, so wav is listed alone. It lists its voices among /props.
func (LlamaCpp) Speech(params map[string]string, _ *v1.Descriptor) *SpeechTraits {
	mmproj := strings.TrimSpace(params["mmproj"])
	if mmproj == "" {
		return nil
	}
	speaks, hears := projectorSpeech(mmproj)
	if !speaks {
		return nil
	}
	return &SpeechTraits{Reference: hears, Language: true, Seeds: true, Extras: true, Formats: []string{"wav"},
		Params: llamaSpeechSettings(), Queries: []SpeechQuery{VoicesAt("/props")}, Wire: llamaWire}
}

// Every setting is a member of the request, a language is lang, and a clip is bare base64 with its words beside it.
func llamaWire(_ *SpeechTraits, fields map[string]json.RawMessage) map[string]json.RawMessage {
	out := liftAll(fields)
	for from, to := range map[string]string{"language": "lang", "ref_text": "speaker_ref_text", "ref_audio": "speaker_ref_b64"} {
		if v, held := out[from]; held {
			delete(out, from)
			out[to] = v
		}
	}
	if clip, held := out["speaker_ref_b64"]; held {
		out["speaker_ref_b64"] = bareClip(clip)
	}
	return out
}

// The server turns a recording into a chat and answers json alone.
func (LlamaCpp) Transcription(params map[string]string, _ *v1.Descriptor) *TranscriptionTraits {
	if strings.TrimSpace(params["mmproj"]) == "" {
		return nil
	}
	return &TranscriptionTraits{Formats: []string{"json"}}
}

// Tokens one slot holds, the trained length per slot until llama.cpp's own context is recorded
func llamaSlotContext(in Launch, params map[string]string) uint32 {
	pool := paramInt(params, "n_ctx")
	if pool <= 0 {
		return uint32(trained(in))
	}
	if paramOn(params, "kv_unified") {
		if per := paramInt(params, "kv_unified_per_slot"); per > 0 {
			return uint32(min(per, pool))
		}
		return uint32(pool)
	}
	return uint32(pool / max(paramInt(params, "n_parallel"), 1))
}

// llama-server names the port it could not bind as port N
var llamaBindRe = regexp.MustCompile(`port[:=]?\s*(\d+)`)

func (LlamaCpp) PortRule() triage.Rule {
	return triage.Rule{
		ID:      portRuleID,
		Summary: "llama.cpp found its port taken by another process",
		Hint:    "reserve another port and launch again",
		Match: func(line string) (map[string]string, bool) {
			lower := strings.ToLower(line)
			if !strings.Contains(lower, "address already in use") && !strings.Contains(lower, "couldn't bind") && !strings.Contains(lower, "couldn’t bind") {
				return nil, false
			}
			if m := llamaBindRe.FindStringSubmatch(lower); m != nil {
				return map[string]string{"port": m[1]}, true
			}
			return nil, true
		},
	}
}
