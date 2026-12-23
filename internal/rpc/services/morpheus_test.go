package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/morpheus"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/proto/nebu/v1/nebuv1connect"
)

type stubMorpheusGateway struct {
	srv *httptest.Server
}

func (s *stubMorpheusGateway) LocalBase() string                                      { return s.srv.URL }
func (s *stubMorpheusGateway) ClientForIdentity(string, auth.Identity) *http.Client   { return s.srv.Client() }

func TestMorpheusServiceRPC(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		raw, _ := json.Marshal(map[string]any{
			"id": "c1", "model": "qwen3",
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "Hello via RPC!"}, "finish_reason": "stop"}},
		})
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
	}))
	t.Cleanup(gwSrv.Close)

	mgr := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      events.New(),
		Gateway:     &stubMorpheusGateway{srv: gwSrv},
		Log:         slog.New(slog.DiscardHandler),
		IdleTimeout: 5 * time.Minute,
	})
	t.Cleanup(mgr.Close)

	guard := auth.NewGuard("", nil, nil)
	svc := NewMorpheusService(mgr, guard)
	path, handler := nebuv1connect.NewMorpheusServiceHandler(svc)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	rpcSrv := httptest.NewServer(mux)
	t.Cleanup(rpcSrv.Close)

	client := nebuv1connect.NewMorpheusServiceClient(rpcSrv.Client(), rpcSrv.URL)
	ctx := context.Background()

	// Send creates a session and starts streaming.
	sendResp, err := client.SendMorpheusMessage(ctx, connect.NewRequest(&v1.SendMorpheusMessageRequest{
		Prompt: "Hello Morpheus",
		Model:  "qwen3",
	}))
	if err != nil {
		t.Fatalf("SendMorpheusMessage: %v", err)
	}
	sid := sendResp.Msg.GetSession().GetId()
	if sid == "" {
		t.Fatal("expected non-empty session id")
	}

	// Watch streams until IDLE.
	watchCtx, watchCancel := context.WithTimeout(ctx, 5*time.Second)
	defer watchCancel()
	stream, err := client.WatchMorpheusSession(watchCtx, connect.NewRequest(&v1.WatchMorpheusSessionRequest{Id: sid}))
	if err != nil {
		t.Fatalf("WatchMorpheusSession: %v", err)
	}
	var gotIdle bool
	for stream.Receive() {
		ev := stream.Msg().GetEvent()
		if ev.GetSession().GetState() == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE {
			gotIdle = true
			break
		}
	}
	watchCancel()
	_ = stream.Close()
	if !gotIdle {
		t.Fatalf("WatchMorpheusSession did not reach IDLE (err=%v)", stream.Err())
	}

	// Get returns full turns.
	getResp, err := client.GetMorpheusSession(ctx, connect.NewRequest(&v1.GetMorpheusSessionRequest{Id: sid}))
	if err != nil {
		t.Fatalf("GetMorpheusSession: %v", err)
	}
	if len(getResp.Msg.GetSession().GetTurns()) != 2 || getResp.Msg.GetSession().GetTurns()[1].GetText() != "Hello via RPC!" {
		t.Fatalf("GetMorpheusSession turns = %+v", getResp.Msg.GetSession().GetTurns())
	}

	// Rename + List.
	renResp, err := client.RenameMorpheusSession(ctx, connect.NewRequest(&v1.RenameMorpheusSessionRequest{Id: sid, Title: "RPC Smoke"}))
	if err != nil || renResp.Msg.GetSession().GetTitle() != "RPC Smoke" {
		t.Fatalf("RenameMorpheusSession = (%+v, %v)", renResp, err)
	}
	listResp, err := client.ListMorpheusSessions(ctx, connect.NewRequest(&v1.ListMorpheusSessionsRequest{Query: "smoke", LiveOnly: true}))
	if err != nil || len(listResp.Msg.GetSessions()) != 1 || listResp.Msg.GetSessions()[0].GetId() != sid {
		t.Fatalf("ListMorpheusSessions = (%+v, %v)", listResp, err)
	}

	// Retry, Stop, Close, Delete.
	if _, err := client.RetryMorpheusTurn(ctx, connect.NewRequest(&v1.RetryMorpheusTurnRequest{SessionId: sid, Model: "qwen3"})); err != nil {
		t.Fatalf("RetryMorpheusTurn: %v", err)
	}
	if _, err := client.StopMorpheusSession(ctx, connect.NewRequest(&v1.StopMorpheusSessionRequest{Id: sid})); err != nil {
		t.Fatalf("StopMorpheusSession: %v", err)
	}
	if _, err := client.CloseMorpheusSession(ctx, connect.NewRequest(&v1.CloseMorpheusSessionRequest{Id: sid})); err != nil {
		t.Fatalf("CloseMorpheusSession: %v", err)
	}
	closedGet, err := client.GetMorpheusSession(ctx, connect.NewRequest(&v1.GetMorpheusSessionRequest{Id: sid}))
	if err != nil || closedGet.Msg.GetSession().GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED {
		t.Fatalf("Get after Close = (%+v, %v)", closedGet, err)
	}
	if _, err := client.DeleteMorpheusSession(ctx, connect.NewRequest(&v1.DeleteMorpheusSessionRequest{Id: sid})); err != nil {
		t.Fatalf("DeleteMorpheusSession: %v", err)
	}

	// Error code mapping checks.
	if _, err := client.GetMorpheusSession(ctx, connect.NewRequest(&v1.GetMorpheusSessionRequest{Id: sid})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Get deleted code = %v, want CodeNotFound", connect.CodeOf(err))
	}
	if _, err := client.SendMorpheusMessage(ctx, connect.NewRequest(&v1.SendMorpheusMessageRequest{Prompt: "", Model: "qwen3"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Send empty prompt code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	if _, err := client.ApproveMorpheusToolCall(ctx, connect.NewRequest(&v1.ApproveMorpheusToolCallRequest{SessionId: "missing", ToolCallId: "tc1"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("Approve missing session code = %v, want CodeNotFound", connect.CodeOf(err))
	}
}
