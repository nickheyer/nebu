// Package voices keeps how to sound: each account's voices and the ones shared with everyone, the clip a voice speaks
// from in the content store.
package voices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// The form every clip is kept in
	sampleType = "audio/wav"
	// What ids open with, which no name may
	idPrefix = "voice_"
	// What a designed voice says in the clip made for it when no sentence is given
	designText = "This is how I sound when I speak. I can read anything you like, in exactly this voice."
)

var (
	// Returned when the caller has no voice of the id or name and none is shared under it
	ErrUnknownVoice = errors.New("unknown voice")
	// Returned when a request is malformed
	ErrVoice = errors.New("invalid voice")
	// Returned when what speaks or transcribes for a voice being made is not there
	ErrUnavailable = errors.New("voice unavailable")

	nameRule = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N} ._-]{0,63}$`)
)

// Speaks and transcribes for voices being made and previewed, through the gateway like any caller
type Speech interface {
	// Speaks text as a WAV clip. The request holds what the speech endpoint takes beside its input and format
	Speak(ctx context.Context, model, text string, fields map[string]any) ([]byte, error)
	// Writes out what a WAV clip says, answering the route that did
	Transcribe(ctx context.Context, model, language string, wav []byte) (string, string, error)
	// The settings a ready speech route lists, false for a route that is not ready
	Settings(ctx context.Context, model string) ([]*v1.Param, bool)
}

// Voices and their clips
type Manager struct {
	DB     *db.DB
	Blobs  *store.Store
	Log    *slog.Logger
	Events *events.Bus
	// Nil until the gateway is up, when designing, previewing and transcribing are refused as unavailable
	Speech Speech
	// The routes a voice falls back to, nil for none set
	Defaults func() *v1.VoiceDefaults
	// Decodes a recording that is not WAV, nil when the host has nothing that can
	Decode func(ctx context.Context, data []byte) (audio.Clip, error)
	// Overridable for tests
	Now func() time.Time
}

// A voice with the clip it speaks from, as a request to speak needs it
type Resolved struct {
	Voice *v1.Voice
	// The clip as a WAV file, nil for a preset
	Clip []byte
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) defaults() *v1.VoiceDefaults {
	if m.Defaults == nil {
		return nil
	}
	return m.Defaults()
}

// The voice as its caller sees it
func shown(row *db.VoiceRow, owner db.ChatOwner) *v1.Voice {
	v := row.Voice
	v.Mine = row.Owner == owner
	if !v.Mine {
		// Whose word a shared voice was copied on is its owner's to read
		v.Consent = ""
	}
	return v
}

// The caller's voices and the shared ones, the caller's first
func (m *Manager) List(ctx context.Context, owner db.ChatOwner) ([]*v1.Voice, error) {
	rows, err := m.DB.ListVoices(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]*v1.Voice, 0, len(rows))
	for _, row := range rows {
		v := shown(row, owner)
		if row.Digest != "" && !m.Blobs.HasBlob(row.Digest) {
			v.Error = "its clip is gone from the store, record it again"
		}
		out = append(out, v)
	}
	return out, nil
}

func (m *Manager) find(ctx context.Context, owner db.ChatOwner, ref string) (*db.VoiceRow, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, fmt.Errorf("%w: a voice is named by its id or its name", ErrVoice)
	}
	row, err := m.DB.FindVoice(ctx, owner, ref)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrUnknownVoice, ref)
	}
	return row, err
}

// One voice by id or name, the caller's own before a shared one
func (m *Manager) Get(ctx context.Context, owner db.ChatOwner, ref string) (*v1.Voice, error) {
	row, err := m.find(ctx, owner, ref)
	if err != nil {
		return nil, err
	}
	return shown(row, owner), nil
}

// The voice a request names with its clip, ErrUnknownVoice when the caller has none of the name and none is shared
func (m *Manager) Resolve(ctx context.Context, owner db.ChatOwner, ref string) (*Resolved, error) {
	row, err := m.find(ctx, owner, ref)
	if err != nil {
		return nil, err
	}
	out := &Resolved{Voice: shown(row, owner)}
	if row.Digest == "" {
		return out, nil
	}
	if out.Clip, err = os.ReadFile(m.Blobs.BlobPath(row.Digest)); err != nil {
		return nil, fmt.Errorf("%w: the clip of voice %s is gone from the store, record it again", ErrUnavailable, row.Voice.GetName())
	}
	return out, nil
}

// The clip a voice speaks from
func (m *Manager) Sample(ctx context.Context, owner db.ChatOwner, ref string) (*v1.VoiceSample, []byte, error) {
	got, err := m.Resolve(ctx, owner, ref)
	if err != nil {
		return nil, nil, err
	}
	if got.Clip == nil {
		return nil, nil, fmt.Errorf("%w: voice %s is built in and has no reference clip", ErrVoice, got.Voice.GetName())
	}
	return got.Voice.GetSample(), got.Clip, nil
}

// A recording as the WAV file a voice keeps: itself when it is one, else what the host decodes it to
func (m *Manager) Normalize(ctx context.Context, data []byte) ([]byte, audio.Clip, error) {
	if len(data) == 0 {
		return nil, audio.Clip{}, fmt.Errorf("%w: the recording is empty", ErrVoice)
	}
	if audio.IsWAV(data) {
		if clip, err := audio.ReadWAV(data); err == nil || m.Decode == nil {
			return data, clip, nil
		}
	}
	if m.Decode == nil {
		return nil, audio.Clip{}, fmt.Errorf("%w: the recording is not WAV. Install ffmpeg on this host to read other audio formats.", ErrVoice)
	}
	clip, err := m.Decode(ctx, data)
	if err != nil {
		return nil, audio.Clip{}, fmt.Errorf("%w: the recording could not be decoded: %v", ErrVoice, err)
	}
	return audio.WriteWAV(clip), clip, nil
}

func sampleOf(c audio.Clip, wav []byte) *v1.VoiceSample {
	return &v1.VoiceSample{MediaType: sampleType, SizeBytes: uint64(len(wav)), Seconds: c.Duration().Seconds(), SampleRate: uint32(c.Rate)}
}

// Checks the fields a caller sets and tidies them in place
func check(v *v1.Voice, share bool) error {
	v.Name = strings.TrimSpace(v.GetName())
	switch {
	case v.Name == "":
		return fmt.Errorf("%w: a voice needs a name", ErrVoice)
	case !nameRule.MatchString(v.Name):
		return fmt.Errorf("%w: invalid name %q. Use up to 64 letters, digits, spaces, dots, dashes or underscores, starting with a letter or digit.", ErrVoice, v.Name)
	case strings.HasPrefix(strings.ToLower(v.Name), idPrefix):
		return fmt.Errorf("%w: a name does not open with %s, which ids do", ErrVoice, idPrefix)
	}
	v.Model, v.Language, v.Transcript, v.Instructions, v.Preset, v.Consent, v.Description = strings.TrimSpace(v.GetModel()), strings.TrimSpace(v.GetLanguage()), strings.TrimSpace(v.GetTranscript()), strings.TrimSpace(v.GetInstructions()), strings.TrimSpace(v.GetPreset()), strings.TrimSpace(v.GetConsent()), strings.TrimSpace(v.GetDescription())
	switch v.GetKind() {
	case v1.VoiceKind_VOICE_KIND_CLONED, v1.VoiceKind_VOICE_KIND_DESIGNED:
	case v1.VoiceKind_VOICE_KIND_PRESET:
		if v.Preset == "" {
			return fmt.Errorf("%w: a preset voice needs the name its model knows it by", ErrVoice)
		}
	default:
		return fmt.Errorf("%w: a voice is cloned, designed or a preset", ErrVoice)
	}
	if v.GetShared() && !share {
		return fmt.Errorf("%w: sharing a voice with every account takes the operate scope", ErrVoice)
	}
	return nil
}

// Makes a voice of the caller's. A cloned one is made from the recording, a designed one from the clip given or one
// spoken now from its instructions, a preset from its name alone. share says whether the caller may share voices
func (m *Manager) Create(ctx context.Context, owner db.ChatOwner, in *v1.Voice, sample []byte, text string, share bool) (*v1.Voice, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: voice is required", ErrVoice)
	}
	v := proto.Clone(in).(*v1.Voice)
	if err := check(v, share); err != nil {
		return nil, err
	}
	tidySettings(v, m.settings(ctx, v.GetModel()))
	wav, err := m.clipFor(ctx, v, sample, text)
	if err != nil {
		return nil, err
	}
	now := timestamppb.New(m.now())
	v.Id, v.CreatedAt, v.UpdatedAt, v.Mine, v.Error = idPrefix+db.NewID(), now, now, false, ""
	digest, err := m.keep(wav)
	if err != nil {
		return nil, err
	}
	if err := m.DB.InsertVoice(ctx, owner, v, digest); err != nil {
		m.release(digest)
		if db.IsDuplicate(err) {
			return nil, fmt.Errorf("%w: you already have a voice named %q", ErrVoice, v.GetName())
		}
		return nil, err
	}
	v.Mine = true
	m.Events.Publish(v1.EventKind_EVENT_KIND_VOICE, v1.EventAction_EVENT_ACTION_CREATED, v.GetId(), nil)
	return v, nil
}

// The clip a voice being made or changed is kept with, setting its sample and, for a design spoken now, its
// transcript. Nil for a preset, which has none
func (m *Manager) clipFor(ctx context.Context, v *v1.Voice, sample []byte, text string) ([]byte, error) {
	switch v.GetKind() {
	case v1.VoiceKind_VOICE_KIND_PRESET:
		if len(sample) > 0 {
			return nil, fmt.Errorf("%w: preset voices use a built-in model voice and do not accept recordings", ErrVoice)
		}
		v.Sample, v.Transcript = nil, ""
		return nil, nil
	case v1.VoiceKind_VOICE_KIND_CLONED:
		if len(sample) == 0 {
			return nil, fmt.Errorf("%w: a cloned voice needs a recording", ErrVoice)
		}
	case v1.VoiceKind_VOICE_KIND_DESIGNED:
		if len(sample) == 0 {
			made, said, err := m.design(ctx, v, text)
			if err != nil {
				return nil, err
			}
			sample, v.Transcript = made, said
		} else if v.GetTranscript() == "" {
			v.Transcript = strings.TrimSpace(text)
		}
	}
	wav, clip, err := m.Normalize(ctx, sample)
	if err != nil {
		return nil, err
	}
	v.Sample = sampleOf(clip, wav)
	return wav, nil
}

// Speaks a design once, answering the clip and the sentence it says
func (m *Manager) design(ctx context.Context, v *v1.Voice, text string) ([]byte, string, error) {
	if text = strings.TrimSpace(text); text == "" {
		text = designText
	}
	wav, err := m.speak(ctx, v, nil, text)
	return wav, text, err
}

// The fields a speech request takes for a voice: instructions, language, speed, its clip and transcript, and its
// settings under extra_params. params are the settings the route lists.
func Fields(v *v1.Voice, clip []byte, params []*v1.Param) map[string]any {
	out := map[string]any{}
	if v.GetKind() == v1.VoiceKind_VOICE_KIND_PRESET {
		out["voice"] = v.GetPreset()
	}
	if s := v.GetInstructions(); s != "" {
		out["instructions"] = s
	}
	if s := v.GetLanguage(); s != "" {
		out["language"] = s
	}
	if len(clip) > 0 {
		out["ref_audio"] = audio.DataURL(clip)
		if s := v.GetTranscript(); s != "" {
			out["ref_text"] = s
		}
	}
	extra := map[string]any{}
	for k, val := range v.GetParams() {
		extra[k] = settingValue(settingOf(params, k), val)
	}
	// A rate kept before the model listed one of its own goes among its settings
	if s := v.GetSpeed(); s != 0 && s != 1 {
		if _, set := extra[speedSetting]; settingOf(params, speedSetting) == nil {
			out["speed"] = s
		} else if !set {
			extra[speedSetting] = s
		}
	}
	if len(extra) > 0 {
		out["extra_params"] = extra
	}
	return out
}

// A setting as its model reads it, a number or a switch where it is written as one
func paramValue(s string) any {
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	}
	var n float64
	var rest string
	if c, _ := fmt.Sscanf(s, "%g%s", &n, &rest); c == 1 {
		return n
	}
	return s
}

// Speaks a text in a voice, its settings checked against the ones its route lists.
func (m *Manager) speak(ctx context.Context, v *v1.Voice, clip []byte, text string) ([]byte, error) {
	if m.Speech == nil {
		return nil, fmt.Errorf("%w: the gateway is not up yet", ErrUnavailable)
	}
	model := v.GetModel()
	if model == "" {
		model = m.defaults().GetSpeechModel()
	}
	params := m.settings(ctx, model)
	if v.GetModel() != "" {
		tidySettings(v, params)
	}
	return m.Speech.Speak(ctx, model, text, Fields(v, clip, params))
}

func (m *Manager) keep(wav []byte) (string, error) {
	if wav == nil {
		return "", nil
	}
	return m.Blobs.PutBlob(wav)
}

// Lets go of a clip no voice was kept with, another voice or a chat file may still hold the same bytes
func (m *Manager) release(digest string) {
	if digest == "" {
		return
	}
	held, err := m.held(digest)
	if err != nil || held {
		return
	}
	if _, err := m.Blobs.Release(digest); err != nil && m.Log != nil {
		m.Log.Warn("voice clip not removed from the store", "digest", digest, "err", err)
	}
}

func (m *Manager) held(digest string) (bool, error) {
	for _, list := range []func(context.Context) ([]string, error){m.DB.VoiceDigests, m.DB.ChatFileDigests} {
		digests, err := list(context.Background())
		if err != nil {
			return false, err
		}
		if slices.Contains(digests, digest) {
			return true, nil
		}
	}
	return false, nil
}

// Changes a voice of the caller's: every field as given, and its clip when a recording comes with them. A voice's
// kind does not change
func (m *Manager) Update(ctx context.Context, owner db.ChatOwner, in *v1.Voice, sample []byte, share bool) (*v1.Voice, error) {
	if in == nil {
		return nil, fmt.Errorf("%w: voice is required", ErrVoice)
	}
	row, err := m.find(ctx, owner, in.GetId())
	if err != nil {
		return nil, err
	}
	if row.Owner != owner {
		return nil, fmt.Errorf("%w: voice %s is shared by another account and theirs to change", ErrVoice, row.Voice.GetName())
	}
	v := proto.Clone(in).(*v1.Voice)
	old := row.Voice
	if v.GetKind() == v1.VoiceKind_VOICE_KIND_UNSPECIFIED {
		v.Kind = old.GetKind()
	}
	if v.GetKind() != old.GetKind() {
		return nil, fmt.Errorf("%w: a voice does not change kind, make another", ErrVoice)
	}
	// Sharing a voice already shared takes no scope again, so its owner can still rename it
	if err := check(v, share || old.GetShared()); err != nil {
		return nil, err
	}
	tidySettings(v, m.settings(ctx, v.GetModel()))
	digest := row.Digest
	v.Sample = old.GetSample()
	if len(sample) > 0 {
		wav, err := m.clipFor(ctx, v, sample, v.GetTranscript())
		if err != nil {
			return nil, err
		}
		if digest, err = m.keep(wav); err != nil {
			return nil, err
		}
	}
	v.Id, v.CreatedAt, v.UpdatedAt, v.Error = old.GetId(), old.GetCreatedAt(), timestamppb.New(m.now()), ""
	found, orphan, err := m.DB.UpdateVoice(ctx, owner, v, digest)
	switch {
	case db.IsDuplicate(err):
		return nil, fmt.Errorf("%w: you already have a voice named %q", ErrVoice, v.GetName())
	case err != nil:
		return nil, err
	case !found:
		return nil, fmt.Errorf("%w %q", ErrUnknownVoice, in.GetId())
	}
	m.release(orphan)
	v.Mine = true
	m.Events.Publish(v1.EventKind_EVENT_KIND_VOICE, v1.EventAction_EVENT_ACTION_UPDATED, v.GetId(), nil)
	return v, nil
}

// Removes a voice of the caller's and its clip with it
func (m *Manager) Delete(ctx context.Context, owner db.ChatOwner, ref string) error {
	row, err := m.find(ctx, owner, ref)
	if err != nil {
		return err
	}
	if row.Owner != owner {
		return fmt.Errorf("%w: voice %s is shared by another account and theirs to remove", ErrVoice, row.Voice.GetName())
	}
	found, orphan, err := m.DB.DeleteVoice(ctx, owner, row.Voice.GetId())
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w %q", ErrUnknownVoice, ref)
	}
	m.release(orphan)
	m.Events.Publish(v1.EventKind_EVENT_KIND_VOICE, v1.EventAction_EVENT_ACTION_DELETED, row.Voice.GetId(), nil)
	return nil
}

// Speaks a sentence in a voice, saved or not. An id alone is the saved voice. An id with more is that voice being
// changed, spoken from its saved clip unless a recording comes with it.
func (m *Manager) Preview(ctx context.Context, owner db.ChatOwner, in *v1.Voice, sample []byte, text string) ([]byte, *v1.VoiceSample, error) {
	if in == nil {
		return nil, nil, fmt.Errorf("%w: voice is required", ErrVoice)
	}
	if text = strings.TrimSpace(text); text == "" {
		return nil, nil, fmt.Errorf("%w: enter text to preview the voice", ErrVoice)
	}
	v := proto.Clone(in).(*v1.Voice)
	var clip []byte
	if v.GetId() != "" {
		got, err := m.Resolve(ctx, owner, v.GetId())
		if err != nil {
			return nil, nil, err
		}
		switch {
		case v.GetKind() == v1.VoiceKind_VOICE_KIND_UNSPECIFIED:
			v = got.Voice
		case v.GetKind() != got.Voice.GetKind():
			return nil, nil, fmt.Errorf("%w: a voice does not change kind, make another", ErrVoice)
		}
		clip = got.Clip
	}
	if len(sample) > 0 {
		wav, _, err := m.Normalize(ctx, sample)
		if err != nil {
			return nil, nil, err
		}
		clip = wav
	}
	if v.GetKind() == v1.VoiceKind_VOICE_KIND_CLONED && clip == nil {
		return nil, nil, fmt.Errorf("%w: a cloned voice is previewed with its recording", ErrVoice)
	}
	if v.GetKind() == v1.VoiceKind_VOICE_KIND_PRESET && strings.TrimSpace(v.GetPreset()) == "" {
		return nil, nil, fmt.Errorf("%w: a preset voice needs the name its model knows it by", ErrVoice)
	}
	wav, err := m.speak(ctx, v, clip, text)
	if err != nil {
		return nil, nil, err
	}
	spoken, err := audio.ReadWAV(wav)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: the speech route returned invalid WAV audio: %v", ErrUnavailable, err)
	}
	return wav, sampleOf(spoken, wav), nil
}

// Writes out what a recording says, with the recording as a voice would keep it
func (m *Manager) Transcribe(ctx context.Context, sample []byte, language string) (string, *v1.VoiceSample, string, error) {
	if m.Speech == nil {
		return "", nil, "", fmt.Errorf("%w: the gateway is not up yet", ErrUnavailable)
	}
	wav, clip, err := m.Normalize(ctx, sample)
	if err != nil {
		return "", nil, "", err
	}
	text, model, err := m.Speech.Transcribe(ctx, m.defaults().GetTranscriptionModel(), language, wav)
	if err != nil {
		return "", nil, "", err
	}
	return strings.TrimSpace(text), sampleOf(clip, wav), model, nil
}
