package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/proc"
)

// How long decoding a recording or sampling video frames may take
const (
	decodeTimeout = 30 * time.Second
	framesTimeout = 2 * time.Minute
)

// The containers a recording may come in, by ffmpeg's names. Playlists and scripts that name other files are not
// among them, so a recording can make ffmpeg read nothing but itself
const decodable = "wav,mp3,ogg,flac,matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,aac,aiff,caf,w64,amr"

// A decoder that runs the host's ffmpeg over a recording, nil when the host has none
func FFmpeg() func(ctx context.Context, data []byte) (Clip, error) {
	path, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil
	}
	return func(ctx context.Context, data []byte) (Clip, error) {
		ctx, cancel := context.WithTimeout(ctx, decodeTimeout)
		defer cancel()
		// A file and not a pipe, since a recording's index may sit at its end
		dir, err := os.MkdirTemp("", "nebu-voice-")
		if err != nil {
			return Clip{}, err
		}
		defer os.RemoveAll(dir)
		in := filepath.Join(dir, "recording")
		if err := os.WriteFile(in, data, 0o600); err != nil {
			return Clip{}, err
		}
		cmd := exec.CommandContext(ctx, path, "-nostdin", "-hide_banner", "-loglevel", "error",
			"-protocol_whitelist", "file,pipe", "-format_whitelist", decodable,
			"-i", in, "-vn", "-map", "0:a:0", "-ac", "1", "-c:a", "pcm_s16le", "-f", "wav", "pipe:1")
		cmd.Env = proc.Environ()
		var out, said bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &limited{w: &said, left: 4 << 10}
		if err := cmd.Run(); err != nil {
			if msg := strings.TrimSpace(said.String()); msg != "" {
				return Clip{}, fmt.Errorf("ffmpeg: %s", lastLine(msg))
			}
			return Clip{}, fmt.Errorf("ffmpeg: %w", err)
		}
		return ReadWAV(out.Bytes())
	}
}

// Encodes WAV bytes through ffmpeg with the supplied output codec/container flags, restricting input to pipe.
func EncodeWAV(ctx context.Context, binary string, args []string, wav []byte) ([]byte, error) {
	if binary == "" {
		var err error
		binary, err = exec.LookPath("ffmpeg")
		if err != nil {
			return nil, fmt.Errorf("ffmpeg not found: %w", err)
		}
	}
	argv := make([]string, 0, len(args)+12)
	argv = append(argv, "-nostdin", "-hide_banner", "-loglevel", "error", "-protocol_whitelist", "pipe", "-f", "wav", "-i", "pipe:0", "-vn")
	argv = append(argv, args...)
	argv = append(argv, "pipe:1")
	cmd := exec.CommandContext(ctx, binary, argv...)
	cmd.Env = proc.Environ()
	cmd.Stdin = bytes.NewReader(wav)
	var out, said bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &limited{w: &said, left: 4 << 10}
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(said.String()); msg != "" {
			return nil, fmt.Errorf("ffmpeg: %s", lastLine(msg))
		}
		return nil, fmt.Errorf("ffmpeg: %w", err)
	}
	if out.Len() == 0 {
		return nil, errors.New("ffmpeg produced empty output")
	}
	return out.Bytes(), nil
}

// Samples up to want evenly spaced PNG frames from a video clip using ffmpeg, restricting input to local files.
func ExtractFrames(ctx context.Context, binary string, data []byte, ext string, want int) ([][]byte, error) {
	if binary == "" {
		binary = "ffmpeg"
	}
	path, err := exec.LookPath(binary)
	if err != nil {
		return nil, fmt.Errorf("ffmpeg not found: %w", err)
	}
	dir, err := os.MkdirTemp("", "nebu-frames-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "input"+safeExt(ext))
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, framesTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-protocol_whitelist", "file", "-i", in, "-vf", "fps=1", "-frames:v", strconv.Itoa(want*4),
		filepath.Join(dir, "frame-%04d.png"))
	cmd.Env = proc.Environ()
	var said bytes.Buffer
	cmd.Stderr = &limited{w: &said, left: 4 << 10}
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(said.String()); msg != "" {
			return nil, fmt.Errorf("ffmpeg: %s", lastLine(msg))
		}
		return nil, fmt.Errorf("ffmpeg: %w", err)
	}
	names, err := filepath.Glob(filepath.Join(dir, "frame-*.png"))
	if err != nil || len(names) == 0 {
		return nil, errors.New("ffmpeg produced no frames")
	}
	sort.Strings(names)
	chosen := Thin(names, want)
	frames := make([][]byte, 0, len(chosen))
	for _, n := range chosen {
		raw, err := os.ReadFile(n)
		if err != nil {
			return nil, err
		}
		frames = append(frames, raw)
	}
	return frames, nil
}

// Selects evenly spaced items, keeping all if the list is shorter than want.
func Thin[T any](items []T, want int) []T {
	if want <= 0 || len(items) <= want {
		return slices.Clone(items)
	}
	if want == 1 {
		return []T{items[len(items)/2]}
	}
	out := make([]T, 0, want)
	for i := 0; i < want; i++ {
		out = append(out, items[i*(len(items)-1)/(want-1)])
	}
	return out
}

func safeExt(ext string) string {
	ext = strings.TrimSpace(ext)
	if !strings.HasPrefix(ext, ".") || len(ext) > 10 {
		return ""
	}
	for _, r := range ext[1:] {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return ext
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[i+1:])
	}
	return s
}

// Keeps the first bytes written and drops the rest, so a runaway child fills no memory
type limited struct {
	w    io.Writer
	left int
}

func (l *limited) Write(p []byte) (int, error) {
	if take := min(len(p), l.left); take > 0 {
		l.w.Write(p[:take])
		l.left -= take
	}
	return len(p), nil
}
