package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/sources"
)

// What a ChatGPT plan's provider refuses a request for naming, https://developers.openai.com/siwc/token-sharing-open-source/preview-limitations
var planRefuses = []string{"background", "conversation", "max_output_tokens", "max_tool_calls", "metadata", "moderation", "prompt", "prompt_cache_retention",
	"safety_identifier", "temperature", "top_logprobs", "top_p", "truncation", "user", "previous_response_id", "messages", "max_tokens", "stream_options", "stop"}

// A provider serving a plan sign-in as a relay answers the gateway for it: the Responses API alone, streamed and stored
// nowhere, with a 401 for every other path and a 400 for a body naming what it refuses
type planProvider struct {
	mu     sync.Mutex
	paths  []string
	bodies []map[string]json.RawMessage
	srv    *httptest.Server
}

func newPlanProvider(t *testing.T) *planProvider {
	p := &planProvider{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)
		p.mu.Lock()
		p.paths, p.bodies = append(p.paths, r.URL.Path), append(p.bodies, body)
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/responses" {
			w.Header().Set(ProviderStatusHeader, "401")
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, `{"error":{"message":"Unauthorized","type":"rejected_by_access_enforcement","code":"no_matching_rule","param":null},"status":401}`)
			return
		}
		unsupported := func(param string) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unsupported capability","type":"invalid_request_error","code":"subscription_sharing_unsupported_capability","param":"`+param+`"}}`)
		}
		for _, k := range planRefuses {
			if _, named := body[k]; named {
				unsupported(k)
				return
			}
		}
		switch {
		case string(body["store"]) != "false":
			unsupported("store")
			return
		case string(body["stream"]) != "true":
			unsupported("stream")
			return
		case strings.Contains(string(body["input"]), `"role":"system"`):
			unsupported("input")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []string{
			`{"type":"response.created","response":{"id":"resp_1","object":"response","model":"gpt-6.1-terra","status":"in_progress","output":[]}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","status":"in_progress","content":[]}}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"sup"}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":" bro"}`,
			`{"type":"response.completed","response":{"id":"resp_1","object":"response","model":"gpt-6.1-terra","status":"completed","usage":{"input_tokens":11,"output_tokens":4,"total_tokens":15}}}`,
		} {
			var kind struct {
				Type string `json:"type"`
			}
			json.Unmarshal([]byte(ev), &kind)
			io.WriteString(w, "event: "+kind.Type+"\ndata: "+ev+"\n\n")
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// The path and body of the last request the provider was sent, and how many it was sent
func (p *planProvider) last() (string, map[string]json.RawMessage, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.paths) == 0 {
		return "", nil, 0
	}
	return p.paths[len(p.paths)-1], p.bodies[len(p.bodies)-1], len(p.paths)
}

// A plan sign-in's provider serves the Responses API alone, so a chat in any client protocol is rendered for it, streamed
// and stored nowhere without the fields it refuses, and answered in the client's own protocol, whole when the client asked
// for no stream
func TestSignInServedOverResponsesAloneTakesEveryClientProtocol(t *testing.T) {
	creds := &fakeCreds{keys: map[string]string{auth.ProviderDaemon: "plan-token"}, responses: &sources.Responses{Only: true, Namespace: "functions"}}
	h := newHarness(t, func(s *setup) { s.creds = creds })
	up := newPlanProvider(t)
	h.publish("chat", "gpt-6.1-terra", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "gpt-6.1-terra"}, up.srv.URL)

	whole := `{"model":"chat","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"sup bro"}],"max_tokens":8,"temperature":0.2,"top_p":0.9,"stop":["END"],"user":"u1"}`
	r := h.do(http.MethodPost, "/v1/chat/completions", whole)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"content":"sup bro"`) || !strings.Contains(string(r.body), `"object":"chat.completion"`) || !strings.Contains(string(r.body), `"prompt_tokens":11`) {
		t.Fatalf("a whole chat completion: %d %s", r.status, r.body)
	}
	path, body, n := up.last()
	if path != "/v1/responses" || n != 1 || string(body["instructions"]) != `"be brief"` || string(body["model"]) != `"gpt-6.1-terra"` {
		t.Fatalf("the provider was sent %s %v, %d requests", path, body, n)
	}
	if string(body["input"]) != `[{"type":"message","role":"user","content":"sup bro"}]` {
		t.Fatalf("input %s", body["input"])
	}
	tr := traceOf(t, h, r.header.Get(TraceHeader))
	if tr.GetPromptTokens() != 11 || tr.GetCompletionTokens() != 4 || tr.GetStream() || len(tr.GetFallbacks()) != 0 || !strings.Contains(string(tr.GetUpstreamRequest()), `"store":false`) {
		t.Fatalf("trace %v", tr)
	}

	streamed := `{"model":"chat","messages":[{"role":"user","content":"sup bro"}],"stream":true,"stream_options":{"include_usage":true}}`
	r = h.do(http.MethodPost, "/v1/chat/completions", streamed)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"object":"chat.completion.chunk"`) || !strings.Contains(string(r.body), `"content":"sup"`) || !strings.Contains(string(r.body), `"prompt_tokens":11`) || !strings.HasSuffix(string(r.body), "data: [DONE]\n\n") {
		t.Fatalf("a streamed chat completion: %d %s", r.status, r.body)
	}
	if _, _, n := up.last(); n != 2 {
		t.Fatalf("the provider was sent %d requests, want one a chat", n)
	}

	r = h.do(http.MethodPost, "/v1/messages", `{"model":"chat","max_tokens":64,"system":"be brief","messages":[{"role":"user","content":"sup bro"}]}`, "anthropic-version", "2023-06-01")
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"text":"sup bro"`) || !strings.Contains(string(r.body), `"input_tokens":11`) {
		t.Fatalf("an Anthropic client: %d %s", r.status, r.body)
	}
	if path, body, _ := up.last(); path != "/v1/responses" || string(body["instructions"]) != `"be brief"` {
		t.Fatalf("an Anthropic client's chat was sent as %s %v", path, body)
	}

	r = h.do(http.MethodPost, "/api/chat", `{"model":"chat","stream":false,"messages":[{"role":"user","content":"sup bro"}]}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"content":"sup bro"`) {
		t.Fatalf("an Ollama client: %d %s", r.status, r.body)
	}
}

// A Responses request that already asks for the stream the provider answers with passes as the client wrote it, and one
// asking for a whole answer is rendered for a stream and answered whole
func TestSignInServedOverResponsesAloneTakesAResponsesClient(t *testing.T) {
	creds := &fakeCreds{keys: map[string]string{auth.ProviderDaemon: "plan-token"}, responses: &sources.Responses{Only: true}}
	h := newHarness(t, func(s *setup) { s.creds = creds })
	up := newPlanProvider(t)
	h.publish("chat", "gpt-6.1-terra", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "gpt-6.1-terra"}, up.srv.URL)

	own := `{"model":"chat","input":[{"role":"user","content":"sup bro"}],"store":false,"stream":true,"include":["reasoning.encrypted_content"]}`
	r := h.do(http.MethodPost, "/v1/responses", own)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), "response.output_text.delta") || !strings.Contains(string(r.body), "response.completed") {
		t.Fatalf("a streamed Responses request: %d %s", r.status, r.body)
	}
	if path, body, _ := up.last(); path != "/v1/responses" || string(body["include"]) != `["reasoning.encrypted_content"]` || string(body["model"]) != `"gpt-6.1-terra"` {
		t.Fatalf("the client's own body went on as %s %v", path, body)
	}

	r = h.do(http.MethodPost, "/v1/responses", `{"model":"chat","instructions":"be brief","input":"sup bro","max_output_tokens":9}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"object":"response"`) || !strings.Contains(string(r.body), `"text":"sup bro"`) || strings.Contains(string(r.body), "event:") {
		t.Fatalf("a whole Responses request: %d %s", r.status, r.body)
	}
	if _, body, _ := up.last(); string(body["stream"]) != "true" || string(body["store"]) != "false" || string(body["instructions"]) != `"be brief"` {
		t.Fatalf("a request for a whole answer was sent as %v", body)
	}
}

// What the Responses API has no form for is refused before the provider is asked, in words naming what would serve it,
// and what the provider itself refuses reaches the client in the provider's words with the parameter it blames
func TestSignInServedOverResponsesAloneRefusals(t *testing.T) {
	creds := &fakeCreds{keys: map[string]string{auth.ProviderDaemon: "plan-token"}, responses: &sources.Responses{Only: true}}
	h := newHarness(t, func(s *setup) { s.creds = creds })
	up := newPlanProvider(t)
	h.publish("chat", "gpt-6.1-terra", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "gpt-6.1-terra"}, up.srv.URL)

	r := h.do(http.MethodPost, "/v1/embeddings", `{"model":"chat","input":"a"}`)
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "embeddings take a key") {
		t.Fatalf("embeddings: %d %s", r.status, r.body)
	}
	if r = h.do(http.MethodPost, "/v1/completions", `{"model":"chat","prompt":"a"}`); r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "completions require a provider API key") {
		t.Fatalf("a raw prompt: %d %s", r.status, r.body)
	}
	if _, _, n := up.last(); n != 0 {
		t.Fatalf("the provider was asked %d times for what it does not serve", n)
	}
	// The client's own Responses body, streamed, names a field the provider refuses
	r = h.do(http.MethodPost, "/v1/responses", `{"model":"chat","input":"a","stream":true,"store":false,"temperature":0.5}`)
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "Unsupported capability") {
		t.Fatalf("a refused field: %d %s", r.status, r.body)
	}
}

// A key for the same provider is served every path as before, its chat going on as the client wrote it
func TestKeyBesideASignInServedOverResponsesAlone(t *testing.T) {
	creds := &fakeCreds{keys: map[string]string{auth.ProviderDaemon: "sk-key"}}
	h := newHarness(t, func(s *setup) { s.creds = creds })
	var paths []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, openaiAnswer)
	}))
	t.Cleanup(upstream.Close)
	h.publish("chat", "gpt", "vllm", datalayer.AppProtocolHTTP, true, pools.RouteSpec{ServedName: "gpt"}, upstream.URL)
	if r := h.do(http.MethodPost, "/v1/chat/completions", chatBody); r.status != http.StatusOK {
		t.Fatalf("status %d %s", r.status, r.body)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(paths, []string{"/v1/chat/completions"}) {
		t.Fatalf("a key's chat went to %v", paths)
	}
}

// An OpenAI API key routes chat completions (and cross-protocol chats and gateway tool rounds) through /v1/responses so
// reasoning_effort + function tools work across models, while keeping direct /v1/responses passthrough, embeddings, raw
// completions, audio chats, and n>1 on their native endpoints
func TestOpenAIAPIKeyRoutesChatsOverResponses(t *testing.T) {
	creds := keptCreds(t, map[string][]string{"openai": {"sk-test"}})
	h := newHarness(t, func(s *setup) { s.creds = creds })
	var mu sync.Mutex
	var paths []string
	var bodies []map[string]json.RawMessage
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		paths, bodies = append(paths, r.URL.Path), append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chat/completions":
			// Mirror OpenAI rejecting function tools + reasoning_effort on Chat Completions
			if len(body["tools"]) > 0 && len(body["reasoning_effort"]) > 0 && string(body["reasoning_effort"]) != `"none"` {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"error":{"message":"On this model, function tools conflict with the requested 'reasoning_effort' in Chat Completions.","type":"invalid_request_error"}}`)
				return
			}
			io.WriteString(w, openaiAnswer)
		case "/v1/embeddings":
			io.WriteString(w, `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"model":"gpt-5.4","usage":{"prompt_tokens":2,"total_tokens":2}}`)
		case "/v1/completions":
			io.WriteString(w, `{"id":"cmpl-1","object":"text_completion","model":"gpt-5.4","choices":[{"index":0,"text":"done","finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
		case "/v1/responses":
			if string(body["stream"]) == "true" {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range []string{
					`{"type":"response.created","response":{"id":"resp_s1","object":"response","model":"gpt-5.4","status":"in_progress","output":[]}}`,
					`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
					`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"checking"}`,
					`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"in_progress","call_id":"call_1","name":"lookup","arguments":""}}`,
					`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"q\":\"go\"}"}`,
					`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"go\"}"}}`,
					`{"type":"response.completed","response":{"id":"resp_s1","object":"response","model":"gpt-5.4","status":"completed","usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15}}}`,
				} {
					var kind struct {
						Type string `json:"type"`
					}
					json.Unmarshal([]byte(ev), &kind)
					io.WriteString(w, "event: "+kind.Type+"\ndata: "+ev+"\n\n")
				}
				return
			}
			// If this is a multi-round gateway MCP tool call, call the tool on round 0 and answer on round 1
			if strings.Contains(string(body["tools"]), `"fake__echo"`) && !strings.Contains(string(body["input"]), `"function_call_output"`) {
				io.WriteString(w, `{"id":"resp_r0","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"fc_r0","type":"function_call","status":"completed","call_id":"call_mcp","name":"fake__echo","arguments":"{\"text\":\"hi\"}"}],"usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}`)
				return
			}
			io.WriteString(w, `{"id":"resp_w1","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"rs_w1","type":"reasoning","summary":[{"type":"summary_text","text":"thought"}]},{"id":"msg_w1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello api","annotations":[]}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(up.Close)

	p := h.provider("openai", "gpt-5.4", "vllm", up.URL)
	h.ordered("openai-route", "chat", &v1.RewriteTarget{PoolId: string(p), Model: "gpt-5.4", Weight: 1})

	// 1. Non-streaming /v1/chat/completions with reasoning_effort + tools routes to /v1/responses with stream:false, flat tools, max_output_tokens, and no temperature
	r := h.do(http.MethodPost, "/v1/chat/completions", `{"model":"chat","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}],"max_tokens":64,"temperature":0.2,"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"object":"chat.completion"`) || !strings.Contains(string(r.body), `"content":"hello api"`) || !strings.Contains(string(r.body), `"reasoning_content":"thought"`) || !strings.Contains(string(r.body), `"prompt_tokens":12`) {
		t.Fatalf("whole chat with reasoning+tools: %d %s", r.status, r.body)
	}
	mu.Lock()
	gotPath, gotBody := paths[len(paths)-1], bodies[len(bodies)-1]
	mu.Unlock()
	if gotPath != "/v1/responses" || string(gotBody["stream"]) != "false" || string(gotBody["store"]) != "false" || string(gotBody["max_output_tokens"]) != "64" || gotBody["temperature"] != nil {
		t.Fatalf("whole chat went to %s %v", gotPath, gotBody)
	}
	if strings.Contains(string(gotBody["tools"]), `"namespace"`) || !strings.Contains(string(gotBody["tools"]), `"name":"lookup"`) {
		t.Fatalf("API key tools should be top-level, not namespaced: %s", gotBody["tools"])
	}
	if string(gotBody["reasoning"]) != `{"effort":"high","summary":"auto"}` {
		t.Fatalf("reasoning %s", gotBody["reasoning"])
	}

	// 2. Streaming /v1/chat/completions with reasoning_effort + tools streams through /v1/responses
	r = h.do(http.MethodPost, "/v1/chat/completions", `{"model":"chat","messages":[{"role":"user","content":"go"}],"stream":true,"stream_options":{"include_usage":true},"reasoning_effort":"medium","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"reasoning_content":"checking"`) || !strings.Contains(string(r.body), `"name":"lookup"`) || !strings.Contains(string(r.body), `"prompt_tokens":10`) || !strings.HasSuffix(string(r.body), "data: [DONE]\n\n") {
		t.Fatalf("streamed chat with reasoning+tools: %d %s", r.status, r.body)
	}

	// 3. Direct /v1/responses (non-streaming with store:true and previous_response_id) passes through natively
	r = h.do(http.MethodPost, "/v1/responses", `{"model":"chat","input":"follow up","store":true,"previous_response_id":"resp_prev"}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"object":"response"`) {
		t.Fatalf("direct /v1/responses: %d %s", r.status, r.body)
	}
	mu.Lock()
	gotPath, gotBody = paths[len(paths)-1], bodies[len(bodies)-1]
	mu.Unlock()
	if gotPath != "/v1/responses" || string(gotBody["store"]) != "true" || string(gotBody["previous_response_id"]) != `"resp_prev"` {
		t.Fatalf("direct /v1/responses was altered: %s %v", gotPath, gotBody)
	}

	// 4. Direct /v1/responses with gateway MCP tools runs multi-round over /v1/responses (never downgrading to /v1/chat/completions)
	mcpSrv := fakeMCP(t)
	h.g.tools.Apply(context.Background(), []*v1.ToolServer{{Name: "fake", Enabled: true, Kind: v1.ToolServerKind_TOOL_SERVER_KIND_HTTP, Url: mcpSrv.URL}})
	t.Cleanup(h.g.tools.Close)
	mu.Lock()
	before := len(paths)
	mu.Unlock()
	r = h.do(http.MethodPost, "/v1/responses", `{"model":"chat","input":"use echo","reasoning":{"effort":"high"}}`, ToolsHeader, "fake")
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"text":"hello api"`) {
		t.Fatalf("responses with gateway MCP tools: %d %s", r.status, r.body)
	}
	mu.Lock()
	roundPaths := slices.Clone(paths[before:])
	mu.Unlock()
	if !slices.Equal(roundPaths, []string{"/v1/responses", "/v1/responses"}) {
		t.Fatalf("gateway tool rounds went to %v, want /v1/responses both rounds", roundPaths)
	}

	// 5. Anthropic /v1/messages routes to /v1/responses
	r = h.do(http.MethodPost, "/v1/messages", `{"model":"chat","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}]}`, "anthropic-version", "2023-06-01")
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"text":"hello api"`) {
		t.Fatalf("anthropic client: %d %s", r.status, r.body)
	}
	mu.Lock()
	gotPath = paths[len(paths)-1]
	mu.Unlock()
	if gotPath != "/v1/responses" {
		t.Fatalf("anthropic chat went to %s", gotPath)
	}

	// 6. Embeddings, raw completions, audio chat, and n>1 stay on their native endpoints
	for name, tc := range map[string]struct{ path, body, want string }{
		"embeddings": {path: "/v1/embeddings", body: `{"model":"chat","input":"a"}`, want: "/v1/embeddings"},
		"completion": {path: "/v1/completions", body: `{"model":"chat","prompt":"a"}`, want: "/v1/completions"},
		"audio":      {path: "/v1/chat/completions", body: `{"model":"chat","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`, want: "/v1/chat/completions"},
		"choices":    {path: "/v1/chat/completions", body: `{"model":"chat","n":2,"messages":[{"role":"user","content":"hi"}]}`, want: "/v1/chat/completions"},
	} {
		r = h.do(http.MethodPost, tc.path, tc.body)
		if r.status != http.StatusOK {
			t.Fatalf("%s: %d %s", name, r.status, r.body)
		}
		mu.Lock()
		gotPath = paths[len(paths)-1]
		mu.Unlock()
		if gotPath != tc.want {
			t.Fatalf("%s went to %s, want %s", name, gotPath, tc.want)
		}
	}
}

// When an OpenAI organization is not verified for reasoning summaries, a 400 blaming reasoning.summary is retried once
// without summary and remembered for the credential+model, while unrelated 400s pass straight through without retry
func TestOpenAIAPIKeyRetriesWithoutReasoningSummaryForUnverifiedOrg(t *testing.T) {
	creds := keptCreds(t, map[string][]string{"openai": {"sk-unverified"}})
	h := newHarness(t, func(s *setup) { s.creds = creds })
	var mu sync.Mutex
	var reasonings []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reasoning json.RawMessage `json:"reasoning"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reasonings = append(reasonings, string(body.Reasoning))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body.Reasoning), `"bogus"`) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Unsupported value: 'bogus'","type":"invalid_request_error","param":"reasoning.effort","code":"unsupported_value"}}`)
			return
		}
		if strings.Contains(string(body.Reasoning), `"summary"`) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"Your organization must be verified to generate reasoning summaries. Please go to: https://platform.openai.com/settings/organization/general and click on Verify Organization.","type":"invalid_request_error","param":"reasoning.summary","code":"unsupported_value"}}`)
			return
		}
		io.WriteString(w, `{"id":"resp_ok","object":"response","status":"completed","model":"gpt-5.4","output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"worked","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}`)
	}))
	t.Cleanup(up.Close)

	p := h.provider("openai", "gpt-5.4", "vllm", up.URL)
	h.ordered("openai-route", "chat", &v1.RewriteTarget{PoolId: string(p), Model: "gpt-5.4", Weight: 1})

	// Unrelated 400 while summary:auto is sent passes straight through with its exact body and is not retried
	r := h.do(http.MethodPost, "/v1/chat/completions", `{"model":"chat","messages":[{"role":"user","content":"bad"}],"reasoning_effort":"bogus"}`)
	if r.status != http.StatusBadRequest || !strings.Contains(string(r.body), "Unsupported value: 'bogus'") {
		t.Fatalf("unrelated 400: %d %s", r.status, r.body)
	}
	// First valid request tries with summary:auto, gets 400 blaming reasoning.summary, and transparently retries without summary
	r = h.do(http.MethodPost, "/v1/chat/completions", `{"model":"chat","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high","tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"content":"worked"`) {
		t.Fatalf("first request: %d %s", r.status, r.body)
	}
	// Second request omits summary immediately from the cached refusal
	r = h.do(http.MethodPost, "/v1/chat/completions", `{"model":"chat","messages":[{"role":"user","content":"again"}],"reasoning_effort":"medium"}`)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), `"content":"worked"`) {
		t.Fatalf("second request: %d %s", r.status, r.body)
	}
	mu.Lock()
	got := slices.Clone(reasonings)
	mu.Unlock()
	want := []string{
		`{"effort":"bogus","summary":"auto"}`,
		`{"effort":"high","summary":"auto"}`,
		`{"effort":"high"}`,
		`{"effort":"medium"}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("upstream reasoning payloads = %v, want %v", got, want)
	}
}
