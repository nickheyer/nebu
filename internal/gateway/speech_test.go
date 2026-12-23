package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/speech"
)

// A speech runtime that answers whole clips: for each request a clip whose samples all hold the request's number, ten
// milliseconds of them for every character of its text
type speaker struct {
	mu    sync.Mutex
	asked []map[string]any
	// Each request as it was written
	bodies  []string
	running int
	most    int
	rate    int
	// Holds the first request back this long, so later segments finish before it
	slowFirst time.Duration
	// How many times longer than usual its clips are, once when unset
	stretch int
	// What it answers when asked for its voices, by the path asked at, a path absent here answering 404
	voices map[string]string
	// How long it takes to list its voices, and how many times it was asked to
	slowList time.Duration
	listed   int
	// The headers the last asking for its voices carried
	listedWith http.Header
}

func (s *speaker) requests() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asked)
}

func clipFor(index int, text string, rate int) []int16 {
	out := make([]int16, rate/100*len(text))
	for i := range out {
		out[i] = int16(index + 1)
	}
	return out
}

// One layer III frame of 24 kHz mono at 64 kbps, 192 bytes holding 24 ms, filled with one byte
func mp3Frame(fill byte) []byte {
	frame := bytes.Repeat([]byte{fill}, 192)
	copy(frame, []byte{0xFF, 0xF3, 0x84, 0xC0})
	return frame
}

// An MP3 file as an encoder writes one: a tag, a frame holding the file's length in place of sound, then a frame
// holding the request's number for every two characters of its text
func mp3For(index int, text string) []byte {
	info := mp3Frame(0)
	copy(info[13:], "Info")
	out := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 0}, info...)
	for range len(text) / 2 {
		out = append(out, mp3Frame(byte(index+1))...)
	}
	return out
}

func (s *speaker) server(t *testing.T) *httptest.Server {
	if s.rate == 0 {
		s.rate = 24000
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			s.mu.Lock()
			s.listed++
			s.listedWith = r.Header.Clone()
			body, ok := s.voices[r.URL.Path]
			wait := s.slowList
			s.mu.Unlock()
			time.Sleep(wait)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, body)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		json.Unmarshal(raw, &req)
		s.mu.Lock()
		index := len(s.asked)
		s.asked = append(s.asked, req)
		s.bodies = append(s.bodies, string(raw))
		s.running++
		s.most = max(s.most, s.running)
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.running--
			s.mu.Unlock()
		}()
		text, _ := req["input"].(string)
		if index == 0 && s.slowFirst > 0 {
			time.Sleep(s.slowFirst)
		}
		switch {
		case strings.Contains(text, "REFUSED"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":{"message":"unknown voice attribute","type":"invalid_request_error"}}`))
			return
		case strings.Contains(text, "BROKEN"):
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte(`{"error":{"message":"the model fell over"}}`))
			return
		}
		clip := clipFor(index, text, s.rate)
		for range s.stretch - 1 {
			clip = append(clip, clipFor(index, text, s.rate)...)
		}
		switch req["response_format"] {
		case "pcm":
			w.Header().Set("Content-Type", "audio/pcm")
			w.Header().Set(headerSampleRate, strconv.Itoa(s.rate))
			w.Header().Set(headerChannels, "1")
			w.Write(audio.Encode16(clip))
		case "wav":
			w.Header().Set("Content-Type", "audio/wav")
			w.Write(audio.WriteWAV(audio.Clip{Rate: s.rate, Samples: clip}))
		case "mp3", nil:
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Header().Set(headerDuration, "1.5")
			w.Write(mp3For(index, text))
		default:
			w.Header().Set("Content-Type", "audio/ogg")
			w.Write([]byte("opus of " + text))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The traits of a runtime that takes a clip with each request and speaks a text as one clip.
func wholeClips() *runtimes.SpeechTraits {
	return &runtimes.SpeechTraits{Reference: true, Transcript: true, Instructions: true, Language: true, Seeds: true, Extras: true, Voices: []*v1.ModelVoice{{Name: "Vivian", Label: "Vivian"}}, Formats: []string{"wav", "pcm", "flac", "mp3", "opus"}, Rate: 24000}
}

// Publishes a speech route over a speaker, its instance saying what it takes
func (h *harness) speaks(route string, s *speaker, traits *runtimes.SpeechTraits) {
	h.t.Helper()
	srv := s.server(h.t)
	h.publish(route, route+"-model", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: route + "-served"}, srv.URL)
	if traits != nil {
		h.inst.mu.Lock()
		if h.inst.speech == nil {
			h.inst.speech = map[string]*runtimes.SpeechTraits{}
		}
		h.inst.speech[route+"-"+hostOf(srv)] = traits
		h.inst.mu.Unlock()
	}
}

// More than a runtime of wholeClips takes at once, and several segments' worth. Its first sentence is long enough to be
// the voice a caller with none is held to, so the segments are the ones the text is cut into
const spoken = "Hello there, friend, and welcome back to the show. This is the second sentence of the text, and it runs on for a good while before it stops. " +
	"And here is a third one to say, which is also rather long so that the segments fill up! Is there a fourth sentence in this text? " +
	"Yes, and this fifth sentence goes on a little further still, until at last it ends the text."

// The data of each event of a stream, however long its line
func speechEvents(body []byte) []string {
	var out []string
	for _, event := range strings.Split(string(body), "\n\n") {
		for _, line := range strings.Split(event, "\n") {
			if d, ok := strings.CutPrefix(line, "data: "); ok {
				out = append(out, d)
			}
		}
	}
	return out
}

func speechBody(fields map[string]any) string {
	raw, _ := json.Marshal(fields)
	return string(raw)
}

func TestSpeechIsCutIntoSegmentsForARuntimeThatAnswersWholeClips(t *testing.T) {
	h := newHarness(t)
	s := &speaker{slowFirst: 150 * time.Millisecond}
	h.speaks("voice", s, wholeClips())
	parts := speech.Split(spoken, speech.SplitOptions{Max: segmentWidth})
	if len(parts) < 3 {
		t.Fatalf("the text splits into %d segments, the test needs several", len(parts))
	}
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "response_format": "pcm", "instructions": "female, low pitch", "language": "en", "speed": 1.1, "stream": true}))
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "audio/pcm" || r.header.Get(headerSampleRate) != "24000" || r.header.Get(headerChannels) != "1" {
		t.Fatalf("answered %d %v: %s", r.status, r.header, r.body)
	}
	// The segments come back in the order of the text, whichever finished first
	asked := s.requests()
	if len(asked) != len(parts) {
		t.Fatalf("%d upstream requests for %d segments", len(asked), len(parts))
	}
	var want []int16
	for i, part := range parts {
		at := slices.IndexFunc(asked, func(req map[string]any) bool { return req["input"] == part })
		if at < 0 {
			t.Fatalf("segment %d %q never asked for, upstream saw %v", i, part, asked)
		}
		want = append(want, clipFor(at, part, 24000)...)
	}
	if got := audio.Decode16(r.body); !slices.Equal(got, want) {
		t.Fatalf("%d samples answered, want %d in the text's order", len(got), len(want))
	}
	if s.most > speechAhead {
		t.Fatalf("%d segments were being made at once, more than %d", s.most, speechAhead)
	}
	// Every segment asks for samples under the served name, with what the client set and nothing about streaming
	for i, req := range asked {
		if req["model"] != "voice-served" || req["response_format"] != "pcm" || req["instructions"] != "female, low pitch" || req["language"] != "en" || req["speed"] != 1.1 {
			t.Fatalf("request %d went as %v", i, req)
		}
		if _, has := req["stream"]; has {
			t.Fatalf("request %d kept the client's stream switch: %v", i, req)
		}
	}
	// A request that brought no voice has the first segment's audio and words as the clip of the rest
	if _, has := asked[0]["ref_audio"]; has {
		t.Fatal("the first segment spoke from a clip nobody gave")
	}
	first := clipFor(0, parts[0], 24000)
	for _, req := range asked[1:] {
		wav, _, ok := audio.ParseDataURL(req["ref_audio"].(string))
		clip, err := audio.ReadWAV(wav)
		if !ok || err != nil || clip.Rate != 24000 || !slices.Equal(clip.Samples, first) || req["ref_text"] != parts[0] {
			t.Fatalf("a later segment spoke from %v with the words %v", err, req["ref_text"])
		}
	}
	tr := finishedTrace(t, h, r.header.Get(TraceHeader))
	var summary map[string]any
	json.Unmarshal([]byte(tr.GetResponse()), &summary)
	if tr.GetKind() != v1.TraceKind_TRACE_KIND_SPEECH || !tr.GetStream() || tr.GetStop() != "stop" || tr.GetFirstTokenAt() == nil || summary["segments"] != float64(len(parts)) || summary["format"] != "pcm" || summary["seconds"].(float64) < 1 {
		t.Fatalf("trace %v", tr)
	}
	if strings.Contains(tr.GetUpstreamRequest(), "base64") || !strings.Contains(tr.GetRequest(), spoken) {
		t.Fatalf("trace bodies: asked %q, sent %q", tr.GetRequest(), tr.GetUpstreamRequest())
	}
}

func TestSpeechAsWAVAndAsEvents(t *testing.T) {
	h := newHarness(t)
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	parts := speech.Split(spoken, speech.SplitOptions{Max: segmentWidth})

	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "response_format": "wav"}))
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("wav answered %d %s", r.status, r.header.Get("Content-Type"))
	}
	clip, err := audio.ReadWAV(r.body)
	total := 0
	for _, p := range parts {
		total += 240 * len(p)
	}
	if err != nil || clip.Rate != 24000 || len(clip.Samples) != total {
		t.Fatalf("one wav of %d samples at %d Hz, want %d: %v", len(clip.Samples), clip.Rate, total, err)
	}
	if !bytes.Equal(r.body[:44], audio.WAVHeader(24000, 2*total)) {
		t.Fatal("the wav does not open with a header saying how long it is")
	}

	// A runtime that encodes no pcm is asked for wav, which is read into samples the same way
	wavOnly := wholeClips()
	wavOnly.Formats = []string{"wav", "mp3"}
	s2 := &speaker{rate: 16000}
	h.speaks("wavonly", s2, wavOnly)
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "wavonly", "input": "One sentence only.", "response_format": "pcm"}))
	if r.status != http.StatusOK || r.header.Get(headerSampleRate) != "16000" || len(r.body) != 2*160*len("One sentence only.") || s2.requests()[0]["response_format"] != "wav" {
		t.Fatalf("pcm from a wav runtime: %d, %d bytes at %s Hz, asked %v", r.status, len(r.body), r.header.Get(headerSampleRate), s2.requests())
	}

	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "response_format": "pcm", "stream_format": "sse"}))
	if r.status != http.StatusOK || !strings.HasPrefix(r.header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("events answered %d %s: %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	events := speechEvents(r.body)
	if len(events) != len(parts)+1 {
		t.Fatalf("%d events for %d segments: %s", len(events), len(parts), r.body)
	}
	for i, part := range parts {
		var e struct {
			Type    string `json:"type"`
			Audio   string `json:"audio"`
			Rate    int    `json:"sample_rate"`
			Segment int    `json:"segment"`
			Text    string `json:"text"`
		}
		json.Unmarshal([]byte(events[i]), &e)
		raw, err := base64.StdEncoding.DecodeString(e.Audio)
		if e.Type != "speech.audio.delta" || e.Rate != 24000 || e.Segment != i || e.Text != part || err != nil || len(raw) != 2*240*len(part) {
			t.Fatalf("event %d: %s", i, events[i])
		}
	}
	var done struct {
		Type     string  `json:"type"`
		Duration float64 `json:"duration"`
		Segments int     `json:"segments"`
	}
	json.Unmarshal([]byte(events[len(parts)]), &done)
	if done.Type != "speech.audio.done" || done.Segments != len(parts) || done.Duration < 1 {
		t.Fatalf("last event %s", events[len(parts)])
	}
	if !strings.Contains(string(r.body), "event: speech.audio.delta\n") || !strings.Contains(string(r.body), "event: speech.audio.done\n") {
		t.Fatal("the events are not named")
	}
}

// The gateway refuses no speech request for what a runtime might make of it: each goes to the runtime as it was
// asked, and the answer is the runtime's
func TestSpeechIsTheRuntimesToRefuse(t *testing.T) {
	h := newHarness(t)
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	// A format the runtime does not encode is made by the host's ffmpeg where it has one, so the host is taken to
	// have none
	had := speechEncoder
	speechEncoder = func() string { return "" }
	defer func() { speechEncoder = had }()
	clip := audio.DataURL(audio.WriteWAV(audio.Clip{Rate: 24000, Samples: make([]int16, 100)}))
	for i, body := range []map[string]any{
		{"model": "voice", "input": "  "},
		{"model": "voice", "input": "Hi.", "response_format": "opus", "stream_format": "sse"},
		{"model": "voice", "input": "Hi.", "ref_audio": clip},
		{"model": "voice", "input": "Hi.", "response_format": "aac"},
		{"model": "voice", "input": "...", "response_format": "pcm"},
	} {
		r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(body))
		asked := s.requests()
		if r.status != http.StatusOK || len(asked) != i+1 || asked[i]["input"] != body["input"] || asked[i]["response_format"] != body["response_format"] {
			t.Fatalf("%v answered %d %s after %v", body, r.status, r.body, asked)
		}
	}
	if got := s.requests()[2]["ref_audio"]; got != clip {
		t.Fatalf("a clip without its words went as %v", got)
	}
}

func TestSpeechFailures(t *testing.T) {
	h := newHarness(t)
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	bad := func(body map[string]any, status int, want string) {
		t.Helper()
		r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(body))
		if r.status != status || !strings.Contains(string(r.body), want) {
			t.Fatalf("answered %d %s, want %d holding %q", r.status, r.body, status, want)
		}
	}
	// What the runtime refuses of the first segment is the client's answer, in the runtime's words
	bad(map[string]any{"model": "voice", "input": "REFUSED. And more after it.", "response_format": "pcm"}, http.StatusBadRequest, "unknown voice attribute")
	bad(map[string]any{"model": "voice", "input": "BROKEN.", "response_format": "wav"}, http.StatusBadGateway, "the model fell over")

	// A segment that fails after audio went out ends the stream there, with the failure as its last event
	text := "The first sentence is fine. The second sentence is fine as well. BROKEN is the third one here. The fourth is never reached."
	text = text + " " + text[strings.Index(text, "The fourth"):] + " " + strings.Repeat("And then some more of it. ", 8)
	parts := speech.Split(text, speech.SplitOptions{Max: segmentWidth})
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": text, "response_format": "pcm", "stream_format": "sse"}))
	events := speechEvents(r.body)
	if r.status != http.StatusOK || len(events) < 2 || !strings.Contains(events[len(events)-1], `"type":"error"`) || !strings.Contains(events[len(events)-1], "the model fell over") {
		t.Fatalf("answered %d with events %v", r.status, events)
	}
	for _, e := range events[:len(events)-1] {
		if !strings.Contains(e, `"speech.audio.delta"`) || strings.Contains(e, "BROKEN") {
			t.Fatalf("event before the failure: %s", e)
		}
	}
	tr := finishedTrace(t, h, r.header.Get(TraceHeader))
	if tr.GetStop() != "failed" || !strings.Contains(tr.GetError(), "segment ") || !strings.Contains(tr.GetError(), "the model fell over") || !strings.Contains(tr.GetResponse(), `"of"`) {
		t.Fatalf("trace of the cut short stream: stop %q error %q response %s, %d parts", tr.GetStop(), tr.GetError(), tr.GetResponse(), len(parts))
	}
	// A raw stream of samples simply ends where the failure came
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": text, "response_format": "pcm"}))
	if r.status != http.StatusOK || len(r.body) == 0 || len(r.body) >= 2*240*len(text) {
		t.Fatalf("raw stream answered %d with %d bytes", r.status, len(r.body))
	}
}

func TestSpeechGoesWholeWhenTheRuntimeTakesItWhole(t *testing.T) {
	h := newHarness(t)
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	// A file of a text the runtime takes at once is one request, in one of the runtime's own voices
	short := "A short text for one file."
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": short, "voice": "Vivian", "seed": 7, "extra_params": map[string]any{"num_step": 16}}))
	asked := s.requests()
	if r.status != http.StatusOK || !bytes.Equal(r.body, mp3For(0, short)) || len(asked) != 1 || asked[0]["voice"] != "Vivian" || asked[0]["seed"] != 7.0 || asked[0]["model"] != "voice-served" || asked[0]["response_format"] != nil {
		t.Fatalf("a file answered %d, %d bytes, after %v", r.status, len(r.body), asked)
	}
	tr := finishedTrace(t, h, r.header.Get(TraceHeader))
	if tr.GetKind() != v1.TraceKind_TRACE_KIND_SPEECH || !strings.Contains(tr.GetResponse(), `"seconds":1.5`) || !strings.Contains(tr.GetResponse(), `"format":"mp3"`) {
		t.Fatalf("trace of a file: %v %s", tr.GetKind(), tr.GetResponse())
	}
	// A name neither nebu nor the runtime holds is not sent on to be refused: the model speaks as itself, and the trace says so
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": short, "voice": "alloy", "response_format": "opus"}))
	if asked = s.requests(); r.status != http.StatusOK || string(r.body) != "opus of "+short || asked[1]["voice"] != nil {
		t.Fatalf("an unknown voice answered %d %q after %v", r.status, r.body, asked[1])
	}
	if tr = finishedTrace(t, h, r.header.Get(TraceHeader)); !strings.Contains(tr.GetResponse(), `"voice_not_held":"alloy"`) {
		t.Fatalf("trace of an unknown voice: %s", tr.GetResponse())
	}

	// A runtime that says nothing of itself is OpenAI's: it streams, cuts a long text itself, takes any name, and is
	// sent only what OpenAI takes
	plain := &speaker{}
	h.speaks("plain", plain, nil)
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "plain", "input": spoken, "response_format": "pcm", "language": "en", "seed": 7, "extra_params": map[string]any{"x": 1}, "instructions": "calm", "voice": "alloy"}))
	asked = plain.requests()
	if r.status != http.StatusOK || len(asked) != 1 || asked[0]["input"] != spoken || asked[0]["instructions"] != "calm" || asked[0]["voice"] != "alloy" {
		t.Fatalf("whole to a streaming runtime: %d after %v", r.status, asked)
	}
	for _, gone := range []string{"language", "seed", "extra_params", "stream_format"} {
		if _, has := asked[0][gone]; has {
			t.Fatalf("%s reached a runtime that does not take it: %v", gone, asked[0])
		}
	}
	// A recording sent to it reaches it, and what becomes of the recording is its own to say
	own := audio.DataURL(audio.WriteWAV(audio.Clip{Rate: 24000, Samples: make([]int16, 100)}))
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "plain", "input": "Hi.", "ref_audio": own}))
	if asked = plain.requests(); r.status != http.StatusOK || len(asked) != 2 || asked[1]["ref_audio"] != own {
		t.Fatalf("a clip to a runtime of names: %d after %v", r.status, asked)
	}
}

func TestSpeechInAVoice(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.voices = true })
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	plain := &speaker{}
	h.speaks("plain", plain, nil)
	ctx := context.Background()
	owner := chats.OwnerOf(auth.Identity{})
	tone := make([]int16, 3*24000)
	for i := range tone {
		tone[i] = int16(3000 * ((i/60)%2*2 - 1))
	}
	wav := audio.WriteWAV(audio.Clip{Rate: 24000, Samples: tone})
	nick, err := h.voices.Create(ctx, owner, &v1.Voice{Name: "nick", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Transcript: "what the clip says", Language: "en", Instructions: "calm", Model: "voice", Speed: 1.2, Params: map[string]string{"num_step": "16"}}, wav, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.voices.Create(ctx, owner, &v1.Voice{Name: "viv", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "Vivian"}, nil, "", true); err != nil {
		t.Fatal(err)
	}

	// The voice is written into the request where it entered, and names its model when the request names none
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"input": "Hi there.", "voice": "nick"}))
	asked := s.requests()
	if r.status != http.StatusOK || len(asked) != 1 {
		t.Fatalf("answered %d %s after %d requests", r.status, r.body, len(asked))
	}
	req := asked[0]
	clip, _, ok := audio.ParseDataURL(req["ref_audio"].(string))
	if !ok || !audio.IsWAV(clip) || req["ref_text"] != "what the clip says" || req["language"] != "en" || req["instructions"] != "calm" || req["speed"] != 1.2 || req["extra_params"].(map[string]any)["num_step"] != 16.0 || req["model"] != "voice-served" {
		t.Fatalf("the voice went upstream as %v", req)
	}
	if _, has := req["voice"]; has {
		t.Fatalf("a cloned voice went upstream by name: %v", req["voice"])
	}
	tr := finishedTrace(t, h, r.header.Get(TraceHeader))
	if !strings.Contains(tr.GetRequest(), `"voice":"nick"`) || strings.Contains(tr.GetRequest(), "ref_audio") || !strings.Contains(tr.GetUpstreamRequest(), `(audio/wav, `) || strings.Contains(tr.GetUpstreamRequest(), "base64") || !strings.Contains(tr.GetResponse(), `"voice":"nick"`) || tr.GetRoute() != "voice" {
		t.Fatalf("trace: asked %q, sent %q, answered %q on %q", tr.GetRequest(), tr.GetUpstreamRequest(), tr.GetResponse(), tr.GetRoute())
	}

	// By id, as an object, with the request's own words over the voice's
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": "Hi there.", "voice": map[string]any{"id": nick.GetId()}, "instructions": "excited", "speed": 0.9, "extra_params": map[string]any{"guidance_scale": 3}}))
	req = s.requests()[1]
	extra, _ := req["extra_params"].(map[string]any)
	if r.status != http.StatusOK || req["instructions"] != "excited" || req["speed"] != 0.9 || extra["guidance_scale"] != 3.0 || extra["num_step"] != 16.0 || req["ref_text"] != "what the clip says" {
		t.Fatalf("by id with overrides: %d %v", r.status, req)
	}

	// In segments every one speaks from the voice's clip, none from the first segment's audio
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "voice": "nick", "response_format": "pcm"}))
	for _, req := range s.requests()[2:] {
		if got, _, _ := audio.ParseDataURL(req["ref_audio"].(string)); !bytes.Equal(got, clip) || req["ref_text"] != "what the clip says" {
			t.Fatalf("a segment spoke from another clip, with the words %v", req["ref_text"])
		}
	}
	if r.status != http.StatusOK {
		t.Fatalf("segments in a voice: %d %s", r.status, r.body)
	}

	// A preset goes by its model's name for it
	before := len(s.requests())
	h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": "Hi.", "voice": "viv"}))
	if got := s.requests()[before:]; len(got) != 1 || got[0]["voice"] != "Vivian" || got[0]["ref_audio"] != nil {
		t.Fatalf("a preset voice went as %v", got)
	}

	// A request may bring a recording of its own and take only the voice's style. The recording reaches the runtime
	// as it was sent, whatever its length, its rate and its form
	long := make([]int16, 30*44100)
	for i := range long {
		long[i] = int16(3000 * ((i/90)%2*2 - 1))
	}
	for _, own := range []string{audio.DataURL(audio.WriteWAV(audio.Clip{Rate: 44100, Samples: long})), audio.DataURL(audio.WriteWAV(audio.Clip{Rate: 24000, Samples: long[:24000]})), "UklGRg==", "data:audio/mpeg;base64,SUQz"} {
		r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": "Hi.", "voice": "nick", "ref_audio": own, "ref_text": "my own words"}))
		req = s.requests()[len(s.requests())-1]
		if r.status != http.StatusOK || req["ref_audio"] != own || req["ref_text"] != "my own words" || req["instructions"] != "calm" {
			t.Fatalf("a request's own recording: %d, sent as %v %v", r.status, req["ref_text"], req["instructions"])
		}
	}

	// A cloned voice asked of a runtime of names goes to it with its clip, for the runtime to answer
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "plain", "input": "Hi.", "voice": "nick"}))
	if got := plain.requests(); r.status != http.StatusOK || len(got) != 1 || got[0]["ref_audio"] == nil {
		t.Fatalf("a clone on a runtime of names: %d after %v", r.status, got)
	}
	h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "plain", "input": "Hi.", "voice": "viv"}))
	if got := plain.requests(); len(got) != 2 || got[1]["voice"] != "Vivian" {
		t.Fatalf("a preset on a runtime of names: %v", got)
	}
}

func TestDefaultVoiceAndModel(t *testing.T) {
	h := newHarness(t, func(s *setup) {
		s.voices = true
		s.defaults = &v1.VoiceDefaults{SpeechModel: "voice", Voice: "house"}
	})
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	other := &speaker{}
	h.speaks("other", other, wholeClips())
	if _, err := h.voices.Create(context.Background(), chats.OwnerOf(auth.Identity{}), &v1.Voice{Name: "house", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "Vivian"}, nil, "", true); err != nil {
		t.Fatal(err)
	}
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"input": "Hi."}))
	if got := s.requests(); r.status != http.StatusOK || len(got) != 1 || got[0]["voice"] != "Vivian" {
		t.Fatalf("no model and no voice named: %d %s after %v", r.status, r.body, got)
	}
	// A request that describes its own voice is left with it
	h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "other", "input": "Hi.", "instructions": "male"}))
	if got := other.requests(); len(got) != 1 || got[0]["voice"] != nil || got[0]["instructions"] != "male" {
		t.Fatalf("a request with its own design: %v", got)
	}
	// A name nobody holds, as every OpenAI client sends one, is spoken in the default voice and the trace says which name
	// was not held. A name the model speaks in itself stays the model's
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "other", "input": "Hi.", "voice": "alloy"}))
	if got := other.requests(); r.status != http.StatusOK || got[1]["voice"] != "Vivian" {
		t.Fatalf("a name nobody holds went as %v", got[1])
	}
	if tr := finishedTrace(t, h, r.header.Get(TraceHeader)); !strings.Contains(tr.GetResponse(), `"voice":"house"`) || !strings.Contains(tr.GetResponse(), `"voice_not_held":"alloy"`) {
		t.Fatalf("trace %s", tr.GetResponse())
	}
}

func TestAWAVIsAFileUnlessItIsAskedForAsItIsMade(t *testing.T) {
	h := newHarness(t)
	s := &speaker{}
	h.speaks("voice", s, wholeClips())
	parts := speech.Split(spoken, speech.SplitOptions{Max: segmentWidth})
	total := 0
	for _, p := range parts {
		total += 2 * 240 * len(p)
	}
	// Asked for plainly, a WAV says how long it is, however many segments it was spoken in
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "response_format": "wav"}))
	if r.status != http.StatusOK || !bytes.Equal(r.body[:44], audio.WAVHeader(24000, total)) || len(r.body) != 44+total || r.header.Get("Content-Length") != strconv.Itoa(44+total) {
		t.Fatalf("a WAV file of %d bytes, Content-Length %s, want %d", len(r.body), r.header.Get("Content-Length"), 44+total)
	}
	// Asked for as it is made, it starts before its length is known and says so
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": spoken, "response_format": "wav", "stream": true}))
	if !bytes.Equal(r.body[:44], audio.WAVStreamHeader(24000)) || len(r.body) != 44+total {
		t.Fatalf("a streamed WAV of %d bytes", len(r.body))
	}
	// A file that fails part way is no file: its caller is told, where a stream would just have ended
	broken := "Hello there, friend, and welcome back to the show. The second sentence is BROKEN, and it runs on for a good while before it stops, so that it is cut apart from the first one. And then a third."
	r = h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": broken, "response_format": "wav"}))
	if r.status != http.StatusBadGateway || !strings.Contains(string(r.body), "segment 2 of") {
		t.Fatalf("a WAV whose second segment failed answered %d %s", r.status, cut(string(r.body), 300))
	}
}

func voiceForm(t *testing.T, fields map[string]string, sample []byte) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	if sample != nil {
		fw, err := mw.CreateFormFile("audio_sample", "voice.wav")
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(sample)
	}
	mw.Close()
	return buf.String(), mw.FormDataContentType()
}

func TestVoicesOverTheGateway(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.voices = true })
	tone := make([]int16, 3*24000)
	for i := range tone {
		tone[i] = int16(3000 * ((i/60)%2*2 - 1))
	}
	body, contentType := voiceForm(t, map[string]string{"name": "ann", "ref_text": "hello", "consent": "cons_1", "language": "en"}, audio.WriteWAV(audio.Clip{Rate: 24000, Samples: tone}))
	r := h.do(http.MethodPost, voicesPath, body, "Content-Type", contentType)
	made := r.json(t)
	id, _ := made["id"].(string)
	if r.status != http.StatusOK || made["object"] != "audio.voice" || made["type"] != "audio_sample" || made["name"] != "ann" || made["ref_text"] != "hello" || !strings.HasPrefix(id, "voice_") {
		t.Fatalf("made %d %s", r.status, r.body)
	}
	r = h.do(http.MethodPost, voicesPath, `{"type":"preset","name":"ryan","preset":"Ryan","model":"auto"}`)
	if got := r.json(t); r.status != http.StatusOK || got["type"] != "preset" || got["preset"] != "Ryan" || got["model"] != nil {
		t.Fatalf("preset %d %s", r.status, r.body)
	}
	for body, want := range map[string]string{
		`{"type":"prompt","name":"designed","prompt":"female"}`: "the gateway is not up yet",
		`{"type":"audio_sample","name":"x"}`:                    "cannot be created from JSON",
		`{"type":"preset","name":"ryan","preset":"Ryan"}`:       "already have a voice named",
		`not json`: "is made from a form holding a recording or from a JSON object",
		`{"type":"prompt","name":"bad/name","prompt":"female"}`: "Use up to 64 letters, digits, spaces, dots, dashes or underscores",
	} {
		if r := h.do(http.MethodPost, voicesPath, body); r.status < 400 || !strings.Contains(string(r.body), want) {
			t.Errorf("%s answered %d %s, want %q", body, r.status, r.body, want)
		}
	}
	r = h.do(http.MethodGet, voicesPath, "")
	list, _ := r.json(t)["data"].([]any)
	if r.status != http.StatusOK || len(list) != 2 || list[0].(map[string]any)["name"] != "ann" {
		t.Fatalf("list %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodGet, voicesPath+"/ann", ""); r.status != http.StatusOK || r.json(t)["id"] != id {
		t.Fatalf("by name %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodGet, voicesPath+"/"+id+"/sample", ""); r.status != http.StatusOK || !audio.IsWAV(r.body) || r.header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("sample %d %s", r.status, r.header.Get("Content-Type"))
	}
	if r = h.do(http.MethodGet, voicesPath+"/ryan/sample", ""); r.status != http.StatusBadRequest {
		t.Fatalf("a preset's sample %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodDelete, voicesPath+"/ann", ""); r.status != http.StatusOK || r.json(t)["deleted"] != true || r.json(t)["id"] != id {
		t.Fatalf("delete %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodDelete, voicesPath+"/"+id, ""); r.status != http.StatusNotFound {
		t.Fatalf("delete twice %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodPut, voicesPath, "{}"); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("put %d", r.status)
	}
	// A gateway that keeps no voices says so
	none := newHarness(t)
	if r = none.do(http.MethodGet, voicesPath, ""); r.status != http.StatusNotFound {
		t.Fatalf("no voices kept: %d %s", r.status, r.body)
	}
}

func TestSpeechCapability(t *testing.T) {
	for _, only := range []string{runtimes.ModalitySpeech, runtimes.ModalityTranscription} {
		if got := poolingOnly(&v1.RuntimeInventory{Modalities: []string{only}}); got != only {
			t.Fatalf("a pool that only serves %s serves %q", only, got)
		}
	}
	if got := poolingOnly(&v1.RuntimeInventory{Modalities: []string{runtimes.ModalitySpeech}}); got != "speech" {
		t.Fatalf("a launch that only speaks serves %q", got)
	}
	if got := poolingOnly(&v1.RuntimeInventory{Modalities: []string{"text", "audio", runtimes.ModalitySpeech}}); got != "" {
		t.Fatalf("a launch that chats and speaks serves %q alone", got)
	}
	body := []byte(`{"input":"hi","ref_audio":"` + audio.DataURL([]byte("RIFFxxxxWAVE")) + `"}`)
	if got := string(withoutClips(body)); strings.Contains(got, "base64") || !strings.Contains(got, "(audio/wav, 12 bytes)") {
		t.Fatalf("a clip kept in a trace as %s", got)
	}
	if plain := []byte(`{"input":"hi","ref_audio":"https://x/y.wav"}`); !bytes.Equal(withoutClips(plain), plain) {
		t.Fatal("a link was rewritten")
	}
}
