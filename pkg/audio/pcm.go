// Package audio reads and writes PCM, WAV and G.711, resamples, and finds speech in a stream.
package audio

import (
	"encoding/binary"
	"math"
	"time"
)

// Mono 16 bit samples at one rate
type Clip struct {
	Rate    int
	Samples []int16
}

// How long the clip plays
func (c Clip) Duration() time.Duration { return Duration(len(c.Samples), c.Rate) }

// How long a count of samples plays at a rate
func Duration(samples, rate int) time.Duration {
	if rate <= 0 {
		return 0
	}
	return time.Duration(int64(samples) * int64(time.Second) / int64(rate))
}

// Samples a duration holds at a rate
func SamplesIn(d time.Duration, rate int) int {
	return int(int64(d) * int64(rate) / int64(time.Second))
}

// Reads little endian 16 bit samples, a trailing odd byte left out
func Decode16(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

// Writes samples as little endian 16 bit
func Encode16(s []int16) []byte {
	out := make([]byte, 2*len(s))
	for i, v := range s {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(v))
	}
	return out
}

// Averages interleaved channels into one
func Mono(s []int16, channels int) []int16 {
	if channels <= 1 {
		return s
	}
	out := make([]int16, len(s)/channels)
	for i := range out {
		sum := 0
		for c := 0; c < channels; c++ {
			sum += int(s[i*channels+c])
		}
		out[i] = int16(sum / channels)
	}
	return out
}

// Rounds a sample in [-1, 1] to 16 bits, clipping what lies outside
func clip16(v float64) int16 {
	v *= 32768
	switch {
	case v >= 32767:
		return 32767
	case v <= -32768:
		return -32768
	}
	return int16(math.RoundToEven(v))
}

// Root mean square level of samples in dB below full scale, -120 for silence
func Level(s []int16) float64 {
	if len(s) == 0 {
		return -120
	}
	var sum float64
	for _, v := range s {
		f := float64(v) / 32768
		sum += f * f
	}
	return decibels(sum / float64(len(s)))
}

// A mean square as dB, floored at -120
func decibels(power float64) float64 {
	if power < 1e-12 {
		return -120
	}
	return 10 * math.Log10(power)
}

// Cuts leading and trailing stretches quieter than floor dB, keeping pad of them at each end
func Trim(c Clip, floor float64, pad time.Duration) Clip {
	frame := max(c.Rate/50, 1)
	first, last := -1, -1
	for at := 0; at+frame <= len(c.Samples); at += frame {
		if Level(c.Samples[at:at+frame]) > floor {
			if first < 0 {
				first = at
			}
			last = at + frame
		}
	}
	if first < 0 {
		return Clip{Rate: c.Rate}
	}
	keep := SamplesIn(pad, c.Rate)
	return Clip{Rate: c.Rate, Samples: c.Samples[max(first-keep, 0):min(last+keep, len(c.Samples))]}
}

// CutAtPauses returns sample ranges no longer than window, each cut at the quietest moment in the last search
// share of its window.
func CutAtPauses(clip Clip, window time.Duration, search float64) [][2]int {
	most := SamplesIn(window, clip.Rate)
	frame := max(clip.Rate/20, 1)
	var out [][2]int
	for at := 0; at < len(clip.Samples); {
		end := len(clip.Samples)
		if end-at > most {
			end = at + most
			from := end - int(float64(most)*search)
			quietest, level := end, math.Inf(1)
			for f := from; f+frame <= end; f += frame {
				if l := Level(clip.Samples[f : f+frame]); l < level {
					quietest, level = f+frame/2, l
				}
			}
			end = quietest
		}
		out = append(out, [2]int{at, end})
		at = end
	}
	return out
}
