package audio

import "time"

// MPEG audio layer III tables: kilobits a second by version and index, and samples a second by version and index
var (
	mp3Bitrates = [2][16]int{
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0},
	}
	mp3Rates = [4][3]int{{11025, 12000, 8000}, {}, {22050, 24000, 16000}, {44100, 48000, 32000}}
)

// One frame's header
type mp3Frame struct {
	// Bytes the frame takes, samples it holds for each channel, and samples a second
	size, samples, rate int
	// Where a Xing, Info or VBRI tag would sit in it
	tag int
}

// Reads a layer III frame header, false for anything else
func mp3Header(b []byte) (mp3Frame, bool) {
	if len(b) < 4 || b[0] != 0xFF || b[1]&0xE0 != 0xE0 {
		return mp3Frame{}, false
	}
	version, layer := int(b[1]>>3&3), int(b[1]>>1&3)
	bitrate, rate, padding := int(b[2]>>4), int(b[2]>>2&3), int(b[2]>>1&1)
	if version == 1 || layer != 1 || bitrate == 0 || bitrate == 15 || rate == 3 {
		return mp3Frame{}, false
	}
	mono := b[3]>>6 == 3
	f := mp3Frame{rate: mp3Rates[version][rate]}
	if version == 3 {
		f.samples = 1152
		f.size = 144000*mp3Bitrates[0][bitrate]/f.rate + padding
		f.tag = 4 + 32
		if mono {
			f.tag = 4 + 17
		}
	} else {
		f.samples = 576
		f.size = 72000*mp3Bitrates[1][bitrate]/f.rate + padding
		f.tag = 4 + 17
		if mono {
			f.tag = 4 + 9
		}
	}
	return f, f.size > 4
}

// Where the audio of an MP3 file begins: past an ID3 tag, and past a first frame that holds no sound but a table of
// the file's length, which is wrong once the file is one of several written one after another
func mp3Start(b []byte) int {
	at := 0
	for len(b)-at >= 10 && string(b[at:at+3]) == "ID3" {
		next := at + 10 + (int(b[at+6]&0x7F)<<21 | int(b[at+7]&0x7F)<<14 | int(b[at+8]&0x7F)<<7 | int(b[at+9]&0x7F))
		// A tag may close with a footer as long as its header
		if b[at+5]&0x10 != 0 {
			next += 10
		}
		if next > len(b) {
			return 0
		}
		at = next
	}
	// Junk before the first frame is stepped over, as players do
	for at < len(b) {
		if f, ok := mp3Header(b[at:]); ok {
			if at+f.size <= len(b) && lengthTag(b[at:at+f.size], f) {
				return at + f.size
			}
			return at
		}
		at++
	}
	return 0
}

func lengthTag(frame []byte, f mp3Frame) bool {
	for _, at := range []int{f.tag, 4 + 32} {
		if at+4 > len(frame) {
			continue
		}
		switch string(frame[at : at+4]) {
		case "Xing", "Info", "VBRI":
			return true
		}
	}
	return false
}

// The frames of an MP3 file alone, which may be written after another's, and how long they play. The bytes as they
// are and no length when they hold no frame
func MP3Frames(b []byte) ([]byte, time.Duration) {
	start := mp3Start(b)
	samples, rate := 0, 0
	at := start
	for at < len(b) {
		f, ok := mp3Header(b[at:])
		if !ok || at+f.size > len(b) {
			break
		}
		samples, rate = samples+f.samples, f.rate
		at += f.size
	}
	if samples == 0 {
		return b, 0
	}
	// What follows the last whole frame, a tag at the file's end, is left behind with what came before the first
	return b[start:at], Duration(samples, rate)
}
