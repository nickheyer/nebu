package requestcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/bodyparse"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/scheduling/framework"
)

// Relay outcomes a handoff records on the request's trace
const (
	RelayBoth      = "prefill+decode"
	RelayNoPrefill = "prefill-failed"
	// Decode answered and the slot warm beside it finished, failed, or was still running when the request ended
	RelayWarm        = "decode+slot-warm"
	RelayWarmFailed  = "decode+slot-warm-failed"
	RelayWarmPending = "decode+slot-warm-pending"
)

// Time a handoff step may take apart from the request
const HandoffTimeout = 5 * time.Minute

// Carries one request's first round from its prefill seats to its decode seats over one protocol
type Handoff interface {
	framework.Plugin
	// Sends the first round to the decode seats with what the prefill seats handed off, answering decode's response
	Relay(ctx context.Context, r Relay, prefill, decode []datalayer.Endpoint) (*http.Response, datalayer.Endpoint, error)
}

// What the gateway lends a handoff for one request
type Relay interface {
	// The path and body the decision forwards
	Path() string
	Body() []byte
	// Sends a body unstreamed to the endpoints in order under the request's count, refusing any status past 2xx
	Whole(ctx context.Context, body []byte, eps []datalayer.Endpoint) ([]byte, error)
	// Sends a body unstreamed to one endpoint working beside another seat, outside the request's count
	Beside(ctx context.Context, body []byte, ep datalayer.Endpoint) ([]byte, error)
	// Sends a body to the endpoints in order, streamed or whole as the client asked
	Send(ctx context.Context, body []byte, eps []datalayer.Endpoint) (*http.Response, datalayer.Endpoint, error)
	// Records the relay outcome on the trace and the body decode received, a nil body leaving the recorded one
	Relayed(outcome string, sent []byte)
	// The refusal a request answers when its prefill seat did not hand off, recording that outcome
	PrefillFailed(why error) error
	// The id of the request's trace
	TraceID() string
	// Posts a JSON body to an endpoint, refusing any status past 2xx
	Post(ctx context.Context, ep datalayer.Endpoint, path string, body []byte) error
	// Moves slot files between the nodes of a mesh, nil when this node belongs to none
	SlotFiles() SlotFiles
	// Logs a handoff step that failed apart from the request
	Warn(msg string, args ...any)
}

// Moves and removes the slot files a llama.cpp handoff saves, across the nodes of a mesh
type SlotFiles interface {
	MoveSlotTo(ctx context.Context, formationID, toNode, fromNode, file string) error
	DropSlotOn(ctx context.Context, nodeID, formationID, file string) error
}

var (
	handoffsMu sync.RWMutex
	// Every handoff plugin type with what builds one, each instance holding its own state
	handoffs = map[string]func() Handoff{}
)

// Registers a handoff plugin factory under typ, replacing any existing entry with the same name.
func RegisterHandoff(typ string, factory func() Handoff) {
	if typ == "" || factory == nil {
		return
	}
	handoffsMu.Lock()
	defer handoffsMu.Unlock()
	handoffs[typ] = factory
}

// Every handoff plugin type in sorted order
func HandoffTypes() []string {
	handoffsMu.RLock()
	defer handoffsMu.RUnlock()
	out := make([]string, 0, len(handoffs))
	for typ := range handoffs {
		out = append(out, typ)
	}
	slices.Sort(out)
	return out
}

// Builds a handoff plugin of a registered type
func NewHandoff(typ string) (Handoff, error) {
	handoffsMu.RLock()
	build, ok := handoffs[typ]
	handoffsMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w %q, known handoffs are %v", ErrUnknownType, typ, HandoffTypes())
	}
	return build(), nil
}

// The body with every top level field set in one pass of the body parser
func withFields(path string, body []byte, fields map[string]any) ([]byte, error) {
	raw := make(map[string][]byte, len(fields))
	for k, v := range fields {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		raw[k] = b
	}
	doc, err := bodyparse.Parse(bodyparse.KindOf(path), body)
	if err != nil {
		return nil, err
	}
	out, err := doc.WithFields(raw)
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
