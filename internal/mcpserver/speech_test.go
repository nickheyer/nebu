package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// Instances of which the ones named speak, as a checkpoint taking a clip does, and the rest transcribe
type speaking struct {
	noInstances
	speaks string
}

func (s speaking) Audio(id string) ([]string, bool) {
	if strings.HasPrefix(id, s.speaks) {
		return []string{runtimes.CapabilitySpeech}, false
	}
	return []string{runtimes.CapabilityTranscription}, false
}

func (s speaking) Speech(id string) *runtimes.SpeechTraits {
	if !strings.HasPrefix(id, s.speaks) {
		return nil
	}
	return &runtimes.SpeechTraits{Reference: true, Transcript: true, Instructions: true, Language: true, Extras: true, Formats: []string{"wav", "pcm", "mp3"}, Rate: 24000,
		Voices:    []*v1.ModelVoice{{Name: "Vivian", Language: "zh", Gender: "female"}},
		Languages: []string{"en", "zh"},
		Params: []*v1.Param{
			{Name: "num_step", Label: "Steps", Type: v1.ParamType_PARAM_TYPE_INT, Default: "32", Min: 1, Max: 64, Description: "Fewer are faster"},
			{Name: "denoise", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Advanced: true},
		}}
}

func (s speaking) SpeechFamily(id string) string {
	if strings.HasPrefix(id, s.speaks) {
		return "omnivoice"
	}
	return ""
}

// A tone as long as a recording a voice is made from
func tone(seconds float64) []byte {
	samples := make([]int16, int(seconds*24000))
	for i := range samples {
		samples[i] = int16(8000 * math.Sin(2*math.Pi*220*float64(i)/24000))
	}
	return audio.WriteWAV(audio.Clip{Rate: 24000, Samples: samples})
}

func TestSpeechTools(t *testing.T) {
	var mu sync.Mutex
	var asked []map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/speech":
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			json.Unmarshal(raw, &req)
			mu.Lock()
			asked = append(asked, req)
			mu.Unlock()
			// A tenth of a second for every character said
			clip, _ := audio.ReadWAV(tone(float64(len(req["input"].(string))) / 10))
			if req["response_format"] == "pcm" {
				w.Write(audio.Encode16(clip.Samples))
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			w.Write(audio.WriteWAV(clip))
		case "/v1/audio/transcriptions":
			r.ParseMultipartForm(8 << 20)
			_, head, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"text": "heard " + head.Filename + " in " + r.FormValue("language")})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(upstream.Close)
	addr, err := datalayer.ParseAddress(strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	cs := session(t, speaking{speaks: "tts"}, true, func(ctx context.Context, d *Deps) {
		for _, route := range []string{"tts", "stt"} {
			owner := pools.OwnerRef{Kind: pools.OwnerInstance, ID: route + "-1"}
			mem := pools.Membership{Model: pools.ModelKey{SourceID: "hf", Repo: "org/" + route, Group: "default"}, Runtime: "vllm", Protocol: datalayer.AppProtocolHTTP, Concurrency: 8, Metrics: &v1.MetricNames{HealthPath: "/health"}}
			if err := d.Pools.Publish(ctx, owner, mem, []pools.Published{{InstanceID: route + "-1", NodeID: "n1", Address: addr, Ready: true}}); err != nil {
				t.Fatal(err)
			}
			if _, err := d.Pools.NameRoute(ctx, owner, route, pools.RouteSpec{ServedName: route + "-served"}); err != nil {
				t.Fatal(err)
			}
		}
	})
	ctx := context.Background()
	raw := func(name string, args any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return res
	}

	// The routes say what each takes
	routes := call(t, cs, "list_speech_routes", map[string]any{}, "")
	speech := routes["speech"].([]any)[0].(map[string]any)
	voice := speech["voices"].([]any)[0].(map[string]any)
	if speech["name"] != "tts" || speech["runtime"] != "vllm" || speech["reference"] != true || speech["transcript"] != true || routes["default_speech"] != "tts" ||
		voice["name"] != "Vivian" || voice["language"] != "zh" || len(speech["params"].([]any)) != 2 {
		t.Fatalf("speech routes %v", routes)
	}
	if writes := routes["transcribers"].([]any)[0].(map[string]any); writes["name"] != "stt" || writes["native"] != true || routes["default_transcription"] != "stt" {
		t.Fatalf("transcribers: %v", routes["transcribers"])
	}

	// Speaking answers the clip as audio with a note of what it is, with no model named since one route speaks
	res := raw("speak", map[string]any{"text": "Hello there.", "format": "wav"})
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("speak answered %+v", res.Content)
	}
	clip, ok := res.Content[0].(*mcp.AudioContent)
	if !ok || clip.MIMEType != "audio/wav" || !audio.IsWAV(clip.Data) {
		t.Fatalf("speak answered %T", res.Content[0])
	}
	var note map[string]any
	json.Unmarshal([]byte(res.Content[1].(*mcp.TextContent).Text), &note)
	if note["seconds"] != 1.2 || note["media_type"] != "audio/wav" || note["trace"] == "" {
		t.Fatalf("speak noted %v", note)
	}
	// What is said and the format it is asked in are the route's to judge
	if res := raw("speak", map[string]any{"text": "Hi.", "format": "aiff"}); res.IsError {
		t.Fatalf("speak in a format of the route's: %v", res.Content[0])
	}
	mu.Lock()
	whole := asked[len(asked)-1]
	mu.Unlock()
	if whole["response_format"] != "aiff" || whole["input"] != "Hi." {
		t.Fatalf("the route was asked %v", whole)
	}
	call(t, cs, "speak", map[string]any{"text": "Hi.", "model": "nobody"}, "nobody")

	// A recording is written out, from base64, and its format read from its own bytes
	sample := base64.StdEncoding.EncodeToString(tone(3))
	heard := call(t, cs, "transcribe", map[string]any{"audio": sample, "language": "en"}, "")
	if heard["text"] != "heard recording.wav in en" || heard["model"] != "stt" {
		t.Fatalf("transcribed %v", heard)
	}
	call(t, cs, "transcribe", map[string]any{}, "as base64 in audio")
	call(t, cs, "transcribe", map[string]any{"audio": "@@"}, "not base64")
	call(t, cs, "transcribe", map[string]any{"url": "file:///etc/passwd"}, "no http or https link")

	// A voice is cloned from a recording, its words written out for it when none are given
	made := call(t, cs, "create_voice", map[string]any{"name": "nick", "sample": sample, "language": "en"}, "")["voice"].(map[string]any)
	if made["kind"] != "VOICE_KIND_CLONED" || made["transcript"] != "heard sample.wav in en" || made["sample"].(map[string]any)["sample_rate"] != float64(24000) || made["mine"] != true {
		t.Fatalf("made %v", made)
	}
	call(t, cs, "create_voice", map[string]any{"name": "nick", "sample": sample, "transcript": "x"}, "already have a voice named")
	call(t, cs, "create_voice", map[string]any{"name": "nobody"}, "give a recording to clone")
	call(t, cs, "create_voice", map[string]any{"sample": sample}, "needs a name")
	preset := call(t, cs, "create_voice", map[string]any{"name": "viv", "preset": "Vivian", "model": "tts"}, "")["voice"].(map[string]any)
	if preset["kind"] != "VOICE_KIND_PRESET" {
		t.Fatalf("preset %v", preset)
	}
	// A voice keeps settings for its model as they are given, and a request carries its own over them
	slow := call(t, cs, "create_voice", map[string]any{"name": "slow", "preset": "Vivian", "model": "tts", "params": map[string]any{"num_step": "many"}}, "")["voice"].(map[string]any)
	if slow["params"].(map[string]any)["num_step"] != "many" {
		t.Fatalf("kept settings %v", slow["params"])
	}
	tuned := call(t, cs, "create_voice", map[string]any{"name": "tuned", "preset": "Vivian", "model": "tts", "params": map[string]any{"num_step": 48, "denoise": false}}, "")["voice"].(map[string]any)
	if got := tuned["params"].(map[string]any); got["num_step"] != "48" || got["denoise"] != "false" {
		t.Fatalf("kept settings %v", got)
	}
	if res := raw("speak", map[string]any{"text": "Hello with settings.", "voice": "tuned", "format": "wav", "params": map[string]any{"num_step": 8}}); res.IsError {
		t.Fatalf("speak with settings: %v", res.Content[0])
	}
	mu.Lock()
	sent, _ := asked[len(asked)-1]["extra_params"].(map[string]any)
	named := asked[len(asked)-1]["voice"]
	mu.Unlock()
	if sent["num_step"] != 8.0 || sent["denoise"] != false || named != "Vivian" {
		t.Fatalf("spoken in %v with settings %v", named, sent)
	}
	call(t, cs, "update_voice", map[string]any{"id": "tuned", "params": map[string]any{"num_step": "many"}}, "")
	call(t, cs, "update_voice", map[string]any{"id": "tuned", "params": map[string]any{"num_step": []int{1}}}, "neither a number, a switch nor words")
	call(t, cs, "delete_voice", map[string]any{"id": "tuned"}, "")
	call(t, cs, "delete_voice", map[string]any{"id": "slow"}, "")
	// A designed voice is spoken once from its instructions and kept as the clip it made
	designed := call(t, cs, "create_voice", map[string]any{"name": "narrator", "instructions": "male, low pitch", "model": "tts", "text": "This is the sentence a designed voice is kept saying."}, "")["voice"].(map[string]any)
	if designed["kind"] != "VOICE_KIND_DESIGNED" || designed["transcript"] != "This is the sentence a designed voice is kept saying." || designed["sample"] == nil {
		t.Fatalf("designed %v", designed)
	}

	// Speaking in a kept voice sends its clip and its words to the runtime
	mu.Lock()
	asked = nil
	mu.Unlock()
	if res := raw("speak", map[string]any{"text": "Hello again.", "voice": "nick", "format": "wav"}); res.IsError {
		t.Fatalf("speak in a voice: %v", res.Content[0])
	}
	mu.Lock()
	last := asked[len(asked)-1]
	mu.Unlock()
	if !strings.HasPrefix(last["ref_audio"].(string), "data:audio/wav;base64,") || last["ref_text"] != "heard sample.wav in en" || last["language"] != "en" || last["voice"] != nil {
		t.Fatalf("spoken in a voice as %v", last["ref_text"])
	}

	// Only what an update names changes
	changed := call(t, cs, "update_voice", map[string]any{"id": "nick", "description": "My own voice", "speed": 1.1}, "")["voice"].(map[string]any)
	if changed["description"] != "My own voice" || changed["speed"] != 1.1 || changed["transcript"] != made["transcript"] || changed["language"] != "en" || changed["id"] != made["id"] {
		t.Fatalf("updated %v", changed)
	}
	if got := call(t, cs, "get_voice", map[string]any{"id": made["id"]}, "")["voice"].(map[string]any); got["name"] != "nick" || got["description"] != "My own voice" {
		t.Fatalf("fetched %v", got)
	}
	if list := call(t, cs, "list_voices", map[string]any{"query": "own"}, "")["voices"].([]any); len(list) != 1 {
		t.Fatalf("listed %v", list)
	}
	// A kept voice's own clip can be written out
	if heard := call(t, cs, "transcribe", map[string]any{"voice": "nick"}, ""); heard["text"] != "heard recording.wav in" {
		t.Fatalf("a voice's clip transcribed as %v", heard)
	}
	call(t, cs, "delete_voice", map[string]any{"id": "nick"}, "")
	call(t, cs, "get_voice", map[string]any{"id": "nick"}, "nick")
	if list := call(t, cs, "list_voices", map[string]any{}, "")["voices"].([]any); len(list) != 2 {
		t.Fatalf("after a delete %d voices", len(list))
	}
}
