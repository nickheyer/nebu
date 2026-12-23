package sources

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	facetTTL = 6 * time.Hour
	cardMax  = 2 << 20
	// DefaultLimit is the page size a request without one gets.
	DefaultLimit = 30
	maxLimit     = 100
)

// Provider metadata, transports, and API mapping.
type Catalog struct {
	// Provider ID and seeded source ID.
	ID string
	// Protobuf provider kind.
	Kind v1.SourceKind
	// Provider display name.
	Name string
	// Seeded source display name, such as Docker Hub for OCI.
	Seed string
	// Seeded source overrides, including site endpoints.
	SeedConfig map[string]string
	// Website URL when different from the primary endpoint.
	Web string
	// Path of the browse page under the site, such as /models
	WebPath string
	// Transports in priority order. The first uses bare config field names.
	Transports []Use
	// Set when downloads need a key
	AuthRequired bool
	// The reasoning effort levels the provider's API names, lowest first, for a model its listing names none for
	Efforts []string
	// Requires explicit configuration, as for directories and mirrors.
	Configured bool
	// Listing and search capability restrictions.
	NoBrowse, NoSearch bool
	// Non-model tags to filter by whole-pattern match.
	Noise []string
	// Result columns in display order: shared hit fields from Cols, provider extras from ExtraCol.
	Columns []*v1.HitColumn

	Description   string
	RepoExample   string
	RepoPattern   string
	RevisionLabel string

	// Sort ids in display order, the first is the default
	Sorts []string
	// Provider sort keys.
	SortKeys map[string]string
	// The provider's own wording for a sort, where the shared label misnames it.
	SortLabels map[string]string
	// Sort IDs supporting ascending order.
	Reversible []string
	// Static facets, preceded by API-provided facets.
	Facets []*v1.Facet
	// Default and maximum page sizes.
	DefaultLimit, MaxLimit int
	// The API a provider of models serves them over, unspecified for a catalog of weights
	Speaks v1.ApiFlavor
	// How a caller signs in to a provider of models, each caller with a credential of their own
	SignIn *SignIn
	// The headers a provider of models reports its rate limits in on each answer, nil for one that reports none
	Limits *Limits
	// Whether a provider of models takes OpenAI's stream_options.include_usage, a stream naming its usage only when asked
	StreamUsage bool
	// Whether a provider of models refuses a body naming stream_options, its schema taking no field but its own
	NoStreamOptions bool
	// Responses configures OpenAI Responses API routing for requests under this provider, nil when chats use chat completions.
	Responses *Responses

	API API
}

// Maps provider responses to shared models.
type API interface {
	Search(ctx context.Context, c *Client, req *v1.SearchRequest, sort Sort) (*v1.SearchResponse, error)
	Resolve(ctx context.Context, c *Client, repo, revision string) (*v1.Model, error)
	Open(ctx context.Context, c *Client, model *v1.Model, artifact *v1.Artifact) (Blob, error)
}

// Validated catalog sort.
type Sort struct {
	ID        string
	Ascending bool
	// The provider's own name for the sort, from the catalog's SortKeys
	Key string
}

// API that lists branches, tags, versions, or variants
type Reviser interface {
	Revisions(ctx context.Context, c *Client, repo string) ([]*v1.Revision, error)
}

// API that serves a description for a repository
type Carder interface {
	Card(ctx context.Context, c *Client, repo, revision string) (*v1.ModelCard, error)
}

// Implemented by an API that can list only when the source names a transport
type Browser interface {
	Browses(c *Client) bool
}

// API whose facets come from the catalog, read on demand and kept a while
type Faceter interface {
	Facets(ctx context.Context, c *Client) ([]*v1.Facet, error)
}

// API that checks a built client, for settings that go together or its own auth
type Checker interface {
	Check(c *Client) error
}

var catalogs = map[v1.SourceKind]*Catalog{}

// Adds a provider to the list, each file registers its own
func register(cat *Catalog) {
	if _, dup := catalogs[cat.Kind]; dup {
		panic(fmt.Sprintf("catalog %s registered twice", cat.Kind))
	}
	if len(cat.Transports) == 0 || cat.Transports[0].Name != "" {
		panic(fmt.Sprintf("catalog %s: the first transport is primary and has no name", cat.ID))
	}
	if len(cat.Sorts) == 0 {
		panic(fmt.Sprintf("catalog %s: needs a sort, the first is the default", cat.ID))
	}
	seen := map[string]bool{}
	for _, u := range cat.Transports {
		if _, ok := transportConstructors[u.Kind]; !ok {
			panic(fmt.Sprintf("catalog %s: unknown transport %q", cat.ID, u.Kind))
		}
		if seen[u.key()] {
			panic(fmt.Sprintf("catalog %s: transport %s needs a distinct name", cat.ID, u.Kind))
		}
		seen[u.key()] = true
	}
	names, labels := map[string]bool{}, map[string]bool{}
	for _, f := range cat.Fields() {
		if names[f.GetName()] {
			panic(fmt.Sprintf("catalog %s: setting %s declared twice", cat.ID, f.GetName()))
		}
		if labels[f.GetLabel()] {
			panic(fmt.Sprintf("catalog %s: two settings are labelled %s", cat.ID, f.GetLabel()))
		}
		names[f.GetName()], labels[f.GetLabel()] = true, true
	}
	columns := map[string]bool{}
	for _, col := range cat.Columns {
		if columns[col.GetId()] || col.GetLabel() == "" || col.GetType() == v1.ColumnType_COLUMN_TYPE_UNSPECIFIED {
			panic(fmt.Sprintf("catalog %s: column %q needs a distinct id, a label, and a type", cat.ID, col.GetId()))
		}
		columns[col.GetId()] = true
		if sort := cmp.Or(columnSorts[col.GetId()], col.GetId()); slices.Contains(cat.Sorts, sort) {
			col.Sort = sort
		}
	}
	if cat.Name == "" {
		cat.Name = cat.ID
	}
	catalogs[cat.Kind] = cat
}

// Every provider in kind order
func all() []*Catalog {
	out := make([]*Catalog, 0, len(catalogs))
	for _, cat := range catalogs {
		out = append(out, cat)
	}
	slices.SortFunc(out, func(a, b *Catalog) int { return cmp.Compare(a.Kind, b.Kind) })
	return out
}

// The settings a source of this provider accepts, transports in order
func (cat *Catalog) Fields() []*v1.ConfigField {
	var out []*v1.ConfigField
	for _, u := range cat.Transports {
		out = append(out, u.fields()...)
	}
	return out
}

// The keys of the transports in order
func (cat *Catalog) transportNames() []string {
	out := make([]string, 0, len(cat.Transports))
	for _, u := range cat.Transports {
		out = append(out, u.key())
	}
	return out
}

// What the seeded default is called
func (cat *Catalog) seedName() string {
	if cat.Seed != "" {
		return cat.Seed
	}
	return cat.Name
}

// Describes the provider for the API
func (cat *Catalog) Provider() *v1.Provider {
	return &v1.Provider{Kind: cat.Kind, Name: cat.Name, Description: cat.Description, Fields: cat.Fields(), Transports: cat.transportNames(), Configured: cat.Configured}
}

// Builds a primary HTTP use with an endpoint and the variable seeding its token, empty for none
func httpUse(endpoint, tokenEnv string) Use {
	return Use{Kind: TransportHTTP, Fields: map[string]string{"endpoint": endpoint, "token": tokenEnv}}
}

// Source client combining provider metadata, transports, and shared behavior.
type Client struct {
	cat *Catalog
	// The stored row, which reads carry and a reload compares against
	spec       *v1.Source
	cfg        map[string]string
	transports map[string]Transport
	facets     Memo[[]*v1.Facet]
	cacheMu    sync.Mutex
	cache      map[string]any
	cacheOrder []string
}

const maxClientCache = 512

// Initializes and caches a value for this client, evicting oldest entries past maxClientCache.
func Cached[T any](c *Client, key string, build func() T) T {
	c.cacheMu.Lock()
	if v, ok := c.cache[key]; ok {
		c.cacheMu.Unlock()
		return v.(T)
	}
	c.cacheMu.Unlock()

	built := build()

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if v, ok := c.cache[key]; ok {
		return v.(T)
	}
	if c.cache == nil {
		c.cache = map[string]any{}
	}
	if len(c.cacheOrder) >= maxClientCache {
		evict := c.cacheOrder[0]
		c.cacheOrder = c.cacheOrder[1:]
		delete(c.cache, evict)
	}
	c.cache[key] = built
	c.cacheOrder = append(c.cacheOrder, key)
	return built
}

// Builds a client with source overrides applied to provider defaults.
func newClient(cat *Catalog, spec *v1.Source, cacheDir string) (*Client, error) {
	cfg, err := resolveConfig(cat.Fields(), spec.GetConfig())
	if err != nil {
		return nil, err
	}
	// The variables seeding this source's secrets stay out of every child process
	for _, f := range cat.Fields() {
		if f.GetEnv() != "" {
			proc.Hide(f.GetEnv())
		}
	}
	c := &Client{cat: cat, spec: spec, cfg: cfg, transports: map[string]Transport{}, facets: Memo[[]*v1.Facet]{TTL: facetTTL}}
	for _, u := range cat.Transports {
		values := make(map[string]string, len(u.Fields))
		for name := range u.Fields {
			values[name] = cfg[u.prefix()+name]
		}
		for _, name := range u.Inherit {
			values[name] = cfg[name]
		}
		t, err := transportConstructors[u.Kind](values, transportEnv{cacheDir: cacheDir})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", u.key(), err)
		}
		if t != nil {
			c.transports[u.key()] = t
		}
	}
	if ch, ok := cat.API.(Checker); ok {
		if err := ch.Check(c); err != nil {
			return nil, err
		}
	}
	// A provider of models is reached with the credential of whoever asks
	if h := c.HTTP(); h != nil && cat.SignIn != nil {
		h.SetAuthorizer(func(ctx context.Context) http.Header { return callerHeaders(ctx, c.ID()) })
	}
	return c, nil
}

// Spec returns a sanitized copy of the source configuration with secret fields omitted.
func (c *Client) Spec() *v1.Source { return SanitizeSource(c.spec, c.cat.Fields()) }

// The source id
func (c *Client) ID() string { return c.spec.GetId() }

// The transport of one use by key, nil when the source did not enable it
func (c *Client) Transport(use string) Transport { return c.transports[use] }

// The first transport of a kind, nil when the provider has none
func transportOf[T Transport](c *Client, kind string) T {
	var zero T
	for _, u := range c.cat.Transports {
		if u.Kind == kind {
			if t, ok := c.transports[u.key()].(T); ok {
				return t
			}
		}
	}
	return zero
}

// The plain HTTP transport for the API host, nil for a directory
func (c *Client) HTTP() *HTTP { return transportOf[*HTTP](c, TransportHTTP) }

// The distribution registry beside the API, nil when the provider has none
func (c *Client) Distribution() *Distribution {
	return transportOf[*Distribution](c, TransportDistribution)
}

// The filesystem the source reads, nil when the provider has none
func (c *Client) File() *File { return transportOf[*File](c, TransportFile) }

// The git transport, nil when the provider has none
func (c *Client) Git() *Git { return transportOf[*Git](c, TransportGit) }

// The Hugging Face CLI, nil unless the source turned it on
func (c *Client) CLI() *HFCLI { return transportOf[*HFCLI](c, TransportHFCLI) }

// The API key the source stores or its variable seeds, empty when neither holds one
func (c *Client) Token() string { return c.cfg[c.tokenField().GetName()] }

// The primary token setting, else the first token a named transport offers, nil when the provider has none
func (c *Client) tokenField() *v1.ConfigField {
	var first *v1.ConfigField
	for _, f := range c.cat.Fields() {
		if f.GetName() == "token" {
			return f
		}
		if first == nil && f.GetType() == v1.ConfigType_CONFIG_TYPE_SECRET && strings.HasSuffix(f.GetName(), "token") {
			first = f
		}
	}
	return first
}

// Reports whether a key is set
func (c *Client) HasToken() bool { return c.Token() != "" }

// The API host without a trailing slash, empty for a directory
func (c *Client) Base() string {
	if h := c.HTTP(); h != nil {
		return h.Base()
	}
	return ""
}

// Joins escaped path segments onto the API host
func (c *Client) URL(segments ...string) string { return c.HTTP().URL(segments...) }

// Website URL when different from the primary endpoint.
func (c *Client) Web() string {
	if c.cat.Web != "" {
		return strings.TrimRight(c.cat.Web, "/")
	}
	return c.Base()
}

// Joins escaped path segments onto the site
func (c *Client) Page(segments ...string) string { return c.Web() + joinPath(segments...) }

// Returns the browse page or local directory.
func (c *Client) WebURL() string {
	if web := c.Web(); web != "" {
		return web + c.cat.WebPath
	}
	if f := c.File(); f != nil {
		return f.Root()
	}
	return ""
}

// Fetches JSON from the API host into out and returns response headers
func (c *Client) JSON(ctx context.Context, rawURL string, query url.Values, out any) (http.Header, error) {
	return c.HTTP().JSON(ctx, rawURL, query, out)
}

// Sends an optional JSON body to the API host and decodes the JSON answer
func (c *Client) JSONBody(ctx context.Context, method, rawURL string, query url.Values, body any, out any) (http.Header, error) {
	return c.HTTP().JSONBody(ctx, method, rawURL, query, body, out)
}

// Fetches a text body from the API host, capped
func (c *Client) Text(ctx context.Context, rawURL string, query url.Values, max int64) (string, error) {
	return c.HTTP().Text(ctx, rawURL, query, max)
}

// Fetches a model card, falling back to an empty card with the page link.
func (c *Client) CardText(ctx context.Context, rawURL string, query url.Values, pageURL string) (*v1.ModelCard, error) {
	text, err := c.Text(ctx, rawURL, query, cardMax)
	if err != nil {
		return cardOrEmpty(pageURL, err)
	}
	return &v1.ModelCard{Markdown: text, Url: pageURL}, nil
}

// Clamps the requested page size to the provider's limits
func (c *Client) Limit(req *v1.SearchRequest) int {
	def, max := c.cat.DefaultLimit, c.cat.MaxLimit
	if def <= 0 {
		def = DefaultLimit
	}
	if max <= 0 {
		max = maxLimit
	}
	return Limit(req, def, max)
}

// Decodes a page cursor, defaulting to page one.
func (c *Client) page(req *v1.SearchRequest) int {
	return max(Offset(req.GetCursor()), 1)
}

// Sets the next-page cursor when more results remain.
func (c *Client) nextPage(resp *v1.SearchResponse, page, limit int, total uint64) {
	if uint64(page*limit) < total && len(resp.Hits) > 0 {
		resp.NextCursor = strconv.Itoa(page + 1)
	}
}

// Resolves the next Link header against the API host.
func (c *Client) nextLink(h http.Header) string { return c.HTTP().nextLink(h) }

// Reads every page of a Link paged JSON list, handing each to visit
func eachPage[T any](ctx context.Context, c *Client, next string, query url.Values, visit func([]T)) error {
	return eachPageWhile(ctx, c, next, query, func(page []T) bool {
		visit(page)
		return true
	})
}

// Visits Link-paginated JSON pages until exhausted or visit returns false.
func eachPageWhile[T any](ctx context.Context, c *Client, next string, query url.Values, visit func([]T) bool) error {
	for next != "" {
		var page []T
		header, err := c.JSON(ctx, next, query, &page)
		if err != nil {
			return err
		}
		if !visit(page) {
			return nil
		}
		next, query = c.nextLink(header), nil
	}
	return nil
}

// Opens an artifact served by the API host as a range readable blob
func (c *Client) Range(ctx context.Context, rawURL string, a *v1.Artifact) (Blob, error) {
	return c.HTTP().Open(ctx, rawURL, int64(a.GetSizeBytes()))
}

func (c *Client) Capabilities(ctx context.Context) *v1.SourceCapabilities {
	facets := c.cat.Facets
	if f, ok := c.cat.API.(Faceter); ok {
		live, _ := c.facets.Get(ctx, func(ctx context.Context) ([]*v1.Facet, error) { return f.Facets(ctx, c) })
		facets = append(append([]*v1.Facet{}, live...), c.cat.Facets...)
	}
	_, revisions := c.cat.API.(Reviser)
	_, card := c.cat.API.(Carder)
	// Check required listing transports.
	lists := true
	if b, ok := c.cat.API.(Browser); ok {
		lists = b.Browses(c)
	}
	present := c.HasToken()
	var credentials []v1.CredentialKind
	if s := c.cat.SignIn; s != nil {
		credentials, present = s.Kinds(), callerHeaders(ctx, c.ID()) != nil
		lists = lists && present
	}
	return &v1.SourceCapabilities{
		Browse:        !c.cat.NoBrowse && lists,
		Search:        !c.cat.NoSearch && lists,
		Paginate:      true,
		Card:          card && lists,
		Revisions:     revisions,
		AuthRequired:  c.cat.AuthRequired,
		TokenPresent:  present,
		TokenEnv:      c.tokenField().GetEnv(),
		Endpoint:      redact.URL(c.cfg["endpoint"]),
		Sorts:         c.sorts(),
		DefaultSort:   c.cat.Sorts[0],
		Facets:        facets,
		RepoExample:   c.cat.RepoExample,
		RepoPattern:   c.cat.RepoPattern,
		WebUrl:        redact.URL(c.WebURL()),
		Description:   c.cat.Description,
		RevisionLabel: c.cat.RevisionLabel,
		Name:          c.cat.Name,
		Fields:        c.cat.Fields(),
		Transports:    c.cat.transportNames(),
		HiddenTags:    c.cat.Noise,
		Columns:       c.cat.Columns,
		Credentials:   credentials,
	}
}

// The provider's sorts with the shared labels, marked where ascending is accepted
func (c *Client) sorts() []*v1.SortOption {
	out := Sorts(c.cat.Sorts...)
	for _, s := range out {
		s.Label = cmp.Or(c.cat.SortLabels[s.GetId()], s.GetLabel())
		s.Reversible = slices.Contains(c.cat.Reversible, s.GetId())
	}
	return out
}

// Validates sorting, defaulting to the first supported sort.
func (c *Client) sort(req *v1.SearchRequest) (Sort, error) {
	id := req.GetSort()
	if id == "" {
		id = c.cat.Sorts[0]
	}
	if !slices.Contains(c.cat.Sorts, id) {
		return Sort{}, fmt.Errorf("sort %q: %w", id, ErrUnsupported)
	}
	if req.GetAscending() && !slices.Contains(c.cat.Reversible, id) {
		return Sort{}, fmt.Errorf("ascending %s: %w", id, ErrUnsupported)
	}
	return Sort{ID: id, Ascending: req.GetAscending(), Key: c.cat.SortKeys[id]}, nil
}

func (c *Client) Search(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	sort, err := c.sort(req)
	if err != nil {
		return nil, err
	}
	resp, err := c.cat.API.Search(ctx, c, req, sort)
	if err != nil {
		return nil, err
	}
	for _, h := range resp.GetHits() {
		if h.SourceId == "" {
			h.SourceId = c.ID()
		}
	}
	return resp, nil
}

func (c *Client) Resolve(ctx context.Context, repo, revision string) (*v1.Model, error) {
	model, err := c.cat.API.Resolve(ctx, c, repo, revision)
	if err != nil {
		return nil, err
	}
	model.SourceId = c.ID()
	if model.ResolvedAt == nil {
		model.ResolvedAt = timestamppb.Now()
	}
	return model, nil
}

// Lists revisions with the default first, ErrUnsupported when the provider has none
func (c *Client) Revisions(ctx context.Context, repo string) ([]*v1.Revision, error) {
	r, ok := c.cat.API.(Reviser)
	if !ok {
		return nil, fmt.Errorf("revisions: %w", ErrUnsupported)
	}
	out, err := r.Revisions(ctx, c, repo)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(out, func(a, b *v1.Revision) int {
		switch {
		case a.GetDefault() == b.GetDefault():
			return 0
		case a.GetDefault():
			return -1
		}
		return 1
	})
	return out, nil
}

// Fetches the model card, ErrUnsupported when the provider has none
func (c *Client) Card(ctx context.Context, repo, revision string) (*v1.ModelCard, error) {
	cd, ok := c.cat.API.(Carder)
	if !ok {
		return nil, fmt.Errorf("model card: %w", ErrUnsupported)
	}
	return cd.Card(ctx, c, repo, revision)
}

// API that names the commit a ref points at without listing its tree
type Committer interface {
	Commit(ctx context.Context, c *Client, repo, ref string) (string, error)
}

// The commit a ref names, ErrUnsupported when the provider cannot say
func (c *Client) Commit(ctx context.Context, repo, ref string) (string, error) {
	cm, ok := c.cat.API.(Committer)
	if !ok {
		return "", fmt.Errorf("commit of %s: %w", ref, ErrUnsupported)
	}
	return cm.Commit(ctx, c, repo, ref)
}

func (c *Client) Open(ctx context.Context, model *v1.Model, artifact *v1.Artifact) (Blob, error) {
	return c.cat.API.Open(ctx, c, model, artifact)
}
