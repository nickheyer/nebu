package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/pkg/audio"
	"github.com/nickheyer/nebu/pkg/requestcontrol"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
)

// A request the session makes of the gateway as its caller, named so that a search for the session finds every one
func (s *rtSession) leg(ctx context.Context, name, path, contentType string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.g.LocalBase()+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(requestcontrol.HeaderRequestID, s.id+"."+name)
	return s.client.Do(req)
}

// What the gateway said went wrong with a leg, in its own words
func legFailure(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &body) == nil && body.Error.Message != "" {
		msg = body.Error.Message
	}
	return fmt.Errorf("%s", firstOf(msg, resp.Status))
}

// Has a spoken item written out, unless the model that answers hears it as it is. Called with the session locked
func (s *rtSession) listen(it *rtItem) {
	it.heard = make(chan struct{})
	route, failure := s.listenRoute()
	if failure != nil {
		s.unheard(it, failure.message)
		close(it.heard)
		return
	}
	// A model that hears takes the audio as it is, with nothing to write out
	if route == "" {
		close(it.heard)
		return
	}
	turn := s.turns + 1
	cfg := rtTranscription{}
	if s.cfg.transcription != nil {
		cfg = *s.cfg.transcription
	}
	go func() {
		text, err := s.transcribe(route, cfg, it, turn)
		s.mu.Lock()
		defer s.mu.Unlock()
		switch {
		case s.ctx.Err() != nil:
		case err != nil:
			s.unheard(it, err.Error())
		case text == "":
			// Nothing was said: a noise that set off the turn, or a silence a client committed
			s.drop(it)
		default:
			it.text = text
			s.emit("conversation.item.input_audio_transcription.completed", map[string]any{"item_id": it.id, "content_index": 0, "transcript": text,
				"usage": map[string]any{"type": "duration", "seconds": audio.Duration(len(it.samples), it.rate).Seconds()}})
		}
		close(it.heard)
		s.settle()
	}()
}

// Tells the client an item could not be written out and takes it from the conversation, since nothing would answer it
func (s *rtSession) unheard(it *rtItem, why string) {
	s.emit("conversation.item.input_audio_transcription.failed", map[string]any{"item_id": it.id, "content_index": 0,
		"error": map[string]any{"type": "transcription_error", "code": "transcription_failed", "message": why, "param": nil}})
	s.drop(it)
}

func (s *rtSession) drop(it *rtItem) {
	if at := slices.Index(s.items, it); at >= 0 {
		s.items = slices.Delete(s.items, at, at+1)
		s.emit("conversation.item.deleted", map[string]any{"item_id": it.id})
	}
}

// Writes out what an item says through a route that transcribes
func (s *rtSession) transcribe(route string, cfg rtTranscription, it *rtItem, turn int) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", route)
	mw.WriteField("response_format", "json")
	if cfg.Language != "" {
		mw.WriteField("language", cfg.Language)
	}
	if cfg.Prompt != "" {
		mw.WriteField("prompt", cfg.Prompt)
	}
	fw, err := mw.CreateFormFile("file", "turn.wav")
	if err != nil {
		return "", err
	}
	fw.Write(audio.WriteWAV(audio.Clip{Rate: it.rate, Samples: it.samples}))
	mw.Close()
	resp, err := s.leg(s.ctx, fmt.Sprintf("%d.listen", turn), chat.OpenAITranscriptions, mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", legFailure(resp)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("%s answered no transcript: %w", route, err)
	}
	return strings.TrimSpace(out.Text), nil
}

// One answer being made
type rtAnswer struct {
	s      *rtSession
	id     string
	turn   int
	ctx    context.Context
	cancel context.CancelFunc
	// What this answer sets apart from the session
	instructions *string
	speaks       bool
	tools        []json.RawMessage
	toolChoice   json.RawMessage
	maxTokens    json.RawMessage
	temperature  *float64
	metadata     json.RawMessage
	// Why the answer was stopped before its end, empty for one that ran to it. Under the session's lock
	stopped string
	// The turns this answer is given to, which were owed one when it began, and how far the conversation had got then
	owing []*rtItem
	order int
	// The message the assistant is saying and the functions it called, in the order they were added
	item   *rtItem
	output []*rtItem
	usage  map[string]any
}

// Stops the answer for a reason. Called with the session locked
func (a *rtAnswer) stop(reason string) {
	if a.stopped == "" {
		a.stopped = reason
	}
	a.cancel()
}

func (a *rtAnswer) object(status string, details map[string]any) map[string]any {
	out := make([]any, 0, len(a.output))
	for _, it := range a.output {
		out = append(out, it.object(false))
	}
	modalities := []string{"text"}
	if a.speaks {
		modalities = []string{"audio"}
	}
	obj := map[string]any{"id": a.id, "object": "realtime.response", "status": status, "status_details": details, "output": out, "output_modalities": modalities,
		"conversation_id": "conv_" + strings.TrimPrefix(a.s.id, "sess_"), "usage": a.usage, "metadata": nil,
		"audio": map[string]any{"output": map[string]any{"format": a.s.cfg.output, "voice": a.s.cfg.voice}}}
	if len(a.metadata) > 0 {
		obj["metadata"] = a.metadata
	}
	return obj
}

// Starts an answer, by the client's ask or because a turn ended. Called with the session locked
func (s *rtSession) respond(raw json.RawMessage) *rtError {
	if s.cfg.kind != sessionRealtime {
		return &rtError{kind: "invalid_request_error", code: "invalid_request", message: "a transcription session writes out what is said and answers nothing"}
	}
	if s.answer != nil {
		return &rtError{kind: "invalid_request_error", code: "conversation_already_has_active_response", message: "answer " + s.answer.id + " is still being made, cancel it or wait for it"}
	}
	a := &rtAnswer{s: s, id: s.newID("resp"), instructions: s.cfg.instructions, speaks: s.cfg.speaks(), tools: s.cfg.tools, toolChoice: s.cfg.toolChoice, maxTokens: s.cfg.maxOutputTokens, temperature: s.cfg.temperature}
	if len(raw) > 0 && !isNull(raw) {
		set, ok := fields(raw)
		if !ok {
			return rtInvalid("response", "response is an object of what this answer sets apart")
		}
		for name, value := range set {
			switch name {
			case "instructions":
				var text string
				if json.Unmarshal(value, &text) != nil {
					return rtInvalid("response.instructions", "instructions is text")
				}
				a.instructions = &text
			case "output_modalities", "modalities":
				var list []string
				if json.Unmarshal(value, &list) != nil || len(list) == 0 {
					return rtInvalid("response."+name, "%s is [\"audio\"] or [\"text\"]", name)
				}
				a.speaks = slices.Contains(list, "audio")
			case "tools":
				if json.Unmarshal(value, &a.tools) != nil {
					return rtInvalid("response.tools", "tools is a list of functions")
				}
			case "tool_choice":
				a.toolChoice = value
			case "max_output_tokens", "max_response_output_tokens":
				a.maxTokens = value
			case "temperature":
				var t float64
				if json.Unmarshal(value, &t) != nil {
					return rtInvalid("response.temperature", "temperature is a number")
				}
				a.temperature = &t
			case "metadata":
				a.metadata = value
			case "conversation":
				var where string
				if json.Unmarshal(value, &where) != nil || where != "auto" && where != "" {
					return rtInvalid("response.conversation", "an answer is made in the conversation and is part of it, answers apart from it are not made here")
				}
			case "audio", "voice", "output_audio_format":
				// The voice and the format are the session's
			default:
				return rtInvalid("response."+name, "response.%s is not something an answer sets", name)
			}
		}
	}
	s.turns++
	a.turn = s.turns
	a.ctx, a.cancel = context.WithCancel(s.ctx)
	// What the answer says takes its place after what had been said when it began, ahead of anything said since
	a.order = s.order
	// Every turn owed an answer is given this one
	for _, it := range s.items {
		if it.owed {
			it.owed = false
			a.owing = append(a.owing, it)
		}
	}
	s.answer = a
	s.emit("response.created", map[string]any{"response": a.object("in_progress", nil)})
	go a.run()
	return nil
}

// A function tool as a chat request names it
func chatTool(raw json.RawMessage) any {
	var t struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	}
	json.Unmarshal(raw, &t)
	return map[string]any{"type": "function", "function": t}
}

// The conversation as the messages of a chat request. Called with the session locked
func (a *rtAnswer) messages(hears bool) []map[string]any {
	s := a.s
	system := spokenInstructions
	switch {
	case a.instructions != nil && strings.TrimSpace(*a.instructions) != "":
		system = *a.instructions
	case !a.speaks:
		system = ""
	}
	var out []map[string]any
	if system != "" {
		out = append(out, map[string]any{"role": "system", "content": system})
	}
	for _, it := range s.items {
		switch it.kind {
		case "function_call":
			call := map[string]any{"id": it.callID, "type": "function", "function": map[string]any{"name": it.name, "arguments": it.arguments}}
			// Calls made in one answer are one assistant turn
			if n := len(out); n > 0 && out[n-1]["role"] == "assistant" && out[n-1]["tool_calls"] != nil {
				out[n-1]["tool_calls"] = append(out[n-1]["tool_calls"].([]any), call)
				continue
			}
			out = append(out, map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{call}})
		case "function_call_output":
			out = append(out, map[string]any{"role": "tool", "tool_call_id": it.callID, "content": it.output})
		default:
			switch {
			case it.text != "":
				out = append(out, map[string]any{"role": it.role, "content": it.text})
			case it.role == "user" && it.spoken && hears && len(it.samples) > 0:
				wav := audio.WriteWAV(audio.Clip{Rate: it.rate, Samples: it.samples})
				out = append(out, map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(wav), "format": "wav"}}}})
			}
		}
	}
	return out
}

// The chat request of an answer. Called with the session locked
func (a *rtAnswer) request(hears bool) ([]byte, error) {
	s := a.s
	body := map[string]any{"model": s.cfg.model, "messages": a.messages(hears), "stream": true, "stream_options": map[string]any{"include_usage": true}}
	if len(a.tools) > 0 {
		tools := make([]any, 0, len(a.tools))
		for _, t := range a.tools {
			tools = append(tools, chatTool(t))
		}
		body["tools"] = tools
		if len(a.toolChoice) > 0 {
			var named struct {
				Type string `json:"type"`
				Name string `json:"name"`
			}
			if json.Unmarshal(a.toolChoice, &named) == nil && named.Type == "function" && named.Name != "" {
				body["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": named.Name}}
			} else {
				body["tool_choice"] = a.toolChoice
			}
		}
	}
	var limit int
	if json.Unmarshal(a.maxTokens, &limit) == nil && limit > 0 {
		body["max_tokens"] = limit
	}
	if a.temperature != nil {
		body["temperature"] = *a.temperature
	}
	if s.cfg.effort != "" {
		body["reasoning_effort"] = s.cfg.effort
	}
	return json.Marshal(body)
}

// A function call as a chat stream builds it up
type rtCall struct {
	id, name string
	args     strings.Builder
}

// Makes the answer: waits for what was said to be written out, asks the model, and speaks what it writes as it
// writes it
func (a *rtAnswer) run() {
	s := a.s
	failure := a.make()
	s.mu.Lock()
	defer s.mu.Unlock()
	status, details := "completed", map[string]any(nil)
	switch {
	case a.stopped != "":
		status, details = "cancelled", map[string]any{"type": "cancelled", "reason": a.stopped}
	case s.ctx.Err() != nil:
		status, details = "cancelled", map[string]any{"type": "cancelled", "reason": "client_cancelled"}
	case failure != nil && a.item != nil && a.item.text != "":
		// The answer broke off part way, the writing of it or the speaking of it: what was said stands
		status, details = "incomplete", map[string]any{"type": "incomplete", "reason": "error", "error": map[string]any{"type": "server_error", "code": "response_interrupted", "message": failure.Error()}}
	case failure != nil:
		status, details = "failed", map[string]any{"type": "failed", "error": map[string]any{"type": "server_error", "code": "response_failed", "message": failure.Error()}}
	}
	a.close(status)
	a.cancel()
	// An answer cut off by a sound before a word of it was said has answered nothing. If the sound turns out to be no
	// turn, the turns it was for are still owed one
	if a.stopped == "turn_detected" && a.item == nil {
		for _, it := range a.owing {
			it.owed = s.item(it.id) != nil
		}
	}
	s.emit("response.done", map[string]any{"response": a.object(status, details)})
	if s.answer == a {
		s.answer = nil
	}
	s.touch()
	if status == "completed" {
		s.awaitSpeech(a)
	}
	// A turn that ended while this answer was being made is answered now
	s.settle()
}

// Whether everything said so far has been written out, or was found to hold nothing
func (s *rtSession) allHeard() bool {
	for _, it := range s.items {
		if it.heard == nil {
			continue
		}
		select {
		case <-it.heard:
		default:
			return false
		}
	}
	return true
}

// Answers the turns owed an answer once nothing stands in the way: nobody is speaking, no answer is being made, and
// everything said has been written out. A turn in which nothing was said has left by then, and owes nothing: an
// answer it cut off is not taken up again. Called with the session locked
func (s *rtSession) settle() {
	if s.answer != nil || s.speaking || s.ctx.Err() != nil || !s.allHeard() {
		return
	}
	if !slices.ContainsFunc(s.items, func(it *rtItem) bool { return it.owed }) {
		return
	}
	if err := s.respond(nil); err != nil {
		s.fail("", err)
	}
}

// Ends the items an answer was adding. Called with the session locked
func (a *rtAnswer) close(status string) {
	s := a.s
	it := a.item
	if it == nil {
		return
	}
	// A message cut short keeps the words that went out, and one of which nothing went out is no part of the conversation
	if it.text == "" {
		if at := slices.Index(s.items, it); at >= 0 {
			s.items = slices.Delete(s.items, at, at+1)
		}
		a.output = slices.DeleteFunc(a.output, func(o *rtItem) bool { return o == it })
		a.item = nil
		return
	}
	it.status = "completed"
	if status != "completed" {
		it.status = "incomplete"
	}
	ids := map[string]any{"response_id": a.id, "item_id": it.id, "output_index": 0, "content_index": 0}
	part := map[string]any{"type": "output_text", "text": it.text}
	if it.spoken {
		s.emit("response.output_audio_transcript.done", with(ids, "transcript", it.text))
		s.emit("response.output_audio.done", with(ids))
		part = map[string]any{"type": "output_audio", "transcript": it.text}
	} else {
		s.emit("response.output_text.done", with(ids, "text", it.text))
	}
	s.emit("response.content_part.done", with(ids, "part", part))
	s.emit("response.output_item.done", map[string]any{"response_id": a.id, "output_index": 0, "item": it.object(false)})
	s.emit("conversation.item.done", map[string]any{"previous_item_id": s.before(slices.Index(s.items, it)), "item": it.object(false)})
}

// A copy of an event's ids with more fields
func with(ids map[string]any, more ...any) map[string]any {
	out := make(map[string]any, len(ids)+len(more)/2)
	for k, v := range ids {
		out[k] = v
	}
	for i := 0; i+1 < len(more); i += 2 {
		out[more[i].(string)] = more[i+1]
	}
	return out
}

// The message an answer says, added to the conversation with its first words. Called with the session locked
func (a *rtAnswer) message() *rtItem {
	if a.item != nil {
		return a.item
	}
	s := a.s
	it := &rtItem{id: s.newID("item"), kind: "message", role: "assistant", status: "in_progress", spoken: a.speaks}
	a.item = it
	a.output = append([]*rtItem{it}, a.output...)
	at := s.place(it, a.order)
	s.emit("response.output_item.added", map[string]any{"response_id": a.id, "output_index": 0, "item": it.object(false)})
	s.emit("conversation.item.added", map[string]any{"previous_item_id": s.before(at), "item": it.object(false)})
	part := map[string]any{"type": "output_text", "text": ""}
	if a.speaks {
		part = map[string]any{"type": "output_audio", "transcript": ""}
	}
	s.emit("response.content_part.added", map[string]any{"response_id": a.id, "item_id": it.id, "output_index": 0, "content_index": 0, "part": part})
	return it
}

func (a *rtAnswer) make() error {
	s := a.s
	// What was said is written out before the model is asked, a turn in which nothing was said having left by then
	s.mu.Lock()
	var pending []chan struct{}
	for _, it := range s.items {
		if it.heard != nil {
			pending = append(pending, it.heard)
		}
	}
	s.mu.Unlock()
	for _, ch := range pending {
		select {
		case <-ch:
		case <-a.ctx.Done():
			return a.ctx.Err()
		}
	}
	s.mu.Lock()
	var voice *rtSpeaker
	if a.speaks {
		route, traits, failure := s.speakRoute()
		if failure != nil {
			s.mu.Unlock()
			return failure
		}
		voice = newRTSpeaker(a, route, traits)
	}
	body, err := a.request(s.hears())
	s.mu.Unlock()
	calls, err := a.ask(body, err, voice)
	if voice != nil {
		// Whatever the model wrote before it stopped is still said, and the speaker ends whichever way the asking went
		if serr := voice.finish(err == nil); err == nil {
			err = serr
		}
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.stopped != "" {
		return nil
	}
	for _, c := range calls {
		it := &rtItem{id: s.newID("item"), kind: "function_call", status: "completed", name: c.name, callID: firstOf(c.id, s.newID("call")), arguments: c.args.String()}
		a.output = append(a.output, it)
		at := s.place(it, a.order)
		index := len(a.output) - 1
		s.emit("response.output_item.added", map[string]any{"response_id": a.id, "output_index": index, "item": it.object(false)})
		s.emit("conversation.item.added", map[string]any{"previous_item_id": s.before(at), "item": it.object(false)})
		ids := map[string]any{"response_id": a.id, "item_id": it.id, "output_index": index, "call_id": it.callID}
		s.emit("response.function_call_arguments.delta", with(ids, "delta", it.arguments))
		s.emit("response.function_call_arguments.done", with(ids, "name", it.name, "arguments", it.arguments))
		s.emit("response.output_item.done", map[string]any{"response_id": a.id, "output_index": index, "item": it.object(false)})
		s.emit("conversation.item.done", map[string]any{"previous_item_id": s.before(at), "item": it.object(false)})
	}
	return nil
}

// Sends the chat request and reads its answer
func (a *rtAnswer) ask(body []byte, err error, voice *rtSpeaker) ([]*rtCall, error) {
	if err != nil {
		return nil, err
	}
	resp, err := a.s.leg(a.ctx, fmt.Sprintf("%d.think", a.turn), chat.OpenAIChat, "application/json", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, legFailure(resp)
	}
	return a.think(resp.Body, voice)
}

// Reads the model's answer as it streams: words to the speaker or to the client as text, and the functions it calls
func (a *rtAnswer) think(body io.Reader, voice *rtSpeaker) ([]*rtCall, error) {
	s := a.s
	var calls []*rtCall
	reader := bufio.NewReaderSize(body, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			data = bytes.TrimSpace(data)
			if string(data) == "[DONE]" {
				return calls, nil
			}
			var chunk struct {
				Choices []struct {
					Delta struct {
						Content   string `json:"content"`
						ToolCalls []struct {
							Index    int    `json:"index"`
							ID       string `json:"id"`
							Function struct {
								Name      string `json:"name"`
								Arguments string `json:"arguments"`
							} `json:"function"`
						} `json:"tool_calls"`
					} `json:"delta"`
				} `json:"choices"`
				Usage *struct {
					In     int `json:"prompt_tokens"`
					Out    int `json:"completion_tokens"`
					Total  int `json:"total_tokens"`
					Detail struct {
						Cached int `json:"cached_tokens"`
					} `json:"prompt_tokens_details"`
				} `json:"usage"`
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &chunk) == nil {
				if chunk.Error != nil {
					return calls, errors.New(chunk.Error.Message)
				}
				if u := chunk.Usage; u != nil {
					s.mu.Lock()
					a.usage = map[string]any{"total_tokens": u.Total, "input_tokens": u.In, "output_tokens": u.Out,
						"input_token_details":  map[string]any{"text_tokens": u.In, "audio_tokens": 0, "cached_tokens": u.Detail.Cached},
						"output_token_details": map[string]any{"text_tokens": u.Out, "audio_tokens": 0}}
					s.mu.Unlock()
				}
				for _, c := range chunk.Choices {
					for _, tc := range c.Delta.ToolCalls {
						for len(calls) <= tc.Index {
							calls = append(calls, &rtCall{})
						}
						call := calls[tc.Index]
						call.id, call.name = firstOf(call.id, tc.ID), call.name+tc.Function.Name
						call.args.WriteString(tc.Function.Arguments)
					}
					if c.Delta.Content == "" {
						continue
					}
					if voice != nil {
						voice.write(c.Delta.Content)
						continue
					}
					s.mu.Lock()
					if a.stopped == "" {
						it := a.message()
						it.text += c.Delta.Content
						s.emit("response.output_text.delta", map[string]any{"response_id": a.id, "item_id": it.id, "output_index": 0, "content_index": 0, "delta": c.Delta.Content})
					}
					s.mu.Unlock()
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return calls, nil
			}
			return calls, err
		}
	}
}

// Speaks an answer as it is written: cleans the words, cuts them into segments, has a few made ahead, and sends each
// to the client in order with the words it says
type rtSpeaker struct {
	a       *rtAnswer
	route   string
	traits  *runtimes.SpeechTraits
	cleaner speech.Cleaner
	split   *speech.Splitter
	// Segments in the order they will be said, each a place its audio arrives
	queue chan chan spoke
	ahead chan struct{}
	count int
	// Closed once the first segment went out. Every answer's first segment is made alone: a runtime that batches
	// finishes a batch together, and the first sentence would wait for the ones after it
	first chan struct{}
	// Closed once the segment last asked for has taken its place among those being made, nil before any was
	taken chan struct{}
	// When the audio sent so far will have played, were the client playing it as it came
	playing time.Time
	once    sync.Once
	done    chan error
}

type spoke struct {
	text    string
	samples []int16
	rate    int
	err     error
}

// The speaker of an answer. Called with the session locked
func newRTSpeaker(a *rtAnswer, route string, traits *runtimes.SpeechTraits) *rtSpeaker {
	width := segmentWidth
	if traits.MaxInput > 0 {
		width = min(width, traits.MaxInput)
	}
	v := &rtSpeaker{a: a, route: route, traits: traits, split: speech.NewSplitter(speech.SplitOptions{Max: width}), queue: make(chan chan spoke, 256), ahead: make(chan struct{}, speechAhead), first: make(chan struct{}), done: make(chan error, 1)}
	go v.say()
	return v
}

// More of the model's words
func (v *rtSpeaker) write(text string) {
	for _, seg := range v.split.Write(v.cleaner.Write(text)) {
		v.enqueue(seg)
	}
}

// The end of the model's words. said is false when the model broke off, after which nothing more is started
func (v *rtSpeaker) finish(said bool) error {
	if said {
		for _, seg := range append(v.split.Write(v.cleaner.Flush()), v.split.Flush()...) {
			v.enqueue(seg)
		}
	}
	close(v.queue)
	return <-v.done
}

func (v *rtSpeaker) enqueue(text string) {
	result := make(chan spoke, 1)
	select {
	case v.queue <- result:
	case <-v.a.ctx.Done():
		return
	}
	v.count++
	index := v.count
	before, taken := v.taken, make(chan struct{})
	v.taken = taken
	go func() {
		err := v.place(index == 1, before)
		close(taken)
		if err != nil {
			result <- spoke{err: err}
			return
		}
		samples, rate, err := v.synthesize(text, index)
		result <- spoke{text: text, samples: samples, rate: rate, err: err}
	}()
}

// Waits for a segment's place among those being made: once the first has been sent, and once the segment before it
// has taken its own. Places are taken in the order segments are said in, since one that took a place ahead of the
// segment before it would hold it until that one was sent, which with no place to be made in it never would be
func (v *rtSpeaker) place(first bool, before <-chan struct{}) error {
	ctx := v.a.ctx
	if !first {
		select {
		case <-v.first:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if before != nil {
		select {
		case <-before:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	select {
	case v.ahead <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// One segment's audio from the route that speaks
func (v *rtSpeaker) synthesize(text string, index int) ([]int16, int, error) {
	s := v.a.s
	s.mu.Lock()
	req := map[string]any{"model": v.route, "input": text, "response_format": formatPCM}
	// A session with no voice speaks in the one the gateway holds for its caller, as every request with none does
	if s.cfg.voice != "" {
		req["voice"] = s.cfg.voice
	}
	if s.cfg.speed != 1 && s.cfg.speed != 0 {
		req["speed"] = s.cfg.speed
	}
	s.mu.Unlock()
	body, err := json.Marshal(req)
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.leg(v.a.ctx, fmt.Sprintf("%d.speak.%d", v.a.turn, index), chat.OpenAISpeech, "application/json", body)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, legFailure(resp)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	rate, _ := strconv.Atoi(resp.Header.Get(headerSampleRate))
	if rate <= 0 {
		rate = defaultSpeechRate
	}
	return audio.Decode16(raw), rate, nil
}

// Sends segments to the client in order as their audio arrives
func (v *rtSpeaker) say() {
	a := v.a
	var failure error
	for result := range v.queue {
		if failure != nil {
			continue
		}
		var seg spoke
		select {
		case seg = <-result:
		case <-a.ctx.Done():
			seg.err = a.ctx.Err()
		}
		if seg.err != nil {
			failure = seg.err
			a.cancel()
			v.once.Do(func() { close(v.first) })
			continue
		}
		// Audio is made many times faster than it plays. It is sent only a little ahead of where the client's playing
		// of it has got to, so an answer talked over has cost a segment or two and not all of itself, and a client on
		// a slow link is never sent more than it can take
		if wait := time.Until(v.playing.Add(-realtimeLead)); !v.playing.IsZero() && wait > 0 {
			select {
			case <-time.After(wait):
			case <-a.ctx.Done():
				failure = a.ctx.Err()
				continue
			}
		}
		if now := time.Now(); v.playing.Before(now) {
			v.playing = now
		}
		v.playing = v.playing.Add(audio.Duration(len(seg.samples), seg.rate))
		v.send(seg)
		<-v.ahead
		v.once.Do(func() { close(v.first) })
	}
	v.done <- failure
}

// Writes one segment's words and audio to the client and notes them on the answer's message
func (v *rtSpeaker) send(seg spoke) {
	a, s := v.a, v.a.s
	s.mu.Lock()
	out := s.cfg.output
	s.mu.Unlock()
	samples := audio.Resample(audio.Clip{Rate: seg.rate, Samples: seg.samples}, out.rate()).Samples
	step := audio.SamplesIn(realtimeDelta, out.rate())
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.stopped != "" || a.ctx.Err() != nil {
		return
	}
	it := a.message()
	ids := map[string]any{"response_id": a.id, "item_id": it.id, "output_index": 0, "content_index": 0}
	words := seg.text
	if it.text != "" {
		words = " " + words
	}
	it.text += words
	s.emit("response.output_audio_transcript.delta", with(ids, "delta", words))
	for at := 0; at < len(samples); at += step {
		s.emit("response.output_audio.delta", with(ids, "delta", base64.StdEncoding.EncodeToString(out.encode(samples[at:min(at+step, len(samples))]))))
	}
	it.said = append(it.said, rtSaid{text: seg.text, samples: len(samples)})
	s.said += audio.Duration(len(samples), out.rate())
	s.spoke = true
}

// After an answer, waits out its audio and the quiet the session allows, then answers again if nobody spoke: the
// nudge a client asks for with an idle timeout. Called with the session locked
func (s *rtSession) awaitSpeech(a *rtAnswer) {
	turns := s.cfg.turns
	if turns == nil || turns.IdleTimeoutMs == nil || !turns.CreateResponse {
		return
	}
	playing := time.Duration(0)
	if a.item != nil {
		for _, seg := range a.item.said {
			playing += audio.Duration(seg.samples, s.cfg.output.rate())
		}
	}
	turn := s.turns
	at := s.origin + int64(len(s.buffer))
	time.AfterFunc(playing+time.Duration(*turns.IdleTimeoutMs)*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() != nil || s.turns != turn || s.speaking || s.answer != nil {
			return
		}
		rate := int64(s.cfg.input.rate())
		s.emit("input_audio_buffer.timeout_triggered", map[string]any{"audio_start_ms": at * 1000 / rate, "audio_end_ms": (s.origin + int64(len(s.buffer))) * 1000 / rate, "item_id": s.newID("item")})
		if err := s.respond(nil); err != nil {
			s.fail("", err)
		}
	})
}
