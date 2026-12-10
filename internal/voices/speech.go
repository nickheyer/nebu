package voices

import (
	"context"
	"net/http"
)

// Names the header by which a request says whether the voice it is spoken in is kept for its caller's next one
const HoldHeader = "X-Nebu-Voice-Hold"

type callerHeadersKey struct{}

// Attaches the caller's HTTP headers to ctx so in-process speech and transcription calls preserve caller identity.
func WithCallerHeaders(ctx context.Context, h http.Header) context.Context {
	if len(h) == 0 {
		return ctx
	}
	return context.WithValue(ctx, callerHeadersKey{}, h.Clone())
}

// Returns the caller HTTP headers attached via WithCallerHeaders, or nil if none.
func CallerHeaders(ctx context.Context) http.Header {
	h, _ := ctx.Value(callerHeadersKey{}).(http.Header)
	return h
}
