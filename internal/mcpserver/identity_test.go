package mcpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/morpheus"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/internal/voices"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/flowcontrol"
	"github.com/lotekrelay/nebu/pkg/health"
	"github.com/lotekrelay/nebu/pkg/metrics"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	blobstore "github.com/lotekrelay/nebu/pkg/store"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"github.com/prometheus/client_golang/prometheus"
)

func TestInProcessIdentityScopingWithAuthEnabled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	log := slog.New(slog.DiscardHandler)
	mgr, err := pools.New(ctx, pools.Options{DB: store, Events: bus, NodeID: "n1", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	mgr.Store().MarkSynced()
	tp, shutdown, err := telemetry.Setup(ctx, telemetry.Config{ServiceName: "mcp-id-test", SampleRatio: 1})
	if err != nil {
		t.Fatal(err)
	}
	mreg, err := metrics.New(prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	// Auth is ON: no HTTP headers are sent over the in-memory MCP transport.
	guard := auth.NewGuard("daemon-secret-token", nil, nil)
	blobs, err := blobstore.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	kept := &voices.Manager{DB: store, Blobs: blobs, Log: log}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: {\"id\":\"cmpl-1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello from upstream\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	t.Cleanup(upstream.Close)
	addr, err := datalayer.ParseAddress(strings.TrimPrefix(upstream.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	gw, err := gateway.New(gateway.Deps{
		Voices: kept,
		Pools:  mgr, Resolver: mgr, Manager: mgr, Store: mgr.Store(), Sampler: mgr.Sampler(), DB: store, Events: bus, Guard: guard,
		Tools: tools.New(log, bus), Runtimes: openAI{}, Instances: noInstances{},
		Metrics: mreg, Telemetry: tp, Health: health.NewRegistry(), Logger: log,
		Config: gateway.Config{
			Policy: &v1.Policy{}, OutputTokens: 64,
			Flow:  flowcontrol.Config{QueueCapacity: 16, QueueTimeout: time.Second, SheddableBelow: -1, Tick: 10 * time.Millisecond},
			Retry: gateway.Retry{Shed: time.Second, Unavailable: time.Second}, TraceRetention: time.Hour, TraceRing: 16,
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
	kept.Speech = gw.VoicesSpeech()

	ownerRef := pools.OwnerRef{Kind: pools.OwnerInstance, ID: "chat-1"}
	mem := pools.Membership{Model: pools.ModelKey{SourceID: "hf", Repo: "org/chat", Group: "default"}, Runtime: "vllm", Protocol: datalayer.AppProtocolHTTP, Concurrency: 4, Metrics: &v1.MetricNames{HealthPath: "/health"}}
	if err := mgr.Publish(ctx, ownerRef, mem, []pools.Published{{InstanceID: "chat-1", NodeID: "n1", Address: addr, Ready: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.NameRoute(ctx, ownerRef, "chat-model", pools.RouteSpec{ServedName: "chat-served"}); err != nil {
		t.Fatal(err)
	}

	server := New(Deps{Pools: mgr, Gateway: gw, Guard: guard, Events: bus, Voices: kept, Version: "test", Log: log})

	alice := auth.Identity{Subject: "alice", Provider: auth.ProviderLocal, Name: "Alice", Role: v1.Role_ROLE_OPERATOR, Scopes: auth.RoleScopes(v1.Role_ROLE_OPERATOR)}
	bob := auth.Identity{Subject: "bob", Provider: auth.ProviderLocal, Name: "Bob", Role: v1.Role_ROLE_OPERATOR, Scopes: auth.RoleScopes(v1.Role_ROLE_OPERATOR)}

	aliceCS, closeAlice, err := ConnectInMemory(ctx, server, alice)
	if err != nil {
		t.Fatal(err)
	}
	bobCS, closeBob, err := ConnectInMemory(ctx, server, bob)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		closeAlice()
		closeBob()
		cancel()
		<-done
		mgr.Close()
		shutdown(context.Background())
		store.Close()
	})

	// Alice can call chat through gateway with auth enabled and no HTTP headers; trace is recorded under Alice.
	chatOut := call(t, aliceCS, "chat", map[string]any{"model": "chat-model", "prompt": "hi"}, "")
	if chatOut["reply"] != "hello from upstream" {
		t.Fatalf("alice chat reply = %v", chatOut)
	}
	// Verify Alice sees her own trace, while Bob does not see Alice's trace.
	aliceTraces := call(t, aliceCS, "list_traces", map[string]any{}, "")
	tracesList, _ := aliceTraces["traces"].([]any)
	if len(tracesList) != 1 {
		t.Fatalf("alice list_traces = %v, want 1 trace", aliceTraces)
	}
	traceID := tracesList[0].(map[string]any)["id"].(string)
	if got := call(t, aliceCS, "get_trace", map[string]any{"id": traceID}, ""); got["trace"].(map[string]any)["id"] != traceID {
		t.Fatalf("alice get_trace = %v", got)
	}
	bobTraces := call(t, bobCS, "list_traces", map[string]any{}, "")
	if list, _ := bobTraces["traces"].([]any); len(list) != 0 {
		t.Fatalf("bob should not see alice's traces, got %v", bobTraces)
	}
	call(t, bobCS, "get_trace", map[string]any{"id": traceID}, "no trace")

	// Verify voices are also isolated per in-process identity.
	sample := base64.StdEncoding.EncodeToString(tone(1))
	call(t, aliceCS, "create_voice", map[string]any{"name": "alice-only", "sample": sample, "transcript": "hello"}, "")
	aliceVoices := call(t, aliceCS, "list_voices", map[string]any{}, "")
	if list, _ := aliceVoices["voices"].([]any); len(list) != 1 {
		t.Fatalf("alice voices = %v, want 1", aliceVoices)
	}
	bobVoices := call(t, bobCS, "list_voices", map[string]any{}, "")
	if list, _ := bobVoices["voices"].([]any); len(list) != 0 {
		t.Fatalf("bob should not see alice's unshared voice, got %v", bobVoices)
	}

	// Verify tool annotations are visible over ConnectInMemory.
	listed, err := aliceCS.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	var sawRO, sawDestructive bool
	for _, tl := range listed.Tools {
		if tl.Name == "list_routes" && tl.Annotations != nil && tl.Annotations.ReadOnlyHint {
			sawRO = true
		}
		if tl.Name == "delete_route" && tl.Annotations != nil && tl.Annotations.DestructiveHint != nil && *tl.Annotations.DestructiveHint {
			sawDestructive = true
		}
	}
	if !sawRO || !sawDestructive {
		t.Fatalf("tool annotations missing: ro=%v destructive=%v", sawRO, sawDestructive)
	}
	if Instructions() == "" {
		t.Fatal("Instructions() returned empty string")
	}

	// End-to-end check: morpheus.Manager connecting to a real mcpserver.New(deps) with auth enabled
	// receives instructions.md and executes read-only tools as Alice without HTTP headers.
	morpheusGW := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		msgs, _ := body["messages"].([]any)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if len(msgs) <= 2 {
			w.Write([]byte("data: {\"id\":\"m1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-lr\",\"type\":\"function\",\"function\":{\"name\":\"list_routes\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n"))
			w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Write([]byte("data: {\"id\":\"m2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Found chat-model route.\"},\"finish_reason\":\"stop\"}]}\n\n"))
		w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(morpheusGW.Close)
	mm := morpheus.New(morpheus.Deps{
		DB:          store,
		Events:      bus,
		Gateway:     testMorpheusGW{srv: morpheusGW},
		MCP:         server,
		Log:         log,
		IdleTimeout: time.Minute,
	})
	t.Cleanup(mm.Close)
	ms, err := mm.Send(ctx, alice, &v1.SendMorpheusMessageRequest{Prompt: "What routes are ready?", Model: "chat-model"})
	if err != nil {
		t.Fatalf("morpheus Send: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := mm.Get(ctx, alice, ms.GetId())
		if err == nil && cur.GetState() == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE {
			var sawRouteTool bool
			for _, turn := range cur.GetTurns() {
				if turn.GetRole() == "tool" && strings.Contains(turn.GetText(), "chat-model") {
					sawRouteTool = true
				}
			}
			if !sawRouteTool {
				t.Fatalf("expected list_routes tool turn naming chat-model, turns=%+v", cur.GetTurns())
			}
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("morpheus real-mcpserver end-to-end session did not finish")
}

type testMorpheusGW struct{ srv *httptest.Server }

func (g testMorpheusGW) LocalBase() string                                    { return g.srv.URL }
func (g testMorpheusGW) ClientForIdentity(string, auth.Identity) *http.Client { return g.srv.Client() }

func TestInProcessIdentitySignMiddleware(t *testing.T) {
	ctx := WithIdentity(context.Background(), auth.Identity{Subject: "u1", Provider: auth.ProviderLocal})
	id, ok := IdentityFrom(ctx)
	if !ok || id.Subject != "u1" || id.Provider != auth.ProviderLocal {
		t.Fatalf("IdentityFrom = (%+v, %v)", id, ok)
	}
	if _, ok := IdentityFrom(context.Background()); ok {
		t.Fatal("expected IdentityFrom false on plain context")
	}
	// Verify signing helper resolves owner cleanly.
	var creds *auth.Credentials
	signed := creds.Sign(ctx, auth.CredentialOwner(id))
	if got := auth.SignedFor(signed); got != "u1" {
		t.Fatalf("SignedFor = %q, want u1", got)
	}
	// Verify JSON marshaling of annotations works as expected.
	raw, _ := json.Marshal(id)
	if len(raw) == 0 {
		t.Fatal("empty json")
	}
}
