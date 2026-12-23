// Package sources provides model catalogs and file transports. A source configures a provider and
// its transports.
package sources

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

// Returned when a source id is not configured
var ErrUnknownSource = errors.New("unknown source")

// The error for an id no source goes by
func unknownSource(id string) error { return fmt.Errorf("%w %q", ErrUnknownSource, id) }

// Returned when a source cannot do what was asked
var ErrUnsupported = errors.New("not supported by this source")

// Returned when a source definition is invalid
var ErrSource = errors.New("invalid source")

// Random access handle on one artifact
type Blob interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// Blob available as a complete local file, with transfer progress.
type Materializer interface {
	Materialize(ctx context.Context, progress func(delta int64)) (string, error)
}

type fileBlob struct {
	*os.File
	size   int64
	remove bool
}

func (f *fileBlob) Size() int64 { return f.size }

func (f *fileBlob) Materialize(context.Context, func(int64)) (string, error) { return f.Name(), nil }

func (f *fileBlob) Range(ctx context.Context, off, length int64) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(f.File, off, length)), nil
}

// Closes the file, removing it when it was a transport's scratch copy
func (f *fileBlob) Close() error {
	err := f.File.Close()
	if f.remove {
		os.Remove(f.Name())
	}
	return err
}

// Opens a local file as a blob
func OpenFile(path string) (Blob, error) {
	return openFile(path, false)
}

func openFile(path string, remove bool) (Blob, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &fileBlob{File: f, size: info.Size(), remove: remove}, nil
}

// Blob with separate transports for range reads and complete downloads.
type rangedWhole struct {
	Blob
	whole Blob
}

// Blob supporting ranged transfers with rate limits.
type Ranged interface {
	Ranged() Blob
}

// Range transport used for chunked, limited transfers.
func (r *rangedWhole) Ranged() Blob { return r.Blob }

func (r *rangedWhole) Materialize(ctx context.Context, progress func(int64)) (string, error) {
	m, ok := r.whole.(Materializer)
	if !ok {
		return "", fmt.Errorf("%T cannot land as a file", r.whole)
	}
	return m.Materialize(ctx, progress)
}

func (r *rangedWhole) Range(ctx context.Context, off, length int64) (io.ReadCloser, error) {
	return RangeOf(ctx, r.Blob, off, length)
}

func (r *rangedWhole) Close() error {
	r.whole.Close()
	return r.Blob.Close()
}

// Streams a range, falling back to buffered reads
func RangeOf(ctx context.Context, b Blob, off, length int64) (io.ReadCloser, error) {
	if r, ok := b.(interface {
		Range(ctx context.Context, off, length int64) (io.ReadCloser, error)
	}); ok {
		return r.Range(ctx, off, length)
	}
	return io.NopCloser(io.NewSectionReader(b, off, length)), nil
}

// File downloaded on first access and then read locally.
type lazyBlob struct {
	// The context of the open that made the blob, which bounds reads through ReadAt
	ctx  context.Context
	size int64
	// Downloads the file and reports progress when supported.
	land func(ctx context.Context, progress func(int64)) (Blob, error)
	// Reports full size on Materialize when incremental progress is unavailable.
	whole bool
	mu    sync.Mutex
	file  Blob
}

// Downloads once and opens the file, using its actual size.
func (b *lazyBlob) open(ctx context.Context, progress func(int64)) (Blob, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.file == nil {
		f, err := b.land(ctx, progress)
		if err != nil {
			return nil, err
		}
		b.file, b.size = f, f.Size()
	}
	return b.file, nil
}

func (b *lazyBlob) ReadAt(p []byte, off int64) (int, error) {
	f, err := b.open(b.ctx, nil)
	if err != nil {
		return 0, err
	}
	return f.ReadAt(p, off)
}

func (b *lazyBlob) Size() int64 { return b.size }

// Downloads the file and returns its path.
func (b *lazyBlob) Materialize(ctx context.Context, progress func(int64)) (string, error) {
	f, err := b.open(ctx, progress)
	if err != nil {
		return "", err
	}
	m, ok := f.(Materializer)
	if !ok {
		return "", fmt.Errorf("%T cannot land as a file", f)
	}
	path, err := m.Materialize(ctx, nil)
	if err == nil && b.whole && progress != nil {
		progress(b.size)
	}
	return path, err
}

func (b *lazyBlob) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.file != nil {
		err := b.file.Close()
		b.file = nil
		return err
	}
	return nil
}

// Model catalog with browsing, search, and artifact access. Repo includes variant identifiers to
// avoid stored-group collisions. Unsupported revisions and cards return ErrUnsupported.
type Source interface {
	Spec() *v1.Source
	Capabilities(ctx context.Context) *v1.SourceCapabilities
	Search(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error)
	Resolve(ctx context.Context, repo, revision string) (*v1.Model, error)
	Revisions(ctx context.Context, repo string) ([]*v1.Revision, error)
	Card(ctx context.Context, repo, revision string) (*v1.ModelCard, error)
	Open(ctx context.Context, model *v1.Model, artifact *v1.Artifact) (Blob, error)
}

// Every source in fallback order, rebuilt whenever a row changes
type Registry struct {
	// Directory transports keep clones and scratch downloads under
	CacheDir string

	mu    sync.RWMutex
	order []Source
	byID  map[string]Source
}

// NewRegistry holds already built sources in the given order.
func NewRegistry(srcs ...Source) *Registry {
	r := &Registry{byID: map[string]Source{}}
	for _, src := range srcs {
		r.order = append(r.order, src)
		r.byID[src.Spec().GetId()] = src
	}
	return r
}

// Builds a registry in fallback order.
func Build(cfgs []*v1.Source) (*Registry, error) {
	r := &Registry{byID: map[string]Source{}}
	if err := r.Reload(cfgs); err != nil {
		return nil, err
	}
	return r, nil
}

// Rebuilds clients in configuration order. Invalid IDs, duplicates, and unknown kinds fail. Client
// initialization failures remain visible as broken sources.
func (r *Registry) Reload(cfgs []*v1.Source) error {
	r.mu.RLock()
	previous := r.byID
	r.mu.RUnlock()
	order := make([]Source, 0, len(cfgs))
	byID := make(map[string]Source, len(cfgs))
	for _, cfg := range cfgs {
		if cfg.GetId() == "" {
			return fmt.Errorf("%w: source without id", ErrSource)
		}
		if _, dup := byID[cfg.GetId()]; dup {
			return fmt.Errorf("%w: duplicate source id %q", ErrSource, cfg.GetId())
		}
		var src Source
		// Reuse unchanged clients and retry broken ones.
		if old, ok := previous[cfg.GetId()].(*Client); ok && proto.Equal(old.spec, cfg) {
			src = old
		} else if cat, ok := catalogs[cfg.GetKind()]; !ok {
			src = &broken{spec: cfg, err: fmt.Errorf("source %s: unsupported kind %s", cfg.GetId(), cfg.GetKind())}
		} else if c, err := newClient(cat, cfg, r.CacheDir); err != nil {
			src = &broken{spec: cfg, err: fmt.Errorf("source %s: %w", cfg.GetId(), err)}
		} else {
			src = c
		}
		order = append(order, src)
		byID[cfg.GetId()] = src
	}
	r.mu.Lock()
	r.order, r.byID = order, byID
	r.mu.Unlock()
	return nil
}

// Validates the source definition without external access.
func (r *Registry) Validate(spec *v1.Source) error {
	cat, ok := catalogs[spec.GetKind()]
	if !ok {
		return fmt.Errorf("%w: unsupported kind %s", ErrSource, spec.GetKind())
	}
	if _, err := resolveConfig(cat.Fields(), spec.GetConfig()); err != nil {
		return fmt.Errorf("%w: %v", ErrSource, err)
	}
	return nil
}

// Builds a client for spec without keeping it, reporting what is wrong with it
func (r *Registry) Check(spec *v1.Source) error {
	cat, ok := catalogs[spec.GetKind()]
	if !ok {
		return fmt.Errorf("%w: unsupported kind %s", ErrSource, spec.GetKind())
	}
	if _, err := newClient(cat, spec, r.CacheDir); err != nil {
		return fmt.Errorf("%w: %v", ErrSource, err)
	}
	return nil
}

// Unconfigured provider defaults in kind order.
func Seeds() []*v1.Source {
	var out []*v1.Source
	for _, cat := range all() {
		if cat.Configured {
			continue
		}
		out = append(out, &v1.Source{Id: cat.ID, Kind: cat.Kind, Name: cat.seedName(), Seeded: true, Config: cat.SeedConfig})
	}
	return out
}

// Providers and accepted settings in kind order.
func Providers() []*v1.Provider {
	var out []*v1.Provider
	for _, cat := range all() {
		out = append(out, cat.Provider())
	}
	return out
}

// Returns a source by id, or the first when empty
func (r *Registry) Get(id string) (Source, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if id == "" {
		if len(r.order) == 0 {
			return nil, fmt.Errorf("no sources configured")
		}
		return r.order[0], nil
	}
	src, ok := r.byID[id]
	if !ok {
		return nil, unknownSource(id)
	}
	return src, nil
}

// Lists source configs in order
func (r *Registry) List() []*v1.Source {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*v1.Source, 0, len(r.order))
	for _, s := range r.order {
		out = append(out, s.Spec())
	}
	return out
}

// Lists the sources of one provider in order
func (r *Registry) OfKind(kind v1.SourceKind) []Source {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Source
	for _, s := range r.order {
		if s.Spec().GetKind() == kind {
			out = append(out, s)
		}
	}
	return out
}

// Lists source capabilities and initialization errors.
func (r *Registry) Statuses(ctx context.Context) []*v1.SourceStatus {
	r.mu.RLock()
	order := append([]Source{}, r.order...)
	r.mu.RUnlock()
	out := make([]*v1.SourceStatus, len(order))
	var wg sync.WaitGroup
	for i, s := range order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = status(ctx, s)
		}()
	}
	wg.Wait()
	return out
}

// Returns source capabilities and initialization errors.
func (r *Registry) Status(ctx context.Context, id string) (*v1.SourceStatus, error) {
	src, err := r.Get(id)
	if err != nil {
		return nil, err
	}
	return status(ctx, src), nil
}

// SanitizeSource returns a copy of src with CONFIG_TYPE_SECRET and secret-like
// config fields omitted and listed in SecretFieldsSet, and with URLs redacted.
func SanitizeSource(src *v1.Source, fields []*v1.ConfigField) *v1.Source {
	if src == nil {
		return nil
	}
	if len(fields) == 0 {
		if cat, ok := catalogs[src.GetKind()]; ok {
			fields = cat.Fields()
		}
	}
	fieldType := make(map[string]v1.ConfigType, len(fields))
	for _, f := range fields {
		fieldType[f.GetName()] = f.GetType()
	}
	out := proto.Clone(src).(*v1.Source)
	secretSet := map[string]bool{}
	for _, k := range out.GetSecretFieldsSet() {
		if k != "" {
			secretSet[k] = true
		}
	}
	for k, v := range out.GetConfig() {
		ft := fieldType[k]
		if ft == v1.ConfigType_CONFIG_TYPE_SECRET || redact.IsSecretKey(k) {
			if v != "" {
				secretSet[k] = true
			}
			delete(out.Config, k)
			continue
		}
		if ft == v1.ConfigType_CONFIG_TYPE_URL || strings.HasSuffix(k, "endpoint") || strings.HasSuffix(k, "url") {
			out.Config[k] = redact.URL(v)
			continue
		}
		out.Config[k] = redact.String(v)
	}
	if len(out.Config) == 0 {
		out.Config = nil
	}
	if len(secretSet) > 0 {
		keys := make([]string, 0, len(secretSet))
		for k := range secretSet {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out.SecretFieldsSet = keys
	} else {
		out.SecretFieldsSet = nil
	}
	return out
}

func status(ctx context.Context, s Source) *v1.SourceStatus {
	caps := s.Capabilities(ctx)
	st := &v1.SourceStatus{Source: SanitizeSource(s.Spec(), caps.GetFields()), Capabilities: caps}
	if b, ok := s.(*broken); ok {
		st.Error = redact.String(b.err.Error())
	}
	return st
}

// Source with a retained initialization error.
type broken struct {
	spec *v1.Source
	err  error
}

func (b *broken) Spec() *v1.Source { return SanitizeSource(b.spec, nil) }

func (b *broken) Capabilities(context.Context) *v1.SourceCapabilities {
	caps := &v1.SourceCapabilities{}
	if cat, ok := catalogs[b.spec.GetKind()]; ok {
		caps.Name, caps.Description, caps.Fields, caps.Transports, caps.HiddenTags = cat.Name, cat.Description, cat.Fields(), cat.transportNames(), cat.Noise
		if cat.SignIn != nil {
			caps.Credentials = cat.SignIn.Kinds()
		}
	}
	return caps
}

func (b *broken) Search(context.Context, *v1.SearchRequest) (*v1.SearchResponse, error) {
	return nil, b.err
}

func (b *broken) Resolve(context.Context, string, string) (*v1.Model, error) { return nil, b.err }

func (b *broken) Revisions(context.Context, string) ([]*v1.Revision, error) { return nil, b.err }

func (b *broken) Card(context.Context, string, string) (*v1.ModelCard, error) { return nil, b.err }

func (b *broken) Open(context.Context, *v1.Model, *v1.Artifact) (Blob, error) { return nil, b.err }

// Searches selected sources with per-source cursors. Exhausted sources drop out. Partial failures
// become warnings. The request fails only when all sources fail.
func (r *Registry) Search(ctx context.Context, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	if req.GetSourceId() != "" {
		src, err := r.Get(req.GetSourceId())
		if err != nil {
			return nil, err
		}
		return r.searchOne(ctx, src, req)
	}
	var srcs []Source
	if req.GetKind() != v1.SourceKind_SOURCE_KIND_UNSPECIFIED {
		srcs = r.OfKind(req.GetKind())
		if len(srcs) == 0 {
			return nil, fmt.Errorf("%w: no source of kind %s", ErrUnknownSource, req.GetKind())
		}
	} else {
		for _, spec := range r.List() {
			if src, err := r.Get(spec.GetId()); err == nil {
				srcs = append(srcs, src)
			}
		}
		if len(srcs) == 0 {
			return nil, fmt.Errorf("%w: no sources", ErrUnknownSource)
		}
		// Only shared facets apply across providers.
		req = proto.Clone(req).(*v1.SearchRequest)
		filters := map[string]string{}
		for k, v := range req.GetFilters() {
			if Shared(k) {
				filters[k] = v
			}
		}
		req.Filters = filters
	}
	// Skip sources without the required listing or search capability.
	able := srcs[:0:0]
	for _, src := range srcs {
		if answers(ctx, src, req) {
			able = append(able, src)
		}
	}
	if len(able) == 0 {
		if strings.TrimSpace(req.GetQuery()) != "" {
			return nil, fmt.Errorf("%w: no source here searches", ErrUnsupported)
		}
		return nil, fmt.Errorf("%w: no source here lists without a query", ErrUnsupported)
	}
	srcs = able
	// Use a shared sort when all sources support it, otherwise retain source order.
	if req.GetSort() != "" {
		for _, src := range srcs {
			if !offersSort(src.Capabilities(ctx), req.GetSort(), req.GetAscending()) {
				return nil, fmt.Errorf("%w: %s does not order by %s%s", ErrUnsupported, src.Spec().GetId(), req.GetSort(), direction(req.GetAscending(), " ascending", ""))
			}
		}
	}
	cursors := map[string]string{}
	if req.GetCursor() != "" {
		var err error
		if cursors, err = decodeCursors(req.GetCursor()); err != nil {
			return nil, err
		}
	} else {
		for _, src := range srcs {
			cursors[src.Spec().GetId()] = ""
		}
	}
	type page struct {
		id   string
		req  *v1.SearchRequest
		resp *v1.SearchResponse
		err  error
	}
	pages := make([]page, 0, len(srcs))
	for _, src := range srcs {
		if cursor, ok := cursors[src.Spec().GetId()]; ok {
			sub := proto.Clone(req).(*v1.SearchRequest)
			sub.SourceId, sub.Kind, sub.Cursor = src.Spec().GetId(), v1.SourceKind_SOURCE_KIND_UNSPECIFIED, cursor
			pages = append(pages, page{id: src.Spec().GetId(), req: sub})
		}
	}
	var wg sync.WaitGroup
	for i := range pages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, err := r.Get(pages[i].id)
			if err != nil {
				pages[i].err = err
				return
			}
			pages[i].resp, pages[i].err = r.searchOne(ctx, src, pages[i].req)
		}()
	}
	wg.Wait()
	out := &v1.SearchResponse{}
	next := map[string]string{}
	var hits [][]*v1.SearchHit
	var failed []string
	for _, p := range pages {
		// A provider the caller has added no credential for yet lists them nothing, which is no failure of the source
		if errors.Is(p.err, ErrNoCredential) {
			continue
		}
		if p.err != nil {
			failed = append(failed, p.id+": "+p.err.Error())
			out.Warnings = append(out.Warnings, p.id+" did not answer: "+p.err.Error())
			continue
		}
		out.Total += p.resp.GetTotal()
		out.Warnings = append(out.Warnings, p.resp.GetWarnings()...)
		hits = append(hits, p.resp.GetHits())
		if p.resp.GetNextCursor() != "" {
			next[p.id] = p.resp.GetNextCursor()
		}
	}
	if len(failed) == len(pages) {
		return nil, fmt.Errorf("%s", strings.Join(failed, ". "))
	}
	out.Hits = interleave(hits)
	// Merges pages with a stable sort since relevance and trending share no sort key
	SortHits(out.Hits, req.GetSort(), req.GetAscending())
	var err error
	if out.NextCursor, err = encodeCursors(next); err != nil {
		return nil, err
	}
	return out, nil
}

// Takes one hit from each page in turn until every page is spent
func interleave(pages [][]*v1.SearchHit) []*v1.SearchHit {
	var out []*v1.SearchHit
	for i := 0; ; i++ {
		added := false
		for _, hits := range pages {
			if i < len(hits) {
				out = append(out, hits[i])
				added = true
			}
		}
		if !added {
			return out
		}
	}
}

// The error for a cursor no search here handed out
func foreignCursor(cursor string) error {
	return fmt.Errorf("%w: cursor %q is not one this search issued", ErrSource, cursor)
}

// Reads a cursor mapping each merged stream to its own upstream cursor
func decodeCursors(cursor string) (map[string]string, error) {
	cursors := map[string]string{}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil || json.Unmarshal(data, &cursors) != nil {
		return nil, foreignCursor(cursor)
	}
	return cursors, nil
}

// Writes the upstream cursor of every stream with a further page, empty when none has one
func encodeCursors(next map[string]string) (string, error) {
	if len(next) == 0 {
		return "", nil
	}
	data, err := json.Marshal(next)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

// Checks whether the source supports the requested sort direction.
func offersSort(caps *v1.SourceCapabilities, id string, ascending bool) bool {
	for _, s := range caps.GetSorts() {
		if s.GetId() == id {
			return !ascending || s.GetReversible()
		}
	}
	return false
}

// Checks initialization and required listing or search support.
func answers(ctx context.Context, src Source, req *v1.SearchRequest) bool {
	if _, broken := src.(*broken); broken {
		return false
	}
	caps := src.Capabilities(ctx)
	if strings.TrimSpace(req.GetQuery()) != "" {
		return caps.GetSearch()
	}
	return caps.GetBrowse()
}

// Searches one source once per combination of values its single valued facets name, stamping its id on hits
func (r *Registry) searchOne(ctx context.Context, src Source, req *v1.SearchRequest) (*v1.SearchResponse, error) {
	combos := combinations(ctx, src, req)
	if combos == nil {
		resp, err := src.Search(ctx, req)
		if err != nil {
			return nil, err
		}
		stampSource(src, resp.GetHits())
		return resp, nil
	}
	return fanOut(ctx, src, req, combos)
}

// Puts the source's id on every hit that names no source
func stampSource(src Source, hits []*v1.SearchHit) {
	for _, h := range hits {
		if h.SourceId == "" {
			h.SourceId = src.Spec().GetId()
		}
	}
}

// Sub requests of one fanned out search sent upstream at once
const fanWorkers = 4

// One single valued request of a fanned out search, keyed by the facet values it fixes
type combination struct {
	key string
	req *v1.SearchRequest
}

// Splits the request into the cross product of values its single valued choice facets name, nil when none names several.
// Typed facets pass through whole, for the provider to read.
func combinations(ctx context.Context, src Source, req *v1.SearchRequest) []combination {
	several := false
	for id := range req.GetFilters() {
		several = several || len(Filter(req, id)) > 1
	}
	if !several {
		return nil
	}
	subs := []*v1.SearchRequest{req}
	var fanned []string
	for _, f := range src.Capabilities(ctx).GetFacets() {
		values := distinct(Filter(req, f.GetId()))
		if f.GetInput() != v1.FacetInput_FACET_INPUT_CHOICE || f.GetMulti() || len(values) < 2 {
			continue
		}
		fanned = append(fanned, f.GetId())
		grown := make([]*v1.SearchRequest, 0, len(subs)*len(values))
		for _, s := range subs {
			for _, v := range values {
				sub := proto.Clone(s).(*v1.SearchRequest)
				sub.Filters[f.GetId()] = v
				grown = append(grown, sub)
			}
		}
		subs = grown
	}
	if len(fanned) == 0 {
		return nil
	}
	out := make([]combination, len(subs))
	for i, sub := range subs {
		key := url.Values{}
		for _, id := range fanned {
			key.Set(id, sub.GetFilters()[id])
		}
		out[i] = combination{key: key.Encode(), req: sub}
	}
	return out
}

// Drops repeated values, keeping the first of each in order
func distinct(values []string) []string {
	var out []string
	for _, v := range values {
		if !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	return out
}

// Merges a page per combination round robin without repeated repositories, the cursor carrying each combination's upstream cursor
func fanOut(ctx context.Context, src Source, req *v1.SearchRequest, combos []combination) (*v1.SearchResponse, error) {
	cursors := map[string]string{}
	if req.GetCursor() != "" {
		var err error
		if cursors, err = decodeCursors(req.GetCursor()); err != nil {
			return nil, err
		}
	} else {
		for _, c := range combos {
			cursors[c.key] = ""
		}
	}
	var live []combination
	for _, c := range combos {
		if cursor, ok := cursors[c.key]; ok {
			c.req.Cursor = cursor
			live = append(live, c)
		}
	}
	if len(live) == 0 || len(live) != len(cursors) {
		return nil, foreignCursor(req.GetCursor())
	}
	pages := make([]*v1.SearchResponse, len(live))
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(fanWorkers)
	for i, c := range live {
		eg.Go(func() error {
			resp, err := src.Search(gctx, c.req)
			if err != nil {
				return fmt.Errorf("%s: %w", c.key, err)
			}
			pages[i] = resp
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	out := &v1.SearchResponse{}
	next := map[string]string{}
	hits := make([][]*v1.SearchHit, len(pages))
	for i, p := range pages {
		stampSource(src, p.GetHits())
		out.Total += p.GetTotal()
		out.Warnings = append(out.Warnings, p.GetWarnings()...)
		hits[i] = p.GetHits()
		if p.GetNextCursor() != "" {
			next[live[i].key] = p.GetNextCursor()
		}
	}
	seen := map[[2]string]bool{}
	for _, h := range interleave(hits) {
		if k := [2]string{h.GetSourceId(), h.GetRepo()}; !seen[k] {
			seen[k] = true
			out.Hits = append(out.Hits, h)
		}
	}
	SortHits(out.Hits, req.GetSort(), req.GetAscending())
	var err error
	if out.NextCursor, err = encodeCursors(next); err != nil {
		return nil, err
	}
	return out, nil
}
