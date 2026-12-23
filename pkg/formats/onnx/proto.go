package onnx

import (
	"errors"
	"io"
	"strconv"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	maxMetaLen     = 1 << 16
	maxTensors     = 1 << 20
	maxPackedDims  = 1 << 10
	onnxBufSize    = 64 << 10
)

// ONNX TensorProto.DataType numbers mapped to display names and element bit widths.
var onnxTypes = map[int32]struct {
	name string
	bits uint64
}{
	1:  {"F32", 32},
	2:  {"U8", 8},
	3:  {"I8", 8},
	4:  {"U16", 16},
	5:  {"I16", 16},
	6:  {"I32", 32},
	7:  {"I64", 64},
	9:  {"BOOL", 8},
	10: {"F16", 16},
	11: {"F64", 64},
	12: {"U32", 32},
	13: {"U64", 64},
	16: {"BF16", 16},
	17: {"F8_E4M3", 8},
	18: {"F8_E4M3UZ", 8},
	19: {"F8_E5M2", 8},
	20: {"F8_E5M2UZ", 8},
	21: {"U4", 4},
	22: {"I4", 4},
}

// protoCursor scans a protobuf message range over an io.ReaderAt without reading skipped byte payloads.
type protoCursor struct {
	ra  io.ReaderAt
	off int64
	end int64
	buf []byte
	pos int
	lim int
}

func newProtoCursor(ra io.ReaderAt, start, end int64) *protoCursor {
	return &protoCursor{ra: ra, off: start, end: end, buf: make([]byte, onnxBufSize)}
}

func (c *protoCursor) rem() int64 { return c.end - c.off }

func (c *protoCursor) fill(need int) error {
	avail := c.lim - c.pos
	if avail >= need {
		return nil
	}
	if int64(need) > c.rem() {
		return io.ErrUnexpectedEOF
	}
	copy(c.buf, c.buf[c.pos:c.lim])
	c.lim = avail
	c.pos = 0
	for c.lim < need {
		toRead := min(int64(len(c.buf)-c.lim), c.end-(c.off+int64(c.lim)))
		if toRead <= 0 {
			return io.ErrUnexpectedEOF
		}
		n, err := c.ra.ReadAt(c.buf[c.lim:c.lim+int(toRead)], c.off+int64(c.lim))
		c.lim += n
		if err != nil && err != io.EOF {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func (c *protoCursor) readVarint() (uint64, error) {
	var v uint64
	var shift uint
	for {
		if err := c.fill(1); err != nil {
			return 0, err
		}
		b := c.buf[c.pos]
		c.pos++
		c.off++
		v |= uint64(b&0x7f) << shift
		if b < 0x80 {
			return v, nil
		}
		shift += 7
		if shift >= 64 {
			return 0, errors.New("varint overflow")
		}
	}
}

func (c *protoCursor) skip(n int64) error {
	if n < 0 || n > c.rem() {
		return io.ErrUnexpectedEOF
	}
	avail := int64(c.lim - c.pos)
	if n <= avail {
		c.pos += int(n)
		c.off += n
		return nil
	}
	c.off += n
	c.pos = 0
	c.lim = 0
	return nil
}

func (c *protoCursor) readBytes(n int64) ([]byte, error) {
	if n < 0 || n > c.rem() {
		return nil, io.ErrUnexpectedEOF
	}
	out := make([]byte, n)
	got := 0
	avail := c.lim - c.pos
	if avail > 0 {
		take := min(int(n), avail)
		copy(out, c.buf[c.pos:c.pos+take])
		c.pos += take
		c.off += int64(take)
		got = take
	}
	for int64(got) < n {
		k, err := c.ra.ReadAt(out[got:], c.off)
		got += k
		c.off += int64(k)
		if err != nil && err != io.EOF {
			return nil, err
		}
		if k == 0 && int64(got) < n {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return out, nil
}

func (c *protoCursor) skipField(wtype protowire.Type) error {
	switch wtype {
	case protowire.VarintType:
		_, err := c.readVarint()
		return err
	case protowire.Fixed32Type:
		return c.skip(4)
	case protowire.Fixed64Type:
		return c.skip(8)
	case protowire.BytesType:
		n, err := c.readVarint()
		if err != nil {
			return err
		}
		return c.skip(int64(n))
	default:
		return errors.New("unsupported protobuf wire type")
	}
}

// readONNX parses ONNX ModelProto metadata and GraphProto initializer TensorProto headers
// over an io.ReaderAt while skipping tensor raw_data payloads by offset.
func readONNX(ra io.ReaderAt, size int64) (map[string]string, []*v1.TensorInfo, error) {
	if size <= 0 {
		return nil, nil, errors.New("empty onnx file")
	}
	c := newProtoCursor(ra, 0, size)
	meta := map[string]string{}
	var tensors []*v1.TensorInfo
	var hasIR, hasGraph bool

	for c.rem() > 0 {
		tag, err := c.readVarint()
		if err != nil {
			return nil, nil, err
		}
		num, wtype := protowire.DecodeTag(tag)
		if num <= 0 {
			return nil, nil, errors.New("invalid protobuf field number")
		}
		switch {
		case num == 1 && wtype == protowire.VarintType:
			v, err := c.readVarint()
			if err != nil {
				return nil, nil, err
			}
			// Valid ONNX IR versions are small positive integers (1..100).
			if v == 0 || v > 100 {
				return nil, nil, errors.New("implausible onnx ir_version")
			}
			hasIR = true
			meta[prefix+"ir_version"] = strconv.FormatUint(v, 10)
		case num == 2 && wtype == protowire.BytesType:
			s, err := readSmallString(c)
			if err != nil {
				return nil, nil, err
			}
			if s != "" {
				meta[prefix+"producer_name"] = s
			}
		case num == 3 && wtype == protowire.BytesType:
			s, err := readSmallString(c)
			if err != nil {
				return nil, nil, err
			}
			if s != "" {
				meta[prefix+"producer_version"] = s
			}
		case num == 7 && wtype == protowire.BytesType:
			n, err := c.readVarint()
			if err != nil {
				return nil, nil, err
			}
			end := c.off + int64(n)
			if end > c.end {
				return nil, nil, io.ErrUnexpectedEOF
			}
			hasGraph = true
			gt, err := readGraph(ra, c.off, end)
			if err != nil {
				return nil, nil, err
			}
			tensors = append(tensors, gt...)
			if err := c.skip(int64(n)); err != nil {
				return nil, nil, err
			}
		case num == 14 && wtype == protowire.BytesType:
			k, v, err := readKV(c)
			if err != nil {
				return nil, nil, err
			}
			if k != "" {
				meta[prefix+"meta."+k] = v
			}
		default:
			if err := c.skipField(wtype); err != nil {
				return nil, nil, err
			}
		}
	}
	if !hasIR && !hasGraph {
		return nil, nil, errors.New("not an onnx ModelProto")
	}
	return meta, tensors, nil
}

func readSmallString(c *protoCursor) (string, error) {
	n, err := c.readVarint()
	if err != nil {
		return "", err
	}
	if n > maxMetaLen {
		return "", c.skip(int64(n))
	}
	b, err := c.readBytes(int64(n))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func readKV(c *protoCursor) (string, string, error) {
	n, err := c.readVarint()
	if err != nil {
		return "", "", err
	}
	if n > maxMetaLen*2 {
		return "", "", c.skip(int64(n))
	}
	b, err := c.readBytes(int64(n))
	if err != nil {
		return "", "", err
	}
	var key, val string
	for len(b) > 0 {
		num, wtype, m := protowire.ConsumeTag(b)
		if m < 0 {
			return "", "", protowire.ParseError(m)
		}
		b = b[m:]
		if wtype == protowire.BytesType && (num == 1 || num == 2) {
			s, k := protowire.ConsumeString(b)
			if k < 0 {
				return "", "", protowire.ParseError(k)
			}
			b = b[k:]
			if num == 1 {
				key = s
			} else {
				val = s
			}
			continue
		}
		k := protowire.ConsumeFieldValue(num, wtype, b)
		if k < 0 {
			return "", "", protowire.ParseError(k)
		}
		b = b[k:]
	}
	return key, val, nil
}

func readGraph(ra io.ReaderAt, start, end int64) ([]*v1.TensorInfo, error) {
	c := newProtoCursor(ra, start, end)
	var out []*v1.TensorInfo
	for c.rem() > 0 {
		tag, err := c.readVarint()
		if err != nil {
			return nil, err
		}
		num, wtype := protowire.DecodeTag(tag)
		if num <= 0 {
			return nil, errors.New("invalid graph field number")
		}
		if num == 5 && wtype == protowire.BytesType {
			n, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			tend := c.off + int64(n)
			if tend > c.end {
				return nil, io.ErrUnexpectedEOF
			}
			t, err := readTensor(ra, c.off, tend)
			if err != nil {
				return nil, err
			}
			if t != nil {
				out = append(out, t)
				if len(out) > maxTensors {
					return nil, errors.New("too many onnx tensors")
				}
			}
			if err := c.skip(int64(n)); err != nil {
				return nil, err
			}
			continue
		}
		if err := c.skipField(wtype); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func readTensor(ra io.ReaderAt, start, end int64) (*v1.TensorInfo, error) {
	c := newProtoCursor(ra, start, end)
	var (
		name         string
		dims         []uint64
		dataType     int32
		rawBytes     uint64
		extBytes     uint64
		typedBytes   uint64
	)
	for c.rem() > 0 {
		tag, err := c.readVarint()
		if err != nil {
			return nil, err
		}
		num, wtype := protowire.DecodeTag(tag)
		if num <= 0 {
			return nil, errors.New("invalid tensor field number")
		}
		switch {
		case num == 1 && wtype == protowire.VarintType:
			d, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			dims = append(dims, d)
		case num == 1 && wtype == protowire.BytesType:
			n, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			if n > maxPackedDims*10 {
				return nil, errors.New("packed dims too large")
			}
			b, err := c.readBytes(int64(n))
			if err != nil {
				return nil, err
			}
			for len(b) > 0 {
				d, k := protowire.ConsumeVarint(b)
				if k < 0 {
					return nil, protowire.ParseError(k)
				}
				dims = append(dims, d)
				b = b[k:]
			}
		case num == 2 && wtype == protowire.VarintType:
			v, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			dataType = int32(v)
		case num == 8 && wtype == protowire.BytesType:
			s, err := readSmallString(c)
			if err != nil {
				return nil, err
			}
			name = s
		case num == 9 && wtype == protowire.BytesType:
			n, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			rawBytes = n
			if err := c.skip(int64(n)); err != nil {
				return nil, err
			}
		case num == 13 && wtype == protowire.BytesType:
			k, v, err := readKV(c)
			if err != nil {
				return nil, err
			}
			if k == "length" {
				if parsed, err := strconv.ParseUint(v, 10, 64); err == nil {
					extBytes = parsed
				}
			}
		case (num == 4 || num == 5 || num == 7 || num == 10 || num == 11 || num == 12) && wtype == protowire.BytesType:
			// Packed typed inline data arrays; skip without reading.
			n, err := c.readVarint()
			if err != nil {
				return nil, err
			}
			typedBytes += n
			if err := c.skip(int64(n)); err != nil {
				return nil, err
			}
		default:
			if err := c.skipField(wtype); err != nil {
				return nil, err
			}
		}
	}
	if name == "" && len(dims) == 0 && dataType == 0 {
		return nil, nil
	}
	elements := uint64(1)
	if len(dims) == 0 && dataType == 0 {
		elements = 0
	}
	for _, d := range dims {
		elements *= d
	}
	dtName, bits := "", uint64(32)
	if info, ok := onnxTypes[dataType]; ok {
		dtName, bits = info.name, info.bits
	}
	byteSize := rawBytes
	if byteSize == 0 {
		byteSize = extBytes
	}
	if byteSize == 0 {
		byteSize = typedBytes
	}
	if byteSize == 0 && elements > 0 {
		byteSize = (elements*bits + 7) / 8
	}
	return &v1.TensorInfo{
		Name:     name,
		Dtype:    dtName,
		Bytes:    byteSize,
		Elements: elements,
		Shape:    dims,
	}, nil
}
