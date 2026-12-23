// Package onnx reads a model exported as ONNX graphs, its parts in one directory with a variant of each by precision.
package onnx

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

type Format struct{}

func (Format) ID() string          { return "onnx" }
func (Format) Description() string { return "ONNX model files" }
func (Format) Blurb() string {
	return "A model exported as ONNX graphs, its encoder, decoder and the like in one directory"
}

func (Format) Priority() int               { return 3 }
func (Format) Requires() []v1.ArtifactRole { return nil }
func (Format) Opaque() bool                { return true }

const (
	ext       = ".onnx"
	config    = "config.json"
	maxConfig = 1 << 20
	prefix    = "onnx."
)

// The name endings of a graph variant, by bits per weight.
var variants = map[string]uint32{"int8": 8, "uint8": 8, "q8": 8, "quantized": 8, "q4": 4, "bnb4": 4, "q4f16": 4, "fp16": 16, "f16": 16}

// Files an exported model reads beside its graphs.
var beside = []string{config, "vocab.txt", "tokens.txt", "tokenizer.json", "tokenizer_config.json", "preprocessor_config.json", "generation_config.json", "special_tokens_map.json"}

// The variant a graph name ends in, empty for the graph as exported.
func variant(stem string) string {
	at := strings.LastIndexAny(stem, "._")
	if at < 0 {
		return ""
	}
	if _, ok := variants[stem[at+1:]]; ok {
		return stem[at+1:]
	}
	return ""
}

// Groups the graphs of a directory by variant, since an encoder and a decoder are files of one model. The
// preprocessor graph of a NeMo export has no variants, so it is a file of every group.
func (Format) Classify(p string) (formats.Claim, bool) {
	dir, base := formats.Split(p)
	name := strings.ToLower(base)
	for _, tail := range []string{".data", "_data"} {
		name = strings.TrimSuffix(name, tail)
	}
	if !strings.HasSuffix(name, ext) {
		return formats.Claim{}, false
	}
	stem := strings.TrimSuffix(name, ext)
	if strings.HasPrefix(stem, "nemo") {
		return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_CONFIG}, true
	}
	group := path.Join(dir, variant(stem))
	if group == "" {
		group = "default"
	}
	return formats.Claim{Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Group: group}, true
}

// Beside reports whether a file in a group directory is read with its graphs.
func (Format) Beside(base string) bool {
	for _, name := range beside {
		if base == name {
			return true
		}
	}
	return false
}

// Reads ONNX graph initializer headers and metadata, falling back to file-size estimates when a file
// is external weight data or not a full ONNX ModelProto.
func (Format) Read(ctx context.Context, open formats.Opener, g *formats.Group) (*v1.RawModel, error) {
	raw := &v1.RawModel{FormatId: g.FormatID, Group: g.Name, Metadata: map[string]string{}}
	bits := uint64(variants[path.Base(g.Name)])
	if bits == 0 {
		bits = 32
	}
	external := map[string]bool{}
	for _, a := range g.Weights {
		lower := strings.ToLower(path.Base(a.GetPath()))
		if strings.HasSuffix(lower, ".onnx.data") || strings.HasSuffix(lower, ".onnx_data") {
			external[a.GetPath()] = true
		}
	}
	parsedAny := false
	for _, a := range g.Weights {
		if external[a.GetPath()] {
			continue
		}
		var parsed bool
		if open != nil {
			if blob, err := open(ctx, a); err == nil {
				meta, tensors, rerr := readONNX(blob, blob.Size())
				blob.Close()
				if rerr == nil && len(tensors) > 0 {
					parsed = true
					parsedAny = true
					for k, v := range meta {
						raw.Metadata[k] = v
					}
					raw.Tensors = append(raw.Tensors, tensors...)
				}
			}
		}
		if !parsed {
			elements := a.GetSizeBytes() * 8 / bits
			raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: path.Base(a.GetPath()), Elements: elements, Bytes: a.GetSizeBytes(), Shape: []uint64{elements}})
		}
	}
	// Include external weight companions only when their parent .onnx header could not be parsed.
	if !parsedAny {
		for _, a := range g.Weights {
			if !external[a.GetPath()] {
				continue
			}
			elements := a.GetSizeBytes() * 8 / bits
			raw.Tensors = append(raw.Tensors, &v1.TensorInfo{Name: path.Base(a.GetPath()), Elements: elements, Bytes: a.GetSizeBytes(), Shape: []uint64{elements}})
		}
	}
	for _, files := range g.Files {
		for _, a := range files {
			if path.Base(a.GetPath()) != config {
				continue
			}
			data, err := formats.ReadAll(ctx, open, a, maxConfig)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", a.GetPath(), err)
			}
			if err := text.FlattenJSON(data, strings.TrimSuffix(prefix, "."), raw.Metadata); err != nil {
				return nil, fmt.Errorf("%s: %w", a.GetPath(), err)
			}
		}
	}
	return raw, nil
}

func (Format) Architecture(raw *v1.RawModel) string { return raw.GetMetadata()[prefix+"model_type"] }

func (Format) Params(*v1.RawModel) formats.Params { return formats.Params{} }

func (Format) Tensor(string) (v1.TensorGroupKind, int32) {
	return v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, -1
}

func (Format) DraftFrom(formats.Params) int32                   { return -1 }
func (Format) Elements(t *v1.TensorInfo, _ *v1.RawModel) uint64 { return t.GetElements() }

// The precision a group name says.
func (Format) Precision(_ *v1.RawModel, group string) formats.Words {
	name := path.Base(group)
	if bits, ok := variants[name]; ok {
		return formats.Words{Bits: bits, Labels: []string{name}}
	}
	return formats.Words{}
}

func (Format) Metadata(raw *v1.RawModel) map[string]string {
	out := map[string]string{}
	for k, v := range raw.GetMetadata() {
		if strings.HasPrefix(k, prefix) && len(v) < 200 {
			out[k] = v
		}
	}
	return out
}
