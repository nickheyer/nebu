package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Native stable-diffusion.cpp paths
	sdcppPrefix       = "/sdcpp/"
	sdcppCapabilities = "/sdcpp/v1/capabilities"
	sdcppImageJob     = "/sdcpp/v1/img_gen"
	sdcppVideoJob     = "/sdcpp/v1/vid_gen"
	sdcppJobs         = "/sdcpp/v1/jobs/"
	// Job polling interval
	jobPoll = 500 * time.Millisecond
	// How long a cancelled job may keep running before the gateway reports it as stuck
	cancelWait = 2 * time.Minute
	// How long a finished video stays retrievable
	videoKeep = 24 * time.Hour
	// How long an unclaimed ghost video stays retrievable before automatic eviction
	ghostVideoKeep = 5 * time.Minute
	// The frame rate sd-server runs at when neither its launch, its model's recipe nor a request names one
	sdcppFPS = 16
	// The images sd-server makes for a request when neither its launch nor the request names a count
	sdcppImages = 1
	// The launch param holding the frame rate of a request that names none
	paramFPS = "fps"
	// The generation modes a stable-diffusion.cpp server lists
	modeImage = "img_gen"
	modeVideo = "vid_gen"
)

// Media request with OpenAI fields and native sampler settings
type mediaRequest struct {
	Model          string   `json:"model"`
	Prompt         string   `json:"prompt"`
	NegativePrompt string   `json:"negative_prompt"`
	N              int      `json:"n"`
	Size           string   `json:"size"`
	Width          int      `json:"width"`
	Height         int      `json:"height"`
	Steps          int      `json:"steps"`
	CfgScale       *float64 `json:"cfg_scale"`
	ImgCfgScale    *float64 `json:"img_cfg_scale"`
	Guidance       *float64 `json:"guidance"`
	FlowShift      *float64 `json:"flow_shift"`
	Eta            *float64 `json:"eta"`
	Seed           *int64   `json:"seed"`
	Sampler        string   `json:"sampler"`
	Scheduler      string   `json:"scheduler"`
	ClipSkip       *int     `json:"clip_skip"`
	Strength       *float64 `json:"strength"`
	// Input images for edits and video generation
	InitImage       string          `json:"init_image"`
	Image           json.RawMessage `json:"image"`
	MaskImage       string          `json:"mask_image"`
	Mask            string          `json:"mask"`
	RefImages       []string        `json:"ref_images"`
	ControlImage    string          `json:"control_image"`
	ControlStrength *float64        `json:"control_strength"`
	EndImage        string          `json:"end_image"`
	ControlFrames   []string        `json:"control_frames"`
	// Pictures, videos and sound named without saying what each is for, each put where the model takes it
	InputReference json.RawMessage `json:"input_reference"`
	// Videos the model works from, each a video file or the list of its frames, and the sound it works from. A
	// soundtrack named for a video stands in place of the video's own
	RefVideos      []json.RawMessage `json:"ref_videos"`
	RefAudios      []string          `json:"ref_audios"`
	RefVideoAudios []string          `json:"ref_video_audios"`
	// The files a form or input_reference named, and the videos and sound as the runtime takes them
	references     []reference
	refVideos      [][]string
	refVideoAudios []string
	refAudios      []string
	// Video shape
	Frames       int           `json:"frames"`
	VideoFrames  int           `json:"video_frames"`
	FPS          int           `json:"fps"`
	Seconds      clipLength    `json:"seconds"`
	HighNoise    *sampleParams `json:"high_noise"`
	MoeBoundary  *float64      `json:"moe_boundary"`
	VaceStrength *float64      `json:"vace_strength"`
	// Adapters and memory
	Lora           json.RawMessage `json:"lora"`
	Hires          json.RawMessage `json:"hires"`
	Slg            json.RawMessage `json:"slg"`
	VaeTiling      *bool           `json:"vae_tiling"`
	TemporalTiling *bool           `json:"temporal_tiling"`
	CacheMode      string          `json:"cache_mode"`
	CacheOption    string          `json:"cache_option"`
	// Output
	OutputFormat      string `json:"output_format"`
	OutputCompression *int   `json:"output_compression"`
	ResponseFormat    string `json:"response_format"`
	// Native schema fields that override the fields above
	SDCpp map[string]json.RawMessage `json:"sd_cpp"`
}

// A length in seconds, read from a number or from the text OpenAI's API writes one as
type clipLength float64

func (s *clipLength) UnmarshalJSON(raw []byte) error {
	text := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if text == "" || text == "null" {
		*s = 0
		return nil
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return fmt.Errorf("seconds must be a length in seconds, got %s", raw)
	}
	*s = clipLength(n)
	return nil
}

// Sampler settings for one stage, including the high-noise stage
type sampleParams struct {
	Steps     int      `json:"steps"`
	CfgScale  *float64 `json:"cfg_scale"`
	Guidance  *float64 `json:"guidance"`
	FlowShift *float64 `json:"flow_shift"`
	Sampler   string   `json:"sampler"`
	Scheduler string   `json:"scheduler"`
}

// Multipart fields and files by name
type form struct {
	fields   map[string][]string
	files    map[string][][]byte
	boundary string
	parts    []formPart
}

type formPart struct {
	name   string
	file   bool
	header textproto.MIMEHeader
	data   []byte
}

func (f *form) value(name string) string {
	if v := f.fields[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// Reads a multipart body into fields and files, refusing anything else
func parseForm(contentType string, body []byte) (*form, error) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, errors.New("not a multipart form")
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	out := &form{fields: map[string][]string{}, files: map[string][][]byte{}, boundary: params["boundary"]}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(part)
		part.Close()
		if err != nil {
			return nil, err
		}
		name, file := strings.TrimSuffix(part.FormName(), "[]"), part.FileName() != ""
		if file {
			out.files[name] = append(out.files[name], data)
		} else {
			out.fields[name] = append(out.fields[name], string(data))
		}
		out.parts = append(out.parts, formPart{name: name, file: file, header: part.Header, data: data})
	}
}

func (f *form) with(name, value string) ([]byte, string) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.SetBoundary(f.boundary)
	set := false
	for _, p := range f.parts {
		data := p.data
		if p.name == name && !p.file {
			data, set = []byte(value), true
		}
		w, _ := mw.CreatePart(p.header)
		w.Write(data)
	}
	if !set {
		mw.WriteField(name, value)
	}
	mw.Close()
	return buf.Bytes(), mw.FormDataContentType()
}

func RenameForm(contentType string, body []byte, model string) ([]byte, string, bool) {
	f, err := parseForm(contentType, body)
	if err != nil || f.value("model") == model {
		return body, contentType, false
	}
	out, ct := f.with("model", model)
	return out, ct, true
}

// Reads a media request from the multipart form parsed on arrival, or from the JSON body when there is none
func parseMedia(f *form, body []byte) (*mediaRequest, error) {
	req := &mediaRequest{}
	if f != nil {
		req.Model, req.Prompt, req.NegativePrompt, req.Size, req.OutputFormat, req.ResponseFormat = f.value("model"), f.value("prompt"), f.value("negative_prompt"), f.value("size"), f.value("output_format"), f.value("response_format")
		req.N, _ = strconv.Atoi(f.value("n"))
		req.Steps, _ = strconv.Atoi(f.value("steps"))
		req.Width, _ = strconv.Atoi(f.value("width"))
		req.Height, _ = strconv.Atoi(f.value("height"))
		req.Frames, _ = strconv.Atoi(f.value("frames"))
		req.VideoFrames, _ = strconv.Atoi(f.value("video_frames"))
		req.FPS, _ = strconv.Atoi(f.value("fps"))
		if rawSec := strings.TrimSpace(f.value("seconds")); rawSec != "" {
			if err := req.Seconds.UnmarshalJSON([]byte(rawSec)); err != nil {
				return nil, bad("%v", err)
			}
		}
		req.Sampler, req.Scheduler = f.value("sampler"), f.value("scheduler")
		req.CacheMode, req.CacheOption = f.value("cache_mode"), f.value("cache_option")
		for name, into := range map[string]**float64{
			"cfg_scale": &req.CfgScale, "img_cfg_scale": &req.ImgCfgScale,
			"guidance": &req.Guidance, "flow_shift": &req.FlowShift,
			"eta": &req.Eta, "strength": &req.Strength,
			"control_strength": &req.ControlStrength, "moe_boundary": &req.MoeBoundary,
			"vace_strength": &req.VaceStrength,
		} {
			if v, err := strconv.ParseFloat(f.value(name), 64); err == nil {
				*into = &v
			}
		}
		for name, into := range map[string]**bool{"vae_tiling": &req.VaeTiling, "temporal_tiling": &req.TemporalTiling} {
			if v, err := strconv.ParseBool(f.value(name)); err == nil {
				*into = &v
			}
		}
		if n, err := strconv.Atoi(f.value("clip_skip")); err == nil {
			req.ClipSkip = &n
		}
		if v, err := strconv.ParseInt(f.value("seed"), 10, 64); err == nil {
			req.Seed = &v
		}
		if n, err := strconv.Atoi(f.value("output_compression")); err == nil {
			req.OutputCompression = &n
		}
		if ends := f.files["end_image"]; len(ends) > 0 {
			req.EndImage = base64.StdEncoding.EncodeToString(ends[0])
		} else if end := f.value("end_image"); end != "" {
			req.EndImage = end
		}
		for i, img := range f.files["image"] {
			enc := base64.StdEncoding.EncodeToString(img)
			if i == 0 {
				req.InitImage = enc
			} else {
				req.RefImages = append(req.RefImages, enc)
			}
		}
		if masks := f.files["mask"]; len(masks) > 0 {
			req.MaskImage = base64.StdEncoding.EncodeToString(masks[0])
		}
		for _, p := range f.parts {
			if !p.file || p.name != "input_reference" {
				continue
			}
			kind, err := kindOf(p.header.Get("Content-Type"), p.data)
			if err != nil {
				return nil, bad("input_reference %s is %v", p.header.Get("Content-Disposition"), err)
			}
			req.references = append(req.references, reference{kind: kind, data: p.data})
		}
		return req, nil
	}
	if err := json.Unmarshal(body, req); err != nil {
		return nil, bad("%v", err)
	}
	refs, err := readReferences(req.InputReference)
	if err != nil {
		return nil, err
	}
	req.references = refs
	if len(req.Image) > 0 {
		var one string
		var many []string
		if json.Unmarshal(req.Image, &one) == nil {
			req.InitImage = firstOf(req.InitImage, one)
		} else if json.Unmarshal(req.Image, &many) == nil && len(many) > 0 {
			req.InitImage = firstOf(req.InitImage, many[0])
			req.RefImages = append(req.RefImages, many[1:]...)
		}
	}
	req.MaskImage = firstOf(req.MaskImage, req.Mask)
	return req, nil
}

// Reads dimensions from width and height fields or a WIDTHxHEIGHT size
func (m *mediaRequest) shape() (int, int, error) {
	w, h := m.Width, m.Height
	if m.Size != "" && (w == 0 || h == 0) {
		a, b, ok := strings.Cut(strings.ToLower(m.Size), "x")
		pw, err1 := strconv.Atoi(a)
		ph, err2 := strconv.Atoi(b)
		if !ok || err1 != nil || err2 != nil {
			return 0, 0, bad("size must be WIDTHxHEIGHT, got %q", m.Size)
		}
		w, h = pw, ph
	}
	if w < 0 || h < 0 {
		return 0, 0, bad("width and height cannot be negative, got %dx%d", w, h)
	}
	return w, h, nil
}

// Maps explicit request settings to native fields, preserving server defaults
func sampling(steps int, cfg, img, guidance, flow, eta *float64, sampler, scheduler string, slg json.RawMessage) map[string]any {
	out := map[string]any{}
	if steps > 0 {
		out["sample_steps"] = steps
	}
	if sampler != "" {
		out["sample_method"] = sampler
	}
	if scheduler != "" {
		out["scheduler"] = scheduler
	}
	if flow != nil {
		out["flow_shift"] = *flow
	}
	if eta != nil {
		out["eta"] = *eta
	}
	g := map[string]any{}
	if cfg != nil {
		g["txt_cfg"] = *cfg
	}
	if img != nil {
		g["img_cfg"] = *img
	}
	if guidance != nil {
		g["distilled_guidance"] = *guidance
	}
	if len(slg) > 0 {
		g["slg"] = slg
	}
	if len(g) > 0 {
		out["guidance"] = g
	}
	return out
}

// The fields image and video jobs share
func (m *mediaRequest) common(job map[string]any) {
	if m.Seed != nil {
		job["seed"] = *m.Seed
	}
	if m.ClipSkip != nil {
		job["clip_skip"] = *m.ClipSkip
	}
	if m.Strength != nil {
		job["strength"] = *m.Strength
	}
	if m.InitImage != "" {
		job["init_image"] = m.InitImage
	}
	if s := sampling(m.Steps, m.CfgScale, m.ImgCfgScale, m.Guidance, m.FlowShift, m.Eta, m.Sampler, m.Scheduler, m.Slg); len(s) > 0 {
		job["sample_params"] = s
	}
	if len(m.Lora) > 0 {
		job["lora"] = m.Lora
	}
	if m.CacheMode != "" {
		job["cache_mode"] = m.CacheMode
		job["cache_option"] = m.CacheOption
	}
	if m.OutputFormat != "" {
		job["output_format"] = m.OutputFormat
	}
	if m.OutputCompression != nil {
		job["output_compression"] = *m.OutputCompression
	}
}

// Builds the native image job body
func (m *mediaRequest) imageJob() (map[string]any, error) {
	if strings.TrimSpace(m.Prompt) == "" {
		return nil, bad("prompt is required")
	}
	if m.ResponseFormat != "" && m.ResponseFormat != "b64_json" {
		return nil, bad("response_format %q is not offered, images come back as b64_json", m.ResponseFormat)
	}
	w, h, err := m.shape()
	if err != nil {
		return nil, err
	}
	job := m.job(w, h)
	if m.N > 0 {
		job["batch_count"] = m.N
	}
	m.common(job)
	if m.MaskImage != "" {
		job["mask_image"] = m.MaskImage
	}
	if len(m.RefImages) > 0 {
		job["ref_images"] = m.RefImages
	}
	if m.ControlImage != "" {
		job["control_image"] = m.ControlImage
	}
	if m.ControlStrength != nil {
		job["control_strength"] = *m.ControlStrength
	}
	if len(m.Hires) > 0 {
		job["hires"] = m.Hires
	}
	if m.VaeTiling != nil {
		job["vae_tiling_params"] = map[string]any{"enabled": *m.VaeTiling}
	}
	for k, v := range m.SDCpp {
		job[k] = v
	}
	return job, nil
}

// Calculates frames from a count, or from a duration at the request's frame rate or, when it names none, the rate the
// runtime plays at. The count goes as asked, the runtime fitting it to what its model takes, and a request naming
// neither a count nor a duration asks for no frame count
func (m *mediaRequest) frames(rate int) (int, int) {
	fps := m.FPS
	frames := m.Frames
	if frames == 0 {
		frames = m.VideoFrames
	}
	if frames == 0 && m.Seconds > 0 {
		if fps > 0 {
			rate = fps
		}
		frames = int(math.Round(float64(m.Seconds) * float64(rate)))
	}
	return frames, fps
}

// The job a prompt opens, with only the settings the request names: one it leaves out stays what the runtime's launch set
func (m *mediaRequest) job(w, h int) map[string]any {
	job := map[string]any{"prompt": m.Prompt}
	if m.NegativePrompt != "" {
		job["negative_prompt"] = m.NegativePrompt
	}
	if w > 0 {
		job["width"] = w
	}
	if h > 0 {
		job["height"] = h
	}
	return job
}

// Builds the native video job body, a duration counted in frames at rate when the request names no frame rate
func (m *mediaRequest) videoJob(rate int) (map[string]any, error) {
	if strings.TrimSpace(m.Prompt) == "" {
		return nil, bad("prompt is required")
	}
	w, h, err := m.shape()
	if err != nil {
		return nil, err
	}
	job := m.job(w, h)
	frames, fps := m.frames(rate)
	if frames > 0 {
		job["video_frames"] = frames
	}
	if fps > 0 {
		job["fps"] = fps
	}
	m.common(job)
	if m.EndImage != "" {
		job["end_image"] = m.EndImage
	}
	if len(m.ControlFrames) > 0 {
		job["control_frames"] = m.ControlFrames
	}
	if len(m.RefImages) > 0 {
		job["ref_images"] = m.RefImages
	}
	if len(m.refVideos) > 0 {
		job["ref_videos"] = m.refVideos
	}
	if len(m.refVideoAudios) > 0 {
		job["ref_video_audios"] = m.refVideoAudios
	}
	if len(m.refAudios) > 0 {
		job["ref_audios"] = m.refAudios
	}
	if m.MoeBoundary != nil {
		job["moe_boundary"] = *m.MoeBoundary
	}
	if m.VaceStrength != nil {
		job["vace_strength"] = *m.VaceStrength
	}
	if hn := m.HighNoise; hn != nil {
		if s := sampling(hn.Steps, hn.CfgScale, nil, hn.Guidance, hn.FlowShift, nil, hn.Sampler, hn.Scheduler, nil); len(s) > 0 {
			job["high_noise_sample_params"] = s
		}
	}
	if m.VaeTiling != nil || m.TemporalTiling != nil {
		tiling := map[string]any{}
		if m.VaeTiling != nil {
			tiling["enabled"] = *m.VaeTiling
		}
		if m.TemporalTiling != nil {
			tiling["temporal_tiling"] = *m.TemporalTiling
			if m.VaeTiling == nil {
				tiling["enabled"] = *m.TemporalTiling
			}
		}
		job["vae_tiling_params"] = tiling
	}
	for k, v := range m.SDCpp {
		job[k] = v
	}
	return job, nil
}

// Native job status
type sdJob struct {
	ID     string          `json:"id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// Whether the job is terminal
func (j *sdJob) done() bool {
	return j.Status == "completed" || j.Status == "failed" || j.Status == "cancelled"
}

// Error message for a failed or cancelled job
func (j *sdJob) failure() string {
	if j.Error != nil && j.Error.Message != "" {
		return j.Error.Message
	}
	return "job " + j.Status
}

// Calls a native path on an endpoint over the pooled HTTP transport, answering the status and body
func (g *Gateway) native(ctx context.Context, method string, ep datalayer.Endpoint, path string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+ep.Address().String()+path, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.transport(datalayer.AppProtocolHTTP, 0, idleUncapped).RoundTrip(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

// Submits a job down the decision's endpoints, refusals passing it on, and answers it as accepted
func (x *exchange) submit(ctx context.Context, path string, job map[string]any) (*sdJob, error) {
	body, err := json.Marshal(job)
	if err != nil {
		return nil, err
	}
	x.sent = body
	out := &upstream{method: http.MethodPost, path: path, body: body, header: x.runtimeHeaders()}
	resp, ep, err := x.attempt(ctx, out, x.dec.Endpoints)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if err := x.received(ctx, resp, ep); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return nil, chat.Refusal(sdcppErrors{}, resp.StatusCode, resp.Header, raw)
	}
	var accepted sdJob
	if err := json.Unmarshal(raw, &accepted); err != nil || accepted.ID == "" {
		return nil, fmt.Errorf("the runtime accepted the job without naming it: %s", strings.TrimSpace(string(raw)))
	}
	return &accepted, nil
}

// Polls until the job ends, calling started when it leaves the queue and cancelling it when the caller goes
func (g *Gateway) await(ctx context.Context, ep datalayer.Endpoint, id string, started func()) (*sdJob, error) {
	begun := false
	for {
		status, raw, err := g.native(ctx, http.MethodGet, ep, sdcppJobs+id, nil)
		if err != nil {
			if ctx.Err() != nil {
				return nil, g.abandon(ctx, ep, id)
			}
			return nil, err
		}
		if status == http.StatusGone || status == http.StatusNotFound {
			return nil, fmt.Errorf("the runtime forgot job %s before it was read", id)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("job %s answered %d: %s", id, status, strings.TrimSpace(string(raw)))
		}
		var job sdJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return nil, fmt.Errorf("job %s: %w", id, err)
		}
		if !begun && job.Status != "queued" {
			begun = true
			started()
		}
		if job.done() {
			return &job, nil
		}
		select {
		case <-ctx.Done():
			return nil, g.abandon(ctx, ep, id)
		case <-time.After(jobPoll):
		}
	}
}

// A job the caller left before it ended, with the runtime's answer to the cancel that followed
type abandoned struct {
	cause error
	stop  error
}

func (e *abandoned) Error() string {
	why := "the request was cancelled before the job finished"
	if errors.Is(e.cause, context.DeadlineExceeded) {
		why = "the job ran past the route's request timeout"
	}
	if e.stop != nil {
		return why + ", and the runtime kept generating: " + e.stop.Error()
	}
	return why
}

func (e *abandoned) Unwrap() error { return e.cause }

// Cancels the job after the caller's context ends and reports whether the runtime stopped it
func (g *Gateway) abandon(ctx context.Context, ep datalayer.Endpoint, id string) error {
	left := &abandoned{cause: ctx.Err(), stop: g.cancelJob(ep, id)}
	if left.stop != nil && !ghostly(ctx) {
		g.log.Warn("gateway cancel job", "job", id, "err", left.stop)
	}
	return left
}

// Cancels the job on its own timeout and waits until the runtime reports it ended
func (g *Gateway) cancelJob(ep datalayer.Endpoint, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), cancelWait)
	defer cancel()
	status, raw, err := g.native(ctx, http.MethodPost, ep, sdcppJobs+id+"/cancel", nil)
	if err != nil {
		return fmt.Errorf("cancelling job %s: %w", id, err)
	}
	switch status {
	case http.StatusOK, http.StatusAccepted:
	case http.StatusNotFound, http.StatusGone:
		return nil
	default:
		message := sdcppErrorMessage(raw)
		return fmt.Errorf("the runtime refused to cancel job %s (%d): %s", id, status, firstOf(message, strings.TrimSpace(string(raw))))
	}
	last := "generating"
	for {
		status, raw, err := g.native(ctx, http.MethodGet, ep, sdcppJobs+id, nil)
		switch {
		case ctx.Err() != nil:
			return fmt.Errorf("job %s was still %s %s after the runtime accepted the cancel", id, last, cancelWait)
		case err != nil:
			return fmt.Errorf("job %s after cancel: %w", id, err)
		case status == http.StatusNotFound || status == http.StatusGone:
			return nil
		case status != http.StatusOK:
			return fmt.Errorf("job %s answered %d after cancel: %s", id, status, strings.TrimSpace(string(raw)))
		}
		var job sdJob
		if err := json.Unmarshal(raw, &job); err != nil {
			return fmt.Errorf("job %s after cancel: %w", id, err)
		}
		if job.done() {
			return nil
		}
		last = job.Status
		select {
		case <-ctx.Done():
		case <-time.After(jobPoll):
		}
	}
}

// Reads an error message from a stable-diffusion.cpp answer, checking both OpenAI and flat error shapes
func sdcppErrorMessage(body []byte) string {
	if m := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(body); m != "" {
		return m
	}
	return chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OLLAMA).ErrorMessage(body)
}

type sdcppErrors struct{ chat.Runtime }

func (sdcppErrors) ErrorMessage(body []byte) string { return sdcppErrorMessage(body) }

// Whether a non-sdcpp pool can accept OpenAI image or video requests directly over passthrough
func (x *exchange) passesMedia() bool {
	inv := x.route.GetStatus().GetInventory()
	if inv.GetMedia() != nil {
		return true
	}
	mods := inv.GetModalities()
	want := "image"
	if x.kind == chat.Video {
		want = "video"
	}
	if x.pool.Runtime == "" || x.pool.Runtime == "relay" {
		return len(mods) == 0 || slices.Contains(mods, want)
	}
	return slices.Contains(mods, want) && !slices.Contains(mods, "text")
}

// Generates images or starts a video on the decision's endpoint, the job holding the endpoint until it ends
func (x *exchange) media(ctx context.Context) {
	if x.upstream != v1.ApiFlavor_API_FLAVOR_SDCPP {
		if x.passesMedia() {
			x.passthrough(ctx, nil)
			return
		}
		x.refuse(chat.Failure{Status: http.StatusBadRequest, Code: chat.CodeInvalidRequest, Message: "model " + x.model + " is a language model and generates no images or video"})
		return
	}
	req, err := parseMedia(x.form, x.body)
	if err != nil {
		x.fail(err)
		return
	}
	instance := x.dec.Endpoints[0].Labels()[datalayer.LabelInstance]
	modes := x.g.routeModes(x.route, instance)
	if x.kind == chat.Video {
		if !slices.Contains(modes, modeVideo) {
			x.refuse(chat.Failure{Status: http.StatusBadRequest, Code: chat.CodeInvalidRequest, Message: "model " + x.model + " generates images, not video: send it to " + chat.OpenAIImages})
			return
		}
		takes := x.g.routeInputs(x.route, instance, modeVideo)
		if err := req.place(req.references, takes, true, x.model); err != nil {
			x.fail(err)
			return
		}
		if err := req.readClips(ctx, takes); err != nil {
			x.fail(err)
			return
		}
		x.startVideo(ctx, req)
		return
	}
	if !slices.Contains(modes, modeImage) {
		x.refuse(chat.Failure{Status: http.StatusBadRequest, Code: chat.CodeInvalidRequest, Message: "model " + x.model + " generates video, not images: send it to " + chat.OpenAIVideos})
		return
	}
	if err := req.place(req.references, x.g.routeInputs(x.route, instance, modeImage), false, x.model); err != nil {
		x.fail(err)
		return
	}
	x.image(ctx, req)
}

// Answers the media failure, runtime refusals by their status and the rest as upstream failures
func (x *exchange) mediaError(err error) {
	x.resp.Err = err
	if refusal, ok := errors.AsType[*chat.Failure](err); ok {
		x.t.Error = refusal.Message
		x.refuse(upstreamFailure(x.model, &chat.Failure{Status: refusal.Status, Code: chat.CodeUpstream, Message: "upstream: " + refusal.Message, RetryAfter: refusal.RetryAfter}))
		return
	}
	x.refuse(upstreamFailure(x.model, err))
}

// Returns generated images within the request's timeout
func (x *exchange) image(ctx context.Context, req *mediaRequest) {
	job, err := req.imageJob()
	if err != nil {
		x.fail(err)
		return
	}
	accepted, err := x.submit(ctx, sdcppImageJob, job)
	if err != nil {
		x.mediaError(err)
		return
	}
	done, err := x.g.await(ctx, x.served, accepted.ID, func() { x.resp.FirstTokenAt = x.g.clock.Now(); x.t.FirstTokenAt = timestamppb.New(x.resp.FirstTokenAt) })
	if err != nil {
		if left, ok := errors.AsType[*abandoned](err); ok && errors.Is(err, context.Canceled) {
			x.t.Error, x.t.Stop, x.resp.Err = left.Error(), "cancelled", err
			return
		}
		x.mediaError(err)
		return
	}
	if done.Status != "completed" {
		x.t.Stop = done.Status
		x.mediaError(&chat.Failure{Status: http.StatusBadGateway, Message: done.failure()})
		return
	}
	var result struct {
		OutputFormat string `json:"output_format"`
		Images       []struct {
			Index   int    `json:"index"`
			B64JSON string `json:"b64_json"`
		} `json:"images"`
	}
	if err := json.Unmarshal(done.Result, &result); err != nil || len(result.Images) == 0 {
		x.mediaError(&chat.Failure{Status: http.StatusBadGateway, Message: "runtime returned no images"})
		return
	}
	data := make([]map[string]any, 0, len(result.Images))
	for _, img := range result.Images {
		data = append(data, map[string]any{"index": img.Index, "b64_json": img.B64JSON})
	}
	width, height, _ := req.shape()
	answer := map[string]any{"created": time.Now().Unix(), "model": x.model, "output_format": result.OutputFormat, "data": data}
	if width > 0 && height > 0 {
		answer["size"] = fmt.Sprintf("%dx%d", width, height)
	}
	if req.Seed != nil {
		answer["seed"] = *req.Seed
	}
	x.t.Stop = "stop"
	summary, _ := json.Marshal(map[string]any{"images": len(data), "output_format": result.OutputFormat, "size": answer["size"]})
	x.t.Response = string(summary)
	chat.WriteJSON(x.w, http.StatusOK, answer)
}

// A video job, its state and its output
type video struct {
	mu         sync.Mutex
	id         string
	owner      string
	model      string
	trace      string
	prompt     string
	status     string
	progress   *int
	created    time.Time
	completed  time.Time
	width      int
	height     int
	frames     int
	fps        int
	format     string
	mime       string
	frameCount int
	fpsOut     int
	failure    *videoFailure
	data       []byte
	cancel     context.CancelFunc
	// Whether the job stays out of listings and keeps no trace
	ghost bool
}

type videoFailure struct{ code, message string }

// The video as the API answers it
func (v *video) object() map[string]any {
	v.mu.Lock()
	defer v.mu.Unlock()
	keep := videoKeep
	if v.ghost {
		keep = ghostVideoKeep
	}
	out := map[string]any{
		"id":            v.id,
		"object":        "video",
		"model":         v.model,
		"status":        v.status,
		"progress":      v.progress,
		"created_at":    v.created.Unix(),
		"expires_at":    v.created.Add(keep).Unix(),
		"output_format": v.format,
		"mime_type":     v.mime,
		"error":         nil,
		"completed_at":  nil,
	}
	if !v.ghost {
		out["prompt"] = v.prompt
		out["trace"] = v.trace
	}
	if v.width > 0 && v.height > 0 {
		out["size"] = fmt.Sprintf("%dx%d", v.width, v.height)
	}
	frames, fps := v.frames, v.fps
	if v.frameCount > 0 {
		frames = v.frameCount
	}
	if v.fpsOut > 0 {
		fps = v.fpsOut
	}
	if frames > 0 {
		out["frames"] = frames
	}
	if fps > 0 {
		out["fps"] = fps
	}
	if frames > 0 && fps > 0 {
		out["seconds"] = math.Round(float64(frames)/float64(fps)*100) / 100
	}
	if !v.completed.IsZero() {
		out["completed_at"] = v.completed.Unix()
	}
	if v.failure != nil {
		out["error"] = map[string]any{"code": v.failure.code, "message": v.failure.message}
	}
	if len(v.data) > 0 {
		out["bytes"] = len(v.data)
	}
	return out
}

// Videos by id, each kept until it is deleted or a day old
type videoStore struct {
	mu   sync.Mutex
	byID map[string]*video
}

func newVideoStore() *videoStore { return &videoStore{byID: map[string]*video{}} }

func (s *videoStore) add(v *video) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[v.id] = v
	s.pruneLocked()
}

// The video of an id the viewer may reach
func (s *videoStore) get(id string, viewer Viewer) (*video, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	v, ok := s.byID[id]
	if !ok || !viewer.sees(v.owner) {
		return nil, false
	}
	return v, true
}

func (s *videoStore) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
}

// The viewer's videos newest first, ghost jobs left out
func (s *videoStore) list(viewer Viewer) []*video {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	out := make([]*video, 0, len(s.byID))
	for _, v := range s.byID {
		if !v.ghost && viewer.sees(v.owner) {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].created.After(out[j].created) })
	return out
}

// Evicts finished videos kept past their retention window
func (s *videoStore) pruneLocked() {
	for id, v := range s.byID {
		v.mu.Lock()
		keep := videoKeep
		if v.ghost {
			keep = ghostVideoKeep
		}
		old := (v.status == "completed" || v.status == "failed") && time.Since(v.created) > keep
		v.mu.Unlock()
		if old {
			delete(s.byID, id)
		}
	}
}

func videoMime(format string) string {
	switch strings.ToLower(format) {
	case "webp":
		return "image/webp"
	case "avi":
		return "video/x-msvideo"
	case "mp4":
		return "video/mp4"
	}
	return "video/webm"
}

// Starts a video job, answers it as accepted and follows it in the background, the request ending with the job
func (x *exchange) startVideo(ctx context.Context, req *mediaRequest) {
	rate := x.frameRate()
	job, err := req.videoJob(rate)
	if err != nil {
		x.fail(err)
		return
	}
	jctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	if d := x.policy.GetRequestTimeoutMs(); d > 0 {
		jctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), time.Duration(d)*time.Millisecond)
	}
	accepted, err := x.submit(jctx, sdcppVideoJob, job)
	if err != nil {
		cancel()
		x.mediaError(err)
		return
	}
	width, height, _ := req.shape()
	frames, fps := req.frames(rate)
	format := firstOf(req.OutputFormat, "webm")
	trace := x.t.GetId()
	prompt := req.Prompt
	if x.modes.ghost {
		trace = ""
		prompt = ""
	}
	v := &video{id: "video_" + db.NewID(), owner: x.who.owner, model: x.model, trace: trace, prompt: prompt, status: "queued", created: time.Now(), width: width, height: height, frames: frames, fps: fps, format: format, mime: videoMime(format), cancel: cancel, ghost: x.modes.ghost}
	x.g.videos.add(v)
	x.detached = true
	chat.WriteJSON(x.w, http.StatusAccepted, v.object())
	go x.followVideo(jctx, cancel, v, accepted.ID)
}

// The frame rate the endpoint taking the request plays at when the request names none
func (x *exchange) frameRate() int {
	return x.g.frameRateFor(x.route, x.dec.Endpoints[0].Labels()[datalayer.LabelInstance])
}

// The frame rate a route or instance plays at when a request names none: the one its server lists, else its launch param, else sd-server's own
func (g *Gateway) frameRateFor(rt *v1.Route, instance string) int {
	if rate := g.routeMediaDefaults(rt, instance, modeVideo)["fps"]; rate > 0 {
		return rate
	}
	if instance != "" {
		if rate, err := strconv.Atoi(g.instances.Param(instance, paramFPS)); err == nil && rate > 0 {
			return rate
		}
	}
	return sdcppFPS
}

// Tracks a video job and keeps its output, completing the request and its trace once it ends
func (x *exchange) followVideo(ctx context.Context, cancel context.CancelFunc, v *video, jobID string) {
	defer cancel()
	defer x.finish()
	defer x.complete(ctx)
	t := x.t
	done, err := x.g.await(ctx, x.served, jobID, func() {
		v.mu.Lock()
		v.status = "in_progress"
		v.mu.Unlock()
		x.resp.FirstTokenAt = x.g.clock.Now()
		t.FirstTokenAt = timestamppb.New(x.resp.FirstTokenAt)
	})
	v.mu.Lock()
	defer v.mu.Unlock()
	v.completed = time.Now()
	fail := func(code, message string) {
		v.status, v.failure = "failed", &videoFailure{code, message}
		t.Error, t.Stop, x.w.status = message, "failed", http.StatusBadGateway
		x.resp.Err = errors.New(message)
	}
	if err != nil {
		fail(chat.CodeUpstream, err.Error())
		return
	}
	if done.Status != "completed" {
		fail(done.Status, done.failure())
		return
	}
	var result struct {
		OutputFormat string `json:"output_format"`
		MimeType     string `json:"mime_type"`
		FPS          int    `json:"fps"`
		FrameCount   int    `json:"frame_count"`
		B64JSON      string `json:"b64_json"`
	}
	if err := json.Unmarshal(done.Result, &result); err != nil {
		fail(chat.CodeUpstream, "the runtime finished the job with a result that could not be read: "+err.Error())
		return
	}
	if result.B64JSON == "" {
		fail(chat.CodeUpstream, "the runtime finished the job without a video")
		return
	}
	data, err := base64.StdEncoding.DecodeString(result.B64JSON)
	if err != nil {
		fail(chat.CodeUpstream, "the video's bytes could not be decoded: "+err.Error())
		return
	}
	v.status, v.data, v.format, v.mime, v.fpsOut, v.frameCount = "completed", data, firstOf(result.OutputFormat, v.format), firstOf(result.MimeType, videoMime(result.OutputFormat), v.mime), result.FPS, result.FrameCount
	progress := 100
	v.progress = &progress
	t.Stop, x.w.status = "stop", http.StatusOK
	summary, _ := json.Marshal(map[string]any{"video": v.id, "output_format": v.format, "frames": v.frameCount, "fps": v.fpsOut, "bytes": len(data)})
	t.Response = string(summary)
}

// Lists the caller's videos with GET and starts one with POST
func (g *Gateway) videoRoot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		g.serve(w, r)
	case http.MethodGet:
		list := g.videos.list(viewerOf(identityOf(r)))
		data := make([]map[string]any, 0, len(list))
		for _, v := range list {
			data = append(data, v.object())
		}
		chat.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	default:
		chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI).Error(w, chat.Failure{Status: http.StatusMethodNotAllowed, Code: chat.CodeInvalidRequest, Message: "use GET to list videos or POST to create one"})
	}
}

// The viewer a request's identity makes, admins and open gateways seeing every account's jobs
func viewerOf(id identity) Viewer { return Viewer{Owner: id.owner, All: id.admin} }

// Answers one video's status, content or deletion, reaching the member running a forwarded job
func (g *Gateway) video(w http.ResponseWriter, r *http.Request) {
	client := chat.ClientOf(v1.ApiFlavor_API_FLAVOR_OPENAI)
	viewer := viewerOf(identityOf(r))
	id, sub, _ := strings.Cut(strings.Trim(strings.TrimPrefix(r.URL.Path, chat.OpenAIVideos), "/"), "/")
	v, ok := g.videos.get(id, viewer)
	if !ok {
		if node, forwarded := g.jobs.node(id, viewer); forwarded {
			g.forwardVideo(w, r, client, id, node)
			return
		}
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: "video " + id + " not found. Finished videos are kept for one day"})
		return
	}
	switch {
	case r.Method == http.MethodDelete && sub == "":
		v.cancel()
		v.mu.Lock()
		v.prompt, v.data = "", nil
		v.mu.Unlock()
		g.videos.remove(id)
		chat.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "object": "video", "deleted": true})
	case r.Method == http.MethodGet && sub == "":
		chat.WriteJSON(w, http.StatusOK, v.object())
	case r.Method == http.MethodGet && sub == "content":
		v.mu.Lock()
		status, data, mimeType, format, failed, ghost := v.status, v.data, v.mime, v.format, v.failure, v.ghost
		if ghost && (status == "completed" || status == "failed") {
			v.prompt, v.data = "", nil
		}
		v.mu.Unlock()
		if ghost && (status == "completed" || status == "failed") {
			g.videos.remove(id)
		}
		switch status {
		case "completed":
			w.Header().Set("Content-Type", mimeType)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Content-Disposition", `inline; filename="`+id+"."+format+`"`)
			w.WriteHeader(http.StatusOK)
			w.Write(data)
		case "failed":
			client.Error(w, chat.Failure{Status: http.StatusBadGateway, Code: failed.code, Message: "video " + id + " failed: " + failed.message})
		default:
			w.Header().Set("Retry-After", strconv.Itoa(int(seconds(g.cfg.Retry.Unavailable)/time.Second)))
			chat.WriteJSON(w, http.StatusAccepted, v.object())
		}
	default:
		client.Error(w, chat.Failure{Status: http.StatusNotFound, Code: chat.CodeNotFound, Message: "no such video endpoint"})
	}
}

// Collects what the video handler answers, for a caller in this process
type videoAnswer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (a *videoAnswer) Header() http.Header { return a.header }
func (a *videoAnswer) WriteHeader(status int) {
	a.status = status
	if n, err := strconv.Atoi(a.header.Get("Content-Length")); err == nil && n > 0 {
		a.body.Grow(n)
	}
}
func (a *videoAnswer) Write(p []byte) (int, error) { return a.body.Write(p) }

// A finished video's bytes as the caller the headers name may read them, through the handler a download takes, so
// the credential, the owner and a video made on another member are settled the way they are for a download. It lets
// the daemon keep a video in a conversation without its bytes going to the browser and back
func (g *Gateway) VideoContent(ctx context.Context, header http.Header, id string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chat.OpenAIVideos+"/"+url.PathEscape(id)+"/content", nil)
	if err != nil {
		return nil, err
	}
	req.Header = header.Clone()
	answer := &videoAnswer{header: http.Header{}, status: http.StatusOK}
	g.auth(g.video)(answer, req)
	if answer.status != http.StatusOK {
		message := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(answer.body.Bytes())
		return nil, fmt.Errorf("video %s is not there to keep (%d): %s", id, answer.status, firstOf(message, strings.TrimSpace(answer.body.String()), http.StatusText(answer.status)))
	}
	if answer.body.Len() == 0 {
		return nil, fmt.Errorf("video %s has no bytes", id)
	}
	return answer.body.Bytes(), nil
}
