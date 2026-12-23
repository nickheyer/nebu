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
	"math"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/requestcontrol"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// Transcription. A route with a transcription endpoint is sent the request as it came. An audio chat model has none,
// so the gateway decodes the recording, cuts it at pauses, asks the model to transcribe each window in a chat, and
// joins the answers. A request naming no model goes to the default route, and a format the route's server does not
// answer is made here from one it does.

const (
	// The sample rate audio chat models take.
	hearRate = 16000
	// The longest window sent to an audio chat model.
	hearWindow = 30 * time.Second
	// The longest window when the answer carries segment times.
	hearTimedWindow = 10 * time.Second
	// A window quieter than this is skipped: a model handed silence writes words anyway.
	hearFloor = -50.0
	// The share of a window's end searched for a pause to cut at.
	hearSearch = 0.4
	// Output tokens allowed for one window.
	hearMaxTokens = 1024
)

const (
	transcriptJSON    = "json"
	transcriptText    = "text"
	transcriptVerbose = "verbose_json"
	transcriptSRT     = "srt"
	transcriptVTT     = "vtt"
)

// Decodes recordings that are not WAV, nil when the host has no ffmpeg.
var hearDecoder = sync.OnceValue(audio.FFmpeg)

// Whether the route's server has a transcription endpoint.
func (g *Gateway) transcribes(rt *v1.Route) bool {
	audio, _ := g.ownAudio(rt)
	return slices.Contains(audio, runtimes.CapabilityTranscription)
}

// Whether the route is an audio chat model, which can transcribe through a chat.
func (g *Gateway) hears(rt *v1.Route) bool {
	_, chats := g.ownAudio(rt)
	return chats && slices.Contains(rt.GetStatus().GetInventory().GetModalities(), "audio")
}

// Picks the route that transcribes, and transcribes here when it is an audio chat model. Reports whether the
// request was answered.
func (x *exchange) listen(ctx context.Context) bool {
	g := x.g
	// A forwarded request was settled where it entered
	if x.who.peer || x.form == nil {
		return false
	}
	if x.model == "" {
		if x.model = g.DefaultTranscriptionRoute(); x.model == "" {
			x.refuse(chat.Failure{Status: http.StatusNotFound, Code: chat.CodeModelNotFound, Message: "no ready route transcribes: launch a transcription model or a chat model that takes audio"})
			return true
		}
	}
	rt, ok := g.pools.Route(x.model)
	switch {
	case !ok:
		return false
	case g.transcribes(rt):
		return x.reformat(ctx, rt)
	case !g.hears(rt):
		return false
	}
	x.t.Route = x.model
	x.writeOut(ctx)
	return true
}

// Instances that transcribe, which a reader may leave out.
type transcriptionInstances interface {
	// Nil for an instance this node does not run or one with no transcription endpoint.
	Transcription(instanceID string) *runtimes.TranscriptionTraits
}

// A runtime's transcription where no instance here speaks for an endpoint.
type transcriptionRuntimes interface {
	Transcription(runtimeID, model string) *runtimes.TranscriptionTraits
}

// What a route's transcription endpoint does, nil when nothing says, which is taken as OpenAI's.
func (g *Gateway) routeTranscription(rt *v1.Route) *runtimes.TranscriptionTraits {
	pool, ok := g.routePool(rt)
	if ok {
		if s, ok := g.instances.(transcriptionInstances); ok {
			for _, ep := range g.store.Endpoints(pool.ID, nil) {
				if t := s.Transcription(ep.Labels()[datalayer.LabelInstance]); t != nil {
					return t
				}
			}
		}
	}
	if tc := rt.GetStatus().GetInventory().GetAudio().GetTranscription(); tc != nil {
		return runtimes.TranscriptionTraitsFromProto(tc)
	}
	if ok && pool.Runtime != "" {
		if r, ok := g.runtimes.(transcriptionRuntimes); ok {
			return r.Transcription(pool.Runtime, pool.Model)
		}
	}
	return nil
}

// Answers a format the route's server does not, from one it does: text from JSON, subtitles from timed segments.
// Reports whether the request was answered here.
func (x *exchange) reformat(ctx context.Context, rt *v1.Route) bool {
	traits := x.g.routeTranscription(rt)
	if traits == nil {
		return false
	}
	if traits.WAV {
		x.asWAV(ctx)
	}
	answers := func(format string) bool { return len(traits.Formats) == 0 || slices.Contains(traits.Formats, format) }
	asked := strings.ToLower(strings.TrimSpace(x.form.value("response_format")))
	if asked == "" {
		asked = transcriptJSON
	}
	stream, _ := strconv.ParseBool(strings.TrimSpace(x.form.value("stream")))
	if answers(asked) && (!stream || traits.Streams) {
		return false
	}
	// A request the gateway cannot answer from another of the server's formats goes to the server as it was asked
	h, err := x.hearing(true)
	if err != nil {
		return false
	}
	as := h.format
	switch {
	case answers(h.format):
	case h.format == transcriptText && answers(transcriptJSON):
		as = transcriptJSON
	case (h.format == transcriptSRT || h.format == transcriptVTT) && answers(transcriptVerbose) && traits.Timestamps:
		as = transcriptVerbose
	default:
		return false
	}
	x.t.Route = x.model
	body, contentType := x.form.with("model", x.model)
	for name, value := range map[string]string{"response_format": as, "stream": "false"} {
		f, err := parseForm(contentType, body)
		if err != nil {
			x.fail(err)
			return true
		}
		body, contentType = f.with(name, value)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, x.g.LocalBase()+x.r.URL.Path, bytes.NewReader(body))
	if err != nil {
		x.fail(err)
		return true
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(requestcontrol.HeaderRequestID, x.id+".hear.1")
	if x.modes.ghost {
		req.Header.Set(GhostHeader, "1")
	}
	resp, err := x.g.ClientAs("transcribe:"+x.id, x.who).Do(req)
	if err != nil {
		x.hearFailed(nil, err, 0, 1)
		return true
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		x.hearFailed(nil, &hearRefusal{status: resp.StatusCode, err: legFailure(resp)}, 0, 1)
		return true
	}
	var answer struct {
		Text     string  `json:"text"`
		Duration float64 `json:"duration"`
		Segments []struct {
			Start float64 `json:"start"`
			End   float64 `json:"end"`
			Text  string  `json:"text"`
		} `json:"segments"`
	}
	raw, err := io.ReadAll(resp.Body)
	if err == nil && as == transcriptText {
		answer.Text = string(raw)
	} else if err == nil {
		err = json.Unmarshal(raw, &answer)
	}
	if err != nil {
		x.hearFailed(nil, fmt.Errorf("%s: unreadable answer: %w", x.model, err), 0, 1)
		return true
	}
	text := strings.TrimSpace(answer.Text)
	length := time.Duration(answer.Duration * float64(time.Second))
	var spans []heardSpan
	for _, s := range answer.Segments {
		spans = append(spans, heardSpan{start: time.Duration(s.Start * float64(time.Second)), end: time.Duration(s.End * float64(time.Second)), text: strings.TrimSpace(s.Text)})
	}
	x.t.Stream, x.t.Stop = h.stream, "stop"
	summary, _ := json.Marshal(map[string]any{"seconds": length.Seconds(), "segments": len(spans), "characters": len(text), "asked_as": as})
	x.t.Response = string(summary)
	if h.stream {
		out := &hearWriter{x: x}
		if text != "" {
			out.delta(text)
		}
		out.done(text, length)
		return true
	}
	x.hearAnswer(h, spans, text, length)
	return true
}

// Converts a request's recording to WAV for a server that reads no other format. One the host cannot decode goes
// as it came.
func (x *exchange) asWAV(ctx context.Context) {
	decode := hearDecoder()
	for i := range x.form.parts {
		p := &x.form.parts[i]
		if !p.file || p.name != "file" || audio.IsWAV(p.data) || decode == nil {
			continue
		}
		clip, err := decode(ctx, p.data)
		if err != nil {
			continue
		}
		p.data = audio.WriteWAV(clip)
		p.header = textproto.MIMEHeader{"Content-Disposition": {`form-data; name="file"; filename="recording.wav"`}, "Content-Type": {"audio/wav"}}
		x.form.files[p.name] = [][]byte{p.data}
		x.arrived = x.body
		x.body, _ = x.form.with("model", x.model)
	}
}

type hearing struct {
	file      []byte
	language  string
	prompt    string
	format    string
	stream    bool
	translate bool
	// As the request wrote it.
	temperature string
}

// Reads a transcription request's form.
func (x *exchange) hearing(native bool) (*hearing, error) {
	f := x.form
	h := &hearing{language: strings.TrimSpace(f.value("language")), prompt: strings.TrimSpace(f.value("prompt")), format: strings.ToLower(strings.TrimSpace(f.value("response_format"))),
		temperature: strings.TrimSpace(f.value("temperature")), translate: x.r.URL.Path == chat.OpenAITranslations}
	if files := f.files["file"]; len(files) > 0 {
		h.file = files[0]
	}
	switch {
	case len(h.file) == 0:
		return nil, bad("file is required")
	case h.format == "":
		h.format = transcriptJSON
	case !slices.Contains([]string{transcriptJSON, transcriptText, transcriptVerbose, transcriptSRT, transcriptVTT}, h.format):
		return nil, bad("response_format %q is not one of json, text, verbose_json, srt, vtt", h.format)
	}
	if v := strings.TrimSpace(f.value("stream")); v != "" {
		on, err := strconv.ParseBool(v)
		if err != nil {
			return nil, bad("stream is true or false, not %q", v)
		}
		h.stream = on
	}
	if h.temperature != "" {
		if _, err := strconv.ParseFloat(h.temperature, 64); err != nil {
			return nil, bad("temperature is a number, not %q", h.temperature)
		}
	}
	if h.stream && h.format != transcriptJSON && h.format != transcriptText {
		return nil, bad("a stream carries json or text, not %s", h.format)
	}
	// An audio chat model times windows, not words
	for _, name := range []string{"timestamp_granularities[]", "timestamp_granularities"} {
		if !native && slices.Contains(f.fields[name], "word") {
			return nil, bad("model %s is a chat model transcribing through the gateway, which times segments, not words", x.model)
		}
	}
	return h, nil
}

// Whether the answer carries segment times.
func (h *hearing) timed() bool {
	return h.format == transcriptVerbose || h.format == transcriptSRT || h.format == transcriptVTT
}

// One window of a recording and its transcript.
type heardSpan struct {
	start, end time.Duration
	clip       audio.Clip
	text       string
}

// Transcribes a recording through an audio chat model.
func (x *exchange) writeOut(ctx context.Context) {
	h, err := x.hearing(false)
	if err != nil {
		x.fail(err)
		return
	}
	spans, length, err := x.hearSpans(ctx, h)
	if err != nil {
		x.fail(err)
		return
	}
	x.t.Stream = h.stream
	client := x.g.ClientAs("transcribe:"+x.id, x.who)
	var out *hearWriter
	if h.stream {
		out = &hearWriter{x: x}
	}
	var said []string
	for i := range spans {
		span := &spans[i]
		text, err := x.hearSpan(ctx, client, h, span, i, out)
		if err != nil {
			x.hearFailed(out, err, i, len(spans))
			return
		}
		if span.text = text; text != "" {
			said = append(said, text)
		}
	}
	text := strings.Join(said, " ")
	x.t.Stop = "stop"
	summary, _ := json.Marshal(map[string]any{"seconds": length.Seconds(), "segments": len(spans), "characters": len(text), "by": "an audio chat model"})
	x.t.Response = string(summary)
	if out != nil {
		out.done(text, length)
		return
	}
	x.hearAnswer(h, spans, text, length)
}

// The windows of a recording to transcribe and the recording's length. A recording the host cannot decode is one
// window as it came.
func (x *exchange) hearSpans(ctx context.Context, h *hearing) ([]heardSpan, time.Duration, error) {
	var clip audio.Clip
	var err error
	switch decode := hearDecoder(); {
	case audio.IsWAV(h.file):
		if clip, err = audio.ReadWAV(h.file); err != nil {
			return nil, 0, bad("the recording could not be read: %v", err)
		}
	case decode != nil:
		if clip, err = decode(ctx, h.file); err != nil {
			return nil, 0, bad("the recording could not be decoded: %v", err)
		}
	default:
		return nil, 0, bad("the recording is not WAV and this host has no ffmpeg to decode it")
	}
	clip = audio.Resample(clip, hearRate)
	length := clip.Duration()
	if len(clip.Samples) == 0 {
		return nil, 0, bad("the recording is empty")
	}
	window := hearWindow
	if h.timed() {
		window = hearTimedWindow
	}
	var spans []heardSpan
	for _, cut := range audio.CutAtPauses(clip, window, hearSearch) {
		part := audio.Clip{Rate: clip.Rate, Samples: clip.Samples[cut[0]:cut[1]]}
		// Silence is skipped
		if audio.Level(part.Samples) < hearFloor {
			continue
		}
		spans = append(spans, heardSpan{start: audio.Duration(cut[0], clip.Rate), end: audio.Duration(cut[1], clip.Rate), clip: part})
	}
	return spans, length, nil
}

// The instruction an audio chat model is given with a recording.
func hearInstruction(h *hearing) string {
	var b strings.Builder
	if h.translate {
		b.WriteString("Translate what is said in the recording into English. Answer with the translation alone: no quotation marks, no notes, no description of sounds.")
	} else {
		b.WriteString("Write out exactly what is said in the recording, word for word, in the language it is spoken in. Answer with the words alone: no quotation marks, no notes, no description of sounds.")
	}
	b.WriteString(" If nothing is said, answer with nothing at all.")
	if h.language != "" {
		fmt.Fprintf(&b, " The recording is spoken in %s.", h.language)
	}
	if h.prompt != "" {
		fmt.Fprintf(&b, " For spellings and names, this is what came before or what may be said: %s", h.prompt)
	}
	return b.String()
}

// Asks the model to transcribe one window, streaming its words when the client reads a stream.
func (x *exchange) hearSpan(ctx context.Context, client *http.Client, h *hearing, span *heardSpan, index int, out *hearWriter) (string, error) {
	wav := audio.WriteWAV(span.clip)
	req := map[string]any{
		"model": x.model,
		"messages": []any{
			map[string]any{"role": "system", "content": hearInstruction(h)},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_audio", "input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(wav), "format": "wav"}}}},
		},
		"temperature": 0,
		"max_tokens":  hearMaxTokens,
		"stream":      out != nil,
	}
	if h.temperature != "" {
		req["temperature"] = json.RawMessage(h.temperature)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, x.g.LocalBase()+chat.OpenAIChat, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set(requestcontrol.HeaderRequestID, fmt.Sprintf("%s.hear.%d", x.id, index+1))
	if x.modes.ghost {
		hreq.Header.Set(GhostHeader, "1")
	}
	resp, err := client.Do(hreq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", &hearRefusal{status: resp.StatusCode, err: legFailure(resp)}
	}
	if out == nil {
		var answer struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
			return "", fmt.Errorf("%s: unreadable answer: %w", x.model, err)
		}
		if len(answer.Choices) == 0 {
			return "", nil
		}
		return hearWords(answer.Choices[0].Message.Content), nil
	}
	var whole strings.Builder
	sep := ""
	if out.wrote {
		sep = " "
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 64<<10), 4<<20)
	for lines.Scan() {
		data, ok := strings.CutPrefix(lines.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if chunk.Error != nil {
			return "", errors.New(chunk.Error.Message)
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content == "" {
				continue
			}
			// A window's first words follow the last window's after a space
			piece := c.Delta.Content
			if whole.Len() == 0 {
				piece = strings.TrimLeft(piece, " \n")
				if piece == "" {
					continue
				}
				piece = sep + piece
			}
			whole.WriteString(c.Delta.Content)
			out.delta(piece)
		}
	}
	if err := lines.Err(); err != nil {
		return "", err
	}
	return hearWords(whole.String()), nil
}

// A window the model refused, with the status it answered.
type hearRefusal struct {
	status int
	err    error
}

func (e *hearRefusal) Error() string { return e.err.Error() }

// The transcript in a model's answer, without reasoning or surrounding quotation marks.
func hearWords(answer string) string {
	if at := strings.LastIndex(answer, "</think>"); at >= 0 {
		answer = answer[at+len("</think>"):]
	}
	answer = strings.TrimSpace(answer)
	// One pair of quotation marks around everything is the model's, more than one is what was said
	for _, pair := range [][2]string{{`"`, `"`}, {"“", "”"}} {
		marks := strings.Count(answer, pair[0])
		if pair[0] != pair[1] {
			marks += strings.Count(answer, pair[1])
		}
		if marks == 2 && strings.HasPrefix(answer, pair[0]) && strings.HasSuffix(answer, pair[1]) {
			answer = strings.TrimSpace(answer[len(pair[0]) : len(answer)-len(pair[1])])
		}
	}
	return strings.Join(strings.Fields(answer), " ")
}

// Ends a transcription whose window failed: as a refusal when nothing was written yet, else as the stream's last event.
func (x *exchange) hearFailed(out *hearWriter, err error, index, total int) {
	gone := x.r.Context().Err() != nil
	message := fmt.Sprintf("window %d of %d failed: %v", index+1, total, err)
	switch {
	case gone:
		x.t.Stop, x.t.Error = "cancelled", "client disconnected"
	case out != nil && out.wrote:
		x.t.Stop, x.t.Error = "failed", message
		out.failed(message)
	default:
		status := http.StatusBadGateway
		var refused *hearRefusal
		if errors.As(err, &refused) && refused.status >= http.StatusBadRequest && refused.status < http.StatusInternalServerError {
			status = refused.status
		}
		x.t.Stop = "failed"
		x.refuse(chat.Failure{Status: status, Code: chat.CodeServer, Message: fmt.Sprintf("model %s, transcribing: %s", x.model, message)})
	}
}

// Answers a transcription whole.
func (x *exchange) hearAnswer(h *hearing, spans []heardSpan, text string, length time.Duration) {
	head := x.w.Header()
	head.Set(requestcontrol.HeaderRequestID, x.requestID())
	if x.traced {
		head.Set(TraceHeader, x.t.GetId())
	}
	switch h.format {
	case transcriptText:
		head.Set("Content-Type", "text/plain; charset=utf-8")
		x.w.WriteHeader(http.StatusOK)
		io.WriteString(x.w, text+"\n")
	case transcriptSRT, transcriptVTT:
		head.Set("Content-Type", map[string]string{transcriptSRT: "application/x-subrip; charset=utf-8", transcriptVTT: "text/vtt; charset=utf-8"}[h.format])
		x.w.WriteHeader(http.StatusOK)
		io.WriteString(x.w, subtitles(spans, h.format == transcriptVTT))
	case transcriptVerbose:
		segments := []map[string]any{}
		for _, s := range spans {
			if s.text == "" {
				continue
			}
			segments = append(segments, map[string]any{"id": len(segments), "seek": 0, "start": s.start.Seconds(), "end": s.end.Seconds(), "text": s.text, "tokens": []int{}, "temperature": 0, "avg_logprob": 0, "compression_ratio": 0, "no_speech_prob": 0})
		}
		task := "transcribe"
		if h.translate {
			task = "translate"
		}
		chat.WriteJSON(x.w, http.StatusOK, map[string]any{"task": task, "language": h.language, "duration": length.Seconds(), "text": text, "segments": segments, "usage": hearUsage(length)})
	default:
		chat.WriteJSON(x.w, http.StatusOK, map[string]any{"text": text, "usage": hearUsage(length)})
	}
}

// Usage in seconds heard, as OpenAI counts it.
func hearUsage(length time.Duration) map[string]any {
	return map[string]any{"type": "duration", "seconds": int(math.Ceil(length.Seconds()))}
}

// The windows as subtitles, one cue for each with a transcript.
func subtitles(spans []heardSpan, vtt bool) string {
	var b strings.Builder
	if vtt {
		b.WriteString("WEBVTT\n\n")
	}
	stamp := func(d time.Duration) string {
		ms := d.Milliseconds()
		mark := ","
		if vtt {
			mark = "."
		}
		return fmt.Sprintf("%02d:%02d:%02d%s%03d", ms/3600000, ms/60000%60, ms/1000%60, mark, ms%1000)
	}
	n := 0
	for _, s := range spans {
		if s.text == "" {
			continue
		}
		n++
		if !vtt {
			fmt.Fprintf(&b, "%d\n", n)
		}
		fmt.Fprintf(&b, "%s --> %s\n%s\n\n", stamp(s.start), stamp(s.end), s.text)
	}
	return b.String()
}

// Streams a transcription in OpenAI's events.
type hearWriter struct {
	x     *exchange
	wrote bool
}

func (w *hearWriter) event(body map[string]any) {
	x := w.x
	if !w.wrote {
		head := x.w.Header()
		head.Set("Content-Type", "text/event-stream")
		head.Set("Cache-Control", "no-cache")
		head.Set(requestcontrol.HeaderRequestID, x.requestID())
		if x.traced {
			head.Set(TraceHeader, x.t.GetId())
		}
		x.w.WriteHeader(http.StatusOK)
		w.wrote = true
	}
	raw, _ := json.Marshal(body)
	x.w.Write([]byte("data: " + string(raw) + "\n\n"))
	x.w.Flush()
}

func (w *hearWriter) delta(text string) {
	w.event(map[string]any{"type": "transcript.text.delta", "delta": text})
}

func (w *hearWriter) done(text string, length time.Duration) {
	w.event(map[string]any{"type": "transcript.text.done", "text": text, "usage": hearUsage(length)})
	w.x.w.Write([]byte("data: [DONE]\n\n"))
	w.x.w.Flush()
}

func (w *hearWriter) failed(message string) {
	w.event(map[string]any{"type": "error", "error": map[string]any{"message": message, "type": "server_error"}})
}
