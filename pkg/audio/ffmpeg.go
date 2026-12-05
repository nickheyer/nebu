package audio

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/proc"
)

// How long decoding a recording may take
const decodeTimeout = 30 * time.Second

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
