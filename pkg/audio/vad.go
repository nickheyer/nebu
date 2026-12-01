package audio

import (
	"math"
	"math/cmplx"
	"time"
)

// What a detector found in a stream
type EventKind int

const (
	// Someone began to speak
	SpeechStarted EventKind = iota + 1
	// They stopped
	SpeechStopped
)

// One finding, At the sample of the stream it happened at
type Event struct {
	Kind EventKind
	At   int64
}

// Follows a stream of mono samples and says when speech starts and stops
type Detector interface {
	// Takes the next samples of the stream and answers what they settled, in order
	Write(s []int16) []Event
	// Forgets the stream, keeping what was learned of the room
	Reset()
}

// How a detector decides
type DetectorConfig struct {
	Rate int
	// How far above the room speech must be, 0 the most eager and 1 the least, 0.5 when unset
	Threshold float64
	// Audio kept before the moment speech was found, which is later than the moment it began
	PrefixPadding time.Duration
	// Quiet that ends a turn
	Silence time.Duration
	// Sound shorter than this starts no turn
	MinSpeech time.Duration
}

const (
	// Frames a second
	vadFrames = 50
	// The band speech carries most of its energy in, below it rumble and hum
	bandLow, bandHigh = 300.0, 3400.0
	// Nothing quieter than this is speech however quiet the room
	absoluteFloor = -58.0
	// The share of the way the room's level moves each frame toward a quieter frame, a louder one that is no voice,
	// and a noise-like one in the middle of a turn
	floorFall, floorRise, floorCreep = 0.3, 0.05, 0.002
	// The loudest a room is taken to be before it has been heard
	floorStart = -50.0
	// A sound whose level stays within steadySpan dB for steadyFrames is a machine, not a voice, which rises and
	// falls with every syllable
	steadyFrames, steadySpan = 100, 6.0
	// A frame whose spectrum is flatter than this within the band is noise, not a voice
	flatLimit = 0.45
	// Speech holds on this far below the level that starts it
	hysteresis = 4.0
)

// A detector by frame energy within the speech band against the room's own level, the spectrum's flatness telling a
// voice from a hiss when a turn would start
type EnergyDetector struct {
	cfg    DetectorConfig
	frame  int
	hp, lp biquad
	window []float64
	spec   []complex128
	lo, hi int

	pending []int16
	// Samples of the stream consumed in whole frames
	at int64
	// The room's level in dB, and whether any frame set it yet
	floor  float64
	primed bool

	speaking bool
	// The levels of the last frames of the turn, for telling a steady sound from speech
	recent []float64
	// Where the run of voiced frames that may become a turn began, -1 for none
	runStart int64
	// The end of the last frame that held speech
	lastActive int64
	// Where the last turn ended, which a prefix never reaches back past
	lastStop int64
}

// A detector for a stream at the config's rate
func NewEnergyDetector(cfg DetectorConfig) *EnergyDetector {
	if cfg.Threshold <= 0 || cfg.Threshold > 1 {
		cfg.Threshold = 0.5
	}
	if cfg.Silence <= 0 {
		cfg.Silence = 500 * time.Millisecond
	}
	if cfg.PrefixPadding < 0 {
		cfg.PrefixPadding = 0
	}
	if cfg.MinSpeech <= 0 {
		cfg.MinSpeech = 120 * time.Millisecond
	}
	frame := max(cfg.Rate/vadFrames, 1)
	size := 1
	for size < frame {
		size <<= 1
	}
	d := &EnergyDetector{cfg: cfg, frame: frame, window: make([]float64, frame), spec: make([]complex128, size), runStart: -1}
	for i := range d.window {
		d.window[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(frame-1))
	}
	nyquist := float64(cfg.Rate) / 2
	d.hp = highpass(bandLow, float64(cfg.Rate))
	d.lp = lowpass(math.Min(bandHigh, nyquist*0.9), float64(cfg.Rate))
	d.lo = int(math.Ceil(bandLow / nyquist * float64(size/2)))
	d.hi = min(int(math.Floor(math.Min(bandHigh, nyquist*0.9)/nyquist*float64(size/2))), size/2-1)
	return d
}

// dB above the room a frame must be to count as speech
func (d *EnergyDetector) margin() float64 { return 6 + 18*d.cfg.Threshold }

func (d *EnergyDetector) Reset() {
	d.pending, d.at, d.speaking, d.runStart, d.lastActive, d.lastStop, d.recent = nil, 0, false, -1, 0, 0, nil
	d.hp.reset()
	d.lp.reset()
}

func (d *EnergyDetector) Write(s []int16) []Event {
	d.pending = append(d.pending, s...)
	var out []Event
	used := 0
	for ; used+d.frame <= len(d.pending); used += d.frame {
		if e, ok := d.step(d.pending[used : used+d.frame]); ok {
			out = append(out, e)
		}
		d.at += int64(d.frame)
	}
	// What is left moves to the front, so the buffer never grows past a frame and a write
	d.pending = append(d.pending[:0], d.pending[used:]...)
	return out
}

// Reads one frame, answering the event it settles
func (d *EnergyDetector) step(frame []int16) (Event, bool) {
	level, flat := d.measure(frame)
	if !d.primed {
		d.floor, d.primed = math.Min(math.Max(level, absoluteFloor-12), floorStart), true
	}
	end := d.at + int64(d.frame)
	loud := level > absoluteFloor && level > d.floor+d.margin()
	voiced := loud && flat < flatLimit
	holding := level > absoluteFloor && level > d.floor+d.margin()-hysteresis

	// The room is learned from whatever is not a voice: quickly as it quietens, in under a second as it grows, and
	// barely at all from the noise-like sounds of a turn under way, which are mostly its consonants
	switch {
	case level < d.floor:
		d.floor += (level - d.floor) * floorFall
	case !d.speaking && !voiced:
		d.floor += (level - d.floor) * floorRise
	case d.speaking && flat >= flatLimit:
		d.floor += (level - d.floor) * floorCreep
	}

	if !d.speaking {
		if !voiced {
			// A gap inside the run forgives one frame, a consonant between vowels
			if d.runStart >= 0 && end-d.lastActive > int64(2*d.frame) {
				d.runStart = -1
			}
			return Event{}, false
		}
		if d.runStart < 0 {
			d.runStart = d.at
		}
		d.lastActive = end
		if end-d.runStart < int64(SamplesIn(d.cfg.MinSpeech, d.cfg.Rate)) {
			return Event{}, false
		}
		start := max(d.runStart-int64(SamplesIn(d.cfg.PrefixPadding, d.cfg.Rate)), d.lastStop, 0)
		d.speaking, d.runStart = true, -1
		return Event{Kind: SpeechStarted, At: start}, true
	}
	if holding && d.steady(level) {
		// A tone or a hum that began like a voice becomes the room, and the turn it opened ends as quiet would end it
		d.floor, holding = level, false
	}
	if holding {
		d.lastActive = end
		return Event{}, false
	}
	if end-d.lastActive < int64(SamplesIn(d.cfg.Silence, d.cfg.Rate)) {
		return Event{}, false
	}
	d.speaking, d.recent = false, d.recent[:0]
	// The turn keeps a little of the quiet after its last sound, where a word trails off
	d.lastStop = min(d.lastActive+int64(SamplesIn(100*time.Millisecond, d.cfg.Rate)), end)
	return Event{Kind: SpeechStopped, At: d.lastStop}, true
}

// Notes a frame of a turn and answers whether the turn's level has held still for as long as no voice does
func (d *EnergyDetector) steady(level float64) bool {
	if len(d.recent) == steadyFrames {
		d.recent = append(d.recent[:0], d.recent[1:]...)
	}
	d.recent = append(d.recent, level)
	if len(d.recent) < steadyFrames {
		return false
	}
	low, high := d.recent[0], d.recent[0]
	for _, v := range d.recent[1:] {
		low, high = math.Min(low, v), math.Max(high, v)
	}
	return high-low < steadySpan
}

// The frame's level within the speech band in dB and how flat its spectrum is there, 0 a pure tone and 1 white noise
func (d *EnergyDetector) measure(frame []int16) (float64, float64) {
	var power float64
	for i := range d.spec {
		d.spec[i] = 0
	}
	for i, v := range frame {
		x := d.lp.step(d.hp.step(float64(v) / 32768))
		power += x * x
		d.spec[i] = complex(x*d.window[i], 0)
	}
	level := decibels(power / float64(len(frame)))
	fft(d.spec)
	var logSum, sum float64
	n := 0
	for k := d.lo; k <= d.hi; k++ {
		p := real(d.spec[k]*cmplx.Conj(d.spec[k])) + 1e-12
		logSum += math.Log(p)
		sum += p
		n++
	}
	if n == 0 || sum <= 0 {
		return level, 1
	}
	return level, math.Exp(logSum/float64(n)) / (sum / float64(n))
}

// A second order filter section
type biquad struct {
	b0, b1, b2, a1, a2 float64
	x1, x2, y1, y2     float64
}

func (f *biquad) step(x float64) float64 {
	y := f.b0*x + f.b1*f.x1 + f.b2*f.x2 - f.a1*f.y1 - f.a2*f.y2
	f.x2, f.x1, f.y2, f.y1 = f.x1, x, f.y1, y
	return y
}

func (f *biquad) reset() { f.x1, f.x2, f.y1, f.y2 = 0, 0, 0, 0 }

// Butterworth sections, by the audio cookbook's formulas
func highpass(cut, rate float64) biquad {
	w := 2 * math.Pi * cut / rate
	alpha, c := math.Sin(w)/math.Sqrt2, math.Cos(w)
	a0 := 1 + alpha
	return biquad{b0: (1 + c) / 2 / a0, b1: -(1 + c) / a0, b2: (1 + c) / 2 / a0, a1: -2 * c / a0, a2: (1 - alpha) / a0}
}

func lowpass(cut, rate float64) biquad {
	w := 2 * math.Pi * cut / rate
	alpha, c := math.Sin(w)/math.Sqrt2, math.Cos(w)
	a0 := 1 + alpha
	return biquad{b0: (1 - c) / 2 / a0, b1: (1 - c) / a0, b2: (1 - c) / 2 / a0, a1: -2 * c / a0, a2: (1 - alpha) / a0}
}

// An in place radix two transform of a power of two length
func fft(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		step := cmplx.Rect(1, -2*math.Pi/float64(size))
		for start := 0; start < n; start += size {
			w := complex(1, 0)
			for k := 0; k < size/2; k++ {
				u, v := a[start+k], a[start+k+size/2]*w
				a[start+k], a[start+k+size/2] = u+v, u-v
				w *= step
			}
		}
	}
}
