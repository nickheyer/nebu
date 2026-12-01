package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func tone(rate int, hz, amp float64, d time.Duration) []int16 {
	out := make([]int16, SamplesIn(d, rate))
	for i := range out {
		out[i] = clip16(amp * math.Sin(2*math.Pi*hz*float64(i)/float64(rate)))
	}
	return out
}

func noise(rate int, amp float64, d time.Duration, seed uint64) []int16 {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	out := make([]int16, SamplesIn(d, rate))
	for i := range out {
		out[i] = clip16(amp * (2*r.Float64() - 1))
	}
	return out
}

// A voice like sound: a pitch of 120 Hz with its harmonics, rising and falling four times a second as syllables do
func voice(rate int, amp float64, d time.Duration) []int16 {
	out := make([]int16, SamplesIn(d, rate))
	for i := range out {
		t := float64(i) / float64(rate)
		var v float64
		for h := 1; h <= 24; h++ {
			v += math.Sin(2*math.Pi*120*float64(h)*t) / float64(h)
		}
		syllable := 0.55 + 0.45*math.Sin(2*math.Pi*4*t)
		out[i] = clip16(amp * 0.4 * v * syllable)
	}
	return out
}

func mix(parts ...[]int16) []int16 {
	n := 0
	for _, p := range parts {
		n = max(n, len(p))
	}
	out := make([]int16, n)
	for _, p := range parts {
		for i, v := range p {
			out[i] = int16(max(min(int(out[i])+int(v), 32767), -32768))
		}
	}
	return out
}

func join(parts ...[]int16) []int16 { return slices.Concat(parts...) }

func silence(rate int, d time.Duration) []int16 { return make([]int16, SamplesIn(d, rate)) }

func TestPCMRoundTrip(t *testing.T) {
	in := []int16{0, 1, -1, 32767, -32768, 12345, -12345}
	if got := Decode16(Encode16(in)); !slices.Equal(got, in) {
		t.Fatalf("round trip %v", got)
	}
	if got := Decode16([]byte{1, 0, 2}); !slices.Equal(got, []int16{1}) {
		t.Fatalf("odd byte %v", got)
	}
	if got := Mono([]int16{100, 300, -50, 50}, 2); !slices.Equal(got, []int16{200, 0}) {
		t.Fatalf("mono %v", got)
	}
	if d := Duration(24000, 24000); d != time.Second {
		t.Fatalf("duration %v", d)
	}
	if n := SamplesIn(250*time.Millisecond, 16000); n != 4000 {
		t.Fatalf("samples %d", n)
	}
}

func TestWAV(t *testing.T) {
	clip := Clip{Rate: 24000, Samples: tone(24000, 440, 0.5, 100*time.Millisecond)}
	file := WriteWAV(clip)
	if !IsWAV(file) || len(file) != 44+2*len(clip.Samples) {
		t.Fatalf("wav of %d bytes", len(file))
	}
	got, err := ReadWAV(file)
	if err != nil || got.Rate != 24000 || !slices.Equal(got.Samples, clip.Samples) {
		t.Fatalf("read back %d Hz, %d samples, %v", got.Rate, len(got.Samples), err)
	}

	// A stream's header names no length, and the samples run to the end
	stream := append(WAVStreamHeader(16000), Encode16([]int16{1, 2, 3})...)
	got, err = ReadWAV(stream)
	if err != nil || got.Rate != 16000 || !slices.Equal(got.Samples, []int16{1, 2, 3}) {
		t.Fatalf("stream %v %v", got, err)
	}

	// Chunks before the samples are stepped over, an odd one by its padded length
	listed := slices.Concat(file[:12], []byte("LIST"), []byte{3, 0, 0, 0}, []byte{'a', 'b', 'c', 0}, file[12:])
	if got, err = ReadWAV(listed); err != nil || len(got.Samples) != len(clip.Samples) {
		t.Fatalf("with a list chunk: %d samples, %v", len(got.Samples), err)
	}

	for _, bad := range [][]byte{nil, []byte("RIFF"), []byte("RIFFxxxxWAVEdata\x04\x00\x00\x00abcd"), file[:20]} {
		if _, err := ReadWAV(bad); !errors.Is(err, ErrFormat) {
			t.Fatalf("%q read as a wav: %v", bad, err)
		}
	}
}

func wavOf(format, channels, bits, rate int, data []byte, extensible bool) []byte {
	fmtSize := 16
	if extensible {
		fmtSize = 40
	}
	h := make([]byte, 20+fmtSize+8)
	copy(h, "RIFF")
	binary.LittleEndian.PutUint32(h[4:], uint32(len(h)-8+len(data)))
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], uint32(fmtSize))
	tag := format
	if extensible {
		tag = wavExtensible
		binary.LittleEndian.PutUint16(h[20+24:], uint16(format))
	}
	binary.LittleEndian.PutUint16(h[20:], uint16(tag))
	binary.LittleEndian.PutUint16(h[22:], uint16(channels))
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))
	binary.LittleEndian.PutUint16(h[34:], uint16(bits))
	copy(h[20+fmtSize:], "data")
	binary.LittleEndian.PutUint32(h[24+fmtSize:], uint32(len(data)))
	return append(h, data...)
}

func TestWAVEncodings(t *testing.T) {
	f32 := make([]byte, 8)
	binary.LittleEndian.PutUint32(f32, math.Float32bits(0.5))
	binary.LittleEndian.PutUint32(f32[4:], math.Float32bits(-2))
	f64 := make([]byte, 8)
	binary.LittleEndian.PutUint64(f64, math.Float64bits(-0.25))
	cases := []struct {
		name string
		file []byte
		want []int16
	}{
		{"8 bit", wavOf(wavPCM, 1, 8, 8000, []byte{128, 255, 0}, false), []int16{0, 127 << 8, -128 << 8}},
		{"24 bit", wavOf(wavPCM, 1, 24, 48000, []byte{0xff, 0x34, 0x12, 0x00, 0x00, 0x80}, false), []int16{0x1234, -32768}},
		{"32 bit", wavOf(wavPCM, 1, 32, 48000, []byte{0, 0, 0x34, 0x12}, false), []int16{0x1234}},
		{"float", wavOf(wavFloat, 1, 32, 44100, f32, false), []int16{16384, -32768}},
		{"double", wavOf(wavFloat, 1, 64, 44100, f64, false), []int16{-8192}},
		{"stereo", wavOf(wavPCM, 2, 16, 44100, Encode16([]int16{100, 300, -7, -9}), false), []int16{200, -8}},
		{"extensible", wavOf(wavPCM, 1, 16, 24000, Encode16([]int16{5, -5}), true), []int16{5, -5}},
	}
	for _, c := range cases {
		got, err := ReadWAV(c.file)
		if err != nil || !slices.Equal(got.Samples, c.want) {
			t.Errorf("%s: %v %v, want %v", c.name, got.Samples, err, c.want)
		}
	}
	if _, err := ReadWAV(wavOf(2, 1, 4, 8000, []byte{1, 2}, false)); !errors.Is(err, ErrFormat) {
		t.Fatalf("adpcm read: %v", err)
	}
}

func TestG711(t *testing.T) {
	// The ends and the middle of both tables, as G.711 lays them out
	for _, c := range []struct {
		in         int16
		ulaw, alaw byte
	}{{0, 0xFF, 0xD5}, {32767, 0x80, 0xAA}, {-32768, 0x00, 0x2A}, {-1, 0x7F, 0x55}, {1000, 0xCE, 0xFA}} {
		if u, a := EncodeUlaw(c.in), EncodeAlaw(c.in); u != c.ulaw || a != c.alaw {
			t.Errorf("%d encodes to %#02x and %#02x, want %#02x and %#02x", c.in, u, a, c.ulaw, c.alaw)
		}
	}
	if DecodeUlaw(0xFF) != 0 || DecodeUlaw(0x80) != 32124 || DecodeUlaw(0x00) != -32124 || DecodeAlaw(0xD5) != 8 || DecodeAlaw(0xAA) != 32256 || DecodeAlaw(0x2A) != -32256 {
		t.Fatalf("table ends decode to %d %d %d %d %d %d", DecodeUlaw(0xFF), DecodeUlaw(0x80), DecodeUlaw(0x00), DecodeAlaw(0xD5), DecodeAlaw(0xAA), DecodeAlaw(0x2A))
	}
	// Every byte decodes to a sample that encodes back to it, apart from mu-law's two zeros
	for b := 0; b < 256; b++ {
		if got := EncodeUlaw(DecodeUlaw(byte(b))); got != byte(b) && b != 0x7F {
			t.Fatalf("mu-law %#02x came back %#02x", b, got)
		}
		if got := EncodeAlaw(DecodeAlaw(byte(b))); got != byte(b) {
			t.Fatalf("A-law %#02x came back %#02x", b, got)
		}
	}
	// Companding keeps a sample within its segment's step
	for v := -32768; v <= 32767; v += 7 {
		for name, got := range map[string]int16{"mu-law": DecodeUlaw(EncodeUlaw(int16(v))), "A-law": DecodeAlaw(EncodeAlaw(int16(v)))} {
			if diff := math.Abs(float64(int(got) - v)); diff > math.Max(math.Abs(float64(v))/16, 16)+650*boolNum(v < -32100 || v > 32100) {
				t.Fatalf("%s moved %d to %d", name, v, got)
			}
		}
	}
	in := tone(8000, 300, 0.3, 20*time.Millisecond)
	if got := FromUlaw(ToUlaw(in)); len(got) != len(in) {
		t.Fatal("mu-law changed the length")
	}
	if got := FromAlaw(ToAlaw(in)); len(got) != len(in) {
		t.Fatal("A-law changed the length")
	}
}

func boolNum(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// The level of one frequency in a signal, in dB below full scale, by correlating with it
func levelAt(s []int16, rate int, hz float64) float64 {
	var re, im float64
	for i, v := range s {
		ph := 2 * math.Pi * hz * float64(i) / float64(rate)
		re += float64(v) / 32768 * math.Cos(ph)
		im += float64(v) / 32768 * math.Sin(ph)
	}
	amp := 2 * math.Hypot(re, im) / float64(len(s))
	return 20 * math.Log10(amp+1e-12)
}

func TestResample(t *testing.T) {
	if NewResampler(24000, 24000) != nil {
		t.Fatal("a resampler between equal rates")
	}
	var same *Resampler
	if got := same.Write([]int16{1, 2}); !slices.Equal(got, []int16{1, 2}) || same.Flush() != nil {
		t.Fatal("no resampler changed the samples")
	}
	for _, c := range []struct{ from, to int }{{24000, 16000}, {16000, 24000}, {44100, 24000}, {48000, 24000}, {8000, 24000}, {24000, 8000}, {22050, 16000}, {48000, 8000}} {
		in := Clip{Rate: c.from, Samples: tone(c.from, 1000, 0.5, 500*time.Millisecond)}
		out := Resample(in, c.to)
		if want := (len(in.Samples)*c.to + c.from - 1) / c.from; out.Rate != c.to || len(out.Samples) != want {
			t.Fatalf("%d to %d: %d samples at %d, want %d", c.from, c.to, len(out.Samples), out.Rate, want)
		}
		// The tone keeps its pitch and its level, away from the ends where the filter reads silence
		body := out.Samples[len(out.Samples)/8 : len(out.Samples)*7/8]
		if got := levelAt(body, c.to, 1000); math.Abs(got-(-6.02)) > 0.2 {
			t.Errorf("%d to %d: 1 kHz at %.2f dB, want -6.02", c.from, c.to, got)
		}
		if got := Level(body); math.Abs(got-(-9.03)) > 0.2 {
			t.Errorf("%d to %d: level %.2f dB, want -9.03", c.from, c.to, got)
		}
	}
	// A tone above the new band is gone rather than folded into it
	high := Resample(Clip{Rate: 24000, Samples: tone(24000, 10000, 0.5, 500*time.Millisecond)}, 16000)
	if got := Level(high.Samples[len(high.Samples)/8 : len(high.Samples)*7/8]); got > -60 {
		t.Errorf("10 kHz left at %.1f dB after resampling to 16 kHz", got)
	}
	// And one just inside it stays
	edge := Resample(Clip{Rate: 24000, Samples: tone(24000, 6500, 0.5, 500*time.Millisecond)}, 16000)
	if got := levelAt(edge.Samples[len(edge.Samples)/8:len(edge.Samples)*7/8], 16000, 6500); got < -7 {
		t.Errorf("6.5 kHz fell to %.1f dB after resampling to 16 kHz", got)
	}
}

func TestResampleStreamsAsWhole(t *testing.T) {
	in := mix(tone(24000, 700, 0.3, 300*time.Millisecond), noise(24000, 0.1, 300*time.Millisecond, 7))
	for _, to := range []int{16000, 8000, 44100} {
		whole := Resample(Clip{Rate: 24000, Samples: in}, to).Samples
		r := NewResampler(24000, to)
		var got []int16
		for at, n := 0, 1; at < len(in); at, n = at+n, n*3+1 {
			got = append(got, r.Write(in[at:min(at+n, len(in))])...)
		}
		got = append(got, r.Flush()...)
		if !slices.Equal(got, whole) {
			t.Fatalf("to %d: %d samples in pieces, %d whole, or they differ", to, len(got), len(whole))
		}
	}
}

func TestLevelAndTrim(t *testing.T) {
	if got := Level(tone(24000, 500, 1, 100*time.Millisecond)); math.Abs(got-(-3.01)) > 0.05 {
		t.Fatalf("a full scale tone at %.2f dB", got)
	}
	if Level(nil) != -120 || Level(make([]int16, 100)) != -120 {
		t.Fatal("silence has a level")
	}
	c := Clip{Rate: 16000, Samples: join(silence(16000, 400*time.Millisecond), tone(16000, 300, 0.3, 500*time.Millisecond), silence(16000, 700*time.Millisecond))}
	got := Trim(c, -45, 100*time.Millisecond)
	if d := got.Duration(); d < 690*time.Millisecond || d > 720*time.Millisecond {
		t.Fatalf("trimmed to %v, want the half second of tone with a tenth each side", d)
	}
	if empty := Trim(Clip{Rate: 16000, Samples: silence(16000, time.Second)}, -45, 0); len(empty.Samples) != 0 || empty.Rate != 16000 {
		t.Fatalf("silence trimmed to %d samples", len(empty.Samples))
	}
}

func detect(d Detector, s []int16, chunk int) []Event {
	var out []Event
	for at := 0; at < len(s); at += chunk {
		out = append(out, d.Write(s[at:min(at+chunk, len(s))])...)
	}
	return out
}

func ms(at int64, rate int) int { return int(at * 1000 / int64(rate)) }

func TestDetectorFindsSpeech(t *testing.T) {
	rooms := map[string]func(rate int, d time.Duration) []int16{
		"silence": func(rate int, d time.Duration) []int16 { return silence(rate, d) },
		"hiss":    func(rate int, d time.Duration) []int16 { return noise(rate, 0.01, d, 3) },
		"hum": func(rate int, d time.Duration) []int16 {
			return mix(tone(rate, 60, 0.05, d), tone(rate, 120, 0.03, d), tone(rate, 180, 0.02, d))
		},
	}
	for _, rate := range []int{24000, 16000, 8000} {
		for name, room := range rooms {
			total := 6 * time.Second
			// Speech from 1.5 s to 3 s and from 4 s to 4.8 s, more than half a second apart
			s := mix(room(rate, total), join(silence(rate, 1500*time.Millisecond), voice(rate, 0.5, 1500*time.Millisecond), silence(rate, time.Second), voice(rate, 0.5, 800*time.Millisecond)))
			d := NewEnergyDetector(DetectorConfig{Rate: rate, PrefixPadding: 300 * time.Millisecond, Silence: 500 * time.Millisecond})
			events := detect(d, s, rate/100*3)
			if len(events) != 4 {
				t.Fatalf("%s at %d Hz: %d events %v, want two turns", name, rate, len(events), events)
			}
			want := []struct {
				kind     EventKind
				from, to int
			}{{SpeechStarted, 1150, 1400}, {SpeechStopped, 3000, 3250}, {SpeechStarted, 3650, 3900}, {SpeechStopped, 4800, 5050}}
			for i, e := range events {
				if at := ms(e.At, rate); e.Kind != want[i].kind || at < want[i].from || at > want[i].to {
					t.Errorf("%s at %d Hz: event %d is %d at %d ms, want %d within %d to %d", name, rate, i, e.Kind, at, want[i].kind, want[i].from, want[i].to)
				}
			}
		}
	}
}

func TestDetectorIgnoresWhatIsNotSpeech(t *testing.T) {
	const rate = 24000
	cases := map[string][]int16{
		"a click":          join(silence(rate, time.Second), noise(rate, 0.8, 30*time.Millisecond, 5), silence(rate, 2*time.Second)),
		"a cough":          join(silence(rate, time.Second), voice(rate, 0.6, 80*time.Millisecond), silence(rate, 2*time.Second)),
		"a fan starting":   join(silence(rate, time.Second), noise(rate, 0.08, 4*time.Second, 9)),
		"a loud hiss":      noise(rate, 0.2, 4*time.Second, 11),
		"digital silence":  silence(rate, 3*time.Second),
		"a room that hums": mix(tone(rate, 50, 0.2, 4*time.Second), tone(rate, 100, 0.1, 4*time.Second), noise(rate, 0.003, 4*time.Second, 13)),
	}
	for name, s := range cases {
		d := NewEnergyDetector(DetectorConfig{Rate: rate})
		if events := detect(d, s, 480); len(events) != 0 {
			t.Errorf("%s set off the detector: %v", name, events)
		}
	}
}

func TestDetectorLetsGoOfASteadyTone(t *testing.T) {
	const rate = 16000
	d := NewEnergyDetector(DetectorConfig{Rate: rate})
	events := detect(d, join(silence(rate, time.Second), tone(rate, 1000, 0.3, 8*time.Second)), 320)
	if len(events) != 2 || events[0].Kind != SpeechStarted || events[1].Kind != SpeechStopped {
		t.Fatalf("a tone that never ends gave %v, want one turn opened and then closed", events)
	}
	if at := ms(events[1].At, rate); at > 4500 {
		t.Fatalf("the tone held its turn until %d ms", at)
	}
	// Speech over the tone is still found once the tone is the room
	d.Reset()
	s := mix(tone(rate, 1000, 0.005, 5*time.Second), join(silence(rate, 3*time.Second), voice(rate, 0.6, time.Second)))
	events = detect(d, s, 320)
	if len(events) != 2 || ms(events[0].At, rate) < 2600 || ms(events[0].At, rate) > 3200 {
		t.Fatalf("speech over the tone gave %v", events)
	}
}

func TestDetectorThresholdAndPadding(t *testing.T) {
	const rate = 24000
	// Quiet speech in a noisy room, about 15 dB over it within the speech band: found when eager, passed over when not
	s := mix(noise(rate, 0.02, 4*time.Second, 21), join(silence(rate, 2*time.Second), voice(rate, 0.25, time.Second)))
	if events := detect(NewEnergyDetector(DetectorConfig{Rate: rate, Threshold: 0.1}), s, 480); len(events) != 2 {
		t.Fatalf("an eager detector gave %v", events)
	}
	if events := detect(NewEnergyDetector(DetectorConfig{Rate: rate, Threshold: 0.95}), s, 480); len(events) != 0 {
		t.Fatalf("a strict detector gave %v", events)
	}
	// The prefix reaches back from where speech was found and never past the start or the turn before
	loud := join(silence(rate, 100*time.Millisecond), voice(rate, 0.5, time.Second), silence(rate, time.Second))
	none := detect(NewEnergyDetector(DetectorConfig{Rate: rate}), loud, 480)
	padded := detect(NewEnergyDetector(DetectorConfig{Rate: rate, PrefixPadding: time.Second}), loud, 480)
	if len(none) != 2 || len(padded) != 2 || padded[0].At != 0 || none[0].At <= 0 {
		t.Fatalf("starts at %v unpadded and %v padded by more than there is", none, padded)
	}
	// A longer silence joins two bursts into one turn
	gap := join(silence(rate, 500*time.Millisecond), voice(rate, 0.5, 700*time.Millisecond), silence(rate, 700*time.Millisecond), voice(rate, 0.5, 700*time.Millisecond), silence(rate, 2*time.Second))
	if events := detect(NewEnergyDetector(DetectorConfig{Rate: rate, Silence: 500 * time.Millisecond}), gap, 480); len(events) != 4 {
		t.Fatalf("half a second of silence gave %v, want two turns", events)
	}
	if events := detect(NewEnergyDetector(DetectorConfig{Rate: rate, Silence: time.Second}), gap, 480); len(events) != 2 {
		t.Fatalf("a second of silence gave %v, want one turn", events)
	}
}

func TestDetectorWritesOfAnySize(t *testing.T) {
	const rate = 24000
	s := join(silence(rate, 700*time.Millisecond), voice(rate, 0.5, 900*time.Millisecond), silence(rate, time.Second))
	want := detect(NewEnergyDetector(DetectorConfig{Rate: rate}), s, len(s))
	for _, chunk := range []int{1, 7, 479, 480, 481, 4096} {
		if got := detect(NewEnergyDetector(DetectorConfig{Rate: rate}), s, chunk); !slices.Equal(got, want) {
			t.Fatalf("in writes of %d: %v, whole: %v", chunk, got, want)
		}
	}
	if len(want) != 2 {
		t.Fatalf("whole: %v", want)
	}
}

// One layer III frame filled with a byte: 24 kHz mono at 64 kbps for MPEG 2, 44.1 kHz stereo at 128 kbps for MPEG 1
func frameOf(mpeg1 bool, fill byte) []byte {
	if mpeg1 {
		return append([]byte{0xFF, 0xFB, 0x90, 0x00}, bytes.Repeat([]byte{fill}, 413)...)
	}
	return append([]byte{0xFF, 0xF3, 0x84, 0xC0}, bytes.Repeat([]byte{fill}, 188)...)
}

func TestMP3Frames(t *testing.T) {
	sound := bytes.Repeat(frameOf(false, 7), 10)
	info := frameOf(false, 0)
	copy(info[13:], "Info")
	tag := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0, 5}, "junk!"...)
	trailer := append([]byte("TAG"), make([]byte, 125)...)
	cases := map[string][]byte{
		"frames alone":                 sound,
		"a tag before":                 slices.Concat(tag, sound),
		"a length table":               slices.Concat(info, sound),
		"a tag and a length table":     slices.Concat(tag, info, sound),
		"two tags":                     slices.Concat(tag, tag, sound),
		"junk before the first frame":  slices.Concat([]byte{0, 1, 2}, sound),
		"a tag after the last frame":   slices.Concat(sound, trailer),
		"a frame cut short at the end": slices.Concat(sound, frameOf(false, 7)[:100]),
	}
	for name, file := range cases {
		frames, length := MP3Frames(file)
		if !bytes.Equal(frames, sound) || length != 240*time.Millisecond {
			t.Errorf("%s: %d bytes playing %v, want the ten frames playing 240ms", name, len(frames), length)
		}
	}
	// MPEG 1 frames are twice as long in samples, and its length table sits further in for stereo
	loud := bytes.Repeat(frameOf(true, 9), 5)
	xing := frameOf(true, 0)
	copy(xing[36:], "Xing")
	if frames, length := MP3Frames(slices.Concat(xing, loud)); !bytes.Equal(frames, loud) || length != Duration(5*1152, 44100) {
		t.Fatalf("mpeg 1: %d bytes playing %v", len(frames), length)
	}
	// What holds no frame comes back as it is, with no length
	for _, not := range [][]byte{nil, []byte("RIFF....WAVE"), {0xFF, 0xF3}, append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0x7F, 0x7F}, 1, 2, 3)} {
		if frames, length := MP3Frames(not); length != 0 || !bytes.Equal(frames, not) {
			t.Fatalf("%q read as %v of mp3", not, length)
		}
	}
	// Two files joined are one run of frames playing as long as both
	if frames, length := MP3Frames(slices.Concat(sound, sound)); len(frames) != 2*len(sound) || length != 480*time.Millisecond {
		t.Fatalf("joined: %v", length)
	}
}

func TestDataURL(t *testing.T) {
	wav := WriteWAV(Clip{Rate: 24000, Samples: []int16{1, 2, 3}})
	got, mediaType, ok := ParseDataURL(DataURL(wav))
	if !ok || mediaType != "audio/wav" || !bytes.Equal(got, wav) {
		t.Fatalf("round trip %q %v", mediaType, ok)
	}
	if got, mediaType, ok = ParseDataURL("data:audio/mpeg;codecs=mp3;base64,SUQz"); !ok || mediaType != "audio/mpeg" || string(got) != "ID3" {
		t.Fatalf("with a parameter: %q %q %v", got, mediaType, ok)
	}
	for _, bad := range []string{"", "UklGRg==", "data:audio/wav,plain", "data:audio/wav;base64,@@", "https://x/y.wav"} {
		if _, _, ok := ParseDataURL(bad); ok {
			t.Fatalf("%q read as a data URL", bad)
		}
	}
}
