package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A trace store refusing the first writes of every trace
type flakyStore struct {
	mu      sync.Mutex
	refuse  int
	tries   map[string]int
	written map[string]*v1.Trace
}

func (s *flakyStore) PutTrace(_ context.Context, owner string, t *v1.Trace) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tries[t.GetId()]++
	if s.tries[t.GetId()] <= s.refuse {
		return errors.New("database is locked")
	}
	s.written[t.GetId()] = t
	return nil
}

func (s *flakyStore) PruneTraces(context.Context, time.Time) (int64, error) { return 0, nil }

func (s *flakyStore) DeleteTraces(_ context.Context, owner string, anyOwner bool, ids []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted []string
	for _, id := range ids {
		tr, ok := s.written[id]
		if !ok {
			continue
		}
		if anyOwner || tr.GetOwner() == owner {
			delete(s.written, id)
			deleted = append(deleted, id)
		}
	}
	return deleted, nil
}

func (s *flakyStore) ListTraces(context.Context, db.TraceQuery) ([]*v1.Trace, error) {
	return nil, nil
}

func (s *flakyStore) GetTrace(context.Context, string, bool, string) (*v1.Trace, error) {
	return nil, db.ErrNotFound
}

func (s *flakyStore) attempts(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tries[id]
}

func (s *flakyStore) stored(id string) *v1.Trace {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written[id]
}

// A refused trace write is retried until the store takes it, while running and while draining
func TestRecorderRetriesRefusedWrites(t *testing.T) {
	store := &flakyStore{refuse: 3, tries: map[string]int{}, written: map[string]*v1.Trace{}}
	rec := newRecorder(store, events.New(), slog.New(slog.DiscardHandler), SystemClock, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.run(ctx, time.Hour)
	}()
	running := &v1.Trace{Id: "running", StartedAt: timestamppb.Now()}
	slot := rec.start(running, "alice")
	rec.finish(running, "alice", slot)
	waitFor(t, "the running write to land", func() bool { return store.stored("running") != nil })
	if store.attempts("running") != 4 || store.stored("running").GetOwner() != "alice" {
		t.Fatalf("running trace took %d attempts, stored %v", store.attempts("running"), store.stored("running"))
	}
	cancel()
	<-done
	stopped := &v1.Trace{Id: "stopped", StartedAt: timestamppb.Now()}
	slot = rec.start(stopped, "bob")
	rec.finish(stopped, "bob", slot)
	if store.attempts("stopped") != 4 || store.stored("stopped") == nil {
		t.Fatalf("trace finished after the writer stopped took %d attempts, stored %v", store.attempts("stopped"), store.stored("stopped"))
	}
}

// Every trace finishing while the writer stops reaches the store, queued before the stop or written at once after it
func TestRecorderKeepsTracesFinishingDuringStop(t *testing.T) {
	const finishers, each = 8, 64
	store := &flakyStore{tries: map[string]int{}, written: map[string]*v1.Trace{}}
	rec := newRecorder(store, events.New(), slog.New(slog.DiscardHandler), SystemClock, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.run(ctx, time.Hour)
	}()
	var wg sync.WaitGroup
	for f := range finishers {
		wg.Go(func() {
			for i := range each {
				tr := &v1.Trace{Id: fmt.Sprintf("t%d-%d", f, i), StartedAt: timestamppb.Now()}
				rec.finish(tr, "alice", rec.start(tr, "alice"))
			}
		})
	}
	cancel()
	wg.Wait()
	<-done
	for f := range finishers {
		for i := range each {
			if id := fmt.Sprintf("t%d-%d", f, i); store.stored(id) == nil {
				t.Fatalf("trace %s finished during the stop never reached the store", id)
			}
		}
	}
}

// Summaries carry tool call names and outcomes without their arguments and results
func TestSummaryKeepsBodiesOut(t *testing.T) {
	full := &v1.Trace{Id: "t", Request: "req", UpstreamRequest: "up", Response: "resp", ToolCalls: []*v1.TraceToolCall{
		{Id: "c1", Name: "fake__echo", Arguments: `{"text":"secret"}`, Server: "fake", Result: "echo: secret", TookMs: 3},
		{Id: "c2", Name: "lookup", Arguments: `{"q":"private"}`},
	}}
	s := summary(full)
	if s.GetRequest() != "" || s.GetUpstreamRequest() != "" || s.GetResponse() != "" {
		t.Fatalf("summary carries bodies %v", s)
	}
	if len(s.GetToolCalls()) != 2 || s.GetToolCalls()[0].GetArguments() != "" || s.GetToolCalls()[0].GetResult() != "" || s.GetToolCalls()[1].GetArguments() != "" {
		t.Fatalf("summary carries tool bodies %v", s.GetToolCalls())
	}
	if c := s.GetToolCalls()[0]; c.GetName() != "fake__echo" || c.GetServer() != "fake" || c.GetTookMs() != 3 {
		t.Fatalf("summary lost tool call facts %v", c)
	}
	if full.GetToolCalls()[0].GetArguments() == "" || full.GetRequest() == "" {
		t.Fatal("summary changed the full trace")
	}
}

// Each filter admits a trace matching any value it lists, an empty one admits all, and the filters narrow together
func TestTraceFilterTakesSeveralValues(t *testing.T) {
	chat, embed := v1.TraceKind_TRACE_KIND_CHAT, v1.TraceKind_TRACE_KIND_EMBED
	traces := map[string]*v1.Trace{
		"ok chat":      {Kind: chat, Status: 200, NodeId: "n1", Objective: "fast"},
		"shed chat":    {Kind: chat, Status: 429, NodeId: "n2", EntryNode: "n1"},
		"failed embed": {Kind: embed, Status: 502, NodeId: "n3", Objective: "bulk"},
	}
	cases := []struct {
		name string
		f    TraceFilter
		want []string
	}{
		{"no filter", TraceFilter{}, []string{"failed embed", "ok chat", "shed chat"}},
		{"one kind", TraceFilter{Kinds: []v1.TraceKind{embed}}, []string{"failed embed"}},
		{"two kinds", TraceFilter{Kinds: []v1.TraceKind{chat, embed}}, []string{"failed embed", "ok chat", "shed chat"}},
		{"two status classes", TraceFilter{StatusClasses: []uint32{4, 5}}, []string{"failed embed", "shed chat"}},
		{"a node by answer or entry", TraceFilter{NodeIDs: []string{"n1"}}, []string{"ok chat", "shed chat"}},
		{"two nodes", TraceFilter{NodeIDs: []string{"n2", "n3"}}, []string{"failed embed", "shed chat"}},
		{"two objectives", TraceFilter{Objectives: []string{"fast", "bulk"}}, []string{"failed embed", "ok chat"}},
		{"every filter at once", TraceFilter{Kinds: []v1.TraceKind{chat}, StatusClasses: []uint32{2, 4}, NodeIDs: []string{"n2"}}, []string{"shed chat"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var got []string
			for name, tr := range traces {
				if c.f.admits(tr) {
					got = append(got, name)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Fatalf("admitted %v, want %v", got, c.want)
			}
		})
	}
}

func TestTraceRecordsLlamaCppTimings(t *testing.T) {
	t.Run("non-streaming", func(t *testing.T) {
		h := newHarness(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","model":"llama","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":48,"total_tokens":148},"timings":{"cache_n":64,"prompt_n":36,"prompt_ms":125.5,"prompt_per_second":286.85,"predicted_n":48,"predicted_ms":2413.4,"predicted_per_second":19.89,"draft_n":10,"draft_n_accepted":7}}`)
		}))
		t.Cleanup(upstream.Close)
		h.publish("llama-ns", "llama", "llamacpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "llama"}, upstream.URL)

		r := h.do(http.MethodPost, "/v1/chat/completions", `{"model":"llama-ns","messages":[{"role":"user","content":"hi"}]}`)
		if r.status != http.StatusOK {
			t.Fatalf("status %d: %s", r.status, r.body)
		}
		tr := h.finishedTrace("llama-ns")
		if tr.GetPromptEvalMs() != 125.5 || tr.GetPredictMs() != 2413.4 || tr.GetPromptTokensPerSecond() != 286.85 || tr.GetPredictTokensPerSecond() != 19.89 || tr.GetPromptEvalTokens() != 36 || tr.GetPredictTokens() != 48 {
			t.Fatalf("non-streaming trace timings: eval_ms=%v predict_ms=%v eval_tps=%v predict_tps=%v eval_tok=%d predict_tok=%d",
				tr.GetPromptEvalMs(), tr.GetPredictMs(), tr.GetPromptTokensPerSecond(), tr.GetPredictTokensPerSecond(), tr.GetPromptEvalTokens(), tr.GetPredictTokens())
		}
		if tr.GetCachedTokens() != 64 || tr.GetDraftOffered() != 10 || tr.GetDraftAccepted() != 7 {
			t.Fatalf("cache/draft counters: cached=%d offered=%d accepted=%d", tr.GetCachedTokens(), tr.GetDraftOffered(), tr.GetDraftAccepted())
		}
		// Trace summaries in List preserve runtime timings alongside the full trace.
		listed, _, err := h.g.Traces().List(context.Background(), Viewer{All: true}, TraceFilter{Route: "llama-ns"}, 0, 1)
		if err != nil || len(listed) != 1 || listed[0].GetPromptEvalMs() != 125.5 || listed[0].GetPredictTokensPerSecond() != 19.89 || listed[0].GetPredictTokens() != 48 {
			t.Fatalf("listed summary timings: %v %v", listed, err)
		}
	})

	t.Run("streaming", func(t *testing.T) {
		h := newHarness(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-s\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[],\"usage\":{\"prompt_tokens\":88,\"completion_tokens\":32,\"total_tokens\":120},\"timings\":{\"cache_n\":40,\"prompt_n\":48,\"prompt_ms\":200.0,\"prompt_per_second\":240.0,\"predicted_n\":32,\"predicted_ms\":1600.0,\"predicted_per_second\":20.0,\"draft_n\":6,\"draft_n_accepted\":4}}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(upstream.Close)
		h.publish("llama-stream", "llama", "llamacpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "llama"}, upstream.URL)

		r := h.do(http.MethodPost, "/v1/chat/completions", `{"model":"llama-stream","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)
		if r.status != http.StatusOK || !strings.Contains(string(r.body), "hello") {
			t.Fatalf("status %d: %s", r.status, r.body)
		}
		tr := h.finishedTrace("llama-stream")
		if tr.GetPromptEvalMs() != 200.0 || tr.GetPredictMs() != 1600.0 || tr.GetPromptTokensPerSecond() != 240.0 || tr.GetPredictTokensPerSecond() != 20.0 || tr.GetPromptEvalTokens() != 48 || tr.GetPredictTokens() != 32 {
			t.Fatalf("streaming trace timings: eval_ms=%v predict_ms=%v eval_tps=%v predict_tps=%v eval_tok=%d predict_tok=%d",
				tr.GetPromptEvalMs(), tr.GetPredictMs(), tr.GetPromptTokensPerSecond(), tr.GetPredictTokensPerSecond(), tr.GetPromptEvalTokens(), tr.GetPredictTokens())
		}
	})

	t.Run("translated streaming single round", func(t *testing.T) {
		h := newHarness(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-rs\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"yo\"},\"finish_reason\":null}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-rs\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			io.WriteString(w, "data: {\"id\":\"chatcmpl-rs\",\"object\":\"chat.completion.chunk\",\"model\":\"llama\",\"choices\":[],\"usage\":{\"prompt_tokens\":60,\"completion_tokens\":15,\"total_tokens\":75},\"timings\":{\"cache_n\":20,\"prompt_n\":40,\"prompt_ms\":100.0,\"prompt_per_second\":400.0,\"predicted_n\":15,\"predicted_ms\":500.0,\"predicted_per_second\":30.0}}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(upstream.Close)
		h.publish("llama-resp-stream", "llama", "llamacpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "llama"}, upstream.URL)

		r := h.do(http.MethodPost, "/v1/responses", `{"model":"llama-resp-stream","stream":true,"input":"hi"}`)
		if r.status != http.StatusOK || !strings.Contains(string(r.body), "yo") {
			t.Fatalf("status %d: %s", r.status, r.body)
		}
		tr := h.finishedTrace("llama-resp-stream")
		if tr.GetPromptEvalMs() != 100.0 || tr.GetPredictMs() != 500.0 || tr.GetPromptTokensPerSecond() != 400.0 || tr.GetPredictTokensPerSecond() != 30.0 || tr.GetPromptEvalTokens() != 40 || tr.GetPredictTokens() != 15 {
			t.Fatalf("translated streaming trace timings: eval_ms=%v predict_ms=%v eval_tps=%v predict_tps=%v eval_tok=%d predict_tok=%d",
				tr.GetPromptEvalMs(), tr.GetPredictMs(), tr.GetPromptTokensPerSecond(), tr.GetPredictTokensPerSecond(), tr.GetPromptEvalTokens(), tr.GetPredictTokens())
		}
	})

	t.Run("multi-round tool calls", func(t *testing.T) {
		h := newHarness(t)
		var calls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if calls.Add(1) == 1 {
				io.WriteString(w, `{"id":"r1","object":"chat.completion","model":"tools","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"fake__echo","arguments":"{\"text\":\"hi\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120},"timings":{"cache_n":0,"prompt_n":100,"prompt_ms":500.0,"prompt_per_second":200.0,"predicted_n":20,"predicted_ms":1000.0,"predicted_per_second":20.0}}`)
				return
			}
			io.WriteString(w, `{"id":"r2","object":"chat.completion","model":"tools","choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":150,"completion_tokens":30,"total_tokens":180},"timings":{"cache_n":100,"prompt_n":50,"prompt_ms":250.0,"prompt_per_second":200.0,"predicted_n":30,"predicted_ms":1000.0,"predicted_per_second":30.0}}`)
		}))
		t.Cleanup(upstream.Close)
		mcpSrv := fakeMCP(t)
		h.g.tools.Apply(context.Background(), []*v1.ToolServer{{Name: "fake", Enabled: true, Kind: v1.ToolServerKind_TOOL_SERVER_KIND_HTTP, Url: mcpSrv.URL}})
		t.Cleanup(h.g.tools.Close)
		h.publish("tools-timings", "tools", "llamacpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "tools"}, upstream.URL)

		r := h.do(http.MethodPost, "/v1/responses", `{"model":"tools-timings","input":"say hi"}`, ToolsHeader, "fake")
		if r.status != http.StatusOK || !strings.Contains(string(r.body), "done") {
			t.Fatalf("status %d: %s", r.status, r.body)
		}
		tr := h.finishedTrace("tools-timings")
		if tr.GetPromptEvalTokens() != 150 || tr.GetPredictTokens() != 50 || tr.GetPromptEvalMs() != 750.0 || tr.GetPredictMs() != 2000.0 || tr.GetPromptTokensPerSecond() != 200.0 || tr.GetPredictTokensPerSecond() != 25.0 {
			t.Fatalf("multi-round trace timings: eval_ms=%v predict_ms=%v eval_tps=%v predict_tps=%v eval_tok=%d predict_tok=%d",
				tr.GetPromptEvalMs(), tr.GetPredictMs(), tr.GetPromptTokensPerSecond(), tr.GetPredictTokensPerSecond(), tr.GetPromptEvalTokens(), tr.GetPredictTokens())
		}
	})
}

func TestTraceRedactsSecrets(t *testing.T) {
	store := &flakyStore{tries: map[string]int{}, written: map[string]*v1.Trace{}}
	rec := newRecorder(store, events.New(), slog.New(slog.DiscardHandler), SystemClock, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.run(ctx, time.Hour)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr := &v1.Trace{
		Id:        "secret-trace",
		StartedAt: timestamppb.Now(),
		Request: `{
			"model": "claude",
			"max_tokens": 256,
			"mcp_servers": [{"name": "srv", "url": "https://mcp.example/sse?token=url-secret", "authorization_token": "anthro-auth-secret"}],
			"tools": [{"type": "mcp", "server_url": "https://tools.example/mcp", "authorization": "Bearer openai-resp-secret", "headers": {"Authorization": "Bearer hdr-auth-secret", "X-Api-Key": "hdr-api-secret", "Accept": "application/json"}}]
		}`,
		UpstreamRequest: `{"model":"claude","messages":[{"role":"user","content":"use BSA1234567890abcdefghij"}]}`,
		Response:        `The key is BSA9876543210abcdefghij and Bearer resp-bearer-tok`,
		Reasoning:       `Considering api_key=reasoning-secret`,
		Error:           `upstream Authorization: Bearer err-secret-tok`,
		ToolCalls: []*v1.TraceToolCall{
			{
				Id:        "c1",
				Name:      "web_search",
				Arguments: `{"query":"test","api_key":"arg-secret"}`,
				Result:    `Found token BSA5555555555abcdefghij and Bearer tool-res-secret`,
			},
		},
		Fallbacks: []*v1.TraceFallback{
			{PoolId: "p1", Reason: "Authorization: Bearer fb-secret"},
		},
	}
	slot := rec.start(tr, "alice")
	rec.finish(tr, "alice", slot)
	waitFor(t, "persisted trace", func() bool { return store.stored("secret-trace") != nil })

	ringTrace, ok, err := rec.Get(context.Background(), Viewer{Owner: "alice"}, "secret-trace")
	if err != nil || !ok {
		t.Fatalf("ring Get: ok=%v err=%v", ok, err)
	}
	persistedTrace := store.stored("secret-trace")

	secrets := []string{
		"url-secret", "anthro-auth-secret", "openai-resp-secret",
		"hdr-auth-secret", "hdr-api-secret",
		"BSA1234567890abcdefghij", "BSA9876543210abcdefghij",
		"resp-bearer-tok", "reasoning-secret", "err-secret-tok",
		"arg-secret", "BSA5555555555abcdefghij", "tool-res-secret", "fb-secret",
	}
	for where, got := range map[string]*v1.Trace{"ring": ringTrace, "store": persistedTrace} {
		dump := fmt.Sprint(got)
		for _, s := range secrets {
			if strings.Contains(dump, s) {
				t.Errorf("%s trace leaked %q:\n%s", where, s, dump)
			}
		}
		if !strings.Contains(got.GetRequest(), `"max_tokens":256`) {
			t.Errorf("%s trace lost max_tokens in request: %s", where, got.GetRequest())
		}
		if !strings.Contains(got.GetRequest(), `"Accept":"application/json"`) {
			t.Errorf("%s trace lost non-secret header Accept: %s", where, got.GetRequest())
		}
	}
}

// A trace store that blocks PutTrace until released, for testing deletion of traces still sitting in r.queue
type blockingStore struct {
	mu      sync.Mutex
	gate    chan struct{}
	written map[string]*v1.Trace
}

func (s *blockingStore) PutTrace(_ context.Context, owner string, t *v1.Trace) error {
	<-s.gate
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := proto.Clone(t).(*v1.Trace)
	cp.Owner = owner
	s.written[t.GetId()] = cp
	return nil
}

func (s *blockingStore) PruneTraces(context.Context, time.Time) (int64, error) { return 0, nil }

func (s *blockingStore) DeleteTraces(_ context.Context, owner string, anyOwner bool, ids []string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var deleted []string
	for _, id := range ids {
		tr, ok := s.written[id]
		if !ok {
			continue
		}
		if anyOwner || tr.GetOwner() == owner {
			delete(s.written, id)
			deleted = append(deleted, id)
		}
	}
	return deleted, nil
}

func (s *blockingStore) ListTraces(_ context.Context, q db.TraceQuery) ([]*v1.Trace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*v1.Trace
	for _, tr := range s.written {
		if q.AllOwners || tr.GetOwner() == q.Owner {
			out = append(out, tr)
		}
	}
	return out, nil
}

func (s *blockingStore) GetTrace(_ context.Context, owner string, anyOwner bool, id string) (*v1.Trace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tr, ok := s.written[id]
	if !ok || (!anyOwner && tr.GetOwner() != owner) {
		return nil, db.ErrNotFound
	}
	return tr, nil
}

func TestRecorderDeletePurgesRingDBQueueAndEmitsEvents(t *testing.T) {
	store := &blockingStore{
		gate: make(chan struct{}),
		written: map[string]*v1.Trace{
			"db-alice": {Id: "db-alice", Owner: "alice", StartedAt: timestamppb.Now()},
			"db-bob":   {Id: "db-bob", Owner: "bob", StartedAt: timestamppb.Now()},
		},
	}
	bus := events.New()
	ctx, cancel := context.WithCancel(context.Background())
	sub := bus.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_TRACE})
	rec := newRecorder(store, bus, slog.New(slog.DiscardHandler), SystemClock, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec.run(ctx, time.Hour)
	}()
	defer func() {
		cancel()
		<-done
	}()

	// Queue one in-flight PutTrace for alice (stalled on gate), one queued behind it in r.queue,
	// one not-yet-finished trace for alice, and one queued trace for bob.
	inflightPutAlice := &v1.Trace{Id: "put-alice", StartedAt: timestamppb.Now()}
	rec.finish(inflightPutAlice, "alice", rec.start(inflightPutAlice, "alice"))

	queuedAlice := &v1.Trace{Id: "queued-alice", StartedAt: timestamppb.Now()}
	rec.finish(queuedAlice, "alice", rec.start(queuedAlice, "alice"))

	inflightAlice := &v1.Trace{Id: "inflight-alice", StartedAt: timestamppb.Now()}
	inflightSlot := rec.start(inflightAlice, "alice")

	queuedBob := &v1.Trace{Id: "queued-bob", StartedAt: timestamppb.Now()}
	rec.finish(queuedBob, "bob", rec.start(queuedBob, "bob"))

	// Non-owner bob attempting to delete alice's traces must have NO effect on ring, DB, or tombstones.
	if err := rec.Delete(ctx, Viewer{Owner: "bob"}, []string{"db-alice", "put-alice", "queued-alice", "inflight-alice"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rec.Get(ctx, Viewer{Owner: "alice"}, "queued-alice"); !ok {
		t.Fatal("bob cleared alice's ring entry")
	}
	if _, ok, _ := rec.Get(ctx, Viewer{Owner: "alice"}, "db-alice"); !ok {
		t.Fatal("bob deleted alice's DB trace")
	}

	// Alice deletes her own traces (DB-only, in-flight PutTrace, queued-in-ring, and still-in-flight) and also passes bob's id.
	if err := rec.Delete(ctx, Viewer{Owner: "alice"}, []string{"db-alice", "put-alice", "queued-alice", "inflight-alice", "db-bob", "queued-bob"}); err != nil {
		t.Fatal(err)
	}

	// Finish the previously in-flight alice trace AFTER Delete; tombstone must block resurrection.
	rec.finish(inflightAlice, "alice", inflightSlot)

	// Unblock persistence so put-alice, queued-alice, and queued-bob drain through r.persist.
	close(store.gate)
	waitFor(t, "bob's queued trace persisted", func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return store.written["queued-bob"] != nil
	})

	// None of alice's deleted traces may exist in ring or DB.
	for _, id := range []string{"db-alice", "put-alice", "queued-alice", "inflight-alice"} {
		if _, ok, err := rec.Get(ctx, Viewer{All: true}, id); err != nil || ok {
			t.Fatalf("deleted trace %s resurrected (ok=%v err=%v)", id, ok, err)
		}
		store.mu.Lock()
		_, inDB := store.written[id]
		store.mu.Unlock()
		if inDB {
			t.Fatalf("deleted trace %s remained in DB", id)
		}
	}
	// Bob's traces must still exist.
	for _, id := range []string{"db-bob", "queued-bob"} {
		if _, ok, err := rec.Get(ctx, Viewer{Owner: "bob"}, id); err != nil || !ok {
			t.Fatalf("bob's trace %s missing (ok=%v err=%v)", id, ok, err)
		}
	}

	// Admin (All: true) deletes bob's DB-only trace and verifies EVENT_ACTION_DELETED carries bob as owner.
	if err := rec.Delete(ctx, Viewer{Owner: "admin", All: true}, []string{"db-bob"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := rec.Get(ctx, Viewer{All: true}, "db-bob"); ok {
		t.Fatal("admin delete did not remove db-bob")
	}

	deletedEvents := map[string]string{}
	deadline := time.After(2 * time.Second)
	for len(deletedEvents) < 5 {
		select {
		case ev := <-sub.Events():
			if ev.GetAction() == v1.EventAction_EVENT_ACTION_DELETED {
				deletedEvents[ev.GetId()] = ev.GetTrace().GetOwner()
			}
		case <-deadline:
			t.Fatalf("missing delete events, got %v", deletedEvents)
		}
	}
	for _, id := range []string{"db-alice", "put-alice", "queued-alice", "inflight-alice"} {
		if deletedEvents[id] != "alice" {
			t.Fatalf("delete event %s owner = %q, want alice", id, deletedEvents[id])
		}
	}
	if deletedEvents["db-bob"] != "bob" {
		t.Fatalf("admin delete event db-bob owner = %q, want bob", deletedEvents["db-bob"])
	}
}
