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
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/nebu/internal/chat"
	"github.com/nickheyer/nebu/internal/voices"
	"github.com/nickheyer/nebu/pkg/audio"
	"github.com/nickheyer/nebu/pkg/datalayer"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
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

// What the gateway reads of instances that speak, which a reader may leave out
type speechInstances interface {
	// What the instance's speech endpoint takes, nil for an instance this node does not run or one that does not speak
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
	ref := r.voice()
	if ref == "" && !r.has("ref_audio") && !r.has("instructions") {
		ref = defaults.GetVoice()
	}
	changed := false
	if ref != "" && x.g.voices != nil {
		got, err := x.g.voices.Resolve(ctx, x.who.account, ref)
		// A name nobody holds, sent to a model that has no voice by that name, is spoken in the default voice when one
		// is set: every OpenAI client must name a voice, and most name one of OpenAI's
		if d := defaults.GetVoice(); errors.Is(err, voices.ErrUnknownVoice) && d != "" && d != ref {
			route := firstOf(x.model, r.str("model"), x.g.DefaultSpeechRoute())
			if traits := x.g.routeSpeech(route); !traits.AnyVoice && !slices.Contains(traits.Presets, ref) {
				if got, err = x.g.voices.Resolve(ctx, x.who.account, d); err == nil {
					x.unheld = ref
				}
			}
		}
		switch {
		case errors.Is(err, voices.ErrUnknownVoice):
		case errors.Is(err, voices.ErrUnavailable):
			return &chat.Failure{Status: http.StatusConflict, Code: chat.CodeInvalidRequest, Message: err.Error()}
		case err != nil:
			return err
		default:
			x.apply(r, got)
			changed = true
		}
	}
	// A clip the request brings itself is made what a kept voice's clip is before any runtime sees it: fetched here
	// when it is a link, through the guard on outbound requests, then decoded, trimmed and cut to length. A runtime
	// takes whatever it is sent, and a minute of audio is enough to run one out of memory
	own, err := x.ownClip(ctx, r)
	if err != nil {
		return err
	}
	changed = changed || own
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

// Normalizes the clip a request carries as its own, answering whether the request changed. A clip a voice just laid
// in is already what it should be
func (x *exchange) ownClip(ctx context.Context, r *speechRequest) (bool, error) {
	if !r.has("ref_audio") {
		return false, nil
	}
	clip := r.str("ref_audio")
	if x.voiceClip != "" && x.voiceClip == clip {
		return false, nil
	}
	var data []byte
	switch {
	case strings.HasPrefix(clip, "http://"), strings.HasPrefix(clip, "https://"):
		fetched, err := x.g.fetchClip(ctx, clip)
		if err != nil {
			return false, bad("ref_audio %s: %v", clip, err)
		}
		data = fetched
	default:
		parsed, _, ok := audio.ParseDataURL(clip)
		if !ok {
			return false, bad("ref_audio is a link or a data URL holding the recording, such as data:audio/wav;base64,...")
		}
		data = parsed
	}
	if x.g.voices == nil {
		// With nothing to decode it by, the clip goes as it came, a link as the bytes it led to
		if data, _, ok := audio.ParseDataURL(clip); ok && len(data) > 0 {
			return false, nil
		}
		r.set("ref_audio", audio.DataURL(data))
		return true, nil
	}
	normal, err := x.g.voices.Normalize(ctx, data)
	if err != nil {
		return false, bad("ref_audio: %v", strings.TrimPrefix(err.Error(), voices.ErrVoice.Error()+": "))
	}
	r.set("ref_audio", audio.DataURL(audio.WriteWAV(normal)))
	return true, nil
}

// Lays a voice over a request, the request's own word standing wherever it has one
func (x *exchange) apply(r *speechRequest, got *voices.Resolved) {
	v := got.Voice
	x.voice = v.GetName()
	r.drop("voice")
	// A request bringing a clip of its own speaks from that and takes the voice's style alone
	clip := got.Clip
	if r.has("ref_audio") {
		clip = nil
	}
	fields := voices.Fields(v, clip)
	x.voiceClip, _ = fields["ref_audio"].(string)
	for name, value := range fields {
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

// Reads a clip a request links to over the guarded outbound client
func (g *Gateway) fetchClip(ctx context.Context, link string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	resp, err := g.images.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("answered %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// The voice defaults in force, none when nothing reads the settings
func (g *Gateway) voiceDefaults() *v1.VoiceDefaults {
	if g.defaults == nil {
		return nil
	}
	return g.defaults()
}

// What the endpoint the decision picked takes when asked to speak: what its instance says, OpenAI's own for one that
// says nothing, as a provider's or a server joined by address
func (x *exchange) speechTraits() *runtimes.SpeechTraits {
	if s, ok := x.g.instances.(speechInstances); ok && len(x.dec.Endpoints) > 0 {
		if t := s.Speech(x.dec.Endpoints[0].Labels()[datalayer.LabelInstance]); t != nil {
			return t
		}
	}
	return x.g.poolSpeech(x.pool)
}

// What the gateway reads of a runtime's speech where no instance here speaks for an endpoint
type speechRuntimes interface {
	// What the runtime's speech endpoint takes when it serves a model known by name alone, nil for a runtime that
	// says nothing of itself
	Speech(runtimeID, model string) *runtimes.SpeechTraits
	// The speech family of that model, empty when its name holds none
	SpeechFamily(runtimeID, model string) string
}

// What a pool's speech endpoints take when no instance here says: its runtime's word for a model of the pool's name,
// as for a server joined by address, and OpenAI's own for a runtime that says nothing
func (g *Gateway) poolSpeech(pool datalayer.Pool) *runtimes.SpeechTraits {
	if r, ok := g.runtimes.(speechRuntimes); ok && pool.Runtime != "" {
		if t := r.Speech(pool.Runtime, pool.Model); t != nil {
			return t
		}
	}
	return runtimes.OpenAISpeech()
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
	traits := x.speechTraits()
	format, events := r.format(), r.events()
	samples := format == formatPCM || format == formatWAV
	// The formats whose pieces may be written one after another and still play as one
	joins := samples || format == formatMP3
	text := r.str("input")
	chars := utf8.RuneCountInString(text)
	over := traits.MaxInput > 0 && chars > traits.MaxInput
	segmented := !traits.Streams && joins && (samples || events || over)
	switch {
	case strings.TrimSpace(text) == "":
		x.fail(bad("input is required, the text to speak"))
		return
	case events && !joins:
		x.fail(bad("a stream of events carries pcm, wav or mp3, not %s, whose pieces do not play one after another", format))
		return
	case r.has("ref_audio") && !traits.Reference:
		x.fail(bad("model %s speaks in its own voices by name and takes no recording to speak from, so it cannot speak in a cloned or designed voice", x.model))
		return
	case tooLittle(r, traits) != "":
		x.fail(bad("%s, the least model %s takes", tooLittle(r, traits), x.model))
		return
	case r.has("ref_audio") && !r.has("ref_text") && traits.Transcript:
		x.fail(bad("model %s speaks from a recording only with the words the recording says: send ref_text, or give the voice its transcript", x.model))
		return
	case over && !segmented:
		x.fail(bad("model %s speaks at most %d characters at once and this text holds %d: ask for mp3, wav or pcm, which are spoken a segment at a time, since %s cannot be joined from pieces", x.model, traits.MaxInput, chars, format))
		return
	case !segmented && !traits.Encodes(format), segmented && !samples && !traits.Encodes(format), segmented && samples && !traits.Encodes(formatPCM) && !traits.Encodes(formatWAV):
		x.fail(bad("model %s answers %s, not %s", x.model, strings.Join(traits.Formats, ", "), format))
		return
	}
	before := r.bytes()
	x.shape(r, traits)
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
		x.segments(ctx, r, traits, format, events, fill)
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
	if after := r.bytes(); !bytes.Equal(before, after) {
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

// The first setting in a request's extra_params that is less than its runtime takes, as words saying so, empty when
// none is. A setting that is no number is the runtime's own to refuse
func tooLittle(r *speechRequest, traits *runtimes.SpeechTraits) string {
	if len(traits.Least) == 0 || !r.has("extra_params") {
		return ""
	}
	var extras map[string]json.RawMessage
	if json.Unmarshal(r.fields["extra_params"], &extras) != nil {
		return ""
	}
	names := slices.Sorted(maps.Keys(traits.Least))
	for _, name := range names {
		raw, ok := extras[name]
		if !ok {
			continue
		}
		var n float64
		var text string
		if json.Unmarshal(raw, &n) != nil {
			if json.Unmarshal(raw, &text) != nil {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil {
				continue
			}
			n = parsed
		}
		if least := traits.Least[name]; n < least {
			return fmt.Sprintf("extra_params.%s is %s and must be at least %s", name, strings.Trim(string(raw), `"`), strconv.FormatFloat(least, 'g', -1, 64))
		}
	}
	return ""
}

// Leaves a request with the members its runtime takes: OpenAI's own always, and each of the rest only for a runtime
// that reads it
func (x *exchange) shape(r *speechRequest, traits *runtimes.SpeechTraits) {
	if !traits.Reference {
		r.drop("ref_audio", "ref_text")
	}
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
	// A name the runtime does not speak in and nebu holds no voice under would be refused, where every OpenAI client
	// must send one. The request is spoken in the model's own voice instead, and its trace says so
	if name := r.str("voice"); name != "" && !traits.AnyVoice && !slices.Contains(traits.Presets, name) {
		x.unheld = name
		r.drop("voice")
	}
	if !r.has("voice") {
		r.drop("voice")
	}
	for name, value := range traits.Always {
		r.set(name, value)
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
func (x *exchange) segments(ctx context.Context, r *speechRequest, traits *runtimes.SpeechTraits, format string, events bool, fill func(clip, text string)) {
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
	if traits.MaxInput > 0 {
		width = min(width, traits.MaxInput)
	}
	parts := speech.Split(r.str("input"), speech.SplitOptions{Max: width})
	if len(parts) == 0 {
		x.fail(bad("input holds nothing to say"))
		return
	}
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
		out := &upstream{method: http.MethodPost, path: x.r.URL.Path, body: req.bytes(), header: x.runtimeHeaders()}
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
	if traits.MaxInput > 0 {
		width = min(width, traits.MaxInput)
	}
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
	out := &upstream{method: http.MethodPost, path: x.r.URL.Path, body: req.bytes(), header: x.runtimeHeaders()}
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
			return segment{err: fmt.Errorf("the runtime answered %s that holds no mp3 frame", resp.Header.Get("Content-Type"))}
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
	if n, err := strconv.Atoi(resp.Header.Get(headerSampleRate)); err == nil && n > 0 {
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
		x.t.Stop, x.t.Error = "cancelled", "client went away"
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
