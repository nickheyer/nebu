package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/morpheus"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// WithIdentity attaches a caller identity to ctx so in-process MCP sessions (such as daemon-side
// Morpheus sessions over mcp.NewInMemoryTransports) execute tools as that account without live
// HTTP headers or cookies.
func WithIdentity(ctx context.Context, id auth.Identity) context.Context {
	return morpheus.WithCallerIdentity(ctx, id)
}

// IdentityFrom returns the caller identity attached to ctx via WithIdentity or morpheus.WithCallerIdentity, if any.
func IdentityFrom(ctx context.Context) (auth.Identity, bool) {
	return morpheus.CallerIdentity(ctx)
}

// Instructions returns the embedded MCP server instructions markdown.
func Instructions() string { return instructions }

// HandlerFor exposes an already constructed MCP server over streamable HTTP, so a caller
// (such as the daemon) can share one *mcp.Server between HTTP clients and in-process callers.
func HandlerFor(server *mcp.Server, credentialed bool, log *slog.Logger) http.Handler {
	return streamable(server, credentialed, log)
}

// ConnectInMemory opens an in-process MCP client session bound to id against server.
// Every tool call made on the returned ClientSession executes with id attached to its server
// handler context, and calling the returned closer tears down both ends.
func ConnectInMemory(ctx context.Context, server *mcp.Server, id auth.Identity) (*mcp.ClientSession, func() error, error) {
	if server == nil {
		return nil, nil, errors.New("mcp server is nil")
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := server.Connect(WithIdentity(ctx, id), st, nil)
	if err != nil {
		return nil, nil, err
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "nebu-inproc", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		_ = ss.Close()
		return nil, nil, err
	}
	closeFn := func() error {
		return errors.Join(cs.Close(), ss.Close())
	}
	return cs, closeFn, nil
}

func hasHeaders(extra *mcp.RequestExtra) bool {
	return extra != nil && len(extra.Header) > 0
}

// gatewayClient returns an in-process gateway HTTP client scoped to the HTTP caller headers when
// present, else to the in-process identity attached via WithIdentity, else to the default ClientFor.
func (n *nebu) gatewayClient(ctx context.Context, extra *mcp.RequestExtra) *http.Client {
	if hasHeaders(extra) {
		return n.d.Gateway.ClientFor("mcp", extra.Header)
	}
	if id, ok := IdentityFrom(ctx); ok {
		return n.d.Gateway.ClientForIdentity("mcp", id)
	}
	var header http.Header
	if extra != nil {
		header = extra.Header
	}
	return n.d.Gateway.ClientFor("mcp", header)
}

func (n *nebu) inProcessViewer(ctx context.Context) (gateway.Viewer, error) {
	if n.d.Guard == nil || !n.d.Guard.Enabled() {
		return gateway.Viewer{All: true}, nil
	}
	id, ok := IdentityFrom(ctx)
	if !ok || id.Owner() == "" {
		return gateway.Viewer{}, connect.NewError(connect.CodeUnauthenticated, n.d.Guard.Err())
	}
	return gateway.Viewer{Owner: id.Owner(), All: id.Admin()}, nil
}

func (n *nebu) listTraces(ctx context.Context, extra *mcp.RequestExtra, route string, limit uint32) (*v1.ListTracesResponse, error) {
	if hasHeaders(extra) {
		r, err := n.gateway.ListTraces(ctx, carry(extra, &v1.ListTracesRequest{Route: route, Limit: limit}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	if _, ok := IdentityFrom(ctx); !ok {
		r, err := n.gateway.ListTraces(ctx, carry(extra, &v1.ListTracesRequest{Route: route, Limit: limit}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	viewer, err := n.inProcessViewer(ctx)
	if err != nil {
		return nil, err
	}
	list, _, err := n.d.Gateway.Traces().List(ctx, viewer, gateway.TraceFilter{Route: route}, 0, int(limit))
	if err != nil {
		return nil, err
	}
	return &v1.ListTracesResponse{Traces: list}, nil
}

func (n *nebu) getTrace(ctx context.Context, extra *mcp.RequestExtra, id string) (*v1.GetTraceResponse, error) {
	if hasHeaders(extra) {
		r, err := n.gateway.GetTrace(ctx, carry(extra, &v1.GetTraceRequest{Id: id}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	if _, ok := IdentityFrom(ctx); !ok {
		r, err := n.gateway.GetTrace(ctx, carry(extra, &v1.GetTraceRequest{Id: id}))
		if err != nil {
			return nil, err
		}
		return r.Msg, nil
	}
	viewer, err := n.inProcessViewer(ctx)
	if err != nil {
		return nil, err
	}
	t, ok, err := n.d.Gateway.Traces().Get(ctx, viewer, id)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("no trace %q", id))
	}
	return &v1.GetTraceResponse{Trace: t, Conversation: gateway.Conversation(t)}, nil
}

func (n *nebu) inProcessVoiceCaller(ctx context.Context, extra *mcp.RequestExtra) (db.ChatOwner, bool, bool) {
	if hasHeaders(extra) {
		return db.ChatOwner{}, false, false
	}
	id, ok := IdentityFrom(ctx)
	if !ok {
		return db.ChatOwner{}, false, false
	}
	share := (n.d.Guard == nil || !n.d.Guard.Enabled()) || id.Allows(v1.Scope_SCOPE_OPERATE)
	return chats.OwnerOf(id), share, true
}

func filterVoicesByQuery(list []*v1.Voice, query string) []*v1.Voice {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return list
	}
	out := make([]*v1.Voice, 0, len(list))
	for _, v := range list {
		hay := strings.ToLower(v.GetName() + "\n" + v.GetModel() + "\n" + v.GetDescription())
		matched := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, v)
		}
	}
	return out
}
