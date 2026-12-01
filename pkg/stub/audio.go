package stub

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// What the speech endpoint answers in: 24 kHz, one channel, signed 16 bit samples, little endian
	SpeechRate     = 24000
	speechChannels = 1
	speechBits     = 16
	// Audio spoken for each character of a text, about what a speech model takes for one
	speechPerRune = 60 * time.Millisecond
	// The tone a text is spoken as, its level, and the ramp at each end that keeps it from clicking
	speechTone  = 220.0
	speechLevel = 0.25
	speechRamp  = 10 * time.Millisecond
	// The longest text one speech request may hold, and the largest request and recording the endpoints read
	speechMaxRunes     = 8192
	speechMaxBody      = 64 << 20
	transcribeMaxBody  = 64 << 20
	transcribeMaxField = 1 << 20
	// What a transcription answers when neither the stub nor the request says
	defaultTranscript = "stub transcript"
	// The speech and transcription requests kept for a test to read when the stub keeps every record
	audioCallsMax = 1024
)

// One speech request the stub answered, as it came
type SpeechCall struct {
	// The model the request named
	Model string
	// The text it asked to be spoken
	Input string
	// The format it was answered in, wav or pcm
	Format string
	// The seconds of audio answered
	Seconds float64
	// Every member of the request body, a test's view of what a gateway forwarded
	Fields map[string]any
}

// One transcription request the stub answered, as it came
type TranscriptionCall struct {
	Model string
	// The name and the size of the recording
	File  string
	Bytes int
	// The seconds of audio in the recording when it is a WAV file the stub can measure, zero otherwise
	Seconds float64
	// The transcript answered
	Text string
	// Every form field but the recording
	Fields map[string]string
}

// The audio requests the stub answered, oldest first
type audioCalls struct {
	mu       sync.Mutex
	limit    int
	speeches []SpeechCall
	heard    []TranscriptionCall
}

func (c *audioCalls) spoke(call SpeechCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.speeches = append(c.speeches, call); len(c.speeches) > c.limit {
		c.speeches = append([]SpeechCall(nil), c.speeches[len(c.speeches)-c.limit:]...)
	}
}

func (c *audioCalls) transcribed(call TranscriptionCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.heard = append(c.heard, call); len(c.heard) > c.limit {
		c.heard = append([]TranscriptionCall(nil), c.heard[len(c.heard)-c.limit:]...)
	}
}

// The speech requests answered so far, oldest first
func (s *Stub) Speeches() []SpeechCall {
	s.audio.mu.Lock()
	defer s.audio.mu.Unlock()
	return append([]SpeechCall(nil), s.audio.speeches...)
}

// The transcription requests answered so far, oldest first
func (s *Stub) Transcriptions() []TranscriptionCall {
	s.audio.mu.Lock()
	defer s.audio.mu.Unlock()
	return append([]TranscriptionCall(nil), s.audio.heard...)
}

// The 44 byte header of a WAV file of n bytes of 16 bit mono samples at the stub's rate
func wavHeader(n int) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+n))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(speechChannels))
	binary.Write(&b, binary.LittleEndian, uint32(SpeechRate))
	binary.Write(&b, binary.LittleEndian, uint32(SpeechRate*speechChannels*speechBits/8))
	binary.Write(&b, binary.LittleEndian, uint16(speechChannels*speechBits/8))
	binary.Write(&b, binary.LittleEndian, uint16(speechBits))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(n))
	return b.Bytes()
}

// A tone of a length as 16 bit samples, ramped in and out so it starts and ends at silence
func tone(length time.Duration) []byte {
	samples := int(length.Seconds() * SpeechRate)
	ramp := int(speechRamp.Seconds() * SpeechRate)
	out := make([]byte, samples*2)
	for i := range samples {
		level := speechLevel
		if edge := min(i, samples-1-i); edge < ramp {
			level *= float64(edge) / float64(ramp)
		}
		v := int16(level * math.MaxInt16 * math.Sin(2*math.Pi*speechTone*float64(i)/SpeechRate))
		binary.LittleEndian.PutUint16(out[i*2:], uint16(v))
	}
	return out
}

// How long a text is spoken for at a speed, a speed of none being one
func spokenFor(text string, speed float64) time.Duration {
	if speed <= 0 {
		speed = 1
	}
	return time.Duration(float64(utf8.RuneCountInString(text)) * float64(speechPerRune) / speed)
}

// Serves OpenAI's speech endpoint with a tone as long as the text would take to say: the whole body at once, WAV by
// default and bare samples for pcm, 24 kHz mono 16 bit either way, after the emulated time the audio costs to make
func (s *Stub) handleSpeech(w http.ResponseWriter, r *http.Request) {
	if !s.gate(w) {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, speechMaxBody))
	if err != nil {
		writeError(w, badRequest("", "The request body could not be read: %v", err))
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		writeError(w, badRequest("", "We could not parse the JSON body of your request."))
		return
	}
	var req struct {
		Model  string   `json:"model"`
		Input  string   `json:"input"`
		Format string   `json:"response_format"`
		Speed  *float64 `json:"speed"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, badRequest("", "The request body holds a member of the wrong type: %v", err))
		return
	}
	if req.Model != "" && req.Model != s.cfg.Model {
		writeError(w, errModelNotFound(req.Model))
		return
	}
	if strings.TrimSpace(req.Input) == "" {
		writeError(w, badRequest("input", "Input text cannot be empty"))
		return
	}
	if n := utf8.RuneCountInString(req.Input); n > speechMaxRunes {
		writeError(w, badRequest("input", "Input is %d characters, more than the %d one request may hold", n, speechMaxRunes))
		return
	}
	format := strings.ToLower(req.Format)
	if format == "" {
		format = "wav"
	}
	if format != "wav" && format != "pcm" {
		writeError(w, badRequest("response_format", "Input should be 'wav' or 'pcm'"))
		return
	}
	speed := 1.0
	if req.Speed != nil {
		if speed = *req.Speed; speed < 0.25 || speed > 4 {
			writeError(w, badRequest("speed", "Input should be between 0.25 and 4"))
			return
		}
	}
	length := spokenFor(req.Input, speed)
	if cost := time.Duration(length.Seconds() * float64(s.cfg.SpeechPerSecond)); cost > 0 {
		timer := time.NewTimer(s.eng.wall(cost))
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	body := tone(length)
	s.audio.spoke(SpeechCall{Model: req.Model, Input: req.Input, Format: format, Seconds: float64(len(body)/2) / SpeechRate, Fields: fields})
	h := w.Header()
	if format == "wav" {
		h.Set("Content-Type", "audio/wav")
		body = append(wavHeader(len(body)), body...)
	} else {
		h.Set("Content-Type", "audio/pcm")
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// The seconds of audio in a WAV file of 16 bit samples, zero for anything else
func wavSeconds(data []byte) float64 {
	if len(data) < 44 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0
	}
	var rate, channels, bits uint32
	for at := 12; at+8 <= len(data); {
		id, size := string(data[at:at+4]), int(binary.LittleEndian.Uint32(data[at+4:]))
		body := at + 8
		switch id {
		case "fmt ":
			if body+16 > len(data) {
				return 0
			}
			channels = uint32(binary.LittleEndian.Uint16(data[body+2:]))
			rate = binary.LittleEndian.Uint32(data[body+4:])
			bits = uint32(binary.LittleEndian.Uint16(data[body+14:]))
		case "data":
			if rate == 0 || channels == 0 || bits == 0 {
				return 0
			}
			// A writer that streams leaves the size it could not know as zero or all ones
			if size <= 0 || body+size > len(data) {
				size = len(data) - body
			}
			return float64(size) / float64(rate*channels*bits/8)
		}
		at = body + size + size%2
	}
	return 0
}

// Serves OpenAI's transcription endpoint over a multipart form: the transcript is the request's prompt when it
// carries one, else the stub's own, so a test says what a recording is heard as. JSON by default, the transcript
// alone for text, and the recording's language and length with it for verbose_json
func (s *Stub) handleTranscription(w http.ResponseWriter, r *http.Request) {
	if !s.gate(w) {
		return
	}
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "multipart/form-data" {
		writeError(w, badRequest("", "The request body is a multipart form with the recording in its file field"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, transcribeMaxBody)
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, badRequest("", "The multipart form could not be read: %v", err))
		return
	}
	fields := map[string]string{}
	var file []byte
	var name string
	found := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, badRequest("", "The multipart form could not be read: %v", err))
			return
		}
		if part.FormName() == "file" {
			if file, err = io.ReadAll(part); err != nil {
				writeError(w, badRequest("file", "The recording could not be read: %v", err))
				return
			}
			name, found = part.FileName(), true
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, transcribeMaxField))
		if err != nil {
			writeError(w, badRequest(part.FormName(), "The form field could not be read: %v", err))
			return
		}
		fields[part.FormName()] = string(value)
	}
	if !found || len(file) == 0 {
		writeError(w, badRequest("file", "The form carries no recording in its file field"))
		return
	}
	if model := fields["model"]; model != "" && model != s.cfg.Model {
		writeError(w, errModelNotFound(model))
		return
	}
	format := strings.ToLower(fields["response_format"])
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "text" && format != "verbose_json" {
		writeError(w, badRequest("response_format", "Input should be 'json', 'text' or 'verbose_json'"))
		return
	}
	text := strings.TrimSpace(fields["prompt"])
	if text == "" {
		text = s.cfg.Transcript
	}
	seconds := wavSeconds(file)
	s.audio.transcribed(TranscriptionCall{Model: fields["model"], File: name, Bytes: len(file), Seconds: seconds, Text: text, Fields: fields})
	switch format {
	case "text":
		writeText(w, http.StatusOK, text)
	case "verbose_json":
		language := fields["language"]
		if language == "" {
			language = "english"
		}
		writeJSON(w, http.StatusOK, map[string]any{"task": "transcribe", "language": language, "duration": seconds, "text": text, "segments": []any{}})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"text": text})
	}
}
