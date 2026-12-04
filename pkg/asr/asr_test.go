package asr

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// An ONNX model whose graph declares one input of the dimensions given, zero for a named dimension.
func model(name string, dims ...int64) []byte {
	var shape []byte
	for _, d := range dims {
		var dim []byte
		if d > 0 {
			dim = protowire.AppendVarint(protowire.AppendTag(dim, 1, protowire.VarintType), uint64(d))
		} else {
			dim = protowire.AppendString(protowire.AppendTag(dim, 2, protowire.BytesType), "batch")
		}
		shape = protowire.AppendBytes(protowire.AppendTag(shape, 1, protowire.BytesType), dim)
	}
	tensor := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1)
	tensor = protowire.AppendBytes(protowire.AppendTag(tensor, 2, protowire.BytesType), shape)
	typ := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), tensor)
	input := protowire.AppendString(protowire.AppendTag(nil, 1, protowire.BytesType), name)
	input = protowire.AppendBytes(protowire.AppendTag(input, 2, protowire.BytesType), typ)
	graph := protowire.AppendBytes(protowire.AppendTag(nil, 11, protowire.BytesType), input)
	return protowire.AppendBytes(protowire.AppendTag(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 9), 7, protowire.BytesType), graph)
}

func TestInputDims(t *testing.T) {
	file := filepath.Join(t.TempDir(), "decoder.onnx")
	if err := os.WriteFile(file, model(stateInput, 2, 0, 640), 0o644); err != nil {
		t.Fatal(err)
	}
	dims, err := inputDims(file, stateInput)
	if err != nil || !slices.Equal(dims, []int64{2, 0, 640}) {
		t.Fatalf("dims %v err %v", dims, err)
	}
	if _, err := inputDims(file, "missing"); err == nil {
		t.Fatal("an input the graph does not declare is an error")
	}
}
