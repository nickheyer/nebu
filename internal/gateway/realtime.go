package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nickheyer/nebu/internal/auth"
	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/internal/db"
	"github.com/nickheyer/nebu/pkg/audio"
	"github.com/nickheyer/nebu/pkg/datalayer"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Where a spoken conversation is held, a WebSocket speaking OpenAI's Realtime protocol
	realtimePath = "/v1/realtime"
	// The subprotocols a browser names, which cannot set a header: the protocol itself and one carrying its key
	realtimeProtocol = "realtime"
	keyProtocol      = "openai-insecure-api-key."
	// The rate of audio/pcm in the protocol and of its telephone encodings
	realtimeRate  = 24000
	telephoneRate = 8000
	// How much audio one delta carries
	realtimeDelta = 200 * time.Millisecond
	// Events waiting to be written before a client too slow to read them is let go
	realtimeBacklog = 2048
	// How long a write may take before the client is taken to be gone
	realtimeWrite = 20 * time.Second
	// How far ahead of the client's playing of an answer its audio is sent
	realtimeLead = 6 * time.Second

	formatG711U = "audio/pcmu"
	formatG711A = "audio/pcma"
	formatLPCM  = "audio/pcm"

	sessionRealtime      = "realtime"
	sessionTranscription = "transcription"
)

// What a spoken answer is told when the session gives no instructions of its own
const spokenInstructions = "You are in a spoken conversation and your words will be read aloud. Answer the way people talk: short, plain sentences. No lists, no headings, no markup, no emoji. Write numbers, dates and symbols the way they are said."

// A failure a client is told as an error event, the session staying open
type rtError struct {
	kind, code, message, param string
}

func (e *rtError) Error() string { return e.message }

func rtInvalid(param, format string, args ...any) *rtError {
	return &rtError{kind: "invalid_request_error", code: "invalid_value", message: fmt.Sprintf(format, args...), param: param}
}

// How audio crosses the socket
type rtFormat struct {
	Type string `json:"type"`
	Rate int    `json:"rate,omitempty"`
}

func (f rtFormat) rate() int {
	if f.Type == formatG711U || f.Type == formatG711A {
		return telephoneRate
	}
	return realtimeRate
}

// Samples as the format carries them
func (f rtFormat) encode(s []int16) []byte {
	switch f.Type {
	case formatG711U:
		return audio.ToUlaw(s)
	case formatG711A:
		return audio.ToAlaw(s)
	}
	return audio.Encode16(s)
}

func (f rtFormat) decode(b []byte) []int16 {
	switch f.Type {
	case formatG711U:
		return audio.FromUlaw(b)
	case formatG711A:
		return audio.FromAlaw(b)
	}
	return audio.Decode16(b)
}

func parseFormat(raw json.RawMessage, param string) (rtFormat, *rtError) {
	var f rtFormat
	if err := json.Unmarshal(raw, &f); err != nil {
		// The protocol before this one named formats by a word
		var word string
		if json.Unmarshal(raw, &word) != nil {
			return f, rtInvalid(param, "%s is an object such as {\"type\":\"audio/pcm\",\"rate\":24000}", param)
		}
		f.Type = map[string]string{"pcm16": formatLPCM, "g711_ulaw": formatG711U, "g711_alaw": formatG711A}[word]
	}
	switch f.Type {
	case formatLPCM:
		if f.Rate != 0 && f.Rate != realtimeRate {
			return f, rtInvalid(param, "audio/pcm crosses at 24000 samples a second, not %d", f.Rate)
		}
		f.Rate = realtimeRate
	case formatG711U, formatG711A:
		f.Rate = 0
	default:
		return f, rtInvalid(param, "%s is audio/pcm, audio/pcmu or audio/pcma", param)
	}
	return f, nil
}

// How turns are found in the audio a client sends
type rtTurns struct {
	Type              string  `json:"type"`
	Threshold         float64 `json:"threshold"`
	PrefixPaddingMs   int     `json:"prefix_padding_ms"`
	SilenceDurationMs int     `json:"silence_duration_ms"`
	CreateResponse    bool    `json:"create_response"`
	InterruptResponse bool    `json:"interrupt_response"`
	IdleTimeoutMs     *int    `json:"idle_timeout_ms"`
}

func defaultTurns() *rtTurns {
	return &rtTurns{Type: "server_vad", Threshold: 0.5, PrefixPaddingMs: 300, SilenceDurationMs: 500, CreateResponse: true, InterruptResponse: true}
}

// Who writes out what was said
type rtTranscription struct {
	Model    string `json:"model,omitempty"`
	Language string `json:"language,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
}

// What a session is set to
type rtConfig struct {
	kind            string
	model           string
	instructions    *string
	modalities      []string
	input, output   rtFormat
	transcription   *rtTranscription
	turns           *rtTurns
	voice           string
	speechModel     string
	speed           float64
	tools           []json.RawMessage
	toolChoice      json.RawMessage
	maxOutputTokens json.RawMessage
	temperature     *float64
	effort          string
}

func newRTConfig(kind, model string) *rtConfig {
	c := &rtConfig{kind: kind, model: model, modalities: []string{"audio"}, input: rtFormat{Type: formatLPCM, Rate: realtimeRate}, output: rtFormat{Type: formatLPCM, Rate: realtimeRate}, speed: 1, turns: defaultTurns()}
	if kind == sessionTranscription {
		c.transcription = &rtTranscription{}
	}
	return c
}

// Whether answers are spoken, as opposed to written
func (c *rtConfig) speaks() bool { return slices.Contains(c.modalities, "audio") }

// The session as the protocol shows it
func (c *rtConfig) object(id string, expires time.Time) map[string]any {
	in := map[string]any{"format": c.input, "transcription": nil, "noise_reduction": nil, "turn_detection": nil}
	if c.transcription != nil {
		in["transcription"] = c.transcription
	}
	if c.turns != nil {
		in["turn_detection"] = c.turns
	}
	if c.kind == sessionTranscription {
		s := map[string]any{"type": c.kind, "object": "realtime.transcription_session", "id": id, "audio": map[string]any{"input": in}}
		if !expires.IsZero() {
			s["expires_at"] = expires.Unix()
		}
		return s
	}
	out := map[string]any{"format": c.output, "voice": c.voice, "speed": c.speed}
	if c.speechModel != "" {
		out["model"] = c.speechModel
	}
	s := map[string]any{"type": c.kind, "object": "realtime.session", "id": id, "model": c.model, "output_modalities": c.modalities,
		"instructions": "", "audio": map[string]any{"input": in, "output": out}, "tools": []json.RawMessage{}, "tool_choice": "auto", "max_output_tokens": "inf"}
	if !expires.IsZero() {
		s["expires_at"] = expires.Unix()
	}
	if c.instructions != nil {
		s["instructions"] = *c.instructions
	}
	if len(c.tools) > 0 {
		s["tools"] = c.tools
	}
	if len(c.toolChoice) > 0 {
		s["tool_choice"] = c.toolChoice
	}
	if len(c.maxOutputTokens) > 0 {
		s["max_output_tokens"] = c.maxOutputTokens
	}
	if c.temperature != nil {
		s["temperature"] = *c.temperature
	}
	if c.effort != "" {
		s["reasoning"] = map[string]string{"effort": c.effort}
	}
	return s
}

func fields(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	return m, json.Unmarshal(raw, &m) == nil && m != nil
}

func isNull(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "null" }

// Lays a client's changes over the session, only the fields it sent changing. spoke says an answer was already
// spoken, after which the voice stays
func (c *rtConfig) apply(raw json.RawMessage, spoke bool) *rtError {
	set, ok := fields(raw)
	if !ok {
		return rtInvalid("session", "session is an object of the fields to change")
	}
	next := *c
	for name, value := range set {
		switch name {
		case "type":
			var kind string
			if json.Unmarshal(value, &kind) != nil || kind != c.kind {
				return rtInvalid("session.type", "a session stays the %s session it was opened as", c.kind)
			}
		case "model":
			var model string
			if json.Unmarshal(value, &model) != nil || model != "" && c.model != "" && model != c.model {
				return rtInvalid("session.model", "a session keeps the model it was opened with, %s", c.model)
			}
			if model != "" {
				next.model = model
			}
		case "instructions":
			var text string
			if json.Unmarshal(value, &text) != nil {
				return rtInvalid("session.instructions", "instructions is text")
			}
			next.instructions = &text
		case "output_modalities", "modalities":
			var list []string
			if json.Unmarshal(value, &list) != nil || len(list) == 0 {
				return rtInvalid("session."+name, "%s is [\"audio\"] or [\"text\"]", name)
			}
			for _, m := range list {
				if m != "audio" && m != "text" {
					return rtInvalid("session."+name, "%s holds audio or text, not %q", name, m)
				}
			}
			// The protocol before this one sent both for a spoken answer
			if slices.Contains(list, "audio") {
				list = []string{"audio"}
			}
			next.modalities = list
		case "audio":
			if err := next.applyAudio(value, spoke); err != nil {
				return err
			}
		case "tools":
			var tools []json.RawMessage
			if json.Unmarshal(value, &tools) != nil {
				return rtInvalid("session.tools", "tools is a list of functions")
			}
			for i, t := range tools {
				var tool struct {
					Type string `json:"type"`
					Name string `json:"name"`
				}
				if json.Unmarshal(t, &tool) != nil || tool.Type != "function" || tool.Name == "" {
					return rtInvalid(fmt.Sprintf("session.tools[%d]", i), "a tool is a function with a name, which the client runs. Tools of the route's own run without being listed here")
				}
			}
			next.tools = tools
		case "tool_choice":
			next.toolChoice = value
		case "max_output_tokens", "max_response_output_tokens":
			next.maxOutputTokens = value
		case "temperature":
			var t float64
			if json.Unmarshal(value, &t) != nil {
				return rtInvalid("session.temperature", "temperature is a number")
			}
			next.temperature = &t
		case "reasoning":
			var r struct {
				Effort string `json:"effort"`
			}
			if json.Unmarshal(value, &r) != nil {
				return rtInvalid("session.reasoning", "reasoning is an object holding an effort")
			}
			next.effort = r.Effort
		// The protocol before this one kept the audio settings at the session's top
		case "input_audio_format", "output_audio_format", "input_audio_transcription", "turn_detection", "voice", "speed":
			legacy := map[string]string{"input_audio_format": "format", "output_audio_format": "format", "input_audio_transcription": "transcription"}
			side, key := "input", name
			if name == "output_audio_format" || name == "voice" || name == "speed" {
				side = "output"
			}
			if renamed, ok := legacy[name]; ok {
				key = renamed
			}
			wrapped, _ := json.Marshal(map[string]any{side: map[string]json.RawMessage{key: value}})
			if err := next.applyAudio(wrapped, spoke); err != nil {
				return err
			}
		case "id", "object", "expires_at", "client_secret", "include", "truncation", "tracing", "input_audio_noise_reduction":
			// Read back from a session the server sent, or settings with nothing here to set
		case "prompt":
			if !isNull(value) {
				return rtInvalid("session.prompt", "saved prompts are a provider's, send instructions")
			}
		default:
			return rtInvalid("session."+name, "session.%s is not a setting of this session", name)
		}
	}
	*c = next
	return nil
}

func (c *rtConfig) applyAudio(raw json.RawMessage, spoke bool) *rtError {
	sides, ok := fields(raw)
	if !ok {
		return rtInvalid("session.audio", "audio is an object holding input and output")
	}
	if in, has := sides["input"]; has {
		set, ok := fields(in)
		if !ok {
			return rtInvalid("session.audio.input", "audio.input is an object")
		}
		for name, value := range set {
			param := "session.audio.input." + name
			switch name {
			case "format":
				f, err := parseFormat(value, param)
				if err != nil {
					return err
				}
				c.input = f
			case "transcription":
				if isNull(value) {
					c.transcription = nil
					continue
				}
				t := &rtTranscription{}
				if json.Unmarshal(value, t) != nil {
					return rtInvalid(param, "transcription is an object holding a model, or null")
				}
				c.transcription = t
			case "turn_detection":
				if isNull(value) {
					c.turns = nil
					continue
				}
				turns := defaultTurns()
				if c.turns != nil {
					*turns = *c.turns
				}
				var asked struct {
					Type      string `json:"type"`
					Eagerness string `json:"eagerness"`
				}
				if json.Unmarshal(value, turns) != nil || json.Unmarshal(value, &asked) != nil {
					return rtInvalid(param, "turn_detection is an object, or null for a client that commits its own turns")
				}
				switch asked.Type {
				case "", "server_vad":
				case "semantic_vad":
					// Served by the same detector, its patience taken from the eagerness asked for
					turns.SilenceDurationMs = map[string]int{"low": 1200, "medium": 700, "high": 400, "auto": 700, "": 700}[asked.Eagerness]
					if turns.SilenceDurationMs == 0 {
						return rtInvalid(param+".eagerness", "eagerness is low, medium, high or auto")
					}
				default:
					return rtInvalid(param+".type", "turn_detection.type is server_vad or semantic_vad")
				}
				turns.Type = "server_vad"
				if turns.Threshold <= 0 || turns.Threshold > 1 {
					return rtInvalid(param+".threshold", "threshold is above 0 and at most 1")
				}
				if turns.PrefixPaddingMs < 0 || turns.PrefixPaddingMs > 5000 || turns.SilenceDurationMs < 100 || turns.SilenceDurationMs > 10000 {
					return rtInvalid(param, "prefix_padding_ms is 0 to 5000 and silence_duration_ms 100 to 10000")
				}
				if ms := turns.IdleTimeoutMs; ms != nil && (*ms < 1000 || *ms > 600000) {
					return rtInvalid(param+".idle_timeout_ms", "idle_timeout_ms is 1000 to 600000, or null")
				}
				c.turns = turns
			case "noise_reduction":
				// Left to the client's own microphone processing
			default:
				return rtInvalid(param, "%s is not a setting of this session", param)
			}
		}
	}
	if out, has := sides["output"]; has {
		set, ok := fields(out)
		if !ok {
			return rtInvalid("session.audio.output", "audio.output is an object")
		}
		for name, value := range set {
			param := "session.audio.output." + name
			switch name {
			case "format":
				f, err := parseFormat(value, param)
				if err != nil {
					return err
				}
				c.output = f
			case "voice":
				var voice string
				var byID struct {
					ID string `json:"id"`
				}
				if json.Unmarshal(value, &voice) != nil {
					if json.Unmarshal(value, &byID) != nil || byID.ID == "" {
						return rtInvalid(param, "voice is a name or an object holding an id")
					}
					voice = byID.ID
				}
				if spoke && voice != c.voice {
					return rtInvalid(param, "the voice stays once an answer was spoken in it")
				}
				c.voice = voice
			case "speed":
				var speed float64
				if json.Unmarshal(value, &speed) != nil || speed < 0.25 || speed > 4 {
					return rtInvalid(param, "speed is 0.25 to 4")
				}
				c.speed = speed
			case "model":
				var model string
				if json.Unmarshal(value, &model) != nil {
					return rtInvalid(param, "model is the route that speaks")
				}
				c.speechModel = model
			default:
				return rtInvalid(param, "%s is not a setting of this session", param)
			}
		}
	}
	return nil
}

// One thing said, done or asked in a conversation
type rtItem struct {
	id     string
	kind   string
	role   string
	status string
	// The words: what a user typed or was heard to say, what the assistant said
	text string
	// Whether the item was spoken, by either side
	spoken bool
	// What a user said, kept for a model that hears it itself, and where the input's clock stood at its start
	samples []int16
	rate    int
	// Closed once the words of a spoken user item are known, or known to be none
	heard chan struct{}
	// Whether the turn ended owed an answer that has not been begun
	owed bool
	// When the item joined the conversation, by count. An answer's items take the count at which the answer began
	order int
	// The segments of a spoken answer whose audio went out, in order, each with its length at the output rate
	said []rtSaid
	// A function the model called, and what the client answered it
	name, callID, arguments, output string
}

type rtSaid struct {
	text    string
	samples int
}

func (it *rtItem) object(includeAudio bool) map[string]any {
	out := map[string]any{"id": it.id, "object": "realtime.item", "type": it.kind, "status": it.status}
	switch it.kind {
	case "function_call":
		out["name"], out["call_id"], out["arguments"] = it.name, it.callID, it.arguments
	case "function_call_output":
		out["call_id"], out["output"] = it.callID, it.output
	default:
		out["role"] = it.role
		part := map[string]any{}
		switch {
		case it.role == "assistant" && it.spoken:
			part["type"], part["transcript"] = "output_audio", it.text
		case it.role == "assistant":
			part["type"], part["text"] = "output_text", it.text
		case it.spoken:
			part["type"], part["transcript"] = "input_audio", nil
			if it.text != "" {
				part["transcript"] = it.text
			}
			if includeAudio && len(it.samples) > 0 {
				part["audio"] = base64.StdEncoding.EncodeToString(audio.Encode16(it.samples))
			}
		default:
			part["type"], part["text"] = "input_text", it.text
		}
		out["content"] = []any{part}
	}
	return out
}

// One spoken conversation
type rtSession struct {
	g    *Gateway
	id   string
	who  identity
	conn *websocket.Conn
	// Requests the session makes of the gateway, as its caller
	client *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	out    chan []byte
	limits RealtimeLimits
	opened time.Time
	// Why the session ended, written once
	ended atomic.Pointer[string]
	// Whether the gateway is stopping, which the client is told by the close code a server restart has
	draining atomic.Bool

	// Everything below is the session's state, read and written under mu
	mu    sync.Mutex
	cfg   *rtConfig
	items []*rtItem
	seq   int
	// How many items have joined the conversation at its end
	order int
	// The audio sent and not yet taken by a turn, at the input rate, and the stream position of its first sample
	buffer []int16
	origin int64
	// The stream position where someone began to speak and the item their turn will be, while they are speaking
	speaking bool
	startAt  int64
	turnItem string
	detector audio.Detector
	// The format and turn settings the detector was made for
	detecting rtTurns
	detected  rtFormat
	// The answer being made, nil when none is
	answer *rtAnswer
	// Whether an answer was ever spoken, after which the voice stays
	spoke bool
	// What the session did, for its trace
	turns        int
	heard, said  time.Duration
	lastActivity time.Time
	idle         *time.Timer
	trace        *v1.Trace
	slot         uint64
}

// Serves a spoken conversation over a WebSocket
func (g *Gateway) realtime(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	q := r.URL.Query()
	kind, model := sessionRealtime, strings.TrimSpace(q.Get("model"))
	if q.Get("intent") == sessionTranscription {
		kind = sessionTranscription
	}
	if kind == sessionRealtime {
		if model == "" {
			client.Error(w, chat.Failure{Status: http.StatusBadRequest, Code: chat.CodeInvalidRequest, Message: "name the model that answers: " + realtimePath + "?model=NAME"})
			return
		}
		if rt, ok := g.pools.Route(model); !ok || rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_DRAINING {
			client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeModelNotFound, Message: "model " + model + " is not served, run it with nebu run"})
			return
		}
	}
	// Asked for plainly, the path says it wants a socket only once nothing else is wrong with the request, so a
	// browser, which is told nothing of why a socket failed to open, can ask first and learn the reason
	if !websocket.IsWebSocketUpgrade(r) {
		client.Error(w, chat.Failure{Status: http.StatusUpgradeRequired, Code: chat.CodeInvalidRequest, Message: "a spoken conversation is a WebSocket: connect to " + realtimePath + "?model=NAME with a WebSocket client"})
		return
	}
	limits := g.cfg.Realtime
	if n := g.sessions.Add(1); limits.MaxSessions > 0 && int(n) > limits.MaxSessions {
		g.sessions.Add(-1)
		w.Header().Set("Retry-After", "5")
		client.Error(w, chat.Failure{Status: http.StatusTooManyRequests, Code: chat.CodeRateLimit, Message: fmt.Sprintf("%d spoken conversations are open, as many as this gateway holds at once", limits.MaxSessions)})
		return
	}
	defer g.sessions.Add(-1)
	// A model that holds a spoken conversation itself is handed the socket, and the gateway does none of the rest
	if kind == sessionRealtime {
		if rt, ok := g.pools.Route(model); ok && slices.Contains(g.capabilities(rt), runtimes.CapabilityRealtime) {
			g.splice(w, r, rt)
			return
		}
	}
	upgrader := websocket.Upgrader{Subprotocols: []string{realtimeProtocol}, CheckOrigin: func(r *http.Request) bool { return g.socketOrigin(r) }, ReadBufferSize: 64 << 10, WriteBufferSize: 64 << 10}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	who := identityOf(r)
	s := &rtSession{g: g, id: "sess_" + db.NewID() + db.NewID(), who: who, conn: conn, ctx: ctx, cancel: cancel, out: make(chan []byte, realtimeBacklog), limits: limits, opened: g.clock.Now(), cfg: newRTConfig(kind, model)}
	s.client = g.ClientAs("realtime:"+s.id, who)
	s.lastActivity = s.opened
	g.conversations.Store(s.id, s)
	defer g.conversations.Delete(s.id)
	s.run(r)
}

// Ends every spoken conversation as the gateway stops, which a server shutting down leaves open otherwise
func (g *Gateway) closeConversations() {
	g.conversations.Range(func(_, v any) bool {
		s := v.(*rtSession)
		s.draining.Store(true)
		s.fail("", &rtError{kind: "server_error", code: "server_stopping", message: "the gateway is stopping, connect again in a moment"})
		s.end("the gateway is stopping")
		return true
	})
}

// Whether a WebSocket may be opened from the page that asks. A browser sends its cookies with the handshake whatever
// page it is on, so a page elsewhere may open one only by a key it holds itself
func (g *Gateway) socketOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || g.credentialed(origin, r) {
		return true
	}
	return g.originAllowed(origin) && auth.Bearer(r.Header) != ""
}

// Lets a browser name its key in a subprotocol, as OpenAI's own client does, where it cannot set a header
func (g *Gateway) socketAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			for _, p := range websocket.Subprotocols(r) {
				if key, ok := strings.CutPrefix(p, keyProtocol); ok && key != "" {
					r = r.Clone(r.Context())
					r.Header.Set("Authorization", "Bearer "+key)
					break
				}
			}
		}
		next(w, r)
	}
}

func (s *rtSession) newID(prefix string) string {
	s.seq++
	return fmt.Sprintf("%s_%s%04d", prefix, strings.TrimPrefix(s.id, "sess_")[:12], s.seq)
}

// Queues an event for the client, letting go of one that reads too slowly to keep up
func (s *rtSession) emit(kind string, body map[string]any) {
	if body == nil {
		body = map[string]any{}
	}
	body["type"] = kind
	body["event_id"] = "event_" + db.NewID()
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	select {
	case s.out <- raw:
	case <-s.ctx.Done():
	default:
		s.end("the client stopped reading")
	}
}

func (s *rtSession) fail(clientEvent string, err *rtError) {
	e := map[string]any{"type": err.kind, "code": err.code, "message": err.message, "param": nil, "event_id": nil}
	if err.param != "" {
		e["param"] = err.param
	}
	if clientEvent != "" {
		e["event_id"] = clientEvent
	}
	s.emit("error", map[string]any{"error": e})
}

// Ends the session for a reason, the first one given standing
func (s *rtSession) end(why string) {
	s.ended.CompareAndSwap(nil, &why)
	s.cancel()
}

// When the conversation is ended for its length, the zero time for one that runs as long as its caller keeps it
func (s *rtSession) expires() time.Time {
	if s.limits.MaxSession <= 0 {
		return time.Time{}
	}
	return s.opened.Add(s.limits.MaxSession)
}

// Holds the conversation until it ends: writes events, reads the client's, and keeps its clocks
func (s *rtSession) run(r *http.Request) {
	defer s.conn.Close()
	s.open(r)
	defer s.close()
	var wg sync.WaitGroup
	wg.Go(s.write)
	s.mu.Lock()
	s.emit("session.created", map[string]any{"session": s.cfg.object(s.id, s.expires())})
	s.touch()
	s.mu.Unlock()
	if s.limits.MaxSession > 0 {
		life := time.AfterFunc(s.limits.MaxSession, func() {
			s.fail("", &rtError{kind: "invalid_request_error", code: "session_expired", message: fmt.Sprintf("the conversation reached the %s one may run", s.limits.MaxSession)})
			s.end("it reached the longest a conversation may run")
		})
		defer life.Stop()
	}
	for {
		kind, raw, err := s.conn.ReadMessage()
		if err != nil {
			if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				s.end("the client closed it")
			} else if errors.Is(err, websocket.ErrReadLimit) {
				s.end("the client sent an event larger than one may be")
			} else {
				s.end("the client went away")
			}
			break
		}
		if kind != websocket.TextMessage {
			s.fail("", rtInvalid("", "events are JSON text, audio riding inside them as base64"))
			continue
		}
		s.handle(raw)
		if s.ctx.Err() != nil {
			break
		}
	}
	s.cancel()
	wg.Wait()
}

// Writes queued events until the session ends, then says goodbye
func (s *rtSession) write() {
	for {
		select {
		case raw := <-s.out:
			s.conn.SetWriteDeadline(time.Now().Add(realtimeWrite))
			if err := s.conn.WriteMessage(websocket.TextMessage, raw); err != nil {
				s.end("the client went away")
				return
			}
		case <-s.ctx.Done():
			// What was queued before the end still goes out, an error naming why among it
			for {
				select {
				case raw := <-s.out:
					s.conn.SetWriteDeadline(time.Now().Add(time.Second))
					if s.conn.WriteMessage(websocket.TextMessage, raw) != nil {
						return
					}
					continue
				default:
				}
				break
			}
			code := websocket.CloseNormalClosure
			if s.draining.Load() {
				code = websocket.CloseServiceRestart
			}
			why := ""
			if p := s.ended.Load(); p != nil {
				why = *p
			}
			s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, why), time.Now().Add(time.Second))
			// A client that does not answer the goodbye is not waited for
			s.conn.SetReadDeadline(time.Now().Add(time.Second))
			return
		}
	}
}

// Notes that the client did something, pushing back the moment an idle session is closed when one is set
func (s *rtSession) touch() {
	s.lastActivity = s.g.clock.Now()
	if s.idle != nil {
		s.idle.Stop()
	}
	if s.limits.Idle <= 0 {
		return
	}
	s.idle = time.AfterFunc(s.limits.Idle, func() {
		s.mu.Lock()
		busy := s.answer != nil
		s.mu.Unlock()
		if busy {
			s.mu.Lock()
			s.touch()
			s.mu.Unlock()
			return
		}
		s.fail("", &rtError{kind: "invalid_request_error", code: "session_idle", message: fmt.Sprintf("the conversation sat for %s with no audio and no event", s.limits.Idle)})
		s.end("it sat idle")
	})
}

// Starts the session's trace
func (s *rtSession) open(r *http.Request) {
	s.trace = &v1.Trace{Id: db.NewID(), ClientApi: v1.ApiFlavor_API_FLAVOR_OPENAI, Path: realtimePath, Kind: v1.TraceKind_TRACE_KIND_REALTIME, Stream: true, Route: s.cfg.model,
		StartedAt: timestamppb.New(s.opened), Remote: r.RemoteAddr, RequestId: s.id}
	s.slot = s.g.traces.start(s.trace, s.who.owner)
	s.g.log.Info("spoken conversation opened", "session", s.id, "model", s.cfg.model, "kind", s.cfg.kind)
}

// Ends everything the session started and finishes its trace
func (s *rtSession) close() {
	s.cancel()
	s.mu.Lock()
	if s.idle != nil {
		s.idle.Stop()
	}
	if a := s.answer; a != nil {
		a.cancel()
	}
	why := "the client went away"
	if p := s.ended.Load(); p != nil {
		why = *p
	}
	summary, _ := json.Marshal(map[string]any{"turns": s.turns, "heard_seconds": s.heard.Seconds(), "spoken_seconds": s.said.Seconds(), "seconds": s.g.clock.Now().Sub(s.opened).Seconds(), "ended": why})
	s.trace.Response, s.trace.Status, s.trace.Stop = string(summary), http.StatusSwitchingProtocols, "stop"
	s.mu.Unlock()
	s.g.traces.finish(s.trace, s.who.owner, s.slot)
	s.g.log.Info("spoken conversation closed", "session", s.id, "why", why, "turns", s.turns)
}

// One event from the client
func (s *rtSession) handle(raw []byte) {
	var e struct {
		Type    string          `json:"type"`
		EventID string          `json:"event_id"`
		Session json.RawMessage `json:"session"`
		Audio   string          `json:"audio"`
		Item    json.RawMessage `json:"item"`
		ItemID  string          `json:"item_id"`
		After   *string         `json:"previous_item_id"`
		Index   int             `json:"content_index"`
		EndMs   int             `json:"audio_end_ms"`
		Answer  json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(raw, &e); err != nil || e.Type == "" {
		s.fail("", rtInvalid("", "an event is a JSON object with a type"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touch()
	var failure *rtError
	switch e.Type {
	case "session.update":
		if failure = s.cfg.apply(e.Session, s.spoke); failure == nil {
			s.emit("session.updated", map[string]any{"session": s.cfg.object(s.id, s.expires())})
		}
	case "input_audio_buffer.append":
		failure = s.append(e.Audio)
	case "input_audio_buffer.commit":
		failure = s.commitAll()
	case "input_audio_buffer.clear":
		s.buffer, s.origin, s.speaking = nil, s.origin+int64(len(s.buffer)), false
		if s.detector != nil {
			s.detector.Reset()
			s.origin = 0
		}
		s.emit("input_audio_buffer.cleared", nil)
	case "conversation.item.create":
		failure = s.createItem(e.Item, e.After)
	case "conversation.item.retrieve":
		if it := s.item(e.ItemID); it != nil {
			s.emit("conversation.item.retrieved", map[string]any{"item": it.object(true)})
		} else {
			failure = rtInvalid("item_id", "no item %s in this conversation", e.ItemID)
		}
	case "conversation.item.delete":
		if at := slices.IndexFunc(s.items, func(it *rtItem) bool { return it.id == e.ItemID }); at >= 0 {
			s.items = slices.Delete(s.items, at, at+1)
			s.emit("conversation.item.deleted", map[string]any{"item_id": e.ItemID})
		} else {
			failure = rtInvalid("item_id", "no item %s in this conversation", e.ItemID)
		}
	case "conversation.item.truncate":
		failure = s.truncate(e.ItemID, e.EndMs)
	case "response.create":
		failure = s.respond(e.Answer)
	case "response.cancel":
		if s.answer == nil {
			failure = &rtError{kind: "invalid_request_error", code: "response_cancel_not_active", message: "no answer is being made to cancel"}
		} else {
			s.answer.stop("client_cancelled")
		}
	case "output_audio_buffer.clear":
		// A WebSocket client holds the audio it has not played and drops it itself
	default:
		failure = &rtError{kind: "invalid_request_error", code: "unknown_event", message: "no event " + e.Type + " in a conversation over a WebSocket", param: "type"}
	}
	if failure != nil {
		s.fail(e.EventID, failure)
	}
}

func (s *rtSession) item(id string) *rtItem {
	for _, it := range s.items {
		if it.id == id {
			return it
		}
	}
	return nil
}

// The id of the item before a position, empty at the start
func (s *rtSession) before(at int) any {
	if at <= 0 || at > len(s.items) {
		return nil
	}
	return s.items[at-1].id
}

// Puts an item of an answer where it belongs: after everything that had been said when the answer began, and ahead
// of what was said since, as when someone speaks while an answer they do not interrupt is still being made. The model
// then reads each answer after the turn it answers. Answers where the item went
func (s *rtSession) place(it *rtItem, order int) int {
	it.order = order
	at := len(s.items)
	for i, other := range s.items {
		if other.order > order {
			at = i
			break
		}
	}
	s.items = slices.Insert(s.items, at, it)
	return at
}

// Adds an item at the end and tells the client
func (s *rtSession) add(it *rtItem) {
	s.order++
	it.order = s.order
	s.items = append(s.items, it)
	prev := s.before(len(s.items) - 1)
	s.emit("conversation.item.added", map[string]any{"previous_item_id": prev, "item": it.object(false)})
	if it.status == "completed" {
		s.emit("conversation.item.done", map[string]any{"previous_item_id": prev, "item": it.object(false)})
	}
}

// An item the client puts into the conversation: something typed, a function's answer, or audio to be heard
func (s *rtSession) createItem(raw json.RawMessage, after *string) *rtError {
	var in struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Role    string `json:"role"`
		CallID  string `json:"call_id"`
		Output  string `json:"output"`
		Name    string `json:"name"`
		Args    string `json:"arguments"`
		Content []struct {
			Type       string `json:"type"`
			Text       string `json:"text"`
			Transcript string `json:"transcript"`
			Audio      string `json:"audio"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return rtInvalid("item", "item is an object")
	}
	if after != nil && *after != "" && *after != "root" && (len(s.items) == 0 || s.items[len(s.items)-1].id != *after) {
		return rtInvalid("previous_item_id", "items are added at the end of a conversation here, after %v", s.before(len(s.items)))
	}
	it := &rtItem{id: in.ID, kind: in.Type, role: in.Role, status: "completed"}
	if it.id == "" {
		it.id = s.newID("item")
	} else if s.item(it.id) != nil {
		return rtInvalid("item.id", "item %s is already in the conversation", it.id)
	}
	switch in.Type {
	case "function_call_output":
		if in.CallID == "" {
			return rtInvalid("item.call_id", "a function's answer names the call it answers")
		}
		it.callID, it.output, it.role = in.CallID, in.Output, ""
	case "function_call":
		it.callID, it.name, it.arguments, it.role = in.CallID, in.Name, in.Args, ""
	case "message", "":
		it.kind = "message"
		if it.role != "user" && it.role != "assistant" && it.role != "system" {
			return rtInvalid("item.role", "a message is a user's, an assistant's or the system's")
		}
		var heard []int16
		for i, part := range in.Content {
			switch part.Type {
			case "input_text", "output_text", "text":
				it.text += part.Text
			case "input_audio":
				if part.Audio != "" {
					data, err := base64.StdEncoding.DecodeString(part.Audio)
					if err != nil {
						return rtInvalid(fmt.Sprintf("item.content[%d].audio", i), "audio is base64 of the session's input format")
					}
					heard = append(heard, s.cfg.input.decode(data)...)
				}
				it.text += part.Transcript
				it.spoken = true
			case "output_audio":
				it.text += part.Transcript
				it.spoken = true
			default:
				return rtInvalid(fmt.Sprintf("item.content[%d].type", i), "content is input_text, input_audio or output_text, not %q", part.Type)
			}
		}
		if len(heard) > 0 && it.role == "user" {
			it.samples, it.rate = heard, s.cfg.input.rate()
			s.add(it)
			s.listen(it)
			return nil
		}
	default:
		return rtInvalid("item.type", "an item is a message, a function_call or a function_call_output, not %q", in.Type)
	}
	s.add(it)
	return nil
}

// Audio from the client: kept for the turn it will be part of and searched for where that turn starts and stops
func (s *rtSession) append(encoded string) *rtError {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return rtInvalid("audio", "audio is base64 of the session's input format")
	}
	samples := s.cfg.input.decode(data)
	if len(samples) == 0 {
		return nil
	}
	rate := s.cfg.input.rate()
	s.buffer = append(s.buffer, samples...)
	if s.limits.MaxBuffer > 0 && audio.Duration(len(s.buffer), rate) > s.limits.MaxBuffer {
		s.buffer, s.speaking = nil, false
		if s.detector != nil {
			s.detector.Reset()
			s.origin = 0
		}
		return &rtError{kind: "invalid_request_error", code: "input_audio_buffer_full", message: fmt.Sprintf("more than %s of audio was sent with no turn taking it, and it was dropped", s.limits.MaxBuffer)}
	}
	if s.cfg.turns == nil {
		return nil
	}
	// A detector follows one stream: a change of format or of what counts as a turn starts another
	if s.detector == nil || s.detecting != *s.cfg.turns || s.detected != s.cfg.input {
		s.detector = audio.NewEnergyDetector(audio.DetectorConfig{Rate: rate, Threshold: s.cfg.turns.Threshold, PrefixPadding: time.Duration(s.cfg.turns.PrefixPaddingMs) * time.Millisecond, Silence: time.Duration(s.cfg.turns.SilenceDurationMs) * time.Millisecond})
		s.detecting, s.detected = *s.cfg.turns, s.cfg.input
		s.origin, s.speaking = 0, false
		s.buffer = samples
	}
	for _, ev := range s.detector.Write(samples) {
		ms := ev.At * 1000 / int64(rate)
		switch ev.Kind {
		case audio.SpeechStarted:
			s.speaking, s.startAt, s.turnItem = true, max(ev.At, s.origin), s.newID("item")
			s.emit("input_audio_buffer.speech_started", map[string]any{"audio_start_ms": ms, "item_id": s.turnItem})
			if s.answer != nil && s.cfg.turns.InterruptResponse {
				s.answer.stop("turn_detected")
			}
		case audio.SpeechStopped:
			if !s.speaking {
				continue
			}
			s.speaking = false
			s.emit("input_audio_buffer.speech_stopped", map[string]any{"audio_end_ms": ms, "item_id": s.turnItem})
			from, to := int(s.startAt-s.origin), int(min(ev.At, s.origin+int64(len(s.buffer)))-s.origin)
			if to <= from {
				continue
			}
			turn := slices.Clone(s.buffer[from:to])
			// What came after the turn stays, the start of whatever is said next
			s.buffer, s.origin = slices.Clone(s.buffer[to:]), s.origin+int64(to)
			s.commit(s.turnItem, turn, rate, s.cfg.turns.CreateResponse)
		}
	}
	// While nobody speaks only the stretch a turn may reach back into is kept
	if !s.speaking {
		keep := audio.SamplesIn(time.Duration(s.cfg.turns.PrefixPaddingMs)*time.Millisecond+time.Second, rate)
		if extra := len(s.buffer) - keep; extra > 0 {
			s.buffer, s.origin = slices.Clone(s.buffer[extra:]), s.origin+int64(extra)
		}
	}
	return nil
}

// Takes everything sent so far as one turn, as a client that finds its own turns asks
func (s *rtSession) commitAll() *rtError {
	if len(s.buffer) == 0 {
		return &rtError{kind: "invalid_request_error", code: "input_audio_buffer_commit_empty", message: "no audio was sent to commit"}
	}
	turn := s.buffer
	s.buffer, s.origin, s.speaking = nil, s.origin+int64(len(s.buffer)), false
	if s.detector != nil {
		s.detector.Reset()
		s.origin = 0
	}
	s.commit(s.newID("item"), turn, s.cfg.input.rate(), false)
	return nil
}

// Makes a turn's audio an item of the conversation and has it heard, answering it after when asked to
func (s *rtSession) commit(id string, samples []int16, rate int, answer bool) {
	it := &rtItem{id: id, kind: "message", role: "user", status: "completed", spoken: true, samples: samples, rate: rate}
	s.heard += audio.Duration(len(samples), rate)
	s.emit("input_audio_buffer.committed", map[string]any{"item_id": id, "previous_item_id": s.before(len(s.items))})
	s.add(it)
	s.listen(it)
	// The turn is owed an answer, given once it is written out and nothing else is being said or made
	if answer && s.cfg.kind == sessionRealtime {
		it.owed = true
		s.settle()
	}
}

// Cuts an answer back to what the client says it played, so the conversation holds what was heard and no more
func (s *rtSession) truncate(id string, endMs int) *rtError {
	it := s.item(id)
	if it == nil || it.role != "assistant" || !it.spoken {
		return rtInvalid("item_id", "item %s is no spoken answer of this conversation", id)
	}
	rate := s.cfg.output.rate()
	limit := audio.SamplesIn(time.Duration(endMs)*time.Millisecond, rate)
	total := 0
	for _, seg := range it.said {
		total += seg.samples
	}
	if endMs < 0 || limit > total+rate/10 {
		return rtInvalid("audio_end_ms", "audio_end_ms %d is past the %d ms of audio the answer holds", endMs, total*1000/max(rate, 1))
	}
	var kept []string
	at := 0
	for i, seg := range it.said {
		if at+seg.samples <= limit {
			kept = append(kept, seg.text)
			at += seg.samples
			continue
		}
		// The words of the segment playing when it was cut, as far as its audio got, to a whole word
		if part := speech.Heard(seg.text, float64(limit-at)/float64(max(seg.samples, 1))); part != "" {
			kept = append(kept, part)
		}
		it.said = append(it.said[:i:i], rtSaid{text: strings.Join(kept[i:], " "), samples: limit - at})
		break
	}
	it.text = strings.Join(kept, " ")
	s.emit("conversation.item.truncated", map[string]any{"item_id": id, "content_index": 0, "audio_end_ms": endMs})
	return nil
}

// The route that writes out what is said, empty when the model that answers hears for itself, and an error when
// nothing can
func (s *rtSession) listenRoute() (string, *rtError) {
	asked := ""
	if s.cfg.transcription != nil {
		asked = s.cfg.transcription.Model
	}
	_, transcribes := s.g.SpeechRoutes()
	if asked != "" {
		if !slices.Contains(transcribes, asked) {
			return "", &rtError{kind: "invalid_request_error", code: "model_not_found", message: "model " + asked + " is no ready route that transcribes", param: "session.audio.input.transcription.model"}
		}
		return asked, nil
	}
	// With no transcription asked for, a model that hears takes the audio as it is
	if s.cfg.kind == sessionRealtime && s.cfg.transcription == nil && s.hears() {
		return "", nil
	}
	if route := s.g.DefaultTranscriptionRoute(); route != "" {
		return route, nil
	}
	if s.cfg.kind == sessionRealtime && s.hears() {
		return "", nil
	}
	return "", &rtError{kind: "invalid_request_error", code: "model_not_found", message: "no ready route transcribes, and " + firstOf(s.cfg.model, "the session") + " does not hear audio itself: launch a model that transcribes"}
}

// Whether the model that answers takes audio in its messages
func (s *rtSession) hears() bool {
	rt, ok := s.g.pools.Route(s.cfg.model)
	return ok && slices.Contains(rt.GetStatus().GetInventory().GetModalities(), "audio")
}

// The route that speaks and what it takes, an error when nothing does
func (s *rtSession) speakRoute() (string, *runtimes.SpeechTraits, *rtError) {
	speaks, _ := s.g.SpeechRoutes()
	ready := func(name string) bool {
		return slices.ContainsFunc(speaks, func(r *v1.SpeechRoute) bool { return r.GetName() == name })
	}
	route := s.cfg.speechModel
	if route == "" && s.cfg.voice != "" && s.g.voices != nil {
		if v, err := s.g.voices.Get(s.ctx, s.who.account, s.cfg.voice); err == nil {
			route = v.GetModel()
		}
	}
	if route != "" && !ready(route) {
		return "", nil, &rtError{kind: "invalid_request_error", code: "model_not_found", message: "model " + route + " is no ready route that speaks", param: "session.audio.output.model"}
	}
	if route == "" {
		if route = s.g.DefaultSpeechRoute(); route == "" {
			return "", nil, &rtError{kind: "invalid_request_error", code: "model_not_found", message: "no ready route speaks: launch a speech model, or set output_modalities to [\"text\"]"}
		}
	}
	return route, s.g.routeSpeech(route), nil
}

// What a route's speech endpoint takes, OpenAI's own for one that says nothing of itself
func (g *Gateway) routeSpeech(name string) *runtimes.SpeechTraits {
	if rt, ok := g.pools.Route(name); ok {
		if pool, ok := g.routePool(rt); ok {
			if s, ok := g.instances.(speechInstances); ok {
				for _, ep := range g.store.Endpoints(pool.ID, nil) {
					if t := s.Speech(ep.Labels()[datalayer.LabelInstance]); t != nil {
						return t
					}
				}
			}
			return g.poolSpeech(pool)
		}
	}
	return runtimes.OpenAISpeech()
}
