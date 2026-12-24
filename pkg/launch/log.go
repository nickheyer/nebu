package launch

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"
)

var (
	// CSI sequences such as colors and cursor moves, and OSC sequences such as window titles
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)
)

// Strips terminal control sequences and invalid UTF-8 before storing process output in protobuf
// strings.
func Clean(line string) string {
	if i := strings.LastIndexByte(line, '\r'); i >= 0 {
		line = line[i+1:]
	}
	if strings.IndexByte(line, 0x1b) >= 0 {
		line = ansiRe.ReplaceAllString(line, "")
	}
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "�")
	}
	if strings.IndexFunc(line, isControl) < 0 {
		return line
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, line)
}

func isControl(r rune) bool {
	return (r < 0x20 && r != '\t') || r == 0x7f
}

// Ring of recent output lines with followers
type Log struct {
	mu       sync.Mutex
	capacity int
	lines    []string
	dropped  int
	closed   bool
	subs     map[chan struct{}]struct{}
	// Logs every written line is copied into
	tees []*Log
}

// Builds a log keeping the last capacity lines
func NewLog(capacity int) *Log {
	return &Log{capacity: max(capacity, 1), subs: map[chan struct{}]struct{}{}}
}

// Appends one cleaned line and wakes followers
func (l *Log) Write(line string) {
	line = Clean(line)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
	if len(l.lines) > l.capacity {
		drop := len(l.lines) - l.capacity
		l.lines = l.lines[drop:]
		l.dropped += drop
	}
	for _, t := range l.tees {
		t.Write(line)
	}
	l.wakeLocked()
}

// Copies the retained lines into another log and every line written later as it is written
func (l *Log) Tee(to *Log) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		to.Write(line)
	}
	l.tees = append(l.tees, to)
}

// Returns the last n retained lines, all when zero
func (l *Log) Tail(n int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	start := 0
	if n > 0 && n < len(l.lines) {
		start = len(l.lines) - n
	}
	return append([]string(nil), l.lines[start:]...)
}

// Cursor returns the total count of lines ever written to l, for reading subsequent lines with FollowFrom.
func (l *Log) Cursor() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dropped + len(l.lines)
}

// FollowFrom delivers lines written at or after cursor until l closes or ctx is cancelled.
func (l *Log) FollowFrom(ctx context.Context, cursor int, send func([]string) error) error {
	notify := make(chan struct{}, 1)
	l.mu.Lock()
	l.subs[notify] = struct{}{}
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.subs, notify)
		l.mu.Unlock()
	}()
	for {
		l.mu.Lock()
		from := max(cursor-l.dropped, 0)
		var batch []string
		if from < len(l.lines) {
			batch = append([]string(nil), l.lines[from:]...)
		}
		cursor = l.dropped + len(l.lines)
		closed := l.closed
		l.mu.Unlock()
		if len(batch) > 0 {
			if err := send(batch); err != nil {
				return err
			}
		}
		if closed {
			return nil
		}
		select {
		case <-ctx.Done():
			l.mu.Lock()
			from := max(cursor-l.dropped, 0)
			var batch []string
			if from < len(l.lines) {
				batch = append([]string(nil), l.lines[from:]...)
			}
			l.mu.Unlock()
			if len(batch) > 0 {
				if err := send(batch); err != nil {
					return err
				}
			}
			return ctx.Err()
		case <-notify:
		}
	}
}

// Marks the end of output and releases followers
func (l *Log) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.wakeLocked()
}

func (l *Log) wakeLocked() {
	for s := range l.subs {
		select {
		case s <- struct{}{}:
		default:
		}
	}
}

// Sends the tail, empty when there is none, then new lines until close or ctx
func (l *Log) Follow(ctx context.Context, tail int, send func([]string) error) error {
	notify := make(chan struct{}, 1)
	l.mu.Lock()
	l.subs[notify] = struct{}{}
	start := 0
	if tail > 0 && tail < len(l.lines) {
		start = len(l.lines) - tail
	}
	cursor := l.dropped + start
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.subs, notify)
		l.mu.Unlock()
	}()
	first := true
	for {
		l.mu.Lock()
		from := max(cursor-l.dropped, 0)
		batch := append([]string(nil), l.lines[from:]...)
		cursor = l.dropped + len(l.lines)
		closed := l.closed
		l.mu.Unlock()
		if len(batch) > 0 || first {
			if err := send(batch); err != nil {
				return err
			}
		}
		first = false
		if closed {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notify:
		}
	}
}
