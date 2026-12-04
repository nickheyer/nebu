package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/internal/voices"
	"github.com/nickheyer/nebu/pkg/audio"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/requestcontrol"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Segments made and not yet written. The first is always made alone, since a runtime that batches finishes a
	// batch together and the first sentence would wait for the ones after it. Two then outrun playback on anything
	// faster than speech, and a third bought nothing where it was measured
	speechAhead = 2
	// The most of a WAV file kept until it is whole, in bytes, about five and a half minutes at 24 kHz
	maxWholeWAV = 16 << 20
	// The rate a speech endpoint is taken to answer in when neither its answer nor its runtime says
	defaultSpeechRate = 24000

	formatPCM = "pcm"
	formatWAV = "wav"
	formatMP3 = "mp3"
	streamSSE = "sse"
	// The widest segment a text is cut into, about fifteen seconds of speech, which is where a model's own tools cut
	segmentWidth = 240

	// The headers an audio answer names its samples in
	headerSampleRate = "X-Audio-Sample-Rate"
	headerChannels   = "X-Audio-Channels"
	headerDuration   = "X-Audio-Duration-Seconds"
)

// Instances that speak, which a reader may leave out.
type speechInstances interface {
	// Nil for an instance this node does not run or one that does not speak.
	Speech(instanceID string) *runtimes.SpeechTraits
}

// A speech request as it was sent, every member kept so that what the gateway does not read still reaches the runtime
type speechRequest struct {
	fields map[string]json.RawMessage
}

func parseSpeech(body []byte) (*speechRequest, error) {
	r := &speechRequest{}
	if err := json.Unmarshal(body, &r.fields); err != nil || r.fields == nil {
		return nil, bad("a speech request is a JSON object")
	}
	return r, nil
}

func (r *speechRequest) has(name string) bool {
	v, ok := r.fields[name]
	return ok && !bytes.Equal(bytes.TrimSpace(v), []byte("null"))
}

// A member that is a string, empty for one that is absent or anything else
func (r *speechRequest) str(name string) string {
	var s string
	if json.Unmarshal(r.fields[name], &s) != nil {
		return ""
	}
	return s
}

func (r *speechRequest) set(name string, value any) {
	raw, err := json.Marshal(value)
	if err == nil {
		r.fields[name] = raw
	}
}

func (r *speechRequest) drop(names ...string) {
	for _, n := range names {
		delete(r.fields, n)
	}
}

func (r *speechRequest) clone() *speechRequest { return &speechRequest{fields: maps.Clone(r.fields)} }

func (r *speechRequest) bytes() []byte {
	raw, _ := json.Marshal(r.fields)
	return raw
}

// The voice a request names, by a string or by an object holding an id
func (r *speechRequest) voice() string {
	if s := r.str("voice"); s != "" {
		return strings.TrimSpace(s)
	}
	var byID struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(r.fields["voice"], &byID) == nil {
		return strings.TrimSpace(byID.ID)
	}
	return ""
}

// The sample rate an answer names for bare samples, zero for none: in vLLM-Omni's header, SGLang-Omni's, or
// llama.cpp's content type.
func answeredRate(h http.Header) int {
	for _, name := range []string{headerSampleRate, "X-Sample-Rate"} {
		if n, err := strconv.Atoi(strings.TrimSpace(h.Get(name))); err == nil && n > 0 {
			return n
		}
	}
	if _, params, err := mime.ParseMediaType(h.Get("Content-Type")); err == nil {
		if n, err := strconv.Atoi(params["rate"]); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// The format asked for, OpenAI's default when none is
func (r *speechRequest) format() string {
	if f := strings.ToLower(strings.TrimSpace(r.str("response_format"))); f != "" {
		return f
	}
	return "mp3"
}

// Whether the client asked to have the answer as it is made, by either of the members that say so
func (r *speechRequest) streamed() bool {
	var on bool
	return r.has("stream_format") || json.Unmarshal(r.fields["stream"], &on) == nil && on
}

// Whether the client asked for the answer as events
func (r *speechRequest) events() bool {
	return strings.EqualFold(strings.TrimSpace(r.str("stream_format")), streamSSE)
}

// A body with every clip written as its size, which is how a trace keeps a speech request
func withoutClips(body []byte) []byte {
	if !bytes.Contains(body, []byte(`"ref_audio"`)) {
		return body
	}
	r, err := parseSpeech(body)
	if err != nil {
		return body
	}
	clip := r.str("ref_audio")
	data, mediaType, ok := audio.ParseDataURL(clip)
	if !ok {
		return body
	}
	r.set("ref_audio", fmt.Sprintf("(%s, %d bytes)", mediaType, len(data)))
	return r.bytes()
}

// Writes the voice a speech request names into the request itself: its clip and what the clip says, its design, its
// language and its model's settings, each only where the request sets none of its own. This runs where the request
// entered, before it is decided or forwarded, since that is where the caller's voices are. A voice nebu does not hold
// stays in the request as the runtime's own name for one
func (x *exchange) speechVoice(ctx context.Context) error {
	r, err := parseSpeech(x.body)
	if err != nil || x.who.peer {
		return nil
	}
	defaults := x.g.voiceDefaults()
	// The route the request is bound for, a voice made for one route naming it where the request names none
	side := func(v *v1.Voice) *speechSide {
		return x.g.sideOf(firstOf(x.model, r.str("model"), v.GetModel(), x.g.DefaultSpeechRoute()))
	}
	own := func(s *speechSide) []*v1.ModelVoice { return x.g.own(s, time.Now().Add(speechSaidWait), false) }
	ref := r.voice()
	// A request with no voice and no clip is spoken in the default voice. Instructions describe a voice only to a
	// model that speaks from a clip, and are a style to any other
	fallback := ref == "" && !r.has("ref_audio") && defaults.GetVoice() != "" && (!r.has("instructions") || !side(nil).traits.Reference)
	if fallback {
		ref = defaults.GetVoice()
	}
	changed := false
	if ref != "" && x.g.voices != nil {
		got, err := x.g.voices.Resolve(ctx, x.who.account, ref)
		// A name nobody holds, on a route with no voice of that name, is spoken in the default voice: OpenAI clients
		// must name a voice, and most name one of OpenAI's
		if d := defaults.GetVoice(); errors.Is(err, voices.ErrUnknownVoice) && d != "" && d != ref {
			if s := side(nil); !s.traits.AnyVoice && !lists(own(s), ref) {
				if got, err = x.g.voices.Resolve(ctx, x.who.account, d); err == nil {
					x.unheld, fallback = ref, true
				}
			}
		}
		var to *speechSide
		if err == nil {
			// The default voice applies only where the route can speak it
			if to = side(got.Voice); fallback && !to.speaksIn(own(to), got.Voice) {
				err = voices.ErrUnknownVoice
			}
		}
		switch {
		case errors.Is(err, voices.ErrUnknownVoice):
		case errors.Is(err, voices.ErrUnavailable):
			return &chat.Failure{Status: http.StatusConflict, Code: chat.CodeInvalidRequest, Message: err.Error()}
		case err != nil:
			return err
		default:
			x.apply(r, got, to.traits.Params)
			changed = true
		}
	}
	// A clip the request links to is fetched here, through the guard on outbound requests
	brought, err := x.ownClip(ctx, r)
	if err != nil {
		return err
	}
	changed = changed || brought
	// A request naming no model is spoken by the one the settings name, or by the first ready route that speaks
	if x.model == "" {
		if model := firstOf(r.str("model"), x.g.DefaultSpeechRoute()); model != "" {
			r.set("model", model)
			x.model, changed = model, true
		}
	}
	if !changed {
		return nil
	}
	x.arrived = x.body
	x.body = r.bytes()
	x.doc = nil
	if doc, err := parseDoc(x.r.URL.Path, x.body); err == nil {
		x.doc = doc
	}
	return nil
}

// Fetches the clip a request links to and lays it in as the recording itself, answering whether the request
// changed. Any other clip goes as it came
func (x *exchange) ownClip(ctx context.Context, r *speechRequest) (bool, error) {
	clip := r.str("ref_audio")
	if !strings.HasPrefix(clip, "http://") && !strings.HasPrefix(clip, "https://") {
		return false, nil
	}
	data, kind, err := x.g.fetchClip(ctx, clip)
	if err != nil {
		return false, bad("ref_audio %s: %v", clip, err)
	}
	r.set("ref_audio", "data:"+kind+";base64,"+base64.StdEncoding.EncodeToString(data))
	return true, nil
}

// Lays a voice over a request, the request's own members winning. params are the settings the route lists.
func (x *exchange) apply(r *speechRequest, got *voices.Resolved, params []*v1.Param) {
	v := got.Voice
	x.voice = v.GetName()
	r.drop("voice")
	// A request bringing a clip of its own speaks from that and takes the voice's style alone
	clip := got.Clip
	if r.has("ref_audio") {
		clip = nil
	}
	for name, value := range voices.Fields(v, clip, params) {
		switch {
		case name == "extra_params":
			merged, _ := value.(map[string]any)
			var own map[string]any
			if json.Unmarshal(r.fields[name], &own) == nil {
				maps.Copy(merged, own)
			}
			r.set(name, merged)
		case !r.has(name):
			r.set(name, value)
		}
	}
	if !r.has("model") && v.GetModel() != "" {
		r.set("model", v.GetModel())
	}
}

// Reads a clip a request links to over the guarded outbound client, with the media type it was served as
func (g *Gateway) fetchClip(ctx context.Context, link string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := g.images.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, "", fmt.Errorf("answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if !strings.HasPrefix(kind, "audio/") {
		kind = http.DetectContentType(data)
	}
	return data, kind, nil
}

// The voice defaults in force, none when nothing reads the settings
func (g *Gateway) voiceDefaults() *v1.VoiceDefaults {
	if g.defaults == nil {
		return nil
	}
	return g.defaults()
}

// How the pool the decision picked speaks.
func (x *exchange) side() *speechSide {
	return x.g.poolSide(x.model, x.pool, x.pool.ID != "")
}

// A runtime's speech where no instance here speaks for an endpoint, as for a server joined by address.
type speechRuntimes interface {
	Speech(runtimeID, model string) *runtimes.SpeechTraits
}

// Speaks a text. A runtime that cuts a long text and streams its audio itself is sent the request whole. For one
// that speaks a text as a single clip, the text is cut into segments here and each is written as it is made: always
// for samples, which a client asks for to hear them early, and for a file whenever the text is more than the runtime
// takes at once
func (x *exchange) speech(ctx context.Context) {
	doc := x.document()
	if doc == nil {
		x.passthrough(ctx, nil)
		return
	}
	r, err := parseSpeech(doc.Bytes())
	if err != nil {
		x.passthrough(ctx, nil)
		return
	}
	side := x.side()
	traits := side.traits
	format, events := r.format(), r.events()
	// A request naming no format is answered in one the route encodes, since OpenAI's default is mp3
	if !r.has("response_format") && !traits.Encodes(format) && len(traits.Formats) > 0 {
		format = traits.Formats[0]
		r.set("response_format", format)
	}
	samples := format == formatPCM || format == formatWAV
	// Whether the route answers pieces that can be written one after another
	cut := samples && (traits.Encodes(formatPCM) || traits.Encodes(formatWAV)) || events && format == formatMP3 && traits.Encodes(formatMP3)
	var parts []string
	if !traits.Streams && cut {
		parts = speech.Split(r.str("input"), speech.SplitOptions{Max: segmentWidth})
	}
	segmented := len(parts) > 0
	before := r.bytes()
	x.shape(ctx, r, side)
	traits = side.traits
	x.t.Stream = events || samples || segmented
	// A request that names no voice, to a model that speaks from a clip, speaks from the one held for its caller.
	// The first such request makes it. One that asks for a seed wants the same audio every time and is left alone
	var fill func(clip, text string)
	if traits.Reference && !r.has("ref_audio") && !r.has("voice") && !r.has("seed") && !holdDeclined(x.r.Header.Get(HoldHeader)) {
		clip, said, claimed := x.g.holds.claim(ctx, holdKey(x.who.owner, x.model, r.str("instructions")))
		if clip != "" {
			r.set("ref_audio", clip)
			r.set("ref_text", said)
			x.held = true
		}
		fill = claimed
	}
	if segmented {
		x.segments(ctx, r, traits, parts, format, events, fill)
		return
	}
	if fill != nil {
		// A whole answer is a file, which is no clip. So the opening of the text is spoken once as samples first, kept
		// as the caller's voice, and the request spoken from it. A text too short to make a voice from keeps none
		clip, said := x.take(ctx, r, traits)
		fill(clip, said)
		if clip != "" {
			r.set("ref_audio", clip)
			r.set("ref_text", said)
			x.held = true
		}
	}
	// A runtime that streams and takes more than OpenAI's fields is asked to stream, when the client asked for samples
	// and named no way of its own to get them
	if samples && traits.Streams && traits.Reference && !r.has("stream_format") && !r.has("stream") {
		r.set("stream_format", "audio")
	}
	// A request the runtime takes as it is goes as it was written, byte for byte
	if after := wired(r, traits); !bytes.Equal(before, after) {
		shaped, err := parseDoc(x.r.URL.Path, after)
		if err != nil {
			x.fail(err)
			return
		}
		x.dec.Body = shaped
	}
	x.passthrough(ctx, nil)
	if x.w.status == http.StatusOK && x.w.kept == nil {
		summary := map[string]any{"bytes": x.w.bytes, "format": format}
		if s, err := strconv.ParseFloat(x.resp.Headers[headerDuration], 64); err == nil {
			summary["seconds"] = s
		}
		x.summarize(summary)
	}
}

// The compressed formats the host's ffmpeg encodes from samples.
var speechEncoders = map[string]struct {
	args []string
	kind string
}{
	formatMP3: {[]string{"-c:a", "libmp3lame", "-q:a", "2", "-f", "mp3"}, "audio/mpeg"},
	"opus":    {[]string{"-c:a", "libopus", "-b:a", "64k", "-f", "ogg"}, "audio/ogg"},
	"aac":     {[]string{"-c:a", "aac", "-b:a", "128k", "-f", "adts"}, "audio/aac"},
	"flac":    {[]string{"-c:a", "flac", "-f", "flac"}, "audio/flac"},
}

// The host's ffmpeg, empty when it has none.
var speechEncoder = sync.OnceValue(func() string {
	path, _ := exec.LookPath("ffmpeg")
	return path
})

const encodeTimeout = 2 * time.Minute

// Answers a request for a compressed format its route does not encode. Runs before the route is asked, since the
// WAV request it makes would queue behind this one. Reports whether the request was answered here.
func (x *exchange) encodes(ctx context.Context) bool {
	if x.who.peer {
		return false
	}
	r, err := parseSpeech(x.body)
	if err != nil || !r.has("response_format") || r.events() {
		return false
	}
	format := r.format()
	traits := x.g.sideOf(x.model).traits
	if traits.Encodes(format) {
		return false
	}
	return x.encoded(ctx, r, traits, format)
}

// Encodes a compressed format for a route that encodes none: the gateway is asked for WAV and the host's ffmpeg
// encodes it, whole. Reports whether the request was answered here.
func (x *exchange) encoded(ctx context.Context, r *speechRequest, traits *runtimes.SpeechTraits, format string) bool {
	enc, known := speechEncoders[format]
	ffmpeg := speechEncoder()
	if !known || ffmpeg == "" || !traits.Encodes(formatWAV) && !traits.Encodes(formatPCM) {
		return false
	}
	inner := r.clone()
	inner.set("response_format", formatWAV)
	inner.set("model", x.model)
	inner.drop("stream", "stream_format")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, x.g.LocalBase()+x.r.URL.Path, bytes.NewReader(inner.bytes()))
	if err != nil {
		x.fail(err)
		return true
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(requestcontrol.HeaderRequestID, x.id+".wav")
	resp, err := x.g.ClientAs("speech:"+x.id, x.who).Do(req)
	if err != nil {
		x.refuse(upstreamFailure(x.model, err))
		return true
	}
	defer resp.Body.Close()
	wav, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		// A refusal in WAV's place is passed on as it was worded
		x.w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		x.w.WriteHeader(resp.StatusCode)
		x.w.Write(wav)
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, encodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-f", "wav", "-i", "pipe:0", "-vn"}, append(slices.Clone(enc.args), "pipe:1")...)...)
	cmd.Stdin = bytes.NewReader(wav)
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &said
	if err := cmd.Run(); err != nil || out.Len() == 0 {
		x.refuse(chat.Failure{Status: http.StatusInternalServerError, Code: chat.CodeServer, Message: fmt.Sprintf("ffmpeg could not convert audio to %s from model %s: %v %s", format, x.model, err, strings.TrimSpace(said.String()))})
		return true
	}
	x.t.Route = x.model
	h := x.w.Header()
	h.Set("Content-Type", enc.kind)
	h.Set("Content-Length", strconv.Itoa(out.Len()))
	if d := resp.Header.Get(headerDuration); d != "" {
		h.Set(headerDuration, d)
	}
	x.w.WriteHeader(http.StatusOK)
	x.w.Write(out.Bytes())
	x.summarize(map[string]any{"bytes": out.Len(), "format": format, "encoded_from": formatWAV})
	return true
}

// Writes what an audio answer was onto the trace in place of its bytes, with the voice it was spoken in
func (x *exchange) summarize(summary map[string]any) {
	if x.voice != "" {
		summary["voice"] = x.voice
	}
	if x.unheld != "" {
		summary["voice_not_held"] = x.unheld
	}
	if x.held {
		summary["voice_held"] = true
	}
	if raw, err := json.Marshal(summary); err == nil {
		x.t.Response = string(raw)
	}
}

// Leaves a request with the members its runtime reads, and a voice it speaks in where the request names none.
func (x *exchange) shape(ctx context.Context, r *speechRequest, side *speechSide) {
	// Settings go where the server's own schema puts them, so the server is asked before a request that carries any
	if r.has("extra_params") {
		x.g.ask(side, time.Now().Add(speechSaidWait), false)
	}
	traits := side.traits
	if !r.has("ref_audio") {
		r.drop("ref_text")
	}
	if !traits.Instructions {
		r.drop("instructions")
	}
	if !traits.Language {
		r.drop("language")
	}
	if !traits.Seeds {
		r.drop("seed")
	}
	if !traits.Extras {
		r.drop("extra_params")
	}
	r.typed(traits.Params)
	// The route's voices are read only when the request's voice needs them
	own := sync.OnceValue(func() []*v1.ModelVoice { return x.g.own(side, time.Now().Add(speechSaidWait), false) })
	// A name the runtime does not speak in and nebu holds no voice under would be refused, where every OpenAI client
	// must send one. The request is spoken in the model's own voice instead, and its trace says so
	if name := r.str("voice"); name != "" && !traits.AnyVoice && !lists(own(), name) {
		x.unheld = name
		r.drop("voice")
	}
	if !r.has("voice") {
		r.drop("voice")
	}
	// A request with no voice and no clip is spoken in the route's default: the name Settings give where the model
	// speaks in it, else the model's first. A model that speaks from a clip uses the voice held for the caller
	if !r.has("voice") && !r.has("ref_audio") {
		if d := x.g.ownDefault(ctx, x.who.account, side, own()); d != "" {
			r.set("voice", d)
			x.voice = firstOf(x.voice, d)
		}
	}
}

// A request as its endpoint reads it.
func wired(r *speechRequest, traits *runtimes.SpeechTraits) []byte {
	raw, _ := json.Marshal(traits.Body(maps.Clone(r.fields)))
	return raw
}

// Writes each setting a request carries as the type its route lists it as.
func (r *speechRequest) typed(params []*v1.Param) {
	if len(params) == 0 || !r.has("extra_params") {
		return
	}
	var extras map[string]json.RawMessage
	if json.Unmarshal(r.fields["extra_params"], &extras) != nil {
		return
	}
	changed := false
	for _, p := range params {
		raw, ok := extras[p.GetName()]
		if !ok {
			continue
		}
		var value any
		var text string
		switch given := json.Unmarshal(raw, &text) == nil; p.GetType() {
		case v1.ParamType_PARAM_TYPE_INT, v1.ParamType_PARAM_TYPE_FLOAT:
			if n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); given && err == nil {
				value = n
			} else if f, err := strconv.ParseFloat(strings.TrimSpace(text), 64); given && err == nil {
				value = f
			}
		case v1.ParamType_PARAM_TYPE_BOOL:
			if word := strings.ToLower(strings.TrimSpace(text)); given && (word == "true" || word == "false") {
				value = word == "true"
			}
		default:
			var n json.Number
			var on bool
			if bare := strings.TrimSpace(string(raw)); !given && (json.Unmarshal(raw, &n) == nil || json.Unmarshal(raw, &on) == nil) {
				value = bare
			}
		}
		if value == nil {
			continue
		}
		if written, err := json.Marshal(value); err == nil {
			extras[p.GetName()], changed = written, true
		}
	}
	if changed {
		r.set("extra_params", extras)
	}
}

// One segment's audio, or why there is none: samples at a rate, or the frames of a compressed file with their length
type segment struct {
	samples []int16
	rate    int
	frames  []byte
	length  time.Duration
	err     error
}

// Speaks a text a segment at a time on a runtime that answers only whole clips, writing each to the client as soon
// as it and every one before it is made, a few being made ahead of the one being written
func (x *exchange) segments(ctx context.Context, r *speechRequest, traits *runtimes.SpeechTraits, parts []string, format string, events bool, fill func(clip, text string)) {
	// Whatever becomes of the request, a voice it was to make is made or given up, so nothing waits on it for long
	hold := fill != nil
	give := func(clip, text string) {
		if fill != nil {
			fill(clip, text)
			fill = nil
		}
	}
	defer give("", "")
	width := segmentWidth
	// The first segment is cut short so that audio starts early. When it is also to be the caller's voice it takes
	// in what follows until it is long enough to be one. A text too short for that keeps no voice
	for hold && len(parts) > 1 && speech.Columns(parts[0]) < holdColumns && speech.Columns(parts[0])+1+speech.Columns(parts[1]) <= width {
		parts = append([]string{parts[0] + " " + parts[1]}, parts[2:]...)
	}
	if hold && len(parts) == 1 && speech.Columns(parts[0]) < holdColumns {
		hold = false
		give("", "")
	}
	// Samples are asked for as pcm where the runtime has it, a file's segments in the file's own format
	raw := formatPCM
	if !traits.Encodes(formatPCM) {
		raw = formatWAV
	}
	ask := raw
	if format == formatMP3 {
		ask = formatMP3
	}
	base := r.clone()
	base.drop("stream", "stream_format")
	base.set("model", x.dec.TargetModel)
	render := func(req *speechRequest, text, as string) *upstream {
		req = req.clone()
		req.set("input", text)
		req.set("response_format", as)
		out := &upstream{method: http.MethodPost, path: x.r.URL.Path, body: wired(req, traits), header: x.runtimeHeaders()}
		out.header.Set("Content-Type", "application/json")
		out.header.Del("Accept")
		return out
	}
	// A request that is the first to speak for its caller would get another speaker for every segment. So its first
	// segment's audio and words become the clip the rest speak from, and the one the caller's later requests do

	// The first request goes as any request does, down the decision's endpoints, a refusal kept back for another
	// decision. It is the first segment, or a take of it made only to be the others' clip when the answer is a
	// compressed file, whose frames are no clip
	firstAs := ask
	if hold {
		firstAs = raw
	}
	first := render(base, parts[0], firstAs)
	x.sent = first.body
	resp, ep, err := x.attempt(ctx, first, x.dec.Endpoints)
	if err != nil {
		x.resp.Err = err
		x.refuse(upstreamFailure(x.model, err))
		return
	}
	if err := x.received(ctx, resp, ep); err != nil {
		resp.Body.Close()
		x.refuse(chat.Failure{Status: http.StatusInternalServerError, Code: chat.CodeServer, Message: err.Error()})
		return
	}
	head := x.heard(resp, traits, firstAs)
	if head.err != nil {
		x.resp.Err = head.err
		x.refuse(upstreamFailure(x.model, head.err))
		return
	}
	if hold {
		clip := audio.Clip{Rate: head.rate, Samples: head.samples}
		url := audio.DataURL(audio.WriteWAV(clip))
		base.set("ref_audio", url)
		base.set("ref_text", parts[0])
		x.held = true
		if d := clip.Duration(); d >= holdLeast && d <= holdMost {
			give(url, parts[0])
		} else {
			give("", "")
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make([]chan segment, len(parts))
	for i := range parts {
		results[i] = make(chan segment, 1)
	}
	// One slot for each segment made and not yet written
	ahead := make(chan struct{}, speechAhead)
	from := 1
	if firstAs == ask {
		results[0] <- head
		ahead <- struct{}{}
	} else {
		from = 0
	}
	header := time.Duration(x.policy.GetUpstreamTimeoutMs()) * time.Millisecond
	go func() {
		for i := from; i < len(parts); i++ {
			select {
			case ahead <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func(i int) {
				resp, _, err := x.send(ctx, ep, render(base, parts[i], ask), header)
				if err != nil {
					results[i] <- segment{err: err}
					return
				}
				results[i] <- x.heard(resp, traits, ask)
			}(i)
		}
	}()

	out := &speechWriter{x: x, format: format, events: events, rate: head.rate, file: format == formatWAV && !events && !r.streamed()}
	var failure error
	written := 0
	for i := range parts {
		var seg segment
		select {
		case seg = <-results[i]:
		case <-ctx.Done():
			seg.err = ctx.Err()
		}
		if seg.err == nil {
			seg.err = out.write(i, parts[i], seg)
		}
		if seg.err != nil {
			failure = seg.err
			break
		}
		written++
		<-ahead
	}
	cancel()
	x.finishSegments(out, written, len(parts), failure)
}

// Speaks the opening of a request's text once as samples, answering it as a clip with the words it says. Nothing
// when the text is too short to make a voice from, or the take fails, which the request itself then says better
func (x *exchange) take(ctx context.Context, r *speechRequest, traits *runtimes.SpeechTraits) (clip, said string) {
	width := holdTake
	parts := speech.Split(r.str("input"), speech.SplitOptions{First: width, Max: width})
	if len(parts) == 0 || speech.Columns(parts[0]) < holdColumns || len(x.dec.Endpoints) == 0 {
		return "", ""
	}
	as := formatPCM
	if !traits.Encodes(formatPCM) {
		as = formatWAV
	}
	req := r.clone()
	req.drop("stream", "stream_format")
	req.set("model", x.dec.TargetModel)
	req.set("input", parts[0])
	req.set("response_format", as)
	out := &upstream{method: http.MethodPost, path: x.r.URL.Path, body: wired(req, traits), header: x.runtimeHeaders()}
	out.header.Set("Content-Type", "application/json")
	out.header.Del("Accept")
	resp, _, err := x.send(ctx, x.dec.Endpoints[0], out, time.Duration(x.policy.GetUpstreamTimeoutMs())*time.Millisecond)
	if err != nil {
		return "", ""
	}
	seg := x.heard(resp, traits, as)
	made := audio.Clip{Rate: seg.rate, Samples: seg.samples}
	if d := made.Duration(); seg.err != nil || d < holdLeast || d > holdMost {
		return "", ""
	}
	return audio.DataURL(audio.WriteWAV(made)), parts[0]
}

// Reads one segment's answer, a refusal read as the failure it is
func (x *exchange) heard(resp *http.Response, traits *runtimes.SpeechTraits, asked string) segment {
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return segment{err: err}
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return segment{err: chat.Refusal(chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI), resp.StatusCode, resp.Header, raw)}
	}
	switch {
	case len(raw) == 0:
		return segment{err: errors.New("the runtime answered a segment with no audio")}
	case asked == formatMP3:
		frames, length := audio.MP3Frames(raw)
		if length == 0 {
			return segment{err: fmt.Errorf("the runtime returned %s without any MP3 frames", resp.Header.Get("Content-Type"))}
		}
		return segment{frames: frames, length: length}
	case audio.IsWAV(raw):
		clip, err := audio.ReadWAV(raw)
		return segment{samples: clip.Samples, rate: clip.Rate, err: err}
	case asked != formatPCM:
		return segment{err: fmt.Errorf("the runtime answered %s where %s was asked for", resp.Header.Get("Content-Type"), asked)}
	}
	// Bare samples say nothing of themselves: the rate is the answer's when it names one, else the runtime's own
	rate := traits.Rate
	if n := answeredRate(resp.Header); n > 0 {
		rate = n
	}
	if rate <= 0 {
		rate = defaultSpeechRate
	}
	samples := audio.Decode16(raw)
	if channels, err := strconv.Atoi(resp.Header.Get(headerChannels)); err == nil && channels > 1 {
		samples = audio.Mono(samples, channels)
	}
	return segment{samples: samples, rate: rate}
}

// Writes segments to the client in the form it asked for
type speechWriter struct {
	x      *exchange
	format string
	events bool
	// The rate of the first segment, which every later one is brought to
	rate  int
	began bool
	// How much has been written
	length time.Duration
	// A WAV file nobody asked to have as it is made is kept until it is whole, so that its header says how long it
	// is, as a program reading the file expects. One that grows past what is kept is written as it comes after all
	file bool
	kept [][]byte
	size int
}

// Opens the answer: its headers and, for WAV, the header of the file, of the length given or of none known
func (w *speechWriter) begin(compressed bool, wavBytes int) error {
	x := w.x
	h := x.w.Header()
	h.Del("Content-Length")
	if !compressed {
		h.Set(headerSampleRate, strconv.Itoa(w.rate))
		h.Set(headerChannels, "1")
	}
	switch {
	case w.events:
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
	case compressed:
		h.Set("Content-Type", "audio/mpeg")
	case w.format == formatWAV:
		h.Set("Content-Type", "audio/wav")
		if wavBytes >= 0 {
			h.Set("Content-Length", strconv.Itoa(len(audio.WAVHeader(w.rate, wavBytes))+wavBytes))
		}
	default:
		h.Set("Content-Type", "audio/pcm")
	}
	x.w.WriteHeader(http.StatusOK)
	w.began = true
	x.resp.FirstTokenAt = x.g.clock.Now()
	x.t.FirstTokenAt = timestamppb.New(x.resp.FirstTokenAt)
	if w.events || compressed || w.format != formatWAV {
		return nil
	}
	header := audio.WAVStreamHeader(w.rate)
	if wavBytes >= 0 {
		header = audio.WAVHeader(w.rate, wavBytes)
	}
	_, err := x.w.Write(header)
	return err
}

// Writes what was kept of a file: all of it under a header that says its length when it is whole, or under one that
// says it runs on when it outgrew what is kept
func (w *speechWriter) release(whole bool) error {
	if !w.file {
		return nil
	}
	w.file = false
	size := -1
	if whole {
		size = w.size
	}
	if err := w.begin(false, size); err != nil {
		return err
	}
	for _, part := range w.kept {
		if _, err := w.x.w.Write(part); err != nil {
			return err
		}
	}
	w.kept = nil
	w.x.w.Flush()
	return nil
}

func (w *speechWriter) write(index int, text string, seg segment) error {
	x := w.x
	compressed := seg.frames != nil
	if w.file {
		samples := seg.samples
		if seg.rate != w.rate {
			samples = audio.Resample(audio.Clip{Rate: seg.rate, Samples: samples}, w.rate).Samples
		}
		raw := audio.Encode16(samples)
		w.kept, w.size = append(w.kept, raw), w.size+len(raw)
		w.length += audio.Duration(len(samples), w.rate)
		if w.size > maxWholeWAV {
			return w.release(false)
		}
		return nil
	}
	if !w.began {
		if err := w.begin(compressed, -1); err != nil {
			return err
		}
	}
	raw, length := seg.frames, seg.length
	event := map[string]any{"type": "speech.audio.delta", "segment": index, "text": text}
	if !compressed {
		samples := seg.samples
		if seg.rate != w.rate {
			samples = audio.Resample(audio.Clip{Rate: seg.rate, Samples: samples}, w.rate).Samples
		}
		raw, length = audio.Encode16(samples), audio.Duration(len(samples), w.rate)
		event["sample_rate"], event["channels"] = w.rate, 1
	}
	if w.events {
		event["audio"] = base64.StdEncoding.EncodeToString(raw)
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		raw = sseEvent("speech.audio.delta", data)
	}
	if _, err := x.w.Write(raw); err != nil {
		return err
	}
	x.w.Flush()
	w.length += length
	return nil
}

func sseEvent(name string, data []byte) []byte {
	return slices.Concat([]byte("event: "+name+"\ndata: "), data, []byte("\n\n"))
}

// Ends a segmented answer: the closing event of a stream of events, and on the trace what was spoken and what cut it short
func (x *exchange) finishSegments(out *speechWriter, written, total int, failure error) {
	seconds := out.length.Seconds()
	gone := failure != nil && x.r.Context().Err() != nil
	// A file kept until it was whole goes out now. One that failed part way is no file, and its caller is told so
	// in place of being handed half of one
	if failure == nil {
		failure = out.release(true)
	}
	switch {
	case failure == nil:
		x.t.Stop = "stop"
		if out.events {
			done, _ := json.Marshal(map[string]any{"type": "speech.audio.done", "duration": seconds, "segments": written, "usage": map[string]int{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}})
			x.w.Write(sseEvent("speech.audio.done", done))
			x.w.Flush()
		}
	case gone:
		x.t.Stop, x.t.Error = "cancelled", "client disconnected"
		x.resp.Err = failure
	default:
		f := upstreamFailure(x.model, failure)
		x.t.Stop, x.t.Error = "failed", fmt.Sprintf("segment %d of %d: %s", written+1, total, f.Message)
		x.resp.Err = failure
		x.g.log.Warn("speech cut short", "model", x.model, "segment", written+1, "segments", total, "err", failure)
		if out.file {
			f.Message = x.t.Error
			x.refuse(f)
		}
		if out.events {
			event, _ := json.Marshal(map[string]any{"type": "error", "error": map[string]any{"type": "server_error", "code": f.Code, "message": x.t.Error}})
			x.w.Write(sseEvent("error", event))
			x.w.Flush()
		}
	}
	x.resp.FinishedAt = x.g.clock.Now()
	summary := map[string]any{"seconds": seconds, "segments": written, "bytes": x.w.bytes, "format": out.format}
	if out.rate > 0 {
		summary["sample_rate"] = out.rate
	}
	if written < total {
		summary["of"] = total
	}
	x.summarize(summary)
}
