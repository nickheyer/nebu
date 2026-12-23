package services

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/flowcontrol"
	"github.com/lotekrelay/nebu/pkg/health"
	"github.com/lotekrelay/nebu/pkg/metrics"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	blobstore "github.com/lotekrelay/nebu/pkg/store"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type chatTestEnv struct {
	db      *db.DB
	bus     *events.Bus
	gw      *gateway.Gateway
	chats   *chats.Manager
	svc     *ChatService
	guard   *auth.Guard
	aliceID string
	bobID   string
	aliceH  http.Header
	bobH    http.Header
	daemonH http.Header
}

func newChatTestEnv(t *testing.T) *chatTestEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	blobs, err := blobstore.Open(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokens := auth.NewTokens(store, log)
	users := auth.NewUsers(store, log, tokens)
	sessions, err := auth.OpenSessions(filepath.Join(dir, "k"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	sessions.Validate(users.Valid)
	guard := auth.NewGuard("daemon-token", sessions, tokens)

	daemon := auth.Identity{Provider: auth.ProviderDaemon, Role: v1.Role_ROLE_ADMIN, Scopes: auth.RoleScopes(v1.Role_ROLE_ADMIN)}
	adminUser, err := users.Create(ctx, daemon, "admin", "admin-pass-123", v1.Role_ROLE_ADMIN)
	if err != nil {
		t.Fatal(err)
	}
	_ = adminUser
	aliceUser, err := users.Create(ctx, daemon, "alice", "alice-pass-123", v1.Role_ROLE_OPERATOR)
	if err != nil {
		t.Fatal(err)
	}
	bobUser, err := users.Create(ctx, daemon, "bob", "bob-pass-1234", v1.Role_ROLE_OPERATOR)
	if err != nil {
		t.Fatal(err)
	}
	aliceCookie, err := sessions.Cookie(auth.Session{Subject: aliceUser.GetId(), Name: "alice", Provider: auth.ProviderLocal, Role: v1.Role_ROLE_OPERATOR, Issued: time.Now(), Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	bobCookie, err := sessions.Cookie(auth.Session{Subject: bobUser.GetId(), Name: "bob", Provider: auth.ProviderLocal, Role: v1.Role_ROLE_OPERATOR, Issued: time.Now(), Expires: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := pools.New(ctx, pools.Options{DB: store, Events: bus, NodeID: "n1", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	mgr.Store().MarkSynced()
	tp, shutdown, err := telemetry.Setup(ctx, telemetry.Config{ServiceName: "chat-svc-test", SampleRatio: 1})
	if err != nil {
		t.Fatal(err)
	}
	mreg, err := metrics.New(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	gw, err := gateway.New(gateway.Deps{
		Pools: mgr, Resolver: mgr, Manager: mgr, Store: mgr.Store(), Sampler: mgr.Sampler(), DB: store, Events: bus, Guard: guard,
		Tools: tools.New(log, bus), Runtimes: openAIRuntimes{}, Instances: plainInstances{},
		Metrics: mreg, Telemetry: tp, Health: health.NewRegistry(), Logger: log,
		Config: gateway.Config{
			Policy: &v1.Policy{}, OutputTokens: 64,
			Flow:  flowcontrol.Config{QueueCapacity: 16, QueueTimeout: 2 * time.Second, SheddableBelow: -1, Tick: 10 * time.Millisecond},
			Retry: gateway.Retry{Shed: time.Second, Unavailable: time.Second}, TraceRetention: time.Hour, TraceRing: 32,
			Version: "test", Interval: 50 * time.Millisecond,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		mgr.Close()
		_ = shutdown(context.Background())
		_ = store.Close()
	})

	cm := &chats.Manager{DB: store, Blobs: blobs, Log: log}
	svc := NewChatService(cm, guard, gw, gw.Traces())
	return &chatTestEnv{
		db:      store,
		bus:     bus,
		gw:      gw,
		chats:   cm,
		svc:     svc,
		guard:   guard,
		aliceID: aliceUser.GetId(),
		bobID:   bobUser.GetId(),
		aliceH:  http.Header{"Cookie": {aliceCookie.String()}},
		bobH:    http.Header{"Cookie": {bobCookie.String()}},
		daemonH: http.Header{"Authorization": {"Bearer daemon-token"}},
	}
}

func reqWith[T any](msg *T, h http.Header) *connect.Request[T] {
	r := connect.NewRequest(msg)
	for k, v := range h {
		r.Header()[k] = slices.Clone(v)
	}
	return r
}

func seedTrace(t *testing.T, d *db.DB, owner, id string) {
	t.Helper()
	tr := &v1.Trace{Id: id, Owner: owner, Route: "chat", StartedAt: timestamppb.Now(), Status: http.StatusOK}
	if err := d.PutTrace(context.Background(), owner, tr); err != nil {
		t.Fatal(err)
	}
}

func hasTrace(t *testing.T, gw *gateway.Gateway, id string) bool {
	t.Helper()
	_, ok, err := gw.Traces().Get(context.Background(), gateway.Viewer{All: true}, id)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestChatServiceDeleteConversationPurgesTracesAndExtras(t *testing.T) {
	e := newChatTestEnv(t)
	ctx := context.Background()
	sub := e.bus.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_TRACE})

	seedTrace(t, e.db, e.aliceID, "tr-a1")
	seedTrace(t, e.db, e.aliceID, "tr-a2")
	seedTrace(t, e.db, e.aliceID, "tr-extra")
	seedTrace(t, e.db, e.aliceID, "tr-keep")
	seedTrace(t, e.db, e.bobID, "tr-bob")

	conv := &v1.Conversation{
		Id: "conv-1",
		Turns: []*v1.ChatTurn{
			{Id: "u1", Role: "user", Text: "hello"},
			{Id: "a1", Role: "assistant", Text: "world", TraceId: "tr-a1"},
			{Id: "a2", Role: "assistant", Text: "again", TraceId: "tr-a2"},
		},
	}
	if _, err := e.svc.PutConversation(ctx, reqWith(&v1.PutConversationRequest{Conversation: conv}, e.aliceH)); err != nil {
		t.Fatal(err)
	}

	// Delete conversation with delete_traces=true and extra_trace_ids (including bob's trace which must NOT be deleted).
	_, err := e.svc.DeleteConversation(ctx, reqWith(&v1.DeleteConversationRequest{
		Id:            "conv-1",
		DeleteTraces:  true,
		ExtraTraceIds: []string{"tr-extra", "tr-bob"},
	}, e.aliceH))
	if err != nil {
		t.Fatal(err)
	}

	for _, gone := range []string{"tr-a1", "tr-a2", "tr-extra"} {
		if hasTrace(t, e.gw, gone) {
			t.Fatalf("trace %s still present after DeleteConversation(delete_traces=true)", gone)
		}
	}
	for _, kept := range []string{"tr-keep", "tr-bob"} {
		if !hasTrace(t, e.gw, kept) {
			t.Fatalf("trace %s was unexpectedly deleted", kept)
		}
	}

	// Verify live DELETED events were emitted for alice's deleted traces with alice as owner.
	deleted := map[string]string{}
	deadline := time.After(2 * time.Second)
	for len(deleted) < 3 {
		select {
		case ev := <-sub.Events():
			if ev.GetAction() == v1.EventAction_EVENT_ACTION_DELETED {
				deleted[ev.GetId()] = ev.GetTrace().GetOwner()
			}
		case <-deadline:
			t.Fatalf("timed out waiting for delete events, got %v", deleted)
		}
	}
	for _, id := range []string{"tr-a1", "tr-a2", "tr-extra"} {
		if deleted[id] != e.aliceID {
			t.Fatalf("delete event for %s had owner %q, want %q", id, deleted[id], e.aliceID)
		}
	}
}

func TestChatServiceDeleteTurnAndDeleteChatTraces(t *testing.T) {
	e := newChatTestEnv(t)
	ctx := context.Background()

	seedTrace(t, e.db, e.aliceID, "tr-turn-1")
	seedTrace(t, e.db, e.aliceID, "tr-tool-1")
	seedTrace(t, e.db, e.aliceID, "tr-turn-2")
	seedTrace(t, e.db, e.aliceID, "tr-mid-session")
	seedTrace(t, e.db, e.bobID, "tr-bob-only")

	conv := &v1.Conversation{
		Id: "conv-2",
		Turns: []*v1.ChatTurn{
			{Id: "u1", Role: "user", Text: "run tool"},
			{Id: "a1", Role: "assistant", TraceId: "tr-turn-1", ToolCalls: []*v1.TraceToolCall{{Id: "c1", Name: "echo"}}},
			{Id: "t1", Role: "tool", Text: "ok", ToolCallId: "c1", TraceId: "tr-tool-1"},
			{Id: "a2", Role: "assistant", Text: "done", TraceId: "tr-turn-2"},
		},
	}
	if _, err := e.svc.PutConversation(ctx, reqWith(&v1.PutConversationRequest{Conversation: conv}, e.aliceH)); err != nil {
		t.Fatal(err)
	}

	// DeleteTurn with delete_traces=true purges a1 and its tool turn t1 traces, keeping a2's trace.
	resp, err := e.svc.DeleteTurn(ctx, reqWith(&v1.DeleteTurnRequest{
		Id:           "conv-2",
		TurnId:       "a1",
		DeleteTraces: true,
	}, e.aliceH))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.GetConversation().GetTurns()) != 2 {
		t.Fatalf("turns left = %d, want 2", len(resp.Msg.GetConversation().GetTurns()))
	}
	if hasTrace(t, e.gw, "tr-turn-1") || hasTrace(t, e.gw, "tr-tool-1") {
		t.Fatal("deleted turn traces still exist")
	}
	if !hasTrace(t, e.gw, "tr-turn-2") {
		t.Fatal("kept turn trace was deleted")
	}

	// DeleteConversation with delete_traces=false preserves tr-turn-2.
	if _, err := e.svc.DeleteConversation(ctx, reqWith(&v1.DeleteConversationRequest{
		Id:           "conv-2",
		DeleteTraces: false,
	}, e.aliceH)); err != nil {
		t.Fatal(err)
	}
	if !hasTrace(t, e.gw, "tr-turn-2") {
		t.Fatal("delete_traces=false deleted tr-turn-2")
	}

	// DeleteChatTraces purges alice's traces and ignores bob's trace.
	if _, err := e.svc.DeleteChatTraces(ctx, reqWith(&v1.DeleteChatTracesRequest{
		Ids: []string{"tr-turn-2", "tr-mid-session", "tr-bob-only"},
	}, e.aliceH)); err != nil {
		t.Fatal(err)
	}
	if hasTrace(t, e.gw, "tr-turn-2") || hasTrace(t, e.gw, "tr-mid-session") {
		t.Fatal("DeleteChatTraces did not remove alice's traces")
	}
	if !hasTrace(t, e.gw, "tr-bob-only") {
		t.Fatal("alice deleted bob's trace via DeleteChatTraces")
	}

	// Backward-compatible NewChatService without traces handles DeleteChatTraces as a no-op.
	noTraces := NewChatService(e.chats, e.guard, e.gw)
	if _, err := noTraces.DeleteChatTraces(ctx, reqWith(&v1.DeleteChatTracesRequest{Ids: []string{"tr-bob-only"}}, e.bobH)); err != nil {
		t.Fatalf("no-traces DeleteChatTraces failed: %v", err)
	}
	if !hasTrace(t, e.gw, "tr-bob-only") {
		t.Fatal("no-traces DeleteChatTraces should be a no-op")
	}
}
