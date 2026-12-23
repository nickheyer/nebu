package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/audio"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// Returns an in-process voices.Speech bridge backed directly by this gateway's route tables and caller-scoped client,
// avoiding HTTP loopback lookups for route discovery and settings while keeping inference under normal scheduling and traces.
func (g *Gateway) VoicesSpeech() voices.Speech {
	return &voicesBridge{g: g}
}

type voicesBridge struct {
	g *Gateway
}

func (b *voicesBridge) client(ctx context.Context) *http.Client {
	if id, ok := ctx.Value(identityKey{}).(identity); ok {
		return b.g.ClientAs("voices", id)
	}
	if h := voices.CallerHeaders(ctx); h != nil {
		return b.g.ClientFor("voices", h)
	}
	return b.g.Client("voices")
}

func (b *voicesBridge) Settings(_ context.Context, model string) ([]*v1.Param, bool) {
	name := strings.TrimSpace(model)
	rt, ok := b.g.pools.Route(name)
	if !ok || rt.GetStatus().GetState() != v1.RouteState_ROUTE_STATE_READY || !slices.Contains(b.g.capabilities(rt), runtimes.CapabilitySpeech) {
		return nil, false
	}
	side := b.g.side(rt)
	b.g.ask(side, time.Now().Add(speechSaidWait), true)
	return side.traits.Params, true
}

func (b *voicesBridge) speechRoute(model string) (string, error) {
	if model != "" {
		rt, ok := b.g.pools.Route(model)
		if !ok || !slices.Contains(b.g.capabilities(rt), runtimes.CapabilitySpeech) {
			return "", fmt.Errorf("%w: %s is no route that speaks", voices.ErrUnavailable, model)
		}
		return model, nil
	}
	if route := b.g.DefaultSpeechRoute(); route != "" {
		return route, nil
	}
	return "", fmt.Errorf("%w: no route speaks, launch a model that does", voices.ErrUnavailable)
}

func (b *voicesBridge) transcriptionRoute(model string) (string, error) {
	if model == "" {
		if route := b.g.DefaultTranscriptionRoute(); route != "" {
			return route, nil
		}
		return "", fmt.Errorf("%w: no route transcribes, launch a model that does", voices.ErrUnavailable)
	}
	rt, ok := b.g.pools.Route(model)
	if !ok || (!b.g.transcribes(rt) && !b.g.hears(rt)) {
		return "", fmt.Errorf("%w: %s is no route that transcribes", voices.ErrUnavailable, model)
	}
	return model, nil
}

func (b *voicesBridge) Speak(ctx context.Context, model, text string, fields map[string]any) ([]byte, error) {
	route, err := b.speechRoute(strings.TrimSpace(model))
	if err != nil {
		return nil, err
	}
	body := make(map[string]any, len(fields)+3)
	for k, v := range fields {
		body[k] = v
	}
	body["model"], body["input"], body["response_format"] = route, text, formatWAV
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.g.LocalBase()+chat.OpenAISpeech, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(voices.HoldHeader, "no")
	resp, err := b.client(ctx).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, voiceBridgeRefusal(resp)
	}
	wav, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if !audio.IsWAV(wav) {
		return nil, fmt.Errorf("%w: %s answered %s where a WAV clip was asked for", voices.ErrUnavailable, route, resp.Header.Get("Content-Type"))
	}
	return wav, nil
}

func (b *voicesBridge) Transcribe(ctx context.Context, model, language string, wav []byte) (string, string, error) {
	route, err := b.transcriptionRoute(strings.TrimSpace(model))
	if err != nil {
		return "", "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", route); err != nil {
		return "", "", err
	}
	if err := mw.WriteField("response_format", "json"); err != nil {
		return "", "", err
	}
	if language != "" {
		if err := mw.WriteField("language", language); err != nil {
			return "", "", err
		}
	}
	fw, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		return "", "", err
	}
	if _, err := fw.Write(wav); err != nil {
		return "", "", err
	}
	if err := mw.Close(); err != nil {
		return "", "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.g.LocalBase()+chat.OpenAITranscriptions, &buf)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := b.client(ctx).Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", voiceBridgeRefusal(resp)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", fmt.Errorf("%w: %s answered no transcript: %v", voices.ErrUnavailable, route, err)
	}
	return out.Text, route, nil
}

func voiceBridgeRefusal(resp *http.Response) error {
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
	if resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s", voices.ErrUnavailable, msg)
	}
	return fmt.Errorf("%w: %s", voices.ErrVoice, msg)
}
