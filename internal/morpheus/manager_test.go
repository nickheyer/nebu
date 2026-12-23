package morpheus_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/morpheus"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type fakeGateway struct {
	srv      *httptest.Server
	mu       sync.Mutex
	ident    []auth.Identity
	headers  []http.Header
	requests []map[string]any
	routes   []*v1.Route
}

func newFakeGateway(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int)) *fakeGateway {
	t.Helper()
	fg := &fakeGateway{}
	var idx atomic.Int32
	fg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		n := int(idx.Add(1))
		fg.mu.Lock()
		fg.headers = append(fg.headers, r.Header.Clone())
		fg.requests = append(fg.requests, body)
		fg.mu.Unlock()
		handler(w, r, body, n)
	}))
	t.Cleanup(fg.srv.Close)
	return fg
}

func (f *fakeGateway) LocalBase() string { return f.srv.URL }

func (f *fakeGateway) ClientForIdentity(_ string, id auth.Identity) *http.Client {
	f.mu.Lock()
	f.ident = append(f.ident, id)
	f.mu.Unlock()
	return f.srv.Client()
}

func (f *fakeGateway) Routes() []*v1.Route { return f.routes }

type fakeInstances struct {
	byID map[string]*v1.Instance
	logs map[string][]string
}

func (f *fakeInstances) Get(id string) (*v1.Instance, error) {
	if inst, ok := f.byID[id]; ok {
		return inst, nil
	}
	return nil, errors.New("not found")
}

func (f *fakeInstances) List(runningOnly bool) []*v1.Instance {
	var out []*v1.Instance
	for _, inst := range f.byID {
		if runningOnly && inst.GetState() != v1.InstanceState_INSTANCE_STATE_READY {
			continue
		}
		out = append(out, inst)
	}
	return out
}

func (f *fakeInstances) Logs(_ context.Context, id string, _ bool, tail int, send func([]string) error) error {
	lines := f.logs[id]
	if tail > 0 && len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	return send(lines)
}

type fakeTasks struct {
	mu    sync.Mutex
	byID  map[string]*v1.Task
	logs  map[string][]string
	lists []*v1.Task
}

func (f *fakeTasks) Get(id string) (*v1.Task, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.byID[id]
	if !ok {
		return nil, nil, errors.New("unknown task")
	}
	return t, append([]string(nil), f.logs[id]...), nil
}

func (f *fakeTasks) List(activeOnly bool) []*v1.Task {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*v1.Task
	for _, t := range f.lists {
		if activeOnly && (t.GetState() == v1.TaskState_TASK_STATE_SUCCEEDED || t.GetState() == v1.TaskState_TASK_STATE_FAILED || t.GetState() == v1.TaskState_TASK_STATE_CANCELED) {
			continue
		}
		out = append(out, t)
	}
	return out
}

type fakeHost struct{ hostname string }

func (f fakeHost) Profile(context.Context, bool) (*v1.HostProfile, error) {
	return &v1.HostProfile{Hostname: f.hostname}, nil
}

func writeSSEChunk(w http.ResponseWriter, payload any) {
	raw, _ := json.Marshal(payload)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func writeSSEDone(w http.ResponseWriter) {
	fmt.Fprint(w, "data: [DONE]\n\n")
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func openTestDB(t *testing.T) *db.DB {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func waitForState(t *testing.T, mgr *morpheus.Manager, id auth.Identity, sessionID string, want v1.MorpheusSessionState) *v1.MorpheusSession {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s, err := mgr.Get(context.Background(), id, sessionID)
		if err == nil && s.GetState() == want {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	s, err := mgr.Get(context.Background(), id, sessionID)
	t.Fatalf("timed out waiting for state %v; last=(%v, err=%v)", want, s.GetState(), err)
	return nil
}

func boolPtr(v bool) *bool { return &v }

var (
	aliceID = auth.Identity{Subject: "alice", Provider: auth.ProviderLocal, Name: "Alice", Role: v1.Role_ROLE_OPERATOR, Scopes: auth.RoleScopes(v1.Role_ROLE_OPERATOR)}
	bobID   = auth.Identity{Subject: "bob", Provider: auth.ProviderLocal, Name: "Bob", Role: v1.Role_ROLE_OPERATOR, Scopes: auth.RoleScopes(v1.Role_ROLE_OPERATOR)}
)

func TestCreatePersistReopenAndWatchReconnect(t *testing.T) {
	store := openTestDB(t)
	bus := events.New()

	part1Sent := make(chan struct{})
	releasePart2 := make(chan struct{})

	gw := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(gateway.TraceHeader, fmt.Sprintf("trace-%d", callIdx))
		w.WriteHeader(http.StatusOK)

		if callIdx == 1 {
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "reasoning_content": "step 1"}}},
			})
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "Hello "}}},
			})
			close(part1Sent)
			<-releasePart2
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "world!"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 5},
			})
			writeSSEDone(w)
			return
		}
		// Second turn after reopening from DB.
		writeSSEChunk(w, map[string]any{
			"id": "c2", "model": "qwen3",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Continued cleanly."}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": 3},
		})
		writeSSEDone(w)
	})
	gw.routes = []*v1.Route{{Name: "qwen3", Status: &v1.RouteStatus{State: v1.RouteState_ROUTE_STATE_READY}}}

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     gw,
		Host:        fakeHost{hostname: "rig-01"},
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 5 * time.Minute,
	})
	t.Cleanup(mgr.Close)

	sent, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		Prompt:           "Check my host status\nwith extra details",
		Model:            "qwen3",
		PageContext:      "Page: Host",
		AskBeforeChanges: true,
		Effort:           "medium",
		Thinking:         boolPtr(true),
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sid := sent.GetId()
	if sent.GetTitle() != "Check my host status" {
		t.Fatalf("title = %q, want first line of user prompt", sent.GetTitle())
	}
	if sent.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING {
		t.Fatalf("state = %v, want RUNNING", sent.GetState())
	}
	if sent.GetIdleExpiresAt() != nil {
		t.Fatalf("idle_expires_at should be nil while RUNNING")
	}

	// Wait until first chunk is written, then attach a mid-run watcher (reconnect simulation).
	<-part1Sent
	// Poll briefly until draftText reflects "Hello ".
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := mgr.Get(context.Background(), aliceID, sid)
		if strings.Contains(cur.GetDraftText(), "Hello ") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	watchCtx, watchCancel := context.WithCancel(context.Background())
	defer watchCancel()
	var watchMu sync.Mutex
	var watched []*v1.MorpheusEvent
	watchInitial := make(chan struct{}, 1)
	watchIdle := make(chan struct{}, 1)
	go func() {
		_ = mgr.Watch(watchCtx, aliceID, sid, func(ev *v1.MorpheusEvent) error {
			watchMu.Lock()
			watched = append(watched, ev)
			n := len(watched)
			watchMu.Unlock()
			if n == 1 {
				select {
				case watchInitial <- struct{}{}:
				default:
				}
			}
			if ev.GetSession().GetState() == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE {
				select {
				case watchIdle <- struct{}{}:
				default:
				}
			}
			return nil
		})
	}()

	<-watchInitial
	watchMu.Lock()
	initSnap := watched[0].GetSession()
	watchMu.Unlock()
	if initSnap == nil || initSnap.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING {
		t.Fatalf("reconnect snapshot = %+v", initSnap)
	}
	if want := "<think>\nstep 1\n</think>\n\nHello "; initSnap.GetDraftText() != want {
		t.Fatalf("reconnect draft_text = %q, want %q", initSnap.GetDraftText(), want)
	}

	// Unblock rest of stream.
	close(releasePart2)
	select {
	case <-watchIdle:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not observe IDLE state")
	}
	watchCancel()

	// Verify deltas and final persisted turn.
	watchMu.Lock()
	var gotWorldDelta bool
	for _, ev := range watched {
		if ev.GetDraftDelta() == "world!" {
			gotWorldDelta = true
		}
	}
	watchMu.Unlock()
	if !gotWorldDelta {
		t.Fatalf("expected DraftDelta 'world!' on mid-run watcher")
	}

	got := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE)
	if len(got.GetTurns()) != 2 {
		t.Fatalf("turns = %d, want 2", len(got.GetTurns()))
	}
	asst := got.GetTurns()[1]
	if asst.GetText() != "<think>\nstep 1\n</think>\n\nHello world!" || asst.GetTraceId() != "trace-1" || asst.GetPromptTokens() != 12 || asst.GetCompletionTokens() != 5 {
		t.Fatalf("assistant turn = %+v", asst)
	}
	if got.GetIdleExpiresAt() == nil {
		t.Fatal("idle_expires_at should be set in IDLE state")
	}
	// Verify gateway received X-Nebu-Approve-Tools: all and system prompt with host/page context.
	gw.mu.Lock()
	if gw.headers[0].Get("X-Nebu-Approve-Tools") != "all" {
		t.Fatalf("X-Nebu-Approve-Tools = %q, want all", gw.headers[0].Get("X-Nebu-Approve-Tools"))
	}
	sysMsg := gw.requests[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
	gw.mu.Unlock()
	if !strings.Contains(sysMsg, "Page: Host") || !strings.Contains(sysMsg, "Host: rig-01") || !strings.Contains(sysMsg, "Routes ready: qwen3") {
		t.Fatalf("system prompt missing expected context: %q", sysMsg)
	}

	// CloseLive evicts from memory while preserving DB history.
	if err := mgr.CloseLive(context.Background(), aliceID, sid); err != nil {
		t.Fatalf("CloseLive: %v", err)
	}
	if snaps := mgr.Snapshot(); len(snaps) != 0 {
		t.Fatalf("Snapshot after CloseLive = %d, want 0", len(snaps))
	}
	closedSession, err := mgr.Get(context.Background(), aliceID, sid)
	if err != nil || closedSession.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED || len(closedSession.GetTurns()) != 2 {
		t.Fatalf("Get after CloseLive = (%+v, %v)", closedSession, err)
	}

	// Reopen from DB and continue; prior <think> block should be stripped in history sent to gateway.
	if _, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		SessionId: sid,
		Prompt:    "Follow up question",
		Model:     "qwen3",
	}); err != nil {
		t.Fatalf("Send reopen: %v", err)
	}
	continued := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE)
	if len(continued.GetTurns()) != 4 || continued.GetTurns()[3].GetText() != "Continued cleanly." {
		t.Fatalf("continued turns = %+v", continued.GetTurns())
	}
	gw.mu.Lock()
	msgs2 := gw.requests[1]["messages"].([]any)
	gw.mu.Unlock()
	// messages: [system, user1, assistant1, user2]
	if asstHist := msgs2[2].(map[string]any)["content"].(string); asstHist != "Hello world!" {
		t.Fatalf("history assistant text = %q, want think block stripped ('Hello world!')", asstHist)
	}
}

func TestToolApprovalAutoAndSkipFlow(t *testing.T) {
	store := openTestDB(t)
	bus := events.New()

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "nebu", Version: "test"}, &mcp.ServerOptions{
		Instructions: "Test MCP instructions.",
	})
	var seenIdentities []auth.Identity
	var idMu sync.Mutex
	recordID := func(ctx context.Context) {
		if id, ok := morpheus.CallerIdentity(ctx); ok {
			idMu.Lock()
			seenIdentities = append(seenIdentities, id)
			idMu.Unlock()
		}
	}
	type argIn struct {
		Value string `json:"value,omitempty"`
	}
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "read_info",
		Description: "Read-only info tool",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ argIn) (*mcp.CallToolResult, any, error) {
		recordID(ctx)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"healthy"}`}}}, nil, nil
	})
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "mutate_setting",
		Description: "Non-destructive write tool",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in argIn) (*mcp.CallToolResult, any, error) {
		recordID(ctx)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"changed":"` + in.Value + `"}`}}}, nil, nil
	})
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "destroy_thing",
		Description: "Destructive removal tool",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ argIn) (*mcp.CallToolResult, any, error) {
		recordID(ctx)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"deleted":true}`}}}, nil, nil
	})

	// Register a ready fetch tool server in tools.Registry to verify it is exposed to Morpheus.
	toolReg := tools.New(slog.New(slog.DiscardHandler), bus)
	t.Cleanup(toolReg.Close)
	toolReg.Apply(context.Background(), []*v1.ToolServer{{
		Name:    "fetch",
		Kind:    v1.ToolServerKind_TOOL_SERVER_KIND_FETCH,
		Enabled: true,
	}})

	gw := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch callIdx {
		case 1:
			// AskBeforeChanges=true: emit one read-only and one mutating call.
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{"index": 0, "id": "tc-ro", "type": "function", "function": map[string]any{"name": "read_info", "arguments": `{}`}},
							map[string]any{"index": 1, "id": "tc-mut", "type": "function", "function": map[string]any{"name": "mutate_setting", "arguments": `{"value":"fast"}`}},
						},
					},
					"finish_reason": "tool_calls",
				}},
			})
			writeSSEDone(w)
		case 2:
			writeSSEChunk(w, map[string]any{
				"id": "c2", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Mutation applied."}, "finish_reason": "stop"}},
			})
			writeSSEDone(w)
		case 3:
			// AskBeforeChanges=false: emit one non-destructive write (auto) and one destructive call (must still wait!).
			writeSSEChunk(w, map[string]any{
				"id": "c3", "model": "qwen3",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{"index": 0, "id": "tc-auto-mut", "type": "function", "function": map[string]any{"name": "mutate_setting", "arguments": `{"value":"turbo"}`}},
							map[string]any{"index": 1, "id": "tc-dest", "type": "function", "function": map[string]any{"name": "destroy_thing", "arguments": `{}`}},
						},
					},
					"finish_reason": "tool_calls",
				}},
			})
			writeSSEDone(w)
		default:
			writeSSEChunk(w, map[string]any{
				"id": "c4", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Understood, deletion skipped."}, "finish_reason": "stop"}},
			})
			writeSSEDone(w)
		}
	})

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     gw,
		MCP:         mcpSrv,
		Tools:       toolReg,
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 5 * time.Minute,
	})
	t.Cleanup(mgr.Close)

	// Subtest 1: AskBeforeChanges=true -> read_info auto-runs, mutate_setting pauses in WAITING_APPROVAL.
	s1, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		Prompt:           "Inspect and change setting",
		Model:            "qwen3",
		AskBeforeChanges: true,
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sid := s1.GetId()
	waiting := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL)
	if waiting.GetPendingCount() != 1 || len(waiting.GetPendingCalls()) != 1 || waiting.GetPendingCalls()[0].GetId() != "tc-mut" {
		t.Fatalf("pending = %+v, want only tc-mut", waiting.GetPendingCalls())
	}
	if waiting.GetIdleExpiresAt() == nil {
		t.Fatal("idle_expires_at should be set in WAITING_APPROVAL")
	}
	// Verify web_fetch from tools.Registry was offered alongside MCP tools.
	gw.mu.Lock()
	offeredTools, _ := gw.requests[0]["tools"].([]any)
	gw.mu.Unlock()
	var sawFetch bool
	for _, raw := range offeredTools {
		fn := raw.(map[string]any)["function"].(map[string]any)
		if fn["name"] == tools.FetchTool {
			sawFetch = true
		}
	}
	if !sawFetch {
		t.Fatalf("expected %s from tools.Registry to be included in tools list", tools.FetchTool)
	}

	// Approve tc-mut -> executes as Alice and continues to final answer.
	// First close live session to verify pending_calls survive persistence and can be approved after reopen!
	if err := mgr.CloseLive(context.Background(), aliceID, sid); err != nil {
		t.Fatalf("CloseLive while waiting approval: %v", err)
	}
	if _, err := mgr.Approve(context.Background(), aliceID, &v1.ApproveMorpheusToolCallRequest{
		SessionId:  sid,
		ToolCallId: "tc-mut",
		Run:        true,
	}); err != nil {
		t.Fatalf("Approve run after reopen: %v", err)
	}
	done1 := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE)
	if last := done1.GetTurns()[len(done1.GetTurns())-1]; last.GetText() != "Mutation applied." {
		t.Fatalf("final turn = %+v", last)
	}

	// Verify MCP tool handlers received Alice's identity in-process.
	idMu.Lock()
	if len(seenIdentities) < 2 || seenIdentities[0].Subject != "alice" || seenIdentities[1].Subject != "alice" {
		t.Fatalf("MCP identities = %+v, want alice", seenIdentities)
	}
	idMu.Unlock()

	// Subtest 2: AskBeforeChanges=false -> mutate_setting auto-runs, destroy_thing still waits with Destructive=true.
	if _, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		SessionId:        sid,
		Prompt:           "Turbo mode and delete",
		Model:            "qwen3",
		AskBeforeChanges: false,
	}); err != nil {
		t.Fatalf("Send 2: %v", err)
	}
	waiting2 := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL)
	if len(waiting2.GetPendingCalls()) != 1 || waiting2.GetPendingCalls()[0].GetId() != "tc-dest" || !waiting2.GetPendingCalls()[0].GetDestructive() {
		t.Fatalf("pending2 = %+v, want destructive tc-dest only", waiting2.GetPendingCalls())
	}

	// Skip tc-dest -> tool turn records "skipped" and model answers.
	if _, err := mgr.Approve(context.Background(), aliceID, &v1.ApproveMorpheusToolCallRequest{
		SessionId:  sid,
		ToolCallId: "tc-dest",
		Run:        false,
	}); err != nil {
		t.Fatalf("Approve skip: %v", err)
	}
	done2 := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE)
	var sawSkipped bool
	for _, turn := range done2.GetTurns() {
		if turn.GetRole() == "tool" && turn.GetToolCallId() == "tc-dest" && turn.GetText() == "skipped" {
			sawSkipped = true
		}
	}
	if !sawSkipped {
		t.Fatalf("expected skipped tool turn for tc-dest in %+v", done2.GetTurns())
	}
	if last := done2.GetTurns()[len(done2.GetTurns())-1]; last.GetText() != "Understood, deletion skipped." {
		t.Fatalf("final turn after skip = %+v", last)
	}
}

func TestBackgroundTaskFollowUpWithoutWatcher(t *testing.T) {
	store := openTestDB(t)
	bus := events.New()

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "nebu", Version: "test"}, nil)
	mcp.AddTool(mcpSrv, &mcp.Tool{
		Name:        "launch_job",
		Description: "Starts a background launch task",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
			Text: `{"task":{"id":"task-99","state":"TASK_STATE_RUNNING"}}`,
		}}}, nil, nil
	})

	insts := &fakeInstances{
		byID: map[string]*v1.Instance{
			"inst-1": {
				Id:     "inst-1",
				Name:   "qwen-slot",
				State:  v1.InstanceState_INSTANCE_STATE_READY,
				Params: map[string]string{"n_ctx": "8192"},
				Plan: &v1.MemoryPlan{
					Pools: []*v1.PoolUsage{{PoolId: "gpu0", UsedBytes: 1000, CapacityBytes: 2000}},
				},
			},
		},
		logs: map[string][]string{"inst-1": {"server listening on :8080"}},
	}
	tks := &fakeTasks{byID: map[string]*v1.Task{}}

	gw := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch callIdx {
		case 1:
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"role": "assistant",
						"tool_calls": []any{
							map[string]any{"index": 0, "id": "tc-1", "type": "function", "function": map[string]any{"name": "launch_job", "arguments": `{}`}},
						},
					},
					"finish_reason": "tool_calls",
				}},
			})
			writeSSEDone(w)
		case 2:
			writeSSEChunk(w, map[string]any{
				"id": "c2", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Launch started, waiting on task-99."}, "finish_reason": "stop"}},
			})
			writeSSEDone(w)
		default:
			writeSSEChunk(w, map[string]any{
				"id": "c3", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Instance inst-1 is ready on gpu0!"}, "finish_reason": "stop"}},
			})
			writeSSEDone(w)
		}
	})

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     gw,
		MCP:         mcpSrv,
		Tasks:       tks,
		Instances:   insts,
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 60 * time.Millisecond, // short timeout to verify WAITING_TASK pauses idle eviction!
	})
	runCtx, runCancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		mgr.Run(runCtx)
	}()
	t.Cleanup(func() {
		runCancel()
		mgr.Close()
		<-runDone
	})

	s, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		Prompt: "Launch the model",
		Model:  "qwen3",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sid := s.GetId()

	waitingTask := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_TASK)
	if len(waitingTask.GetFollowingTaskIds()) != 1 || waitingTask.GetFollowingTaskIds()[0] != "task-99" {
		t.Fatalf("following = %v", waitingTask.GetFollowingTaskIds())
	}
	if waitingTask.GetIdleExpiresAt() != nil {
		t.Fatal("idle_expires_at must be nil while WAITING_TASK")
	}

	// Sleep longer than IdleTimeout: WAITING_TASK must NOT be evicted!
	time.Sleep(120 * time.Millisecond)
	stillWaiting, err := mgr.Get(context.Background(), aliceID, sid)
	if err != nil || stillWaiting.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_TASK {
		t.Fatalf("session evicted or changed while WAITING_TASK: (%+v, %v)", stillWaiting, err)
	}

	// Publish task completion on the global bus with NO watcher connected!
	endedTask := &v1.Task{
		Id:     "task-99",
		Title:  "Launch qwen-slot",
		State:  v1.TaskState_TASK_STATE_SUCCEEDED,
		Labels: map[string]string{"instance": "inst-1"},
	}
	tks.mu.Lock()
	tks.byID["task-99"] = endedTask
	tks.mu.Unlock()
	bus.Publish(v1.EventKind_EVENT_KIND_TASK, v1.EventAction_EVENT_ACTION_UPDATED, "task-99", endedTask)

	// Wait for Morpheus to automatically ingest the outcome and produce its follow-up answer.
	deadline := time.Now().Add(5 * time.Second)
	var final *v1.MorpheusSession
	for time.Now().Before(deadline) {
		cur, err := mgr.Get(context.Background(), aliceID, sid)
		if err == nil && len(cur.GetTurns()) >= 6 && cur.GetState() == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE {
			final = cur
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if final == nil {
		cur, _ := mgr.Get(context.Background(), aliceID, sid)
		t.Fatalf("background task follow-up did not complete; session = %+v", cur)
	}
	// Check the task note turn has TaskState set and includes instance outcome JSON.
	taskTurn := final.GetTurns()[4]
	if taskTurn.GetRole() != "user" || taskTurn.GetTaskState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("task turn = %+v", taskTurn)
	}
	if !strings.HasPrefix(taskTurn.GetText(), "Launch qwen-slot succeeded\n") || !strings.Contains(taskTurn.GetText(), `"instance":"inst-1"`) || !strings.Contains(taskTurn.GetText(), "server listening on :8080") {
		t.Fatalf("task turn text = %q", taskTurn.GetText())
	}
	if final.GetTurns()[5].GetText() != "Instance inst-1 is ready on gpu0!" {
		t.Fatalf("follow-up assistant turn = %+v", final.GetTurns()[5])
	}
}

func TestIdleTimerPauseDuringRunningAndEvictionPreservesDB(t *testing.T) {
	store := openTestDB(t)
	bus := events.New()
	sub := bus.Subscribe(context.Background(), []v1.EventKind{v1.EventKind_EVENT_KIND_MORPHEUS_SESSION})

	gw := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int) {
		// Sleep longer than IdleTimeout while RUNNING to prove RUNNING pauses idle timer.
		time.Sleep(130 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeSSEChunk(w, map[string]any{
			"id": "c1", "model": "qwen3",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Slow reply done."}, "finish_reason": "stop"}},
		})
		writeSSEDone(w)
	})

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     gw,
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 60 * time.Millisecond,
	})
	t.Cleanup(mgr.Close)

	s, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		Prompt: "Long running prompt",
		Model:  "qwen3",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sid := s.GetId()

	// Watch the session so we observe the Closed=true notification upon idle eviction.
	closedCh := make(chan bool, 1)
	go func() {
		_ = mgr.Watch(context.Background(), aliceID, sid, func(ev *v1.MorpheusEvent) error {
			if ev.GetClosed() {
				closedCh <- true
			}
			return nil
		})
	}()

	// Generation finishes after ~130ms (more than 2x IdleTimeout) and is persisted cleanly.
	// Then after ~60ms idle, it gets evicted with Closed=true and EVENT_ACTION_DELETED.
	select {
	case <-closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("watcher did not receive Closed=true on idle eviction")
	}

	// Verify global bus emitted EVENT_ACTION_DELETED with State=CLOSED and Owner=alice.
	var sawDeleted bool
	deadline := time.Now().Add(2 * time.Second)
	for !sawDeleted && time.Now().Before(deadline) {
		select {
		case ev := <-sub.Events():
			if ev.GetId() == sid && ev.GetAction() == v1.EventAction_EVENT_ACTION_DELETED && ev.GetMorpheusSession().GetState() == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED && ev.GetMorpheusSession().GetOwner() == morpheus.OwnerKey(aliceID) {
				sawDeleted = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !sawDeleted {
		t.Fatal("expected EVENT_KIND_MORPHEUS_SESSION DELETED event on idle eviction")
	}

	// Session is no longer live, but complete history remains in SQLite.
	if len(mgr.Snapshot()) != 0 {
		t.Fatalf("expected empty live snapshot after eviction, got %d", len(mgr.Snapshot()))
	}
	persisted, err := mgr.Get(context.Background(), aliceID, sid)
	if err != nil {
		t.Fatalf("Get persisted after eviction: %v", err)
	}
	if persisted.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED || len(persisted.GetTurns()) != 2 || persisted.GetTurns()[1].GetText() != "Slow reply done." {
		t.Fatalf("persisted after eviction = %+v", persisted)
	}
}

func TestStopRetryRenameDeleteAndOwnerIsolation(t *testing.T) {
	store := openTestDB(t)
	bus := events.New()

	blockFirst := make(chan struct{})
	gw := newFakeGateway(t, func(w http.ResponseWriter, r *http.Request, body map[string]any, callIdx int) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		switch callIdx {
		case 1:
			writeSSEChunk(w, map[string]any{
				"id": "c1", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "partial"}}},
			})
			select {
			case <-r.Context().Done():
				return
			case <-blockFirst:
			}
		case 2:
			writeSSEChunk(w, map[string]any{
				"id": "c2", "model": "qwen3",
				"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Regenerated answer."}, "finish_reason": "stop"}},
			})
			writeSSEDone(w)
		}
	})
	t.Cleanup(func() { close(blockFirst) })

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     gw,
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 5 * time.Minute,
	})
	t.Cleanup(mgr.Close)

	s, err := mgr.Send(context.Background(), aliceID, &v1.SendMorpheusMessageRequest{
		Prompt: "Start streaming",
		Model:  "qwen3",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	sid := s.GetId()

	// Wait for partial draft to arrive, then Stop.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := mgr.Get(context.Background(), aliceID, sid)
		if cur.GetDraftText() == "partial" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Bob cannot access, stop, rename, close, retry, watch, or delete Alice's session.
	if _, err := mgr.Get(context.Background(), bobID, sid); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob Get = %v, want ErrNotFound", err)
	}
	if err := mgr.Stop(context.Background(), bobID, sid); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob Stop = %v, want ErrNotFound", err)
	}
	if _, err := mgr.Rename(context.Background(), bobID, sid, "nope"); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob Rename = %v, want ErrNotFound", err)
	}
	if err := mgr.CloseLive(context.Background(), bobID, sid); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob CloseLive = %v, want ErrNotFound", err)
	}
	if err := mgr.Delete(context.Background(), bobID, sid); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob Delete = %v, want ErrNotFound", err)
	}
	if err := mgr.Watch(context.Background(), bobID, sid, func(*v1.MorpheusEvent) error { return nil }); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("bob Watch = %v, want ErrNotFound", err)
	}
	bobList, _, err := mgr.List(context.Background(), bobID, &v1.ListMorpheusSessionsRequest{})
	if err != nil || len(bobList) != 0 {
		t.Fatalf("bob List = (%v, %v), want empty", bobList, err)
	}

	// Alice stops the in-flight generation cleanly without closing the session.
	if err := mgr.Stop(context.Background(), aliceID, sid); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	stopped, err := mgr.Get(context.Background(), aliceID, sid)
	if err != nil || stopped.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE {
		t.Fatalf("after Stop = (%+v, %v)", stopped, err)
	}
	if len(stopped.GetTurns()) != 2 || stopped.GetTurns()[1].GetStop() != "cancelled" {
		t.Fatalf("cancelled turn = %+v", stopped.GetTurns())
	}

	// Retry rewinds the cancelled assistant turn and generates a fresh answer.
	if _, err := mgr.Retry(context.Background(), aliceID, &v1.RetryMorpheusTurnRequest{
		SessionId: sid,
		Model:     "qwen3",
	}); err != nil {
		t.Fatalf("Retry: %v", err)
	}
	retried := waitForState(t, mgr, aliceID, sid, v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE)
	if len(retried.GetTurns()) != 2 || retried.GetTurns()[1].GetText() != "Regenerated answer." {
		t.Fatalf("retried turns = %+v", retried.GetTurns())
	}

	// Rename updates title on live session and DB.
	renamed, err := mgr.Rename(context.Background(), aliceID, sid, "Custom Title")
	if err != nil || renamed.GetTitle() != "Custom Title" {
		t.Fatalf("Rename = (%+v, %v)", renamed, err)
	}
	aliceList, _, err := mgr.List(context.Background(), aliceID, &v1.ListMorpheusSessionsRequest{LiveOnly: true, Query: "custom"})
	if err != nil || len(aliceList) != 1 || aliceList[0].GetId() != sid {
		t.Fatalf("alice List live_only = (%v, %v)", aliceList, err)
	}

	// Delete removes live session and DB history permanently.
	if err := mgr.Delete(context.Background(), aliceID, sid); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := mgr.Get(context.Background(), aliceID, sid); !errors.Is(err, morpheus.ErrNotFound) {
		t.Fatalf("Get after Delete = %v, want ErrNotFound", err)
	}
}
