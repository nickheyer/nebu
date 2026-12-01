package audio

import "math"

const (
	// Input samples a filter spans on each side of its center when the rate goes up, more when it goes down
	sincHalf = 16
	// Kaiser window shape, about 80 dB down outside the passband
	kaiserBeta = 8.6
	// The share of the narrower band the filter passes, the rest its roll off
	passband = 0.92
	// Phases a filter bank holds at most, a ratio needing more rounded to the nearest that fits
	maxPhases = 1024
)

// Changes the rate of a stream of samples with a windowed sinc filter, a call at a time
type Resampler struct {
	up, down int
	half     int
	bank     [][]float32
	// Input not yet used up, hist[0] being the sample numbered base
	hist []float32
	base int64
	// Input samples seen and output samples written
	seen, wrote int64
}

// A resampler from one rate to another, nil when they are the same
func NewResampler(from, to int) *Resampler {
	if from == to || from <= 0 || to <= 0 {
		return nil
	}
	up, down := ratio(to, from)
	// A filter that cuts below the output's band spans as many more input samples as the rate falls
	half := sincHalf
	if down > up {
		half = (sincHalf*down + up - 1) / up
	}
	cutoff := passband * math.Min(1, float64(up)/float64(down))
	r := &Resampler{up: up, down: down, half: half, bank: make([][]float32, up)}
	for p := range r.bank {
		taps := make([]float32, 2*half)
		frac := float64(p) / float64(up)
		var sum float64
		for j := range taps {
			d := float64(j-half+1) - frac
			v := cutoff * sinc(cutoff*d) * kaiser(d/float64(half))
			taps[j] = float32(v)
			sum += v
		}
		// Every phase passes a constant unchanged
		for j := range taps {
			taps[j] = float32(float64(taps[j]) / sum)
		}
		r.bank[p] = taps
	}
	// The filter reads half-1 samples before the first, which were silence
	r.hist = make([]float32, half-1)
	r.base = -int64(half - 1)
	return r
}

// The two rates over their greatest common divisor, rounded to a nearby ratio when it would need too many phases
func ratio(to, from int) (int, int) {
	g := gcd(to, from)
	up, down := to/g, from/g
	if up <= maxPhases {
		return up, down
	}
	scale := float64(maxPhases) / float64(up)
	return maxPhases, max(int(math.Round(float64(down)*scale)), 1)
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func sinc(x float64) float64 {
	if math.Abs(x) < 1e-9 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

// The Kaiser window at x in [-1, 1], zero outside
func kaiser(x float64) float64 {
	if x <= -1 || x >= 1 {
		return 0
	}
	return bessel0(kaiserBeta*math.Sqrt(1-x*x)) / bessel0(kaiserBeta)
}

// The zeroth order modified Bessel function of the first kind, by its series
func bessel0(x float64) float64 {
	sum, term := 1.0, 1.0
	for k := 1.0; k < 64; k++ {
		term *= (x / (2 * k)) * (x / (2 * k))
		sum += term
		if term < 1e-12*sum {
			break
		}
	}
	return sum
}

// Takes input and answers the output it completes, holding back what needs samples yet to come
func (r *Resampler) Write(in []int16) []int16 {
	if r == nil {
		return in
	}
	for _, v := range in {
		r.hist = append(r.hist, float32(v))
	}
	r.seen += int64(len(in))
	return r.drain(r.seen)
}

// Answers what is left, the samples past the end read as silence
func (r *Resampler) Flush() []int16 {
	if r == nil {
		return nil
	}
	total := (r.seen*int64(r.up) + int64(r.down) - 1) / int64(r.down)
	for i := 0; i < r.half; i++ {
		r.hist = append(r.hist, 0)
	}
	out := r.drain(r.seen + int64(r.half))
	if extra := r.wrote - total; extra > 0 {
		out = out[:max(len(out)-int(extra), 0)]
		r.wrote = total
	}
	return out
}

// Writes every output sample whose filter reads only input numbered below limit
func (r *Resampler) drain(limit int64) []int16 {
	var out []int16
	for {
		at := r.wrote * int64(r.down)
		center, phase := at/int64(r.up), int(at%int64(r.up))
		if center+int64(r.half) >= limit {
			break
		}
		start := int(center - int64(r.half) + 1 - r.base)
		taps := r.bank[phase]
		var acc float32
		for j, c := range taps {
			acc += c * r.hist[start+j]
		}
		out = append(out, clipSample(acc))
		r.wrote++
	}
	// Input every later output starts after is dropped
	next := r.wrote * int64(r.down) / int64(r.up)
	if drop := int(next - int64(r.half) + 1 - r.base); drop > 0 {
		drop = min(drop, len(r.hist))
		r.hist = append(r.hist[:0], r.hist[drop:]...)
		r.base += int64(drop)
	}
	return out
}

func clipSample(v float32) int16 {
	switch {
	case v >= 32767:
		return 32767
	case v <= -32768:
		return -32768
	}
	return int16(math.RoundToEven(float64(v)))
}

// A clip at another rate
func Resample(c Clip, rate int) Clip {
	r := NewResampler(c.Rate, rate)
	if r == nil {
		return c
	}
	out := r.Write(c.Samples)
	return Clip{Rate: rate, Samples: append(out, r.Flush()...)}
}
