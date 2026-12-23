package gateway

import (
	"context"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/speech"
)

// One spoken segment: its text and its audio, as samples or as the file its route encoded.
type spoke struct {
	text    string
	samples []int16
	rate    int
	// The audio as its route encoded it, when samples were not asked for
	file []byte
	err  error
}

// How long a segment plays, zero for a file.
func (s spoke) length() time.Duration {
	if s.rate <= 0 {
		return 0
	}
	return audio.Duration(len(s.samples), s.rate)
}

// How text is spoken.
type voicing struct {
	// The widest a segment is cut, the splitter's own when zero
	width int
	// The text is a model's answer: its reasoning, code, tables and markup are left unsaid
	answer bool
	// The text is one segment, spoken once it has all arrived
	whole bool
	// How far ahead of playback a segment is handed on, zero for as soon as it is made. A listener who stops then
	// costs a segment or two, not the whole text
	lead time.Duration
	// Makes one segment's audio. The index counts from one
	make func(ctx context.Context, text string, index int) spoke
	// Takes each segment in order
	send func(seg spoke)
}

// Speaks text as it arrives: cuts it into segments, has a few made ahead, and hands each on in order.
type teller struct {
	ctx context.Context
	// Stops the source of the text once a segment fails
	cancel  context.CancelFunc
	o       voicing
	cleaner speech.Cleaner
	split   *speech.Splitter
	// The text kept until the end, when it is spoken whole
	kept []byte
	// Segments in order, each a place its audio arrives
	queue chan chan spoke
	ahead chan struct{}
	count int
	// Closed once the first segment went out. It is made alone, since a runtime that batches would hold it for the rest
	first chan struct{}
	// Closed once the segment last asked for took its place among those being made
	taken chan struct{}
	// When the audio handed on so far will have played
	playing time.Time
	once    sync.Once
	done    chan error
}

func newTeller(ctx context.Context, cancel context.CancelFunc, o voicing) *teller {
	v := &teller{ctx: ctx, cancel: cancel, o: o, split: speech.NewSplitter(speech.SplitOptions{Max: o.width}), queue: make(chan chan spoke, 256), ahead: make(chan struct{}, speechAhead), first: make(chan struct{}), done: make(chan error, 1)}
	go v.say()
	return v
}

func (v *teller) write(text string) {
	if v.o.answer {
		text = v.cleaner.Write(text)
	}
	if v.o.whole {
		v.kept = append(v.kept, text...)
		return
	}
	for _, seg := range v.split.Write(text) {
		v.enqueue(seg)
	}
}

// Ends the text, returning how many segments it made and what cut the speaking short. said is false when the
// text broke off.
func (v *teller) finish(said bool) (int, error) {
	if said {
		rest := ""
		if v.o.answer {
			rest = v.cleaner.Flush()
		}
		if v.o.whole {
			if whole := speech.Split(string(v.kept)+rest, speech.SplitOptions{First: 1 << 30, Max: 1 << 30}); len(whole) > 0 {
				v.enqueue(whole[0])
			}
		} else {
			for _, seg := range append(v.split.Write(rest), v.split.Flush()...) {
				v.enqueue(seg)
			}
		}
	}
	close(v.queue)
	return v.count, <-v.done
}

func (v *teller) enqueue(text string) {
	result := make(chan spoke, 1)
	select {
	case v.queue <- result:
	case <-v.ctx.Done():
		return
	}
	v.count++
	index := v.count
	before, taken := v.taken, make(chan struct{})
	v.taken = taken
	go func() {
		err := v.place(index == 1, before)
		close(taken)
		if err != nil {
			result <- spoke{err: err}
			return
		}
		seg := v.o.make(v.ctx, text, index)
		seg.text = text
		result <- seg
	}()
}

// Waits for a segment's place among those being made. Places are taken in order, so one cannot hold a place the
// segment before it needs.
func (v *teller) place(first bool, before <-chan struct{}) error {
	if !first {
		select {
		case <-v.first:
		case <-v.ctx.Done():
			return v.ctx.Err()
		}
	}
	if before != nil {
		select {
		case <-before:
		case <-v.ctx.Done():
			return v.ctx.Err()
		}
	}
	select {
	case v.ahead <- struct{}{}:
		return nil
	case <-v.ctx.Done():
		return v.ctx.Err()
	}
}

// Hands segments on in order as their audio arrives.
func (v *teller) say() {
	var failure error
	for result := range v.queue {
		if failure != nil {
			continue
		}
		var seg spoke
		select {
		case seg = <-result:
		case <-v.ctx.Done():
			seg.err = v.ctx.Err()
		}
		if seg.err != nil {
			failure = seg.err
			v.cancel()
			v.once.Do(func() { close(v.first) })
			continue
		}
		if wait := time.Until(v.playing.Add(-v.o.lead)); v.o.lead > 0 && !v.playing.IsZero() && wait > 0 {
			select {
			case <-time.After(wait):
			case <-v.ctx.Done():
				failure = v.ctx.Err()
				continue
			}
		}
		if now := time.Now(); v.playing.Before(now) {
			v.playing = now
		}
		v.playing = v.playing.Add(seg.length())
		v.o.send(seg)
		<-v.ahead
		v.once.Do(func() { close(v.first) })
	}
	v.done <- failure
}
