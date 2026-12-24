package gateway

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/tools"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	runtimePrefix     = "/_runtime/"
	runtimeTokenPfx   = "nebu_rt_"
	callDepthHeader   = "X-Nebu-Call-Depth"
	maxCallDepth      = 8
	blobTTL           = 15 * time.Minute
	maxBlobBytes      = 64 << 20  // 64 MiB per blob
	maxTotalBlobBytes = 256 << 20 // 256 MiB total scratch capacity
)

// runtimeGrant defines the narrow capabilities granted to one live custom runtime instance.
type runtimeGrant struct {
	token         string
	instanceID    string
	slotID        string
	allowGateway  bool
	allowedRoutes []string
	allowTools    bool
	toolServers   []string
	mutatingTools bool
	allowBlobs    bool
}

type runtimeBlob struct {
	id          string
	instanceID  string
	contentType string
	data        []byte
	expiresAt   time.Time
}

type runtimeBridge struct {
	g          *Gateway
	mu         sync.RWMutex
	grants     map[string]*runtimeGrant // token -> grant
	byInstance map[string]string        // instanceID -> token

	blobMu    sync.Mutex
	blobs     map[string]*runtimeBlob
	blobBytes int64
}

func newRuntimeBridge(g *Gateway) *runtimeBridge {
	return &runtimeBridge{
		g:          g,
		grants:     map[string]*runtimeGrant{},
		byInstance: map[string]string{},
		blobs:      map[string]*runtimeBlob{},
	}
}

// MintRuntimeEnv creates an ephemeral, instance-scoped NEBU_RUNTIME_TOKEN and returns the
// injected NEBU_* URLs along with a revoke callback to invalidate the token and scratch blobs on stop.
func (g *Gateway) MintRuntimeEnv(rec *v1.Instance, spec *v1.CustomRuntimeSpec, baseURL string, toolServers []string, mutatingTools bool) (map[string]string, func()) {
	if g == nil || g.bridge == nil || spec == nil || spec.GetInject() == nil {
		return nil, nil
	}
	inj := spec.GetInject()
	if !inj.GetGateway() && !inj.GetTools() && !inj.GetBlobs() {
		return nil, nil
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, nil
	}
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	token := runtimeTokenPfx + hex.EncodeToString(raw[:])
	grant := &runtimeGrant{
		token:         token,
		instanceID:    rec.GetId(),
		slotID:        rec.GetSlotId(),
		allowGateway:  inj.GetGateway(),
		allowedRoutes: append([]string(nil), inj.GetAllowedRoutes()...),
		allowTools:    inj.GetTools(),
		toolServers:   append([]string(nil), toolServers...),
		mutatingTools: mutatingTools,
		allowBlobs:    inj.GetBlobs(),
	}

	b := g.bridge
	b.mu.Lock()
	if oldTok, existed := b.byInstance[grant.instanceID]; existed {
		delete(b.grants, oldTok)
	}
	b.grants[token] = grant
	b.byInstance[grant.instanceID] = token
	b.mu.Unlock()

	env := map[string]string{
		"NEBU_RUNTIME_TOKEN": token,
	}
	if inj.GetGateway() {
		env["NEBU_GATEWAY_URL"] = baseURL + "/_runtime/gateway"
	}
	if inj.GetTools() {
		env["NEBU_TOOLS_URL"] = baseURL + "/_runtime/tools"
		env["NEBU_TOOLS_MCP_URL"] = baseURL + "/_runtime/tools/mcp"
	}
	if inj.GetBlobs() {
		env["NEBU_BLOBS_URL"] = baseURL + "/_runtime/blobs"
	}

	revoke := func() {
		b.revoke(grant.instanceID, token)
	}
	return env, revoke
}

// RuntimeBridgeHandler returns the HTTP handler serving /_runtime/* endpoints authenticated
// strictly by active ephemeral NEBU_RUNTIME_TOKEN grants.
func (g *Gateway) RuntimeBridgeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g == nil || g.bridge == nil {
			http.NotFound(w, r)
			return
		}
		g.bridge.serveHTTP(w, r)
	})
}

func (b *runtimeBridge) revoke(instanceID, token string) {
	b.mu.Lock()
	delete(b.grants, token)
	if b.byInstance[instanceID] == token {
		delete(b.byInstance, instanceID)
	}
	b.mu.Unlock()

	b.blobMu.Lock()
	for id, bl := range b.blobs {
		if bl.instanceID == instanceID {
			b.blobBytes -= int64(len(bl.data))
			delete(b.blobs, id)
		}
	}
	b.blobMu.Unlock()
}

func (b *runtimeBridge) close() {
	b.mu.Lock()
	clear(b.grants)
	clear(b.byInstance)
	b.mu.Unlock()
	b.blobMu.Lock()
	clear(b.blobs)
	b.blobBytes = 0
	b.blobMu.Unlock()
}

func (b *runtimeBridge) authenticate(r *http.Request) (*runtimeGrant, bool) {
	tok := auth.Bearer(r.Header)
	if !strings.HasPrefix(tok, runtimeTokenPfx) {
		return nil, false
	}
	b.mu.RLock()
	grant, ok := b.grants[tok]
	b.mu.RUnlock()
	return grant, ok
}

func (b *runtimeBridge) serveHTTP(w http.ResponseWriter, r *http.Request) {
	grant, ok := b.authenticate(r)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="nebu-runtime"`)
		http.Error(w, "invalid or revoked runtime token", http.StatusUnauthorized)
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, runtimePrefix)
	switch {
	case sub == "tools/mcp":
		b.serveToolsMCP(grant, w, r)
	case sub == "tools" || strings.HasPrefix(sub, "tools/"):
		b.serveToolsREST(grant, sub, w, r)
	case sub == "gateway" || strings.HasPrefix(sub, "gateway/"):
		b.serveGateway(grant, sub, w, r)
	case sub == "blobs" || strings.HasPrefix(sub, "blobs/"):
		b.serveBlobs(grant, sub, w, r)
	default:
		http.NotFound(w, r)
	}
}

func (b *runtimeBridge) allowedTools(ctx context.Context, grant *runtimeGrant) ([]tools.Tool, map[string]tools.Server) {
	if b.g.tools == nil || len(grant.toolServers) == 0 {
		return nil, nil
	}
	var list []tools.Tool
	owners := map[string]tools.Server{}
	for _, ref := range grant.toolServers {
		srv, err := b.g.tools.Server(ctx, ref)
		if err != nil {
			continue
		}
		for _, t := range tools.Offered(srv, grant.mutatingTools) {
			if _, dup := owners[t.Name]; dup {
				continue
			}
			owners[t.Name] = srv
			list = append(list, t)
		}
	}
	return list, owners
}

func (b *runtimeBridge) serveToolsREST(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowTools {
		http.Error(w, "tool injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	if sub == "tools" || sub == "tools/" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		list, _ := b.allowedTools(r.Context(), grant)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"tools": tools.Infos(list)})
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	toolName := strings.TrimPrefix(sub, "tools/")
	_, owners := b.allowedTools(r.Context(), grant)
	srv, ok := owners[toolName]
	if !ok {
		http.Error(w, fmt.Sprintf("tool %q is not granted to this runtime", toolName), http.StatusForbidden)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte("{}")
	}
	res, callErr := srv.Call(r.Context(), tools.Call{Name: toolName, Args: raw})
	w.Header().Set("Content-Type", "application/json")
	if res == nil {
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]any{"failed": true, "error": fmt.Sprint(callErr)})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"failed": res.Failed || callErr != nil,
		"parts":  tools.ToParts(res),
	})
}

// serveToolsMCP implements a scoped JSON-RPC 2.0 MCP Streamable HTTP endpoint for the runtime.
func (b *runtimeBridge) serveToolsMCP(grant *runtimeGrant, w http.ResponseWriter, r *http.Request) {
	if !grant.allowTools {
		http.Error(w, "tool injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&rpc); err != nil {
		http.Error(w, "invalid JSON-RPC body", http.StatusBadRequest)
		return
	}
	writeResult := func(result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}
	writeErr := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "error": map[string]any{"code": code, "message": msg}})
	}

	switch rpc.Method {
	case "initialize":
		writeResult(map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "nebu-runtime-tools", "version": "1.0"},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		list, _ := b.allowedTools(r.Context(), grant)
		out := make([]map[string]any, 0, len(list))
		for _, t := range list {
			var schema any
			_ = json.Unmarshal(t.Schema, &schema)
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			out = append(out, map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"inputSchema": schema,
			})
		}
		writeResult(map[string]any{"tools": out})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(rpc.Params, &p); err != nil {
			writeErr(-32602, "invalid params")
			return
		}
		_, owners := b.allowedTools(r.Context(), grant)
		srv, ok := owners[p.Name]
		if !ok {
			writeErr(-32602, fmt.Sprintf("tool %q is not granted to this runtime", p.Name))
			return
		}
		args := p.Arguments
		if len(bytes.TrimSpace(args)) == 0 {
			args = json.RawMessage("{}")
		}
		res, callErr := srv.Call(r.Context(), tools.Call{Name: p.Name, Args: args})
		if res == nil {
			writeErr(-32000, fmt.Sprint(callErr))
			return
		}
		content := make([]map[string]any, 0, len(res.Parts))
		for _, part := range res.Parts {
			switch part.Type {
			case "image":
				content = append(content, map[string]any{"type": "image", "mimeType": part.MediaType, "data": part.Data})
			case "audio":
				content = append(content, map[string]any{"type": "audio", "mimeType": part.MediaType, "data": part.Data})
			case "resource":
				content = append(content, map[string]any{"type": "resource", "resource": map[string]any{"uri": part.URI, "mimeType": part.MediaType, "blob": part.Data, "text": part.Text}})
			default:
				content = append(content, map[string]any{"type": "text", "text": part.Text})
			}
		}
		writeResult(map[string]any{"content": content, "isError": res.Failed || callErr != nil})
	default:
		writeErr(-32601, "method not found: "+rpc.Method)
	}
}

func (b *runtimeBridge) serveGateway(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowGateway {
		http.Error(w, "gateway injection is not enabled for this runtime", http.StatusForbidden)
		return
	}
	depth, _ := strconv.Atoi(strings.TrimSpace(r.Header.Get(callDepthHeader)))
	if depth >= maxCallDepth {
		http.Error(w, fmt.Sprintf("maximum runtime gateway call depth (%d) exceeded", maxCallDepth), http.StatusLoopDetected)
		return
	}

	targetPath := strings.TrimPrefix(sub, "gateway")
	if targetPath == "" || !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}

	// Enforce allowed_routes if configured.
	var bodyCopy []byte
	if len(grant.allowedRoutes) > 0 && targetPath != "/v1/models" && targetPath != "/health" {
		routeName := strings.TrimSpace(r.Header.Get("X-Nebu-Model"))
		if routeName == "" && r.Body != nil {
			raw, _ := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			bodyCopy = raw
			var m struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(raw, &m)
			routeName = strings.TrimSpace(m.Model)
		}
		if routeName != "" && !slices.Contains(grant.allowedRoutes, routeName) {
			http.Error(w, fmt.Sprintf("route %q is not in allowed_routes for this runtime", routeName), http.StatusForbidden)
			return
		}
	}

	fwd := r.Clone(context.WithValue(r.Context(), localKey{}, true))
	fwd.URL.Path = targetPath
	fwd.URL.RawPath = ""
	fwd.Header.Del("Authorization")
	fwd.Header.Del("X-Api-Key")
	fwd.Header.Set(callDepthHeader, strconv.Itoa(depth+1))
	if bodyCopy != nil {
		fwd.Body = io.NopCloser(bytes.NewReader(bodyCopy))
		fwd.ContentLength = int64(len(bodyCopy))
	}
	b.g.Handler().ServeHTTP(w, fwd)
}

func (b *runtimeBridge) serveBlobs(grant *runtimeGrant, sub string, w http.ResponseWriter, r *http.Request) {
	if !grant.allowBlobs {
		http.Error(w, "blob exchange is not enabled for this runtime", http.StatusForbidden)
		return
	}
	b.reapExpiredBlobs()
	if sub == "blobs" || sub == "blobs/" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, maxBlobBytes+1))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(raw) > maxBlobBytes {
			http.Error(w, fmt.Sprintf("blob exceeds %d byte limit", maxBlobBytes), http.StatusRequestEntityTooLarge)
			return
		}
		var idBytes [12]byte
		_, _ = rand.Read(idBytes[:])
		id := hex.EncodeToString(idBytes[:])
		ct := cmp.Or(strings.TrimSpace(r.Header.Get("Content-Type")), "application/octet-stream")

		b.blobMu.Lock()
		if b.blobBytes+int64(len(raw)) > maxTotalBlobBytes {
			b.blobMu.Unlock()
			http.Error(w, "runtime scratch blob store is full", http.StatusInsufficientStorage)
			return
		}
		b.blobs[id] = &runtimeBlob{
			id:          id,
			instanceID:  grant.instanceID,
			contentType: ct,
			data:        raw,
			expiresAt:   time.Now().Add(blobTTL),
		}
		b.blobBytes += int64(len(raw))
		b.blobMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           id,
			"uri":          "nebu-blob://" + id,
			"path":         "/_runtime/blobs/" + id,
			"content_type": ct,
			"size_bytes":   len(raw),
		})
		return
	}

	id := strings.TrimPrefix(sub, "blobs/")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		b.blobMu.Lock()
		bl, ok := b.blobs[id]
		if ok && time.Now().After(bl.expiresAt) {
			b.blobBytes -= int64(len(bl.data))
			delete(b.blobs, id)
			ok = false
		}
		b.blobMu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", bl.contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(bl.data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(bl.data)
		}
	case http.MethodDelete:
		b.blobMu.Lock()
		if bl, ok := b.blobs[id]; ok {
			b.blobBytes -= int64(len(bl.data))
			delete(b.blobs, id)
		}
		b.blobMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (b *runtimeBridge) reapExpiredBlobs() {
	now := time.Now()
	b.blobMu.Lock()
	defer b.blobMu.Unlock()
	for id, bl := range b.blobs {
		if now.After(bl.expiresAt) {
			b.blobBytes -= int64(len(bl.data))
			delete(b.blobs, id)
		}
	}
}
