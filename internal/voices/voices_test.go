package voices

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/audio"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/store"
)

// A speech route that answers a tone and remembers what it was asked
type fakeSpeech struct {
	model  string
	text   string
	fields map[string]any
	heard  []byte
	err    error
	// The settings each ready route lists, routes absent here being not ready to say
	settings map[string][]*v1.Param
}

func (f *fakeSpeech) Settings(_ context.Context, model string) ([]*v1.Param, bool) {
	params, ok := f.settings[model]
	return params, ok
}

func (f *fakeSpeech) Speak(_ context.Context, model, text string, fields map[string]any) ([]byte, error) {
	f.model, f.text, f.fields = model, text, fields
	if f.err != nil {
		return nil, f.err
	}
	return recording(16000, 3*time.Second, 0, 0), nil
}

func (f *fakeSpeech) Transcribe(_ context.Context, model, _ string, wav []byte) (string, string, error) {
	f.model, f.heard = model, wav
	if f.err != nil {
		return "", "", f.err
	}
	return "  what was said  ", "stt", nil
}

// A WAV of a tone with silence before and after it
func recording(rate int, d, before, after time.Duration) []byte {
	s := make([]int16, audio.SamplesIn(before, rate))
	for i := range audio.SamplesIn(d, rate) {
		s = append(s, int16(8000*math.Sin(2*math.Pi*220*float64(i)/float64(rate))))
	}
	s = append(s, make([]int16, audio.SamplesIn(after, rate))...)
	return audio.WriteWAV(audio.Clip{Rate: rate, Samples: s})
}

func manager(t *testing.T) (*Manager, *fakeSpeech) {
	t.Helper()
	blobs, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	if len(d.Drift) != 0 {
		t.Fatalf("drift after the migrations: %v", d.Drift)
	}
	speech := &fakeSpeech{}
	return &Manager{DB: d, Blobs: blobs, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Speech: speech, Defaults: func() *v1.VoiceDefaults {
		return &v1.VoiceDefaults{SpeechModel: "tts", TranscriptionModel: "whisper"}
	}}, speech
}

var (
	ann = db.ChatOwner{Provider: "local", Subject: "ann"}
	bob = db.ChatOwner{Provider: "local", Subject: "bob"}
)

func blobCount(t *testing.T, m *Manager) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(m.Blobs.Root(), "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// A recording that is a WAV file is kept as it was made: its own rate, its quiet ends and its whole length
func TestCloneKeepsTheRecording(t *testing.T) {
	m, _ := manager(t)
	ctx := context.Background()
	made := recording(44100, 4*time.Second, time.Second, time.Second)
	v, err := m.Create(ctx, ann, &v1.Voice{Name: " Nick ", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Transcript: " hello there ", Language: "en", Params: map[string]string{"num_step": "16"}}, made, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(v.GetId(), "voice_") || v.GetName() != "Nick" || v.GetTranscript() != "hello there" || !v.GetMine() || v.GetCreatedAt() == nil {
		t.Fatalf("created %v", v)
	}
	s := v.GetSample()
	if s.GetSampleRate() != 44100 || s.GetMediaType() != "audio/wav" || s.GetSeconds() != 6 {
		t.Fatalf("sample %v, want the six seconds recorded at 44.1 kHz", s)
	}
	got, err := m.Resolve(ctx, ann, "Nick")
	if err != nil || got.Voice.GetId() != v.GetId() || !bytes.Equal(got.Clip, made) {
		t.Fatalf("resolve by name: %v %v", got.Voice, err)
	}
	if byID, err := m.Resolve(ctx, ann, v.GetId()); err != nil || byID.Voice.GetName() != "Nick" {
		t.Fatalf("resolve by id: %v", err)
	}
	fields := Fields(got.Voice, got.Clip, nil)
	if fields["ref_text"] != "hello there" || fields["language"] != "en" || !strings.HasPrefix(fields["ref_audio"].(string), "data:audio/wav;base64,") || fields["extra_params"].(map[string]any)["num_step"] != 16.0 {
		t.Fatalf("fields %v", fields)
	}
	if _, has := fields["voice"]; has {
		t.Fatal("a cloned voice was passed by name")
	}
	if _, has := fields["speed"]; has {
		t.Fatal("an unset speed was sent")
	}
}

// A recording is refused only where nothing here can read it. How long a voice's clip may be and how much sound
// it must hold is its model's to say
func TestRecordingsKeptAndRefused(t *testing.T) {
	m, _ := manager(t)
	ctx := context.Background()
	clone := func(name string, data []byte) error {
		_, err := m.Create(ctx, ann, &v1.Voice{Name: name, Kind: v1.VoiceKind_VOICE_KIND_CLONED}, data, "", false)
		return err
	}
	cases := map[string][]byte{
		"needs a recording": nil,
		"Install ffmpeg on this host to read other audio formats": []byte("ID3 this is an mp3, honest"),
	}
	for want, data := range cases {
		if err := clone("x", data); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	if blobCount(t, m) != 0 {
		t.Fatal("a refused recording left a blob behind")
	}
	for name, seconds := range map[string]float64{"short": 1, "quiet": 0, "long": 31} {
		made := recording(24000, time.Duration(seconds*float64(time.Second)), 0, 0)
		if seconds == 0 {
			made = recording(24000, 0, 3*time.Second, 0)
			seconds = 3
		}
		v, err := m.Create(ctx, ann, &v1.Voice{Name: name, Kind: v1.VoiceKind_VOICE_KIND_CLONED}, made, "", false)
		if err != nil || v.GetSample().GetSeconds() != seconds {
			t.Fatalf("%s recording kept %v %v", name, v.GetSample(), err)
		}
	}
	// What ffmpeg, or anything given in its place, decodes is kept at the rate it was decoded to
	m.Decode = func(context.Context, []byte) (audio.Clip, error) {
		c, _ := audio.ReadWAV(recording(48000, 3*time.Second, 0, 0))
		return c, nil
	}
	if v, err := m.Create(ctx, ann, &v1.Voice{Name: "mp3", Kind: v1.VoiceKind_VOICE_KIND_CLONED}, []byte("ID3"), "", false); err != nil || v.GetSample().GetSampleRate() != 48000 {
		t.Fatalf("decoded recording %v %v", v.GetSample(), err)
	}
	m.Decode = func(context.Context, []byte) (audio.Clip, error) {
		return audio.Clip{}, errors.New("moov atom not found")
	}
	if err := clone("bad", []byte("x")); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), "moov atom") {
		t.Fatalf("decoder failure: %v", err)
	}
}

func TestNamesAndFieldsAreChecked(t *testing.T) {
	m, _ := manager(t)
	ctx := context.Background()
	wav := recording(24000, 3*time.Second, 0, 0)
	bad := map[string]*v1.Voice{
		"needs a name": {Kind: v1.VoiceKind_VOICE_KIND_CLONED},
		"Use up to 64 letters, digits, spaces, dots, dashes or underscores": {Name: "a/b", Kind: v1.VoiceKind_VOICE_KIND_CLONED},
		"does not open with voice_":                                         {Name: "Voice_1", Kind: v1.VoiceKind_VOICE_KIND_CLONED},
		"cloned, designed or":                                               {Name: "x"},
		"needs the name its model":                                          {Name: "x", Kind: v1.VoiceKind_VOICE_KIND_PRESET},
		"takes the operate scope":                                           {Name: "x", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Shared: true},
	}
	for want, v := range bad {
		if _, err := m.Create(ctx, ann, v, wav, "", false); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	// A rate and settings of any name and value are the model's to judge
	if v, err := m.Create(ctx, ann, &v1.Voice{Name: "wide", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Speed: 9, Shared: true, Params: map[string]string{"Bad Key": "1", "zonos3.encoder_backend": strings.Repeat("x", 300)}}, wav, "", true); err != nil || v.GetSpeed() != 9 || len(v.GetParams()) != 2 {
		t.Fatalf("a voice of wide settings: %v %v", v, err)
	}
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "x", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian"}, wav, "", false); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), "do not accept recordings") {
		t.Fatalf("a preset with a recording: %v", err)
	}
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "twice", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian"}, nil, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "twice", Kind: v1.VoiceKind_VOICE_KIND_CLONED}, wav, "", false); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), "already have a voice named") {
		t.Fatalf("a second voice of one name: %v", err)
	}
	if blobCount(t, m) != 1 {
		t.Fatalf("refused voices left %d blobs beside the one kept", blobCount(t, m))
	}
	// Another account may use the name
	if _, err := m.Create(ctx, bob, &v1.Voice{Name: "twice", Kind: v1.VoiceKind_VOICE_KIND_CLONED}, wav, "", false); err != nil {
		t.Fatal(err)
	}
}

func TestDesignIsSpokenOnceAndKept(t *testing.T) {
	m, speech := manager(t)
	ctx := context.Background()
	v, err := m.Create(ctx, ann, &v1.Voice{Name: "narrator", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "female, low pitch, british accent", Model: "omnivoice"}, nil, "A sentence to freeze the voice into.", false)
	if err != nil {
		t.Fatal(err)
	}
	if speech.model != "omnivoice" || speech.text != "A sentence to freeze the voice into." || speech.fields["instructions"] != "female, low pitch, british accent" {
		t.Fatalf("the design was spoken as %q by %q with %v", speech.text, speech.model, speech.fields)
	}
	if _, has := speech.fields["ref_audio"]; has {
		t.Fatal("a design not yet made was spoken from a clip")
	}
	if v.GetTranscript() != speech.text || v.GetSample().GetSeconds() < 2.9 || v.GetSample().GetSampleRate() != 16000 {
		t.Fatalf("frozen as %q with %v", v.GetTranscript(), v.GetSample())
	}
	// From then on it speaks from its clip, with its design beside it
	got, err := m.Resolve(ctx, ann, "narrator")
	if err != nil {
		t.Fatal(err)
	}
	fields := Fields(got.Voice, got.Clip, nil)
	if fields["ref_text"] != speech.text || fields["instructions"] != "female, low pitch, british accent" || fields["ref_audio"] == nil {
		t.Fatalf("fields %v", fields)
	}
	// With no model named the default speaks, and with no sentence the stock one is said
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "other", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male"}, nil, "", false); err != nil || speech.model != "tts" || speech.text != designText {
		t.Fatalf("default design spoken by %q as %q: %v", speech.model, speech.text, err)
	}
	// A clip from a preview is kept as it is, nothing spoken again
	speech.text = ""
	v, err = m.Create(ctx, ann, &v1.Voice{Name: "previewed", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male"}, recording(24000, 3*time.Second, 0, 0), "What the preview said.", false)
	if err != nil || speech.text != "" || v.GetTranscript() != "What the preview said." {
		t.Fatalf("previewed design %v spoke %q: %v", v, speech.text, err)
	}
	// A speech route that fails makes no voice
	speech.err = errors.New("boom")
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "failed", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male"}, nil, "", false); err == nil {
		t.Fatal("a design nothing spoke was kept")
	}
	if _, err := m.Get(ctx, ann, "failed"); !errors.Is(err, ErrUnknownVoice) {
		t.Fatalf("get failed: %v", err)
	}
	m.Speech = nil
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "early", Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male"}, nil, "", false); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("design before the gateway is up: %v", err)
	}
}

func TestSharingAndOwnership(t *testing.T) {
	m, _ := manager(t)
	ctx := context.Background()
	wav := recording(24000, 3*time.Second, 0, 0)
	mine, err := m.Create(ctx, ann, &v1.Voice{Name: "house", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Shared: true, Consent: "Ann recorded herself"}, wav, "", true)
	if err != nil {
		t.Fatal(err)
	}
	private, err := m.Create(ctx, ann, &v1.Voice{Name: "private", Kind: v1.VoiceKind_VOICE_KIND_CLONED}, wav, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if blobCount(t, m) != 1 {
		t.Fatalf("two voices of one recording keep %d blobs", blobCount(t, m))
	}
	// Bob sees and speaks with the shared one, not the private one, and reads no consent
	list, err := m.List(ctx, bob)
	if err != nil || len(list) != 1 || list[0].GetName() != "house" || list[0].GetMine() || list[0].GetConsent() != "" {
		t.Fatalf("bob lists %v %v", list, err)
	}
	if got, err := m.Resolve(ctx, bob, "house"); err != nil || len(got.Clip) == 0 {
		t.Fatalf("bob resolves the shared voice: %v", err)
	}
	for _, ref := range []string{"private", private.GetId()} {
		if _, err := m.Resolve(ctx, bob, ref); !errors.Is(err, ErrUnknownVoice) {
			t.Fatalf("bob reached ann's private voice by %s: %v", ref, err)
		}
	}
	// But it is not his to change or remove
	if _, err := m.Update(ctx, bob, &v1.Voice{Id: mine.GetId(), Name: "stolen"}, nil, true); !errors.Is(err, ErrVoice) {
		t.Fatalf("bob changed a shared voice: %v", err)
	}
	if err := m.Delete(ctx, bob, mine.GetId()); !errors.Is(err, ErrVoice) {
		t.Fatalf("bob removed a shared voice: %v", err)
	}
	// His own voice of the same name comes before the shared one
	if _, err := m.Create(ctx, bob, &v1.Voice{Name: "house", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian"}, nil, "", false); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Resolve(ctx, bob, "house"); err != nil || got.Voice.GetKind() != v1.VoiceKind_VOICE_KIND_PRESET || got.Clip != nil {
		t.Fatalf("bob's own house voice: %v %v", got, err)
	}
	if fields := Fields(&v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Speed: 1.5}, nil, nil); fields["voice"] != "vivian" || fields["speed"] != 1.5 {
		t.Fatalf("preset fields %v", fields)
	}
	list, _ = m.List(ctx, bob)
	if len(list) != 2 || !list[0].GetMine() || list[1].GetMine() {
		t.Fatalf("bob's own voice lists first: %v", list)
	}
	// Ann, who shared it without the scope now, may still rename it, and unshare it
	renamed, err := m.Update(ctx, ann, &v1.Voice{Id: mine.GetId(), Name: "home", Shared: true, Consent: "Ann recorded herself"}, nil, false)
	if err != nil || renamed.GetName() != "home" || renamed.GetSample().GetSeconds() == 0 || !renamed.GetCreatedAt().AsTime().Equal(mine.GetCreatedAt().AsTime()) {
		t.Fatalf("rename %v %v", renamed, err)
	}
	if _, err := m.Update(ctx, ann, &v1.Voice{Id: private.GetId(), Name: "private", Shared: true, Consent: "x"}, nil, false); !errors.Is(err, ErrVoice) {
		t.Fatalf("shared without the scope: %v", err)
	}
	if _, err := m.Update(ctx, ann, &v1.Voice{Id: private.GetId(), Name: "home"}, nil, false); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), "already have") {
		t.Fatalf("renamed onto another voice: %v", err)
	}
	if _, err := m.Update(ctx, ann, &v1.Voice{Id: private.GetId(), Name: "private", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "x"}, nil, false); !errors.Is(err, ErrVoice) || !strings.Contains(err.Error(), "change kind") {
		t.Fatalf("changed kind: %v", err)
	}
	// A new recording replaces the clip, and the old bytes stay while the other voice speaks from them
	again, err := m.Update(ctx, ann, &v1.Voice{Id: private.GetId(), Name: "private", Transcript: "new words"}, recording(24000, 5*time.Second, 0, 0), false)
	if err != nil || again.GetSample().GetSeconds() < 4.9 || again.GetTranscript() != "new words" || blobCount(t, m) != 2 {
		t.Fatalf("new recording %v, %d blobs, %v", again.GetSample(), blobCount(t, m), err)
	}
	if err := m.Delete(ctx, ann, "private"); err != nil || blobCount(t, m) != 1 {
		t.Fatalf("removing a voice left %d blobs: %v", blobCount(t, m), err)
	}
	if err := m.Delete(ctx, ann, "home"); err != nil || blobCount(t, m) != 0 {
		t.Fatalf("removing the last voice left %d blobs: %v", blobCount(t, m), err)
	}
	if err := m.Delete(ctx, ann, "home"); !errors.Is(err, ErrUnknownVoice) {
		t.Fatalf("removed twice: %v", err)
	}
	if digests, err := m.DB.VoiceDigests(ctx); err != nil || len(digests) != 0 {
		t.Fatalf("digests left %v %v", digests, err)
	}
}

func TestAClipGoneFromTheStoreIsSaid(t *testing.T) {
	m, _ := manager(t)
	ctx := context.Background()
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "lost", Kind: v1.VoiceKind_VOICE_KIND_CLONED}, recording(24000, 3*time.Second, 0, 0), "", false); err != nil {
		t.Fatal(err)
	}
	digests, _ := m.DB.VoiceDigests(ctx)
	if err := os.Remove(m.Blobs.BlobPath(digests[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Resolve(ctx, ann, "lost"); !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "record it again") {
		t.Fatalf("resolve: %v", err)
	}
	list, err := m.List(ctx, ann)
	if err != nil || len(list) != 1 || list[0].GetError() == "" {
		t.Fatalf("list %v %v", list, err)
	}
}

func TestPreviewAndTranscribe(t *testing.T) {
	m, speech := manager(t)
	ctx := context.Background()
	wav := recording(44100, 3*time.Second, time.Second, 0)
	// A clone not saved yet is spoken from its recording as it was made
	audioOut, sample, err := m.Preview(ctx, ann, &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_CLONED, Transcript: "hi", Model: "omni"}, wav, "Say this.")
	if err != nil || !audio.IsWAV(audioOut) || sample.GetSeconds() < 2.9 || speech.model != "omni" || speech.text != "Say this." || speech.fields["ref_text"] != "hi" {
		t.Fatalf("preview %v %v by %q with %v", sample, err, speech.model, speech.fields)
	}
	if ref, _, ok := audio.ParseDataURL(speech.fields["ref_audio"].(string)); !ok || !bytes.Equal(ref, wav) {
		t.Fatal("the recording went to the speech route as something else")
	}
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_CLONED}, nil, "Say this."); !errors.Is(err, ErrVoice) {
		t.Fatalf("a clone previewed without a recording: %v", err)
	}
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_DESIGNED, Instructions: "male"}, nil, " "); !errors.Is(err, ErrVoice) {
		t.Fatalf("a preview of nothing: %v", err)
	}
	// A saved voice is previewed by id alone
	saved, err := m.Create(ctx, ann, &v1.Voice{Name: "kept", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Transcript: "kept words"}, wav, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Id: saved.GetId()}, nil, "Again."); err != nil || speech.fields["ref_text"] != "kept words" || speech.model != "tts" {
		t.Fatalf("preview of a saved voice by %q with %v: %v", speech.model, speech.fields, err)
	}
	if _, _, err := m.Preview(ctx, bob, &v1.Voice{Id: saved.GetId()}, nil, "Again."); !errors.Is(err, ErrUnknownVoice) {
		t.Fatalf("bob previewed ann's voice: %v", err)
	}

	text, sample, model, err := m.Transcribe(ctx, wav, "en")
	if err != nil || text != "what was said" || model != "stt" || speech.model != "whisper" || sample.GetSampleRate() != 44100 {
		t.Fatalf("transcribe %q by %q asked of %q: %v", text, model, speech.model, err)
	}
	if !bytes.Equal(speech.heard, wav) {
		t.Fatal("the transcription route heard something other than the recording")
	}
	if _, _, _, err := m.Transcribe(ctx, []byte("nope"), ""); !errors.Is(err, ErrVoice) {
		t.Fatalf("transcribe of nothing decodable: %v", err)
	}
}

func TestParamValues(t *testing.T) {
	for in, want := range map[string]any{"16": 16.0, "2.5": 2.5, "true": true, "False": false, "fast": "fast", "1e3x": "1e3x", "": ""} {
		if got := paramValue(in); got != want {
			t.Errorf("%q read as %v, want %v", in, got, want)
		}
	}
}

// The settings of a model that lists one of every kind: a whole number in a range, a number, a switch, a choice, a
// number that names a state beside its range, and words
func listed() []*v1.Param {
	return []*v1.Param{
		{Name: "num_step", Type: v1.ParamType_PARAM_TYPE_INT, Default: "32", Min: 1, Max: 64},
		{Name: "guidance_scale", Type: v1.ParamType_PARAM_TYPE_FLOAT, Max: 10},
		{Name: "denoise", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true"},
		{Name: "emotion", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"calm", "happy"}},
		{Name: "top_k", Type: v1.ParamType_PARAM_TYPE_INT, Min: 1, Max: 100, Names: []*v1.ParamName{{Value: "-1", Label: "No limit"}}},
		{Name: "least", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0.5},
		{Name: "tag", Type: v1.ParamType_PARAM_TYPE_STRING},
	}
}

func TestSettingsAreTidiedAgainstWhatTheModelLists(t *testing.T) {
	m, speech := manager(t)
	speech.settings = map[string][]*v1.Param{"omni": listed()}
	ctx := context.Background()
	keep := func(name, model string, params map[string]string) (*v1.Voice, error) {
		return m.Create(ctx, ann, &v1.Voice{Name: name, Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: model, Params: params}, nil, "", false)
	}
	// A value of another type than the setting, a number outside the range listed and a word that is none of the
	// choices are all kept, the runtime's to judge
	for i, params := range []map[string]string{{"num_step": "7.5"}, {"num_step": "many"}, {"denoise": "yes"}, {"num_step": "0"}, {"num_step": "65"}, {"guidance_scale": "10.5"}, {"guidance_scale": "-1"}, {"emotion": "angry"}, {"top_k": "0"}, {"least": "0.25"}} {
		if _, err := keep("wide"+string(rune('a'+i)), "omni", params); err != nil {
			t.Errorf("%v: %v", params, err)
		}
	}
	// What the model takes is kept, tidied, with a setting it does not list beside it for the runtime to judge
	v, err := keep("good", "omni", map[string]string{"num_step": " 16 ", "guidance_scale": "0", "denoise": "FALSE", "emotion": "calm", "top_k": "-1", "least": "3", "tag": "anything", "not_listed": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if p := v.GetParams(); p["num_step"] != "16" || p["denoise"] != "false" || p["top_k"] != "-1" || p["not_listed"] != "x" || len(p) != 8 {
		t.Fatalf("kept %v", p)
	}
	// A voice for a model that is not running, and one for any model, is kept as it is given: nothing says what they take
	for name, model := range map[string]string{"elsewhere": "gone", "anywhere": ""} {
		if _, err := keep(name, model, map[string]string{"num_step": "0", "emotion": "angry"}); err != nil {
			t.Fatalf("a voice for %q: %v", model, err)
		}
	}
	// A change is kept as a new voice is, and a voice being heard before it is kept is spoken with what it holds
	v.Params["num_step"] = "half"
	if got, err := m.Update(ctx, ann, v, nil, false); err != nil || got.GetParams()["num_step"] != "half" {
		t.Fatalf("an update to a setting of another type: %v %v", got, err)
	}
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: "omni", Params: map[string]string{"denoise": "maybe"}}, nil, "Say this."); err != nil || speech.fields["extra_params"].(map[string]any)["denoise"] != "maybe" {
		t.Fatalf("a preview with a setting of another type: %v, sent %v", err, speech.fields)
	}
}

func TestFieldsWriteSettingsAsTheTypesTheModelLists(t *testing.T) {
	v := &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Params: map[string]string{"num_step": "16", "guidance_scale": "3", "denoise": "false", "tag": "7", "not_listed": "2.5", "word": "soft"}}
	extra := Fields(v, nil, listed())["extra_params"].(map[string]any)
	for name, want := range map[string]any{"num_step": int64(16), "guidance_scale": 3.0, "denoise": false, "tag": "7", "not_listed": 2.5, "word": "soft"} {
		if extra[name] != want {
			t.Errorf("%s written as %#v, want %#v", name, extra[name], want)
		}
	}
	// With nothing said of the model, a setting is a number or a switch where it reads as one
	extra = Fields(v, nil, nil)["extra_params"].(map[string]any)
	if extra["num_step"] != 16.0 || extra["denoise"] != false || extra["tag"] != 7.0 {
		t.Fatalf("with no settings listed: %v", extra)
	}
}

func TestAVoiceHasOneSpeed(t *testing.T) {
	m, speech := manager(t)
	rate := &v1.Param{Name: "speed", Type: v1.ParamType_PARAM_TYPE_FLOAT, Default: "1", Min: 0.5, Max: 2}
	speech.settings = map[string][]*v1.Param{"own": {rate}, "plain": {}}
	ctx := context.Background()
	// A model that lists a speaking rate among its settings keeps the voice's rate there
	v, err := m.Create(ctx, ann, &v1.Voice{Name: "quick", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: "own", Speed: 1.5}, nil, "", false)
	if err != nil || v.GetSpeed() != 0 || v.GetParams()["speed"] != "1.5" {
		t.Fatalf("kept speed %v and settings %v: %v", v.GetSpeed(), v.GetParams(), err)
	}
	fields := Fields(v, nil, []*v1.Param{rate})
	if _, top := fields["speed"]; top || fields["extra_params"].(map[string]any)["speed"] != 1.5 {
		t.Fatalf("the rate went as %v", fields)
	}
	// A rate past the range the model lists is kept, the runtime's to judge
	if _, err := m.Create(ctx, ann, &v1.Voice{Name: "racing", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: "own", Speed: 3}, nil, "", false); err != nil {
		t.Fatalf("a rate past the model's own: %v", err)
	}
	// A model that lists none is sent the speed every OpenAI request may carry
	v, err = m.Create(ctx, ann, &v1.Voice{Name: "brisk", Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: "plain", Speed: 1.5}, nil, "", false)
	if err != nil || v.GetSpeed() != 1.5 || len(v.GetParams()) != 0 {
		t.Fatalf("kept speed %v and settings %v: %v", v.GetSpeed(), v.GetParams(), err)
	}
	if fields := Fields(v, nil, nil); fields["speed"] != 1.5 || fields["extra_params"] != nil {
		t.Fatalf("the rate went as %v", fields)
	}
	// A rate kept before the model listed one still goes where the model reads it
	old := &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Speed: 1.25}
	if fields := Fields(old, nil, []*v1.Param{rate}); fields["speed"] != nil || fields["extra_params"].(map[string]any)["speed"] != 1.25 {
		t.Fatalf("an older voice's rate went as %v", fields)
	}
}

func TestAChangeIsHeardBeforeItIsKept(t *testing.T) {
	m, speech := manager(t)
	speech.settings = map[string][]*v1.Param{"omni": listed()}
	ctx := context.Background()
	wav := recording(24000, 3*time.Second, 0, 0)
	saved, err := m.Create(ctx, ann, &v1.Voice{Name: "kept", Kind: v1.VoiceKind_VOICE_KIND_CLONED, Transcript: "kept words", Model: "omni", Language: "en", Params: map[string]string{"num_step": "32"}}, wav, "", false)
	if err != nil {
		t.Fatal(err)
	}
	// The saved voice as it is being changed: its own clip, in the language, the style and the settings of the draft
	draft := &v1.Voice{Id: saved.GetId(), Kind: v1.VoiceKind_VOICE_KIND_CLONED, Name: "kept", Transcript: "kept words", Model: "omni", Language: "de", Instructions: "whisper", Params: map[string]string{"num_step": "8", "denoise": "false"}}
	if _, _, err := m.Preview(ctx, ann, draft, nil, "Say this."); err != nil {
		t.Fatal(err)
	}
	extra, _ := speech.fields["extra_params"].(map[string]any)
	if speech.model != "omni" || speech.fields["language"] != "de" || speech.fields["instructions"] != "whisper" || extra["num_step"] != int64(8) || extra["denoise"] != false || speech.fields["ref_text"] != "kept words" {
		t.Fatalf("the draft was heard by %q as %v", speech.model, speech.fields)
	}
	if ref, _, ok := audio.ParseDataURL(speech.fields["ref_audio"].(string)); !ok || !audio.IsWAV(ref) {
		t.Fatal("the draft was heard without the voice's clip")
	}
	// Nothing of it was kept
	if got, _ := m.Get(ctx, ann, saved.GetId()); got.GetLanguage() != "en" || got.GetParams()["num_step"] != "32" {
		t.Fatalf("hearing a change kept it: %v", got)
	}
	// A draft does not change what kind of voice it is, and another account's draft of the voice finds none
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Id: saved.GetId(), Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian"}, nil, "Say this."); !errors.Is(err, ErrVoice) {
		t.Fatalf("a draft of another kind: %v", err)
	}
	if _, _, err := m.Preview(ctx, bob, draft, nil, "Say this."); !errors.Is(err, ErrUnknownVoice) {
		t.Fatalf("bob heard ann's voice: %v", err)
	}
	// A voice not saved yet is heard with its settings as well
	if _, _, err := m.Preview(ctx, ann, &v1.Voice{Kind: v1.VoiceKind_VOICE_KIND_PRESET, Preset: "vivian", Model: "omni", Language: "zh", Params: map[string]string{"emotion": "happy"}}, nil, "Say this."); err != nil || speech.fields["voice"] != "vivian" || speech.fields["language"] != "zh" || speech.fields["extra_params"].(map[string]any)["emotion"] != "happy" {
		t.Fatalf("a new voice was heard as %v: %v", speech.fields, err)
	}
}
