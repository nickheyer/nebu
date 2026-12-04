// Package ort runs ONNX graphs with ONNX Runtime, calling the C API of its shared library, which is opened
// without cgo.
package ort

import (
	"errors"
	"fmt"
	"runtime"
	"slices"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	// The C API version asked of the library, which every release from 1.23 answers.
	apiVersion = 23
	// OrtLoggingLevel's warning.
	logWarnings = 2
	// ONNXTensorElementDataType's float, int32 and int64.
	typeFloat32, typeInt32, typeInt64 = 1, 6, 7
)

// The types a tensor's elements are made and read as.
type Element interface {
	float32 | int32 | int64
}

// OrtApiBase, what the library's one exported function answers.
type apiBase struct {
	getAPI, versionString uintptr
}

// The functions called, each named as OrtApi names it. A status they answer is null when all went well.
type api struct {
	getErrorMessage                func(status uintptr) string
	createEnv                      func(level int32, id string, env *uintptr) uintptr
	createSession                  func(env uintptr, path unsafe.Pointer, options uintptr, session *uintptr) uintptr
	run                            func(session, options uintptr, inputNames **byte, inputs *uintptr, inputCount uintptr, outputNames **byte, outputCount uintptr, outputs *uintptr) uintptr
	createSessionOptions           func(options *uintptr) uintptr
	setIntraOpNumThreads           func(options uintptr, threads int32) uintptr
	sessionGetInputCount           func(session uintptr, count *uintptr) uintptr
	sessionGetOutputCount          func(session uintptr, count *uintptr) uintptr
	sessionGetInputName            func(session, index, allocator uintptr, name **byte) uintptr
	sessionGetOutputName           func(session, index, allocator uintptr, name **byte) uintptr
	createTensorWithDataAsOrtValue func(memory uintptr, data unsafe.Pointer, size uintptr, shape *int64, rank uintptr, kind int32, value *uintptr) uintptr
	getTensorMutableData           func(value uintptr, data *unsafe.Pointer) uintptr
	getTensorElementType           func(info uintptr, kind *int32) uintptr
	getDimensionsCount             func(info uintptr, rank *uintptr) uintptr
	getDimensions                  func(info uintptr, shape *int64, rank uintptr) uintptr
	getTensorShapeElementCount     func(info uintptr, count *uintptr) uintptr
	getTensorTypeAndShape          func(value uintptr, info *uintptr) uintptr
	createCPUMemoryInfo            func(allocator, kind int32, memory *uintptr) uintptr
	allocatorFree                  func(allocator uintptr, block unsafe.Pointer) uintptr
	getAllocatorWithDefaultOptions func(allocator *uintptr) uintptr
	releaseEnv                     func(env uintptr)
	releaseStatus                  func(status uintptr)
	releaseMemoryInfo              func(memory uintptr)
	releaseSession                 func(session uintptr)
	releaseValue                   func(value uintptr)
	releaseTensorTypeAndShapeInfo  func(info uintptr)
	releaseSessionOptions          func(options uintptr)
}

// Binds each function to its place in OrtApi, the table of onnxruntime_c_api.h. A release only ever adds to the
// table's end, so a place holds in every library that answers the version.
func (a *api) bind(table unsafe.Pointer) {
	places := []struct {
		into  any
		place int
	}{
		{&a.getErrorMessage, 2}, {&a.createEnv, 3}, {&a.createSession, 7}, {&a.run, 9}, {&a.createSessionOptions, 10},
		{&a.setIntraOpNumThreads, 24}, {&a.sessionGetInputCount, 30}, {&a.sessionGetOutputCount, 31},
		{&a.sessionGetInputName, 36}, {&a.sessionGetOutputName, 37}, {&a.createTensorWithDataAsOrtValue, 49},
		{&a.getTensorMutableData, 51}, {&a.getTensorElementType, 60}, {&a.getDimensionsCount, 61}, {&a.getDimensions, 62},
		{&a.getTensorShapeElementCount, 64}, {&a.getTensorTypeAndShape, 65}, {&a.createCPUMemoryInfo, 69},
		{&a.allocatorFree, 76}, {&a.getAllocatorWithDefaultOptions, 78}, {&a.releaseEnv, 92}, {&a.releaseStatus, 93},
		{&a.releaseMemoryInfo, 94}, {&a.releaseSession, 95}, {&a.releaseValue, 96},
		{&a.releaseTensorTypeAndShapeInfo, 99}, {&a.releaseSessionOptions, 100},
	}
	functions := unsafe.Slice((*uintptr)(table), places[len(places)-1].place+1)
	for _, p := range places {
		purego.RegisterFunc(p.into, functions[p.place])
	}
}

// Runtime is an opened library and the environment its sessions run in.
type Runtime struct {
	api api
	// The environment, the allocator that frees what the API hands over, and where a tensor made here is held.
	env, allocator, memory uintptr
}

// Open opens ONNX Runtime's shared library, 1.23 or later.
func Open(library string) (*Runtime, error) {
	handle, err := open(library)
	if err != nil {
		return nil, err
	}
	entry, err := symbol(handle, "OrtGetApiBase")
	if err != nil {
		return nil, fmt.Errorf("not ONNX Runtime's library: %w", err)
	}
	var getBase func() *apiBase
	purego.RegisterFunc(&getBase, entry)
	base := getBase()
	if base == nil {
		return nil, errors.New("the library answers no API")
	}
	var getAPI func(version uint32) unsafe.Pointer
	purego.RegisterFunc(&getAPI, base.getAPI)
	table := getAPI(apiVersion)
	if table == nil {
		var version func() string
		purego.RegisterFunc(&version, base.versionString)
		return nil, fmt.Errorf("the library is ONNX Runtime %s, and 1.%d or later is needed", version(), apiVersion)
	}
	r := &Runtime{}
	r.api.bind(table)
	if err := r.check(r.api.createEnv(logWarnings, "nebu", &r.env)); err != nil {
		return nil, err
	}
	if err := r.check(r.api.getAllocatorWithDefaultOptions(&r.allocator)); err != nil {
		r.Close()
		return nil, err
	}
	// OrtDeviceAllocator and OrtMemTypeDefault: the memory of a tensor made here is the caller's
	if err := r.check(r.api.createCPUMemoryInfo(0, 0, &r.memory)); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// Close frees the environment. The library stays open, since ONNX Runtime is not made to be unloaded.
func (r *Runtime) Close() {
	if r.memory != 0 {
		r.api.releaseMemoryInfo(r.memory)
		r.memory = 0
	}
	if r.env != 0 {
		r.api.releaseEnv(r.env)
		r.env = 0
	}
}

// Makes an error of a status, which it frees.
func (r *Runtime) check(status uintptr) error {
	if status == 0 {
		return nil
	}
	defer r.api.releaseStatus(status)
	return errors.New(r.api.getErrorMessage(status))
}

// Session is one graph, loaded.
type Session struct {
	rt  *Runtime
	ptr uintptr
	// The graph's inputs and outputs by name, each name as the C string a run passes.
	inputs      map[string]*byte
	outputs     []string
	outputNames []*byte
}

// Load reads an ONNX file into a session. threads is how many the graph computes on, zero for the runtime's
// choice.
func (r *Runtime) Load(file string, threads int) (*Session, error) {
	var options uintptr
	if err := r.check(r.api.createSessionOptions(&options)); err != nil {
		return nil, err
	}
	defer r.api.releaseSessionOptions(options)
	if threads > 0 {
		if err := r.check(r.api.setIntraOpNumThreads(options, int32(threads))); err != nil {
			return nil, err
		}
	}
	at, err := path(file)
	if err != nil {
		return nil, err
	}
	s := &Session{rt: r, inputs: map[string]*byte{}}
	if err := r.check(r.api.createSession(r.env, at, options, &s.ptr)); err != nil {
		return nil, err
	}
	inputs, err := s.names(r.api.sessionGetInputCount, r.api.sessionGetInputName)
	if err != nil {
		s.Close()
		return nil, err
	}
	for _, name := range inputs {
		s.inputs[name] = cString(name)
	}
	if s.outputs, err = s.names(r.api.sessionGetOutputCount, r.api.sessionGetOutputName); err != nil {
		s.Close()
		return nil, err
	}
	for _, name := range s.outputs {
		s.outputNames = append(s.outputNames, cString(name))
	}
	return s, nil
}

// The names of a session's inputs or outputs, each copied from a string the allocator then frees.
func (s *Session) names(count func(session uintptr, count *uintptr) uintptr, name func(session, index, allocator uintptr, name **byte) uintptr) ([]string, error) {
	r := s.rt
	var n uintptr
	if err := r.check(count(s.ptr, &n)); err != nil {
		return nil, err
	}
	names := make([]string, n)
	for i := range names {
		var raw *byte
		if err := r.check(name(s.ptr, uintptr(i), r.allocator, &raw)); err != nil {
			return nil, err
		}
		names[i] = goString(raw)
		if err := r.check(r.api.allocatorFree(r.allocator, unsafe.Pointer(raw))); err != nil {
			return nil, err
		}
	}
	return names, nil
}

// Run computes every output of the graph from its inputs, each by name. A value under a name the graph does not
// declare is left out. The outputs are the caller's to close.
func (s *Session) Run(inputs map[string]*Value) (map[string]*Value, error) {
	if s.ptr == 0 {
		return nil, errors.New("the session is closed")
	}
	names, values := make([]*byte, 0, len(inputs)), make([]uintptr, 0, len(inputs))
	for name, value := range inputs {
		at, ok := s.inputs[name]
		if !ok {
			continue
		}
		if value == nil || value.ptr == 0 {
			return nil, fmt.Errorf("input %s is given no open value", name)
		}
		names, values = append(names, at), append(values, value.ptr)
	}
	outputs := make([]uintptr, len(s.outputs))
	status := s.rt.api.run(s.ptr, 0, unsafe.SliceData(names), unsafe.SliceData(values), uintptr(len(values)),
		unsafe.SliceData(s.outputNames), uintptr(len(outputs)), unsafe.SliceData(outputs))
	// The runtime reads the inputs' memory until the run ends
	runtime.KeepAlive(inputs)
	if err := s.rt.check(status); err != nil {
		return nil, err
	}
	out := make(map[string]*Value, len(outputs))
	for i, ptr := range outputs {
		out[s.outputs[i]] = s.rt.value(ptr, nil)
	}
	return out, nil
}

func (s *Session) Close() {
	if s.ptr != 0 {
		s.rt.api.releaseSession(s.ptr)
		s.ptr = 0
	}
}

// Value is a tensor: one made here over a slice, or one a run answered, whose memory is the runtime's.
type Value struct {
	rt  *Runtime
	ptr uintptr
	// The slice a tensor made here reads, held so it outlives the tensor.
	data any
	// Frees a value that was dropped without being closed.
	dropped runtime.Cleanup
}

func (r *Runtime) value(ptr uintptr, data any) *Value {
	v := &Value{rt: r, ptr: ptr, data: data}
	v.dropped = runtime.AddCleanup(v, r.api.releaseValue, ptr)
	return v
}

// Tensor makes a tensor of a shape that reads a slice's memory, without copying it. The slice must not change
// until the tensor is closed.
func Tensor[T Element](r *Runtime, data []T, shape []int64) (*Value, error) {
	if len(data) == 0 {
		return nil, errors.New("a tensor needs data")
	}
	var ptr uintptr
	size := uintptr(len(data)) * unsafe.Sizeof(data[0])
	status := r.api.createTensorWithDataAsOrtValue(r.memory, unsafe.Pointer(unsafe.SliceData(data)), size,
		unsafe.SliceData(shape), uintptr(len(shape)), elementType[T](), &ptr)
	if err := r.check(status); err != nil {
		return nil, err
	}
	return r.value(ptr, data), nil
}

// Data copies out a tensor's elements and its shape. It fails when the elements are not of the type asked for.
func Data[T Element](v *Value) ([]T, []int64, error) {
	if v == nil || v.ptr == 0 {
		return nil, nil, errors.New("no open value")
	}
	r := v.rt
	defer runtime.KeepAlive(v)
	var info uintptr
	if err := r.check(r.api.getTensorTypeAndShape(v.ptr, &info)); err != nil {
		return nil, nil, err
	}
	defer r.api.releaseTensorTypeAndShapeInfo(info)
	var kind int32
	if err := r.check(r.api.getTensorElementType(info, &kind)); err != nil {
		return nil, nil, err
	}
	if want := elementType[T](); kind != want {
		return nil, nil, fmt.Errorf("the tensor's elements are of ONNX type %d, not %d", kind, want)
	}
	var rank, count uintptr
	if err := r.check(r.api.getDimensionsCount(info, &rank)); err != nil {
		return nil, nil, err
	}
	shape := make([]int64, rank)
	if err := r.check(r.api.getDimensions(info, unsafe.SliceData(shape), rank)); err != nil {
		return nil, nil, err
	}
	if err := r.check(r.api.getTensorShapeElementCount(info, &count)); err != nil {
		return nil, nil, err
	}
	var data unsafe.Pointer
	if err := r.check(r.api.getTensorMutableData(v.ptr, &data)); err != nil {
		return nil, nil, err
	}
	if data == nil || count == 0 {
		return nil, shape, nil
	}
	return slices.Clone(unsafe.Slice((*T)(data), count)), shape, nil
}

// Close frees the tensor. A slice it was made over is the caller's again.
func (v *Value) Close() {
	if v == nil || v.ptr == 0 {
		return
	}
	v.dropped.Stop()
	v.rt.api.releaseValue(v.ptr)
	v.ptr, v.data = 0, nil
}

func elementType[T Element]() int32 {
	switch any(*new(T)).(type) {
	case float32:
		return typeFloat32
	case int32:
		return typeInt32
	}
	return typeInt64
}

// A string as C reads one, its bytes ending in a zero.
func cString(s string) *byte {
	return unsafe.SliceData(append([]byte(s), 0))
}

// A copy of a string C wrote.
func goString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}
