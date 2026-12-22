package telemetry

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
)

const (
	// AttrHijacked is recorded in place of a status code when a handler hijacks
	// the connection without writing one.
	AttrHijacked = attribute.Key("http.connection.hijacked")
	// GhostHeader names the HTTP header and gRPC metadata key that suppresses
	// span recording and trace propagation for a request.
	GhostHeader = "X-Nebu-Ghost"
)

// Middleware wraps next in a server span per request, continuing any incoming
// trace and recording the model from modelHeader. Requests marked as ghost via
// [GhostHeader], the "ghost" query parameter, or [WithGhost] skip span
// creation and trace extraction.
func Middleware(next http.Handler, modelHeader string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsGhost(r.Context()) || isGhostHTTP(r) {
			next.ServeHTTP(w, r.WithContext(ghostContext(r.Context())))
			return
		}
		ctx := Extract(r.Context(), r.Header)
		attrs := []attribute.KeyValue{
			semconv.HTTPRequestMethodKey.String(r.Method),
			semconv.URLPath(r.URL.Path),
		}
		if model := r.Header.Get(modelHeader); modelHeader != "" && model != "" {
			attrs = append(attrs, AttrModel.String(model))
		}
		ctx, span := otel.Tracer(scope).Start(ctx, r.Method+" "+r.URL.Path,
			trace.WithSpanKind(trace.SpanKindServer), trace.WithAttributes(attrs...))
		defer span.End()

		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(ctx))

		if sw.hijacked && sw.status == 0 {
			span.SetAttributes(AttrHijacked.Bool(true))
			return
		}
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		span.SetAttributes(semconv.HTTPResponseStatusCode(sw.status))
		if sw.status >= http.StatusInternalServerError {
			span.SetStatus(codes.Error, http.StatusText(sw.status))
		}
	})
}

// WithGhost returns a copy of ctx marked as a ghost request so downstream
// components suppress span creation, trace propagation, and request logging.
func WithGhost(ctx context.Context) context.Context {
	return context.WithValue(ctx, ghostKey{}, true)
}

// IsGhost reports whether ctx carries the ghost marker set by [WithGhost],
// [Middleware], [UnaryServerInterceptor], or [StreamServerInterceptor].
func IsGhost(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(ghostKey{}).(bool)
	return v
}

type ghostKey struct{}

// ghostContext marks ctx as ghost and clears any ambient span so downstream
// observers and exemplars see no active trace context.
func ghostContext(ctx context.Context) context.Context {
	return trace.ContextWithSpan(WithGhost(ctx), trace.SpanFromContext(context.Background()))
}

func isGhostValue(v string) bool {
	v = strings.TrimSpace(v)
	return v == "1" || strings.EqualFold(v, "true")
}

func isGhostHTTP(r *http.Request) bool {
	if isGhostValue(r.Header.Get(GhostHeader)) {
		return true
	}
	return r.URL != nil && isGhostValue(r.URL.Query().Get("ghost"))
}

// Records the final status a handler answers while passing flushes and hijacks through
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 && (code >= http.StatusOK || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flushes the underlying writer, an implicit 200 when no header was written
func (w *statusWriter) FlushError() error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Flush() { _ = w.FlushError() }

// Hands the connection to the handler when the underlying writer supports it
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return c, rw, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
