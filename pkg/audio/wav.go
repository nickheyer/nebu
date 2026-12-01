package audio

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Returned for bytes that are not a WAV file this package reads
var ErrFormat = errors.New("not a WAV file of PCM or float samples")

// The length a stream writes in its header when it does not know how much follows
const unknownLength = 0xFFFFFFFF

const (
	wavPCM        = 1
	wavFloat      = 3
	wavExtensible = 0xFFFE
)

// Whether bytes open as a RIFF WAVE file
func IsWAV(b []byte) bool {
	return len(b) >= 12 && string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE"
}

// Reads a WAV file of 8, 16, 24 or 32 bit integers or 32 or 64 bit floats into mono 16 bit samples.
// A data chunk of unknown or overlong length, as a stream writes it, runs to the end of the bytes.
func ReadWAV(b []byte) (Clip, error) {
	if !IsWAV(b) {
		return Clip{}, ErrFormat
	}
	var format, channels, bits int
	var rate int
	seen := false
	for at := 12; at+8 <= len(b); {
		id, size := string(b[at:at+4]), int(binary.LittleEndian.Uint32(b[at+4:]))
		body := at + 8
		switch id {
		case "fmt ":
			if size < 16 || body+16 > len(b) {
				return Clip{}, fmt.Errorf("%w: its format chunk is cut short", ErrFormat)
			}
			format = int(binary.LittleEndian.Uint16(b[body:]))
			channels = int(binary.LittleEndian.Uint16(b[body+2:]))
			rate = int(binary.LittleEndian.Uint32(b[body+4:]))
			bits = int(binary.LittleEndian.Uint16(b[body+14:]))
			// An extensible header names the real format in the first two bytes of its sub format
			if format == wavExtensible && size >= 26 && body+26 <= len(b) {
				format = int(binary.LittleEndian.Uint16(b[body+24:]))
			}
			seen = true
		case "data":
			if !seen {
				return Clip{}, fmt.Errorf("%w: its samples come before its format", ErrFormat)
			}
			end := body + size
			if size < 0 || uint32(size) == unknownLength || end > len(b) || size == 0 {
				end = len(b)
			}
			samples, err := decodeWAV(b[body:end], format, bits)
			if err != nil {
				return Clip{}, err
			}
			if channels < 1 || rate < 1 {
				return Clip{}, fmt.Errorf("%w: %d channels at %d Hz", ErrFormat, channels, rate)
			}
			return Clip{Rate: rate, Samples: Mono(samples, channels)}, nil
		}
		// Chunks are padded to an even length
		next := body + size + size&1
		if size < 0 || next <= at {
			break
		}
		at = next
	}
	return Clip{}, fmt.Errorf("%w: it holds no samples", ErrFormat)
}

// Samples of one WAV encoding as 16 bit
func decodeWAV(b []byte, format, bits int) ([]int16, error) {
	switch {
	case format == wavPCM && bits == 16:
		return Decode16(b), nil
	case format == wavPCM && bits == 8:
		out := make([]int16, len(b))
		for i, v := range b {
			out[i] = (int16(v) - 128) << 8
		}
		return out, nil
	case format == wavPCM && bits == 24:
		out := make([]int16, len(b)/3)
		for i := range out {
			out[i] = int16(uint16(b[3*i+1]) | uint16(b[3*i+2])<<8)
		}
		return out, nil
	case format == wavPCM && bits == 32:
		out := make([]int16, len(b)/4)
		for i := range out {
			out[i] = int16(int32(binary.LittleEndian.Uint32(b[4*i:])) >> 16)
		}
		return out, nil
	case format == wavFloat && bits == 32:
		out := make([]int16, len(b)/4)
		for i := range out {
			out[i] = clip16(float64(math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))))
		}
		return out, nil
	case format == wavFloat && bits == 64:
		out := make([]int16, len(b)/8)
		for i := range out {
			out[i] = clip16(math.Float64frombits(binary.LittleEndian.Uint64(b[8*i:])))
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: format %d at %d bits", ErrFormat, format, bits)
}

// The 44 byte header of mono 16 bit samples, for data of a known byte length
func WAVHeader(rate, dataBytes int) []byte {
	return wavHeader(rate, uint32(36+dataBytes), uint32(dataBytes))
}

// The header a stream opens with before it knows how much it will write, both lengths at their largest, which players
// read as running to the end
func WAVStreamHeader(rate int) []byte {
	return wavHeader(rate, unknownLength, unknownLength)
}

func wavHeader(rate int, riff, data uint32) []byte {
	h := make([]byte, 44)
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], riff)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16)
	binary.LittleEndian.PutUint16(h[20:], wavPCM)
	binary.LittleEndian.PutUint16(h[22:], 1)
	binary.LittleEndian.PutUint32(h[24:], uint32(rate))
	binary.LittleEndian.PutUint32(h[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(h[32:], 2)
	binary.LittleEndian.PutUint16(h[34:], 16)
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], data)
	return h
}

// A clip as a whole WAV file
func WriteWAV(c Clip) []byte {
	data := Encode16(c.Samples)
	return append(WAVHeader(c.Rate, len(data)), data...)
}

const wavDataURL = "data:audio/wav;base64,"

// A WAV file as a data URL, the form a speech request carries a clip in
func DataURL(wav []byte) string {
	return wavDataURL + base64.StdEncoding.EncodeToString(wav)
}

// The bytes and the media type of a base64 data URL, false for anything else
func ParseDataURL(s string) ([]byte, string, bool) {
	rest, ok := strings.CutPrefix(s, "data:")
	if !ok {
		return nil, "", false
	}
	head, body, ok := strings.Cut(rest, ",")
	mediaType, encoding, _ := strings.Cut(head, ";")
	if !ok || !strings.HasSuffix(";"+encoding, ";base64") {
		return nil, "", false
	}
	data, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, "", false
	}
	return data, mediaType, true
}
