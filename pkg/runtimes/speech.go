package runtimes

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// Route capabilities beside chat.
const (
	CapabilitySpeech   = "speech"
	CapabilityRealtime = "realtime"
)

// Inventory modalities of a launch that speaks or transcribes.
const (
	ModalitySpeech        = "speech"
	ModalityTranscription = "transcription"
)

// What a speech endpoint takes beyond OpenAI's text and voice name.
type SpeechTraits struct {
	// ref_audio and ref_text carry a clip to speak from.
	Reference bool
	// ref_audio is refused without ref_text.
	Transcript bool
	// instructions are read.
	Instructions bool
	// language is read.
	Language bool
	// pcm and wav are answered as they are made.
	Streams bool
	// seed is read.
	Seeds bool
	// extra_params are passed to the model.
	Extras bool
	// A voice name the endpoint does not list is still sent.
	AnyVoice bool
	// Response formats the endpoint encodes.
	Formats []string
	// Sample rate of its pcm, zero when only its answers say.
	Rate int
	// Settings a request or a voice may carry in extra_params.
	Params []*v1.Param
	// Voices the endpoint speaks in by itself.
	Voices []*v1.ModelVoice
	// Languages the endpoint takes, empty when it takes any or does not say.
	Languages []string
	// What the running server is asked about itself.
	Queries []SpeechQuery
	// Settings the endpoint reads as members of the request instead of in extra_params.
	Members []string
	// Rewrites a request body into the endpoint's own members, nil for one that reads the gateway's.
	Wire func(t *SpeechTraits, fields map[string]json.RawMessage) map[string]json.RawMessage
}

// One GET a running server answers about its speech endpoint, read into the route's traits.
type SpeechQuery struct {
	Path string
	Read func(body []byte, t *SpeechTraits)
}

// Body writes a request in the gateway's terms as the endpoint reads it.
func (t *SpeechTraits) Body(fields map[string]json.RawMessage) map[string]json.RawMessage {
	if t == nil {
		return fields
	}
	// Some model configs use English language names while callers use ISO codes.
	// Only translate to a value the actual model lists.
	var name string
	if json.Unmarshal(fields["language"], &name) == nil && name != "" && len(t.Languages) > 0 {
		if tag, err := language.Parse(name); err == nil {
			base, _ := tag.Base()
			word := display.English.Languages().Name(language.Make(base.String()))
			for _, accepted := range t.Languages {
				if strings.EqualFold(accepted, word) {
					fields = maps.Clone(fields)
					fields["language"], _ = json.Marshal(accepted)
					break
				}
			}
		}
	}
	if len(t.Members) > 0 {
		fields = liftMembers(fields, t.Members)
	}
	if t.Wire != nil {
		fields = t.Wire(t, fields)
	}
	return fields
}

// Moves the named settings out of extra_params to the request itself, a member already set winning.
func liftMembers(fields map[string]json.RawMessage, names []string) map[string]json.RawMessage {
	var extra map[string]json.RawMessage
	if json.Unmarshal(fields["extra_params"], &extra) != nil || len(extra) == 0 {
		return fields
	}
	out := maps.Clone(fields)
	for _, name := range names {
		v, ok := extra[name]
		if !ok {
			continue
		}
		delete(extra, name)
		if _, set := out[name]; !set {
			out[name] = v
		}
	}
	if len(extra) == 0 {
		delete(out, "extra_params")
	} else {
		out["extra_params"], _ = json.Marshal(extra)
	}
	return out
}

// Moves every setting out of extra_params to the request itself, a member already set winning.
func liftAll(fields map[string]json.RawMessage) map[string]json.RawMessage {
	out := maps.Clone(fields)
	var extra map[string]json.RawMessage
	if json.Unmarshal(fields["extra_params"], &extra) == nil {
		for name, v := range extra {
			if _, set := out[name]; !set {
				out[name] = v
			}
		}
	}
	delete(out, "extra_params")
	return out
}

// The base64 of a clip sent as a data URL, the value itself otherwise.
func bareClip(clip json.RawMessage) json.RawMessage {
	var url string
	if json.Unmarshal(clip, &url) == nil {
		if _, data, ok := strings.Cut(url, ";base64,"); ok {
			out, _ := json.Marshal(data)
			return out
		}
	}
	return clip
}

// Where OpenAI-shaped servers list voices.
const voicesPath = "/v1/audio/voices"

// VoicesAt asks a path for the voices a server lists, which join the ones already known.
func VoicesAt(path string) SpeechQuery {
	return SpeechQuery{Path: path, Read: func(body []byte, t *SpeechTraits) {
		voices := slices.Clone(t.Voices)
		for _, v := range ReadVoices(body) {
			if !slices.ContainsFunc(voices, func(have *v1.ModelVoice) bool { return have.GetName() == v.GetName() }) {
				voices = append(voices, v)
			}
		}
		t.Voices = voices
	}}
}

// ReadVoices reads a voice listing: a bare list or one under data, voices or speakers, each item a name or an object.
func ReadVoices(raw []byte) []*v1.ModelVoice {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		var doc map[string]json.RawMessage
		if json.Unmarshal(raw, &doc) != nil {
			return nil
		}
		for _, key := range []string{"data", "voices", "speakers"} {
			var list []json.RawMessage
			if json.Unmarshal(doc[key], &list) == nil {
				items = append(items, list...)
			}
		}
	}
	var out []*v1.ModelVoice
	seen := map[string]bool{}
	for _, item := range items {
		var name string
		v := &v1.ModelVoice{}
		if json.Unmarshal(item, &name) == nil {
			v.Name = name
		} else {
			var said map[string]any
			if json.Unmarshal(item, &said) != nil {
				continue
			}
			word := func(keys ...string) string {
				for _, k := range keys {
					if s, ok := said[k].(string); ok && strings.TrimSpace(s) != "" {
						return strings.TrimSpace(s)
					}
				}
				return ""
			}
			v = &v1.ModelVoice{Name: word("id", "voice_id", "name"), Label: word("label", "display_name", "name"), Language: word("language", "lang", "locale"), Gender: word("gender"), Description: word("description")}
		}
		if v.Name = strings.TrimSpace(v.GetName()); v.Name == "" || seen[v.Name] {
			continue
		}
		seen[v.Name] = true
		if v.Label == "" {
			v.Label = v.Name
		}
		out = append(out, v)
	}
	return out
}

// Request members the gateway fills itself, which are no settings of a voice.
var speechOwnMembers = []string{"input", "model", "voice", "speaker", "response_format", "stream", "stream_format", "instructions", "language", "ref_audio", "ref_text", "seed", "extra_params"}

// SchemaAt asks a server for its OpenAPI document and reads the scalar members of the speech request as settings
// the endpoint takes as members.
func SchemaAt(path string) SpeechQuery {
	return SpeechQuery{Path: path, Read: func(body []byte, t *SpeechTraits) {
		t.takes(openAPIParams(body, "/v1/audio/speech"))
	}}
}

// Adds settings the endpoint takes as members of the request.
func (t *SpeechTraits) takes(params []*v1.Param) {
	for _, p := range params {
		if !slices.ContainsFunc(t.Params, func(have *v1.Param) bool { return have.GetName() == p.GetName() }) {
			t.Params = append(t.Params, p)
		}
		t.Members = append(t.Members, p.GetName())
	}
}

type openAPISchema struct {
	Ref         string                    `json:"$ref"`
	Type        any                       `json:"type"`
	Title       string                    `json:"title"`
	Description string                    `json:"description"`
	Default     any                       `json:"default"`
	Enum        []any                     `json:"enum"`
	Minimum     *float64                  `json:"minimum"`
	Maximum     *float64                  `json:"maximum"`
	AnyOf       []openAPISchema           `json:"anyOf"`
	Properties  map[string]*openAPISchema `json:"properties"`
}

// The scalar members a POST body takes at a path, by an OpenAPI document.
func openAPIParams(raw []byte, path string) []*v1.Param {
	var doc struct {
		Paths map[string]struct {
			Post struct {
				RequestBody struct {
					Content map[string]struct {
						Schema openAPISchema `json:"schema"`
					} `json:"content"`
				} `json:"requestBody"`
			} `json:"post"`
		} `json:"paths"`
		Components struct {
			Schemas map[string]*openAPISchema `json:"schemas"`
		} `json:"components"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	body := doc.Paths[path].Post.RequestBody.Content["application/json"].Schema
	return schemaParams(&body, doc.Components.Schemas)
}

// The scalar members of a speech request, by the JSON schema of the request alone.
func requestParams(raw []byte) []*v1.Param {
	var doc struct {
		openAPISchema
		Defs map[string]*openAPISchema `json:"$defs"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	return schemaParams(&doc.openAPISchema, doc.Defs)
}

// The scalar members of a speech request schema that are not OpenAI's, as settings. defs resolves references.
func schemaParams(schema *openAPISchema, defs map[string]*openAPISchema) []*v1.Param {
	resolve := func(s *openAPISchema) *openAPISchema {
		for i := 0; s != nil && s.Ref != "" && i < 8; i++ {
			s = defs[s.Ref[strings.LastIndex(s.Ref, "/")+1:]]
		}
		return s
	}
	if schema = resolve(schema); schema == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(schema.Properties))
	var out []*v1.Param
	for _, name := range names {
		if slices.Contains(speechOwnMembers, name) {
			continue
		}
		prop := resolve(schema.Properties[name])
		if prop == nil {
			continue
		}
		// An optional member is its type or null
		typed := prop
		for i := range prop.AnyOf {
			if alt := resolve(&prop.AnyOf[i]); alt != nil && alt.Type != "null" && alt.Type != nil {
				typed = alt
				break
			}
		}
		p := &v1.Param{Name: name, Label: prop.Title, Description: prop.Description, Group: "Generation", Advanced: true}
		switch typed.Type {
		case "integer":
			p.Type, p.Step = v1.ParamType_PARAM_TYPE_INT, 1
		case "number":
			p.Type = v1.ParamType_PARAM_TYPE_FLOAT
		case "boolean":
			p.Type = v1.ParamType_PARAM_TYPE_BOOL
		case "string":
			p.Type = v1.ParamType_PARAM_TYPE_STRING
		default:
			continue
		}
		if p.Label == "" {
			p.Label = strings.ReplaceAll(name, "_", " ")
		}
		for _, bound := range []*openAPISchema{prop, typed} {
			if bound.Minimum != nil {
				p.Min = *bound.Minimum
			}
			if bound.Maximum != nil {
				p.Max = *bound.Maximum
			}
			for _, e := range bound.Enum {
				if s, ok := e.(string); ok {
					p.Choices = append(p.Choices, s)
				}
			}
		}
		p.Default = scalarText(prop.Default)
		out = append(out, p)
	}
	return out
}

// A JSON scalar as a param's text, empty for null and for anything else.
func scalarText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return ""
}

// A setting named by a JSON value, typed by it and resting on it.
func settingOf(name string, value any) *v1.Param {
	p := &v1.Param{Name: name, Label: strings.ReplaceAll(name, "_", " "), Group: "Generation", Default: scalarText(value)}
	switch v := value.(type) {
	case bool:
		p.Type = v1.ParamType_PARAM_TYPE_BOOL
	case float64:
		p.Type = v1.ParamType_PARAM_TYPE_FLOAT
		if v == float64(int64(v)) && !strings.ContainsAny(p.Default, ".e") {
			p.Type, p.Step = v1.ParamType_PARAM_TYPE_INT, 1
		}
	case string:
		p.Type = v1.ParamType_PARAM_TYPE_STRING
	default:
		return nil
	}
	return p
}

// What a transcription endpoint does.
type TranscriptionTraits struct {
	// Languages it hears, empty when it hears any or does not say.
	Languages []string
	// It answers in English at the translations path.
	Translates bool
	// It streams the words as it writes them.
	Streams bool
	// It times segments or words when asked.
	Timestamps bool
	// It reads WAV only, so the gateway converts any other recording first.
	WAV bool
	// Response formats it answers of json, text, verbose_json, srt and vtt, empty for all.
	Formats []string
}

// A runtime whose launches may transcribe.
type TranscriptionServer interface {
	// Nil when the launch serves no transcription endpoint.
	Transcription(params map[string]string, d *v1.Descriptor) *TranscriptionTraits
}

var OpenAISpeechFormats = []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}

// OpenAISpeech is what an endpoint that says nothing of itself is taken to be.
func OpenAISpeech() *SpeechTraits {
	return &SpeechTraits{Instructions: true, Streams: true, AnyVoice: true, Formats: slices.Clone(OpenAISpeechFormats), Rate: 24000, Queries: []SpeechQuery{VoicesAt(voicesPath)}}
}

// Whether the endpoint encodes a response format.
func (t *SpeechTraits) Encodes(format string) bool {
	return t != nil && slices.Contains(t.Formats, format)
}

// A runtime whose launches may speak.
type SpeechServer interface {
	// Nil when the launch serves no speech endpoint.
	Speech(params map[string]string, d *v1.Descriptor) *SpeechTraits
}
