package voices

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/nickheyer/nebu/pkg/audio"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

const (
	// The gateway paths voices are made through
	speechPath        = "/v1/audio/speech"
	transcriptionPath = "/v1/audio/transcriptions"
	voicesPath        = "/v1/audio/voices"
	modelsPath        = "/v1/models"
	// What the gateway's model listing names a route's abilities
	capabilitySpeech        = "speech"
	capabilityTranscription = "transcription"
)

// Speaks and transcribes through the gateway's own paths, so a voice is made by the routes, limits and traces every
// other request has
type Gateway struct {
	// The gateway's in process client and the base it answers at
	Client *http.Client
	Base   string
}

// The first ready route with a capability, an error naming what to launch when there is none
func (g *Gateway) route(ctx context.Context, model, capability, what string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Base+modelsPath, nil)
	if err != nil {
		return "", err
	}
	resp, err := g.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var listed struct {
		Data []struct {
			ID           string   `json:"id"`
			Ready        bool     `json:"ready"`
			Capabilities []string `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		return "", err
	}
	var able []string
	for _, m := range listed.Data {
		if !slices.Contains(m.Capabilities, capability) {
			continue
		}
		if m.Ready && (model == "" || m.ID == model) {
			return m.ID, nil
		}
		able = append(able, m.ID)
	}
	switch {
	case model != "" && slices.Contains(able, model):
		return "", fmt.Errorf("%w: %s is not ready yet", ErrUnavailable, model)
	case model != "":
		return "", fmt.Errorf("%w: %s is no route that %s", ErrUnavailable, model, what)
	case len(able) > 0:
		return "", fmt.Errorf("%w: no route that %s is ready, %s is still starting", ErrUnavailable, what, strings.Join(able, ", "))
	}
	return "", fmt.Errorf("%w: no route %s, launch a model that does", ErrUnavailable, what)
}

// What the gateway said went wrong, in its own words
func refusal(resp *http.Response) error {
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
		return fmt.Errorf("%w: %s", ErrUnavailable, msg)
	}
	return fmt.Errorf("%w: %s", ErrVoice, msg)
}

// Names the header by which a request says whether the voice it is spoken in is kept for its caller's next one
const HoldHeader = "X-Nebu-Voice-Hold"

func (g *Gateway) Speak(ctx context.Context, model, text string, fields map[string]any) ([]byte, error) {
	route, err := g.route(ctx, model, capabilitySpeech, "speaks")
	if err != nil {
		return nil, err
	}
	body := map[string]any{}
	for k, v := range fields {
		body[k] = v
	}
	body["model"], body["input"], body["response_format"] = route, text, "wav"
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Base+speechPath, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	// A voice being designed is a new take every time it is asked for, and a voice being heard is itself: neither
	// speaks in, nor becomes, the voice the gateway holds for a caller that names none
	req.Header.Set(HoldHeader, "no")
	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, refusal(resp)
	}
	wav, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if !audio.IsWAV(wav) {
		return nil, fmt.Errorf("%w: %s answered %s where a WAV clip was asked for", ErrUnavailable, route, resp.Header.Get("Content-Type"))
	}
	return wav, nil
}

// The settings a ready route lists, from the gateway's voices path.
func (g *Gateway) Settings(ctx context.Context, model string) ([]*v1.Param, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Base+voicesPath+"?model="+url.QueryEscape(model), nil)
	if err != nil {
		return nil, false
	}
	resp, err := g.Client.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var listed struct {
		Settings []Setting `json:"settings"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&listed) != nil {
		return nil, false
	}
	return paramsOf(listed.Settings), true
}

// The gateway's default transcription route, empty when it names none.
func (g *Gateway) defaultTranscription(ctx context.Context) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.Base+voicesPath, nil)
	if err != nil {
		return ""
	}
	resp, err := g.Client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var listed struct {
		Defaults struct {
			Transcription string `json:"transcription"`
		} `json:"defaults"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&listed) != nil {
		return ""
	}
	return listed.Defaults.Transcription
}

func (g *Gateway) Transcribe(ctx context.Context, model, language string, wav []byte) (string, string, error) {
	// With no route named, the gateway's default is taken, not the first by name
	if model == "" {
		model = g.defaultTranscription(ctx)
	}
	route, err := g.route(ctx, model, capabilityTranscription, "transcribes")
	if err != nil {
		return "", "", err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", route)
	mw.WriteField("response_format", "json")
	if language != "" {
		mw.WriteField("language", language)
	}
	fw, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		return "", "", err
	}
	fw.Write(wav)
	mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.Base+transcriptionPath, &buf)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := g.Client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", refusal(resp)
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", "", fmt.Errorf("%w: %s answered no transcript: %v", ErrUnavailable, route, err)
	}
	return out.Text, route, nil
}
