package audio

// G.711 companding, the 8 kHz telephone encodings a realtime session may speak

const (
	ulawBias = 0x84
	ulawClip = 32635
)

// The segment a magnitude falls in, by its highest set bit above the seventh
func segment(v int) int {
	seg := 0
	for v >>= 7; v > 1 && seg < 7; v >>= 1 {
		seg++
	}
	return seg
}

// One sample as mu-law
func EncodeUlaw(s int16) byte {
	v := int(s)
	sign := 0
	if v < 0 {
		v, sign = -v, 0x80
	}
	v = min(v, ulawClip) + ulawBias
	seg := segment(v)
	return ^byte(sign | seg<<4 | (v>>(seg+3))&0x0F)
}

// One mu-law byte as a sample
func DecodeUlaw(b byte) int16 {
	b = ^b
	v := (int(b&0x0F)<<3 + ulawBias) << (b & 0x70 >> 4)
	if b&0x80 != 0 {
		return int16(ulawBias - v)
	}
	return int16(v - ulawBias)
}

// One sample as A-law
func EncodeAlaw(s int16) byte {
	v := int(s)
	sign := 0x80
	if v < 0 {
		v, sign = -v-1, 0
	}
	v = min(v, 32767)
	var out int
	if v < 256 {
		out = v >> 4
	} else {
		seg := segment(v)
		out = seg<<4 | (v>>(seg+3))&0x0F
	}
	return byte(sign|out) ^ 0x55
}

// One A-law byte as a sample
func DecodeAlaw(b byte) int16 {
	b ^= 0x55
	seg := int(b & 0x70 >> 4)
	v := int(b&0x0F)<<4 + 8
	if seg > 0 {
		v = (v + 0x100) << (seg - 1)
	}
	if b&0x80 != 0 {
		return int16(v)
	}
	return int16(-v)
}

// Samples as mu-law bytes
func ToUlaw(s []int16) []byte {
	out := make([]byte, len(s))
	for i, v := range s {
		out[i] = EncodeUlaw(v)
	}
	return out
}

// Mu-law bytes as samples
func FromUlaw(b []byte) []int16 {
	out := make([]int16, len(b))
	for i, v := range b {
		out[i] = DecodeUlaw(v)
	}
	return out
}

// Samples as A-law bytes
func ToAlaw(s []int16) []byte {
	out := make([]byte, len(s))
	for i, v := range s {
		out[i] = EncodeAlaw(v)
	}
	return out
}

// A-law bytes as samples
func FromAlaw(b []byte) []int16 {
	out := make([]int16, len(b))
	for i, v := range b {
		out[i] = DecodeAlaw(v)
	}
	return out
}
