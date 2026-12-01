package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/internal/voices"
	"github.com/nickheyer/nebu/pkg/datalayer"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
)

// Where voices are listed, made and removed in OpenAI's form, over the same store the daemon's API keeps
const voicesPath = "/v1/audio/voices"

// OpenAI's names for how a voice was made, with one more for a model's own
var voiceTypes = map[v1.VoiceKind]string{
	v1.VoiceKind_VOICE_KIND_CLONED:   "audio_sample",
	v1.VoiceKind_VOICE_KIND_DESIGNED: "prompt",
	v1.VoiceKind_VOICE_KIND_PRESET:   "preset",
}

// A voice as the API answers it
func voiceObject(v *v1.Voice) map[string]any {
	out := map[string]any{
		"id":         v.GetId(),
		"object":     "audio.voice",
		"name":       v.GetName(),
		"type":       voiceTypes[v.GetKind()],
		"created_at": v.GetCreatedAt().AsTime().Unix(),
		"shared":     v.GetShared(),
		"mine":       v.GetMine(),
	}
	for name, value := range map[string]string{"model": v.GetModel(), "language": v.GetLanguage(), "prompt": v.GetInstructions(), "ref_text": v.GetTranscript(), "preset": v.GetPreset(), "description": v.GetDescription(), "error": v.GetError()} {
		if value != "" {
			out[name] = value
		}
	}
	if s := v.GetSample(); s != nil {
		out["seconds"] = s.GetSeconds()
	}
	return out
}

// The failure a voice error stands for
func voiceFailure(err error) chat.Failure {
	switch {
	case errors.Is(err, voices.ErrUnknownVoice):
		return chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: err.Error()}
	case errors.Is(err, voices.ErrUnavailable):
		return chat.Failure{Status: http.StatusServiceUnavailable, Code: chat.CodeModelUnavailable, Message: err.Error()}
	case errors.Is(err, voices.ErrVoice):
		return chat.Failure{Status: http.StatusBadRequest, Code: chat.CodeInvalidRequest, Message: err.Error()}
	}
	return failureOf(err)
}

// Lists the caller's voices with GET and makes one with POST
func (g *Gateway) voicesRoot(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	who := identityOf(r)
	switch {
	case g.voices == nil:
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: "this gateway keeps no voices"})
	case r.Method == http.MethodGet:
		list, err := g.voices.List(r.Context(), who.account)
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		data := make([]map[string]any, 0, len(list))
		for _, v := range list {
			data = append(data, voiceObject(v))
		}
		chat.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	case r.Method == http.MethodPost:
		v, sample, text, err := voiceRequest(r)
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		made, err := g.voices.Create(r.Context(), who.account, v, sample, text, who.share)
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		chat.WriteJSON(w, http.StatusOK, voiceObject(made))
	default:
		client.Error(w, chat.Failure{Status: http.StatusMethodNotAllowed, Code: chat.CodeInvalidRequest, Message: "voices are listed with GET and made with POST"})
	}
}

// Reads the voice a POST makes: a form with a recording for a cloned one, as OpenAI's and vLLM-Omni's clients send it,
// or a JSON object for one designed from a description or named after a model's own
func voiceRequest(r *http.Request) (*v1.Voice, []byte, string, error) {
	body, err := readBody(nil, r)
	if err != nil {
		return nil, nil, "", err
	}
	if f, err := parseForm(r.Header.Get("Content-Type"), body); err == nil {
		v := &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_CLONED, Name: f.value("name"), Model: f.value("model"), Language: f.value("language"), Transcript: firstOf(f.value("ref_text"), f.value("transcript")),
			Instructions: firstOf(f.value("instructions"), f.value("speaker_description")), Consent: f.value("consent"), Description: f.value("description"), Shared: f.value("shared") == "true"}
		var sample []byte
		for _, name := range []string{"audio_sample", "file", "sample"} {
			if files := f.files[name]; len(files) > 0 {
				sample = files[0]
				break
			}
		}
		return v, sample, "", nil
	}
	var in struct {
		Type        string            `json:"type"`
		Name        string            `json:"name"`
		Prompt      string            `json:"prompt"`
		Model       string            `json:"model"`
		Language    string            `json:"language"`
		ScriptHint  string            `json:"script_hint"`
		Preset      string            `json:"preset"`
		Description string            `json:"description"`
		Shared      bool              `json:"shared"`
		Speed       float64           `json:"speed"`
		Params      map[string]string `json:"params"`
	}
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, nil, "", bad("a voice is made from a form holding a recording or from a JSON object: %v", err)
	}
	v := &v1.Voice{Name: in.Name, Instructions: in.Prompt, Language: in.Language, Preset: in.Preset, Description: in.Description, Shared: in.Shared, Speed: in.Speed, Params: in.Params}
	// OpenAI's own clients send auto for the model that designs, which here is whichever route speaks
	if in.Model != "auto" {
		v.Model = in.Model
	}
	switch in.Type {
	case "prompt", "":
		v.Kind = v1.VoiceKind_VOICE_KIND_DESIGNED
		if in.Preset != "" && in.Prompt == "" {
			v.Kind = v1.VoiceKind_VOICE_KIND_PRESET
		}
	case "preset":
		v.Kind = v1.VoiceKind_VOICE_KIND_PRESET
	default:
		return nil, nil, "", bad("a voice of type %q is not made from JSON: prompt and preset are, and audio_sample from a form holding the recording", in.Type)
	}
	return v, nil, in.ScriptHint, nil
}

// Answers one voice, its clip, or its removal
func (g *Gateway) voiceByID(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	who := identityOf(r)
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, voicesPath), "/")
	ref, sub, _ := strings.Cut(rest, "/")
	ref, _ = url.PathUnescape(ref)
	switch {
	case g.voices == nil:
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: "this gateway keeps no voices"})
	case r.Method == http.MethodGet && sub == "":
		v, err := g.voices.Get(r.Context(), who.account, ref)
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		chat.WriteJSON(w, http.StatusOK, voiceObject(v))
	case r.Method == http.MethodGet && sub == "sample":
		sample, data, err := g.voices.Sample(r.Context(), who.account, ref)
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		w.Header().Set("Content-Type", sample.GetMediaType())
		w.WriteHeader(http.StatusOK)
		w.Write(data)
	case r.Method == http.MethodDelete && sub == "":
		v, err := g.voices.Get(r.Context(), who.account, ref)
		if err == nil {
			err = g.voices.Delete(r.Context(), who.account, v.GetId())
		}
		if err != nil {
			client.Error(w, voiceFailure(err))
			return
		}
		chat.WriteJSON(w, http.StatusOK, map[string]any{"id": v.GetId(), "object": "audio.voice", "deleted": true})
	default:
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: "no such voice endpoint"})
	}
}

// What the gateway reads of the families of instances that speak, which a reader may leave out
type speechFamilies interface {
	// The speech family of the model the instance serves, empty for an instance this node does not run or a model of no family
	SpeechFamily(instanceID string) string
}

// The ready routes that speak, each with what its model's family lets a voice say, and the ready ones that transcribe
func (g *Gateway) SpeechRoutes() ([]*v1.SpeechRoute, []string) {
	if g == nil {
		return nil, nil
	}
	var speaks []*v1.SpeechRoute
	var transcribes []string
	for _, rt := range g.pools.Routes() {
		if rt.GetStatus().GetState() != v1.RouteState_ROUTE_STATE_READY {
			continue
		}
		caps := g.capabilities(rt)
		if slices.Contains(caps, runtimes.CapabilityTranscription) {
			transcribes = append(transcribes, rt.GetName())
		}
		if !slices.Contains(caps, runtimes.CapabilitySpeech) {
			continue
		}
		route := &v1.SpeechRoute{Name: rt.GetName()}
		if pool, ok := g.routePool(rt); ok {
			for _, ep := range g.store.Endpoints(pool.ID, nil) {
				instance := ep.Labels()[datalayer.LabelInstance]
				if f, ok := g.instances.(speechFamilies); ok && route.Family == nil {
					if id := f.SpeechFamily(instance); id != "" {
						route.Family = speech.Of(id).Proto()
					}
				}
				if s, ok := g.instances.(speechInstances); ok && len(route.Presets) == 0 {
					if t := s.Speech(instance); t != nil {
						route.Presets = slices.Clone(t.Presets)
					}
				}
			}
		}
		// A route whose model no instance here speaks for is its runtime's to describe, by the family its pool's
		// model is named for: a server joined by address, or one another member runs. A provider's, and anything
		// else that says nothing, is taken to do whatever it is asked, its refusal being the answer
		if route.Family == nil {
			if pool, ok := g.routePool(rt); ok {
				if r, ok := g.runtimes.(speechRuntimes); ok {
					if id := r.SpeechFamily(pool.Runtime, pool.Model); id != "" {
						route.Family = speech.Of(id).Proto()
					}
					if t := r.Speech(pool.Runtime, pool.Model); t != nil && len(route.Presets) == 0 {
						route.Presets = slices.Clone(t.Presets)
					}
				}
			}
		}
		if route.Family == nil {
			route.Family = speech.Fallback().Proto()
		}
		speaks = append(speaks, route)
	}
	return speaks, transcribes
}

// An in process client whose requests act for an account, its voices, traces, budget and provider credentials, where
// Client's act for the daemon itself
func (g *Gateway) ClientAs(origin string, who identity) *http.Client {
	return &http.Client{Transport: &localTransport{handler: g.mux, origin: origin, caller: &who}}
}

// An in process client acting for whoever a request's credential names, so that what it asks for is spoken in that
// account's voices and kept among its traces. The daemon itself where credentials are off or the header names nobody,
// which a caller already let in by the API is
func (g *Gateway) ClientFor(origin string, h http.Header) *http.Client {
	if g.guard.Enabled() {
		if id, ok := g.guard.Identify(h); ok {
			return g.ClientAs(origin, credentialed(id))
		}
	}
	return g.Client(origin)
}

// The route that speaks when a request names none: the one the settings name when it is ready, the first ready one
// otherwise, empty when nothing speaks
func (g *Gateway) DefaultSpeechRoute() string {
	if g == nil {
		return ""
	}
	speaks, _ := g.SpeechRoutes()
	ready := func(name string) bool {
		return slices.ContainsFunc(speaks, func(r *v1.SpeechRoute) bool { return r.GetName() == name })
	}
	if d := g.voiceDefaults().GetSpeechModel(); d != "" && ready(d) {
		return d
	}
	if len(speaks) > 0 {
		return speaks[0].GetName()
	}
	return ""
}

// The route that transcribes when a request names none, chosen as the one that speaks is
func (g *Gateway) DefaultTranscriptionRoute() string {
	if g == nil {
		return ""
	}
	_, transcribes := g.SpeechRoutes()
	if d := g.voiceDefaults().GetTranscriptionModel(); d != "" && slices.Contains(transcribes, d) {
		return d
	}
	if len(transcribes) > 0 {
		return transcribes[0]
	}
	return ""
}

// Reads a recording a caller links to, over the client that guards what the gateway reaches outward
func (g *Gateway) FetchClip(ctx context.Context, link string) ([]byte, error) {
	if !strings.HasPrefix(link, "http://") && !strings.HasPrefix(link, "https://") {
		return nil, fmt.Errorf("%s is no http or https link", link)
	}
	return g.fetchClip(ctx, link)
}
