package ort

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

// Names the library the tests run on. Without it they run on the one the host's loader finds, if any.
const libraryEnv = "NEBU_TEST_ONNXRUNTIME"

func opened(t *testing.T) *Runtime {
	t.Helper()
	library, named := os.LookupEnv(libraryEnv)
	if !named {
		switch runtime.GOOS {
		case "windows":
			library = "onnxruntime.dll"
		case "darwin":
			library = "libonnxruntime.dylib"
		default:
			library = "libonnxruntime.so"
		}
	}
	rt, err := Open(library)
	switch {
	case err != nil && named:
		t.Fatal(err)
	case err != nil:
		t.Skipf("no ONNX Runtime on this host: %v", err)
	}
	t.Cleanup(rt.Close)
	return rt
}

func text(b []byte, number protowire.Number, s string) []byte {
	return protowire.AppendString(protowire.AppendTag(b, number, protowire.BytesType), s)
}

func message(b []byte, number protowire.Number, m []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, number, protowire.BytesType), m)
}

func number(b []byte, number protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, number, protowire.VarintType), v)
}

// A ValueInfoProto: a tensor's name, element type and dimensions. ValueInfoProto.name = 1 and .type = 2,
// TypeProto.tensor_type = 1, Tensor.elem_type = 1 and .shape = 2, TensorShapeProto.dim = 1, Dimension.dim_value = 1.
func tensor(name string, kind uint64, dims ...uint64) []byte {
	var shape []byte
	for _, d := range dims {
		shape = message(shape, 1, number(nil, 1, d))
	}
	return message(text(nil, 1, name), 2, message(nil, 1, message(number(nil, 1, kind), 2, shape)))
}

// An ONNX model of three sums, one of each element type: y is the floats of x doubled, m the int64 n doubled and
// j the int32 k doubled.
func sums() []byte {
	var graph []byte
	// NodeProto.input = 1, .output = 2, .op_type = 4
	for _, pair := range [][2]string{{"x", "y"}, {"n", "m"}, {"k", "j"}} {
		graph = message(graph, 1, text(text(text(text(nil, 1, pair[0]), 1, pair[0]), 2, pair[1]), 4, "Add"))
	}
	// GraphProto.name = 2, .input = 11, .output = 12
	graph = text(graph, 2, "sums")
	graph = message(message(message(graph, 11, tensor("x", typeFloat32, 1, 3)), 11, tensor("n", typeInt64, 1)), 11, tensor("k", typeInt32, 2))
	graph = message(message(message(graph, 12, tensor("y", typeFloat32, 1, 3)), 12, tensor("m", typeInt64, 1)), 12, tensor("j", typeInt32, 2))
	// ModelProto.ir_version = 1, .graph = 7, .opset_import = 8, whose version = 2
	return message(message(number(nil, 1, 8), 7, graph), 8, number(nil, 2, 13))
}

func TestOpenMissing(t *testing.T) {
	if _, err := Open(filepath.Join(t.TempDir(), "missing.so")); err == nil {
		t.Fatal("a library that is not there is an error")
	}
}

func TestRun(t *testing.T) {
	rt := opened(t)
	// A path outside ASCII, which Windows reads as wide characters
	dir := filepath.Join(t.TempDir(), "modèle 模型")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "sums.onnx")
	if err := os.WriteFile(file, sums(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Load(filepath.Join(dir, "missing.onnx"), 0); err == nil {
		t.Fatal("a file that is not there is an error")
	}
	session, err := rt.Load(file, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if !slices.Equal(session.outputs, []string{"y", "m", "j"}) || len(session.inputs) != 3 {
		t.Fatalf("inputs %v outputs %v", session.inputs, session.outputs)
	}
	x, err := Tensor(rt, []float32{1, 2, 3}, []int64{1, 3})
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	n, err := Tensor(rt, []int64{20}, []int64{1})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	k, err := Tensor(rt, []int32{-7, 9}, []int64{2})
	if err != nil {
		t.Fatal(err)
	}
	defer k.Close()
	// Runs enough for the collector to pass over the slices the tensors read
	for range 50 {
		// z is no input of the graph
		out, err := session.Run(map[string]*Value{"x": x, "n": n, "k": k, "z": x})
		if err != nil {
			t.Fatal(err)
		}
		y, shape, err := Data[float32](out["y"])
		if err != nil || !slices.Equal(y, []float32{2, 4, 6}) || !slices.Equal(shape, []int64{1, 3}) {
			t.Fatalf("y %v shape %v err %v", y, shape, err)
		}
		m, shape, err := Data[int64](out["m"])
		if err != nil || !slices.Equal(m, []int64{40}) || !slices.Equal(shape, []int64{1}) {
			t.Fatalf("m %v shape %v err %v", m, shape, err)
		}
		j, shape, err := Data[int32](out["j"])
		if err != nil || !slices.Equal(j, []int32{-14, 18}) || !slices.Equal(shape, []int64{2}) {
			t.Fatalf("j %v shape %v err %v", j, shape, err)
		}
		if _, _, err := Data[int32](out["y"]); err == nil {
			t.Fatal("floats read as integers is an error")
		}
		for _, value := range out {
			value.Close()
		}
		if _, _, err := Data[float32](out["y"]); err == nil {
			t.Fatal("a closed value is an error")
		}
		runtime.GC()
	}
	k.Close()
	if _, err := session.Run(map[string]*Value{"x": x, "n": n, "k": k}); err == nil {
		t.Fatal("a closed value is an error")
	}
	if _, err := Tensor(rt, []int32{}, []int64{0}); err == nil {
		t.Fatal("a tensor of no data is an error")
	}
}
