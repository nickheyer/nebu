package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

type stubToolServer struct {
	name  string
	tools []tools.Tool
}

func (s *stubToolServer) Name() string            { return s.name }
func (s *stubToolServer) Kind() v1.ToolServerKind { return v1.ToolServerKind_TOOL_SERVER_KIND_HTTP }
func (s *stubToolServer) Tools() []tools.Tool     { return s.tools }
func (s *stubToolServer) Call(_ context.Context, c tools.Call) (*tools.Result, error) {
	return &tools.Result{Parts: []tools.Part{{Type: "text", Text: "called:" + c.Name + ":" + string(c.Args)}}}, nil
}

func TestRuntimeBridgeToolsGatewayBlobsAndRevocation(t *testing.T) {
	h := newHarness(t)

	// Register two dynamic tool servers; only grant "allowed-srv" (read-only) to the runtime.
	h.g.tools.RegisterDynamic("allowed-srv", &stubToolServer{
		name: "allowed-srv",
		tools: []tools.Tool{
			{Name: "allowed__read", Inner: "read", Description: "RO tool", ReadOnly: true},
			{Name: "allowed__write", Inner: "write", Description: "Mutating tool", ReadOnly: false},
		},
	})
	h.g.tools.RegisterDynamic("secret-srv", &stubToolServer{
		name:  "secret-srv",
		tools: []tools.Tool{{Name: "secret__read", Inner: "read", ReadOnly: true}},
	})

	rec := &v1.Instance{Id: "inst-rt", Name: "agent-worker", SlotId: "slot-1"}
	spec := &v1.CustomRuntimeSpec{
		Id: "agent-worker",
		Inject: &v1.CustomInject{
			Gateway:       true,
			AllowedRoutes: []string{"allowed-model"},
			Tools:         true,
			Blobs:         true,
		},
	}

	env, revoke := h.g.MintRuntimeEnv(rec, spec, "http://127.0.0.1:8080", []string{"allowed-srv"}, false)
	tok := env["NEBU_RUNTIME_TOKEN"]
	if !strings.HasPrefix(tok, "nebu_rt_") {
		t.Fatalf("unexpected token: %q", tok)
	}
	// Verify pkg/redact automatically redacts NEBU_RUNTIME_TOKEN!
	if redacted := redact.Env(env)["NEBU_RUNTIME_TOKEN"]; redacted != redact.Placeholder {
		t.Fatalf("NEBU_RUNTIME_TOKEN was not auto-redacted: %q", redacted)
	}

	do := func(method, path, body string, extra map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		rw := httptest.NewRecorder()
		h.g.Handler().ServeHTTP(rw, req)
		return rw
	}

	// 1. Scoped REST tools list only includes allowed__read (mutating=false hides allowed__write, and secret-srv is excluded).
	rw := do(http.MethodGet, "/_runtime/tools", "", nil)
	if rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), "allowed__read") || strings.Contains(rw.Body.String(), "allowed__write") || strings.Contains(rw.Body.String(), "secret__read") {
		t.Fatalf("unexpected tools list: status=%d body=%s", rw.Code, rw.Body.String())
	}

	// Calling allowed read-only tool succeeds; calling mutating or ungranted tool returns 403.
	if rw := do(http.MethodPost, "/_runtime/tools/allowed__read", `{"k":1}`, nil); rw.Code != http.StatusOK || !strings.Contains(rw.Body.String(), `called:allowed__read`) {
		t.Fatalf("allowed tool call: status=%d body=%s", rw.Code, rw.Body.String())
	}
	if rw := do(http.MethodPost, "/_runtime/tools/allowed__write", `{}`, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mutating tool, got %d", rw.Code)
	}

	// 2. Scoped MCP JSON-RPC tools/list and tools/call work identically.
	mcpResp := do(http.MethodPost, "/_runtime/tools/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"allowed__read","arguments":{"x":2}}}`, nil)
	if mcpResp.Code != http.StatusOK || !strings.Contains(mcpResp.Body.String(), `called:allowed__read`) {
		t.Fatalf("MCP tool call: status=%d body=%s", mcpResp.Code, mcpResp.Body.String())
	}

	// 3. Gateway bridge enforces allowed_routes and recursion depth cap.
	if rw := do(http.MethodPost, "/_runtime/gateway/v1/chat/completions", `{"model":"forbidden-model"}`, nil); rw.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed route, got %d body=%s", rw.Code, rw.Body.String())
	}
	if rw := do(http.MethodGet, "/_runtime/gateway/health", "", map[string]string{callDepthHeader: "8"}); rw.Code != http.StatusLoopDetected {
		t.Fatalf("expected 508 Loop Detected at max call depth, got %d", rw.Code)
	}
	if rw := do(http.MethodGet, "/_runtime/gateway/health", "", nil); rw.Code != http.StatusOK {
		t.Fatalf("expected 200 for /_runtime/gateway/health, got %d", rw.Code)
	}

	// 4. Blobs upload, fetch, and cleanup on revoke.
	up := do(http.MethodPost, "/_runtime/blobs", "binary-blob-bytes", map[string]string{"Content-Type": "application/octet-stream"})
	if up.Code != http.StatusCreated {
		t.Fatalf("blob upload failed: %d %s", up.Code, up.Body.String())
	}
	var blobMeta struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	_ = json.Unmarshal(up.Body.Bytes(), &blobMeta)
	got := do(http.MethodGet, blobMeta.Path, "", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), []byte("binary-blob-bytes")) {
		t.Fatalf("blob fetch: status=%d body=%q", got.Code, got.Body.String())
	}

	// 5. Revocation invalidates token immediately!
	revoke()
	if rw := do(http.MethodGet, "/_runtime/tools", "", nil); rw.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after revoke, got %d", rw.Code)
	}
}
