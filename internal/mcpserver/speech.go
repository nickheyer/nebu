package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/pkg/audio"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type speakIn struct {
	Text         string  `json:"text" jsonschema:"what to say"`
	Model        string  `json:"model,omitempty" jsonschema:"Speech route. Omit to use the voice route or the default."`
	Voice        string  `json:"voice,omitempty" jsonschema:"Voice name or ID from list_voices, or a built-in model voice name"`
	Instructions string  `json:"instructions,omitempty" jsonschema:"Voice style instructions supported by the model. See list_speech_routes."`
	Language     string  `json:"language,omitempty" jsonschema:"the language of the text, as a name or a code"`
	Speed        float64 `json:"speed,omitempty" jsonschema:"speaking rate, 1 when left out"`
	// Settings ride a request as extra_params, each under the name the route's model lists it by
	Params map[string]any `json:"params,omitempty" jsonschema:"Request settings that override the saved voice settings. Use parameter names from list_speech_routes."`
	Format string         `json:"format,omitempty" jsonschema:"Audio format: mp3 (default), wav, flac, opus or another supported format"`
}

type transcribeIn struct {
	Audio    string `json:"audio,omitempty" jsonschema:"the recording as base64. One of audio, url or voice"`
	URL      string `json:"url,omitempty" jsonschema:"a link to the recording, which the daemon fetches"`
	Voice    string `json:"voice,omitempty" jsonschema:"Saved voice name or ID whose reference clip will be transcribed"`
	Model    string `json:"model,omitempty" jsonschema:"transcription route, the default one when empty"`
	Language string `json:"language,omitempty" jsonschema:"the language spoken, when known"`
	Prompt   string `json:"prompt,omitempty" jsonschema:"words likely to be said, such as names, to spell them right"`
}

type listVoicesIn struct {
	Query string `json:"query,omitempty" jsonschema:"Match every query word against voice name, model or description"`
}

type voiceRefIn struct {
	ID string `json:"id" jsonschema:"a voice's id or its name"`
}

type voiceIn struct {
	Name         string         `json:"name,omitempty" jsonschema:"Voice name to use in requests"`
	Kind         string         `json:"kind,omitempty" jsonschema:"cloned, designed or preset. Inferred from the supplied fields when omitted."`
	Model        string         `json:"model,omitempty" jsonschema:"Speech route. Omit to allow any compatible route."`
	Language     string         `json:"language,omitempty"`
	Transcript   string         `json:"transcript,omitempty" jsonschema:"Recording transcript. Generated automatically for cloned voices when omitted."`
	Instructions string         `json:"instructions,omitempty" jsonschema:"Voice design or style instructions for a cloned voice"`
	Preset       string         `json:"preset,omitempty" jsonschema:"the model's own name for a preset voice"`
	Speed        float64        `json:"speed,omitempty"`
	Params       map[string]any `json:"params,omitempty" jsonschema:"Model settings as numbers, booleans or strings. See list_speech_routes for names. Values are validated against the route limits when it is ready. On update_voice, replaces all saved voice settings."`
	Description  string         `json:"description,omitempty"`
	Shared       *bool          `json:"shared,omitempty" jsonschema:"Share this voice with all accounts"`
	Consent      string         `json:"consent,omitempty" jsonschema:"who agreed to their voice being copied and how"`
	Sample       string         `json:"sample,omitempty" jsonschema:"the recording as base64, one person speaking"`
	SampleURL    string         `json:"sample_url,omitempty" jsonschema:"a link to the recording, which the daemon fetches"`
}

type createVoiceIn struct {
	voiceIn
	Text string `json:"text,omitempty" jsonschema:"Text for the generated voice sample"`
}

type updateVoiceIn struct {
	ID string `json:"id" jsonschema:"the voice's id or its name"`
	voiceIn
}

var voiceKinds = map[string]v1.VoiceKind{"": v1.VoiceKind_VOICE_KIND_UNSPECIFIED, "cloned": v1.VoiceKind_VOICE_KIND_CLONED, "designed": v1.VoiceKind_VOICE_KIND_DESIGNED, "preset": v1.VoiceKind_VOICE_KIND_PRESET}

// The recording a tool was given, as base64 or as a link the gateway fetches through its outbound guard. The server
// reads no file of its host
func (n *nebu) recording(ctx context.Context, encoded, link string) ([]byte, error) {
	switch {
	case encoded != "" && link != "":
		return nil, fmt.Errorf("give the recording as base64 or as a link, not both")
	case link != "":
		data, err := n.d.Gateway.FetchClip(ctx, link)
		if err != nil {
			return nil, fmt.Errorf("the recording at %s: %w", link, err)
		}
		return data, nil
	case encoded != "":
		if data, _, ok := audio.ParseDataURL(encoded); ok {
			return data, nil
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil {
			return nil, fmt.Errorf("the recording is not base64: %w", err)
		}
		return data, nil
	}
	return nil, nil
}

// Lays what a tool was given over a voice, leaving what it left out
func (in voiceIn) over(v *v1.Voice) error {
	kind, ok := voiceKinds[strings.ToLower(in.Kind)]
	if !ok {
		return fmt.Errorf("kind %q is not cloned, designed or preset", in.Kind)
	}
	if kind != v1.VoiceKind_VOICE_KIND_UNSPECIFIED {
		v.Kind = kind
	}
	for _, f := range []struct {
		to   *string
		from string
	}{{&v.Name, in.Name}, {&v.Model, in.Model}, {&v.Language, in.Language}, {&v.Transcript, in.Transcript}, {&v.Instructions, in.Instructions}, {&v.Preset, in.Preset}, {&v.Description, in.Description}, {&v.Consent, in.Consent}} {
		if f.from != "" {
			*f.to = f.from
		}
	}
	if in.Speed != 0 {
		v.Speed = in.Speed
	}
	if in.Params != nil {
		v.Params = map[string]string{}
		for name, value := range in.Params {
			switch value := value.(type) {
			case string:
				v.Params[name] = value
			case float64:
				v.Params[name] = strconv.FormatFloat(value, 'g', -1, 64)
			case bool:
				v.Params[name] = strconv.FormatBool(value)
			default:
				return fmt.Errorf("setting %s is neither a number, a switch nor words", name)
			}
		}
	}
	if in.Shared != nil {
		v.Shared = *in.Shared
	}
	return nil
}

// The kind a voice being made is, from what it was made with, when the caller did not say
func kindFrom(v *v1.Voice, recorded bool) v1.VoiceKind {
	switch {
	case v.GetKind() != v1.VoiceKind_VOICE_KIND_UNSPECIFIED:
		return v.GetKind()
	case recorded:
		return v1.VoiceKind_VOICE_KIND_CLONED
	case v.GetPreset() != "":
		return v1.VoiceKind_VOICE_KIND_PRESET
	case v.GetInstructions() != "":
		return v1.VoiceKind_VOICE_KIND_DESIGNED
	}
	return v1.VoiceKind_VOICE_KIND_UNSPECIFIED
}

// The extension a recording's own bytes say it has, which a transcriber reads the format from
func extensionOf(data []byte) string {
	switch {
	case audio.IsWAV(data):
		return "wav"
	case bytes.HasPrefix(data, []byte("fLaC")):
		return "flac"
	case bytes.HasPrefix(data, []byte("OggS")):
		return "ogg"
	case bytes.HasPrefix(data, []byte("ID3")) || len(data) > 1 && data[0] == 0xff && data[1]&0xe0 == 0xe0:
		return "mp3"
	case len(data) > 3 && data[0] == 0x1a && data[1] == 0x45 && data[2] == 0xdf && data[3] == 0xa3:
		return "webm"
	case len(data) > 11 && string(data[4:8]) == "ftyp":
		return "m4a"
	}
	return "bin"
}

// How long a clip a runtime answered runs, zero for a format whose length is not read here
func lengthOf(format string, data []byte) time.Duration {
	switch format {
	case "wav":
		if clip, err := audio.ReadWAV(data); err == nil {
			return clip.Duration()
		}
	case "mp3":
		_, length := audio.MP3Frames(data)
		return length
	}
	return 0
}

var speechTypes = map[string]string{"mp3": "audio/mpeg", "wav": "audio/wav", "flac": "audio/flac", "opus": "audio/ogg"}

// Sends a request to the gateway as the tool's caller, so that it is spoken in that account's voices
func (n *nebu) sendAs(ctx context.Context, extra *mcp.RequestExtra, path, contentType string, body []byte) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.d.Gateway.LocalBase()+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := n.gatewayClient(ctx, extra).Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		message := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(raw)
		if message == "" {
			message = strings.TrimSpace(string(raw))
		}
		return nil, nil, fmt.Errorf("%s", message)
	}
	return raw, resp.Header, nil
}

func (n *nebu) speak(ctx context.Context, req *mcp.CallToolRequest, in speakIn) (*mcp.CallToolResult, any, error) {
	format := strings.ToLower(in.Format)
	if format == "" {
		format = "mp3"
	}
	body := map[string]any{"input": in.Text, "response_format": format}
	for key, value := range map[string]string{"model": in.Model, "voice": in.Voice, "instructions": in.Instructions, "language": in.Language} {
		if value != "" {
			body[key] = value
		}
	}
	if in.Speed != 0 {
		body["speed"] = in.Speed
	}
	if len(in.Params) > 0 {
		body["extra_params"] = in.Params
	}
	raw, _ := json.Marshal(body)
	started := time.Now()
	clip, header, err := n.sendAs(ctx, req.Extra, chat.OpenAISpeech, "application/json", raw)
	if err != nil {
		return nil, nil, err
	}
	if len(clip) == 0 {
		return nil, nil, fmt.Errorf("the gateway answered no audio")
	}
	// The answer says what it is, and a format's usual type stands where it does not
	mediaType, _, _ := mime.ParseMediaType(header.Get("Content-Type"))
	if !strings.HasPrefix(mediaType, "audio/") {
		if mediaType = speechTypes[format]; mediaType == "" {
			mediaType = "audio/" + format
		}
	}
	note := map[string]any{"media_type": mediaType, "bytes": len(clip), "took_seconds": round(time.Since(started).Seconds())}
	if length := lengthOf(format, clip); length > 0 {
		note["seconds"] = round(length.Seconds())
	}
	// The trace says which route spoke it, in which voice, and in how many segments
	if trace := header.Get(gateway.TraceHeader); trace != "" {
		note["trace"] = trace
	}
	summary, _ := json.Marshal(note)
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.AudioContent{MIMEType: mediaType, Data: clip}, &mcp.TextContent{Text: string(summary)}}}, nil, nil
}

func round(v float64) float64 { return float64(int(v*100+0.5)) / 100 }

func (n *nebu) transcribe(ctx context.Context, req *mcp.CallToolRequest, in transcribeIn) (*mcp.CallToolResult, any, error) {
	var data []byte
	var err error
	if in.Voice != "" {
		if in.Audio != "" || in.URL != "" {
			return nil, nil, fmt.Errorf("give a recording or a voice, not both")
		}
		if owner, _, direct := n.inProcessVoiceCaller(ctx, req.Extra); direct {
			if n.d.Voices == nil {
				return nil, nil, fmt.Errorf("this server keeps no voices")
			}
			_, clip, gerr := n.d.Voices.Sample(ctx, owner, in.Voice)
			if gerr != nil {
				return nil, nil, gerr
			}
			data = clip
		} else {
			r, gerr := n.voices.GetVoiceSample(ctx, carry(req.Extra, &v1.GetVoiceSampleRequest{Id: in.Voice}))
			if gerr != nil {
				return nil, nil, unwrap(gerr)
			}
			data = r.Msg.GetData()
		}
	} else if data, err = n.recording(ctx, in.Audio, in.URL); err != nil {
		return nil, nil, err
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("give the recording as base64 in audio, as a link in url, or name a voice")
	}
	model := in.Model
	if model == "" {
		if model = n.d.Gateway.DefaultTranscriptionRoute(); model == "" {
			return nil, nil, fmt.Errorf("no ready route transcribes: launch a transcription model, or a chat model that takes audio")
		}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, kv := range [][2]string{
		{"model", model},
		{"response_format", "json"},
		{"language", in.Language},
		{"prompt", in.Prompt},
	} {
		if kv[1] == "" {
			continue
		}
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return nil, nil, err
		}
	}
	fw, err := mw.CreateFormFile("file", "recording."+extensionOf(data))
	if err != nil {
		return nil, nil, err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, nil, err
	}
	raw, _, err := n.sendAs(ctx, req.Extra, chat.OpenAITranscriptions, mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return nil, nil, err
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, fmt.Errorf("the gateway answered in a shape the server could not read: %w", err)
	}
	answer, _ := json.Marshal(map[string]any{"text": strings.TrimSpace(out.Text), "model": model})
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(answer)}}}, nil, nil
}

// Adds the tools that speak, write out what is said, and keep voices
func (n *nebu) addSpeechTools(s *mcp.Server, ro *mcp.ToolAnnotations) {
	mcp.AddTool(s, &mcp.Tool{Name: "speak", Description: "Generates audio from text using a served speech model. Long text is processed a few sentences at a time. Choose a saved voice from list_voices or a built-in voice from list_speech_routes for a consistent voice. Use params for request-specific model settings."}, n.speak)
	mcp.AddTool(s, &mcp.Tool{Name: "transcribe", Description: "Transcribes audio using a served transcription model. Supply base64 audio, a URL or a saved voice sample.", Annotations: ro}, n.transcribe)
	mcp.AddTool(s, &mcp.Tool{Name: "list_speech_routes", Description: "Lists ready speech and transcription routes. Speech routes include available voices, supported settings, and support for reference clips and instructions.", Annotations: ro}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		r, err := n.voices.ListSpeechRoutes(ctx, carry(req.Extra, &v1.ListSpeechRoutesRequest{}))
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "list_voices", Description: "Lists the caller's voices and the ones shared with everyone", Annotations: ro}, func(ctx context.Context, req *mcp.CallToolRequest, in listVoicesIn) (*mcp.CallToolResult, any, error) {
		if owner, _, direct := n.inProcessVoiceCaller(ctx, req.Extra); direct {
			if n.d.Voices == nil {
				return n.as(true)(&v1.ListVoicesResponse{}, nil)
			}
			list, err := n.d.Voices.List(ctx, owner)
			if err != nil {
				return n.as(true)(nil, err)
			}
			return n.as(true)(&v1.ListVoicesResponse{Voices: filterVoicesByQuery(list, in.Query)}, nil)
		}
		r, err := n.voices.ListVoices(ctx, carry(req.Extra, &v1.ListVoicesRequest{Query: in.Query}))
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "get_voice", Description: "Fetches one voice by id or name", Annotations: ro}, func(ctx context.Context, req *mcp.CallToolRequest, in voiceRefIn) (*mcp.CallToolResult, any, error) {
		if owner, _, direct := n.inProcessVoiceCaller(ctx, req.Extra); direct {
			if n.d.Voices == nil {
				return nil, nil, fmt.Errorf("this server keeps no voices")
			}
			v, err := n.d.Voices.Get(ctx, owner, in.ID)
			if err != nil {
				return nil, nil, err
			}
			return n.as(true)(&v1.GetVoiceResponse{Voice: v}, nil)
		}
		r, err := n.voices.GetVoice(ctx, carry(req.Extra, &v1.GetVoiceRequest{Id: in.ID}))
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "create_voice", Description: "Creates a named voice for later requests. Clone a recording with a supplied transcript or automatic transcription when available. Design a voice from instructions and save the generated reference clip. For a preset, choose a built-in model voice."}, func(ctx context.Context, req *mcp.CallToolRequest, in createVoiceIn) (*mcp.CallToolResult, any, error) {
		sample, err := n.recording(ctx, in.Sample, in.SampleURL)
		if err != nil {
			return nil, nil, err
		}
		v := &v1.Voice{}
		if err := in.over(v); err != nil {
			return nil, nil, err
		}
		if v.GetName() == "" {
			return nil, nil, fmt.Errorf("a voice needs a name")
		}
		if v.Kind = kindFrom(v, len(sample) > 0); v.GetKind() == v1.VoiceKind_VOICE_KIND_UNSPECIFIED {
			return nil, nil, fmt.Errorf("give a recording to clone, instructions to design a voice from, or a preset the model speaks in")
		}
		owner, share, direct := n.inProcessVoiceCaller(ctx, req.Extra)
		// A recording with no transcript is written out here where a route transcribes, and kept without where none does
		if v.GetKind() == v1.VoiceKind_VOICE_KIND_CLONED && v.GetTranscript() == "" && len(sample) > 0 {
			if direct && n.d.Voices != nil {
				if txt, _, _, terr := n.d.Voices.Transcribe(ctx, sample, v.GetLanguage()); terr == nil {
					v.Transcript = txt
				} else if n.d.Log != nil {
					n.d.Log.Warn("auto-transcribe of voice sample failed; saving without transcript", "voice", v.GetName(), "err", terr)
				}
			} else if r, terr := n.voices.TranscribeSample(ctx, carry(req.Extra, &v1.TranscribeSampleRequest{Sample: sample, Language: v.GetLanguage()})); terr == nil {
				v.Transcript = r.Msg.GetText()
			} else if n.d.Log != nil {
				n.d.Log.Warn("auto-transcribe of voice sample failed; saving without transcript", "voice", v.GetName(), "err", terr)
			}
		}
		msg := &v1.CreateVoiceRequest{Voice: v, Sample: sample, Text: in.Text}
		checked, err := checked(msg)
		if err != nil {
			return nil, nil, err
		}
		if direct {
			if n.d.Voices == nil {
				return nil, nil, fmt.Errorf("this server keeps no voices")
			}
			made, err := n.d.Voices.Create(ctx, owner, v, sample, in.Text, share)
			if err != nil {
				return nil, nil, err
			}
			return n.as(true)(&v1.CreateVoiceResponse{Voice: made}, nil)
		}
		for k, vals := range carry(req.Extra, msg).Header() {
			checked.Header()[k] = vals
		}
		r, err := n.voices.CreateVoice(ctx, checked)
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "update_voice", Description: "Updates the supplied fields of a caller-owned voice. Replaces its sample when a recording is supplied."}, func(ctx context.Context, req *mcp.CallToolRequest, in updateVoiceIn) (*mcp.CallToolResult, any, error) {
		owner, share, direct := n.inProcessVoiceCaller(ctx, req.Extra)
		var v *v1.Voice
		if direct {
			if n.d.Voices == nil {
				return nil, nil, fmt.Errorf("this server keeps no voices")
			}
			var err error
			if v, err = n.d.Voices.Get(ctx, owner, in.ID); err != nil {
				return nil, nil, err
			}
		} else {
			held, err := n.voices.GetVoice(ctx, carry(req.Extra, &v1.GetVoiceRequest{Id: in.ID}))
			if err != nil {
				return nil, nil, unwrap(err)
			}
			v = held.Msg.GetVoice()
		}
		if err := in.over(v); err != nil {
			return nil, nil, err
		}
		sample, err := n.recording(ctx, in.Sample, in.SampleURL)
		if err != nil {
			return nil, nil, err
		}
		// A new recording says something else, so the old transcript goes unless a new one came with it
		if len(sample) > 0 && in.Transcript == "" {
			v.Transcript = ""
			if direct && n.d.Voices != nil {
				if txt, _, _, terr := n.d.Voices.Transcribe(ctx, sample, v.GetLanguage()); terr == nil {
					v.Transcript = txt
				} else if n.d.Log != nil {
					n.d.Log.Warn("auto-transcribe of updated voice sample failed; saving without transcript", "voice", v.GetName(), "err", terr)
				}
			} else if r, terr := n.voices.TranscribeSample(ctx, carry(req.Extra, &v1.TranscribeSampleRequest{Sample: sample, Language: v.GetLanguage()})); terr == nil {
				v.Transcript = r.Msg.GetText()
			} else if n.d.Log != nil {
				n.d.Log.Warn("auto-transcribe of updated voice sample failed; saving without transcript", "voice", v.GetName(), "err", terr)
			}
		}
		msg := &v1.UpdateVoiceRequest{Voice: v, Sample: sample}
		checked, err := checked(msg)
		if err != nil {
			return nil, nil, err
		}
		if direct {
			updated, err := n.d.Voices.Update(ctx, owner, v, sample, share)
			if err != nil {
				return nil, nil, err
			}
			return n.as(true)(&v1.UpdateVoiceResponse{Voice: updated}, nil)
		}
		for k, vals := range carry(req.Extra, msg).Header() {
			checked.Header()[k] = vals
		}
		r, err := n.voices.UpdateVoice(ctx, checked)
		return n.as(true)(msgOf(r, err))
	})
	mcp.AddTool(s, &mcp.Tool{Name: "delete_voice", Description: "Removes a voice of the caller's and its clip", Annotations: &mcp.ToolAnnotations{DestructiveHint: ptr(true)}}, func(ctx context.Context, req *mcp.CallToolRequest, in voiceRefIn) (*mcp.CallToolResult, any, error) {
		if owner, _, direct := n.inProcessVoiceCaller(ctx, req.Extra); direct {
			if n.d.Voices == nil {
				return nil, nil, fmt.Errorf("this server keeps no voices")
			}
			if err := n.d.Voices.Delete(ctx, owner, in.ID); err != nil {
				return nil, nil, err
			}
			return n.as(true)(&v1.DeleteVoiceResponse{}, nil)
		}
		r, err := n.voices.DeleteVoice(ctx, carry(req.Extra, &v1.DeleteVoiceRequest{Id: in.ID}))
		return n.as(true)(msgOf(r, err))
	})
}
