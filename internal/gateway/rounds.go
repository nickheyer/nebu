package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Maximum tool-call rounds allowed in one gateway request before aborting to prevent infinite loops.
const maxToolRounds = 64

// Wraps the response writer to pass rendered chat responses through the director's response hooks
// (e.g. response guardrails). Non-streaming responses buffer status and body until hooks accept the
// final chunk so a guardrail block can still answer with an HTTP refusal status.
type guardWriter struct {
	x         *exchange
	ctx       context.Context
	hold      bool
	mu        sync.Mutex
	hdr       http.Header
	status    int
	buf       bytes.Buffer
	committed bool
	passed    bool
	err       error
}

func newGuardWriter(ctx context.Context, x *exchange, stream bool) *guardWriter {
	gw := &guardWriter{x: x, ctx: ctx, hold: !stream}
	if gw.hold {
		gw.hdr = make(http.Header)
	}
	return gw
}

func (g *guardWriter) Header() http.Header {
	if g.hold {
		return g.hdr
	}
	return g.x.w.Header()
}

func (g *guardWriter) WriteHeader(code int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.hold {
		if g.status == 0 {
			g.status = code
		}
		return
	}
	if !g.committed {
		g.committed = true
		g.x.w.WriteHeader(code)
	}
}

func (g *guardWriter) Write(b []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return 0, g.err
	}
	if g.passed || (!g.hold && bytes.Equal(b, []byte(": ping\n\n"))) {
		if g.hold {
			return g.buf.Write(b)
		}
		if !g.committed {
			g.committed = true
			g.x.w.WriteHeader(http.StatusOK)
		}
		return g.x.w.Write(b)
	}
	chunk, err := g.x.chunk(g.ctx, cloned(b), false)
	if err != nil {
		g.err = err
		return 0, err
	}
	if len(chunk) == 0 {
		return len(b), nil
	}
	if g.hold {
		g.buf.Write(chunk)
		return len(b), nil
	}
	if !g.committed {
		g.committed = true
		g.x.w.WriteHeader(http.StatusOK)
	}
	if _, err := g.x.w.Write(chunk); err != nil {
		return 0, err
	}
	return len(b), nil
}

func (g *guardWriter) Flush() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.hold && g.committed {
		g.x.w.Flush()
	}
}

func (g *guardWriter) bypass() {
	g.mu.Lock()
	g.passed = true
	g.mu.Unlock()
}

func (g *guardWriter) blocked() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// Runs the final response hook flush for streaming answers before [DONE] is written.
func (g *guardWriter) endStream(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.hold || g.passed || g.err != nil {
		return g.err
	}
	g.passed = true
	tail, err := g.x.chunk(ctx, nil, true)
	if err != nil {
		g.err = err
		return err
	}
	if len(tail) > 0 {
		if !g.committed {
			g.committed = true
			g.x.w.WriteHeader(http.StatusOK)
		}
		_, _ = g.x.w.Write(tail)
		g.x.w.Flush()
	}
	return nil
}

// Commits a buffered non-streaming response after running the final response hook flush.
func (g *guardWriter) finishWhole(ctx context.Context, failed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.hold {
		return
	}
	if g.err == nil && !g.passed && !failed {
		g.passed = true
		tail, err := g.x.chunk(ctx, nil, true)
		if err != nil {
			g.err = err
		} else if len(tail) > 0 {
			g.buf.Write(tail)
		}
	}
	if g.err != nil {
		g.x.resp.Err = g.err
		if g.x.t.Error == "" {
			g.x.t.Error = g.err.Error()
		}
		g.x.fail(g.err)
		return
	}
	maps.Copy(g.x.w.Header(), g.hdr)
	status := g.status
	if status == 0 {
		status = http.StatusOK
	}
	g.x.w.WriteHeader(status)
	if g.buf.Len() > 0 {
		_, _ = g.x.w.Write(g.buf.Bytes())
	}
}

// Combines a pre-read prefix with the original body closer when an error body is inspected and kept as is
type readCloser struct {
	io.Reader
	io.Closer
}

// Opens the runtime's answer to one rendered round, the first round relayed or tried down the decision's endpoints
func (x *exchange) openRound(ctx context.Context, req *chat.Request, path string, body []byte, round int) (*http.Response, error) {
	out := &upstream{method: http.MethodPost, path: path, body: body, stream: x.streams(req), header: x.runtimeHeaders()}
	if round > 0 {
		resp, _, err := x.attempt(ctx, out, []datalayer.Endpoint{x.served})
		return resp, err
	}
	var resp *http.Response
	var ep datalayer.Endpoint
	var err error
	if pre := x.prefill(); pre != nil && (req.Kind == chat.Chat || req.Kind == chat.Generate) {
		resp, ep, err = x.relay(ctx, out, pre)
	} else {
		resp, ep, err = x.attempt(ctx, out, x.dec.Endpoints)
		// A body for the Responses API names no stream_options, so nothing it is answered says how the provider takes them
		if err == nil && req.Stream && !req.NoStreamOptions && x.upstream == v1.ApiFlavor_API_FLAVOR_OPENAI && out.path != chat.OpenAIResponses && x.streamOptionsDoubted(resp.StatusCode) {
			// The round goes once more rendered without the option
			io.Copy(io.Discard, io.LimitReader(resp.Body, drainMost))
			resp.Body.Close()
			x.fellBack(ep, resp.Status+" with stream_options", true)
			req.NoStreamOptions = true
			if out.path, out.body, err = x.runtime.Render(req); err != nil {
				return nil, err
			}
			x.sent, x.sentPath = out.body, out.path
			if resp, ep, err = x.attempt(ctx, out, x.dec.Endpoints); err == nil && resp.StatusCode < http.StatusBadRequest {
				x.streamOptionsRefusedBy()
			}
		}
		// An unverified OpenAI organization or a model refusing reasoning.summary fails 400 when summary is requested;
		// retry once without summary while keeping any other 400 error untouched
		if err == nil && out.path == chat.OpenAIResponses && !req.NoReasoningSummary && resp.StatusCode == http.StatusBadRequest && chat.HasReasoningSummary(req) {
			raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			if rerr == nil && summaryRefused(raw) {
				io.Copy(io.Discard, io.LimitReader(resp.Body, drainMost))
				resp.Body.Close()
				x.fellBack(ep, resp.Status+" with reasoning.summary", true)
				x.reasoningSummaryRefusedBy()
				req.NoReasoningSummary = true
				if out.path, out.body, err = x.runtime.Render(req); err != nil {
					return nil, err
				}
				x.sent, x.sentPath = out.body, out.path
				resp, ep, err = x.attempt(ctx, out, x.dec.Endpoints)
			} else {
				resp.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(raw), resp.Body), Closer: resp.Body}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := x.received(ctx, resp, ep); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// Asks the model round by round, running the tools it calls, until it answers or calls one of the client's
func (x *exchange) rounds(ctx context.Context, req *chat.Request) {
	t, sink := x.t, x.sink
	defer sink.close()
	var out chat.Writer
	var gw *guardWriter
	var failed, aborted bool
	hearsAudio := x.upstream == v1.ApiFlavor_API_FLAVOR_OPENAI && slices.Contains(x.route.GetStatus().GetInventory().GetModalities(), "audio")
	fail := func(f chat.Failure) {
		failed = true
		if t.Error == "" {
			t.Error = f.Message
		}
		if out == nil {
			x.refuse(f)
			return
		}
		if gw != nil {
			gw.bypass()
		}
		out.Write(chat.Event{Kind: chat.Failed, Failure: &f})
	}
	total := &chat.Result{Model: x.model}
	clientTurns := len(req.Messages)
	var prev *chat.Message
	if clientTurns > 0 {
		last := req.Messages[clientTurns-1]
		prev = &last
	}
	var allSaid strings.Builder
	req.NoStreamOptions = x.streamOptionsRefused()
	req.NoReasoningSummary = x.reasoningSummaryRefused()
	for round := 0; ; round++ {
		if round >= maxToolRounds {
			fail(chat.Failure{Status: http.StatusBadGateway, Code: chat.CodeUpstream, Message: "tool call loop exceeded maximum rounds"})
			break
		}
		path, body, err := x.runtime.Render(req)
		if err != nil {
			fail(chat.FailureOf(err))
			break
		}
		x.sent, x.sentPath = body, path
		resp, err := x.openRound(ctx, req, path, body, round)
		if err != nil {
			x.resp.Err = err
			fail(x.g.refusal(err, x.model, x.route, x.pool.ID))
			break
		}
		if out == nil && resp.StatusCode < http.StatusMultipleChoices {
			var dest http.ResponseWriter = x.w
			if x.dec != nil {
				gw = newGuardWriter(ctx, x, req.Stream)
				dest = gw
			}
			out = x.client.Answer(dest, req, x.model)
		}
		var said strings.Builder
		res, err := x.round(resp, req, func(ev chat.Event) error {
			if ev.Kind == chat.Said && ev.Choice == 0 {
				said.WriteString(ev.Text)
			}
			sink.event(ev)
			return out.Write(ev)
		})
		if round == 0 {
			x.firstRound(res)
			if res != nil {
				total.PromptTokenIDs = res.PromptTokenIDs
			}
		}
		allSaid.WriteString(said.String())
		if err != nil {
			if gw != nil && gw.blocked() != nil {
				gerr := gw.blocked()
				x.resp.Err = gerr
				if t.Error == "" {
					t.Error = gerr.Error()
				}
				aborted = true
				break
			}
			x.resp.Err = err
			switch {
			case errors.Is(ctx.Err(), context.DeadlineExceeded):
				fail(upstreamFailure(x.model, ctx.Err()))
			case ctx.Err() != nil:
				t.Stop, t.Error = "cancelled", "client disconnected"
			default:
				fail(upstreamFailure(x.model, err))
			}
			break
		}
		if total.ID == "" {
			total.ID = res.ID
		}
		total.Usage.In, total.Usage.Out, total.Stop, total.Extra = total.Usage.In+res.Usage.In, total.Usage.Out+res.Usage.Out, res.Stop, mergeExtra(total.Extra, res.Extra)
		total.Usage.Cached += res.Usage.Cached
		total.Usage.DraftOffered, total.Usage.DraftAccepted = total.Usage.DraftOffered+res.Usage.DraftOffered, total.Usage.DraftAccepted+res.Usage.DraftAccepted
		mergeRoundTimings(&total.Usage, res.Usage, round == 0)
		total.Usage.Rounds = append(total.Usage.Rounds, res.Usage.RoundsOrSelf()...)
		total.More = nil
		for _, m := range res.More {
			mc := *m
			total.More = append(total.More, &mc)
		}
		if len(res.ToolCalls) > 0 {
			sink.mark()
		}
		var runs []*chat.Run
		var held []chat.ToolCall
		for _, c := range res.ToolCalls {
			pl, mine := x.plan.lookup(c.Name)
			if !mine || x.plan.handsBack(pl) {
				held = append(held, c)
				continue
			}
			run := x.plan.run(ctx, c)
			runs = append(runs, run)
			total.Runs = append(total.Runs, run)
			t.ToolCalls = append(t.ToolCalls, traceRun(run))
			if err := out.Write(chat.Event{Kind: chat.Ran, Run: run}); err != nil {
				aborted = true
				break
			}
		}
		if aborted {
			break
		}
		var parts []chat.Part
		if res.Thinking != "" {
			parts = append(parts, chat.Part{Type: "thinking", Text: res.Thinking})
		}
		if said.Len() > 0 {
			parts = append(parts, chat.Part{Type: "text", Text: said.String()})
		}
		if len(runs) == 0 || len(held) > 0 {
			for i, c := range held {
				if err := out.Write(chat.Event{Kind: chat.Called, Choice: res.Choice, Index: i, Tool: &chat.ToolCall{ID: c.ID, Name: c.Name, Args: c.Args}}); err != nil {
					aborted = true
					break
				}
			}
			if !aborted {
				for _, m := range res.More {
					for i, c := range m.ToolCalls {
						if err := out.Write(chat.Event{Kind: chat.Called, Choice: m.Choice, Index: i, Tool: &chat.ToolCall{ID: c.ID, Name: c.Name, Args: c.Args}}); err != nil {
							aborted = true
							break
						}
					}
					if aborted {
						break
					}
				}
			}
			if aborted {
				break
			}
			total.ToolCalls = held
			if !x.modes.ghost && (len(req.Messages) > clientTurns || len(runs) > 0) {
				x.keepRounds(req, clientTurns, prev, allSaid.String(), parts, runs, held, hearsAudio)
			}
			if err := out.Write(chat.Event{Kind: chat.Stopped, Res: total}); err != nil {
				if gw != nil && gw.blocked() != nil {
					aborted = true
				} else if _, ok := errors.AsType[*chat.ToolArgsError](err); ok {
					fail(chat.Failure{Status: http.StatusBadGateway, Code: chat.CodeUpstream, Message: "upstream: " + err.Error()})
				}
			}
			break
		}
		req.Messages = append(append(req.Messages, chat.Message{Role: "assistant", Parts: parts, ToolCalls: res.ToolCalls}), toolTurns(runs, hearsAudio)...)
		// A forced first call has been made, the rest of the turn is the model's
		if req.ToolChoice != "" && req.ToolChoice != "auto" && req.ToolChoice != "none" {
			req.ToolChoice = "auto"
		}
	}
	sink.result(total)
	if gw != nil && !gw.hold && !aborted && !failed {
		if err := gw.endStream(ctx); err != nil {
			x.resp.Err = err
			if t.Error == "" {
				t.Error = err.Error()
			}
		}
	}
	if out != nil {
		out.Close()
	}
	if gw != nil {
		if gw.hold {
			gw.finishWhole(ctx, failed || aborted)
		} else if gerr := gw.blocked(); gerr != nil {
			x.resp.Err = gerr
			if t.Error == "" {
				t.Error = gerr.Error()
			}
			if !gw.committed {
				x.fail(gerr)
			} else if event, err := x.client.StreamFailure(chat.StreamAt{Path: x.r.URL.Path, Model: x.model}, x.g.refusal(gerr, x.model, x.route, x.pool.ID)); err == nil {
				_, _ = x.w.Write(event)
				x.w.Flush()
			}
		}
	}
}

// Takes the first round's timing and tokens for the director, tool rounds left out of latency learning
func (x *exchange) firstRound(res *chat.Result) {
	x.resp.FinishedAt = x.g.clock.Now()
	if !x.sink.first.IsZero() {
		x.resp.FirstTokenAt = x.sink.first
	}
	if res != nil {
		x.resp.PromptTokens, x.resp.OutputTokens, x.resp.CachedTokens = res.Usage.In, res.Usage.Out, res.Usage.Cached
		x.sink.firstRound(res.Usage)
	}
}

// The planned tool of a name, false for a client tool or a request with no plan
func (p *toolPlan) lookup(name string) (*planned, bool) {
	if p == nil {
		return nil, false
	}
	pl, ok := p.tools[name]
	return pl, ok
}

// Keeps the answer's tool rounds, the final turn carrying the calls it ran before those handed back
func (x *exchange) keepRounds(req *chat.Request, clientTurns int, prev *chat.Message, text string, parts []chat.Part, runs []*chat.Run, held []chat.ToolCall, hearsAudio bool) {
	if x.modes.ghost {
		return
	}
	before := append([]chat.Message(nil), req.Messages[clientTurns:]...)
	final := chat.Message{Role: "assistant", Parts: parts}
	for _, run := range runs {
		final.ToolCalls = append(final.ToolCalls, run.Call)
	}
	heldFrom := len(final.ToolCalls)
	final.ToolCalls = append(final.ToolCalls, held...)
	x.g.rounds.put(roundKey(x.routeName(), prev, text, held), before, final, toolTurns(runs, hearsAudio), heldFrom)
}

// Adds from's fields to into, later values winning
func mergeExtra(into, from map[string]json.RawMessage) map[string]json.RawMessage {
	if len(from) == 0 {
		return into
	}
	if into == nil {
		into = map[string]json.RawMessage{}
	}
	for k, v := range from {
		into[k] = v
	}
	return into
}

// Aggregates runtime eval and decode timings across rounds, preserving exact rates on a single round
// and recomputing weighted throughput when multiple rounds accumulate.
func mergeRoundTimings(total *chat.Usage, round chat.Usage, first bool) {
	if first {
		total.PromptEvalTokens, total.PredictTokens = round.PromptEvalTokens, round.PredictTokens
		total.PromptEvalMs, total.PredictMs = round.PromptEvalMs, round.PredictMs
		total.PromptTokensPerSecond, total.PredictTokensPerSecond = round.PromptTokensPerSecond, round.PredictTokensPerSecond
		return
	}
	total.PromptEvalTokens += round.PromptEvalTokens
	total.PredictTokens += round.PredictTokens
	total.PromptEvalMs += round.PromptEvalMs
	total.PredictMs += round.PredictMs
	if total.PromptEvalMs > 0 && total.PromptEvalTokens > 0 {
		total.PromptTokensPerSecond = float64(total.PromptEvalTokens) * 1000 / total.PromptEvalMs
	} else if total.PromptTokensPerSecond == 0 {
		total.PromptTokensPerSecond = round.PromptTokensPerSecond
	}
	if total.PredictMs > 0 && total.PredictTokens > 0 {
		total.PredictTokensPerSecond = float64(total.PredictTokens) * 1000 / total.PredictMs
	} else if total.PredictTokensPerSecond == 0 {
		total.PredictTokensPerSecond = round.PredictTokensPerSecond
	}
}

// Reads one answer, thinking and text as they arrive, calls and usage whole, the thinking kept on the result
func (x *exchange) round(resp *http.Response, req *chat.Request, emit func(chat.Event) error) (*chat.Result, error) {
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusMultipleChoices {
		raw, _ := io.ReadAll(resp.Body)
		x.sink.refused(raw)
		return nil, x.refusalOf(x.runtime, resp, raw)
	}
	if x.streams(req) {
		var final *chat.Result
		var thinking strings.Builder
		err := x.runtime.ParseStream(resp.Body, func(ev chat.Event) error {
			switch ev.Kind {
			case chat.Started, chat.Said:
				return emit(ev)
			case chat.Thought:
				if ev.Choice == 0 {
					thinking.WriteString(ev.Text)
				}
				return emit(ev)
			case chat.Stopped:
				final = ev.Res
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if final == nil {
			return nil, errors.New("the stream ended without a stop")
		}
		final.Thinking = thinking.String()
		return final, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	res, err := x.runtime.ParseResult(req, raw)
	if err != nil {
		if refusal, ok := errors.AsType[*chat.Failure](err); ok && refusal.Code == "" {
			refusal.Code = chat.CodeOf(refusal.Status, raw)
		}
		return nil, err
	}
	for _, r := range res.All() {
		if r.Thinking != "" {
			if err := emit(chat.Event{Kind: chat.Thought, Text: r.Thinking, Choice: r.Choice}); err != nil {
				return nil, err
			}
		}
		if r.Text != "" || len(r.TokenIDs) > 0 {
			if err := emit(chat.Event{Kind: chat.Said, Text: r.Text, Choice: r.Choice, TokenIDs: r.TokenIDs}); err != nil {
				return nil, err
			}
		}
	}
	return res, nil
}
