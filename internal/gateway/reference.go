package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/proc"
)

// What a request gives a model to make an image or a video from: pictures, videos and sound. A runtime takes a
// picture as a first frame, a last frame or a reference, a video as its frames with its soundtrack beside them, and
// sound as a WAV file. A request may say which each is, by the runtime's own fields, or name them under
// input_reference and leave the gateway to put each where the model takes it

const (
	// The frame rate a reference video is read at, the one stable-diffusion.cpp reads its own at
	referenceFPS = 24
	// The rate of the silence that stands for the soundtrack of a video without one, between two that have theirs
	silenceRate = 48000
	// The containers a reference may come in, by ffmpeg's names. Playlists and scripts that name other files are not
	// among them, so a reference can make ffmpeg read nothing but itself
	referenceFormats = "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,gif,mpeg,mpegts,flv,asf,ogg,wav,mp3,flac,aac,aiff,caf,w64,amr,apng,image2,png_pipe,jpeg_pipe,webp_pipe"

	kindImage = "image"
	kindVideo = "video"
	kindAudio = "audio"
)

// One thing a request gives a model to work from, and what it is
type reference struct {
	kind string
	data []byte
}

func (r reference) encoded() string { return base64.StdEncoding.EncodeToString(r.data) }

// The bytes of a file a request carries as a data URL or as base64 alone, with the media type its data URL names
func decodeFile(s string) ([]byte, string, error) {
	s = strings.TrimSpace(s)
	mediaType := ""
	if rest, ok := strings.CutPrefix(s, "data:"); ok {
		head, body, found := strings.Cut(rest, ",")
		if !found {
			return nil, "", errors.New("a data URL without its data")
		}
		mediaType, _, _ = strings.Cut(head, ";")
		s = body
	}
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		// Padding left off is still the file
		if data, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "=")); err != nil {
			return nil, "", errors.New("neither a data URL nor base64")
		}
	}
	if len(data) == 0 {
		return nil, "", errors.New("empty")
	}
	return data, strings.ToLower(strings.TrimSpace(mediaType)), nil
}

// Whether a file is a picture, a video or sound, by the media type it came under or else by its own bytes
func kindOf(mediaType string, data []byte) (string, error) {
	for _, t := range []string{mediaType, http.DetectContentType(data)} {
		switch {
		case strings.HasPrefix(t, "image/"):
			return kindImage, nil
		case strings.HasPrefix(t, "video/"):
			return kindVideo, nil
		case strings.HasPrefix(t, "audio/"), t == "application/ogg":
			return kindAudio, nil
		}
	}
	return "", errors.New("neither a picture, a video nor audio by its media type or its bytes")
}

// Reads what a request names under input_reference, one file or a list of them, each a data URL or base64
func readReferences(raw json.RawMessage) ([]reference, error) {
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var many []string
	var one string
	switch {
	case json.Unmarshal(raw, &one) == nil:
		many = []string{one}
	case json.Unmarshal(raw, &many) != nil:
		return nil, bad("input_reference is a file or a list of files, each a data URL or base64")
	}
	out := make([]reference, 0, len(many))
	for i, s := range many {
		data, mediaType, err := decodeFile(s)
		if err != nil {
			return nil, bad("input_reference %d is %v", i+1, err)
		}
		kind, err := kindOf(mediaType, data)
		if err != nil {
			return nil, bad("input_reference %d is %v", i+1, err)
		}
		out = append(out, reference{kind: kind, data: data})
	}
	return out, nil
}

// Puts each reference the request did not say the use of where the model takes it. takes holds what the runtime said
// its model takes, by the runtime's names, and is nil when it said nothing, which leaves every input open.
//
// A video model takes the first picture as its first frame when it takes one and the rest as references, or as its
// last frame when it takes no references. An image model that takes references takes every picture as one, and any
// other starts from the first. Videos and sound are references, for a video model alone
func (m *mediaRequest) place(refs []reference, takes map[string]bool, video bool, model string) error {
	on := func(name string) bool { return takes == nil || takes[name] }
	made := "images"
	if video {
		made = "videos"
	}
	var pictures []reference
	for _, r := range refs {
		switch r.kind {
		case kindImage:
			pictures = append(pictures, r)
		case kindVideo:
			if !video || !on("ref_videos") {
				return bad("model %s does not support video input for %s generation", model, made)
			}
			raw, _ := json.Marshal(r.encoded())
			m.RefVideos = append(m.RefVideos, raw)
		case kindAudio:
			if !video || !on("ref_audios") {
				return bad("model %s does not support audio input for %s generation", model, made)
			}
			m.RefAudios = append(m.RefAudios, r.encoded())
		}
	}
	if len(pictures) == 0 {
		return nil
	}
	if !on("init_image") && !on("ref_images") {
		return bad("model %s supports only text prompts for %s generation. Remove the image input.", model, made)
	}
	if !video && takes != nil && takes["ref_images"] {
		for _, p := range pictures {
			m.RefImages = append(m.RefImages, p.encoded())
		}
		return nil
	}
	if on("init_image") && m.InitImage == "" {
		m.InitImage, pictures = pictures[0].encoded(), pictures[1:]
	}
	if video && !on("ref_images") && on("end_image") && m.EndImage == "" && len(pictures) > 0 {
		m.EndImage, pictures = pictures[0].encoded(), pictures[1:]
	}
	if len(pictures) > 0 && !on("ref_images") {
		frames := "a first frame"
		if video && on("end_image") {
			frames = "a first frame and a last one"
		}
		return bad("model %s accepts only %s. Remove the %d extra images.", model, frames, len(pictures))
	}
	for _, p := range pictures {
		m.RefImages = append(m.RefImages, p.encoded())
	}
	return nil
}

// Reads the videos and the sound a video request gives its model into what the runtime takes: each video as its
// frames, with its soundtrack beside it when it has one and the model takes one, and each piece of sound as a WAV file
func (m *mediaRequest) readClips(ctx context.Context, takes map[string]bool) error {
	sounds := make([]string, len(m.RefVideos))
	for i, raw := range m.RefVideos {
		var frames []string
		if json.Unmarshal(raw, &frames) == nil {
			if len(frames) == 0 {
				return bad("ref_videos %d holds no frames", i+1)
			}
			m.refVideos = append(m.refVideos, frames)
			continue
		}
		var file string
		if err := json.Unmarshal(raw, &file); err != nil {
			return bad("ref_videos %d is neither a video file as a data URL or base64 nor a list of its frames", i+1)
		}
		data, _, err := decodeFile(file)
		if err != nil {
			return bad("ref_videos %d is %v", i+1, err)
		}
		frames, sound, err := readVideo(ctx, data, takes == nil || takes["ref_video_audios"])
		if err != nil {
			return clipError("ref_videos", i, err)
		}
		m.refVideos = append(m.refVideos, frames)
		sounds[i] = sound
	}
	// A soundtrack the request names for a video stands in place of the video's own
	for i, s := range m.RefVideoAudios {
		if i >= len(sounds) {
			return bad("ref_video_audios index %d has no matching video. The request contains %d videos.", i+1, len(sounds))
		}
		wav, err := readSound(ctx, s)
		if err != nil {
			return clipError("ref_video_audios", i, err)
		}
		sounds[i] = wav
	}
	// The runtime pairs soundtracks with videos by their place, so a video without one, ahead of one with, is given silence
	last := -1
	for i, s := range sounds {
		if s != "" {
			last = i
		}
	}
	for i := 0; i <= last; i++ {
		if sounds[i] == "" {
			length := len(m.refVideos[i]) * silenceRate / referenceFPS
			sounds[i] = base64.StdEncoding.EncodeToString(audio.WriteWAV(audio.Clip{Rate: silenceRate, Samples: make([]int16, max(length, 1))}))
		}
		m.refVideoAudios = append(m.refVideoAudios, sounds[i])
	}
	for i, s := range m.RefAudios {
		wav, err := readSound(ctx, s)
		if err != nil {
			return clipError("ref_audios", i, err)
		}
		m.refAudios = append(m.refAudios, wav)
	}
	return nil
}

// A failure to read a clip as the client is told it: a clip that cannot be read is the request's fault, and ffmpeg
// missing is this host's
func clipError(field string, i int, err error) error {
	if errors.Is(err, errNoFFmpeg) {
		return &chat.Failure{Status: http.StatusNotImplemented, Code: chat.CodeServer, Message: fmt.Sprintf("%s %d: %v", field, i+1, err)}
	}
	return bad("%s %d could not be read: %v", field, i+1, err)
}

var errNoFFmpeg = errors.New("ffmpeg is required to read video and non-WAV audio. Install it on this host and add it to PATH.")

// Runs ffmpeg over one file a request carried, kept to that file, answering what ffmpeg said went wrong
func ffmpegOver(ctx context.Context, in string, args ...string) (string, error) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", errNoFFmpeg
	}
	full := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "file,pipe", "-format_whitelist", referenceFormats, "-i", in}, args...)
	cmd := exec.CommandContext(ctx, path, full...)
	cmd.Env = proc.Environ()
	var said bytes.Buffer
	cmd.Stderr = &said
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		lines := strings.Split(strings.TrimSpace(said.String()), "\n")
		return said.String(), fmt.Errorf("ffmpeg: %s", firstOf(strings.TrimSpace(lines[len(lines)-1]), err.Error()))
	}
	return "", nil
}

// A video's frames at the rate the runtime reads a reference video at, each a JPEG file as base64, and its soundtrack
// as a WAV file as base64, empty for a video that has none or when none is asked for
func readVideo(ctx context.Context, data []byte, sound bool) ([]string, string, error) {
	dir, err := os.MkdirTemp("", "nebu-reference-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "video")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, "", err
	}
	if _, err := ffmpegOver(ctx, in, "-map", "0:v:0", "-vf", fmt.Sprintf("fps=%d", referenceFPS), "-q:v", "2", filepath.Join(dir, "frame-%09d.jpg")); err != nil {
		return nil, "", err
	}
	names, err := filepath.Glob(filepath.Join(dir, "frame-*.jpg"))
	if err != nil {
		return nil, "", err
	}
	if len(names) == 0 {
		return nil, "", errors.New("no video frames found")
	}
	sort.Strings(names)
	frames := make([]string, 0, len(names))
	for _, name := range names {
		raw, err := os.ReadFile(name)
		if err != nil {
			return nil, "", err
		}
		frames = append(frames, base64.StdEncoding.EncodeToString(raw))
	}
	if !sound {
		return frames, "", nil
	}
	wav, err := wavOf(ctx, in, dir)
	if err != nil {
		return nil, "", err
	}
	if wav == nil {
		return frames, "", nil
	}
	return frames, base64.StdEncoding.EncodeToString(wav), nil
}

// The sound of a file as a WAV file of 16 bit samples at the file's own rate and channels, nil for a file with no sound in it
func wavOf(ctx context.Context, in, dir string) ([]byte, error) {
	out := filepath.Join(dir, "sound.wav")
	said, err := ffmpegOver(ctx, in, "-vn", "-map", "0:a:0?", "-c:a", "pcm_s16le", "-map_metadata", "-1", "-fflags", "+bitexact", "-flags:a", "+bitexact", "-f", "wav", out)
	if err != nil {
		if strings.Contains(said, "does not contain any stream") {
			return nil, nil
		}
		return nil, err
	}
	return os.ReadFile(out)
}

// A piece of sound a request carries, as the WAV file the runtime reads: its own bytes when it is one already, and
// read through ffmpeg when it is anything else
func readSound(ctx context.Context, s string) (string, error) {
	data, _, err := decodeFile(s)
	if err != nil {
		return "", err
	}
	if plainWAV(data) {
		return base64.StdEncoding.EncodeToString(data), nil
	}
	dir, err := os.MkdirTemp("", "nebu-reference-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "sound")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return "", err
	}
	wav, err := wavOf(ctx, in, dir)
	if err != nil {
		return "", err
	}
	if wav == nil {
		return "", errors.New("no audio found")
	}
	return base64.StdEncoding.EncodeToString(wav), nil
}

// Whether a file is a WAV file of plain samples, whole numbers or floats, which a runtime reads as it is
func plainWAV(b []byte) bool {
	if !audio.IsWAV(b) {
		return false
	}
	for at := 12; at+8 <= len(b); {
		size := int(binary.LittleEndian.Uint32(b[at+4:]))
		if string(b[at:at+4]) == "fmt " {
			if size < 16 || at+8+size > len(b) {
				return false
			}
			format := binary.LittleEndian.Uint16(b[at+8:])
			// The extensible form names its samples further in
			if format == 0xfffe && size >= 40 {
				format = binary.LittleEndian.Uint16(b[at+8+24:])
			}
			return format == 1 || format == 3
		}
		if size < 0 || at+8+size > len(b) {
			return false
		}
		at += 8 + size + size&1
	}
	return false
}
