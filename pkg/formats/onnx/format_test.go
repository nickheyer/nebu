package onnx

import (
	"bytes"
	"context"
	"testing"

	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/sources"
	"google.golang.org/protobuf/encoding/protowire"
)

type countingBlob struct {
	*bytes.Reader
	reads int
	bytes int64
}

func (b *countingBlob) ReadAt(p []byte, off int64) (int, error) {
	b.reads++
	n, err := b.Reader.ReadAt(p, off)
	b.bytes += int64(n)
	return n, err
}

func (b *countingBlob) Close() error { return nil }

func buildTestONNX(t *testing.T, rawSize int) []byte {
	t.Helper()
	var tensor []byte
	// dims: [4, 16] (packed)
	var dims []byte
	dims = protowire.AppendVarint(dims, 4)
	dims = protowire.AppendVarint(dims, 16)
	tensor = protowire.AppendTag(tensor, 1, protowire.BytesType)
	tensor = protowire.AppendBytes(tensor, dims)
	// data_type = 10 (FLOAT16)
	tensor = protowire.AppendTag(tensor, 2, protowire.VarintType)
	tensor = protowire.AppendVarint(tensor, 10)
	// name = "encoder.weight"
	tensor = protowire.AppendTag(tensor, 8, protowire.BytesType)
	tensor = protowire.AppendString(tensor, "encoder.weight")
	// raw_data = rawSize zero bytes
	tensor = protowire.AppendTag(tensor, 9, protowire.BytesType)
	tensor = protowire.AppendBytes(tensor, make([]byte, rawSize))

	var graph []byte
	graph = protowire.AppendTag(graph, 5, protowire.BytesType)
	graph = protowire.AppendBytes(graph, tensor)

	var model []byte
	model = protowire.AppendTag(model, 1, protowire.VarintType)
	model = protowire.AppendVarint(model, 9) // ir_version
	model = protowire.AppendTag(model, 2, protowire.BytesType)
	model = protowire.AppendString(model, "pytorch")
	model = protowire.AppendTag(model, 7, protowire.BytesType)
	model = protowire.AppendBytes(model, graph)
	return model
}

func TestReadONNXParsesInitializersAndSkipsRawData(t *testing.T) {
	const rawSize = 512 << 10
	data := buildTestONNX(t, rawSize)
	blob := &countingBlob{Reader: bytes.NewReader(data)}
	open := func(context.Context, *v1.Artifact) (sources.Blob, error) { return blob, nil }
	group := &formats.Group{
		FormatID: "onnx",
		Name:     "default",
		Weights:  []*v1.Artifact{{Path: "encoder.onnx", SizeBytes: uint64(len(data))}},
	}
	raw, err := (Format{}).Read(context.Background(), open, group)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.Tensors) != 1 {
		t.Fatalf("tensors = %d, want 1", len(raw.Tensors))
	}
	ti := raw.Tensors[0]
	if ti.Name != "encoder.weight" || ti.Dtype != "F16" || ti.Elements != 64 || ti.Bytes != rawSize {
		t.Fatalf("unexpected tensor: %+v", ti)
	}
	if raw.Metadata["onnx.ir_version"] != "9" || raw.Metadata["onnx.producer_name"] != "pytorch" {
		t.Fatalf("unexpected metadata: %+v", raw.Metadata)
	}
	if blob.bytes >= int64(rawSize) {
		t.Fatalf("expected raw_data to be skipped, read %d bytes", blob.bytes)
	}
}
