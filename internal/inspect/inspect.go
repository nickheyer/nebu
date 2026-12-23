// Package inspect resolves, describes, and plans models before download.
package inspect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/calibrate"
	"github.com/lotekrelay/nebu/pkg/blueprint"
	"github.com/lotekrelay/nebu/pkg/cache"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"
)

const (
	resolveTTL      = 10 * time.Minute
	describeMax     = 8
	describeTimeout = 30 * time.Second
	typeKey         = "general.type"
	modelType       = "model"
)

// Slot constraints: host resources, runtime, default params, and placement.
type Constraint struct {
	Profile   *v1.HostProfile
	RuntimeID string
	Params    map[string]string
	Placement v1.Placement
	// The install the slot's launches run, the runtime's default when empty
	InstallID string
}

// Narrows a plan to a slot
type Constrainer interface {
	Constrain(ctx context.Context, slotID string, profile *v1.HostProfile) (*Constraint, error)
}

// Resolves models and plans memory use.
type Inspector struct {
	Sources     *sources.Registry
	Formats     *formats.Registry
	Builder     *descriptor.Builder
	Stored      func() ([]*v1.StoredModel, error)
	Runtimes    *runtimes.Registry
	Host        *host.Prober
	Cache       *cache.Store
	Calibration *calibrate.Table
	Contexts    []uint32
	// Set by the daemon once slots exist, nil until then
	Constrain Constrainer
	// Reports installed runtimes. Nil treats all runtimes as installed.
	Installed func(runtimeID string) bool
	// Parameter values a runtime's plans start from, under the slot's and the request's own, nil when the daemon keeps none
	Defaults func(runtimeID string) map[string]string
	Log      *slog.Logger
	// The install a launch runs, by id or else the runtime's default, nil when the daemon tracks none
	Install func(ctx context.Context, runtimeID, installID string) (*v1.Install, error)
	// Runs a runtime's tool to its end and returns its output, the process's own runner when nil
	Run func(ctx context.Context, cmd *runtimes.Command) (string, error)
	// Descriptors read from local files, keyed by path, size, and modification time
	headers sync.Map
	// What runtimes' own tools sized for the launches planned so far
	projections projections
}

func (i *Inspector) installed(rt runtimes.Runtime) bool {
	return i.Installed == nil || i.Installed(rt.ID())
}

// The parameter values the daemon keeps for a runtime, none without a source of them
func (i *Inspector) defaults(rt runtimes.Runtime) map[string]string {
	if i.Defaults == nil {
		return nil
	}
	return i.Defaults(rt.ID())
}

// Requested context lengths capped at the model's limit, with that limit appended.
func planContexts(contexts []uint32, d *v1.Descriptor, named bool) []uint32 {
	limit := formats.ParamsOf(d.GetParams()).ContextTrain
	if named || limit < 1 || limit > math.MaxUint32 {
		return contexts
	}
	max := uint32(limit)
	out := make([]uint32, 0, len(contexts)+1)
	for _, n := range contexts {
		if n < max {
			out = append(out, n)
		}
	}
	return append(out, max)
}

// Prefers installed runtimes that list themselves for the model. With none installed, every runtime that does.
// A runtime the request names is planned as named when it reads the group's format.
func (i *Inspector) planners(list []runtimes.Runtime, d *v1.Descriptor, named bool) []runtimes.Runtime {
	if named {
		formatID := d.GetFormatId()
		if formatID == "" {
			return list
		}
		var out []runtimes.Runtime
		for _, rt := range list {
			if slices.Contains(rt.Formats(), formatID) {
				out = append(out, rt)
			}
		}
		return out
	}
	var accepting, installed []runtimes.Runtime
	for _, rt := range list {
		if !runtimes.Loads(rt, d.GetFormatId(), d) {
			continue
		}
		accepting = append(accepting, rt)
		if i.installed(rt) {
			installed = append(installed, rt)
		}
	}
	if len(installed) == 0 {
		return accepting
	}
	return installed
}

// Returns slot constraints, or the full host when no slot is specified.
func (i *Inspector) constraint(ctx context.Context, slotID string) (*Constraint, error) {
	profile, err := i.Host.Profile(ctx, false)
	if err != nil {
		return nil, err
	}
	if slotID == "" {
		return &Constraint{Profile: profile}, nil
	}
	if i.Constrain == nil {
		return nil, fmt.Errorf("slots are not available")
	}
	return i.Constrain.Constrain(ctx, slotID, profile)
}

// Selects a runtime reading the format on this host, preferring one that says it serves the model,
// then an installed one
func (i *Inspector) DefaultRuntime(profile *v1.HostProfile, formatID string, d *v1.Descriptor) (runtimes.Runtime, error) {
	var best runtimes.Runtime
	bestRank := -1
	for _, rt := range i.Runtimes.List() {
		if ok, _ := runtimes.Compatible(rt, profile); !ok || !slices.Contains(rt.Formats(), formatID) {
			continue
		}
		rank := 0
		if runtimes.Loads(rt, formatID, d) {
			rank += 2
		}
		if i.installed(rt) {
			rank++
		}
		if rank > bestRank {
			best, bestRank = rt, rank
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%w: no runtime on this host reads %s", runtimes.ErrParam, formatID)
	}
	return best, nil
}

// Other stored models available as companion parts.
func (i *Inspector) Companions(sourceID, repo, group string) ([]*v1.StoredModel, error) {
	if i.Stored == nil {
		return nil, nil
	}
	list, err := i.Stored()
	if err != nil {
		return nil, err
	}
	var out []*v1.StoredModel
	for _, m := range list {
		if m.GetSourceId() == sourceID && m.GetRepo() == repo && m.GetGroup() == group {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

// Returns the stored model of a group, or nil when it is not in the store.
func (i *Inspector) stored(sourceID, repo, group string) *v1.StoredModel {
	if i.Stored == nil {
		return nil
	}
	list, err := i.Stored()
	if err != nil {
		return nil
	}
	for _, m := range list {
		if m.GetSourceId() == sourceID && m.GetRepo() == repo && m.GetGroup() == group {
			return m
		}
	}
	return nil
}

// Resolves and classifies a model, caching the listing briefly
func (i *Inspector) Resolve(ctx context.Context, sourceID, repo, revision string) (sources.Source, *v1.Model, error) {
	src, err := i.Sources.Get(sourceID)
	if err != nil {
		return nil, nil, err
	}
	key := resolveKey(src, repo, revision)
	// A provider resolves under the caller's own credential, so its models are not cached for every caller to share
	cached := sources.ProviderOf(src.Spec().GetKind()) == nil
	model := &v1.Model{}
	if cached {
		if data, ok := i.Cache.Get(key, resolveTTL); ok && proto.Unmarshal(data, model) == nil {
			i.Formats.Classify(model)
			return src, model, nil
		}
	}
	model, err = src.Resolve(ctx, repo, revision)
	if err != nil {
		return nil, nil, err
	}
	// Read pipeline declarations before classifying files into groups.
	open := func(ctx context.Context, a *v1.Artifact) (sources.Blob, error) { return src.Open(ctx, model, a) }
	if err := i.Formats.Lay(ctx, open, model); err != nil {
		return nil, nil, err
	}
	i.Formats.Classify(model)
	if cached {
		i.remember(key, model)
	}
	return src, model, nil
}

func resolveKey(src sources.Source, repo, revision string) string {
	return strings.Join([]string{"resolve", src.Spec().GetId(), repo, revision}, "\x00")
}

// Caches a message under key, a failed write only logged
func (i *Inspector) remember(key string, msg proto.Message) {
	data, err := proto.Marshal(msg)
	if err != nil {
		return
	}
	if err := i.Cache.Put(key, data); err != nil {
		i.Log.Warn("cache write failed", "err", err)
	}
}

// Reads raw header facts, caching by content identity
func (i *Inspector) Raw(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group) (*v1.RawModel, error) {
	f := i.Formats.Get(g.FormatID)
	if f == nil {
		return nil, fmt.Errorf("no format reads %q", g.FormatID)
	}
	if missing := formats.Missing(f, g); len(missing) > 0 {
		return nil, fmt.Errorf("group %s missing %v", g.Name, missing)
	}
	key := rawKey(model, g)
	raw := &v1.RawModel{}
	if data, ok := i.Cache.Get(key, 0); ok && proto.Unmarshal(data, raw) == nil {
		raw.FormatId, raw.Group = g.FormatID, g.Name
		return raw, nil
	}
	open := func(ctx context.Context, a *v1.Artifact) (sources.Blob, error) { return src.Open(ctx, model, a) }
	raw, err := f.Read(ctx, open, g)
	if err != nil {
		return nil, err
	}
	i.remember(key, raw)
	return raw, nil
}

// Builds the descriptor for one group, with what its repository's listing says of it beside what its own files do
func (i *Inspector) Describe(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group) (*v1.Descriptor, error) {
	d, err := i.own(ctx, src, model, g)
	if err != nil {
		return nil, err
	}
	return i.placed(ctx, src, model, g, d), nil
}

// Builds the descriptor a group's own files give
func (i *Inspector) own(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group) (*v1.Descriptor, error) {
	raw, err := i.Raw(ctx, src, model, g)
	if err != nil {
		return nil, err
	}
	return i.Builder.Build(raw)
}

// The detail of the plan of a runtime that loads nothing onto this host
const Unplanned = "the model runs where its provider serves it, nothing loads onto this host"

// The plan of a runtime that loads nothing onto this host, as the relay of a provider's model: it places nothing and fits
func RemotePlan(free bool) *v1.MemoryPlan {
	return &v1.MemoryPlan{Verdict: v1.FitVerdict_FIT_VERDICT_FITS, Detail: Unplanned, Remote: true, AgainstFree: free}
}

// The context a provider reports for its model, zero when it reports none
func servedContext(d *v1.Descriptor) uint32 {
	limit := formats.ParamsOf(d.GetParams()).ContextTrain
	if limit < 1 || limit > math.MaxUint32 {
		return 0
	}
	return uint32(limit)
}

// Builds planning input from resolved overrides, memory, and calibration
func (i *Inspector) input(ctx context.Context, rt runtimes.Runtime, d *v1.Descriptor, profile *v1.HostProfile, overrides map[string]string, free bool, placement v1.Placement, repo string, self *v1.StoredModel, companions []*v1.StoredModel) (estimate.Input, error) {
	if rt.Remote() || rt.Policy() == nil {
		return estimate.Input{}, fmt.Errorf("runtime %s has no estimate policy", rt.ID())
	}
	models := companions
	if self != nil {
		models = append(append([]*v1.StoredModel{}, companions...), self)
	}
	overrides, err := runtimes.ResolveStore(rt, overrides, models)
	if err != nil {
		return estimate.Input{}, err
	}
	requested := explicitOverrides(overrides)
	params, err := runtimes.Assume(rt, overrides)
	if err != nil {
		return estimate.Input{}, err
	}
	draft := i.draftOf(ctx, rt, params, models)
	in := estimate.Input{
		Descriptor:    d,
		Family:        i.Builder.Family(d),
		Host:          profile,
		Params:        params,
		Requested:     requested,
		Free:          free,
		OverheadDelta: i.Calibration.Delta(rt.ID(), d.GetArchitecture()),
		CacheRatio:    i.Calibration.Ratio(rt.ID(), d.GetArchitecture()),
		Placement:     placement,
		Companions:    companions,
		Repo:          repo,
	}
	if draft != nil {
		in.Draft, in.DraftFamily = draft, i.Builder.Family(draft)
	}
	return in, nil
}

// explicitOverrides collects non-empty, non-auto parameter overrides before runtime defaults are assumed.
func explicitOverrides(overrides map[string]string) map[string]string {
	if len(overrides) == 0 {
		return nil
	}
	out := make(map[string]string, len(overrides))
	for k, v := range overrides {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || strings.EqualFold(trimmed, estimate.Auto) {
			continue
		}
		out[k] = trimmed
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// The named draft model from its stored descriptor or its header, nil when neither reads
func (i *Inspector) draftOf(ctx context.Context, rt runtimes.Runtime, params estimate.Params, models []*v1.StoredModel) *v1.Descriptor {
	var path string
	for _, p := range rt.Params() {
		if p.GetPicks() == "draft" {
			path = strings.TrimSpace(params.Str(p.GetName()))
		}
	}
	if path == "" || strings.EqualFold(path, runtimes.None) {
		return nil
	}
	for _, m := range models {
		for _, sa := range m.GetArtifacts() {
			role := sa.GetArtifact().GetRole()
			if filepath.Clean(sa.GetPath()) == filepath.Clean(path) && (role == v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS || role == v1.ArtifactRole_ARTIFACT_ROLE_INDEX) && m.GetDescriptor_() != nil {
				return m.GetDescriptor_()
			}
		}
	}
	d, err := i.header(ctx, rt, path)
	if err != nil {
		return nil
	}
	return d
}

// Describes a local file and its sibling shards from their headers, in a format the runtime serves
func (i *Inspector) header(ctx context.Context, rt runtimes.Runtime, path string) (*v1.Descriptor, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano())
	if d, ok := i.headers.Load(key); ok {
		return d.(*v1.Descriptor), nil
	}
	for _, id := range rt.Formats() {
		f := i.Formats.Get(id)
		if f == nil {
			continue
		}
		if _, ok := f.Classify(filepath.Base(path)); !ok {
			continue
		}
		g := &formats.Group{FormatID: id, Name: filepath.Base(path), Files: map[v1.ArtifactRole][]*v1.Artifact{}}
		for _, shard := range shards(path) {
			g.Weights = append(g.Weights, &v1.Artifact{Path: shard, FormatId: id, Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS})
		}
		open := func(_ context.Context, a *v1.Artifact) (sources.Blob, error) { return sources.OpenFile(a.GetPath()) }
		raw, err := f.Read(ctx, open, g)
		if err != nil {
			return nil, err
		}
		d, err := i.Builder.Build(raw)
		if err != nil {
			return nil, err
		}
		i.headers.Store(key, d)
		return d, nil
	}
	return nil, fmt.Errorf("%s reads none of %s from it", rt.ID(), strings.Join(rt.Formats(), ", "))
}

// Every shard of a split file in order, the file alone when it is not one
func shards(path string) []string {
	dir, base := filepath.Split(path)
	ext := filepath.Ext(base)
	names := formats.Shards(strings.TrimSuffix(base, ext))
	if len(names) <= 1 {
		return []string{path}
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, filepath.Join(dir, name+ext))
	}
	return out
}

// Plans memory use as the runtime will run it, with what the plan leaves uncounted
func (i *Inspector) Plan(ctx context.Context, rt runtimes.Runtime, d *v1.Descriptor, profile *v1.HostProfile, overrides map[string]string, free bool, placement v1.Placement, repo string, self *v1.StoredModel, companions []*v1.StoredModel) (*v1.MemoryPlan, string, error) {
	return i.plan(ctx, rt, d, profile, overrides, free, placement, repo, self, companions, false, "")
}

// Plans memory use for a launch on one install, whose own tool sizes the plan when it carries one
func (i *Inspector) PlanOn(ctx context.Context, rt runtimes.Runtime, installID string, d *v1.Descriptor, profile *v1.HostProfile, overrides map[string]string, free bool, placement v1.Placement, repo string, self *v1.StoredModel, companions []*v1.StoredModel) (*v1.MemoryPlan, string, error) {
	return i.plan(ctx, rt, d, profile, overrides, free, placement, repo, self, companions, false, installID)
}

// Plans memory use, an unset context as the runtime will pick it or, to reach, as the largest that fits
func (i *Inspector) plan(ctx context.Context, rt runtimes.Runtime, d *v1.Descriptor, profile *v1.HostProfile, overrides map[string]string, free bool, placement v1.Placement, repo string, self *v1.StoredModel, companions []*v1.StoredModel, reach bool, installID string) (*v1.MemoryPlan, string, error) {
	in, err := i.input(ctx, rt, d, profile, overrides, free, placement, repo, self, companions)
	if err != nil {
		return nil, "", err
	}
	in.Reach = reach
	plan, err := rt.Policy().Plan(in)
	if err != nil {
		var ok bool
		if in, plan, ok = i.projectFallback(ctx, rt, in, self, installID); !ok {
			return nil, "", err
		}
	} else {
		in, plan = i.projected(ctx, rt, in, plan, self, installID)
	}
	return plan, rt.Policy().PlanWarning(in, plan), nil
}

// Builds the full fit table for a model
func (i *Inspector) Inspect(ctx context.Context, req *v1.InspectRequest) (*v1.InspectResponse, error) {
	src, model, err := i.Resolve(ctx, req.GetSourceId(), req.GetRepo(), req.GetRevision())
	if err != nil {
		return nil, err
	}
	c, err := i.constraint(ctx, req.GetSlotId())
	if err != nil {
		return nil, err
	}
	profile := c.Profile
	listed := i.Formats.Groups(model)
	groups := selectGroups(listed, req.GetGroups())
	// Use requested runtimes, the slot's runtime, or all compatible runtimes.
	ids := req.GetRuntimeIds()
	if len(ids) == 0 && c.RuntimeID != "" {
		ids = []string{c.RuntimeID}
	}
	named := len(ids) > 0
	list := i.selectRuntimes(ids, profile)
	contexts := req.GetContexts()
	if len(contexts) == 0 {
		contexts = i.Contexts
	}
	resp := &v1.InspectResponse{Model: model}
	// Stored parts available for diffusion file params.
	companions, err := i.Companions(req.GetSourceId(), req.GetRepo(), "")
	if err != nil {
		return nil, err
	}
	// Deduplicate warnings across contexts.
	seen := map[string]bool{}
	warn := func(format string, args ...any) {
		w := fmt.Sprintf(format, args...)
		if !seen[w] {
			seen[w] = true
			resp.Warnings = append(resp.Warnings, w)
		}
	}
	for _, w := range model.GetWarnings() {
		warn("%s", w)
	}
	// Request params override slot defaults.
	layered := runtimes.Merge(c.Params, req.GetParams())
	descriptors := make([]*v1.Descriptor, len(groups))
	warnings := make([]string, len(groups))
	failures := make([]error, len(groups))
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(describeMax)
	for idx, g := range groups {
		eg.Go(func() error {
			dctx, cancel := context.WithTimeout(gctx, describeTimeout)
			defer cancel()
			d, err := i.Describe(dctx, src, model, g)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) && gctx.Err() == nil {
					warnings[idx] = fmt.Sprintf("%s: the headers took longer than %s to read", g.Name, describeTimeout)
				} else {
					warnings[idx] = fmt.Sprintf("%s: the header could not be read, %v", g.Name, err)
				}
				failures[idx] = err
				return nil
			}
			descriptors[idx] = d
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, err
	}
	// If every weight file is inaccessible, return the access error.
	if denied := deniedAll(failures); denied != nil {
		return nil, denied
	}
	for idx, d := range descriptors {
		if d == nil {
			warn("%s", warnings[idx])
			continue
		}
		// Headers identifying adapters or importance matrices override weight filenames.
		if kind := d.GetMetadata()[typeKey]; kind != "" && kind != modelType {
			for _, a := range groups[idx].Weights {
				a.Role, a.Group = v1.ArtifactRole_ARTIFACT_ROLE_OTHER, ""
			}
			continue
		}
		resp.Descriptors = append(resp.Descriptors, d)
		// Prefer installed runtimes that support the format.
		for _, rt := range i.planners(list, d, named) {
			// A provider's model loads nothing here, so it has one row saying so, at the context its provider reports
			if rt.Remote() || rt.Policy() == nil {
				resp.Rows = append(resp.Rows, &v1.FitRow{Group: d.GetGroup(), RuntimeId: rt.ID(), Context: servedContext(d), Plan: RemotePlan(false), Free: RemotePlan(true)})
				continue
			}
			// Show the largest fitting context before the requested context grid.
			rows := []uint32{}
			if rt.Policy().ContextParam != "" && len(req.GetContexts()) == 0 {
				rows = append(rows, 0)
			}
			for _, n := range append(rows, planContexts(contexts, d, len(req.GetContexts()) > 0)...) {
				overrides := withContext(runtimes.Merge(i.defaults(rt), layered), rt.Policy().ContextParam, n)
				// Report fit against both available and total memory.
				self := i.stored(req.GetSourceId(), req.GetRepo(), d.GetGroup())
				beside := i.withListedParts(companions, model, listed, groups[idx], d)
				plan, warning, err := i.plan(ctx, rt, d, profile, overrides, false, c.Placement, req.GetRepo(), self, beside, n == 0, c.InstallID)
				var now *v1.MemoryPlan
				if err == nil {
					now, _, err = i.plan(ctx, rt, d, profile, overrides, true, c.Placement, req.GetRepo(), self, beside, n == 0, c.InstallID)
				}
				if err != nil {
					warn("%s", planFailure(d, rt, err))
					i.Log.Debug("plan failed", "group", d.GetGroup(), "runtime", rt.ID(), "err", err)
					continue
				}
				if warning != "" {
					warn("%s: %s", d.GetGroup(), warning)
				}
				resp.Rows = append(resp.Rows, &v1.FitRow{Group: d.GetGroup(), RuntimeId: rt.ID(), Context: n, Plan: plan, Free: now})
			}
		}
	}
	return resp, nil
}

// Returns a planning error message and logs the underlying error.
func planFailure(d *v1.Descriptor, rt runtimes.Runtime, err error) string {
	var missing *estimate.MissingError
	if errors.As(err, &missing) {
		return fmt.Sprintf("%s: %v, so memory on %s cannot be planned", d.GetGroup(), missing, rt.Name())
	}
	return fmt.Sprintf("%s: memory on %s cannot be planned", d.GetGroup(), rt.Name())
}

// The source, listing and group a request names, asked of the source
func (i *Inspector) remote(ctx context.Context, req *v1.EstimateRequest) (sources.Source, *v1.Model, *formats.Group, error) {
	src, model, err := i.Resolve(ctx, req.GetSourceId(), req.GetRepo(), req.GetRevision())
	if err != nil {
		return nil, nil, nil, err
	}
	g, err := i.Group(ctx, src, model, req.GetGroup())
	return src, model, g, err
}

// Plans one group on one runtime, a stored group from its own descriptor as a launch reads it
func (i *Inspector) Estimate(ctx context.Context, req *v1.EstimateRequest) (*v1.EstimateResponse, error) {
	self := i.stored(req.GetSourceId(), req.GetRepo(), req.GetGroup())
	d, formatID := self.GetDescriptor_(), self.GetFormatId()
	var src sources.Source
	var model *v1.Model
	var g *formats.Group
	var err error
	if d == nil || d.GetKind() == v1.ModelKind_MODEL_KIND_UNSPECIFIED || !descriptor.Current(d) {
		if src, model, g, err = i.remote(ctx, req); err != nil {
			return nil, err
		}
		if d, err = i.Describe(ctx, src, model, g); err != nil {
			return nil, err
		}
		formatID = g.FormatID
	}
	c, err := i.constraint(ctx, req.GetSlotId())
	if err != nil {
		return nil, err
	}
	profile := c.Profile
	// Use the slot's runtime unless the request specifies one.
	runtimeID := req.GetRuntimeId()
	if runtimeID == "" {
		runtimeID = c.RuntimeID
	}
	if runtimeID == "" {
		fallback, err := i.DefaultRuntime(profile, formatID, d)
		if err != nil {
			return nil, err
		}
		runtimeID = fallback.ID()
	}
	rt, err := i.Runtimes.Get(runtimeID)
	if err != nil {
		return nil, err
	}
	if formatID != "" && !slices.Contains(rt.Formats(), formatID) {
		return nil, fmt.Errorf("%w: %s reads %s, not %s", runtimes.ErrParam, rt.Name(), strings.Join(rt.Formats(), ", "), formatID)
	}
	// A runtime that loads nothing onto this host, as the relay of a provider's model, has no memory to plan and fits any host
	if rt.Remote() || rt.Policy() == nil {
		return &v1.EstimateResponse{Plan: RemotePlan(req.GetFree()), Descriptor_: d}, nil
	}
	// Request params override slot params over the runtime's defaults, an exact request leaving the slot's out
	slotParams := c.Params
	if req.GetExact() {
		slotParams = nil
	}
	overrides := runtimes.Merge(i.defaults(rt), slotParams, req.GetParams())
	companions, err := i.Companions(req.GetSourceId(), req.GetRepo(), req.GetGroup())
	if err != nil {
		return nil, err
	}
	// A group asked of its source is sized with the parts its listing shows, a stored one with the ones stored beside it
	if g != nil {
		companions = i.withListedParts(companions, model, i.Formats.Groups(model), g, d)
	}
	in, err := i.input(ctx, rt, d, profile, overrides, req.GetFree(), c.Placement, req.GetRepo(), self, companions)
	if err != nil {
		return nil, err
	}
	// The slot's pinned install runs the launch unless the request names its own, carries every
	// setting itself, or names a runtime other than the slot's, as a run into the slot resolves it
	installID := req.GetInstallId()
	if installID == "" && !req.GetExact() && c.RuntimeID == rt.ID() {
		installID = c.InstallID
	}
	plan, err := rt.Policy().Plan(in)
	if err != nil {
		var ok bool
		if in, plan, ok = i.projectFallback(ctx, rt, in, self, installID); !ok {
			return nil, err
		}
	} else {
		in, plan = i.projected(ctx, rt, in, plan, self, installID)
	}
	parts := rt.Policy().MissingParts(in, plan)
	// Only parts the plan lacks are looked up at the source, which a stored group was not asked until here
	if len(parts) > 0 && g == nil {
		if src, model, g, err = i.remote(ctx, req); err != nil {
			return nil, err
		}
	}
	missing, err := i.missing(ctx, src, model, g, d, parts)
	if err != nil {
		return nil, err
	}
	return &v1.EstimateResponse{Plan: plan, Descriptor_: d, Params: i.withChoices(ctx, rt, installID, rt.Policy().ParamStates(in, plan)), Warning: rt.Policy().PlanWarning(in, plan), Missing: missing}, nil
}

// Adds the values the launch's install offers for a param to the param's state.
func (i *Inspector) withChoices(ctx context.Context, rt runtimes.Runtime, installID string, states []*v1.ParamState) []*v1.ParamState {
	c, ok := rt.(runtimes.InstallChoices)
	if !ok || i.Install == nil {
		return states
	}
	install, err := i.Install(ctx, rt.ID(), installID)
	if err != nil {
		return states
	}
	choices := c.Choices(install)
	for _, name := range slices.Sorted(maps.Keys(choices)) {
		at := slices.IndexFunc(states, func(s *v1.ParamState) bool { return s.GetName() == name })
		if at < 0 {
			states = append(states, &v1.ParamState{Name: name})
			at = len(states) - 1
		}
		states[at].Choices = choices[name]
	}
	return states
}

// Resolves missing slots and associates each part with its runtime param.
func (i *Inspector) missing(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, d *v1.Descriptor, parts []estimate.Missing) ([]*v1.Part, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	plan, err := i.Parts(ctx, src, model, g, d)
	if err != nil {
		return nil, err
	}
	var out []*v1.Part
	for _, part := range parts {
		found := false
		for _, pick := range plan.Picks {
			if pick.Fill.Slot != part.Slot {
				continue
			}
			p := pick.Proto()
			p.Param = part.Param
			out = append(out, p)
			found = true
		}
		if !found {
			out = append(out, &v1.Part{Slot: part.Slot, Label: blueprint.Label(part.Slot), Param: part.Param, Required: true, Error: "slot not defined for this model"})
		}
	}
	return out, nil
}

func (i *Inspector) selectRuntimes(ids []string, profile *v1.HostProfile) []runtimes.Runtime {
	if len(ids) > 0 {
		var out []runtimes.Runtime
		for _, id := range ids {
			if rt, err := i.Runtimes.Get(id); err == nil {
				out = append(out, rt)
			}
		}
		return out
	}
	var compatible []runtimes.Runtime
	for _, rt := range i.Runtimes.List() {
		if ok, _ := runtimes.Compatible(rt, profile); ok {
			compatible = append(compatible, rt)
		}
	}
	if len(compatible) == 0 {
		return i.Runtimes.List()
	}
	return compatible
}

// Returns the first error if all failures denied access.
func deniedAll(failures []error) error {
	var first error
	for _, err := range failures {
		if err == nil || !(sources.IsStatus(err, http.StatusUnauthorized) || sources.IsStatus(err, http.StatusForbidden)) {
			return nil
		}
		if first == nil {
			first = err
		}
	}
	return first
}

func selectGroups(groups []*formats.Group, names []string) []*formats.Group {
	if len(names) == 0 {
		return groups
	}
	var out []*formats.Group
	for _, g := range groups {
		if slices.Contains(names, g.Name) {
			out = append(out, g)
		}
	}
	return out
}

// Sets a grid row's context length, the solved row keeping a context the slot or request sets
func withContext(params map[string]string, name string, n uint32) map[string]string {
	out := make(map[string]string, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	switch {
	case name == "":
	case n > 0:
		out[name] = fmt.Sprint(n)
	case strings.TrimSpace(out[name]) == "":
		out[name] = estimate.Auto
	}
	return out
}

// Keys cached headers by the builder revision and the weight, config, and projector digests.
// Uses source paths when digests are unavailable.
func rawKey(model *v1.Model, g *formats.Group) string {
	parts := []string{"raw", g.FormatID, descriptor.Revision}
	add := func(a *v1.Artifact) {
		if a.GetSha256() != "" {
			parts = append(parts, a.GetSha256())
			return
		}
		parts = append(parts, model.GetSourceId(), model.GetRepo(), model.GetCommit(), a.GetPath(), fmt.Sprint(a.GetSizeBytes()))
	}
	for _, a := range g.Weights {
		add(a)
	}
	for _, a := range g.Files[v1.ArtifactRole_ARTIFACT_ROLE_CONFIG] {
		add(a)
	}
	if files := g.Files[v1.ArtifactRole_ARTIFACT_ROLE_PROJECTOR]; len(files) > 0 {
		add(files[0])
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return "raw\x00" + g.FormatID + "\x00" + hex.EncodeToString(sum[:])
}
