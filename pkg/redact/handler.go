package redact

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
)

// NewHandler wraps next so log messages, attributes, errors, and nested groups
// are scrubbed before reaching next.
func NewHandler(next slog.Handler) slog.Handler {
	if next == nil {
		return slog.DiscardHandler
	}
	return &handler{next: next}
}

type handler struct {
	next slog.Handler
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	clean := slog.NewRecord(r.Time, r.Level, String(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, clean)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return &handler{next: h.next.WithAttrs(clean)}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{next: h.next.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	a.Value = a.Value.Resolve()
	if a.Value.Kind() == slog.KindGroup {
		items := a.Value.Group()
		clean := make([]slog.Attr, len(items))
		for i, item := range items {
			clean[i] = redactAttr(item)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}
	}
	if IsSecretKey(a.Key) {
		if a.Value.Kind() == slog.KindString && a.Value.String() == "" {
			return a
		}
		if a.Value.Kind() == slog.KindAny && isNilValue(a.Value.Any()) {
			return a
		}
		return slog.String(a.Key, Placeholder)
	}
	urlAttr := isURLKey(a.Key)
	switch a.Value.Kind() {
	case slog.KindString:
		s := a.Value.String()
		if urlAttr {
			return slog.String(a.Key, URL(s))
		}
		return slog.String(a.Key, String(s))
	case slog.KindAny:
		v := a.Value.Any()
		if isNilValue(v) {
			return a
		}
		switch x := v.(type) {
		case error:
			return slog.String(a.Key, String(x.Error()))
		case fmt.Stringer:
			if urlAttr {
				return slog.String(a.Key, URL(x.String()))
			}
			return slog.String(a.Key, String(x.String()))
		case map[string]string:
			return slog.Any(a.Key, Env(x))
		case http.Header:
			return slog.Any(a.Key, http.Header(redactHeaderMap(x)))
		case map[string][]string:
			return slog.Any(a.Key, redactHeaderMap(x))
		case map[string]any:
			return slog.Any(a.Key, cloneRedactAnyMap(x, strings.EqualFold(a.Key, "headers")))
		case []string:
			return slog.Any(a.Key, Args(x))
		}
	}
	return a
}

func redactHeaderMap(in map[string][]string) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for k, vals := range in {
		cp := make([]string, len(vals))
		if !isSafeHeader(k) {
			for i, v := range vals {
				if v != "" {
					cp[i] = Placeholder
				}
			}
		} else {
			for i, v := range vals {
				cp[i] = String(v)
			}
		}
		out[k] = cp
	}
	return out
}

func cloneRedactAnyMap(in map[string]any, inHeaders bool) map[string]any {
	if len(in) == 0 {
		return nil
	}
	cp := cloneAnyValue(in).(map[string]any)
	redacted, _ := redactJSONValue(cp, inHeaders)
	return redacted.(map[string]any)
}

func cloneAnyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneAnyValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneAnyValue(val)
		}
		return out
	case map[string]string:
		return Env(x)
	case http.Header:
		return redactHeaderMap(x)
	case map[string][]string:
		return redactHeaderMap(x)
	case []string:
		return Args(x)
	case error:
		return String(x.Error())
	default:
		return v
	}
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	}
	return false
}
