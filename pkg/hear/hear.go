package hear

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/asr"
	"github.com/lotekrelay/nebu/pkg/audio"
)

const (
	upload         = 512 << 20 // The largest recording one request may send
	pause, segment = 1.2, 30.0 // A pause this long ends a segment, and so does a segment grown this long, in seconds
)

type Server struct {
	Model  *asr.Model
	Served string
	Decode func(ctx context.Context, data []byte) (audio.Clip, error)
	Log    *slog.Logger
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/health":
		io.WriteString(w, "ok\n")
	case "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{{"id": s.Served, "object": "model", "owned_by": "nebu"}}})
	case "/v1/audio/transcriptions":
		start := time.Now()
		status, heard, err := s.transcribe(w, r)
		attrs := []any{"status", status, "heard", heard.Round(10 * time.Millisecond), "took", time.Since(start).Round(time.Millisecond)}
		if err != nil {
			attrs = append(attrs, "err", err)
		}
		s.Log.Info("transcribed", attrs...)
	default:
		s.fail(w, http.StatusNotFound, fmt.Errorf("%s is not a path this server answers", r.URL.Path))
	}
}

// Answers a failure in OpenAI's error shape.
func (s *Server) fail(w http.ResponseWriter, status int, err error) (int, time.Duration, error) {
	kind := "invalid_request_error"
	if status >= http.StatusInternalServerError {
		kind = "server_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": err.Error(), "type": kind}})
	return status, 0, err
}

// Transcribes a request's recording, returning the status written and the recording's length.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request) (int, time.Duration, error) {
	if r.Method != http.MethodPost {
		return s.fail(w, http.StatusMethodNotAllowed, errors.New("a recording is sent with POST"))
	}
	r.Body = http.MaxBytesReader(w, r.Body, upload)
	file, _, err := r.FormFile("file")
	if err != nil {
		return s.fail(w, http.StatusBadRequest, fmt.Errorf("file is required, the recording as a part of a multipart form: %w", err))
	}
	data, err := io.ReadAll(file)
	file.Close()
	if err != nil {
		return s.fail(w, http.StatusBadRequest, err)
	}
	format := strings.ToLower(strings.TrimSpace(r.FormValue("response_format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "text" && format != "verbose_json" {
		return s.fail(w, http.StatusBadRequest, fmt.Errorf("response_format is json, text or verbose_json, not %s", format))
	}
	var clip audio.Clip
	switch {
	case audio.IsWAV(data):
		clip, err = audio.ReadWAV(data)
	case s.Decode != nil:
		clip, err = s.Decode(r.Context(), data)
	default:
		err = errors.New("the recording is not WAV. Install ffmpeg to read other audio formats.")
	}
	if err != nil {
		return s.fail(w, http.StatusBadRequest, fmt.Errorf("file: %w", err))
	}
	length := clip.Duration()
	words, err := s.Model.Transcribe(r.Context(), audio.Resample(clip, asr.Rate).Samples)
	if err != nil {
		return s.fail(w, http.StatusInternalServerError, err)
	}
	said := asr.Text(words)
	if format == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, said+"\n")
		return http.StatusOK, length, nil
	}
	answer := map[string]any{"text": said}
	if format == "verbose_json" {
		answer["task"], answer["duration"], answer["segments"] = "transcribe", length.Seconds(), segments(words)
		if language := strings.TrimSpace(r.FormValue("language")); language != "" {
			answer["language"] = language
		}
		timed := make([]map[string]any, len(words))
		for i, word := range words {
			timed[i] = map[string]any{"word": word.Text, "start": word.Start, "end": word.End}
		}
		answer["words"] = timed
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(answer)
	return http.StatusOK, length, nil
}

// Gathers words into segments, one ending with a sentence, at a pause, or once it has run long.
func segments(words []asr.Word) []map[string]any {
	out := []map[string]any{}
	var held []asr.Word
	flush := func() {
		if len(held) == 0 {
			return
		}
		out = append(out, map[string]any{"id": len(out), "start": held[0].Start, "end": held[len(held)-1].End, "text": asr.Text(held)})
		held = nil
	}
	for i, word := range words {
		held = append(held, word)
		last := i == len(words)-1
		switch {
		case last, strings.ContainsAny(word.Text[len(word.Text)-1:], ".!?"):
			flush()
		case words[i+1].Start-word.End > pause, word.End-held[0].Start > segment:
			flush()
		}
	}
	return out
}
