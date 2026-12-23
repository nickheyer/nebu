package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/audio"
)

// A small picture as a PNG file
func picture(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A file ffmpeg makes from its own test sources, the test skipped on a host without ffmpeg
func made(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg on this host")
	}
	out := filepath.Join(t.TempDir(), name)
	if said, err := exec.Command(ffmpeg, append(append([]string{"-hide_banner", "-loglevel", "error"}, args...), out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg made no %s: %v %s", name, err, said)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Half a second of video at 12 frames a second, with a tone under it or silent
func clip(t *testing.T, sound bool) []byte {
	args := []string{"-f", "lavfi", "-i", "testsrc=duration=0.5:size=64x64:rate=12"}
	if sound {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:duration=0.5", "-c:a", "aac", "-shortest")
	}
	return made(t, "clip.mp4", append(args, "-c:v", "mpeg4")...)
}

func dataURL(mediaType string, data []byte) string {
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// What a model takes decides where a picture named for no use goes: a first frame, a last frame or a reference
func TestReferencesGoWhereTheModelTakesThem(t *testing.T) {
	pic := reference{kind: kindImage, data: []byte("p")}
	p := base64.StdEncoding.EncodeToString(pic.data)
	for name, tc := range map[string]struct {
		takes  map[string]bool
		video  bool
		refs   []reference
		init   string
		end    string
		images int
		videos int
		audios int
		refuse string
	}{
		"references alone":          {takes: map[string]bool{"init_image": false, "ref_images": true, "ref_videos": true, "ref_audios": true}, video: true, refs: []reference{pic, pic, {kind: kindVideo, data: []byte("v")}, {kind: kindAudio, data: []byte("a")}}, images: 2, videos: 1, audios: 1},
		"first frame":               {takes: map[string]bool{"init_image": true}, video: true, refs: []reference{pic}, init: p},
		"first and last frame":      {takes: map[string]bool{"init_image": true, "end_image": true}, video: true, refs: []reference{pic, pic}, init: p, end: p},
		"one frame too many":        {takes: map[string]bool{"init_image": true, "end_image": true}, video: true, refs: []reference{pic, pic, pic}, refuse: "a first frame and a last one"},
		"first frame then the rest": {takes: map[string]bool{"init_image": true, "ref_images": true}, video: true, refs: []reference{pic, pic, pic}, init: p, images: 2},
		"a prompt alone":            {takes: map[string]bool{"init_image": false, "ref_images": false}, video: true, refs: []reference{pic}, refuse: "supports only text prompts"},
		"no video taken":            {takes: map[string]bool{"init_image": true, "ref_videos": false}, video: true, refs: []reference{{kind: kindVideo}}, refuse: "does not support video input"},
		"no audio taken":            {takes: map[string]bool{"init_image": true, "ref_audios": false}, video: true, refs: []reference{{kind: kindAudio}}, refuse: "does not support audio input"},
		"an image edit":             {takes: map[string]bool{"init_image": true, "ref_images": true}, refs: []reference{pic, pic}, images: 2},
		"an image from an image":    {takes: map[string]bool{"init_image": true, "ref_images": false}, refs: []reference{pic}, init: p},
		"a video for an image":      {takes: map[string]bool{"init_image": true}, refs: []reference{{kind: kindVideo}}, refuse: "does not support video input"},
		"a runtime that says none":  {video: true, refs: []reference{pic, pic, {kind: kindVideo, data: []byte("v")}, {kind: kindAudio, data: []byte("a")}}, init: p, images: 1, videos: 1, audios: 1},
	} {
		m := &mediaRequest{}
		err := m.place(tc.refs, tc.takes, tc.video, "draw")
		if tc.refuse != "" {
			if err == nil || !strings.Contains(err.Error(), tc.refuse) {
				t.Errorf("%s: refused with %v, want %q", name, err, tc.refuse)
			}
			continue
		}
		if err != nil || m.InitImage != tc.init || m.EndImage != tc.end || len(m.RefImages) != tc.images || len(m.RefVideos) != tc.videos || len(m.RefAudios) != tc.audios {
			t.Errorf("%s: first %q last %q with %d pictures, %d videos and %d sounds: %v", name, m.InitImage, m.EndImage, len(m.RefImages), len(m.RefVideos), len(m.RefAudios), err)
		}
	}
}

// A file is known for what it is by the media type it came under, or by its own bytes when it came under none
func TestReferenceKinds(t *testing.T) {
	wav := audio.WriteWAV(audio.Clip{Rate: 16000, Samples: make([]int16, 160)})
	raw, _ := json.Marshal([]string{dataURL("image/png", picture(t)), base64.StdEncoding.EncodeToString(picture(t)), dataURL("video/mp4", []byte("not looked at")), base64.StdEncoding.EncodeToString(wav), dataURL("audio/flac", []byte("flac"))})
	refs, err := readReferences(raw)
	if err != nil || len(refs) != 5 || refs[0].kind != kindImage || refs[1].kind != kindImage || refs[2].kind != kindVideo || refs[3].kind != kindAudio || refs[4].kind != kindAudio {
		t.Fatalf("kinds %v %v", refs, err)
	}
	one, _ := json.Marshal(dataURL("image/png", picture(t)))
	if refs, err := readReferences(one); err != nil || len(refs) != 1 {
		t.Fatalf("one file alone: %v %v", refs, err)
	}
	for _, wrong := range []string{`"data:text/plain;base64,aGVsbG8="`, `"!!!"`, `[42]`, `""`} {
		if _, err := readReferences(json.RawMessage(wrong)); err == nil {
			t.Errorf("%s was taken as a reference", wrong)
		}
	}
	if !plainWAV(wav) || plainWAV([]byte("RIFF....WAVEjunk")) || plainWAV(picture(t)) {
		t.Fatal("a plain WAV file is one whose fmt chunk says whole numbers or floats")
	}
}

// A video given to work from reaches the runtime as its frames at the rate the runtime reads one at with its
// soundtrack beside it, sound as a WAV file, and pictures where the model takes them
func TestMediaReferences(t *testing.T) {
	loud, silent := clip(t, true), clip(t, false)
	tone := made(t, "tone.flac", "-f", "lavfi", "-i", "sine=frequency=330:duration=0.25")
	h := newHarness(t)
	s := newSDRecorder(t)
	h.draws(t, s, nil)
	instance := "draw-" + hostOf(s.srv)
	takes := func(inputs map[string]bool) {
		h.inst.mu.Lock()
		h.inst.inputs = map[string]map[string]map[string]bool{instance: {modeVideo: inputs, modeImage: {"init_image": true, "ref_images": false}}}
		h.inst.mu.Unlock()
	}
	body := func(fields map[string]any) string {
		fields["model"], fields["prompt"] = "draw", "a cat"
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	wavs := func(job map[string]any, field string) []audio.Clip {
		t.Helper()
		var out []audio.Clip
		list, _ := job[field].([]any)
		for _, v := range list {
			raw, err := base64.StdEncoding.DecodeString(v.(string))
			if err != nil || !plainWAV(raw) {
				t.Fatalf("%s holds what is no plain WAV file: %v", field, err)
			}
			c, err := audio.ReadWAV(raw)
			if err != nil {
				t.Fatalf("%s: %v", field, err)
			}
			out = append(out, c)
		}
		return out
	}

	// A model that works from references: pictures, a video with its soundtrack, and sound
	takes(map[string]bool{"init_image": false, "end_image": false, "ref_images": true, "ref_videos": true, "ref_audios": true, "ref_video_audios": true})
	h.video(t, body(map[string]any{"input_reference": []string{dataURL("image/png", picture(t)), dataURL("video/mp4", loud), dataURL("audio/flac", tone)}}))
	job := s.last(t)
	videos, _ := job["ref_videos"].([]any)
	if job["init_image"] != nil || len(job["ref_images"].([]any)) != 1 || len(videos) != 1 {
		t.Fatalf("references sent as %v", keys(job))
	}
	// Half a second read at 24 frames a second
	frames, _ := videos[0].([]any)
	if len(frames) < 11 || len(frames) > 13 {
		t.Fatalf("half a second of video became %d frames", len(frames))
	}
	if raw, err := base64.StdEncoding.DecodeString(frames[0].(string)); err != nil || http.DetectContentType(raw) != "image/jpeg" {
		t.Fatalf("a frame is %s: %v", http.DetectContentType(raw), err)
	}
	if tracks := wavs(job, "ref_video_audios"); len(tracks) != 1 || len(tracks[0].Samples) == 0 {
		t.Fatalf("the video's soundtrack: %v", tracks)
	}
	if sounds := wavs(job, "ref_audios"); len(sounds) != 1 || len(sounds[0].Samples) == 0 {
		t.Fatalf("the sound: %v", sounds)
	}

	// A silent video ahead of one with sound is given silence, so each soundtrack stays beside its video, and a
	// soundtrack the request names stands in place of a video's own
	named := audio.WriteWAV(audio.Clip{Rate: 8000, Samples: make([]int16, 800)})
	h.video(t, body(map[string]any{"ref_videos": []any{base64.StdEncoding.EncodeToString(silent), dataURL("video/mp4", loud), []string{base64.StdEncoding.EncodeToString(picture(t))}}}))
	job = s.last(t)
	if videos, _ := job["ref_videos"].([]any); len(videos) != 3 || len(videos[2].([]any)) != 1 {
		t.Fatalf("three videos sent as %v", keys(job))
	}
	if tracks := wavs(job, "ref_video_audios"); len(tracks) != 2 || tracks[0].Rate != silenceRate || len(tracks[1].Samples) == 0 {
		t.Fatalf("soundtracks beside their videos: %d", len(tracks))
	}
	h.video(t, body(map[string]any{"ref_videos": []string{dataURL("video/mp4", loud)}, "ref_video_audios": []string{dataURL("audio/wav", named)}}))
	if tracks := wavs(s.last(t), "ref_video_audios"); len(tracks) != 1 || tracks[0].Rate != 8000 {
		t.Fatalf("a named soundtrack: %v", tracks)
	}

	// A model that takes no soundtrack is sent the frames alone
	takes(map[string]bool{"ref_images": true, "ref_videos": true, "ref_video_audios": false})
	h.video(t, body(map[string]any{"input_reference": dataURL("video/mp4", loud)}))
	if job := s.last(t); job["ref_video_audios"] != nil || len(job["ref_videos"].([]any)) != 1 {
		t.Fatalf("a model taking no soundtrack was sent %v", keys(job))
	}

	// A model that starts from a first frame and ends on a last one
	takes(map[string]bool{"init_image": true, "end_image": true, "ref_images": false, "ref_videos": false})
	h.video(t, body(map[string]any{"input_reference": []string{dataURL("image/png", picture(t)), dataURL("image/png", picture(t))}}))
	if job := s.last(t); job["init_image"] == nil || job["end_image"] == nil || job["ref_images"] != nil {
		t.Fatalf("two frames sent as %v", keys(job))
	}
	for want, fields := range map[string]map[string]any{
		"does not support video input": {"input_reference": dataURL("video/mp4", loud)},
		"could not be read":            {"ref_videos": []string{dataURL("video/mp4", []byte("no video at all"))}},
		"has no matching video":        {"ref_video_audios": []string{dataURL("audio/wav", named)}},
		"neither a picture":            {"input_reference": dataURL("text/plain", []byte("hello"))},
	} {
		if r := h.do(http.MethodPost, "/v1/videos", body(fields)); r.status != http.StatusBadRequest || !strings.Contains(string(r.body), want) {
			t.Fatalf("answered %d %s, want 400 holding %q", r.status, r.body, want)
		}
	}

	// An image made from an image starts from it
	if r := h.do(http.MethodPost, "/v1/images/generations", body(map[string]any{"input_reference": dataURL("image/png", picture(t))})); r.status != http.StatusOK {
		t.Fatalf("image %d: %s", r.status, r.body)
	}
	if job := s.last(t); job["init_image"] == nil || job["ref_images"] != nil {
		t.Fatalf("an image from an image sent %v", keys(job))
	}

	// The model list says what the route takes to work from
	var listed struct {
		Data []struct {
			ID         string              `json:"id"`
			References map[string][]string `json:"references"`
		} `json:"data"`
	}
	json.Unmarshal(h.do(http.MethodGet, "/v1/models", "").body, &listed)
	for _, m := range listed.Data {
		if m.ID == "draw" && (strings.Join(m.References["videos"], ",") != "image" || strings.Join(m.References["images"], ",") != "image") {
			t.Fatalf("draw is listed as taking %v", m.References)
		}
	}
	takes(nil)
	if frames, sound, err := readVideo(context.Background(), silent, true); err != nil || len(frames) == 0 || sound != "" {
		t.Fatalf("a silent video read as %d frames and a soundtrack of %d: %v", len(frames), len(sound), err)
	}
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
