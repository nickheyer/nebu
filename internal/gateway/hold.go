package gateway

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/voices"
)

// Names the header by which a request says whether the voice it is spoken in is kept for the caller's next one: no
// has it spoken as the model speaks by itself, another voice every time, and keeps nothing of it
const HoldHeader = voices.HoldHeader

const (
	// The most voices held at once, the one unused longest giving way
	maxHolds = 128
	// How long a voice nobody speaks in stays held
	holdIdle = 12 * time.Hour
	// The shortest and the longest clip a voice is held as. A shorter one carries too little of a voice to speak from
	holdLeast = 2 * time.Second
	holdMost  = 20 * time.Second
	// How long a request waits for another that is making the voice both will speak in
	holdWait = 45 * time.Second
	// The fewest columns of text a clip worth holding is spoken from, about three seconds of speech
	holdColumns = 40
	// The most text spoken to make a held voice ahead of a request that cannot give one up itself
	holdTake = 160
)

// The voices kept for callers that named none. A model that speaks from a clip speaks as someone else every time it
// is given none. So the first thing it says for a caller becomes the clip that caller's later requests speak from,
// and a client reading an answer one sentence to a request, or a conversation of many answers, hears one voice
// throughout. A voice is held by caller, route and the design the request asked for, in memory, and is gone when the
// daemon restarts: a voice meant to last is made and named
type holds struct {
	mu      sync.Mutex
	entries map[string]*held
	now     func() time.Time
}

type held struct {
	clip, text string
	filled     bool
	used       time.Time
	// Closed once the clip is in, or the request that was making it gave up
	ready chan struct{}
}

func newHolds(now func() time.Time) *holds {
	return &holds{entries: map[string]*held{}, now: now}
}

// What a voice is held under: who asked, the route that speaks, and the design asked for
func holdKey(owner, route, instructions string) string {
	return owner + "\x00" + route + "\x00" + strings.ToLower(strings.Join(strings.Fields(instructions), " "))
}

// Whether a request's header asks that no voice be held for it
func holdDeclined(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "no", "off", "false", "0", "none":
		return true
	}
	return false
}

// Answers the voice held under a key, or makes the caller the one to fill it. With a clip, the request speaks from
// it. With fill, the caller is the first to speak under the key: it calls fill once, with the clip it made and the
// words the clip says, or with nothing when it made none. With neither, another request was making the voice and did
// not finish in time, and this one speaks as the model does
func (h *holds) claim(ctx context.Context, key string) (clip, text string, fill func(clip, text string)) {
	if ghostly(ctx) {
		return "", "", nil
	}
	deadline := time.NewTimer(holdWait)
	defer deadline.Stop()
	for {
		h.mu.Lock()
		now := h.now()
		e := h.entries[key]
		if e != nil && e.filled && now.Sub(e.used) > holdIdle {
			delete(h.entries, key)
			e = nil
		}
		if e == nil {
			e = &held{ready: make(chan struct{}), used: now}
			h.entries[key] = e
			h.evict()
			h.mu.Unlock()
			var once sync.Once
			return "", "", func(clip, text string) {
				once.Do(func() {
					h.mu.Lock()
					if clip == "" {
						if h.entries[key] == e {
							delete(h.entries, key)
						}
					} else {
						e.clip, e.text, e.filled, e.used = clip, text, true, h.now()
					}
					h.mu.Unlock()
					close(e.ready)
				})
			}
		}
		if e.filled {
			e.used = now
			clip, text = e.clip, e.text
			h.mu.Unlock()
			return clip, text, nil
		}
		ready := e.ready
		h.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return "", "", nil
		case <-deadline.C:
			return "", "", nil
		}
	}
}

// Lets go of the voices unused longest once there are more than are held at once. Called with the lock held
func (h *holds) evict() {
	for len(h.entries) > maxHolds {
		oldest, at := "", time.Time{}
		for key, e := range h.entries {
			if e.filled && (oldest == "" || e.used.Before(at)) {
				oldest, at = key, e.used
			}
		}
		if oldest == "" {
			return
		}
		delete(h.entries, oldest)
	}
}
