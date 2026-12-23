package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/audio"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/telemetry"
	"github.com/lotekrelay/nebu/pkg/transcode"
	vllmpb "github.com/lotekrelay/nebu/pkg/transcode/gen/vllm"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type ghostLogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (c *ghostLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *ghostLogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.records = append(c.records, r.Clone())
	c.mu.Unlock()
	return nil
}
func (c *ghostLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *ghostLogCapture) WithGroup(string) slog.Handler      { return c }
func (c *ghostLogCapture) reset() {
	c.mu.Lock()
	c.records = nil
	c.mu.Unlock()
}
func (c *ghostLogCapture) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.records))
	for i, r := range c.records {
		out[i] = r.Message
	}
	return out
}

// Asserts that no trace, span, request/scheduler Prometheus metric, gateway total, route count,
// round cache, or voice hold was recorded.
func assertGhostClean(t *testing.T, h *harness, route string) {
	t.Helper()
	if got := h.g.total.Load(); got != 0 {
		t.Fatalf("gateway total requests = %d, want 0", got)
	}
	if route != "" {
		if v, ok := h.g.routes.Load(route); ok {
			if n := v.(*routeState).requests.Load(); n != 0 {
				t.Fatalf("route %s request counter = %d, want 0", route, n)
			}
		}
	}
	if list, _, err := h.g.Traces().List(context.Background(), Viewer{All: true}, TraceFilter{}, 0, 10); err != nil || len(list) != 0 {
		t.Fatalf("recorder holds %d traces (err=%v), want 0", len(list), err)
	}
	if stored, err := h.db.ListTraces(context.Background(), db.TraceQuery{AllOwners: true}); err != nil || len(stored) != 0 {
		t.Fatalf("db holds %d traces (err=%v), want 0", len(stored), err)
	}
	if spans := h.spans.GetSpans(); len(spans) != 0 {
		names := make([]string, len(spans))
		for i, s := range spans {
			names[i] = s.Name
		}
		t.Fatalf("exported %d OTEL spans (%v), want 0", len(spans), names)
	}
	mfs, err := h.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	forbidden := map[string]bool{
		"nebu_request_total":                   true,
		"nebu_request_duration_seconds":        true,
		"nebu_request_ttft_seconds":            true,
		"nebu_request_tpot_seconds":            true,
		"nebu_request_queue_wait_seconds":      true,
		"nebu_request_prompt_tokens":           true,
		"nebu_request_output_tokens":           true,
		"nebu_request_shed_total":              true,
		"nebu_fairness_prompt_tokens_total":    true,
		"nebu_fairness_output_tokens_total":    true,
		"nebu_scheduler_pick_duration_seconds": true,
		"nebu_scheduler_filter_dropped_total":  true,
		"nebu_scheduler_score":                 true,
		"nebu_scheduler_fallback_total":        true,
		"nebu_objective_attained_total":        true,
		"nebu_prefix_cache_hit_ratio":          true,
	}
	for _, mf := range mfs {
		if forbidden[mf.GetName()] && len(mf.GetMetric()) > 0 {
			t.Fatalf("Prometheus family %s recorded %d series for ghost request", mf.GetName(), len(mf.GetMetric()))
		}
	}
	roundsCount := 0
	h.g.rounds.entries.Range(func(_, _ any) bool { roundsCount++; return true })
	if roundsCount != 0 {
		t.Fatalf("roundStore holds %d entries, want 0", roundsCount)
	}
	h.g.holds.mu.Lock()
	holdsCount := len(h.g.holds.entries)
	h.g.holds.mu.Unlock()
	if holdsCount != 0 {
		t.Fatalf("voice holds map has %d entries, want 0", holdsCount)
	}
}

func TestGhostHTTPChatToolsAndRateLimitIsolation(t *testing.T) {
	logs := &ghostLogCapture{}
	h := newHarness(t, func(s *setup) { s.log = slog.New(logs) })

	var sawTraceparent atomic.Bool
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("traceparent") != "" {
			sawTraceparent.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if upstreamCalls.Add(1) == 1 {
			io.WriteString(w, `{"id":"r1","object":"chat.completion","model":"tools","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"fake__echo","arguments":"{\"text\":\"secret\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`)
			return
		}
		io.WriteString(w, `{"id":"r2","object":"chat.completion","model":"tools","choices":[{"index":0,"message":{"role":"assistant","content":"secret-done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24}}`)
	}))
	t.Cleanup(upstream.Close)

	mcpSrv := fakeMCP(t)
	h.g.tools.Apply(context.Background(), []*v1.ToolServer{{Name: "fake", Enabled: true, Kind: v1.ToolServerKind_TOOL_SERVER_KIND_HTTP, Url: mcpSrv.URL}})
	t.Cleanup(h.g.tools.Close)
	pool := h.publish("tools", "tools", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "tools"}, upstream.URL)
	instID := "tools-" + hostOf(upstream)
	h.spans.Reset()
	logs.reset()

	r := h.do(http.MethodPost, "/v1/responses", `{"model":"tools","input":"secret prompt"}`,
		GhostHeader, "1",
		ToolsHeader, "fake",
		"traceparent", "00-0a0102030405060708090a0b0c0d0e0f-0102030405060708-01",
	)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), "secret-done") {
		t.Fatalf("status %d: %s", r.status, r.body)
	}
	if r.header.Get(TraceHeader) != "" {
		t.Fatalf("ghost response carried trace header %q", r.header.Get(TraceHeader))
	}
	if sawTraceparent.Load() {
		t.Fatal("ghost request propagated traceparent to upstream")
	}
	if d := h.g.Dispatched(instID); d != 0 {
		t.Fatalf("dispatched count = %d, want 0", d)
	}
	if out := h.g.Outcome(pool, "tools"); out.Requests != 0 {
		t.Fatalf("outcome requests = %d, want 0", out.Requests)
	}
	if n := h.g.index.Len(); n != 0 {
		t.Fatalf("prefix cache index size = %d, want 0", n)
	}
	if msgs := logs.messages(); len(msgs) != 0 {
		t.Fatalf("ghost chat emitted slog messages: %v", msgs)
	}
	assertGhostClean(t, h, "tools")

	// Rate limit still applies to ghost requests without incrementing shed metrics or counters.
	h2 := newHarness(t, func(s *setup) {
		s.log = slog.New(logs)
		s.policy = &v1.Policy{RequestsPerSecond: 0.1, Burst: 1}
	})
	_, srv := h2.stub("rl-model")
	h2.publish("rl", "rl", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "rl-model"}, srv.URL)
	h2.spans.Reset()
	logs.reset()

	if r1 := h2.do(http.MethodPost, "/v1/chat/completions", modelBody("rl"), GhostHeader, "true"); r1.status != http.StatusOK {
		t.Fatalf("first ghost request status %d: %s", r1.status, r1.body)
	}
	if r2 := h2.do(http.MethodPost, "/v1/chat/completions", modelBody("rl"), GhostHeader, "true"); r2.status != http.StatusTooManyRequests {
		t.Fatalf("second ghost request status %d, want 429", r2.status)
	}
	if msgs := logs.messages(); len(msgs) != 0 {
		t.Fatalf("ghost rate-limited request emitted slog messages: %v", msgs)
	}
	assertGhostClean(t, h2, "rl")
}

func TestGhostSpeechHoldAndTranscriptionLoopbackIsolation(t *testing.T) {
	// 1. Speech with Reference=true: ghost request must NOT populate g.holds.
	h := newHarness(t)
	sp := &speaker{stretch: 15}
	h.speaks("voice-tts", sp, &runtimes.SpeechTraits{
		Formats:   []string{"wav", "pcm"},
		Rate:      24000,
		Reference: true,
	})
	h.spans.Reset()

	r := h.do(http.MethodPost, chat.OpenAISpeech,
		`{"model":"voice-tts","input":"This is a sufficiently long ghost sentence that would normally be held as a voice clip.","response_format":"wav"}`,
		GhostHeader, "1",
	)
	if r.status != http.StatusOK || len(r.body) == 0 {
		t.Fatalf("ghost speech status %d: %s", r.status, r.body)
	}
	assertGhostClean(t, h, "voice-tts")

	// Direct holds.claim check with ghost context.
	holds := newHolds(time.Now)
	if clip, text, fill := holds.claim(telemetry.WithGhost(context.Background()), "k"); clip != "" || text != "" || fill != nil {
		t.Fatalf("ghost holds.claim returned clip=%q text=%q fillNonNil=%v", clip, text, fill != nil)
	}

	// 2. Transcription via audio chat model (exercises loopback POST /v1/chat/completions in hearSpan).
	h2 := newHarness(t)
	audioChat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"hear","choices":[{"index":0,"message":{"role":"assistant","content":"whispered secret"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(audioChat.Close)
	addr, err := datalayer.ParseAddress(hostOf(audioChat))
	if err != nil {
		t.Fatal(err)
	}
	owner := pools.OwnerRef{Kind: pools.OwnerInstance, ID: "hear-" + addr.String()}
	mem := pools.Membership{
		Model:       key("hear"),
		Runtime:     "vllm",
		Protocol:    datalayer.AppProtocolHTTP,
		Concurrency: 8,
		Metrics:     &v1.MetricNames{HealthPath: "/health"},
		Inventory:   &v1.RuntimeInventory{Modalities: []string{"text", "audio"}},
	}
	if err := h2.mgr.Publish(context.Background(), owner, mem, []pools.Published{{InstanceID: owner.ID, NodeID: testNode, Address: addr, Ready: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h2.mgr.NameRoute(context.Background(), owner, "hear", pools.RouteSpec{ServedName: "hear"}); err != nil {
		t.Fatal(err)
	}
	h2.inst.mu.Lock()
	h2.inst.vllm = map[string]map[string]string{owner.ID: {runtimes.VLLMSupportedTasks: "generate"}}
	h2.inst.mu.Unlock()
	h2.spans.Reset()

	wav := audio.WriteWAV(audio.Clip{Rate: 16000, Samples: voiced(16000, 300*time.Millisecond)})
	formBody, formCT := audioForm(t, [][2]string{{"model", "hear"}, {"file", ""}}, wav)
	req, err := http.NewRequest(http.MethodPost, h2.srv.URL+chat.OpenAITranscriptions, bytes.NewReader(formBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", formCT)
	req.Header.Set(GhostHeader, "1")
	resp, err := h2.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), "whispered secret") {
		t.Fatalf("ghost transcription status %d: %s", resp.StatusCode, raw)
	}
	assertGhostClean(t, h2, "hear")
}

func TestGhostWebSocketsSpeechStreamAndRealtimeIsolation(t *testing.T) {
	logs := &ghostLogCapture{}
	h := newHarness(t, func(s *setup) { s.log = slog.New(logs) })
	h.converses(t, thought{text: "Hello privately."})
	h.spans.Reset()
	logs.reset()

	// 1. Ghost WebSocket /v1/audio/speech/stream?ghost=1
	wsURL := "ws" + strings.TrimPrefix(h.srv.URL, "http") + speechStreamPath + "?ghost=1"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("speech stream dial: %v", err)
	}
	sendJSON := func(v map[string]any) {
		t.Helper()
		if err := conn.WriteJSON(v); err != nil {
			t.Fatal(err)
		}
	}
	sendJSON(map[string]any{"type": "session.config", "model": "tts", "response_format": "wav"})
	sendJSON(map[string]any{"type": "input.text", "text": "Ghost speech test."})
	sendJSON(map[string]any{"type": "input.done"})
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	gotAudio, gotDone := false, false
	for !gotDone {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("speech stream read: %v", err)
		}
		if kind == websocket.BinaryMessage && len(data) > 0 {
			gotAudio = true
			continue
		}
		var ev map[string]any
		if json.Unmarshal(data, &ev) == nil && ev["type"] == "session.done" {
			gotDone = true
		}
	}
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"))
	_ = conn.Close()
	if !gotAudio {
		t.Fatal("ghost speech stream produced no audio")
	}
	waitFor(t, "speech socket closed", func() bool {
		open := 0
		h.g.speechSockets.Range(func(_, _ any) bool { open++; return true })
		return open == 0
	})
	if msgs := logs.messages(); len(msgs) != 0 {
		t.Fatalf("ghost speech stream emitted logs: %v", msgs)
	}
	assertGhostClean(t, h, "tts")

	// 2. Ghost WebSocket /v1/realtime?model=chat&ghost=1 (exercises both chat and speech legs!)
	c := h.call(t, "?model=chat&ghost=1", nil, realtimeProtocol)
	c.until("session.created", "error")
	c.send(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type": "message",
			"role": "user",
			"content": []any{
				map[string]any{"type": "input_text", "text": "Say hi privately"},
			},
		},
	})
	c.until("conversation.item.done", "error")
	c.send(map[string]any{"type": "response.create"})
	c.until("response.done", "error")
	_ = c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "bye"))
	_ = c.conn.Close()
	waitFor(t, "realtime session closed", func() bool {
		open := 0
		h.g.conversations.Range(func(_, _ any) bool { open++; return true })
		return open == 0
	})
	if msgs := logs.messages(); len(msgs) != 0 {
		t.Fatalf("ghost realtime emitted logs: %v", msgs)
	}
	assertGhostClean(t, h, "chat")
}

func TestGhostVideoAndGRPCIsolation(t *testing.T) {
	// 1. Ghost video job: hidden from list(), omits trace & prompt, auto-evicted on content download.
	h := newHarness(t)
	s := newSDRecorder(t)
	h.publish("draw", "wan", "sdcpp", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "wan"}, s.srv.URL)
	h.inst.modes["draw-"+hostOf(s.srv)] = []string{modeImage, modeVideo}
	h.spans.Reset()

	r := h.do(http.MethodPost, chat.OpenAIVideos, `{"model":"draw","prompt":"secret video prompt","seconds":1}`, GhostHeader, "1")
	if r.status != http.StatusAccepted {
		t.Fatalf("ghost video status %d: %s", r.status, r.body)
	}
	created := r.json(t)
	vid := created["id"].(string)
	if _, hasTrace := created["trace"]; hasTrace {
		t.Fatalf("ghost video response leaked trace field: %v", created)
	}
	if _, hasPrompt := created["prompt"]; hasPrompt {
		t.Fatalf("ghost video response leaked prompt field: %v", created)
	}
	// Hidden from GET /v1/videos listing.
	listed := h.do(http.MethodGet, chat.OpenAIVideos, "", GhostHeader, "1").json(t)
	if data, _ := listed["data"].([]any); len(data) != 0 {
		t.Fatalf("ghost video appeared in listing: %v", data)
	}
	waitFor(t, "ghost video completed", func() bool {
		got := h.do(http.MethodGet, chat.OpenAIVideos+"/"+vid, "", GhostHeader, "1")
		return got.status == http.StatusOK && got.json(t)["status"] == "completed"
	})
	// Downloading content serves the bytes and evicts the ghost video immediately.
	dl := h.do(http.MethodGet, chat.OpenAIVideos+"/"+vid+"/content", "", GhostHeader, "1")
	if dl.status != http.StatusOK || string(dl.body) != "video" {
		t.Fatalf("ghost video download %d: %q", dl.status, dl.body)
	}
	if after := h.do(http.MethodGet, chat.OpenAIVideos+"/"+vid, "", GhostHeader, "1"); after.status != http.StatusNotFound {
		t.Fatalf("ghost video still retrievable after content download: %d", after.status)
	}
	assertGhostClean(t, h, "draw")

	// 2. Ghost inbound gRPC call.
	h2 := newHarness(t)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	engine := grpc.NewServer()
	vllmpb.RegisterInferenceServer(engine, &slowVLLM{hold: 5 * time.Millisecond, seen: make(chan struct{})})
	go engine.Serve(lis)
	t.Cleanup(engine.Stop)
	h2.publish("gmodel", "grpc", "vllm", datalayer.AppProtocolGRPC, true, pools.RouteSpec{ServedName: "served"}, lis.Addr().String())
	h2.spans.Reset()

	conn, err := transcode.Dial(hostOf(h2.srv), transcode.GRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	gctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("x-nebu-ghost", "1"))
	if _, err := vllmpb.NewInferenceClient(conn).Generate(gctx, &vllmpb.GenerateRequest{
		RequestId: "ghost-grpc-1",
		Model:     "gmodel",
		Prompt:    &vllmpb.GenerateRequest_Text{Text: "secret grpc prompt"},
	}); err != nil {
		t.Fatalf("ghost gRPC Generate failed: %v", err)
	}
	assertGhostClean(t, h2, "gmodel")
}
