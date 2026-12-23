package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/requestcontrol"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// A chat runtime that streams whatever answer the test set, a few characters at a time
type thinker struct {
	mu sync.Mutex
	// What it answers, in order, the last one again when they run out
	answers []thought
	asked   []map[string]any
	ids     []string
	// How long it waits between pieces of an answer
	pace time.Duration
	// How many requests the client let go of before their end
	dropped int
}

type thought struct {
	text  string
	calls []map[string]any
	fail  bool
}

func (t *thinker) seen() ([]map[string]any, []string, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.asked), slices.Clone(t.ids), t.dropped
}

func (t *thinker) server(tt *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(raw, &req)
		t.mu.Lock()
		answer := t.answers[min(len(t.asked), len(t.answers)-1)]
		t.asked = append(t.asked, req)
		t.ids = append(t.ids, r.Header.Get(requestcontrol.HeaderRequestID))
		t.mu.Unlock()
		if answer.fail {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":{"message":"the model is on fire"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) bool {
			data, _ := json.Marshal(v)
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return false
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return false
			case <-time.After(t.pace):
				return true
			}
		}
		for at := 0; at < len(answer.text); at += 7 {
			if !send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": answer.text[at:min(at+7, len(answer.text))]}}}}) {
				t.mu.Lock()
				t.dropped++
				t.mu.Unlock()
				return
			}
		}
		if len(answer.calls) > 0 {
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": answer.calls}}}})
		}
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 22, "total_tokens": 33}})
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	tt.Cleanup(srv.Close)
	return srv
}

// A transcription runtime that writes out whatever the test set, in order
type listener struct {
	mu     sync.Mutex
	texts  []string
	heard  []time.Duration
	ids    []string
	status int
}

func (l *listener) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(32 << 20)
		var length time.Duration
		if f, _, err := r.FormFile("file"); err == nil {
			raw, _ := io.ReadAll(f)
			if clip, err := audio.ReadWAV(raw); err == nil {
				length = clip.Duration()
			}
		}
		l.mu.Lock()
		text := l.texts[min(len(l.heard), len(l.texts)-1)]
		l.heard = append(l.heard, length)
		l.ids = append(l.ids, r.Header.Get(requestcontrol.HeaderRequestID))
		status := l.status
		l.mu.Unlock()
		if status != 0 {
			w.WriteHeader(status)
			w.Write([]byte(`{"error":{"message":"the transcriber fell over"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"text": text})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A sound the turn detector takes for a voice: a pitch with its harmonics, rising and falling as syllables do
func voiced(rate int, d time.Duration) []int16 {
	out := make([]int16, audio.SamplesIn(d, rate))
	for i := range out {
		at := float64(i) / float64(rate)
		var v float64
		for h := 1; h <= 20; h++ {
			v += math.Sin(2*math.Pi*120*float64(h)*at) / float64(h)
		}
		out[i] = int16(32767 * 0.2 * v * (0.55 + 0.45*math.Sin(2*math.Pi*4*at)))
	}
	return out
}

// The routes a spoken conversation runs over
type voiceRoutes struct {
	think  *thinker
	listen *listener
	speak  *speaker
}

func (h *harness) converses(t *testing.T, answers ...thought) *voiceRoutes {
	t.Helper()
	v := &voiceRoutes{think: &thinker{answers: answers}, listen: &listener{texts: []string{"What is the weather like today?"}}, speak: &speaker{}}
	h.publish("chat", "chat-model", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "chat-served"}, v.think.server(t).URL)
	stt := v.listen.server(t)
	h.publish("stt", "stt-model", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "stt-served"}, stt.URL)
	h.inst.mu.Lock()
	h.inst.vllm = map[string]map[string]string{"stt-" + hostOf(stt): {runtimes.VLLMSupportedTasks: "transcription"}}
	h.inst.mu.Unlock()
	h.speaks("tts", v.speak, wholeClips())
	return v
}

// A client of a spoken conversation
type caller struct {
	t      *testing.T
	conn   *websocket.Conn
	events []map[string]any
}

func (h *harness) call(t *testing.T, query string, header http.Header, protocols ...string) *caller {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, Subprotocols: protocols}
	conn, resp, err := dialer.Dial("ws"+strings.TrimPrefix(h.srv.URL, "http")+realtimePath+query, header)
	if err != nil {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		t.Fatalf("dial: %v (%d)", err, status)
	}
	t.Cleanup(func() { conn.Close() })
	return &caller{t: t, conn: conn}
}

func (c *caller) send(event map[string]any) {
	c.t.Helper()
	if err := c.conn.WriteJSON(event); err != nil {
		c.t.Fatalf("send %v: %v", event["type"], err)
	}
}

// Sends audio as a client does, a tenth of a second to an event
func (c *caller) say(format rtFormat, samples []int16) {
	c.t.Helper()
	step := format.rate() / 10
	for at := 0; at < len(samples); at += step {
		c.send(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(format.encode(samples[at:min(at+step, len(samples))]))})
	}
}

// Reads events until one of a type arrives, failing when another of the named types or the deadline comes first
func (c *caller) until(kind string, not ...string) map[string]any {
	c.t.Helper()
	c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		var e map[string]any
		if err := c.conn.ReadJSON(&e); err != nil {
			c.t.Fatalf("waiting for %s after %v: %v", kind, c.types(), err)
		}
		c.events = append(c.events, e)
		if e["type"] == kind {
			return e
		}
		if slices.Contains(not, e["type"].(string)) {
			raw, _ := json.Marshal(e)
			c.t.Fatalf("got %s while waiting for %s", cut(string(raw), 400), kind)
		}
	}
}

func cut(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

func (c *caller) types() []string {
	out := make([]string, 0, len(c.events))
	for _, e := range c.events {
		out = append(out, e["type"].(string))
	}
	return out
}

func (c *caller) of(kind string) []map[string]any {
	var out []map[string]any
	for _, e := range c.events {
		if e["type"] == kind {
			out = append(out, e)
		}
	}
	return out
}

func at(v any, path ...string) any {
	for _, key := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}

var pcm = rtFormat{Type: formatLPCM, Rate: realtimeRate}

func turnAudio() []int16 {
	return slices.Concat(make([]int16, 12000), voiced(realtimeRate, 1500*time.Millisecond), make([]int16, 30000))
}

func TestASpokenTurnEndToEnd(t *testing.T) {
	h := newHarness(t)
	answer := "It is **sunny** and warm today. You will not need a coat, though a hat might help.\n\n```\nnot said\n```\nEnjoy the day!"
	v := h.converses(t, thought{text: answer})
	c := h.call(t, "?model=chat", nil)
	created := c.until("session.created")
	sess, _ := at(created, "session", "id").(string)
	if !strings.HasPrefix(sess, "sess_") || at(created, "session", "model") != "chat" || at(created, "session", "audio", "input", "turn_detection", "type") != "server_vad" || at(created, "session", "audio", "output", "format", "type") != "audio/pcm" {
		t.Fatalf("session %v", created)
	}
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"instructions": "Be brief.", "audio": map[string]any{"input": map[string]any{"transcription": map[string]any{"model": "stt", "language": "en"}}}}})
	if got := c.until("session.updated", "error"); at(got, "session", "instructions") != "Be brief." || at(got, "session", "audio", "input", "transcription", "model") != "stt" {
		t.Fatalf("updated %v", got)
	}

	c.say(pcm, turnAudio())
	started := c.until("input_audio_buffer.speech_started", "error")
	stopped := c.until("input_audio_buffer.speech_stopped", "error")
	if ms := started["audio_start_ms"].(float64); ms < 100 || ms > 560 {
		t.Fatalf("speech started at %v ms, want the half second it began at less the padding kept before it", ms)
	}
	if ms := stopped["audio_end_ms"].(float64); ms < 1950 || ms > 2300 {
		t.Fatalf("speech stopped at %v ms", ms)
	}
	item, _ := started["item_id"].(string)
	if got := c.until("input_audio_buffer.committed", "error"); got["item_id"] != item {
		t.Fatalf("committed %v, want %s", got, item)
	}
	heard := c.until("conversation.item.input_audio_transcription.completed", "error")
	if heard["transcript"] != "What is the weather like today?" || heard["item_id"] != item {
		t.Fatalf("heard %v", heard)
	}
	done := c.until("response.done", "error")
	if at(done, "response", "status") != "completed" || at(done, "response", "usage", "total_tokens") != 33.0 {
		t.Fatalf("answer ended %v", done)
	}

	// The model was asked with what was heard, as the caller's own request under the session's name
	asked, ids, _ := v.think.seen()
	msgs, _ := asked[0]["messages"].([]any)
	if len(asked) != 1 || len(msgs) != 2 || at(msgs[0], "content") != "Be brief." || at(msgs[1], "role") != "user" || at(msgs[1], "content") != "What is the weather like today?" || asked[0]["model"] != "chat-served" || asked[0]["stream"] != true {
		t.Fatalf("the model was asked %v", asked)
	}
	if ids[0] != sess+".1.think" || v.listen.ids[0] != sess+".1.listen" {
		t.Fatalf("the legs were named %v and %v", ids, v.listen.ids)
	}
	if d := v.listen.heard[0]; d < 1700*time.Millisecond || d > 2200*time.Millisecond {
		t.Fatalf("the transcriber heard %v, want the turn with its padding", d)
	}

	// The answer was spoken in segments, cleaned of what is not said, each going out with its words
	want := []string{"It is sunny and warm today.", "You will not need a coat, though a hat might help.", "Enjoy the day!"}
	said := v.speak.requests()
	var texts []string
	for _, req := range said {
		texts = append(texts, req["input"].(string))
		if req["response_format"] != "pcm" || req["model"] != "tts-served" {
			t.Fatalf("a segment was asked for as %v", req)
		}
	}
	slices.Sort(texts)
	sorted := slices.Clone(want)
	slices.Sort(sorted)
	if !slices.Equal(texts, sorted) {
		t.Fatalf("spoken %q, want %q", texts, want)
	}
	var transcript string
	samples := 0
	for _, e := range c.events {
		switch e["type"] {
		case "response.output_audio_transcript.delta":
			transcript += e["delta"].(string)
		case "response.output_audio.delta":
			raw, err := base64.StdEncoding.DecodeString(e["delta"].(string))
			if err != nil || len(raw) > 2*realtimeRate/5 {
				t.Fatalf("an audio delta of %d bytes: %v", len(raw), err)
			}
			samples += len(raw) / 2
		}
	}
	total := 0
	for _, w := range want {
		total += 240 * len(w)
	}
	if transcript != strings.Join(want, " ") || samples != total {
		t.Fatalf("heard back %q in %d samples, want %q in %d", transcript, samples, strings.Join(want, " "), total)
	}
	if got := c.of("response.output_audio_transcript.done"); len(got) != 1 || got[0]["transcript"] != transcript {
		t.Fatalf("transcript done %v", got)
	}
	// The events come in the order a client builds its state from
	order := []string{"response.created", "response.output_item.added", "response.content_part.added", "response.output_audio_transcript.delta", "response.output_audio.delta", "response.output_audio.done", "response.content_part.done", "response.output_item.done", "response.done"}
	types := c.types()
	last := -1
	for _, kind := range order {
		i := slices.Index(types, kind)
		if i <= last {
			t.Fatalf("%s came at %d, out of order in %v", kind, i, types)
		}
		last = i
	}
	output, _ := at(done, "response", "output").([]any)
	if len(output) != 1 || at(output[0], "role") != "assistant" || at(output[0], "status") != "completed" || at(output[0].(map[string]any)["content"].([]any)[0], "transcript") != transcript {
		t.Fatalf("answer output %v", output)
	}

	// A second turn carries the first, and the session's trace says what happened in it
	v.listen.mu.Lock()
	v.listen.texts = append(v.listen.texts, "And tomorrow?")
	v.listen.mu.Unlock()
	c.say(pcm, turnAudio())
	c.until("response.done", "error")
	asked, ids, _ = v.think.seen()
	msgs, _ = asked[1]["messages"].([]any)
	if len(msgs) != 4 || at(msgs[2], "role") != "assistant" || at(msgs[2], "content") != transcript || at(msgs[3], "content") != "And tomorrow?" || ids[1] != sess+".2.think" {
		t.Fatalf("the second turn asked %v as %v", msgs, ids)
	}
	c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	var tr *v1.Trace
	waitFor(t, "the session's trace", func() bool {
		list, _, _ := h.g.Traces().List(context.Background(), Viewer{All: true}, TraceFilter{}, 0, 100)
		for _, got := range list {
			if got.GetKind() == v1.TraceKind_TRACE_KIND_REALTIME && got.GetFinishedAt() != nil {
				tr = got
			}
		}
		return tr != nil
	})
	full, _, _ := h.g.Traces().Get(context.Background(), Viewer{All: true}, tr.GetId())
	if full.GetRequestId() != sess || full.GetRoute() != "chat" || !strings.Contains(full.GetResponse(), `"turns":2`) || !strings.Contains(full.GetResponse(), "the client closed it") {
		t.Fatalf("session trace %v", full)
	}
}

func TestTalkingOverAnAnswerStopsItAndKeepsWhatWasHeard(t *testing.T) {
	h := newHarness(t)
	long := "This first sentence of the answer is said in full. " + strings.Repeat("Then it goes on and on about nothing at all. ", 30)
	v := h.converses(t, thought{text: long}, thought{text: "Sorry, go ahead."})
	v.think.pace = 15 * time.Millisecond
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.say(pcm, turnAudio())
	first := c.until("response.output_audio.delta", "error")
	answer := first["response_id"]
	// The person speaks while the answer is still being made
	c.say(pcm, slices.Concat(make([]int16, 12000), voiced(realtimeRate, 1500*time.Millisecond)))
	done := c.until("response.done", "error")
	if done["response"].(map[string]any)["id"] != answer || at(done, "response", "status") != "cancelled" || at(done, "response", "status_details", "reason") != "turn_detected" {
		t.Fatalf("the answer talked over ended %v", done["response"])
	}
	waitFor(t, "the model to be let go of", func() bool { _, _, dropped := v.think.seen(); return dropped == 1 })
	spoken := len(v.speak.requests())
	if spoken == 0 || spoken > 8 {
		t.Fatalf("%d segments were asked for of an answer cut off at its start", spoken)
	}
	// The client says how much it played: a fifth of a second, which is not half of the first sentence
	item, _ := first["item_id"].(string)
	c.send(map[string]any{"type": "conversation.item.truncate", "item_id": item, "content_index": 0, "audio_end_ms": 200})
	if got := c.until("conversation.item.truncated", "error"); got["item_id"] != item || got["audio_end_ms"] != 200.0 {
		t.Fatalf("truncated %v", got)
	}
	// The person stops, and the second turn is answered, the model shown only what they heard of the first answer
	c.say(pcm, make([]int16, 30000))
	second := c.until("response.done", "error")
	if at(second, "response", "status") != "completed" {
		t.Fatalf("the second answer ended %v", second["response"])
	}
	asked, _, _ := v.think.seen()
	msgs, _ := asked[len(asked)-1]["messages"].([]any)
	heard, _ := at(msgs[2], "content").(string)
	full := "This first sentence of the answer is said in full."
	if len(msgs) != 4 || at(msgs[2], "role") != "assistant" || heard == "" || !strings.HasPrefix(full, heard) || len(heard) > len(full)/2 || strings.HasSuffix(heard, " ") {
		t.Fatalf("the model was shown %q of the answer it was cut off in, in %d messages", heard, len(msgs))
	}
	// Past what the answer holds is refused, as is an item that is no spoken answer
	c.send(map[string]any{"type": "conversation.item.truncate", "item_id": item, "audio_end_ms": 99999999})
	if got := c.until("error"); !strings.Contains(at(got, "error", "message").(string), "past the") {
		t.Fatalf("truncate past the end: %v", got)
	}
	c.send(map[string]any{"type": "response.cancel"})
	if got := c.until("error"); at(got, "error", "code") != "response_cancel_not_active" {
		t.Fatalf("cancel of nothing: %v", got)
	}
}

func TestTypedTurnsFunctionsAndTextAnswers(t *testing.T) {
	h := newHarness(t)
	call := map[string]any{"index": 0, "id": "call_7", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"city":"Oslo"}`}}
	v := h.converses(t, thought{calls: []map[string]any{call}}, thought{text: "It is cold in Oslo."})
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	tool := map[string]any{"type": "function", "name": "lookup", "description": "Looks a city up", "parameters": map[string]any{"type": "object"}}
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"output_modalities": []string{"text"}, "tools": []any{tool}, "tool_choice": "auto", "max_output_tokens": 200, "temperature": 0.4, "audio": map[string]any{"input": map[string]any{"turn_detection": nil}}}})
	if got := c.until("session.updated", "error"); at(got, "session", "audio", "input", "turn_detection") != nil || at(got, "session", "max_output_tokens") != 200.0 {
		t.Fatalf("updated %v", got["session"])
	}
	c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "How is Oslo?"}}}})
	c.until("conversation.item.done", "error")
	c.send(map[string]any{"type": "response.create"})
	args := c.until("response.function_call_arguments.done", "error")
	if args["name"] != "lookup" || args["arguments"] != `{"city":"Oslo"}` || args["call_id"] != "call_7" {
		t.Fatalf("function call %v", args)
	}
	done := c.until("response.done", "error")
	output, _ := at(done, "response", "output").([]any)
	if at(done, "response", "status") != "completed" || len(output) != 1 || at(output[0], "type") != "function_call" {
		t.Fatalf("answer with a call ended %v", done["response"])
	}
	asked, _, _ := v.think.seen()
	tools, _ := asked[0]["tools"].([]any)
	if len(tools) != 1 || at(tools[0], "function", "name") != "lookup" || asked[0]["max_tokens"] != 200.0 || asked[0]["temperature"] != 0.4 || asked[0]["tool_choice"] != "auto" {
		t.Fatalf("the model was asked with %v", asked[0])
	}
	// No instructions were set and nothing is spoken, so the model is told nothing of speaking
	if msgs := asked[0]["messages"].([]any); len(msgs) != 1 || at(msgs[0], "role") != "user" {
		t.Fatalf("messages of a written answer: %v", msgs)
	}
	// The client runs the function and the answer goes on, written
	c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "function_call_output", "call_id": "call_7", "output": `{"temp":-3}`}})
	c.send(map[string]any{"type": "response.create", "response": map[string]any{"instructions": "Answer in one line.", "metadata": map[string]any{"k": "v"}}})
	done = c.until("response.done", "error")
	if at(done, "response", "status") != "completed" || at(done, "response", "metadata", "k") != "v" {
		t.Fatalf("second answer %v", done["response"])
	}
	var text string
	for _, e := range c.of("response.output_text.delta") {
		text += e["delta"].(string)
	}
	if text != "It is cold in Oslo." || len(c.of("response.output_audio.delta")) != 0 || len(v.speak.requests()) != 0 {
		t.Fatalf("written answer %q, with %d spoken segments", text, len(v.speak.requests()))
	}
	asked, _, _ = v.think.seen()
	msgs := asked[1]["messages"].([]any)
	if len(msgs) != 4 || at(msgs[0], "content") != "Answer in one line." || at(msgs[2], "tool_calls") == nil || at(msgs[3], "role") != "tool" || at(msgs[3], "tool_call_id") != "call_7" || at(msgs[3], "content") != `{"temp":-3}` {
		t.Fatalf("the model was asked again with %v", msgs)
	}
	// An item is fetched whole and removed
	itemID, _ := at(c.of("conversation.item.done")[0], "item", "id").(string)
	c.send(map[string]any{"type": "conversation.item.retrieve", "item_id": itemID})
	if got := c.until("conversation.item.retrieved", "error"); at(got, "item", "id") != itemID {
		t.Fatalf("retrieved %v", got)
	}
	c.send(map[string]any{"type": "conversation.item.delete", "item_id": itemID})
	c.until("conversation.item.deleted", "error")
	c.send(map[string]any{"type": "conversation.item.delete", "item_id": itemID})
	c.until("error")
}

func TestCommittedTurnsTranscriptionSessionsAndWhatGoesWrong(t *testing.T) {
	h := newHarness(t)
	v := h.converses(t, thought{text: "Fine."}, thought{fail: true})
	// A transcription session writes out what it is sent and answers nothing
	c := h.call(t, "?intent=transcription", nil)
	created := c.until("session.created")
	if at(created, "session", "type") != "transcription" || at(created, "session", "object") != "realtime.transcription_session" {
		t.Fatalf("session %v", created)
	}
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"input": map[string]any{"turn_detection": nil, "format": map[string]any{"type": "audio/pcmu"}}}}})
	c.until("session.updated", "error")
	c.send(map[string]any{"type": "input_audio_buffer.commit"})
	if got := c.until("error"); at(got, "error", "code") != "input_audio_buffer_commit_empty" {
		t.Fatalf("an empty commit: %v", got)
	}
	ulaw := rtFormat{Type: formatG711U}
	c.say(ulaw, voiced(telephoneRate, time.Second))
	c.send(map[string]any{"type": "input_audio_buffer.commit"})
	if got := c.until("conversation.item.input_audio_transcription.completed", "error"); got["transcript"] != "What is the weather like today?" {
		t.Fatalf("heard %v", got)
	}
	if d := v.listen.heard[0]; d != time.Second {
		t.Fatalf("the transcriber heard %v of telephone audio", d)
	}
	c.send(map[string]any{"type": "response.create"})
	if got := c.until("error"); !strings.Contains(at(got, "error", "message").(string), "answers nothing") {
		t.Fatalf("an answer asked of a transcription session: %v", got)
	}

	// A turn in which nothing was said leaves the conversation, and nothing answers it
	v.listen.mu.Lock()
	v.listen.texts = []string{"", "  "}
	v.listen.mu.Unlock()
	c = h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.say(pcm, turnAudio())
	committed := c.until("input_audio_buffer.committed", "error")
	if got := c.until("conversation.item.deleted", "error", "response.created"); got["item_id"] != committed["item_id"] {
		t.Fatalf("deleted %v", got)
	}
	// A transcriber that fails says so, and the session lives
	v.listen.mu.Lock()
	v.listen.status = http.StatusInternalServerError
	v.listen.mu.Unlock()
	c.say(pcm, turnAudio())
	if got := c.until("conversation.item.input_audio_transcription.failed", "response.created"); !strings.Contains(at(got, "error", "message").(string), "the transcriber fell over") {
		t.Fatalf("transcription failed %v", got)
	}
	c.until("conversation.item.deleted", "response.created")
	if asked, _, _ := v.think.seen(); len(asked) != 0 {
		t.Fatalf("the model was asked %d times about nothing", len(asked))
	}
	// A model that fails ends the answer as failed, in its own words
	v.listen.mu.Lock()
	v.listen.status, v.listen.texts = 0, []string{"Hello?"}
	v.listen.mu.Unlock()
	c.say(pcm, turnAudio())
	c.until("response.done", "error")
	c.say(pcm, turnAudio())
	done := c.until("response.done", "error")
	if at(done, "response", "status") != "failed" || !strings.Contains(at(done, "response", "status_details", "error", "message").(string), "the model is on fire") {
		t.Fatalf("a failed answer ended %v", done["response"])
	}
	// What a client gets wrong is said, naming the field, and the session lives
	for want, event := range map[string]map[string]any{
		"unknown_event":              {"type": "response.dance"},
		"session.audio.input.fmt":    {"type": "session.update", "session": map[string]any{"audio": map[string]any{"input": map[string]any{"fmt": 1}}}},
		"session.audio.output.voice": {"type": "session.update", "session": map[string]any{"audio": map[string]any{"output": map[string]any{"voice": "other"}}}},
		"session.model":              {"type": "session.update", "session": map[string]any{"model": "another"}},
		"session.tools[0]":           {"type": "session.update", "session": map[string]any{"tools": []any{map[string]any{"type": "mcp"}}}},
		"audio":                      {"type": "input_audio_buffer.append", "audio": "@@@"},
		"response.conversation":      {"type": "response.create", "response": map[string]any{"conversation": "none"}},
	} {
		c.send(event)
		got := c.until("error")
		if at(got, "error", "param") != want && at(got, "error", "code") != want {
			t.Errorf("%v answered %v, want it to name %s", event, got["error"], want)
		}
	}
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"instructions": "still here"}})
	c.until("session.updated", "error")
}

func TestNoRouteThatSpeaksOrHears(t *testing.T) {
	h := newHarness(t)
	think := &thinker{answers: []thought{{text: "Hello."}}}
	h.publish("chat", "chat-model", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "chat-served"}, think.server(t).URL)
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	// Nothing transcribes and the model does not hear: the turn cannot be heard, and the client is told why
	c.say(pcm, turnAudio())
	if got := c.until("conversation.item.input_audio_transcription.failed"); !strings.Contains(at(got, "error", "message").(string), "launch a model that transcribes") {
		t.Fatalf("with nothing to hear by: %v", got)
	}
	// Nothing speaks: a typed turn's answer fails saying so, and a written one is made
	c.send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Hi"}}}})
	c.send(map[string]any{"type": "response.create"})
	done := c.until("response.done", "error")
	if at(done, "response", "status") != "failed" || !strings.Contains(at(done, "response", "status_details", "error", "message").(string), "no ready route speaks") {
		t.Fatalf("with nothing to speak by: %v", done["response"])
	}
	c.send(map[string]any{"type": "response.create", "response": map[string]any{"output_modalities": []string{"text"}}})
	if done = c.until("response.done", "error"); at(done, "response", "status") != "completed" {
		t.Fatalf("a written answer: %v", done["response"])
	}
	// A model nobody serves, and no model at all, are refused before the socket opens
	for query, status := range map[string]int{"?model=nobody": http.StatusNotFound, "": http.StatusBadRequest} {
		_, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.srv.URL, "http")+realtimePath+query, nil)
		if err == nil || resp == nil || resp.StatusCode != status {
			t.Fatalf("%q opened or answered %v, want %d", query, resp, status)
		}
	}
	// Asked for plainly, the path wants a socket only when nothing else is wrong, which is how a browser learns why one
	// would not open
	if r := h.do(http.MethodGet, realtimePath+"?model=chat", ""); r.status != http.StatusUpgradeRequired {
		t.Fatalf("a plain request answered %d", r.status)
	}
	if r := h.do(http.MethodGet, realtimePath+"?model=nobody", ""); r.status != http.StatusNotFound || !strings.Contains(string(r.body), "nobody is not served") {
		t.Fatalf("a plain request for a model nobody serves answered %d %s", r.status, r.body)
	}
}

func TestASessionWithNoVoiceKeepsTheOneItStartedIn(t *testing.T) {
	h := newHarness(t)
	v := h.converses(t, thought{text: "The first sentence of this answer is long enough to speak from. The second one follows it. And a third."}, thought{text: "Another answer entirely."})
	// Clips long enough to speak from, three seconds for the first sentence
	v.speak.stretch = 5
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.say(pcm, turnAudio())
	c.until("response.done", "error")
	c.say(pcm, turnAudio())
	c.until("response.done", "error")
	said := v.speak.requests()
	if len(said) != 4 {
		t.Fatalf("%d segments spoken", len(said))
	}
	first := slices.IndexFunc(said, func(r map[string]any) bool { return strings.HasPrefix(r["input"].(string), "The first sentence") })
	if first != 0 || said[0]["ref_audio"] != nil {
		t.Fatalf("the first segment was request %d and spoke from %v", first, said[0]["ref_audio"] != nil)
	}
	for i, req := range said[1:] {
		wav, _, ok := audio.ParseDataURL(fmt.Sprint(req["ref_audio"]))
		clip, err := audio.ReadWAV(wav)
		if !ok || err != nil || len(clip.Samples) != 5*240*len(said[0]["input"].(string)) || req["ref_text"] != said[0]["input"] {
			t.Fatalf("segment %d spoke from %v with the words %v", i+1, err, req["ref_text"])
		}
	}
}

func TestASessionSpeaksInItsVoiceAtItsFormat(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.defaults = &v1.VoiceDefaults{TranscriptionModel: "stt", SpeechModel: "tts"} })
	v := h.converses(t, thought{text: "Hello there, this is a test."})
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"output": map[string]any{"voice": map[string]any{"id": "Vivian"}, "speed": 1.5, "format": map[string]any{"type": "audio/pcma"}}}}})
	if got := c.until("session.updated", "error"); at(got, "session", "audio", "output", "voice") != "Vivian" || at(got, "session", "audio", "output", "format", "type") != "audio/pcma" {
		t.Fatalf("updated %v", got["session"])
	}
	c.say(pcm, turnAudio())
	c.until("response.done", "error")
	said := v.speak.requests()
	if len(said) != 1 || said[0]["voice"] != "Vivian" || said[0]["speed"] != 1.5 || said[0]["ref_audio"] != nil {
		t.Fatalf("spoken as %v", said)
	}
	// Telephone audio goes out at its own rate, a byte a sample
	bytes := 0
	for _, e := range c.of("response.output_audio.delta") {
		raw, _ := base64.StdEncoding.DecodeString(e["delta"].(string))
		bytes += len(raw)
	}
	if want := 80 * len("Hello there, this is a test."); bytes != want {
		t.Fatalf("%d bytes of telephone audio, want %d", bytes, want)
	}
	// Once an answer was spoken the voice stays
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"output": map[string]any{"voice": "other"}}}})
	if got := c.until("error"); at(got, "error", "param") != "session.audio.output.voice" {
		t.Fatalf("a voice changed mid conversation: %v", got)
	}
}

func TestRealtimeLimitsAndKeys(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.keys = []string{"sk-test"} })
	h.converses(t, thought{text: "Hi."})
	url := "ws" + strings.TrimPrefix(h.srv.URL, "http") + realtimePath + "?model=chat"
	if _, resp, err := websocket.DefaultDialer.Dial(url, nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no key opened a conversation: %v", resp)
	}
	// A header, or from a browser a subprotocol, carries the key
	c := h.call(t, "?model=chat", http.Header{"Authorization": {"Bearer sk-test"}})
	c.until("session.created")
	b := h.call(t, "?model=chat", nil, realtimeProtocol, keyProtocol+"sk-test")
	b.until("session.created")
	if b.conn.Subprotocol() != realtimeProtocol {
		t.Fatalf("subprotocol %q", b.conn.Subprotocol())
	}
	// A page elsewhere may open one with a key it holds, never on the browser's own credentials alone
	if _, resp, err := (&websocket.Dialer{Subprotocols: []string{realtimeProtocol, keyProtocol + "sk-test"}}).Dial(url, http.Header{"Origin": {"https://elsewhere.example"}}); err != nil {
		t.Fatalf("a page with a key was refused: %v %v", err, resp)
	}
	// More audio than a turn may wait with is dropped and said
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"input": map[string]any{"turn_detection": nil}}}})
	c.until("session.updated")
	h.g.conversations.Range(func(_, v any) bool {
		v.(*rtSession).limits.MaxBuffer = 2 * time.Second
		return true
	})
	c.say(pcm, make([]int16, 3*realtimeRate))
	if got := c.until("error"); at(got, "error", "code") != "input_audio_buffer_full" {
		t.Fatalf("an overfull buffer: %v", got)
	}
	// The gateway stopping ends every conversation with the code a restart has
	h.g.closeConversations()
	c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			if !websocket.IsCloseError(err, websocket.CloseServiceRestart) {
				t.Fatalf("closed with %v", err)
			}
			break
		}
	}
}

func TestSessionsAtOnceAndLifetimes(t *testing.T) {
	h := newHarness(t)
	h.converses(t, thought{text: "Hi."})
	h.g.cfg.Realtime = RealtimeLimits{MaxSessions: 1, MaxSession: 400 * time.Millisecond, Idle: time.Hour}
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	_, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(h.srv.URL, "http")+realtimePath+"?model=chat", nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a second conversation: %v %v", resp, err)
	}
	if got := c.until("error"); at(got, "error", "code") != "session_expired" {
		t.Fatalf("at the end of its life: %v", got)
	}
	// An idle one is closed too, and its place is free again
	h.g.cfg.Realtime = RealtimeLimits{MaxSessions: 1, MaxSession: time.Hour, Idle: 300 * time.Millisecond}
	waitFor(t, "the first conversation to end", func() bool { return h.g.sessions.Load() == 0 })
	c = h.call(t, "?model=chat", nil)
	c.until("session.created")
	if got := c.until("error"); at(got, "error", "code") != "session_idle" {
		t.Fatalf("left idle: %v", got)
	}
}

func TestARealtimeModelIsHandedTheSocket(t *testing.T) {
	h := newHarness(t)
	var seen []string
	var mu sync.Mutex
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{Subprotocols: []string{realtimeProtocol}}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		mu.Lock()
		seen = append(seen, r.URL.RawQuery)
		mu.Unlock()
		conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_native"}})
		for {
			var e map[string]any
			if conn.ReadJSON(&e) != nil {
				return
			}
			conn.WriteJSON(map[string]any{"type": "echo", "of": e["type"]})
		}
	}))
	t.Cleanup(up.Close)
	h.publish("omni", "omni-model", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "omni-served"}, up.URL)
	h.inst.mu.Lock()
	h.inst.caps = map[string][]string{"omni-" + hostOf(up): {runtimes.CapabilityRealtime, runtimes.CapabilitySpeech}}
	h.inst.mu.Unlock()
	c := h.call(t, "?model=omni", nil)
	if got := c.until("session.created"); at(got, "session", "id") != "sess_native" {
		t.Fatalf("the runtime's own session did not come through: %v", got)
	}
	c.send(map[string]any{"type": "response.create"})
	if got := c.until("echo"); got["of"] != "response.create" {
		t.Fatalf("echo %v", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "model=omni-served" {
		t.Fatalf("the runtime was dialed with %v", seen)
	}
}

func TestSessionSettings(t *testing.T) {
	c := newRTConfig(sessionRealtime, "chat")
	set := func(raw string) *rtError { return c.apply(json.RawMessage(raw), false) }
	// The names the protocol used before its present ones are still read
	if err := set(`{"modalities":["text","audio"],"voice":"nick","input_audio_format":"g711_ulaw","output_audio_format":"pcm16","input_audio_transcription":{"model":"stt"},"turn_detection":{"type":"semantic_vad","eagerness":"high","create_response":false}}`); err != nil {
		t.Fatal(err)
	}
	if !c.speaks() || c.voice != "nick" || c.input.Type != formatG711U || c.input.rate() != 8000 || c.output.rate() != 24000 || c.transcription.Model != "stt" || c.turns.Type != "server_vad" || c.turns.SilenceDurationMs != 400 || c.turns.CreateResponse || !c.turns.InterruptResponse {
		t.Fatalf("legacy settings read as %+v, turns %+v", c, c.turns)
	}
	// Only what is sent changes
	if err := set(`{"audio":{"input":{"turn_detection":{"threshold":0.8}}}}`); err != nil || c.turns.Threshold != 0.8 || c.turns.SilenceDurationMs != 400 || c.voice != "nick" {
		t.Fatalf("partial update: %v %+v", err, c.turns)
	}
	for raw, param := range map[string]string{
		`{"audio":{"input":{"format":{"type":"audio/pcm","rate":16000}}}}`: "session.audio.input.format",
		`{"audio":{"input":{"turn_detection":{"threshold":2}}}}`:           "session.audio.input.turn_detection.threshold",
		`{"audio":{"input":{"turn_detection":{"type":"psychic"}}}}`:        "session.audio.input.turn_detection.type",
		`{"audio":{"input":{"turn_detection":{"idle_timeout_ms":5}}}}`:     "session.audio.input.turn_detection.idle_timeout_ms",
		`{"audio":{"output":{"speed":9}}}`:                                 "session.audio.output.speed",
		`{"output_modalities":["smell"]}`:                                  "session.output_modalities",
		`{"type":"transcription"}`:                                         "session.type",
		`{"prompt":{"id":"pmpt_1"}}`:                                       "session.prompt",
		`{"nonsense":1}`:                                                   "session.nonsense",
	} {
		if err := set(raw); err == nil || err.param != param {
			t.Errorf("%s: %v, want it to name %s", raw, err, param)
		}
	}
	// A refused update changes nothing
	if c.turns.Threshold != 0.8 || c.speed != 1 {
		t.Fatalf("a refused update left %+v", c.turns)
	}
	if err := c.apply(json.RawMessage(`{"audio":{"output":{"voice":"nick"}}}`), true); err != nil {
		t.Fatalf("the same voice again after speaking: %v", err)
	}
	obj := c.object("sess_1", time.Unix(100, 0))
	if at(obj, "audio", "input", "transcription") == nil || obj["expires_at"] != int64(100) || at(obj, "audio", "output", "voice") != "nick" {
		t.Fatalf("object %v", obj)
	}
	// Each format carries samples its own way and back
	samples := []int16{0, 1000, -1000, 20000}
	for _, f := range []rtFormat{{Type: formatLPCM}, {Type: formatG711U}, {Type: formatG711A}} {
		got := f.decode(f.encode(samples))
		for i := range samples {
			if d := int(got[i]) - int(samples[i]); d > 1000 || d < -1000 {
				t.Fatalf("%s carried %v as %v", f.Type, samples, got)
			}
		}
	}
}

func TestTurnsOwedAnAnswerAreGivenOne(t *testing.T) {
	h := newHarness(t)
	v := h.converses(t, thought{text: "This first answer takes a while to be written out in full."}, thought{text: "And the second."}, thought{text: "Third time."})
	v.think.pace = 60 * time.Millisecond
	v.listen.mu.Lock()
	v.listen.texts = []string{"First question?", "Second question?", "", "Third question?"}
	v.listen.mu.Unlock()
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	// A session that lets its answers finish: speaking over one does not stop it, and the turn is answered after it
	c.send(map[string]any{"type": "session.update", "session": map[string]any{"audio": map[string]any{"input": map[string]any{"turn_detection": map[string]any{"type": "server_vad", "interrupt_response": false}}}}})
	c.until("session.updated", "error")
	c.say(pcm, turnAudio())
	c.until("response.created", "error")
	c.say(pcm, turnAudio())
	first := c.until("response.done", "error")
	if at(first, "response", "status") != "completed" {
		t.Fatalf("the answer spoken over ended %v", first["response"])
	}
	second := c.until("response.done", "error")
	asked, _, dropped := v.think.seen()
	if at(second, "response", "status") != "completed" || len(asked) != 2 || dropped != 0 {
		t.Fatalf("the second turn ended %v after %d requests, %d let go of", second["response"], len(asked), dropped)
	}
	msgs, _ := asked[1]["messages"].([]any)
	// The first answer is read after the question it answered, though the second question was asked before it was said
	if len(msgs) != 4 || at(msgs[1], "content") != "First question?" || at(msgs[2], "content") != "This first answer takes a while to be written out in full." || at(msgs[3], "content") != "Second question?" {
		t.Fatalf("the second turn asked %v", msgs)
	}
	// A noise that sets off a turn while nothing is being said owes nothing: no answer is made of it
	c.say(pcm, turnAudio())
	c.until("conversation.item.deleted", "error", "response.created")
	// And the turn after it is answered as any is
	c.say(pcm, turnAudio())
	if third := c.until("response.done", "error"); at(third, "response", "status") != "completed" {
		t.Fatalf("the turn after a noise ended %v", third["response"])
	}
	if asked, _, _ = v.think.seen(); len(asked) != 3 {
		t.Fatalf("%d requests in all, want one for each turn in which something was said", len(asked))
	}
}

func TestAnAnswerIsSentOnlyALittleAheadOfItsPlaying(t *testing.T) {
	h := newHarness(t)
	// A short opening, then three sentences too long for any two to be said as one segment: four segments, of two and
	// a half seconds and then five each, made in no time at all
	long := "This sentence runs on and on with no pause at all so that it fills a whole segment by itself and leaves no room for another one."
	v := h.converses(t, thought{text: "This sentence is exactly as long as it needs to be for the test. " + strings.Repeat(long+" ", 3)})
	v.speak.stretch = 4
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.say(pcm, turnAudio())
	began := time.Now()
	c.until("response.output_audio.delta", "error")
	c.until("response.output_audio_transcript.delta", "error")
	// The second segment follows at once, being within the lead. The third waits for the playing to catch up
	c.until("response.output_audio_transcript.delta", "error")
	if waited := time.Since(began); waited < time.Second {
		t.Fatalf("the third segment went out %v after the first, with seven seconds of audio not yet played", waited)
	}
	// Talking over it while it waits stops it there, and the fourth segment is never sent
	c.say(pcm, slices.Concat(make([]int16, 12000), voiced(realtimeRate, 1500*time.Millisecond), make([]int16, 30000)))
	done := c.until("response.done", "error")
	if at(done, "response", "status") != "cancelled" {
		t.Fatalf("the answer talked over ended %v", done["response"])
	}
	if n := len(c.of("response.output_audio_transcript.delta")); n > 3 {
		t.Fatalf("%d segments went out of an answer cut off while it waited", n)
	}
}

func TestANoiseThatCutsAnAnswerBeforeAWordLeavesItsTurnOwedOne(t *testing.T) {
	h := newHarness(t)
	v := h.converses(t, thought{text: "An answer that is a long time coming, one piece after another."}, thought{text: "Here it is again."})
	v.think.pace = 150 * time.Millisecond
	v.listen.mu.Lock()
	v.listen.texts = []string{"A real question?", ""}
	v.listen.mu.Unlock()
	c := h.call(t, "?model=chat", nil)
	c.until("session.created")
	c.say(pcm, turnAudio())
	c.until("response.created", "error")
	// A sound, while the answer is still being thought of, stops it. Nothing was said in the sound, and nothing had
	// been said of the answer, so the question is asked again
	c.say(pcm, turnAudio())
	first := c.until("response.done", "error")
	if at(first, "response", "status") != "cancelled" || at(first, "response", "status_details", "reason") != "turn_detected" || len(c.of("response.output_audio.delta")) != 0 {
		t.Fatalf("the answer a sound cut off ended %v", first["response"])
	}
	second := c.until("response.done", "error")
	asked, _, _ := v.think.seen()
	if at(second, "response", "status") != "completed" || len(asked) != 2 {
		t.Fatalf("the question was asked %d times and ended %v", len(asked), second["response"])
	}
	msgs, _ := asked[1]["messages"].([]any)
	if len(msgs) != 2 || at(msgs[1], "content") != "A real question?" {
		t.Fatalf("asked again as %v", msgs)
	}
}
