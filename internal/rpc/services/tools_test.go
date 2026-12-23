package services

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestToolServiceTestAndReconnect(t *testing.T) {
	const wantHeader = "Bearer super-secret-ghp-token-1234567890"
	s := mcp.NewServer(&mcp.Implementation{Name: "github-mcp", Version: "1.2.3"}, nil)
	type repoIn struct {
		Owner string `json:"owner"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_repos",
		Description: "Lists repositories",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: in.Owner}}}, nil, nil
	})

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != wantHeader {
			http.Error(w, "unauthorized "+wantHeader, http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	reg := tools.New(slog.Default(), nil)
	t.Cleanup(reg.Close)
	ctx := context.Background()
	reg.Apply(ctx, []*v1.ToolServer{{
		Id:      "gh-1",
		Name:    "github",
		Enabled: true,
		Kind:    v1.ToolServerKind_TOOL_SERVER_KIND_HTTP,
		Url:     srv.URL,
		Headers: map[string]string{"Authorization": wantHeader},
	}})
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reg.Wait(waitCtx)

	svc := NewToolService(reg, nil, slog.Default())

	// Probing by id with write-only header_keys_set resolves the stored Authorization header.
	resp, err := svc.TestToolServer(ctx, connect.NewRequest(&v1.TestToolServerRequest{
		Server: &v1.ToolServer{
			Id:            "gh-1",
			Name:          "github",
			Kind:          v1.ToolServerKind_TOOL_SERVER_KIND_HTTP,
			Url:           srv.URL,
			HeaderKeysSet: []string{"Authorization"},
		},
	}))
	if err != nil {
		t.Fatalf("TestToolServer with stored secret: %v", err)
	}
	if resp.Msg.GetServerName() != "github-mcp" || resp.Msg.GetServerVersion() != "1.2.3" || len(resp.Msg.GetTools()) != 1 || resp.Msg.GetTools()[0].GetInnerName() != "list_repos" {
		t.Fatalf("unexpected probe response: %+v", resp.Msg)
	}

	// Probing with bad credentials fails with Unavailable and redacts leaked tokens from the error.
	_, err = svc.TestToolServer(ctx, connect.NewRequest(&v1.TestToolServerRequest{
		Server: &v1.ToolServer{
			Name:    "github-bad",
			Kind:    v1.ToolServerKind_TOOL_SERVER_KIND_HTTP,
			Url:     srv.URL,
			Headers: map[string]string{"Authorization": "Bearer wrong"},
		},
	}))
	if connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("bad auth code = %v, want Unavailable (err=%v)", connect.CodeOf(err), err)
	}
	if strings.Contains(err.Error(), "super-secret-ghp-token-1234567890") {
		t.Fatalf("TestToolServer leaked secret in error: %v", err)
	}

	// Reconnect restarts the local server and returns Ready status with catalog.
	rec, err := svc.ReconnectToolServer(ctx, connect.NewRequest(&v1.ReconnectToolServerRequest{Name: "github"}))
	if err != nil {
		t.Fatalf("ReconnectToolServer: %v", err)
	}
	if rec.Msg.GetStatus().GetState() != v1.ToolServerState_TOOL_SERVER_STATE_READY || len(rec.Msg.GetStatus().GetCatalog()) != 1 {
		t.Fatalf("unexpected reconnect status: %+v", rec.Msg.GetStatus())
	}
}
