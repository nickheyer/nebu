// Package custom manages declarative black-box custom runtimes, watched drop-in directories,
// and jailed bundle and slot workspace files.
package custom

import (
	"encoding/json"
	"fmt"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"sigs.k8s.io/yaml"
)

// ParseYAML decodes YAML text into a CustomRuntimeSpec, accepting both full protobuf
// enum names and short lowercase names (such as "tcp", "loopback", "on_failure", "none").
func ParseYAML(raw []byte) (*v1.CustomRuntimeSpec, error) {
	jsonBytes, err := yaml.YAMLToJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("yaml syntax: %w", err)
	}
	var doc any
	if err := json.Unmarshal(jsonBytes, &doc); err != nil {
		return nil, fmt.Errorf("json decode: %w", err)
	}
	spec := &v1.CustomRuntimeSpec{}
	if doc == nil {
		return spec, nil
	}
	norm, err := normalizeMessage(doc, spec.ProtoReflect().Descriptor())
	if err != nil {
		return nil, err
	}
	reencoded, err := json.Marshal(norm)
	if err != nil {
		return nil, err
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: false}
	if err := opts.Unmarshal(reencoded, spec); err != nil {
		return nil, fmt.Errorf("spec schema: %w", err)
	}
	return spec, nil
}

// MarshalYAML encodes spec as clean, human-readable YAML with short lowercase enum names.
func MarshalYAML(spec *v1.CustomRuntimeSpec) ([]byte, error) {
	if spec == nil {
		return nil, fmt.Errorf("spec is nil")
	}
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: false}.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	short := shortenEnums(doc, spec.ProtoReflect().Descriptor())
	reencoded, err := json.Marshal(short)
	if err != nil {
		return nil, err
	}
	return yaml.JSONToYAML(reencoded)
}

func normalizeMessage(val any, md protoreflect.MessageDescriptor) (any, error) {
	m, ok := val.(map[string]any)
	if !ok {
		return val, nil
	}
	out := make(map[string]any, len(m))
	fields := md.Fields()
	for k, v := range m {
		fd := findField(fields, k)
		if fd == nil {
			out[k] = v
			continue
		}
		nv, err := normalizeField(v, fd)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		out[string(fd.Name())] = nv
	}
	return out, nil
}

func findField(fields protoreflect.FieldDescriptors, key string) protoreflect.FieldDescriptor {
	if fd := fields.ByName(protoreflect.Name(key)); fd != nil {
		return fd
	}
	if fd := fields.ByJSONName(key); fd != nil {
		return fd
	}
	return nil
}

func normalizeField(v any, fd protoreflect.FieldDescriptor) (any, error) {
	if v == nil {
		return nil, nil
	}
	// Allow YAML objects for JSON Schema string fields (such as interface.operations[].input_schema).
	if fd.Kind() == protoreflect.StringKind && !fd.IsList() && !fd.IsMap() {
		if _, isStr := v.(string); !isStr {
			if b, err := json.Marshal(v); err == nil {
				return string(b), nil
			}
		}
		return v, nil
	}
	if fd.IsList() {
		items, ok := v.([]any)
		if !ok {
			return v, nil
		}
		out := make([]any, len(items))
		for i, item := range items {
			nv, err := normalizeScalarOrMsg(item, fd)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			out[i] = nv
		}
		return out, nil
	}
	if fd.IsMap() {
		m, ok := v.(map[string]any)
		if !ok {
			return v, nil
		}
		valDesc := fd.MapValue()
		out := make(map[string]any, len(m))
		for mk, mv := range m {
			nv, err := normalizeScalarOrMsg(mv, valDesc)
			if err != nil {
				return nil, fmt.Errorf(".%s: %w", mk, err)
			}
			out[mk] = nv
		}
		return out, nil
	}
	return normalizeScalarOrMsg(v, fd)
}

func normalizeScalarOrMsg(v any, fd protoreflect.FieldDescriptor) (any, error) {
	switch fd.Kind() {
	case protoreflect.EnumKind:
		s, ok := v.(string)
		if !ok {
			return v, nil
		}
		return resolveEnumName(fd.Enum(), s)
	case protoreflect.MessageKind:
		return normalizeMessage(v, fd.Message())
	default:
		return v, nil
	}
}

func resolveEnumName(ed protoreflect.EnumDescriptor, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return string(ed.Values().Get(0).Name()), nil
	}
	upper := strings.ToUpper(strings.ReplaceAll(trimmed, "-", "_"))
	prefix := enumPrefix(ed)
	for i := range ed.Values().Len() {
		val := ed.Values().Get(i)
		full := string(val.Name())
		if full == upper || strings.TrimPrefix(full, prefix) == upper {
			return full, nil
		}
	}
	var allowed []string
	for i := 1; i < ed.Values().Len(); i++ {
		allowed = append(allowed, strings.ToLower(strings.TrimPrefix(string(ed.Values().Get(i).Name()), prefix)))
	}
	return "", fmt.Errorf("invalid value %q (want one of: %s)", raw, strings.Join(allowed, ", "))
}

func shortenEnums(val any, md protoreflect.MessageDescriptor) any {
	m, ok := val.(map[string]any)
	if !ok {
		return val
	}
	out := make(map[string]any, len(m))
	fields := md.Fields()
	for k, v := range m {
		fd := findField(fields, k)
		if fd == nil {
			out[k] = v
			continue
		}
		out[k] = shortenField(v, fd)
	}
	return out
}

func shortenField(v any, fd protoreflect.FieldDescriptor) any {
	if v == nil {
		return nil
	}
	if fd.IsList() {
		items, ok := v.([]any)
		if !ok {
			return v
		}
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = shortenScalarOrMsg(item, fd)
		}
		return out
	}
	if fd.IsMap() {
		m, ok := v.(map[string]any)
		if !ok {
			return v
		}
		valDesc := fd.MapValue()
		out := make(map[string]any, len(m))
		for mk, mv := range m {
			out[mk] = shortenScalarOrMsg(mv, valDesc)
		}
		return out
	}
	return shortenScalarOrMsg(v, fd)
}

func shortenScalarOrMsg(v any, fd protoreflect.FieldDescriptor) any {
	switch fd.Kind() {
	case protoreflect.EnumKind:
		s, ok := v.(string)
		if !ok {
			return v
		}
		prefix := enumPrefix(fd.Enum())
		return strings.ToLower(strings.TrimPrefix(s, prefix))
	case protoreflect.MessageKind:
		return shortenEnums(v, fd.Message())
	default:
		return v
	}
}

func enumPrefix(ed protoreflect.EnumDescriptor) string {
	zero := string(ed.Values().Get(0).Name())
	return strings.TrimSuffix(zero, "UNSPECIFIED")
}
