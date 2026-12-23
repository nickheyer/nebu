package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/audio"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/requestcontrol"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Speech from text as it is written, over a WebSocket speaking vLLM-Omni's streaming text input protocol. The
// gateway cuts the text and asks its own speech path for each segment, so every route that speaks is served.
const speechStreamPath = "/v1/audio/speech/stream"

const (
	// How text is cut before it is spoken
	splitNone     = "none"
	splitSentence = "sentence"
	splitClause   = "clause"
	// The widest a segment is cut when the client asks for clauses, a phrase of a few seconds
	clauseWidth = 100
	// Text is plain, or a model's answer whose reasoning, code and markup are left unsaid
	inputText     = "text"
	inputMarkdown = "markdown"
	// The length of the frames samples are sent in
	streamFrame = 500 * time.Millisecond
	// The most text one utterance may hold between flushes
	streamMaxText = 1 << 20
)

// Config members that are the socket's own, which no speech request carries.
var streamOnly = []string{"type", "split_granularity", "stream_audio", "word_timestamps", "text_input_mode", "input_format", "paced", "sample_rate", "response_format", "input"}

// What a session.config says
type streamConfig struct {
	// Every member as sent, the ones a speech request carries riding each segment's request
	fields map[string]json.RawMessage
	model  string
	voice  string
	format string
	// The rate samples are answered at, the route's own when zero
	rate int
	// Whether samples go out in frames as a player wants them
	frames bool
	split  string
	answer bool
	paced  bool
	// The route that speaks, settled when the config is taken
	route string
}

// One thing written to the client: an event as JSON text, or audio as bytes
type streamFrameOut struct {
	binary bool
	data   []byte
}

// One utterance being spoken: the text between two flushes
type streamUtterance struct {
	index  int
	tell   *teller
	ctx    context.Context
	cancel context.CancelFunc
	// Closed once the utterance before this one was written, so audio leaves in order
	before <-chan struct{}
	done   chan struct{}
	text   int
	// How many segments were written, and the seconds of audio in them
	sent    int
	seconds time.Duration
}

// One socket of text in and speech out
type speechSocket struct {
	g      *Gateway
	id     string
	who    identity
	conn   *websocket.Conn
	client *http.Client
	ctx    context.Context
	cancel context.CancelFunc
	out    chan streamFrameOut
	limits RealtimeLimits
	opened time.Time
	ghost  bool
	ended  atomic.Pointer[string]

	mu  sync.Mutex
	cfg *streamConfig
	// The utterance text is arriving for, nil between a flush and the next text
	current *streamUtterance
	// Closed once the last utterance flushed has been written whole
	last       chan struct{}
	utterances int
	sentences  int
	spoken     time.Duration
	// Utterances flushed and not yet written whole
	speaking sync.WaitGroup
	idle     *time.Timer
	trace    *v1.Trace
	slot     uint64
}

// Serves speech from text sent as it is written
func (g *Gateway) speechStream(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	// A plain GET is told the path wants a socket, so a browser can learn why one failed to open
	if !websocket.IsWebSocketUpgrade(r) {
		client.Error(w, chat.Failure{Status: http.StatusUpgradeRequired, Code: chat.CodeInvalidRequest, Message: "streaming text-to-speech requires WebSocket. Connect to " + speechStreamPath + ", or post the whole text to " + chat.OpenAISpeech})
		return
	}
	limits := g.cfg.Realtime
	if n := g.sessions.Add(1); limits.MaxSessions > 0 && int(n) > limits.MaxSessions {
		g.sessions.Add(-1)
		w.Header().Set("Retry-After", "5")
		client.Error(w, chat.Failure{Status: http.StatusTooManyRequests, Code: chat.CodeRateLimit, Message: fmt.Sprintf("the gateway has reached its limit of %d open sockets", limits.MaxSessions)})
		return
	}
	defer g.sessions.Add(-1)
	upgrader := websocket.Upgrader{Subprotocols: []string{realtimeProtocol}, CheckOrigin: func(r *http.Request) bool { return g.socketOrigin(r) }, ReadBufferSize: 16 << 10, WriteBufferSize: 64 << 10}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	who := identityOf(r)
	ghost := isGhostRequest(r) || telemetry.IsGhost(r.Context())
	if ghost {
		ctx = telemetry.WithGhost(ctx)
	}
	done := make(chan struct{})
	close(done)
	s := &speechSocket{g: g, id: "speech_" + db.NewID() + db.NewID(), who: who, conn: conn, ctx: ctx, cancel: cancel, out: make(chan streamFrameOut, realtimeBacklog), limits: limits, opened: g.clock.Now(), ghost: ghost, last: done}
	s.client = g.ClientAs("speech:"+s.id, who)
	g.speechSockets.Store(s.id, s)
	defer g.speechSockets.Delete(s.id)
	s.run(r)
}

// Ends every speech socket as the gateway stops
func (g *Gateway) closeSpeechSockets() {
	g.speechSockets.Range(func(_, v any) bool {
		s := v.(*speechSocket)
		s.fail("the gateway is stopping, connect again in a moment")
		s.end("the gateway is stopping")
		return true
	})
}

func (s *speechSocket) emit(kind string, body map[string]any) {
	if body == nil {
		body = map[string]any{}
	}
	body["type"] = kind
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	s.push(streamFrameOut{data: raw})
}

// Queues a frame for the client, waiting on one that reads slowly.
func (s *speechSocket) push(f streamFrameOut) {
	select {
	case s.out <- f:
	case <-s.ctx.Done():
	}
}

func (s *speechSocket) fail(message string) {
	s.emit("error", map[string]any{"message": message})
}

// Ends the socket for a reason, the first one given winning.
func (s *speechSocket) end(why string) {
	s.ended.CompareAndSwap(nil, &why)
	s.cancel()
}

// Pushes back the idle deadline. Called with the socket locked.
func (s *speechSocket) touch() {
	if s.idle != nil {
		s.idle.Stop()
	}
	if s.limits.Idle <= 0 {
		return
	}
	s.idle = time.AfterFunc(s.limits.Idle, func() {
		s.fail(fmt.Sprintf("idle for %s", s.limits.Idle))
		s.end("it sat idle")
	})
}

// Holds the socket until it ends, writing what is queued and reading the client's events.
func (s *speechSocket) run(r *http.Request) {
	defer s.conn.Close()
	if !s.ghost {
		s.trace = &v1.Trace{Id: db.NewID(), ClientApi: v1.ApiFlavor_API_FLAVOR_OPENAI, Path: speechStreamPath, Kind: v1.TraceKind_TRACE_KIND_SPEECH, Stream: true, StartedAt: timestamppb.New(s.opened), Remote: r.RemoteAddr, RequestId: s.id}
		s.slot = s.g.traces.start(s.trace, s.who.owner)
	}
	defer s.close()
	// One event may carry a clip to speak from
	s.conn.SetReadLimit(32 << 20)
	var wg sync.WaitGroup
	wg.Go(s.write)
	s.mu.Lock()
	s.touch()
	s.mu.Unlock()
	if s.limits.MaxSession > 0 {
		life := time.AfterFunc(s.limits.MaxSession, func() {
			s.fail(fmt.Sprintf("open for %s, the longest a socket may be", s.limits.MaxSession))
			s.end("it reached the longest a socket may stay open")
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
				s.end("client disconnected")
			}
			break
		}
		if kind != websocket.TextMessage {
			s.fail("events are JSON text")
			continue
		}
		if s.handle(raw) || s.ctx.Err() != nil {
			break
		}
	}
	s.cancel()
	wg.Wait()
}

// Writes queued frames until the socket ends.
func (s *speechSocket) write() {
	send := func(f streamFrameOut, wait time.Duration) error {
		kind := websocket.TextMessage
		if f.binary {
			kind = websocket.BinaryMessage
		}
		s.conn.SetWriteDeadline(time.Now().Add(wait))
		return s.conn.WriteMessage(kind, f.data)
	}
	for {
		select {
		case f := <-s.out:
			if send(f, realtimeWrite) != nil {
				s.end("client disconnected")
				return
			}
		case <-s.ctx.Done():
			// What was queued before the end still goes out
			for {
				select {
				case f := <-s.out:
					if send(f, time.Second) != nil {
						return
					}
					continue
				default:
				}
				break
			}
			why := ""
			if p := s.ended.Load(); p != nil {
				why = *p
			}
			s.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, why), time.Now().Add(time.Second))
			s.conn.SetReadDeadline(time.Now().Add(time.Second))
			return
		}
	}
}

// Cancels what is being spoken and finishes the socket's trace
func (s *speechSocket) close() {
	s.cancel()
	s.mu.Lock()
	if s.idle != nil {
		s.idle.Stop()
	}
	if u := s.current; u != nil {
		u.cancel()
	}
	s.mu.Unlock()
	s.speaking.Wait()
	if s.ghost || s.trace == nil {
		return
	}
	s.mu.Lock()
	why := "client disconnected"
	if p := s.ended.Load(); p != nil {
		why = *p
	}
	route, voice := "", ""
	if s.cfg != nil {
		route, voice = s.cfg.route, s.cfg.voice
	}
	summary, _ := json.Marshal(map[string]any{"utterances": s.utterances, "segments": s.sentences, "seconds": s.spoken.Seconds(), "voice": voice, "ended": why})
	s.trace.Route, s.trace.Response, s.trace.Status, s.trace.Stop = route, string(summary), http.StatusSwitchingProtocols, "stop"
	s.mu.Unlock()
	s.g.traces.finish(s.trace, s.who.owner, s.slot)
}

// One event from the client, answering whether it closed the session
func (s *speechSocket) handle(raw []byte) (closed bool) {
	var e struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		s.fail("an event is a JSON object with a type: " + err.Error())
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.touch()
	switch e.Type {
	case "session.config":
		if s.current != nil {
			s.fail("the session is configured between utterances: send input.done first")
			return false
		}
		cfg, err := s.config(raw)
		if err != nil {
			s.fail(err.Error())
			return false
		}
		s.cfg = cfg
	case "input.text":
		if s.cfg == nil {
			s.fail("send session.config before any text")
			return false
		}
		if e.Text == "" {
			return false
		}
		u := s.current
		if u == nil {
			u = s.begin()
		}
		if u.text += len(e.Text); u.text > streamMaxText {
			s.fail(fmt.Sprintf("an utterance holds at most %d bytes of text: send input.done first", streamMaxText))
			return false
		}
		// Text waits here while the teller is full, with the socket unlocked
		s.mu.Unlock()
		u.tell.write(e.Text)
		s.mu.Lock()
	case "input.done":
		if s.cfg == nil {
			s.fail("send session.config before input.done")
			return false
		}
		u := s.current
		if u == nil {
			// A flush with nothing to say still ends an utterance
			u = s.begin()
		}
		s.current = nil
		go s.flush(u)
	case "session.close":
		// What was flushed is still said before the socket closes
		if u := s.current; u != nil {
			s.current = nil
			go s.flush(u)
		}
		last := s.last
		go func() {
			select {
			case <-last:
			case <-s.ctx.Done():
			}
			s.end("the client closed it")
		}()
		return false
	default:
		s.fail(fmt.Sprintf("no event %q: one of session.config, input.text, input.done, session.close", e.Type))
	}
	return false
}

// Starts the utterance the next text belongs to. Called with the socket locked
func (s *speechSocket) begin() *streamUtterance {
	cfg := s.cfg
	ctx, cancel := context.WithCancel(s.ctx)
	u := &streamUtterance{index: s.utterances, ctx: ctx, cancel: cancel, before: s.last, done: make(chan struct{})}
	s.utterances++
	s.last = u.done
	s.speaking.Add(1)
	width := 0
	if cfg.split == splitClause {
		width = clauseWidth
	}
	lead := time.Duration(0)
	if cfg.paced {
		lead = realtimeLead
	}
	u.tell = newTeller(ctx, cancel, voicing{width: width, answer: cfg.answer, whole: cfg.split == splitNone, lead: lead,
		make: func(ctx context.Context, text string, index int) spoke { return s.synthesize(ctx, cfg, u, text, index) },
		send: func(seg spoke) { s.send(cfg, u, seg) },
	})
	s.current = u
	return u
}

// Ends an utterance: the rest of its text is spoken, then the client is told it is done.
func (s *speechSocket) flush(u *streamUtterance) {
	defer s.speaking.Done()
	defer close(u.done)
	defer u.cancel()
	_, err := u.tell.finish(true)
	// Utterances report done in order
	select {
	case <-u.before:
	case <-s.ctx.Done():
		return
	}
	if err != nil && s.ctx.Err() == nil {
		s.fail(fmt.Sprintf("utterance %d stopped after %d of its segments: %v", u.index, u.sent, err))
	}
	s.mu.Lock()
	s.sentences += u.sent
	s.spoken += u.seconds
	s.mu.Unlock()
	s.emit("session.done", map[string]any{"utterance_index": u.index, "total_sentences": u.sent, "seconds": u.seconds.Seconds()})
}

// One segment's audio from the speech route.
func (s *speechSocket) synthesize(ctx context.Context, cfg *streamConfig, u *streamUtterance, text string, index int) spoke {
	samples := cfg.format == formatPCM || cfg.format == formatWAV
	req := map[string]json.RawMessage{}
	for name, value := range cfg.fields {
		if !slices.Contains(streamOnly, name) {
			req[name] = value
		}
	}
	asked := cfg.format
	if samples {
		asked = formatPCM
	}
	if cfg.route != "" && !hasNonNull(req, "model") {
		req["model"], _ = json.Marshal(cfg.route)
	}
	req["input"], _ = json.Marshal(text)
	req["response_format"], _ = json.Marshal(asked)
	body, err := json.Marshal(req)
	if err != nil {
		return spoke{err: err}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, s.g.LocalBase()+chat.OpenAISpeech, bytes.NewReader(body))
	if err != nil {
		return spoke{err: err}
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set(requestcontrol.HeaderRequestID, fmt.Sprintf("%s.%d.%d", s.id, u.index, index))
	if s.ghost {
		hreq.Header.Set(GhostHeader, "1")
	}
	resp, err := s.client.Do(hreq)
	if err != nil {
		return spoke{err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return spoke{err: legFailure(resp)}
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return spoke{err: err}
	}
	if !samples {
		return spoke{file: raw}
	}
	clip := decodeSpeechSamples(resp.Header, raw)
	if cfg.rate > 0 && cfg.rate != clip.Rate {
		clip = audio.Resample(clip, cfg.rate)
	}
	return spoke{samples: clip.Samples, rate: clip.Rate}
}

// Writes one segment to the client.
func (s *speechSocket) send(cfg *streamConfig, u *streamUtterance, seg spoke) {
	// Audio leaves in order, an utterance's after all of the one before it
	select {
	case <-u.before:
	case <-u.ctx.Done():
		return
	}
	ids := map[string]any{"utterance_index": u.index, "sentence_index": u.sent}
	start := with(ids, "sentence_text", seg.text, "format", cfg.format)
	if seg.rate > 0 {
		start["sample_rate"], start["channels"] = seg.rate, 1
	}
	s.emit("audio.start", start)
	switch {
	case seg.file != nil:
		s.push(streamFrameOut{binary: true, data: seg.file})
	case cfg.format == formatWAV:
		s.push(streamFrameOut{binary: true, data: audio.WriteWAV(audio.Clip{Rate: seg.rate, Samples: seg.samples})})
	case cfg.frames:
		step := audio.SamplesIn(streamFrame, seg.rate)
		for at := 0; at < len(seg.samples); at += step {
			s.push(streamFrameOut{binary: true, data: audio.Encode16(seg.samples[at:min(at+step, len(seg.samples))])})
		}
	default:
		s.push(streamFrameOut{binary: true, data: audio.Encode16(seg.samples)})
	}
	s.emit("audio.done", with(ids, "seconds", seg.length().Seconds()))
	u.sent++
	u.seconds += seg.length()
}

// Reads a session.config and picks the route that speaks. Called with the socket locked.
func (s *speechSocket) config(raw []byte) (*streamConfig, error) {
	cfg := &streamConfig{format: formatWAV, split: splitNone}
	if err := json.Unmarshal(raw, &cfg.fields); err != nil {
		return nil, fmt.Errorf("session.config is a JSON object: %v", err)
	}
	str := func(name string) (string, error) {
		v, ok := cfg.fields[name]
		if !ok || isNull(v) {
			return "", nil
		}
		var out string
		if err := json.Unmarshal(v, &out); err != nil {
			return "", fmt.Errorf("%s is a string", name)
		}
		return strings.TrimSpace(out), nil
	}
	flag := func(name string) (bool, error) {
		v, ok := cfg.fields[name]
		if !ok || isNull(v) {
			return false, nil
		}
		var out bool
		if err := json.Unmarshal(v, &out); err != nil {
			return false, fmt.Errorf("%s is true or false", name)
		}
		return out, nil
	}
	var err error
	if cfg.model, err = str("model"); err != nil {
		return nil, err
	}
	// A voice is a name, or an object holding a kept voice's id
	if v, ok := cfg.fields["voice"]; ok && !isNull(v) {
		var byID struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(v, &cfg.voice) != nil {
			if json.Unmarshal(v, &byID) != nil || byID.ID == "" {
				return nil, errors.New("voice is a name, or an object holding the id of a voice")
			}
			cfg.voice = byID.ID
		}
	} else if v, ok := cfg.fields["speaker"]; ok && !isNull(v) {
		// vLLM-Omni's other name for it
		if json.Unmarshal(v, &cfg.voice) != nil {
			return nil, errors.New("speaker is a name")
		}
		cfg.fields["voice"] = v
		delete(cfg.fields, "speaker")
	}
	if format, err := str("response_format"); err != nil {
		return nil, err
	} else if format != "" {
		cfg.format = format
	}
	if split, err := str("split_granularity"); err != nil {
		return nil, err
	} else if split != "" {
		cfg.split = split
	}
	if !slices.Contains([]string{splitNone, splitSentence, splitClause}, cfg.split) {
		return nil, fmt.Errorf("split_granularity is none, sentence or clause, not %q", cfg.split)
	}
	switch input, err := str("input_format"); {
	case err != nil:
		return nil, err
	case input == "" || input == inputText:
	case input == inputMarkdown:
		cfg.answer = true
	default:
		return nil, fmt.Errorf("input_format is text or markdown, not %q", input)
	}
	if mode, err := str("text_input_mode"); err != nil {
		return nil, err
	} else if mode != "" && mode != "buffered" {
		return nil, fmt.Errorf("text_input_mode %q is not served: text is buffered and cut as split_granularity says", mode)
	}
	if stamps, err := flag("word_timestamps"); err != nil {
		return nil, err
	} else if stamps {
		return nil, errors.New("word_timestamps is not supported. Each audio.start event includes the text for its audio segment.")
	}
	if cfg.frames, err = flag("stream_audio"); err != nil {
		return nil, err
	}
	if cfg.paced, err = flag("paced"); err != nil {
		return nil, err
	}
	if cfg.frames && cfg.format != formatPCM {
		return nil, errors.New("stream_audio sends samples as they are made, which needs response_format pcm")
	}
	if v, ok := cfg.fields["sample_rate"]; ok && !isNull(v) {
		if json.Unmarshal(v, &cfg.rate) != nil || cfg.rate < 1 {
			return nil, errors.New("sample_rate is a whole number of samples a second")
		}
		if cfg.format != formatPCM && cfg.format != formatWAV {
			return nil, errors.New("sample_rate applies only to PCM and WAV, which the gateway can resample. Compressed audio uses the model sample rate.")
		}
	}
	route, _, failure := s.g.speakingRoute(s.ctx, s.who, cfg.model, cfg.voice)
	if failure != nil {
		return nil, failure
	}
	cfg.route = route
	return cfg, nil
}

func hasNonNull(m map[string]json.RawMessage, key string) bool {
	v, ok := m[key]
	return ok && !isNull(v)
}

// Decodes a /v1/audio/speech PCM or WAV response into samples with its actual sample rate.
func decodeSpeechSamples(h http.Header, raw []byte) audio.Clip {
	if audio.IsWAV(raw) {
		if clip, err := audio.ReadWAV(raw); err == nil && clip.Rate > 0 {
			return clip
		}
	}
	rate := answeredRate(h)
	if rate <= 0 {
		rate = defaultSpeechRate
	}
	return audio.Clip{Rate: rate, Samples: audio.Decode16(raw)}
}

// Why no route can speak for a request
type speakFailure struct {
	// Whether the model the request named is the trouble, not that nothing speaks
	named   bool
	message string
}

func (f *speakFailure) Error() string { return f.message }

// The route that speaks for a caller naming a model, a voice that has one, both or neither.
func (g *Gateway) speakingRoute(ctx context.Context, who identity, model, voice string) (string, *runtimes.SpeechTraits, *speakFailure) {
	speaks := g.SpeechRoutes()
	ready := func(name string) bool {
		return slices.ContainsFunc(speaks, func(r *v1.SpeechRoute) bool { return r.GetName() == name })
	}
	route := model
	if route == "" && voice != "" && g.voices != nil {
		if v, err := g.voices.Get(ctx, who.account, voice); err == nil {
			route = v.GetModel()
		}
	}
	if route != "" && !ready(route) {
		return "", nil, &speakFailure{named: true, message: "model " + route + " is not a ready speech route"}
	}
	if route == "" {
		if route = g.DefaultSpeechRoute(); route == "" {
			return "", nil, &speakFailure{message: "no ready route speaks: launch a speech model"}
		}
	}
	return route, g.routeSpeech(route), nil
}
