package services

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/mesh"
	"github.com/lotekrelay/nebu/internal/notify"
	"github.com/lotekrelay/nebu/internal/pools"
	"github.com/lotekrelay/nebu/internal/settings"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/formats/all"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
)

// A provider that lists fixed hits by offset and applies no filter, as catalogs without format or
// kind parameters do
type listingSource struct {
	id   string
	hits []*v1.SearchHit
	mu   sync.Mutex
	seen []*v1.SearchRequest
}

func (s *listingSource) Spec() *v1.Source {
	return &v1.Source{Id: s.id, Kind: v1.SourceKind_SOURCE_KIND_LOCAL}
}
func (s *listingSource) Capabilities(context.Context) *v1.SourceCapabilities {
	return &v1.SourceCapabilities{Browse: true, Search: true, Paginate: true}
}
func (s *listingSource) Search(_ context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	s.mu.Lock()
	s.seen = append(s.seen, req)
	s.mu.Unlock()
	return sources.Page(s.hits, req, sources.Limit(req, 30, 100)), nil
}
func (s *listingSource) Resolve(context.Context, string, string) (*v1.Model, error) {
	return nil, sources.ErrUnsupported
}
func (s *listingSource) Revisions(context.Context, string) ([]*v1.Revision, error) {
	return nil, sources.ErrUnsupported
}
func (s *listingSource) Card(context.Context, string, string) (*v1.ModelCard, error) {
	return nil, sources.ErrUnsupported
}
func (s *listingSource) Open(context.Context, *v1.Model, *v1.Artifact) (sources.Blob, error) {
	return nil, sources.ErrUnsupported
}

func hit(repo, library string, tags ...string) *v1.SearchHit {
	return &v1.SearchHit{Repo: repo, Library: library, Tags: tags}
}

func newCatalog(t *testing.T, srcs ...sources.Source) *SourceService {
	t.Helper()
	fmts, err := all.Registry()
	if err != nil {
		t.Fatal(err)
	}
	rts, err := runtimes.New(runtimes.All())
	if err != nil {
		t.Fatal(err)
	}
	return NewSourceService(&sources.Manager{Registry: sources.NewRegistry(srcs...)}, nil, fmts, rts)
}

func repos(resp *v1.SearchResponse) string {
	var out []string
	for _, h := range resp.GetHits() {
		out = append(out, h.GetRepo())
	}
	return strings.Join(out, ",")
}

// A runtime filter reaches providers as the formats and kind it serves, and the daemon fetches
// pages until it can fill one with matching hits.
func TestSearchFillsPagesForRuntime(t *testing.T) {
	src := &listingSource{id: "hub", hits: []*v1.SearchHit{
		hit("a/one", "gguf", "gguf"),
		hit("a/sd", "diffusers", "text-to-image", "safetensors"),
		hit("a/hf", "transformers", "safetensors"),
		hit("a/two", "gguf", "gguf"),
		hit("a/blank", ""),
		hit("a/sdxl", "diffusers", "text-to-image", "safetensors"),
		hit("a/three", "gguf", "gguf"),
	}}
	svc := newCatalog(t, src)
	search := func(filters map[string]string, limit uint32, cursor string) *v1.SearchResponse {
		t.Helper()
		resp, err := svc.Search(context.Background(), connect.NewRequest(&v1.SearchRequest{SourceId: "hub", Limit: limit, Cursor: cursor, Filters: filters}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg
	}
	page := search(map[string]string{sources.FacetRuntime: "llamacpp"}, 2, "")
	if repos(page) != "a/one,a/two" || page.GetNextCursor() != strconv.Itoa(4) || page.GetTotal() != 0 {
		t.Fatalf("first page %s next %q total %d", repos(page), page.GetNextCursor(), page.GetTotal())
	}
	if len(src.seen) != 2 {
		t.Fatalf("two provider pages fill one page of two, got %d", len(src.seen))
	}
	for _, req := range src.seen {
		if req.GetFilters()[sources.FacetFormat] != "gguf" || req.GetFilters()[sources.FacetKind] != "language" || req.GetFilters()[sources.FacetRuntime] != "" {
			t.Fatalf("providers see the runtime as its formats and kind, got %v", req.GetFilters())
		}
	}
	page = search(map[string]string{sources.FacetRuntime: "llamacpp"}, 2, page.GetNextCursor())
	if repos(page) != "a/three" || page.GetNextCursor() != "" {
		t.Fatalf("last page %s next %q", repos(page), page.GetNextCursor())
	}
	// Every hit is stamped with what runs it.
	for _, h := range page.GetHits() {
		if h.GetKind() != v1.ModelKind_MODEL_KIND_LANGUAGE || strings.Join(h.GetFormats(), ",") != "gguf" || h.GetRuntimes() == 0 {
			t.Fatalf("stamp %+v", h)
		}
	}
	// Formats and kinds outside the runtime ask for nothing.
	src.seen = nil
	if page := search(map[string]string{sources.FacetRuntime: "llamacpp", sources.FacetFormat: "safetensors"}, 2, ""); len(page.GetHits()) != 0 || len(src.seen) != 0 {
		t.Fatalf("a contradiction fetches nothing, got %v after %d requests", page, len(src.seen))
	}
	if page := search(map[string]string{sources.FacetRuntime: "sdcpp", sources.FacetKind: "language"}, 2, ""); len(page.GetHits()) != 0 || len(src.seen) != 0 {
		t.Fatalf("a contradiction fetches nothing, got %v after %d requests", page, len(src.seen))
	}
	// A runtime with several formats narrows explicit ones to those it serves.
	page = search(map[string]string{sources.FacetRuntime: "sdcpp", sources.FacetFormat: "diffusers,gguf,nemo"}, 5, "")
	if repos(page) != "a/sd,a/sdxl" || src.seen[0].GetFilters()[sources.FacetFormat] != "diffusers,gguf" || src.seen[0].GetFilters()[sources.FacetKind] != "diffusion" {
		t.Fatalf("sdcpp page %s filters %v", repos(page), src.seen[0].GetFilters())
	}
	// Several runtimes ask for what any one of them serves
	src.seen = nil
	page = search(map[string]string{sources.FacetRuntime: "llamacpp,sdcpp"}, 7, "")
	if repos(page) != "a/one,a/sd,a/two,a/sdxl,a/three" {
		t.Fatalf("two runtimes page %s", repos(page))
	}
	if got := src.seen[0].GetFilters(); got[sources.FacetKind] != "language,diffusion" || got[sources.FacetRuntime] != "" || !strings.Contains(got[sources.FacetFormat], "diffusers") || !strings.Contains(got[sources.FacetFormat], "gguf") {
		t.Fatalf("providers see two runtimes as the formats and kinds of both, got %v", got)
	}
	if page := search(map[string]string{sources.FacetRuntime: "llamacpp,vllm", sources.FacetKind: "diffusion"}, 2, ""); len(page.GetHits()) != 0 {
		t.Fatalf("runtimes serving none of the kinds asked for fetch nothing, got %s", repos(page))
	}
	// Unfiltered listings keep the provider's count.
	if page := search(nil, 3, ""); len(page.GetHits()) != 3 || page.GetTotal() != 7 || page.GetNextCursor() != "3" {
		t.Fatalf("plain page %v", page)
	}
	if _, err := svc.Search(context.Background(), connect.NewRequest(&v1.SearchRequest{SourceId: "hub", Filters: map[string]string{sources.FacetRuntime: "bogus"}})); err == nil {
		t.Fatal("an unknown runtime is refused")
	}
	if _, err := svc.Search(context.Background(), connect.NewRequest(&v1.SearchRequest{SourceId: "hub", Filters: map[string]string{sources.FacetKind: "audio"}})); err == nil {
		t.Fatal("an unknown kind is refused")
	}
}

func TestSettingsTestWebhookResolvesStoredURL(t *testing.T) {
	ctx := context.Background()
	var hits atomic.Int32
	var gotPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotPath.Store(r.URL.RequestURI())
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	rawURL := srv.URL + "/hook?token=secret-webhook-token"
	redactedURL := redact.URL(rawURL)
	if redactedURL == rawURL {
		t.Fatalf("expected redacted URL to differ from raw URL")
	}

	database := openDB(t)
	mgr := &settings.Manager{DB: database, Events: events.New()}
	if err := mgr.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Update(ctx, &v1.Settings{
		Notifications: &v1.Notifications{
			Webhooks: []*v1.Webhook{{
				Id:      "wh-1",
				Name:    "alerts",
				Url:     rawURL,
				Enabled: true,
				Events:  []v1.NotifyEvent{v1.NotifyEvent_NOTIFY_EVENT_MODEL_FAILED},
			}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	notifier := &notify.Notifier{Log: slog.New(slog.DiscardHandler)}
	svc := NewSettingsService(mgr, notifier)

	// Empty URL with stored webhook ID resolves stored raw URL.
	if _, err := svc.TestWebhook(ctx, connect.NewRequest(&v1.TestWebhookRequest{
		Webhook: &v1.Webhook{Id: "wh-1", Name: "alerts", UrlSet: true},
	})); err != nil {
		t.Fatalf("TestWebhook with empty URL failed: %v", err)
	}
	if got := gotPath.Load(); got != "/hook?token=secret-webhook-token" {
		t.Fatalf("TestWebhook empty URL hit %v", got)
	}

	// Redacted URL echoed back from GetSettings also resolves stored raw URL.
	if _, err := svc.TestWebhook(ctx, connect.NewRequest(&v1.TestWebhookRequest{
		Webhook: &v1.Webhook{Id: "wh-1", Name: "alerts", Url: redactedURL, UrlSet: true},
	})); err != nil {
		t.Fatalf("TestWebhook with redacted URL failed: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("expected 2 webhook deliveries, got %d", hits.Load())
	}
}

func TestMeshServiceGetMeshAndInstanceSanitize(t *testing.T) {
	ctx := context.Background()
	database := openDB(t)
	const (
		hfTok  = "hf_GetMeshSecretToken123456789"
		apiKey = "mesh-formation-api-key"
	)
	f := &v1.Formation{
		Id:    "f-secret",
		Name:  "mesh-llm",
		State: v1.FormationState_FORMATION_STATE_STOPPED,
		Error: "Authorization: Bearer " + hfTok,
		Request: &v1.RunRequest{
			Params: map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"},
			Args:   "--api-key " + apiKey,
		},
		Seats: []*v1.Seat{{
			NodeId: "n1",
			Role:   "head",
			Error:  "Authorization: Bearer " + hfTok,
			Memory: &v1.MemoryPlan{Params: map[string]string{"env.HF_TOKEN": hfTok}},
			Ranks:  []*v1.InstanceRank{{Rank: 0, Command: []string{"llama-server", "--api-key", apiKey}}},
		}},
		Plan: &v1.FormationPlan{
			Memory: &v1.MemoryPlan{Params: map[string]string{"env.HF_TOKEN": hfTok}},
		},
	}
	if err := database.PutFormation(ctx, f); err != nil {
		t.Fatal(err)
	}
	bus := events.New()
	log := slog.New(slog.DiscardHandler)
	pm, err := pools.New(ctx, pools.Options{DB: database, Events: bus, NodeID: "n1", Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pm.Close() })
	blobs, err := store.Open(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	mm := &mesh.Manager{
		DB:        database,
		Host:      host.New(nil, nil, time.Minute),
		Installs:  &installs.Manager{DB: database},
		Store:     blobs,
		Pools:     pm,
		Registrar: pm,
		Events:    bus,
		Log:       log,
	}
	if err := mm.Open(ctx); err != nil {
		t.Fatal(err)
	}
	fm := &formations.Manager{DB: database, Mesh: mm, Events: bus, Log: log}
	if err := fm.Open(ctx); err != nil {
		t.Fatal(err)
	}
	msvc := NewMeshService(mm, fm, nil, nil, nil, nil, nil, nil)
	resp, err := msvc.GetMesh(ctx, connect.NewRequest(&v1.GetMeshRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.GetFormations()) != 1 {
		t.Fatalf("expected 1 formation, got %d", len(resp.Msg.GetFormations()))
	}
	got := resp.Msg.GetFormations()[0]
	if got.GetRequest().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		strings.Contains(got.GetRequest().GetArgs(), apiKey) ||
		strings.Contains(got.GetError(), hfTok) ||
		got.GetPlan().GetMemory().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		len(got.GetSeats()) != 1 ||
		got.GetSeats()[0].GetMemory().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		strings.Contains(got.GetSeats()[0].GetError(), hfTok) ||
		strings.Contains(strings.Join(got.GetSeats()[0].GetRanks()[0].GetCommand(), " "), apiKey) {
		t.Fatalf("GetMesh leaked formation secret: %+v", got)
	}

	// Verify instances.Sanitize redacts every instance secret surface, including all MemoryPlan param maps.
	in := instances.Sanitize(&v1.Instance{
		Id:      "i1",
		Params:  map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"},
		Command: []string{"llama-server", "--api-key", apiKey},
		Error:   "failed with " + hfTok,
		Request: &v1.RunRequest{Params: map[string]string{"env.HF_TOKEN": hfTok}, Args: "--api-key " + apiKey},
		Plan: &v1.MemoryPlan{
			Params:            map[string]string{"env.HF_TOKEN": hfTok},
			RequestedParams:   map[string]string{"env.HF_TOKEN": hfTok},
			RecommendedParams: map[string]string{"env.HF_TOKEN": hfTok},
			EffectiveParams:   map[string]string{"env.HF_TOKEN": hfTok},
		},
		Ranks: []*v1.InstanceRank{{Rank: 0, Command: []string{"llama-server", "--token", apiKey}}},
	})
	if in.GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		strings.Contains(strings.Join(in.GetCommand(), " "), apiKey) ||
		strings.Contains(in.GetError(), hfTok) ||
		in.GetRequest().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		strings.Contains(in.GetRequest().GetArgs(), apiKey) ||
		in.GetPlan().GetParams()["env.HF_TOKEN"] != redact.Placeholder ||
		in.GetPlan().GetRequestedParams()["env.HF_TOKEN"] != redact.Placeholder ||
		in.GetPlan().GetRecommendedParams()["env.HF_TOKEN"] != redact.Placeholder ||
		in.GetPlan().GetEffectiveParams()["env.HF_TOKEN"] != redact.Placeholder ||
		strings.Contains(strings.Join(in.GetRanks()[0].GetCommand(), " "), apiKey) {
		t.Fatalf("instances.Sanitize leaked secret: %+v", in)
	}
}
