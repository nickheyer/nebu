package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/speech"
)

func TestHolds(t *testing.T) {
	now := time.Unix(1000, 0)
	h := newHolds(func() time.Time { return now })
	ctx := context.Background()
	clip, _, fill := h.claim(ctx, "a")
	if clip != "" || fill == nil {
		t.Fatalf("the first claim got %q", clip)
	}
	// Whoever asks while the voice is being made waits for it, and all of them speak in the one that was
	var wg sync.WaitGroup
	got := make([]string, 4)
	for i := range got {
		wg.Go(func() {
			clip, text, fill := h.claim(ctx, "a")
			if fill != nil {
				t.Error("a second claimer was made")
			}
			got[i] = clip + "|" + text
		})
	}
	time.Sleep(20 * time.Millisecond)
	fill("clip", "words")
	fill("other", "ignored")
	wg.Wait()
	for _, g := range got {
		if g != "clip|words" {
			t.Fatalf("a waiter got %q", g)
		}
	}
	// A claimer that makes nothing leaves the next to try
	_, _, fill = h.claim(ctx, "b")
	done := make(chan bool)
	go func() {
		_, _, again := h.claim(ctx, "b")
		done <- again != nil
		if again != nil {
			again("", "")
		}
	}()
	time.Sleep(20 * time.Millisecond)
	fill("", "")
	if !<-done {
		t.Fatal("after a claimer gave up, the one waiting was not made the next")
	}
	// One whose caller leaves stops waiting and speaks as the model does
	_, _, fill = h.claim(ctx, "c")
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if clip, _, f := h.claim(gone, "c"); clip != "" || f != nil {
		t.Fatalf("a caller that left got %q", clip)
	}
	fill("c-clip", "c")
	// A voice nobody speaks in for long enough is let go, one in use is kept
	now = now.Add(holdIdle - time.Minute)
	if clip, _, _ := h.claim(ctx, "a"); clip != "clip" {
		t.Fatalf("a voice in use was let go: %q", clip)
	}
	now = now.Add(2 * time.Minute)
	if clip, _, f := h.claim(ctx, "c"); clip != "" || f == nil {
		t.Fatalf("a voice idle past its time was kept: %q", clip)
	} else {
		f("", "")
	}
	// More voices than are held at once push out the one unused longest
	for i := range maxHolds + 5 {
		now = now.Add(time.Second)
		if _, _, f := h.claim(ctx, fmt.Sprint("k", i)); f != nil {
			f("clip", "words")
		}
	}
	if len(h.entries) != maxHolds {
		t.Fatalf("%d voices held", len(h.entries))
	}
	if _, held := h.entries["a"]; held {
		t.Fatal("the voice unused longest was kept")
	}
	if holdKey("u", "tts", " Male,  LOW pitch ") != holdKey("u", "tts", "male, low pitch") || holdKey("u", "tts", "") == holdKey("v", "tts", "") || holdKey("u", "tts", "") == holdKey("u", "other", "") {
		t.Fatal("keys do not tell callers, routes and designs apart as they should")
	}
	for value, declined := range map[string]bool{"no": true, "Off": true, "false": true, "": false, "yes": false} {
		if holdDeclined(value) != declined {
			t.Errorf("%q declined: %v", value, !declined)
		}
	}
}

func TestACallerWithNoVoiceKeepsTheOneItFirstSpokeIn(t *testing.T) {
	h := newHarness(t, func(s *setup) { s.keys = []string{"sk-one", "sk-two"} })
	s := &speaker{stretch: 10}
	h.speaks("voice", s, wholeClips())
	say := func(key string, fields map[string]any, header ...string) map[string]any {
		t.Helper()
		before := len(s.requests())
		fields["model"] = "voice"
		r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(fields), append([]string{"Authorization", "Bearer " + key}, header...)...)
		if r.status != http.StatusOK {
			t.Fatalf("%v answered %d %s", fields["input"], r.status, r.body)
		}
		asked := s.requests()
		if len(asked) == before {
			t.Fatalf("%v reached no runtime", fields["input"])
		}
		return asked[len(asked)-1]
	}
	first := "This is the first thing anyone hears it say, and it is long enough."
	// The first request speaks as the model does, and what it said is the caller's voice from then on
	if got := say("sk-one", map[string]any{"input": first, "response_format": "pcm"}); got["ref_audio"] != nil {
		t.Fatalf("the first request spoke from %v", got["ref_text"])
	}
	for _, format := range []string{"pcm", "mp3", "wav", "opus"} {
		got := say("sk-one", map[string]any{"input": "And now something else entirely.", "response_format": format})
		wav, _, ok := audio.ParseDataURL(fmt.Sprint(got["ref_audio"]))
		clip, err := audio.ReadWAV(wav)
		if !ok || err != nil || got["ref_text"] != first || len(clip.Samples) != 10*240*len(first) {
			t.Fatalf("a later %s request spoke from %v: %v", format, got["ref_text"], err)
		}
	}
	// Another caller has a voice of its own, as has the same caller asking for another design
	if got := say("sk-two", map[string]any{"input": first, "response_format": "pcm"}); got["ref_audio"] != nil {
		t.Fatalf("another caller spoke in the first one's voice")
	}
	if got := say("sk-one", map[string]any{"input": first, "response_format": "pcm", "instructions": "female"}); got["ref_audio"] != nil {
		t.Fatalf("another design spoke in the plain voice")
	}
	if got := say("sk-one", map[string]any{"input": "Short again, but held.", "response_format": "pcm", "instructions": " Female "}); got["ref_text"] != first {
		t.Fatalf("the design's own voice was not held: %v", got["ref_text"])
	}
	// A seed asks for the same audio every time, and a request may decline: neither speaks from the held voice
	if got := say("sk-one", map[string]any{"input": "Seeded.", "response_format": "pcm", "seed": 7}); got["ref_audio"] != nil || got["seed"] != 7.0 {
		t.Fatalf("a seeded request went as %v", got)
	}
	if got := say("sk-one", map[string]any{"input": "Declined.", "response_format": "pcm"}, HoldHeader, "no"); got["ref_audio"] != nil {
		t.Fatalf("a request that declined spoke from %v", got["ref_text"])
	}
	// A named voice is the request's own
	if got := say("sk-one", map[string]any{"input": "Preset.", "response_format": "pcm", "voice": "Vivian"}); got["ref_audio"] != nil || got["voice"] != "Vivian" {
		t.Fatalf("a preset went as %v", got)
	}
}

func TestAFileRequestMakesItsVoiceBeforeItSpeaks(t *testing.T) {
	h := newHarness(t)
	s := &speaker{stretch: 10}
	h.speaks("voice", s, wholeClips())
	text := "Here is a whole sentence to open with, long enough to be a voice. And a second one after it."
	r := h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": text, "response_format": "opus"}))
	asked := s.requests()
	opening := speech.Split(text, speech.SplitOptions{First: holdTake, Max: holdTake})[0]
	if r.status != http.StatusOK || len(asked) != 2 {
		t.Fatalf("answered %d after %d requests: %s", r.status, len(asked), r.body)
	}
	// The opening is spoken once as samples, then the whole text from it, in the format asked for
	if asked[0]["response_format"] != "pcm" || asked[0]["input"] != opening || asked[0]["ref_audio"] != nil {
		t.Fatalf("the take went as %v", asked[0])
	}
	if asked[1]["response_format"] != "opus" || asked[1]["input"] != text || asked[1]["ref_text"] != opening || asked[1]["ref_audio"] == nil {
		t.Fatalf("the request went as %v %v", asked[1]["response_format"], asked[1]["ref_text"])
	}
	if tr := finishedTrace(t, h, r.header.Get(TraceHeader)); !strings.Contains(tr.GetResponse(), `"voice_held":true`) {
		t.Fatalf("trace %s", tr.GetResponse())
	}
	// The next one costs nothing more
	h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "voice", "input": "Hi.", "response_format": "opus"}))
	if asked = s.requests(); len(asked) != 3 || asked[2]["ref_text"] != opening {
		t.Fatalf("the next request went as %d requests", len(asked))
	}

	// A text too short to make a voice from is spoken as it is, at no cost, and keeps none
	other := &speaker{stretch: 10}
	h.speaks("other", other, wholeClips())
	for range 2 {
		h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "other", "input": "Hi there.", "response_format": "opus"}))
	}
	if got := other.requests(); len(got) != 2 || got[0]["ref_audio"] != nil || got[1]["ref_audio"] != nil {
		t.Fatalf("short texts went as %v", got)
	}
	// Several at once, as a client reading an answer a sentence a request sends them, share the one take
	third := &speaker{stretch: 10, slowFirst: 150 * time.Millisecond}
	h.speaks("third", third, wholeClips())
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			h.do(http.MethodPost, chat.OpenAISpeech, speechBody(map[string]any{"model": "third", "input": fmt.Sprintf("Sentence number %d is said here, at some length, by the model.", i), "response_format": "pcm"}))
		})
	}
	wg.Wait()
	got := third.requests()
	voices := map[string]int{}
	for _, req := range got {
		voices[fmt.Sprint(req["ref_text"])]++
	}
	if len(got) != 4 || len(voices) != 2 || voices["<nil>"] != 1 {
		t.Fatalf("four at once spoke in %v", voices)
	}
}
