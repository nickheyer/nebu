package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/nickheyer/nebu/pkg/audio"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

func voiceCommands() command {
	return command{name: "voices", summary: "voices to speak in: cloned from a recording, designed in words, or a model's own", run: runVoicesList, sub: []command{
		{name: "list", summary: "list your voices and the shared ones", run: runVoicesList},
		{name: "show", summary: "show a voice, or write its clip to a file", run: runVoicesShow},
		{name: "add", summary: "clone a voice from a recording", run: runVoicesAdd},
		{name: "design", summary: "make a voice from a description of it", run: runVoicesDesign},
		{name: "preset", summary: "name one of a model's own voices", run: runVoicesPreset},
		{name: "update", summary: "change a voice's fields or its recording", run: runVoicesUpdate},
		{name: "remove", summary: "delete a voice and its clip", run: runVoicesRemove},
		{name: "routes", summary: "list the routes that speak and transcribe, with what each takes", run: runVoicesRoutes},
	}}
}

// The key a request to the gateway carries: the one given, the first configured, or the daemon's token
func (e *env) gatewayKey(key string) string {
	if key != "" {
		return key
	}
	if keys := e.cfg.GetGateway().GetApiKeys(); len(keys) > 0 {
		return keys[0]
	}
	return e.token()
}

// Sends a request to the gateway and answers its response once it is known not to be a refusal
func (e *env) gatewayPost(ctx context.Context, key, path, contentType string, body []byte) (*http.Response, error) {
	base := e.gatewayBase(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if k := e.gatewayKey(key); k != "" {
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := (&http.Client{Transport: e.transport(base)}).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if msg := errorMessage(raw); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, fmt.Errorf("%d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return resp, nil
}

// The programs that play samples from their standard input, in the order tried, each with its arguments for a rate
var players = []struct {
	name string
	args func(rate string) []string
	// Whether it reads a WAV stream in place of bare samples
	wav bool
}{
	{name: "paplay", args: func(r string) []string {
		return []string{"--raw", "--rate=" + r, "--format=s16le", "--channels=1", "--latency-msec=80"}
	}},
	{name: "aplay", args: func(r string) []string { return []string{"-q", "-t", "raw", "-f", "S16_LE", "-r", r, "-c", "1"} }},
	{name: "pw-play", args: func(r string) []string {
		return []string{"--raw", "--rate", r, "--channels", "1", "--format", "s16", "-"}
	}},
	{name: "play", args: func(r string) []string {
		return []string{"-q", "-t", "raw", "-r", r, "-e", "signed", "-b", "16", "-c", "1", "-"}
	}},
	{name: "ffplay", wav: true, args: func(string) []string {
		return []string{"-loglevel", "error", "-nodisp", "-autoexit", "-fflags", "nobuffer", "-i", "-"}
	}},
}

// The programs that record the microphone to their standard output as bare 16 bit samples on one channel
var recorders = []struct {
	name string
	args func(rate string) []string
}{
	{name: "parecord", args: func(r string) []string {
		return []string{"--raw", "--rate=" + r, "--format=s16le", "--channels=1", "--latency-msec=40"}
	}},
	{name: "arecord", args: func(r string) []string { return []string{"-q", "-t", "raw", "-f", "S16_LE", "-r", r, "-c", "1"} }},
	{name: "pw-record", args: func(r string) []string {
		return []string{"--raw", "--rate", r, "--channels", "1", "--format", "s16", "-"}
	}},
	{name: "rec", args: func(r string) []string {
		return []string{"-q", "-t", "raw", "-r", r, "-e", "signed", "-b", "16", "-c", "1", "-"}
	}},
}

// Something playing samples as they are written to it
type player struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	name string
}

// Starts the first player the host has, at a rate
func startPlayer(rate int, errw io.Writer) (*player, error) {
	var names []string
	for _, p := range players {
		names = append(names, p.name)
		path, err := exec.LookPath(p.name)
		if err != nil {
			continue
		}
		cmd := exec.Command(path, p.args(strconv.Itoa(rate))...)
		cmd.Stderr = errw
		in, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("%s: %w", p.name, err)
		}
		if p.wav {
			in.Write(audio.WAVStreamHeader(rate))
		}
		return &player{cmd: cmd, in: in, name: p.name}, nil
	}
	return nil, fmt.Errorf("nothing here plays audio: install one of %s, or write a file with -o", strings.Join(names, ", "))
}

func (p *player) Write(b []byte) (int, error) { return p.in.Write(b) }

// Lets what was written play out
func (p *player) finish() error {
	p.in.Close()
	return p.cmd.Wait()
}

// Stops at once, what was written and not yet played with it
func (p *player) stop() {
	p.in.Close()
	if p.cmd.Process != nil {
		p.cmd.Process.Kill()
	}
	p.cmd.Wait()
}

// The response formats a file's name asks for by its ending
var speechEndings = map[string]string{".wav": "wav", ".mp3": "mp3", ".flac": "flac", ".opus": "opus", ".ogg": "opus", ".pcm": "pcm", ".raw": "pcm"}

// Says a text through a speech route, to the speakers or into a file
func runSpeak(ctx context.Context, e *env, args []string) error {
	fs := e.flags("speak")
	model := fs.String("model", "", "speech route, the voice's own or the default one when empty")
	voice := fs.String("voice", "", "a voice by name or id, or a name the model speaks in")
	instructions := fs.String("instructions", "", "how it should sound, in the words the model takes")
	language := fs.String("language", "", "the language of the text")
	speed := fs.Float64("speed", 0, "speaking rate, the voice's own when 0")
	seed := fs.Int64("seed", -1, "a seed, for the same audio every time on a model that takes one")
	out := fs.String("o", "", "write the audio to this file, - for standard output, in place of playing it")
	format := fs.String("format", "", "wav, mp3, flac, opus or pcm, told from the file's ending when empty")
	key := fs.String("key", "", "gateway api key, the first configured or the daemon token when empty")
	positional, err := e.parse(fs, args, 1, -1, "speak <text | -> [--voice V] [--model M] [--instructions I] [--language L] [--speed F] [-o FILE] [--format F]")
	if err != nil {
		return err
	}
	text := strings.Join(positional, " ")
	if text == "-" {
		raw, err := io.ReadAll(io.LimitReader(e.in, 1<<20))
		if err != nil {
			return err
		}
		text = string(raw)
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("nothing to say")
	}
	as := strings.ToLower(*format)
	if as == "" {
		as = "pcm"
		if *out != "" && *out != "-" {
			ending, ok := speechEndings[strings.ToLower(filepath.Ext(*out))]
			if !ok {
				return fmt.Errorf("%s does not end in .wav, .mp3, .flac, .opus or .pcm: name the format with --format", *out)
			}
			as = ending
		}
	}
	if *out == "" && as != "pcm" {
		return errors.New("audio is played as it arrives and --format is for a file: give -o FILE")
	}
	body := map[string]any{"input": text, "response_format": as}
	for name, value := range map[string]string{"model": *model, "voice": *voice, "instructions": *instructions, "language": *language} {
		if value != "" {
			body[name] = value
		}
	}
	if *speed != 0 {
		body["speed"] = *speed
	}
	if *seed >= 0 {
		body["seed"] = *seed
	}
	raw, _ := json.Marshal(body)
	started := time.Now()
	resp, err := e.gatewayPost(ctx, *key, "/v1/audio/speech", "application/json", raw)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch *out {
	case "":
		rate, _ := strconv.Atoi(resp.Header.Get("X-Audio-Sample-Rate"))
		if rate <= 0 {
			rate = 24000
		}
		p, err := startPlayer(rate, e.errw)
		if err != nil {
			return err
		}
		if _, err := io.Copy(p, resp.Body); err != nil {
			p.stop()
			return err
		}
		return p.finish()
	case "-":
		_, err := io.Copy(e.out, resp.Body)
		return err
	}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(e.errw, "wrote %s, %d bytes in %.1fs\n", *out, n, time.Since(started).Seconds())
	return nil
}

// The name a recording is sent under, which a transcriber reads its format from
func recordingName(path string, data []byte) string {
	if ext := strings.ToLower(filepath.Ext(path)); ext != "" {
		return "recording" + ext
	}
	if audio.IsWAV(data) {
		return "recording.wav"
	}
	return "recording"
}

func readRecording(e *env, path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(e.in)
	}
	return os.ReadFile(path)
}

// Writes out what a recording says through a route that transcribes
func runTranscribe(ctx context.Context, e *env, args []string) error {
	fs := e.flags("transcribe")
	model := fs.String("model", "", "transcription route, the default one when empty")
	language := fs.String("language", "", "the language spoken, when known")
	prompt := fs.String("prompt", "", "words likely to be said, such as names")
	key := fs.String("key", "", "gateway api key, the first configured or the daemon token when empty")
	positional, err := e.parse(fs, args, 1, 1, "transcribe <file | -> [--model M] [--language L] [--prompt P]")
	if err != nil {
		return err
	}
	data, err := readRecording(e, positional[0])
	if err != nil {
		return err
	}
	route := *model
	if route == "" {
		routes, err := e.cl.voices.ListSpeechRoutes(ctx, connect.NewRequest(&v1.ListSpeechRoutesRequest{}))
		if err != nil {
			return err
		}
		if route = routes.Msg.GetDefaultTranscription(); route == "" {
			return errors.New("no ready route transcribes: run a model that does, such as a Whisper or a Parakeet, or name one with --model")
		}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("model", route)
	mw.WriteField("response_format", "json")
	if *language != "" {
		mw.WriteField("language", *language)
	}
	if *prompt != "" {
		mw.WriteField("prompt", *prompt)
	}
	fw, err := mw.CreateFormFile("file", recordingName(positional[0], data))
	if err != nil {
		return err
	}
	fw.Write(data)
	mw.Close()
	resp, err := e.gatewayPost(ctx, *key, "/v1/audio/transcriptions", mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("%s answered no transcript: %w", route, err)
	}
	if e.json {
		data, _ := json.MarshalIndent(map[string]string{"text": strings.TrimSpace(out.Text), "model": route}, "", "  ")
		fmt.Fprintln(e.out, string(data))
		return nil
	}
	fmt.Fprintln(e.out, strings.TrimSpace(out.Text))
	return nil
}

var voiceKindNames = map[v1.VoiceKind]string{v1.VoiceKind_VOICE_KIND_CLONED: "cloned", v1.VoiceKind_VOICE_KIND_DESIGNED: "designed", v1.VoiceKind_VOICE_KIND_PRESET: "preset"}

func clipLength(v *v1.Voice) string {
	if s := v.GetSample().GetSeconds(); s > 0 {
		return fmt.Sprintf("%.1fs", s)
	}
	return "-"
}

func voiceLine(w io.Writer, verb string, v *v1.Voice) {
	fmt.Fprintf(w, "%s %s, %s", verb, v.GetName(), voiceKindNames[v.GetKind()])
	if v.GetSample() != nil {
		fmt.Fprintf(w, ", a clip of %s", clipLength(v))
	}
	if v.GetModel() != "" {
		fmt.Fprintf(w, ", for %s", v.GetModel())
	}
	fmt.Fprintf(w, "\nspeak with it: nebu speak --voice %s \"...\"\n", v.GetName())
}

func runVoicesList(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("voices list"), args, 0, -1, "voices list [words to match]")
	if err != nil {
		return err
	}
	resp, err := e.cl.voices.ListVoices(ctx, connect.NewRequest(&v1.ListVoicesRequest{Query: strings.Join(positional, " ")}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		if len(resp.Msg.GetVoices()) == 0 {
			fmt.Fprintln(w, "no voices. Clone one with nebu voices add, or describe one with nebu voices design")
			return
		}
		var rows [][]string
		for _, v := range resp.Msg.GetVoices() {
			whose := "yours"
			switch {
			case !v.GetMine():
				whose = "shared with you"
			case v.GetShared():
				whose = "yours, shared"
			}
			note := v.GetDescription()
			if v.GetError() != "" {
				note = "cannot speak now: " + v.GetError()
			}
			rows = append(rows, []string{v.GetName(), voiceKindNames[v.GetKind()], cmpOr(v.GetModel(), "any"), cmpOr(v.GetLanguage(), "-"), clipLength(v), whose, note})
		}
		table(w, []string{"NAME", "KIND", "MODEL", "LANGUAGE", "CLIP", "WHOSE", "NOTE"}, rows)
	})
}

func cmpOr(value, otherwise string) string {
	if value == "" {
		return otherwise
	}
	return value
}

func runVoicesShow(ctx context.Context, e *env, args []string) error {
	fs := e.flags("voices show")
	sample := fs.String("sample", "", "write the voice's clip to this WAV file")
	positional, err := e.parse(fs, args, 1, 1, "voices show <voice> [--sample FILE]")
	if err != nil {
		return err
	}
	resp, err := e.cl.voices.GetVoice(ctx, connect.NewRequest(&v1.GetVoiceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	v := resp.Msg.GetVoice()
	if *sample != "" {
		clip, err := e.cl.voices.GetVoiceSample(ctx, connect.NewRequest(&v1.GetVoiceSampleRequest{Id: v.GetId()}))
		if err != nil {
			return err
		}
		if len(clip.Msg.GetData()) == 0 {
			return fmt.Errorf("%s is a preset voice and has no clip", v.GetName())
		}
		if err := os.WriteFile(*sample, clip.Msg.GetData(), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(e.errw, "wrote %s\n", *sample)
	}
	return e.print(resp.Msg, func(w io.Writer) {
		rows := [][]string{{"name", v.GetName()}, {"id", v.GetId()}, {"kind", voiceKindNames[v.GetKind()]}, {"model", cmpOr(v.GetModel(), "any route that can speak it")}}
		for _, f := range [][2]string{{"language", v.GetLanguage()}, {"preset", v.GetPreset()}, {"instructions", v.GetInstructions()}, {"transcript", v.GetTranscript()}, {"description", v.GetDescription()}, {"consent", v.GetConsent()}, {"cannot speak now", v.GetError()}} {
			if f[1] != "" {
				rows = append(rows, []string{f[0], f[1]})
			}
		}
		if s := v.GetSample(); s != nil {
			rows = append(rows, []string{"clip", fmt.Sprintf("%.1fs at %d Hz", s.GetSeconds(), s.GetSampleRate())})
		}
		if v.GetSpeed() != 0 && v.GetSpeed() != 1 {
			rows = append(rows, []string{"speed", strconv.FormatFloat(v.GetSpeed(), 'g', -1, 64)})
		}
		names := make([]string, 0, len(v.GetParams()))
		for name := range v.GetParams() {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			rows = append(rows, []string{name, v.GetParams()[name]})
		}
		shared := "no"
		if v.GetShared() {
			shared = "with every account"
		}
		rows = append(rows, []string{"shared", shared})
		table(w, nil, rows)
	})
}

// The flags every way of making or changing a voice takes, laid over a voice once parsed
type voiceFlags struct {
	model, language, description, consent, instructions, transcript *string
	speed                                                           *float64
	share, private                                                  *bool
	params                                                          *paramList
	fs                                                              *flag.FlagSet
}

// Name=value pairs given by a flag that repeats
type paramList []string

func (p *paramList) String() string     { return strings.Join(*p, ",") }
func (p *paramList) Set(v string) error { *p = append(*p, v); return nil }

func newVoiceFlags(fs *flag.FlagSet) *voiceFlags {
	f := &voiceFlags{fs: fs, params: &paramList{}}
	f.model = fs.String("model", "", "the speech route the voice is for, any that can speak it when empty")
	f.language = fs.String("language", "", "the language the voice speaks unless a request names another")
	f.description = fs.String("description", "", "a note of whose voice it is or what it is for")
	f.share = fs.Bool("share", false, "let every account speak with it")
	f.private = fs.Bool("private", false, "keep it to this account")
	f.consent = fs.String("consent", "", "who agreed to their voice being copied and how, needed to share a cloned voice")
	f.speed = fs.Float64("speed", 0, "speaking rate, 1 when 0")
	fs.Var(f.params, "param", "a setting the speech model takes for this voice as name=value, such as num_inference_steps=16, repeatable")
	return f
}

// Lays the flags given over a voice, leaving what was not given
func (f *voiceFlags) over(v *v1.Voice) error {
	given := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { given[fl.Name] = true })
	for name, to := range map[string]*string{"model": &v.Model, "language": &v.Language, "description": &v.Description, "consent": &v.Consent} {
		if given[name] {
			*to = f.fs.Lookup(name).Value.String()
		}
	}
	if f.instructions != nil && given["instructions"] {
		v.Instructions = *f.instructions
	}
	if f.transcript != nil && given["transcript"] {
		v.Transcript = *f.transcript
	}
	if given["speed"] {
		v.Speed = *f.speed
	}
	if *f.share && *f.private {
		return errors.New("--share and --private cannot both be given")
	}
	if *f.share {
		v.Shared = true
	}
	if *f.private {
		v.Shared = false
	}
	for _, pair := range *f.params {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || name == "" {
			return fmt.Errorf("--param %q is not name=value", pair)
		}
		if v.Params == nil {
			v.Params = map[string]string{}
		}
		if value == "" {
			delete(v.Params, name)
			continue
		}
		v.Params[name] = value
	}
	return nil
}

// The words of a recording, written out by a route that transcribes, for a voice whose maker gave none
func (e *env) transcript(ctx context.Context, sample []byte, language string) (string, error) {
	resp, err := e.cl.voices.TranscribeSample(ctx, connect.NewRequest(&v1.TranscribeSampleRequest{Sample: sample, Language: language}))
	if err != nil {
		return "", fmt.Errorf("the recording has no transcript and none could be written for it (%s): give --transcript with exactly what it says", connect.CodeOf(err).String()+": "+errText(err))
	}
	fmt.Fprintf(e.errw, "transcript by %s: %s\n", resp.Msg.GetModel(), resp.Msg.GetText())
	return resp.Msg.GetText(), nil
}

func errText(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

func runVoicesAdd(ctx context.Context, e *env, args []string) error {
	fs := e.flags("voices add")
	f := newVoiceFlags(fs)
	f.transcript = fs.String("transcript", "", "exactly what the recording says, written out by a transcription route when empty")
	f.instructions = fs.String("instructions", "", "a style laid over the voice, in the words the model takes")
	positional, err := e.parse(fs, args, 2, 2, "voices add <name> <recording | -> [--transcript T] [--language L] [--model M] [--share --consent C]")
	if err != nil {
		return err
	}
	sample, err := readRecording(e, positional[1])
	if err != nil {
		return err
	}
	v := &v1.Voice{Name: positional[0], Kind: v1.VoiceKind_VOICE_KIND_CLONED}
	if err := f.over(v); err != nil {
		return err
	}
	if v.GetTranscript() == "" {
		if v.Transcript, err = e.transcript(ctx, sample, v.GetLanguage()); err != nil {
			return err
		}
	}
	resp, err := e.cl.voices.CreateVoice(ctx, connect.NewRequest(&v1.CreateVoiceRequest{Voice: v, Sample: sample}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { voiceLine(w, "cloned", resp.Msg.GetVoice()) })
}

// The sentence a designed voice is heard saying when none is given
const designText = "Hello. This is how I sound when I read to you, a sentence or two at a time, for as long as you like."

func runVoicesDesign(ctx context.Context, e *env, args []string) error {
	fs := e.flags("voices design")
	f := newVoiceFlags(fs)
	text := fs.String("text", designText, "the sentence the voice says in the clip made for it")
	try := fs.Bool("try", false, "play each take and ask before keeping one")
	positional, err := e.parse(fs, args, 2, -1, "voices design <name> <instructions> [--text T] [--try] [--model M] [--language L]")
	if err != nil {
		return err
	}
	v := &v1.Voice{Name: positional[0], Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: strings.Join(positional[1:], " ")}
	if err := f.over(v); err != nil {
		return err
	}
	var sample []byte
	if *try {
		lines := bufio.NewScanner(e.in)
		for sample == nil {
			take, err := e.cl.voices.PreviewVoice(ctx, connect.NewRequest(&v1.PreviewVoiceRequest{Voice: v, Text: *text}))
			if err != nil {
				return err
			}
			clip, err := audio.ReadWAV(take.Msg.GetAudio())
			if err != nil {
				return err
			}
			p, err := startPlayer(clip.Rate, e.errw)
			if err != nil {
				return err
			}
			p.Write(audio.Encode16(clip.Samples))
			p.finish()
			fmt.Fprint(e.errw, "keep this voice? [y]es, [a]nother take, [n]o: ")
			if !lines.Scan() {
				return errors.New("no answer, the voice was not kept")
			}
			switch strings.ToLower(strings.TrimSpace(lines.Text())) {
			case "y", "yes":
				sample = take.Msg.GetAudio()
			case "n", "no", "q":
				return errors.New("the voice was not kept")
			}
		}
		v.Transcript = *text
	}
	resp, err := e.cl.voices.CreateVoice(ctx, connect.NewRequest(&v1.CreateVoiceRequest{Voice: v, Sample: sample, Text: *text}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { voiceLine(w, "designed", resp.Msg.GetVoice()) })
}

func runVoicesPreset(ctx context.Context, e *env, args []string) error {
	fs := e.flags("voices preset")
	f := newVoiceFlags(fs)
	f.instructions = fs.String("instructions", "", "a style laid over the voice, in the words the model takes")
	positional, err := e.parse(fs, args, 2, 2, "voices preset <name> <the model's name for it> [--model M]")
	if err != nil {
		return err
	}
	v := &v1.Voice{Name: positional[0], Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: positional[1]}
	if err := f.over(v); err != nil {
		return err
	}
	resp, err := e.cl.voices.CreateVoice(ctx, connect.NewRequest(&v1.CreateVoiceRequest{Voice: v}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { voiceLine(w, "named", resp.Msg.GetVoice()) })
}

func runVoicesUpdate(ctx context.Context, e *env, args []string) error {
	fs := e.flags("voices update")
	f := newVoiceFlags(fs)
	f.transcript = fs.String("transcript", "", "exactly what the recording says")
	f.instructions = fs.String("instructions", "", "the design, or a style laid over a cloned voice")
	name := fs.String("name", "", "a new name")
	recording := fs.String("recording", "", "a new recording to speak from")
	positional, err := e.parse(fs, args, 1, 1, "voices update <voice> [--name N] [--recording FILE] [--transcript T] [--description D] [--share | --private]")
	if err != nil {
		return err
	}
	held, err := e.cl.voices.GetVoice(ctx, connect.NewRequest(&v1.GetVoiceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	v := held.Msg.GetVoice()
	given := false
	fs.Visit(func(*flag.Flag) { given = true })
	if !given {
		return errors.New("nothing to change: give at least one flag, such as --description")
	}
	if *name != "" {
		v.Name = *name
	}
	transcribed := v.GetTranscript()
	if err := f.over(v); err != nil {
		return err
	}
	var sample []byte
	if *recording != "" {
		if sample, err = readRecording(e, *recording); err != nil {
			return err
		}
		// A new recording says something else, so the old words go unless new ones came with it
		if v.GetTranscript() == transcribed {
			if v.Transcript, err = e.transcript(ctx, sample, v.GetLanguage()); err != nil {
				return err
			}
		}
	}
	resp, err := e.cl.voices.UpdateVoice(ctx, connect.NewRequest(&v1.UpdateVoiceRequest{Voice: v, Sample: sample}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { voiceLine(w, "updated", resp.Msg.GetVoice()) })
}

func runVoicesRemove(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("voices remove"), args, 1, 1, "voices remove <voice>")
	if err != nil {
		return err
	}
	if _, err := e.cl.voices.DeleteVoice(ctx, connect.NewRequest(&v1.DeleteVoiceRequest{Id: positional[0]})); err != nil {
		return err
	}
	e.text("removed %s\n", positional[0])
	return nil
}

func runVoicesRoutes(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("voices routes"), args, 0, 0, "voices routes"); err != nil {
		return err
	}
	resp, err := e.cl.voices.ListSpeechRoutes(ctx, connect.NewRequest(&v1.ListSpeechRoutesRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		m := resp.Msg
		if len(m.GetSpeech()) == 0 {
			fmt.Fprintln(w, "no ready route speaks. Pull a speech model, such as k2-fsa/OmniVoice, and run it on vllm-omni")
		} else {
			var rows [][]string
			for _, r := range m.GetSpeech() {
				var takes []string
				f := r.GetFamily()
				if f.GetClones() {
					takes = append(takes, "a recording to clone")
				}
				if f.GetDesigns() {
					takes = append(takes, "a design in words")
				}
				if f.GetPresets() || len(r.GetPresets()) > 0 {
					takes = append(takes, "voices of its own")
				}
				mark := ""
				if r.GetName() == m.GetDefaultSpeech() {
					mark = "default"
				}
				rows = append(rows, []string{r.GetName(), cmpOr(f.GetName(), "-"), strings.Join(takes, ", "), strings.Join(r.GetPresets(), ", "), mark})
			}
			table(w, []string{"SPEAKS", "FAMILY", "A VOICE IS", "ITS OWN VOICES", ""}, rows)
			for _, r := range m.GetSpeech() {
				for _, a := range r.GetFamily().GetAttributes() {
					note := ""
					if a.GetNote() != "" {
						note = " (" + a.GetNote() + ")"
					}
					fmt.Fprintf(w, "%s design, %s%s: %s\n", r.GetName(), strings.ToLower(a.GetLabel()), note, strings.Join(a.GetChoices(), ", "))
				}
				if sounds := r.GetFamily().GetSounds(); len(sounds) > 0 {
					fmt.Fprintf(w, "%s sounds a text may hold: %s\n", r.GetName(), strings.Join(sounds, " "))
				}
			}
		}
		if len(m.GetTranscription()) == 0 {
			fmt.Fprintln(w, "no ready route transcribes")
		} else {
			fmt.Fprintf(w, "transcribes: %s (default %s)\n", strings.Join(m.GetTranscription(), ", "), m.GetDefaultTranscription())
		}
		if m.GetDefaultVoice() != "" {
			fmt.Fprintf(w, "default voice: %s\n", m.GetDefaultVoice())
		}
	})
}
