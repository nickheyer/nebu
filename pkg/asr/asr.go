// Package asr transcribes recordings with a NeMo transducer exported as ONNX graphs, run in this process by ONNX
// Runtime, which is opened as a shared library without cgo.
package asr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/audio"
	ort "github.com/shota3506/onnxruntime-purego/onnxruntime"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	// The sample rate the model hears at.
	Rate = 16000
	// The ONNX Runtime API version asked of the library, which every release from 1.23 answers.
	apiVersion = 23
	// Seconds one feature frame covers before the encoder subsamples.
	hop = 0.01
	// The most tokens one frame may emit.
	perFrame = 10
	// The longest stretch heard at once, and the share of its end searched for a pause to cut at.
	window, search = 40 * time.Second, 0.25
)

// The mark a vocabulary puts where a word begins.
const wordStart = "▁"

// The files of a NeMo ONNX export, by what each name begins with.
const (
	preprocessorFile = "nemo"
	encoderFile      = "encoder"
	decoderFile      = "decoder_joint"
	vocabFile        = "vocab.txt"
	configFile       = "config.json"
)

// The decoder's state inputs and the vocabulary's blank token.
const (
	stateInput = "input_states_1"
	blankToken = "<blk>"
)

// A word with when it began and ended, in seconds.
type Word struct {
	Text       string
	Start, End float64
}

type Model struct {
	rt            *ort.Runtime
	env           *ort.Env
	pre, enc, dec *ort.Session
	vocab         []string
	blank         int
	// Feature frames the encoder subsamples to one.
	stride int
	// Layers and width of the decoder's state.
	stateLayers, stateWidth int64
}

// The first ONNX file of a directory whose name begins with a prefix.
func find(dir, prefix string) (string, error) {
	names, err := filepath.Glob(filepath.Join(dir, prefix+"*.onnx"))
	if err != nil || len(names) == 0 {
		return "", fmt.Errorf("%s holds no %s*.onnx", dir, prefix)
	}
	sort.Strings(names)
	return names[0], nil
}

// Load opens the runtime's library and a directory's preprocessor, encoder, decoder and vocabulary. threads is
// how many each graph computes on, zero for the runtime's choice.
func Load(library, dir string, threads int) (*Model, error) {
	rt, err := ort.NewRuntime(library, apiVersion)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", library, err)
	}
	m := &Model{rt: rt, stride: 8}
	fail := func(err error) (*Model, error) {
		m.Close()
		return nil, err
	}
	if m.env, err = rt.NewEnv("nebu", ort.LoggingLevelWarning); err != nil {
		return fail(err)
	}
	for _, part := range []struct {
		prefix string
		into   **ort.Session
	}{{preprocessorFile, &m.pre}, {encoderFile, &m.enc}, {decoderFile, &m.dec}} {
		file, err := find(dir, part.prefix)
		if err != nil {
			return fail(err)
		}
		if *part.into, err = rt.NewSession(m.env, file, &ort.SessionOptions{IntraOpNumThreads: threads}); err != nil {
			return fail(fmt.Errorf("load %s: %w", filepath.Base(file), err))
		}
		if part.prefix == decoderFile {
			dims, err := inputDims(file, stateInput)
			if err != nil || len(dims) != 3 || dims[0] <= 0 || dims[2] <= 0 {
				return fail(fmt.Errorf("%s: the shape of %s is not read: %v %w", filepath.Base(file), stateInput, dims, errors.Join(err)))
			}
			m.stateLayers, m.stateWidth = dims[0], dims[2]
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, configFile)); err == nil {
		var config struct {
			Stride int `json:"subsampling_factor"`
		}
		if json.Unmarshal(raw, &config) == nil && config.Stride > 0 {
			m.stride = config.Stride
		}
	}
	if m.vocab, err = readVocab(filepath.Join(dir, vocabFile)); err != nil {
		return fail(err)
	}
	// The blank token, the vocabulary's last when it names none
	if m.blank = slices.Index(m.vocab, blankToken); m.blank < 0 {
		m.blank = len(m.vocab) - 1
	}
	return m, nil
}

// Reads a vocabulary of one token and its id on each line.
func readVocab(file string) ([]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var vocab []string
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		token, number, ok := strings.Cut(lines.Text(), " ")
		id, err := strconv.Atoi(strings.TrimSpace(number))
		if !ok || err != nil || id < 0 {
			continue
		}
		for len(vocab) <= id {
			vocab = append(vocab, "")
		}
		vocab[id] = token
	}
	if len(vocab) < 2 {
		return nil, fmt.Errorf("%s lists no vocabulary", file)
	}
	return vocab, lines.Err()
}

func (m *Model) Close() {
	for _, s := range []*ort.Session{m.pre, m.enc, m.dec} {
		if s != nil {
			s.Close()
		}
	}
	if m.env != nil {
		m.env.Close()
	}
	if m.rt != nil {
		m.rt.Close()
	}
}

func closeAll(values ...*ort.Value) {
	for _, v := range values {
		if v != nil {
			v.Close()
		}
	}
}

// Transcribe returns the words of mono samples at Rate. A long recording is cut at its pauses.
func (m *Model) Transcribe(ctx context.Context, samples []int16) ([]Word, error) {
	var words []Word
	for _, span := range audio.CutAtPauses(audio.Clip{Samples: samples, Rate: Rate}, window, search) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		heard, err := m.hear(ctx, samples[span[0]:span[1]])
		if err != nil {
			return nil, err
		}
		at := float64(span[0]) / Rate
		for _, w := range heard {
			words = append(words, Word{Text: w.Text, Start: w.Start + at, End: w.End + at})
		}
	}
	return words, nil
}

// Hears one stretch: features, the encoder, then the decoder a frame at a time.
func (m *Model) hear(ctx context.Context, samples []int16) ([]Word, error) {
	if len(samples) < Rate/10 {
		return nil, nil
	}
	wave := make([]float32, len(samples))
	for i, s := range samples {
		wave[i] = float32(s) / 32768
	}
	waves, err := ort.NewTensorValue(m.rt, wave, []int64{1, int64(len(wave))})
	if err != nil {
		return nil, err
	}
	lens, err := ort.NewTensorValue(m.rt, []int64{int64(len(wave))}, []int64{1})
	if err != nil {
		closeAll(waves)
		return nil, err
	}
	features, err := m.pre.Run(ctx, map[string]*ort.Value{"waveforms": waves, "waveforms_lens": lens})
	closeAll(waves, lens)
	if err != nil {
		return nil, fmt.Errorf("features: %w", err)
	}
	encoded, err := m.enc.Run(ctx, map[string]*ort.Value{"audio_signal": features["features"], "length": features["features_lens"]})
	closeAll(features["features"], features["features_lens"])
	if err != nil {
		return nil, fmt.Errorf("encoder: %w", err)
	}
	defer closeAll(encoded["outputs"], encoded["encoded_lengths"])
	frames, shape, err := ort.GetTensorData[float32](encoded["outputs"])
	if err != nil || len(shape) != 3 {
		return nil, fmt.Errorf("encoder answered a shape of %v: %w", shape, errors.Join(err))
	}
	width, count := int(shape[1]), int(shape[2])
	if lengths, _, err := ort.GetTensorData[int64](encoded["encoded_lengths"]); err == nil && len(lengths) > 0 && int(lengths[0]) < count {
		count = int(lengths[0])
	}
	return m.decode(ctx, frames, width, int(shape[2]), count)
}

// Decodes greedily. Each step gives the decoder one frame, the last token and its state. It answers a score for
// each token and, in a TDT model, for how many frames to skip.
func (m *Model) decode(ctx context.Context, frames []float32, width, stride, count int) ([]Word, error) {
	state1, state2 := make([]float32, m.stateLayers*m.stateWidth), make([]float32, m.stateLayers*m.stateWidth)
	frame := make([]float32, width)
	last := int32(m.blank)
	var tokens, at []int
	for t, emitted := 0, 0; t < count; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for d := range width {
			frame[d] = frames[d*stride+t]
		}
		logits, next1, next2, err := m.step(ctx, frame, last, state1, state2)
		if err != nil {
			return nil, err
		}
		size := len(m.vocab)
		if len(logits) < size {
			return nil, fmt.Errorf("the decoder answered %d scores for a vocabulary of %d", len(logits), size)
		}
		token, jump := argmax(logits[:size]), 0
		if len(logits) > size {
			jump = argmax(logits[size:])
		}
		if token != m.blank {
			state1, state2, last = next1, next2, int32(token)
			tokens, at = append(tokens, token), append(at, t)
			emitted++
		}
		switch {
		case jump > 0:
			t, emitted = t+jump, 0
		case token == m.blank || emitted == perFrame:
			t, emitted = t+1, 0
		}
	}
	return m.words(tokens, at, count), nil
}

func (m *Model) step(ctx context.Context, frame []float32, last int32, state1, state2 []float32) (logits, next1, next2 []float32, err error) {
	var in [5]*ort.Value
	defer func() { closeAll(in[:]...) }()
	if in[0], err = ort.NewTensorValue(m.rt, frame, []int64{1, int64(len(frame)), 1}); err != nil {
		return nil, nil, nil, err
	}
	if in[1], err = ort.NewTensorValue(m.rt, []int32{last}, []int64{1, 1}); err != nil {
		return nil, nil, nil, err
	}
	if in[2], err = ort.NewTensorValue(m.rt, []int32{1}, []int64{1}); err != nil {
		return nil, nil, nil, err
	}
	if in[3], err = ort.NewTensorValue(m.rt, state1, []int64{m.stateLayers, 1, m.stateWidth}); err != nil {
		return nil, nil, nil, err
	}
	if in[4], err = ort.NewTensorValue(m.rt, state2, []int64{m.stateLayers, 1, m.stateWidth}); err != nil {
		return nil, nil, nil, err
	}
	out, err := m.dec.Run(ctx, map[string]*ort.Value{"encoder_outputs": in[0], "targets": in[1], "target_length": in[2], "input_states_1": in[3], "input_states_2": in[4]})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("decoder: %w", err)
	}
	defer func() {
		for _, v := range out {
			v.Close()
		}
	}()
	// A value's data is the runtime's until the value is freed
	read := func(name string) []float32 {
		data, _, e := ort.GetTensorData[float32](out[name])
		if e != nil {
			err = errors.Join(err, fmt.Errorf("decoder answered no %s: %w", name, e))
			return nil
		}
		return append([]float32(nil), data...)
	}
	logits, next1, next2 = read("outputs"), read("output_states_1"), read("output_states_2")
	return logits, next1, next2, err
}

func argmax(v []float32) int {
	best := 0
	for i, x := range v {
		if x > v[best] {
			best = i
		}
	}
	return best
}

// Joins tokens into words. A word lasts from its first token's frame to the next word's.
func (m *Model) words(tokens, at []int, count int) []Word {
	second := hop * float64(m.stride)
	var out []Word
	for i, token := range tokens {
		piece := m.vocab[token]
		if strings.HasPrefix(piece, "<") && strings.HasSuffix(piece, ">") {
			continue
		}
		begins := strings.HasPrefix(piece, wordStart)
		piece = strings.ReplaceAll(piece, wordStart, "")
		when := float64(at[i]) * second
		if begins || len(out) == 0 {
			if n := len(out); n > 0 {
				out[n-1].End = when
			}
			out = append(out, Word{Start: when})
		}
		out[len(out)-1].Text += piece
	}
	if n := len(out); n > 0 {
		out[n-1].End = float64(count) * second
	}
	kept := out[:0]
	for _, w := range out {
		if w.Text != "" {
			kept = append(kept, w)
		}
	}
	return kept
}

func Text(words []Word) string {
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = w.Text
	}
	return strings.Join(parts, " ")
}

// The dimensions an ONNX file's graph declares for an input, a dimension of no fixed size being zero.
func inputDims(file, name string) ([]int64, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	// ModelProto.graph = 7, GraphProto.input = 11, ValueInfoProto.name = 1 and .type = 2, TypeProto.tensor_type = 1,
	// Tensor.shape = 2, TensorShapeProto.dim = 1, Dimension.dim_value = 1
	for _, graph := range fields(raw, 7) {
		for _, input := range fields(graph, 11) {
			if names := fields(input, 1); len(names) == 0 || string(names[0]) != name {
				continue
			}
			var dims []int64
			for _, typ := range fields(input, 2) {
				for _, tensor := range fields(typ, 1) {
					for _, shape := range fields(tensor, 2) {
						for _, dim := range fields(shape, 1) {
							var size int64
							for b := dim; len(b) > 0; {
								num, wire, n := protowire.ConsumeTag(b)
								if n < 0 {
									break
								}
								b = b[n:]
								if num == 1 && wire == protowire.VarintType {
									v, _ := protowire.ConsumeVarint(b)
									size = int64(v)
								}
								if n = protowire.ConsumeFieldValue(num, wire, b); n < 0 {
									break
								}
								b = b[n:]
							}
							dims = append(dims, size)
						}
					}
				}
			}
			return dims, nil
		}
	}
	return nil, fmt.Errorf("no input %s", name)
}

// The length-delimited values of a field number in a protobuf message.
func fields(msg []byte, number protowire.Number) [][]byte {
	var out [][]byte
	for len(msg) > 0 {
		num, wire, n := protowire.ConsumeTag(msg)
		if n < 0 {
			return out
		}
		msg = msg[n:]
		if num == number && wire == protowire.BytesType {
			v, n := protowire.ConsumeBytes(msg)
			if n < 0 {
				return out
			}
			out = append(out, v)
		}
		if n = protowire.ConsumeFieldValue(num, wire, msg); n < 0 {
			return out
		}
		msg = msg[n:]
	}
	return out
}
