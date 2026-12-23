package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/pkg/audio"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
	"google.golang.org/protobuf/proto"
)

// Keeps voices in memory and answers the gateway's speech, transcription and realtime paths, recording what it was sent
type fakeVoices struct {
	nebuv1connect.UnimplementedVoiceServiceHandler
	mu      sync.Mutex
	held    map[string]*v1.Voice
	creates []*v1.CreateVoiceRequest
	updates []*v1.UpdateVoiceRequest
	// Speech requests as they arrived, and the names recordings were sent to be transcribed under
	spoken []map[string]any
	heard  []string
	// The events a call sent, by type, and the audio it sent in all
	called  []string
	micSent int
}

func tone(seconds float64) []int16 {
	out := make([]int16, int(seconds*24000))
	for i := range out {
		out[i] = int16(8000 * math.Sin(2*math.Pi*220*float64(i)/24000))
	}
	return out
}

func (f *fakeVoices) find(ref string) (*v1.Voice, error) {
	for _, v := range f.held {
		if v.GetId() == ref || v.GetName() == ref {
			return proto.Clone(v).(*v1.Voice), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, errors.New("no voice "+ref))
}

func (f *fakeVoices) ListVoices(context.Context, *connect.Request[v1.ListVoicesRequest]) (*connect.Response[v1.ListVoicesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &v1.ListVoicesResponse{}
	for _, name := range []string{"narrator", "nick", "viv"} {
		if v, ok := f.held[name]; ok {
			out.Voices = append(out.Voices, v)
		}
	}
	return connect.NewResponse(out), nil
}

func (f *fakeVoices) GetVoice(_ context.Context, req *connect.Request[v1.GetVoiceRequest]) (*connect.Response[v1.GetVoiceResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.find(req.Msg.GetId())
	return connect.NewResponse(&v1.GetVoiceResponse{Voice: v}), err
}

func (f *fakeVoices) CreateVoice(_ context.Context, req *connect.Request[v1.CreateVoiceRequest]) (*connect.Response[v1.CreateVoiceResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, proto.Clone(req.Msg).(*v1.CreateVoiceRequest))
	v := proto.Clone(req.Msg.GetVoice()).(*v1.Voice)
	v.Id, v.Mine = "voice_"+v.GetName(), true
	if v.GetKind() != v1.VoiceKind_VOICE_KIND_PRESET {
		v.Sample = &v1.VoiceSample{MediaType: "audio/wav", Seconds: 3, SampleRate: 24000}
	}
	f.held[v.GetName()] = v
	return connect.NewResponse(&v1.CreateVoiceResponse{Voice: v}), nil
}

func (f *fakeVoices) UpdateVoice(_ context.Context, req *connect.Request[v1.UpdateVoiceRequest]) (*connect.Response[v1.UpdateVoiceResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates = append(f.updates, proto.Clone(req.Msg).(*v1.UpdateVoiceRequest))
	return connect.NewResponse(&v1.UpdateVoiceResponse{Voice: req.Msg.GetVoice()}), nil
}

func (f *fakeVoices) DeleteVoice(_ context.Context, req *connect.Request[v1.DeleteVoiceRequest]) (*connect.Response[v1.DeleteVoiceResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.find(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	delete(f.held, v.GetName())
	return connect.NewResponse(&v1.DeleteVoiceResponse{}), nil
}

func (f *fakeVoices) GetVoiceSample(context.Context, *connect.Request[v1.GetVoiceSampleRequest]) (*connect.Response[v1.GetVoiceSampleResponse], error) {
	return connect.NewResponse(&v1.GetVoiceSampleResponse{Data: audio.WriteWAV(audio.Clip{Rate: 24000, Samples: tone(1)})}), nil
}

func (f *fakeVoices) PreviewVoice(_ context.Context, req *connect.Request[v1.PreviewVoiceRequest]) (*connect.Response[v1.PreviewVoiceResponse], error) {
	return connect.NewResponse(&v1.PreviewVoiceResponse{Audio: audio.WriteWAV(audio.Clip{Rate: 24000, Samples: tone(0.5)})}), nil
}

func (f *fakeVoices) TranscribeSample(_ context.Context, req *connect.Request[v1.TranscribeSampleRequest]) (*connect.Response[v1.TranscribeSampleResponse], error) {
	return connect.NewResponse(&v1.TranscribeSampleResponse{Text: "what the recording says", Model: "stt"}), nil
}

func (f *fakeVoices) ListSpeechRoutes(context.Context, *connect.Request[v1.ListSpeechRoutesRequest]) (*connect.Response[v1.ListSpeechRoutesResponse], error) {
	return connect.NewResponse(&v1.ListSpeechRoutesResponse{
		Speech: []*v1.SpeechRoute{{Name: "tts", Runtime: "vllm-omni", Reference: true, Instructions: true, Languages: []string{"en", "zh"},
			Params: []*v1.Param{
				{Name: "num_inference_steps", Label: "Steps", Type: v1.ParamType_PARAM_TYPE_INT, Default: "32", Min: 1, Max: 64, Description: "Fewer are faster"},
				{Name: "emotion", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"calm", "happy"}},
				{Name: "top_k", Type: v1.ParamType_PARAM_TYPE_INT, Min: 1, Max: 100, Unit: "tokens", Names: []*v1.ParamName{{Value: "-1", Label: "No limit"}}},
			},
			Voices: []*v1.ModelVoice{{Name: "Vivian", Label: "Vivian", Language: "zh", Gender: "female"}, {Name: "ryan", Label: "Ryan", Language: "en", Gender: "male", Description: "Steady"}}},
			{Name: "cloud", DefaultVoice: "alloy", AnyVoice: true, Voices: []*v1.ModelVoice{{Name: "alloy", Label: "alloy"}}}},
		DefaultSpeech: "tts", DefaultTranscription: "stt", DefaultVoice: "nick",
		Transcribers: []*v1.TranscriptionRoute{{Name: "stt", Native: true, Runtime: "vllm", Languages: []string{"en", "de"}, Translates: true, Timestamps: true}, {Name: "ears", Runtime: "llamacpp"}},
	}), nil
}

// Mounts the gateway paths the commands reach past the API
func (f *fakeVoices) mount(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/audio/speech", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.spoken = append(f.spoken, req)
		f.mu.Unlock()
		if req["model"] == "broken" {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte(`{"error":{"message":"the speech model fell over"}}`))
			return
		}
		if req["response_format"] == "pcm" {
			w.Header().Set("X-Audio-Sample-Rate", "24000")
			w.Write(audio.Encode16(tone(0.25)))
			return
		}
		w.Write([]byte("an " + req["response_format"].(string) + " file"))
	})
	mux.HandleFunc("POST /v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
		r.ParseMultipartForm(8 << 20)
		_, head, _ := r.FormFile("file")
		f.mu.Lock()
		f.heard = append(f.heard, head.Filename+" by "+r.FormValue("model")+" in "+r.FormValue("language"))
		f.mu.Unlock()
		// Any form but JSON is answered as itself
		if form := r.FormValue("response_format"); form != "json" {
			io.WriteString(w, "the words as "+form+", hinted "+r.FormValue("prompt")+"\n")
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"text": " the words that were said "})
	})
	mux.HandleFunc("GET /v1/realtime", func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{Subprotocols: []string{"realtime"}}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.WriteJSON(map[string]any{"type": "session.created", "session": map[string]any{"id": "sess_1"}})
		answered := false
		for {
			var ev map[string]any
			if conn.ReadJSON(&ev) != nil {
				return
			}
			kind, _ := ev["type"].(string)
			f.mu.Lock()
			if kind != "input_audio_buffer.append" || len(f.called) == 0 || f.called[len(f.called)-1] != kind {
				f.called = append(f.called, kind)
			}
			if kind == "session.update" {
				raw, _ := json.Marshal(ev["session"])
				f.called = append(f.called, string(raw))
			}
			if data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(asString(ev["audio"]))); err == nil {
				f.micSent += len(data)
			}
			heard := f.micSent
			f.mu.Unlock()
			// A second of the microphone, or a typed turn, is a turn: it is answered and the call ends
			typed := kind == "response.create"
			if answered || !typed && heard < 2*24000 {
				continue
			}
			answered = true
			if !typed {
				conn.WriteJSON(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_1", "transcript": "what is the weather"})
			}
			conn.WriteJSON(map[string]any{"type": "response.output_audio_transcript.delta", "item_id": "item_2", "delta": "It is sunny."})
			conn.WriteJSON(map[string]any{"type": "response.output_audio.delta", "item_id": "item_2", "delta": base64.StdEncoding.EncodeToString(audio.Encode16(tone(0.2)))})
			conn.WriteJSON(map[string]any{"type": "response.done", "response": map[string]any{"status": "completed"}})
			if !typed {
				time.Sleep(600 * time.Millisecond)
				conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				return
			}
		}
	})
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// Puts programs on the path that stand for the host's player and recorder: one writing what it is played to a file,
// one answering a file as the microphone
func fakeAudio(t *testing.T, mic []byte) (speaker string) {
	t.Helper()
	dir := t.TempDir()
	speaker = filepath.Join(dir, "played.pcm")
	script := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script("aplay", `exec /bin/cat >> "`+speaker+`"`)
	if mic != nil {
		micFile := filepath.Join(dir, "mic.pcm")
		if err := os.WriteFile(micFile, mic, 0o600); err != nil {
			t.Fatal(err)
		}
		script("arecord", `exec /bin/cat "`+micFile+`"`)
	}
	t.Setenv("PATH", dir)
	return speaker
}

func TestVoicesCommands(t *testing.T) {
	d := startDaemon(t, false)
	dir := t.TempDir()
	recording := filepath.Join(dir, "me.wav")
	wav := audio.WriteWAV(audio.Clip{Rate: 24000, Samples: tone(3)})
	if err := os.WriteFile(recording, wav, 0o600); err != nil {
		t.Fatal(err)
	}

	// A clone with no transcript has one written out for it
	out := d.run(t, "voices", "add", "nick", recording, "--language", "en", "--param", "num_inference_steps=16")
	contains(t, out, "cloned nick", "nebu speak --voice nick")
	sameMessage(t, "clone", d.voices.creates[0], &v1.CreateVoiceRequest{Voice: &v1.Voice{Name: "nick", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Language: "en", Transcript: "what the recording says", Params: map[string]string{"num_inference_steps": "16"}}, Sample: wav})

	d.run(t, "voices", "design", "narrator", "male,", "low", "pitch", "--model", "tts", "--text", "A sentence to keep.")
	sameMessage(t, "design", d.voices.creates[1], &v1.CreateVoiceRequest{Voice: &v1.Voice{Name: "narrator", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male, low pitch", Model: "tts"}, Text: "A sentence to keep."})

	d.run(t, "voices", "preset", "viv", "Vivian", "--model", "tts", "--share")
	sameMessage(t, "preset", d.voices.creates[2], &v1.CreateVoiceRequest{Voice: &v1.Voice{Name: "viv", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "Vivian", Model: "tts", Shared: true}})

	contains(t, d.run(t, "voices", "list"), "NAME", "nick", "cloned", "3.0s", "narrator", "designed", "viv", "preset", "yours, shared")
	clip := filepath.Join(dir, "clip.wav")
	contains(t, d.run(t, "voices", "show", "nick", "--sample", clip), "voice_nick", "what the recording says", "num_inference_steps", "3.0s at 24000 Hz")
	if data, err := os.ReadFile(clip); err != nil || !audio.IsWAV(data) {
		t.Fatalf("the clip written: %v", err)
	}

	// An update changes what its flags name and keeps the rest
	d.run(t, "voices", "update", "nick", "--description", "My own voice", "--share", "--consent", "it is mine", "--param", "num_inference_steps=")
	sameMessage(t, "update", d.voices.updates[0], &v1.UpdateVoiceRequest{Voice: &v1.Voice{Id: "voice_nick", Name: "nick", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Language: "en", Transcript: "what the recording says", Params: map[string]string{},
		Description: "My own voice", Shared: true, Consent: "it is mine", Mine: true, Sample: &v1.VoiceSample{MediaType: "audio/wav", Seconds: 3, SampleRate: 24000}}})
	// A new recording has its words written out again
	d.run(t, "voices", "update", "nick", "--recording", recording, "--name", "nicholas")
	if got := d.voices.updates[1]; got.GetVoice().GetName() != "nicholas" || !bytes.Equal(got.GetSample(), wav) || got.GetVoice().GetTranscript() != "what the recording says" {
		t.Fatalf("update with a recording sent %v", got.GetVoice())
	}

	// A voice's settings are shown with what its route says of them
	d.run(t, "voices", "preset", "tuned", "ryan", "--model", "tts", "--language", "en", "--param", "top_k=-1", "--param", "num_inference_steps=8", "--param", "warmth=3")
	sameMessage(t, "preset with settings", d.voices.creates[3], &v1.CreateVoiceRequest{Voice: &v1.Voice{Name: "tuned", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "ryan", Model: "tts", Language: "en", Params: map[string]string{"top_k": "-1", "num_inference_steps": "8", "warmth": "3"}}})
	shown := d.run(t, "voices", "show", "tuned")
	for _, want := range []string{`setting num_inference_steps\s+8\n`, `setting top_k\s+-1 \(no limit\)`, `setting warmth\s+3\n`} {
		if !regexp.MustCompile(want).MatchString(shown) {
			t.Errorf("voices show lacks %s:\n%s", want, shown)
		}
	}

	// Each route lists its voices and the settings it takes
	routes := d.run(t, "voices", "routes")
	contains(t, routes, "tts (default)", "vllm-omni", "cloned, designed, preset", "en, zh", "cloud", "default voice: nick")
	for _, want := range []string{
		`Vivian\s+zh\s+female`, `ryan\s+en\s+male\s+Steady`,
		`num_inference_steps\s+int\s+32\s+Fewer are faster`, `emotion\s+string\s+calm,happy`,
		`default voice\s+alloy`,
		`stt\s+transcription model\s+vllm\s+en, de\s+timestamps, translates\s+default`, `ears\s+audio chat model\s+llamacpp\s+any\s+-`,
	} {
		if !regexp.MustCompile(want).MatchString(routes) {
			t.Errorf("voices routes lacks %s:\n%s", want, routes)
		}
	}
	contains(t, d.run(t, "voices", "remove", "viv"), "removed viv")

	for _, bad := range [][]string{
		{"voices", "add", "x"},
		{"voices", "add", "x", filepath.Join(dir, "missing.wav")},
		{"voices", "update", "nick"},
		{"voices", "update", "nick", "--share", "--private"},
		{"voices", "add", "x", recording, "--param", "novalue"},
		{"voices", "show", "nobody"},
	} {
		if _, errOut, code := runCLI(t, t.TempDir(), "", d.url, bad...); code == 0 {
			t.Errorf("nebu %s succeeded: %s", strings.Join(bad, " "), errOut)
		}
	}
}

func TestADesignedVoiceIsHeardBeforeItIsKept(t *testing.T) {
	d := startDaemon(t, false)
	speaker := fakeAudio(t, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = stdin })
	io.WriteString(w, "a\ny\n")
	w.Close()
	d.run(t, "voices", "design", "narrator", "female", "--try", "--text", "Hear me.")
	// Two takes were played, and the one said yes to was kept as the voice's clip with the words it says
	played, err := os.ReadFile(speaker)
	if err != nil || len(played) != 2*2*12000 {
		t.Fatalf("%d bytes played: %v", len(played), err)
	}
	got := d.voices.creates[0]
	if !audio.IsWAV(got.GetSample()) || got.GetVoice().GetTranscript() != "Hear me." || got.GetVoice().GetInstructions() != "female" {
		t.Fatalf("kept %v with %d bytes", got.GetVoice(), len(got.GetSample()))
	}
}

func TestSpeakAndTranscribe(t *testing.T) {
	d := startDaemon(t, false)
	dir := t.TempDir()
	file := filepath.Join(dir, "out.mp3")
	d.run(t, "speak", "Hello", "there.", "--voice", "nick", "--speed", "1.2", "-o", file)
	if got, _ := os.ReadFile(file); string(got) != "an mp3 file" {
		t.Fatalf("the file holds %q", got)
	}
	if got := d.voices.spoken[0]; got["input"] != "Hello there." || got["voice"] != "nick" || got["speed"] != 1.2 || got["response_format"] != "mp3" || got["model"] != nil {
		t.Fatalf("spoken as %v", got)
	}
	if out := d.run(t, "speak", "Hi.", "-o", "-", "--format", "wav", "--model", "tts"); out != "an wav file" {
		t.Fatalf("standard output got %q", out)
	}
	// With no file it is played as it arrives, by whatever the host plays audio with
	speaker := fakeAudio(t, nil)
	d.run(t, "speak", "Hello.")
	if played, err := os.ReadFile(speaker); err != nil || len(played) != 12000 {
		t.Fatalf("%d bytes played: %v", len(played), err)
	}
	if got := d.voices.spoken[2]; got["response_format"] != "pcm" {
		t.Fatalf("played from %v", got)
	}
	// A file is asked for in the format its name ends in, whatever that is: the route says whether it makes it
	d.run(t, "speak", "Hi.", "-o", filepath.Join(dir, "out.aac"))
	if got := d.voices.spoken[len(d.voices.spoken)-1]; got["response_format"] != "aac" {
		t.Fatalf("a file of another ending asked as %v", got)
	}
	for _, bad := range [][]string{
		{"speak", "Hi.", "--format", "mp3"},
		{"speak", "Hi.", "--model", "broken", "-o", file},
	} {
		if _, errOut, code := runCLI(t, t.TempDir(), "", d.url, bad...); code == 0 {
			t.Errorf("nebu %s succeeded: %s", strings.Join(bad, " "), errOut)
		}
	}
	if _, errOut, _ := runCLI(t, t.TempDir(), "", d.url, "speak", "Hi.", "--model", "broken", "-o", file); !strings.Contains(errOut, "the speech model fell over") {
		t.Fatalf("a refusal read as %q", errOut)
	}
	// Nothing to play with says what would
	t.Setenv("PATH", t.TempDir())
	if _, errOut, code := runCLI(t, t.TempDir(), "", d.url, "speak", "Hi."); code == 0 || !strings.Contains(errOut, "no audio player is available") {
		t.Fatalf("with no player: %d %q", code, errOut)
	}

	recording := filepath.Join(dir, "said.ogg")
	os.WriteFile(recording, []byte("OggS..."), 0o600)
	if out := d.run(t, "transcribe", recording, "--language", "de"); out != "the words that were said\n" {
		t.Fatalf("transcribed %q", out)
	}
	if d.voices.heard[0] != "recording.ogg by stt in de" {
		t.Fatalf("sent as %q", d.voices.heard[0])
	}
	contains(t, d.run(t, "--json", "transcribe", recording, "--model", "other"), `"model": "other"`, `"text": "the words that were said"`)
	// Subtitles and timed segments print as the route answered them
	if out := d.run(t, "transcribe", recording, "--format", "srt", "--prompt", "Kenobi"); out != "the words as srt, hinted Kenobi\n" {
		t.Fatalf("subtitles came as %q", out)
	}
	if out := d.run(t, "transcribe", recording, "--format", "text"); out != "the words that were said\n" {
		t.Fatalf("text came as %q", out)
	}
	// A form the command does not know is the route's to answer
	if out := d.run(t, "transcribe", recording, "--format", "docx"); out != "the words as docx, hinted \n" {
		t.Fatalf("another form came as %q", out)
	}

	// A request carries settings of its own, each a number or a switch where it reads as one, with a language and a style
	d.run(t, "speak", "Hi.", "--param", "num_inference_steps=8", "--param", "emotion=calm", "--param", "denoise=false", "--language", "de", "--instructions", "whisper", "-o", file)
	last := d.voices.spoken[len(d.voices.spoken)-1]
	extra, _ := last["extra_params"].(map[string]any)
	if extra["num_inference_steps"] != 8.0 || extra["emotion"] != "calm" || extra["denoise"] != false || last["language"] != "de" || last["instructions"] != "whisper" {
		t.Fatalf("spoken with %v", last)
	}
	if _, errOut, code := runCLI(t, t.TempDir(), "", d.url, "speak", "Hi.", "--param", "steps", "-o", file); code == 0 || !strings.Contains(errOut, `--param "steps" is not name=value`) {
		t.Fatalf("a setting with no value: %d %q", code, errOut)
	}
}

func TestTalk(t *testing.T) {
	d := startDaemon(t, false)
	d.gateway.set(func(f *fakeGateway) {
		f.status.Routes = []*v1.Route{{Name: "chat", Status: &v1.RouteStatus{State: v1.RouteState_ROUTE_STATE_READY}}}
	})
	speaker := fakeAudio(t, audio.Encode16(tone(1.5)))
	out := d.run(t, "talk", "chat", "--voice", "nick", "--listen", "stt", "--language", "en", "--system", "Be brief.")
	contains(t, out, "you: what is the weather\n", "chat: It is sunny.\n")
	if played, err := os.ReadFile(speaker); err != nil || len(played) != 2*4800 {
		t.Fatalf("%d bytes played: %v", len(played), err)
	}
	d.voices.mu.Lock()
	called, sent := d.voices.called, d.voices.micSent
	d.voices.mu.Unlock()
	if len(called) < 3 || called[0] != "session.update" || called[2] != "input_audio_buffer.append" || sent < 2*24000 {
		t.Fatalf("the call sent %v and %d bytes of the microphone", called, sent)
	}
	var session map[string]any
	json.Unmarshal([]byte(called[1]), &session)
	in := session["audio"].(map[string]any)["input"].(map[string]any)["transcription"].(map[string]any)
	if session["instructions"] != "Be brief." || in["model"] != "stt" || in["language"] != "en" || session["audio"].(map[string]any)["output"].(map[string]any)["voice"] != "nick" {
		t.Fatalf("the session was set to %v", session)
	}
	// A model nobody serves is refused before anything is dialed
	if _, errOut, code := runCLI(t, t.TempDir(), "", d.url, "talk", "nobody"); code == 0 {
		t.Fatalf("talking with nobody: %s", errOut)
	}
}

func TestTalkWithNoMicrophoneTakesTypedTurns(t *testing.T) {
	d := startDaemon(t, false)
	d.gateway.set(func(f *fakeGateway) {
		f.status.Routes = []*v1.Route{{Name: "chat", Status: &v1.RouteStatus{State: v1.RouteState_ROUTE_STATE_READY}}}
	})
	speaker := fakeAudio(t, nil)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = stdin })
	io.WriteString(w, "what is the weather\n")
	w.Close()
	out, errOut, code := runCLI(t, t.TempDir(), "", d.url, "talk", "chat")
	if code != 0 || !strings.Contains(out, "chat: It is sunny.") || !strings.Contains(errOut, "type what you would say") {
		t.Fatalf("exit %d, out %q, err %q", code, out, errOut)
	}
	if played, err := os.ReadFile(speaker); err != nil || len(played) != 2*4800 {
		t.Fatalf("%d bytes played: %v", len(played), err)
	}
	d.voices.mu.Lock()
	defer d.voices.mu.Unlock()
	if got := strings.Join(d.voices.called, " "); !strings.Contains(got, "conversation.item.create response.create") {
		t.Fatalf("a typed turn sent %v", d.voices.called)
	}
}

func TestASpeechCheckpointIsMeantByItsRepositoryAlone(t *testing.T) {
	speechKind, part, language := v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_COMPONENT, v1.ModelKind_MODEL_KIND_LANGUAGE
	for _, c := range []struct {
		names []string
		kinds map[string]v1.ModelKind
		want  string
	}{
		{[]string{"Q4_K_M"}, map[string]v1.ModelKind{"Q4_K_M": language}, "Q4_K_M"},
		// A speech checkpoint and the codec it loads are two groups and one model
		{[]string{"audio_tokenizer", "default"}, map[string]v1.ModelKind{"default": speechKind, "audio_tokenizer": part}, "default"},
		// Two quantizations are two models, as are a checkpoint and a subdirectory that is no part of it
		{[]string{"Q4_K_M", "Q8_0"}, map[string]v1.ModelKind{"Q4_K_M": language, "Q8_0": language}, ""},
		{[]string{"default", "onnx"}, map[string]v1.ModelKind{"default": language, "onnx": language}, ""},
		{[]string{"default", "audio_tokenizer"}, map[string]v1.ModelKind{"default": speechKind, "audio_tokenizer": language}, ""},
	} {
		if got, _ := soleGroup(c.names, c.kinds); got != c.want {
			t.Errorf("%v is meant by %q, want %q", c.names, got, c.want)
		}
	}
}
