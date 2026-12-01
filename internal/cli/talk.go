package cli

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// The rate a call's audio crosses at, both ways
	talkRate = 24000
	// How much of the microphone one event carries
	talkFrame = 100 * time.Millisecond
	// How long after the speakers fall quiet the microphone stays shut, for the room to fall quiet too
	talkTail = 350 * time.Millisecond
)

// Plays a call's answers without holding up the reading of its events, and drops what is queued when the answer is
// talked over
type playback struct {
	errw  io.Writer
	queue chan talkChunk
	// Closed once everything queued was handed to the player
	done chan struct{}
	mu   sync.Mutex
	p    *player
	// Bumped when an answer is cut off, so that what was queued of it is dropped
	gen int
	// When what was written so far will have played, and when the answer playing began and how much of it was written
	until   time.Time
	began   time.Time
	written time.Duration
	failed  error
}

type talkChunk struct {
	gen  int
	data []byte
}

func newPlayback(errw io.Writer) *playback {
	b := &playback{errw: errw, queue: make(chan talkChunk, 4096), done: make(chan struct{})}
	go b.run()
	return b
}

func (b *playback) run() {
	defer close(b.done)
	for chunk := range b.queue {
		b.mu.Lock()
		if chunk.gen != b.gen || b.failed != nil {
			b.mu.Unlock()
			continue
		}
		if b.p == nil {
			p, err := startPlayer(talkRate, b.errw)
			if err != nil {
				b.failed = err
				b.mu.Unlock()
				fmt.Fprintln(b.errw, err)
				continue
			}
			b.p = p
		}
		p := b.p
		length := time.Duration(len(chunk.data)/2) * time.Second / talkRate
		now := time.Now()
		if b.until.Before(now) {
			b.until, b.began, b.written = now, now, 0
		}
		b.until = b.until.Add(length)
		b.written += length
		b.mu.Unlock()
		// A player that went away is started again by the next chunk
		if _, err := p.Write(chunk.data); err != nil {
			b.mu.Lock()
			if b.p == p {
				b.p = nil
			}
			b.mu.Unlock()
		}
	}
}

// Queues more of the answer
func (b *playback) play(data []byte) {
	b.mu.Lock()
	gen := b.gen
	b.mu.Unlock()
	select {
	case b.queue <- talkChunk{gen: gen, data: data}:
	default:
	}
}

// Whether the speakers are sounding, or only just stopped
func (b *playback) sounding() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return time.Now().Before(b.until.Add(talkTail))
}

// Stops the answer where it is and says how much of it had played
func (b *playback) cut() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gen++
	played := min(time.Since(b.began), b.written)
	if b.until.Before(time.Now()) {
		played = b.written
	}
	if b.p != nil {
		p := b.p
		b.p = nil
		go p.stop()
	}
	b.until, b.written = time.Time{}, 0
	return played
}

// Ends the player: at once when the call was hung up, after what is queued has played when it ended by itself
func (b *playback) close(hungUp bool) {
	if hungUp {
		b.cut()
	}
	close(b.queue)
	<-b.done
	b.mu.Lock()
	p := b.p
	b.p = nil
	b.mu.Unlock()
	if p != nil {
		p.finish()
	}
}

// Starts the first recorder the host has, answering its samples as they come
func startRecorder(ctx context.Context, errw io.Writer) (io.ReadCloser, *exec.Cmd, error) {
	var names []string
	for _, r := range recorders {
		names = append(names, r.name)
		path, err := exec.LookPath(r.name)
		if err != nil {
			continue
		}
		cmd := exec.CommandContext(ctx, path, r.args(strconv.Itoa(talkRate))...)
		cmd.Stderr = errw
		out, err := cmd.StdoutPipe()
		if err != nil {
			return nil, nil, err
		}
		if err := cmd.Start(); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", r.name, err)
		}
		return out, cmd, nil
	}
	return nil, nil, fmt.Errorf("nothing here records the microphone (one of %s)", strings.Join(names, ", "))
}

// What the call and the programs it runs all write their complaints to, one at a time
type sharedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *sharedWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

// One event of a call, the members this client reads
type talkEvent struct {
	Type       string `json:"type"`
	Delta      string `json:"delta"`
	Transcript string `json:"transcript"`
	ItemID     string `json:"item_id"`
	Error      *struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
	Response *struct {
		Status  string `json:"status"`
		Details *struct {
			Reason string `json:"reason"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"status_details"`
	} `json:"response"`
}

// Holds a spoken conversation with a model from the terminal: the microphone in, the speakers out, both sides' words
// printed as they are said
func runTalk(ctx context.Context, e *env, args []string) error {
	fs := e.flags("talk")
	voice := fs.String("voice", "", "the voice it answers in, by name or id")
	listen := fs.String("listen", "", "the route that writes out what you say, the default one when empty")
	speak := fs.String("speak", "", "the route that speaks its answers, the voice's own or the default one when empty")
	system := fs.String("system", "", "instructions for the model, in place of the ones a spoken conversation has")
	language := fs.String("language", "", "the language you speak, when known")
	headphones := fs.Bool("headphones", false, "keep the microphone open while it speaks, so that talking over it stops it. Without headphones it would hear itself")
	written := fs.Bool("text", false, "answers written, not spoken")
	key := fs.String("key", "", "gateway api key, the first configured or the daemon token when empty")
	positional, err := e.parse(fs, args, 1, 1, "talk <model> [--voice V] [--listen ROUTE] [--speak ROUTE] [--system S] [--language L] [--headphones] [--text]")
	if err != nil {
		return err
	}
	model := positional[0]
	if err := e.routeReady(ctx, model); err != nil {
		return err
	}
	errw := &sharedWriter{w: e.errw}
	base := e.gatewayBase(ctx)
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second, Subprotocols: []string{"realtime"}}
	if t, ok := e.transport(base).(*http.Transport); ok {
		dialer.TLSClientConfig = t.TLSClientConfig
	}
	header := http.Header{}
	if k := e.gatewayKey(*key); k != "" {
		header.Set("Authorization", "Bearer "+k)
	}
	conn, resp, err := dialer.DialContext(ctx, "ws"+strings.TrimPrefix(base, "http")+"/v1/realtime?model="+url.QueryEscape(model), header)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if msg := errorMessage(raw); msg != "" {
				return errors.New(msg)
			}
		}
		return err
	}
	defer conn.Close()
	var writing sync.Mutex
	send := func(event map[string]any) error {
		writing.Lock()
		defer writing.Unlock()
		conn.SetWriteDeadline(time.Now().Add(20 * time.Second))
		return conn.WriteJSON(event)
	}

	in := map[string]any{}
	if *listen != "" || *language != "" {
		transcription := map[string]any{}
		if *listen != "" {
			transcription["model"] = *listen
		}
		if *language != "" {
			transcription["language"] = *language
		}
		in["transcription"] = transcription
	}
	out := map[string]any{}
	if *voice != "" {
		out["voice"] = *voice
	}
	if *speak != "" {
		out["model"] = *speak
	}
	session := map[string]any{"audio": map[string]any{"input": in, "output": out}}
	if *system != "" {
		session["instructions"] = *system
	}
	if *written {
		session["output_modalities"] = []string{"text"}
	}
	if err := send(map[string]any{"type": "session.update", "session": session}); err != nil {
		return err
	}

	events := make(chan talkEvent, 256)
	closed := make(chan error, 1)
	go func() {
		for {
			var ev talkEvent
			if err := conn.ReadJSON(&ev); err != nil {
				closed <- err
				return
			}
			events <- ev
		}
	}()

	speakers := newPlayback(errw)
	hungUp := false
	defer func() { speakers.close(hungUp) }()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mic, recorder, err := startRecorder(ctx, errw)
	if err != nil {
		fmt.Fprintf(errw, "%v, so type what you would say\n", err)
	} else {
		defer recorder.Wait()
		defer cancel()
		go func() {
			frame := make([]byte, 2*talkRate*int(talkFrame/time.Millisecond)/1000)
			for {
				if _, err := io.ReadFull(mic, frame); err != nil {
					return
				}
				// Without headphones the microphone hears the speakers, and the model would be answering itself
				if !*headphones && speakers.sounding() {
					continue
				}
				if send(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(frame)}) != nil {
					return
				}
			}
		}()
	}

	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(e.in)
		sc.Buffer(make([]byte, 1<<20), math.MaxInt)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt)
	defer signal.Stop(sigs)
	fmt.Fprintf(errw, "talking with %s. Speak, or type a line. Enter alone stops an answer, ctrl-c hangs up\n", model)

	// The item being spoken, whether a line of the answer is open on the terminal, and whether an answer was asked
	// for and has not ended
	answering, speaking, awaited := "", false, false
	endLine := func() {
		if speaking {
			fmt.Fprintln(e.out)
			speaking = false
		}
	}
	interrupt := func() {
		played := speakers.cut()
		if answering == "" {
			return
		}
		send(map[string]any{"type": "response.cancel"})
		if !*written {
			send(map[string]any{"type": "conversation.item.truncate", "item_id": answering, "content_index": 0, "audio_end_ms": played.Milliseconds()})
		}
		answering = ""
		endLine()
	}
	for {
		select {
		case <-ctx.Done():
			endLine()
			hungUp = true
			return nil
		case <-sigs:
			endLine()
			hungUp = true
			writing.Lock()
			conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			writing.Unlock()
			return nil
		case err := <-closed:
			endLine()
			if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
				return nil
			}
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Text != "" {
				return fmt.Errorf("the call ended: %s", ce.Text)
			}
			return err
		case line, ok := <-lines:
			if !ok {
				lines = nil
				// With no microphone the end of what was typed is the end of the call, once its last answer is in
				if mic == nil && !awaited {
					return nil
				}
				continue
			}
			interrupt()
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			send(map[string]any{"type": "conversation.item.create", "item": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": line}}}})
			send(map[string]any{"type": "response.create"})
			awaited = true
		case ev := <-events:
			switch ev.Type {
			case "error":
				endLine()
				if ev.Error != nil && ev.Error.Code != "response_cancel_not_active" {
					fmt.Fprintln(errw, "error:", ev.Error.Message)
				}
			case "input_audio_buffer.speech_started":
				// Only heard while it speaks when the microphone was left open: the answer stops where it was
				if answering != "" {
					played := speakers.cut()
					send(map[string]any{"type": "conversation.item.truncate", "item_id": answering, "content_index": 0, "audio_end_ms": played.Milliseconds()})
					answering = ""
					endLine()
				}
			case "conversation.item.input_audio_transcription.completed":
				endLine()
				fmt.Fprintf(e.out, "you: %s\n", strings.TrimSpace(ev.Transcript))
			case "conversation.item.input_audio_transcription.failed":
				if ev.Error != nil {
					fmt.Fprintln(errw, "not heard:", ev.Error.Message)
				}
			case "response.output_audio_transcript.delta", "response.output_text.delta":
				if !speaking {
					fmt.Fprintf(e.out, "%s: ", model)
					speaking = true
				}
				answering = ev.ItemID
				fmt.Fprint(e.out, ev.Delta)
			case "response.output_audio.delta":
				if data, err := base64.StdEncoding.DecodeString(ev.Delta); err == nil && ev.ItemID == answering {
					speakers.play(data)
				}
			case "response.done":
				endLine()
				answering, awaited = "", false
				if r := ev.Response; r != nil && r.Status == "failed" && r.Details != nil && r.Details.Error != nil {
					fmt.Fprintln(errw, "error:", r.Details.Error.Message)
				}
				if lines == nil && mic == nil {
					return nil
				}
			}
		}
	}
}
