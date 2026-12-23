package gateway

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/datalayer"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

const (
	// How long what a pool's servers said of themselves stands before they are asked again.
	speechSaidAge = time.Minute
	// How long one server has to answer.
	speechSaidTimeout = 3 * time.Second
	// The longest a listing or a request waits on servers never asked.
	speechSaidWait = 400 * time.Millisecond
	// The most of an answer that is read.
	maxSpeechSaid = 4 << 20
)

// Credentials a listing is signed with, which a credentials reader may leave out.
type listingCredentials interface {
	Authorizer(ctx context.Context, owner string) func(sourceID string) http.Header
}

// How one route speaks: where, and what its endpoint takes.
type speechSide struct {
	name   string
	pool   datalayer.Pool
	pooled bool
	// What the runtime says the endpoint takes, OpenAI's for one that says nothing.
	static *runtimes.SpeechTraits
	// The same with what the pool's servers said of themselves.
	traits *runtimes.SpeechTraits
}

// How a pool's endpoints speak: what an instance of the pool says, else the route's persisted inventory, else the pool's runtime, else OpenAI's.
func (g *Gateway) poolSide(name string, inv *v1.RuntimeInventory, pool datalayer.Pool, pooled bool) *speechSide {
	out := &speechSide{name: name, pool: pool, pooled: pooled}
	if pooled {
		if s, ok := g.instances.(speechInstances); ok {
			for _, ep := range g.store.Endpoints(pool.ID, nil) {
				if out.static = s.Speech(ep.Labels()[datalayer.LabelInstance]); out.static != nil {
					break
				}
			}
		}
	}
	if out.static == nil && inv.GetAudio().GetSpeech() != nil {
		out.static = runtimes.SpeechTraitsFromProto(inv.GetAudio().GetSpeech())
		if pooled && pool.Runtime != "" {
			if r, ok := g.runtimes.(speechRuntimes); ok {
				if rtTraits := r.Speech(pool.Runtime, pool.Model); rtTraits != nil {
					out.static.Queries = rtTraits.Queries
				}
			}
		}
	}
	if pooled && out.static == nil && pool.Runtime != "" {
		if r, ok := g.runtimes.(speechRuntimes); ok {
			out.static = r.Speech(pool.Runtime, pool.Model)
		}
	}
	if out.static == nil {
		out.static = runtimes.OpenAISpeech()
	}
	out.traits = g.said.kept(out)
	return out
}

func (g *Gateway) side(rt *v1.Route) *speechSide {
	pool, ok := g.routePool(rt)
	return g.poolSide(rt.GetName(), rt.GetStatus().GetInventory(), pool, ok)
}

// How the route of a name speaks, as OpenAI's does for a name no route bears.
func (g *Gateway) sideOf(name string) *speechSide {
	if rt, ok := g.pools.Route(name); ok {
		return g.side(rt)
	}
	return g.poolSide(name, nil, datalayer.Pool{}, false)
}

func (g *Gateway) readyRoutes() []*v1.Route {
	var out []*v1.Route
	for _, rt := range g.pools.Routes() {
		if rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_READY {
			out = append(out, rt)
		}
	}
	return out
}

func (g *Gateway) speaking() []*v1.Route {
	return slices.DeleteFunc(g.readyRoutes(), func(rt *v1.Route) bool {
		return !slices.Contains(g.capabilities(rt), runtimes.CapabilitySpeech)
	})
}

// The ready routes that transcribe: the ones with a transcription endpoint, then the chat models that hear.
func (g *Gateway) transcribing() (native, hearing []*v1.Route) {
	for _, rt := range g.readyRoutes() {
		switch {
		case g.transcribes(rt):
			native = append(native, rt)
		case g.hears(rt):
			hearing = append(hearing, rt)
		}
	}
	return native, hearing
}

// Fills a side's traits with what its pool's servers said of themselves. Servers never asked are waited on until
// the time given, and so are ones whose answers have aged when the caller wants them fresh.
func (g *Gateway) ask(v *speechSide, until time.Time, fresh bool) {
	v.traits = v.static
	if !v.pooled || len(v.static.Queries) == 0 {
		return
	}
	v.traits = g.said.of(g, v, until, fresh)
}

// The voices a route speaks in by itself.
func (g *Gateway) own(v *speechSide, until time.Time, fresh bool) []*v1.ModelVoice {
	g.ask(v, until, fresh)
	return v.traits.Voices
}

func lists(own []*v1.ModelVoice, name string) bool {
	return slices.ContainsFunc(own, func(o *v1.ModelVoice) bool { return o.GetName() == name })
}

// Whether a route speaks in a name by itself: one it lists, or any name on an endpoint that lists none.
func (v *speechSide) names(own []*v1.ModelVoice, name string) bool {
	return lists(own, name) || v.traits.AnyVoice && len(own) == 0
}

// Whether a route can speak in a kept voice.
func (v *speechSide) speaksIn(own []*v1.ModelVoice, kept *v1.Voice) bool {
	if m := kept.GetModel(); m != "" && m != v.name {
		return false
	}
	if kept.GetKind() == v1.VoiceKind_VOICE_KIND_PRESET {
		return v.names(own, kept.GetPreset())
	}
	return v.traits.Reference
}

// The voice of its own a route speaks a request in that names none: the name given where it speaks in it, else its
// first. None for a route that speaks from a clip, which holds a voice for each caller.
func (v *speechSide) fallback(own []*v1.ModelVoice, named string) string {
	if named != "" && v.names(own, named) {
		return named
	}
	if v.traits.Reference || len(own) == 0 {
		return ""
	}
	return own[0].GetName()
}

// The default voice of Settings and the voice kept under its name for an account, nil when none is.
func (g *Gateway) settingsVoice(ctx context.Context, account db.ChatOwner) (string, *v1.Voice) {
	d := strings.TrimSpace(g.voiceDefaults().GetVoice())
	if d == "" || g.voices == nil {
		return d, nil
	}
	if kept, err := g.voices.Get(ctx, account, d); err == nil {
		return d, kept
	}
	return d, nil
}

// The voice a request naming none is spoken in on a route.
func (g *Gateway) defaultVoice(ctx context.Context, account db.ChatOwner, v *speechSide, own []*v1.ModelVoice) string {
	d, kept := g.settingsVoice(ctx, account)
	if kept == nil {
		return v.fallback(own, d)
	}
	if v.speaksIn(own, kept) {
		return kept.GetName()
	}
	return v.fallback(own, "")
}

// The name of its own a route is asked to speak in for a request left naming no voice.
func (g *Gateway) ownDefault(ctx context.Context, account db.ChatOwner, v *speechSide, own []*v1.ModelVoice) string {
	d, kept := g.settingsVoice(ctx, account)
	if kept != nil {
		d = ""
	}
	return v.fallback(own, d)
}

// The ready routes that speak, each with what its endpoint takes.
func (g *Gateway) SpeechRoutes() []*v1.SpeechRoute {
	if g == nil {
		return nil
	}
	var sides []*speechSide
	keep := map[datalayer.PoolID]bool{}
	for _, rt := range g.speaking() {
		v := g.side(rt)
		sides = append(sides, v)
		keep[v.pool.ID] = true
	}
	g.said.keep(keep)
	// Every pool is asked at once, so the slowest is all a listing waits for
	for _, v := range sides {
		g.ask(v, time.Time{}, true)
	}
	until := time.Now().Add(speechSaidWait)
	shared := chats.OwnerOf(auth.Identity{})
	out := make([]*v1.SpeechRoute, 0, len(sides))
	for _, v := range sides {
		own := g.own(v, until, true)
		t := v.traits
		out = append(out, &v1.SpeechRoute{
			Name: v.name, Voices: own, DefaultVoice: g.defaultVoice(context.Background(), shared, v, own), Runtime: v.pool.Runtime,
			Reference: t.Reference, Transcript: t.Reference && t.Transcript, Instructions: t.Instructions, AnyVoice: t.AnyVoice,
			Params: t.Params, Languages: t.Languages,
		})
	}
	return out
}

// The ready routes that transcribe, the ones with a transcription endpoint first.
func (g *Gateway) Transcribers() []*v1.TranscriptionRoute {
	if g == nil {
		return nil
	}
	native, hearing := g.transcribing()
	out := make([]*v1.TranscriptionRoute, 0, len(native)+len(hearing))
	for _, rt := range native {
		t := &v1.TranscriptionRoute{Name: rt.GetName(), Native: true}
		if traits := g.routeTranscription(rt); traits != nil {
			t.Translates, t.Streams, t.Timestamps, t.Languages = traits.Translates, traits.Streams, traits.Timestamps, traits.Languages
		}
		out = append(out, t)
	}
	for _, rt := range hearing {
		out = append(out, &v1.TranscriptionRoute{Name: rt.GetName()})
	}
	for _, t := range out {
		if rt, ok := g.pools.Route(t.GetName()); ok {
			if pool, ok := g.routePool(rt); ok {
				t.Runtime = pool.Runtime
			}
		}
	}
	return out
}

// The route that speaks when a request names none: the one Settings name when ready, else the first ready one. With
// none ready, one whose model is not serving now, which the request starts where its slot unloaded it.
func (g *Gateway) DefaultSpeechRoute() string {
	if g == nil {
		return ""
	}
	speaks := func(rt *v1.Route) bool { return slices.Contains(g.capabilities(rt), runtimes.CapabilitySpeech) }
	named := g.voiceDefaults().GetSpeechModel()
	return firstOf(pick(g.speaking(), named), pick(g.resting(speaks), named))
}

// The route that transcribes when a request names none: the one Settings name when ready, else the first with a
// transcription endpoint, else the first audio chat model. With none ready, one whose model is not serving now,
// which the request starts where its slot unloaded it.
func (g *Gateway) DefaultTranscriptionRoute() string {
	if g == nil {
		return ""
	}
	native, hearing := g.transcribing()
	named := g.voiceDefaults().GetTranscriptionModel()
	return firstOf(pick(append(native, hearing...), named), pick(g.resting(g.transcribes), named), pick(g.resting(g.hears), named))
}

// The route of a name among routes, else the first of them, empty when there are none.
func pick(routes []*v1.Route, named string) string {
	if named != "" && slices.ContainsFunc(routes, func(rt *v1.Route) bool { return rt.GetName() == named }) {
		return named
	}
	if len(routes) > 0 {
		return routes[0].GetName()
	}
	return ""
}

// The routes that do something and serve nothing now: their model is unloaded, still loading, or failed. A request to
// one starts its model again where it can be, and is told why where it cannot.
func (g *Gateway) resting(does func(*v1.Route) bool) []*v1.Route {
	var out []*v1.Route
	for _, rt := range g.pools.Routes() {
		if rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_PENDING && does(rt) {
			out = append(out, rt)
		}
	}
	return out
}

// What pools' servers said of their speech endpoints, kept by pool so no server is asked more than once in a
// while and nothing waits long on a slow one.
type speechSaid struct {
	mu      sync.Mutex
	entries map[datalayer.PoolID]*saidEntry
}

type saidEntry struct {
	// The route's traits with the servers' answers read into them, nil until one answered.
	traits *runtimes.SpeechTraits
	// The endpoints asked, and when.
	from string
	at   time.Time
	// Closed when the asking under way ends, nil while none is.
	asking chan struct{}
}

// A side's traits with what its pool's servers last said, asking nobody.
func (l *speechSaid) kept(v *speechSide) *runtimes.SpeechTraits {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.entries[v.pool.ID]; e != nil && e.traits != nil {
		return e.traits
	}
	return v.static
}

// Forgets pools no route speaks through any longer.
func (l *speechSaid) keep(pools map[datalayer.PoolID]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, e := range l.entries {
		if !pools[id] && e.asking == nil {
			delete(l.entries, id)
		}
	}
}

// A side's traits with what its pool's ready endpoints said. An answer kept from the same endpoints is returned at
// once and asked for again behind it once aged.
func (l *speechSaid) of(g *Gateway, v *speechSide, until time.Time, fresh bool) *runtimes.SpeechTraits {
	eps := g.store.Endpoints(v.pool.ID, func(ep datalayer.Endpoint) bool { return ep.Ready() })
	addrs := make([]string, len(eps))
	for i, ep := range eps {
		addrs[i] = ep.Address().String()
	}
	slices.Sort(addrs)
	from := strings.Join(addrs, ",")
	l.mu.Lock()
	if l.entries == nil {
		l.entries = map[datalayer.PoolID]*saidEntry{}
	}
	e := l.entries[v.pool.ID]
	if e == nil {
		e = &saidEntry{}
		l.entries[v.pool.ID] = e
	}
	aged := time.Since(e.at) > speechSaidAge
	if len(eps) > 0 && (e.from != from || aged) && e.asking == nil {
		e.asking = make(chan struct{})
		go l.ask(g, e, v, addrs, from)
	}
	asking, known := e.asking, e.from == from && !(aged && fresh)
	l.mu.Unlock()
	if wait := time.Until(until); !known && asking != nil && wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-asking:
		case <-timer.C:
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.traits != nil {
		return e.traits
	}
	return v.static
}

// Asks the pool's first endpoint that answers each of the route's queries and keeps what they say.
func (l *speechSaid) ask(g *Gateway, e *saidEntry, v *speechSide, addrs []string, from string) {
	ctx, cancel := context.WithTimeout(context.Background(), speechSaidTimeout)
	defer cancel()
	header := g.listingHeader(ctx, v.pool)
	merged := *v.static
	merged.Params, merged.Members = slices.Clone(v.static.Params), slices.Clone(v.static.Members)
	bodies := make([][]byte, len(v.static.Queries))
	var wg sync.WaitGroup
	for i, q := range v.static.Queries {
		wg.Go(func() {
			for _, addr := range addrs {
				body, err := g.getSaid(ctx, v.pool, addr, q.Path, header)
				if err != nil {
					g.log.Debug("speech endpoint not described", "pool", string(v.pool.ID), "endpoint", addr, "path", q.Path, "err", err)
					continue
				}
				bodies[i] = body
				return
			}
		})
	}
	wg.Wait()
	answered := false
	for i, q := range v.static.Queries {
		if bodies[i] != nil {
			q.Read(bodies[i], &merged)
			answered = true
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if answered || e.from != from {
		e.traits = &merged
	}
	e.from, e.at = from, time.Now()
	close(e.asking)
	e.asking = nil
}

// The headers a pool's servers are asked with: for a provider's, the daemon's own credential for its source.
func (g *Gateway) listingHeader(ctx context.Context, pool datalayer.Pool) http.Header {
	out := http.Header{}
	if signer, ok := g.creds.(listingCredentials); ok {
		if sourceID, _, named := providerModel(pool.Model); named {
			if signed := signer.Authorizer(ctx, auth.ProviderDaemon)(sourceID); signed != nil {
				out = signed.Clone()
			}
		}
	}
	out.Set("Accept", "application/json")
	return out
}

func (g *Gateway) getSaid(ctx context.Context, pool datalayer.Pool, addr, path string, header http.Header) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header = header.Clone()
	proto := datalayer.AppProtocolHTTP
	if pool.AppProtocol == datalayer.AppProtocolH2C {
		proto = datalayer.AppProtocolH2C
	}
	resp, err := g.transport(proto, 0, idleUncapped).RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSpeechSaid))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("answered %d", resp.StatusCode)
	}
	return raw, nil
}
