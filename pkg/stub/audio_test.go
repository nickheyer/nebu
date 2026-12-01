package stub

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Posts a multipart form with a recording under its file field
func transcribe(t *testing.T, url string, fields map[string]string, name string, recording []byte) reply {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		mw.WriteField(k, v)
	}
	if recording != nil {
		fw, err := mw.CreateFormFile("file", name)
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(recording)
	}
	mw.Close()
	req, err := http.NewRequest(http.MethodPost, url+"/v1/audio/transcriptions", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return reply{status: resp.StatusCode, header: resp.Header, body: body}
}

// Speech is answered as a tone as long as the text takes to say: a WAV file by default with a header that tells
// its length, bare samples for pcm, 24 kHz mono 16 bit both ways, and twice the text is twice the audio
func TestSpeechSpeaksATextLongATone(t *testing.T) {
	s, srv := start(t, Config{})
	text := "The quick brown fox jumps over the lazy dog near the river."
	r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"model": "stub-model", "input": text, "voice": "narrator", "instructions": "female, low pitch"})
	if r.status != http.StatusOK || r.header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("status %d type %q body %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	// 59 characters at 60 ms each
	samples := 59 * 60 * SpeechRate / 1000
	if len(r.body) != 44+samples*2 || r.header.Get("Content-Length") != "169964" {
		t.Fatalf("a WAV of %d bytes, want %d", len(r.body), 44+samples*2)
	}
	h := r.body[:44]
	if string(h[:4]) != "RIFF" || string(h[8:16]) != "WAVEfmt " || string(h[36:40]) != "data" ||
		binary.LittleEndian.Uint32(h[4:]) != uint32(36+samples*2) || binary.LittleEndian.Uint16(h[20:]) != 1 || binary.LittleEndian.Uint16(h[22:]) != 1 ||
		binary.LittleEndian.Uint32(h[24:]) != 24000 || binary.LittleEndian.Uint32(h[28:]) != 48000 || binary.LittleEndian.Uint16(h[32:]) != 2 || binary.LittleEndian.Uint16(h[34:]) != 16 ||
		binary.LittleEndian.Uint32(h[40:]) != uint32(samples*2) {
		t.Fatalf("header % x", h)
	}
	if got := wavSeconds(r.body); got != 3.54 {
		t.Fatalf("the WAV measures %v seconds", got)
	}
	pcm := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"input": text, "response_format": "pcm"})
	if pcm.status != http.StatusOK || pcm.header.Get("Content-Type") != "audio/pcm" || !bytes.Equal(pcm.body, r.body[44:]) {
		t.Fatalf("pcm is the WAV without its header: status %d type %q, %d bytes", pcm.status, pcm.header.Get("Content-Type"), len(pcm.body))
	}
	// It is a tone and not silence, and it starts and ends at rest
	var peak int16
	for i := 0; i+1 < len(pcm.body); i += 2 {
		if v := int16(binary.LittleEndian.Uint16(pcm.body[i:])); v > peak {
			peak = v
		}
	}
	first, last := int16(binary.LittleEndian.Uint16(pcm.body)), int16(binary.LittleEndian.Uint16(pcm.body[len(pcm.body)-2:]))
	if peak < 8000 || peak > 8200 || first != 0 || last != 0 {
		t.Fatalf("peak %d first %d last %d", peak, first, last)
	}
	twice := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"input": text + text, "response_format": "pcm"})
	if len(twice.body) != 2*len(pcm.body) {
		t.Fatalf("twice the text is twice the audio: %d and %d bytes", len(twice.body), len(pcm.body))
	}
	fast := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"input": text, "response_format": "pcm", "speed": 2})
	if len(fast.body) != len(pcm.body)/2 {
		t.Fatalf("at twice the speed it is half as long: %d bytes", len(fast.body))
	}
	calls := s.Speeches()
	if len(calls) != 4 || calls[0].Input != text || calls[0].Model != "stub-model" || calls[0].Format != "wav" || calls[0].Seconds != 3.54 || calls[0].Fields["voice"] != "narrator" || calls[0].Fields["instructions"] != "female, low pitch" || calls[1].Format != "pcm" {
		t.Fatalf("what the stub was asked to say: %+v", calls)
	}
}

// What a speech model's endpoint refuses, the stub refuses, each naming the member at fault
func TestSpeechRefusals(t *testing.T) {
	s, srv := start(t, Config{})
	for _, c := range []struct {
		body   any
		status int
		param  string
	}{
		{map[string]any{"input": ""}, http.StatusBadRequest, "input"},
		{map[string]any{"input": "   "}, http.StatusBadRequest, "input"},
		{map[string]any{"model": "stub-model"}, http.StatusBadRequest, "input"},
		{map[string]any{"input": "hello", "response_format": "mp3"}, http.StatusBadRequest, "response_format"},
		{map[string]any{"input": "hello", "speed": 9}, http.StatusBadRequest, "speed"},
		{map[string]any{"input": strings.Repeat("a", 8193)}, http.StatusBadRequest, "input"},
		{map[string]any{"input": "hello", "model": "another"}, http.StatusNotFound, "model"},
		{rawBody(`{"input":`), http.StatusBadRequest, ""},
		{rawBody(`{"input": 7}`), http.StatusBadRequest, ""},
	} {
		r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", c.body)
		e := decodeBody[errorBody](t, r)
		param := ""
		if e.Error.Param != nil {
			param = *e.Error.Param
		}
		if r.status != c.status || param != c.param || e.Error.Message == "" {
			t.Fatalf("%v: status %d param %q message %q", c.body, r.status, param, e.Error.Message)
		}
	}
	if len(s.Speeches()) != 0 {
		t.Fatalf("a refused request says nothing: %+v", s.Speeches())
	}
	if r := mustCall(t, http.MethodGet, srv.URL+"/v1/audio/speech", nil); r.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET %d", r.status)
	}
}

// Speech takes the emulated time its audio costs, a caller that leaves ends the wait, and a fault fails it as it
// fails a chat
func TestSpeechTakesItsTimeAndHonoursFaults(t *testing.T) {
	// 1.2 seconds of audio at 100 ms a second
	s, srv := start(t, Config{SpeechPerSecond: 100 * time.Millisecond})
	body := map[string]any{"input": "twenty characters ok", "response_format": "pcm"}
	began := time.Now()
	r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", body)
	if took := time.Since(began); r.status != http.StatusOK || took < 120*time.Millisecond || took > 2*time.Second {
		t.Fatalf("status %d after %s", r.status, took)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := call(ctx, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"input": strings.Repeat("a long text ", 400)}); err == nil {
		t.Fatal("a caller that left got an answer")
	}
	eventually(t, 2*time.Second, "the abandoned request to end", func() bool { return len(s.Speeches()) == 1 })
	if _, err := s.Control(Control{FailRate: ptr(1.0)}); err != nil {
		t.Fatal(err)
	}
	if r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", body); r.status != http.StatusInternalServerError {
		t.Fatalf("an injected failure answers %d", r.status)
	}
	if _, err := s.Control(Control{FailRate: ptr(0.0)}); err != nil {
		t.Fatal(err)
	}
	if r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", body); r.status != http.StatusOK {
		t.Fatalf("with the fault lifted it answers %d", r.status)
	}
	loading, lsrv := start(t, Config{LoadTime: time.Hour})
	if r := mustCall(t, http.MethodPost, lsrv.URL+"/v1/audio/speech", body); r.status != http.StatusServiceUnavailable || len(loading.Speeches()) != 0 {
		t.Fatalf("a stub still loading answers %d", r.status)
	}
	ratio, rsrv := start(t, Config{SpeechPerSecond: time.Hour, Mode: ModeRatio, Speedup: 1e9})
	if r := mustCall(t, http.MethodPost, rsrv.URL+"/v1/audio/speech", body); r.status != http.StatusOK || len(ratio.Speeches()) != 1 {
		t.Fatalf("emulated time is divided by the speedup: %d", r.status)
	}
	if _, err := New(Config{SpeechPerSecond: -1}); err == nil {
		t.Fatal("a negative cost is refused")
	}
}

// A recording is heard as what the request's prompt says, else as what the stub is told, in each response format,
// and a WAV recording is measured
func TestTranscriptionAnswersWhatItIsTold(t *testing.T) {
	s, srv := start(t, Config{Transcript: "what the stub was told to hear"})
	speech := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/speech", map[string]any{"input": "twenty characters ok"})
	r := transcribe(t, srv.URL, map[string]string{"model": "stub-model", "response_format": "json", "language": "en"}, "sample.wav", speech.body)
	if r.status != http.StatusOK || !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") {
		t.Fatalf("status %d type %q body %s", r.status, r.header.Get("Content-Type"), r.body)
	}
	if out := decodeBody[map[string]string](t, r); len(out) != 1 || out["text"] != "what the stub was told to hear" {
		t.Fatalf("json answer %v", out)
	}
	r = transcribe(t, srv.URL, map[string]string{"prompt": " said in the prompt "}, "clip.bin", []byte("not audio at all"))
	if out := decodeBody[map[string]string](t, r); r.status != http.StatusOK || out["text"] != "said in the prompt" {
		t.Fatalf("the prompt is the transcript: %d %v", r.status, out)
	}
	r = transcribe(t, srv.URL, map[string]string{"response_format": "text"}, "sample.wav", speech.body)
	if r.status != http.StatusOK || string(r.body) != "what the stub was told to hear" || !strings.HasPrefix(r.header.Get("Content-Type"), "text/plain") {
		t.Fatalf("text answer %d %q", r.status, r.body)
	}
	r = transcribe(t, srv.URL, map[string]string{"response_format": "verbose_json", "language": "german"}, "sample.wav", speech.body)
	verbose := decodeBody[map[string]any](t, r)
	if r.status != http.StatusOK || verbose["text"] != "what the stub was told to hear" || verbose["language"] != "german" || verbose["duration"] != 1.2 || verbose["task"] != "transcribe" {
		t.Fatalf("verbose answer %d %v", r.status, verbose)
	}
	calls := s.Transcriptions()
	if len(calls) != 4 || calls[0].Model != "stub-model" || calls[0].File != "sample.wav" || calls[0].Bytes != len(speech.body) || calls[0].Seconds != 1.2 || calls[0].Fields["language"] != "en" || calls[0].Text != "what the stub was told to hear" {
		t.Fatalf("first call %+v", calls[0])
	}
	if calls[1].File != "clip.bin" || calls[1].Seconds != 0 || calls[1].Text != "said in the prompt" {
		t.Fatalf("a recording that is no WAV is taken and not measured: %+v", calls[1])
	}
	plain, psrv := start(t, Config{})
	if out := decodeBody[map[string]string](t, transcribe(t, psrv.URL, nil, "a.wav", speech.body)); out["text"] != "stub transcript" || len(plain.Transcriptions()) != 1 {
		t.Fatalf("a stub told nothing hears its default: %v", out)
	}
}

// A transcription without its recording, in no form, for another model or in an unknown format is refused
func TestTranscriptionRefusals(t *testing.T) {
	s, srv := start(t, Config{})
	recording := []byte("RIFF")
	for _, c := range []struct {
		fields map[string]string
		file   []byte
		status int
		param  string
	}{
		{nil, nil, http.StatusBadRequest, "file"},
		{nil, []byte{}, http.StatusBadRequest, "file"},
		{map[string]string{"model": "another"}, recording, http.StatusNotFound, "model"},
		{map[string]string{"response_format": "srt"}, recording, http.StatusBadRequest, "response_format"},
	} {
		r := transcribe(t, srv.URL, c.fields, "a.wav", c.file)
		e := decodeBody[errorBody](t, r)
		if r.status != c.status || e.Error.Param == nil || *e.Error.Param != c.param {
			t.Fatalf("%v: status %d body %s", c.fields, r.status, r.body)
		}
	}
	if r := mustCall(t, http.MethodPost, srv.URL+"/v1/audio/transcriptions", map[string]any{"file": "x"}); r.status != http.StatusBadRequest {
		t.Fatalf("a JSON body is no form: %d", r.status)
	}
	if len(s.Transcriptions()) != 0 {
		t.Fatalf("a refused request hears nothing: %+v", s.Transcriptions())
	}
}

// The length of a WAV file is read from its header, a streamed one's from the bytes that follow it
func TestWAVSeconds(t *testing.T) {
	one := append(wavHeader(48000), make([]byte, 48000)...)
	if got := wavSeconds(one); got != 1 {
		t.Fatalf("one second measures %v", got)
	}
	streamed := append([]byte(nil), one...)
	binary.LittleEndian.PutUint32(streamed[40:], 0xFFFFFFFF)
	if got := wavSeconds(streamed); got != 1 {
		t.Fatalf("a streamed WAV measures %v", got)
	}
	for _, bad := range [][]byte{nil, []byte("RIFF"), make([]byte, 64), one[:40]} {
		if got := wavSeconds(bad); got != 0 {
			t.Fatalf("% x measures %v", bad[:min(len(bad), 8)], got)
		}
	}
}
