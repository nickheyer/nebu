// Package pull moves weight groups from sources into the store.
package pull

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lotekrelay/nebu/internal/inspect"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
	"github.com/lotekrelay/nebu/pkg/transfer"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	kindPull   = "pull"
	kindVerify = "verify"
	// Group the files of a repository without weight groups land in
	looseGroup = "default"
)

// Resolves and downloads groups into the store.
type Puller struct {
	Inspector *inspect.Inspector
	Store     *store.Store
	Fetcher   *transfer.Fetcher
	Tasks     *tasks.Manager
	Events    *events.Bus
	// Models protected from eviction.
	Keep func(*v1.StoredModel) bool
	// Bytes the store's filesystem keeps free after a pull
	MinFree atomic.Uint64
	// Members holding models, looked at before the internet. Nil outside a mesh.
	Mesh Mesh
}

type groupT = formats.Group

// One group to download and store.
type landing struct {
	src   sources.Source
	model *v1.Model
	g     *formats.Group
	// Selected files. Nil selects the whole group.
	files []*v1.Artifact
	// Descriptor from headers, or nil if unreadable.
	descriptor *v1.Descriptor
	// Companion slot, or empty for the model itself.
	slot string
	// Whether the landed files join what the group already holds instead of replacing it
	merge bool
}

func (l *landing) artifacts() []*v1.Artifact {
	if l.files != nil {
		return l.files
	}
	return inspect.GroupArtifacts(l.g)
}

// Returns total bytes and bytes missing from the store.
func (p *Puller) sizes(landings []*landing) (total, need uint64) {
	for _, l := range landings {
		for _, a := range l.artifacts() {
			total += a.GetSizeBytes()
			if a.GetSha256() == "" || !p.Store.HasBlob(store.Digest(a.GetSha256())) {
				need += a.GetSizeBytes()
			}
		}
	}
	return total, need
}

// Checks disk space, including space recoverable through eviction. The space kept free is kept from weights: a provider's
// model lands as a reference of a few bytes, which a disk below that floor still takes.
func (p *Puller) room(landings []*landing) error {
	_, need := p.sizes(landings)
	floor := p.MinFree.Load()
	if !slices.ContainsFunc(landings, func(l *landing) bool { return sources.ProviderOf(l.src.Spec().GetKind()) == nil }) {
		floor = 0
	}
	return p.roomBytes(need, floor)
}

// Checks disk space for a number of bytes with a floor left free after them, including space recoverable through eviction
func (p *Puller) roomBytes(need, floor uint64) error {
	st, err := host.Stat(p.Store.Root())
	if err != nil {
		return fmt.Errorf("room in %s: %w", p.Store.Root(), err)
	}
	freeable, err := p.Store.Evictable(need, p.Keep)
	if err != nil {
		return fmt.Errorf("room in %s: %w", p.Store.Root(), err)
	}
	free := st.GetFreeBytes() + freeable
	if need+floor <= free {
		return nil
	}
	if floor > 0 {
		return fmt.Errorf("%w: needs %s with %s kept free, %s free on %s", store.ErrNoRoom, estimate.Human(need), estimate.Human(floor), estimate.Human(st.GetFreeBytes()), st.GetPath())
	}
	return fmt.Errorf("%w: needs %s, %s free on %s", store.ErrNoRoom, estimate.Human(need), estimate.Human(st.GetFreeBytes()), st.GetPath())
}

// Pull downloads a group with the blueprint parts its header names, the group alone when the
// header is unreadable, a part cannot be placed or alone is set
func (p *Puller) Pull(ctx context.Context, req *v1.PullRequest) (*v1.Task, error) {
	if req.GetRaw() {
		return p.pullRaw(ctx, req)
	}
	if len(req.GetPaths()) > 0 {
		return p.pullFiles(ctx, req)
	}
	// Members holding the model are nearer than any source, serve a repair its missing blobs, and
	// name the group when the request does not.
	if p.Mesh != nil {
		named, holders, err := p.meshHolders(ctx, req)
		if err != nil {
			return nil, err
		}
		if len(holders) > 0 {
			return p.pullFromMesh(ctx, named, holders)
		}
	}
	src, model, err := p.Inspector.Resolve(ctx, req.GetSourceId(), req.GetRepo(), req.GetRevision())
	if err != nil {
		return nil, err
	}
	g, err := p.Inspector.Group(ctx, src, model, req.GetGroup())
	if err != nil {
		// If the repository contains no recognized weight groups at all, fall back to a raw verbatim pull
		// so arbitrary artifacts (custom checkpoints, ONNX, archives, binaries) remain usable without classification.
		if len(p.Inspector.Formats.Groups(model)) == 0 && len(model.GetArtifacts()) > 0 {
			return p.pullRawResolved(ctx, src, model, req)
		}
		return nil, err
	}
	own := &landing{src: src, model: model, g: g}
	landings := []*landing{own}
	var notes []string
	var plan *inspect.Plan
	if own.descriptor, err = p.Inspector.Describe(ctx, src, model, g); err != nil {
		notes = append(notes, fmt.Sprintf("%s %s: no readable header, the group lands without a descriptor and without parts: %v", model.GetRepo(), g.Name, err))
	} else if !req.GetAlone() {
		if plan, err = p.Inspector.Parts(ctx, src, model, g, own.descriptor); err != nil {
			plan = nil
			notes = append(notes, fmt.Sprintf("%s %s: parts could not be planned, the group lands on its own: %v", model.GetRepo(), g.Name, err))
		}
		// A speech checkpoint is loaded from its repository as published, so files at and below it that belong to no
		// weight group land in its group
		if beside := p.Inspector.Beside(model, g, own.descriptor); len(beside) > 0 {
			own.files = append(inspect.GroupArtifacts(g), beside...)
		}
	}
	if plan != nil {
		for _, pick := range plan.Pulls() {
			landings = append(landings, &landing{src: pick.Source, model: pick.Model, g: pick.Group, files: pick.Files, descriptor: pick.Descriptor, slot: pick.Fill.Slot})
		}
	}
	if err := p.room(landings); err != nil {
		return nil, err
	}
	labels := map[string]string{"source": model.GetSourceId(), "repo": model.GetRepo(), "group": g.Name, "parts": strconv.Itoa(len(landings) - 1)}
	title := fmt.Sprintf("pull %s %s", model.GetRepo(), g.Name)
	if n := len(landings) - 1; n == 1 {
		title += " and 1 part"
	} else if n > 1 {
		title += fmt.Sprintf(" and %d parts", n)
	}
	return p.Tasks.Start(kindPull, title, labels, func(ctx context.Context, h *tasks.Handle) error {
		for _, n := range notes {
			h.Logf("%s", n)
		}
		if plan != nil {
			for _, pick := range plan.Picks {
				switch {
				case pick.Stored != nil:
					h.Logf("%s (%s): %s %s already stored", pick.Fill.Slot, pick.Fill.Name, pick.Stored.GetRepo(), pick.Stored.GetGroup())
				case pick.Bundled:
					h.Logf("%s (%s): bundled", pick.Fill.Slot, pick.Fill.Name)
				case pick.Err != nil && pick.Fill.Required:
					h.Logf("%s (%s, required): not found, pull it separately: %v", pick.Fill.Slot, pick.Fill.Name, pick.Err)
				case pick.Err != nil:
					h.Logf("%s (%s, not required): %v", pick.Fill.Slot, pick.Fill.Name, pick.Err)
				}
			}
		}
		return p.run(ctx, h, landings)
	}), nil
}

// Pulls named files of a repository into the stored model they belong to, members serving them before the source
func (p *Puller) pullFiles(ctx context.Context, req *v1.PullRequest) (*v1.Task, error) {
	src, model, err := p.Inspector.Resolve(ctx, req.GetSourceId(), req.GetRepo(), req.GetRevision())
	if err != nil {
		return nil, err
	}
	groups := p.Inspector.Formats.Groups(model)
	var named *formats.Group
	if req.GetGroup() != "" {
		if named, err = formats.FindGroup(groups, req.GetGroup()); err != nil {
			return nil, err
		}
	}
	byGroup := map[*formats.Group][]*v1.Artifact{}
	var order []*formats.Group
	var paths []string
	var loose *formats.Group
	for _, path := range req.GetPaths() {
		if slices.Contains(paths, path) {
			continue
		}
		a := fileOf(model, path)
		if a == nil {
			return nil, fmt.Errorf("%s has no file %s at %s", model.GetRepo(), path, model.GetRevision())
		}
		g := p.groupOf(groups, named, model, a)
		if g == nil {
			if loose == nil {
				loose = &formats.Group{Name: looseGroup, Files: map[v1.ArtifactRole][]*v1.Artifact{}}
			}
			g = loose
		}
		if _, seen := byGroup[g]; !seen {
			order = append(order, g)
		}
		byGroup[g] = append(byGroup[g], a)
		paths = append(paths, path)
	}
	var notes []string
	var fromNet []*landing
	var fromMesh []*meshLanding
	for _, g := range order {
		l := &landing{src: src, model: model, g: g, files: byGroup[g], merge: true, slot: req.GetSlot()}
		if g == loose {
			notes = append(notes, fmt.Sprintf("%s has no weight group, its files are kept under %s", model.GetRepo(), looseGroup))
		} else if l.descriptor, err = p.Inspector.Describe(ctx, src, model, g); err != nil {
			notes = append(notes, fmt.Sprintf("%s %s: no readable header, the files land without a descriptor: %v", model.GetRepo(), g.Name, err))
		}
		if p.Mesh != nil {
			if hs := p.Mesh.Holders(ctx, model.GetSourceId(), model.GetRepo(), g.Name); len(hs) > 0 {
				ml, err := p.meshLanding(ctx, hs, model.GetSourceId(), model.GetRepo(), g.Name, l.files, "", &notes)
				if err == nil {
					ml.net, ml.descriptor, ml.merge = l, l.descriptor, true
					fromMesh = append(fromMesh, ml)
					continue
				}
				notes = append(notes, fmt.Sprintf("%s %s: %v, pulling from %s", model.GetRepo(), g.Name, err, model.GetSourceId()))
			}
		}
		fromNet = append(fromNet, l)
	}
	if err := p.roomFor(fromMesh, fromNet); err != nil {
		return nil, err
	}
	labels := map[string]string{"source": model.GetSourceId(), "repo": model.GetRepo(), "files": strconv.Itoa(len(paths))}
	if len(order) == 1 {
		labels["group"] = order[0].Name
	}
	title := fmt.Sprintf("pull %s %d files", model.GetRepo(), len(paths))
	if len(paths) == 1 {
		labels["path"] = paths[0]
		title = fmt.Sprintf("pull %s %s", model.GetRepo(), paths[0])
	}
	return p.Tasks.Start(kindPull, title, labels, func(ctx context.Context, h *tasks.Handle) error {
		for _, n := range notes {
			h.Logf("%s", n)
		}
		if len(fromMesh) > 0 {
			return p.runMesh(ctx, h, fromMesh, fromNet)
		}
		return p.run(ctx, h, fromNet)
	}), nil
}

// pullRaw downloads a repository's files verbatim under format_id="raw" with zero format or header parsing.
func (p *Puller) pullRaw(ctx context.Context, req *v1.PullRequest) (*v1.Task, error) {
	src, model, err := p.Inspector.Resolve(ctx, req.GetSourceId(), req.GetRepo(), req.GetRevision())
	if err != nil {
		return nil, err
	}
	return p.pullRawResolved(ctx, src, model, req)
}

func (p *Puller) pullRawResolved(_ context.Context, src sources.Source, model *v1.Model, req *v1.PullRequest) (*v1.Task, error) {
	var files []*v1.Artifact
	if len(req.GetPaths()) > 0 {
		seen := map[string]bool{}
		for _, path := range req.GetPaths() {
			if seen[path] {
				continue
			}
			a := fileOf(model, path)
			if a == nil {
				return nil, fmt.Errorf("%s has no file %s at %s", model.GetRepo(), path, model.GetRevision())
			}
			seen[path] = true
			files = append(files, a)
		}
	} else {
		files = append(files, model.GetArtifacts()...)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%s has no downloadable artifacts at %s", model.GetRepo(), model.GetRevision())
	}
	groupName := cmp.Or(strings.TrimSpace(req.GetGroup()), looseGroup)
	g := &formats.Group{
		FormatID: "raw",
		Name:     groupName,
		Files:    map[v1.ArtifactRole][]*v1.Artifact{},
	}
	own := &landing{
		src:   src,
		model: model,
		g:     g,
		files: files,
		merge: len(req.GetPaths()) > 0,
	}
	landings := []*landing{own}
	if err := p.room(landings); err != nil {
		return nil, err
	}
	labels := map[string]string{
		"source": model.GetSourceId(),
		"repo":   model.GetRepo(),
		"group":  groupName,
		"format": "raw",
		"files":  strconv.Itoa(len(files)),
	}
	title := fmt.Sprintf("pull %s %s (raw)", model.GetRepo(), groupName)
	return p.Tasks.Start(kindPull, title, labels, func(ctx context.Context, h *tasks.Handle) error {
		h.Logf("%s %s: storing %d file(s) verbatim as raw artifacts", model.GetRepo(), groupName, len(files))
		return p.run(ctx, h, landings)
	}), nil
}

// Named group, else a stored one holding the file, else any holding it, else a stored one, else the first
func (p *Puller) groupOf(groups []*formats.Group, named *formats.Group, model *v1.Model, a *v1.Artifact) *formats.Group {
	if named != nil {
		return named
	}
	stored := func(list []*formats.Group) *formats.Group {
		for _, g := range list {
			if _, err := p.Store.ReadManifest(model.GetSourceId(), model.GetRepo(), g.Name); err == nil {
				return g
			}
		}
		return nil
	}
	var holding []*formats.Group
	for _, g := range groups {
		if holdsPath(g, a.GetPath()) {
			holding = append(holding, g)
		}
	}
	if g := stored(holding); g != nil {
		return g
	}
	if len(holding) > 0 {
		return holding[0]
	}
	if g := stored(groups); g != nil {
		return g
	}
	if len(groups) > 0 {
		return groups[0]
	}
	return nil
}

// The repository's artifact at a path, nil when it lists none there
func fileOf(model *v1.Model, path string) *v1.Artifact {
	for _, a := range model.GetArtifacts() {
		if a.GetPath() == path {
			return a
		}
	}
	return nil
}

// Whether a group's weights or attached files include the path
func holdsPath(g *formats.Group, path string) bool {
	for _, a := range inspect.GroupArtifacts(g) {
		if a.GetPath() == path {
			return true
		}
	}
	for _, list := range g.Files {
		for _, a := range list {
			if a.GetPath() == path {
				return true
			}
		}
	}
	return false
}

// Adds the files a group already holds to a manifest of those just landed, a landed file replacing its namesake
func joinStored(stored, have *v1.StoredModel) {
	landed := map[string]bool{}
	for _, sa := range stored.GetArtifacts() {
		landed[sa.GetArtifact().GetPath()] = true
	}
	for _, sa := range have.GetArtifacts() {
		if landed[sa.GetArtifact().GetPath()] {
			continue
		}
		stored.Artifacts = append(stored.Artifacts, sa)
		stored.Bytes += sa.GetArtifact().GetSizeBytes()
	}
	if stored.Descriptor_ == nil {
		stored.Descriptor_ = have.GetDescriptor_()
	}
	stored.UsedAt = have.GetUsedAt()
}

// How many of a group's files a manifest holds
func heldOf(stored *v1.StoredModel, all []*v1.Artifact) int {
	held := map[string]bool{}
	for _, sa := range stored.GetArtifacts() {
		held[sa.GetArtifact().GetPath()] = true
	}
	n := 0
	for _, a := range all {
		if held[a.GetPath()] {
			n++
		}
	}
	return n
}

// Marks a manifest a model once it holds every file of its group and a component until then, answering which
func (p *Puller) settle(stored *v1.StoredModel, d *v1.Descriptor, all []*v1.Artifact) bool {
	if all == nil || heldOf(stored, all) < len(all) {
		arch := d.GetArchitecture()
		if arch == "" {
			arch = stored.GetDescriptor_().GetArchitecture()
		}
		stored.Descriptor_ = &v1.Descriptor{FormatId: stored.GetFormatId(), Group: stored.GetGroup(), Architecture: arch, Kind: v1.ModelKind_MODEL_KIND_COMPONENT}
		stored.Runtimes = 0
		return false
	}
	switch {
	case d != nil:
		stored.Descriptor_ = d
	case stored.GetDescriptor_().GetKind() == v1.ModelKind_MODEL_KIND_COMPONENT:
		// The placeholder of a partial group, with no header read to replace it
		stored.Descriptor_ = nil
	}
	stored.Runtimes = 0
	if sd := stored.GetDescriptor_(); sd != nil {
		stored.Runtimes = p.Inspector.Runtimes.MaskFor(stored.GetFormatId(), sd)
	}
	return true
}

// Downloads the model and its parts with shared progress.
func (p *Puller) run(ctx context.Context, h *tasks.Handle, landings []*landing) error {
	total, need := p.sizes(landings)
	h.Progress(0, 0, "resolving")
	// Evict least recently used models, protecting groups in this pull.
	keys := map[string]bool{}
	for _, l := range landings {
		keys[store.Key(l.model.GetSourceId(), l.model.GetRepo(), l.g.Name)] = true
	}
	evicted, release, err := p.Store.Evict(need, func(m *v1.StoredModel) bool {
		return keys[store.Key(m.GetSourceId(), m.GetRepo(), m.GetGroup())] || (p.Keep != nil && p.Keep(m))
	})
	defer release()
	for _, m := range evicted {
		h.Logf("evicted %s %s, unused since %s", m.GetRepo(), m.GetGroup(), store.LastUse(m).Format(time.RFC3339))
		p.Events.Publish(v1.EventKind_EVENT_KIND_MODEL, v1.EventAction_EVENT_ACTION_DELETED, store.Key(m.GetSourceId(), m.GetRepo(), m.GetGroup()), m)
	}
	if len(evicted) > 0 {
		p.AnnounceStore()
	}
	if err != nil {
		return fmt.Errorf("evict: %w", err)
	}
	// Block garbage collection until all manifests are written.
	defer p.Store.Hold()()
	h.ProgressBytes(0, total, "fetching")
	for _, l := range landings {
		if l.slot != "" {
			h.Logf("%s: pulling %s %s", l.slot, l.model.GetRepo(), l.g.Name)
		}
		if err := p.land(ctx, h, l); err != nil {
			if l.slot != "" {
				return fmt.Errorf("%s from %s %s: %w", l.slot, l.model.GetRepo(), l.g.Name, err)
			}
			return err
		}
	}
	h.ProgressBytes(total, total, "done")
	return nil
}

// AnnounceStore publishes store counters.
func (p *Puller) AnnounceStore() {
	st, err := p.Store.Status()
	if err != nil {
		return
	}
	p.Events.Publish(v1.EventKind_EVENT_KIND_STORE, v1.EventAction_EVENT_ACTION_UPDATED, st.GetPath(), st)
}

// Downloads a group, links its files, and writes its manifest.
func (p *Puller) land(ctx context.Context, h *tasks.Handle, l *landing) error {
	src, model, g := l.src, l.model, l.g
	key := store.Key(model.GetSourceId(), model.GetRepo(), g.Name)
	unlock := p.Store.Lock(key)
	defer unlock()
	stored := &v1.StoredModel{
		SourceId: model.GetSourceId(),
		Repo:     model.GetRepo(),
		Revision: model.GetRevision(),
		Commit:   model.GetCommit(),
		Group:    g.Name,
		FormatId: g.FormatID,
	}
	if l.descriptor != nil {
		stored.Descriptor_ = l.descriptor
		stored.Runtimes = p.Inspector.Runtimes.MaskFor(g.FormatID, l.descriptor)
	} else if l.files == nil {
		h.Logf("%s %s: descriptor unavailable", model.GetRepo(), g.Name)
	}
	// Store partial groups as components, such as a tokenizer.
	if l.files != nil && l.slot != "" {
		stored.Descriptor_ = &v1.Descriptor{FormatId: g.FormatID, Group: g.Name, Architecture: strings.TrimPrefix(l.slot, "text_encoder."), Kind: v1.ModelKind_MODEL_KIND_COMPONENT}
		stored.Runtimes = 0
	}
	for _, a := range l.artifacts() {
		if err := ctx.Err(); err != nil {
			return err
		}
		digest, err := p.fetch(ctx, h, src, model, a)
		if err != nil {
			return fmt.Errorf("%s: %w", a.GetPath(), err)
		}
		// Preserve paths relative to the group's root.
		rel := a.GetPath()
		if g.Root != "" {
			rel = strings.TrimPrefix(rel, g.Root+"/")
		}
		linked, err := p.Store.Link(model.GetSourceId(), model.GetRepo(), g.Name, rel, digest)
		if err != nil {
			return err
		}
		stored.Artifacts = append(stored.Artifacts, &v1.StoredArtifact{Artifact: a, Digest: digest, Path: linked})
		// The blob's own size, since a source may list its files without their sizes
		n, err := p.Store.BlobSize(digest)
		if err != nil {
			return fmt.Errorf("%s: %w", a.GetPath(), err)
		}
		stored.Bytes += n
	}
	if l.merge {
		if have, err := p.Store.ReadManifest(model.GetSourceId(), model.GetRepo(), g.Name); err == nil {
			joinStored(stored, have)
		}
		if g.FormatID != "raw" {
			if all := inspect.GroupArtifacts(g); !p.settle(stored, l.descriptor, all) && len(all) > 0 {
				h.Logf("%s %s holds %d of %d files, kept as a component until the rest land", model.GetRepo(), g.Name, heldOf(stored, all), len(all))
			}
		}
	}
	dir, err := p.Store.GroupDir(model.GetSourceId(), model.GetRepo(), g.Name)
	if err != nil {
		return err
	}
	stored.Path = dir
	stored.PulledAt = timestamppb.Now()
	if err := p.Store.WriteManifest(stored); err != nil {
		return err
	}
	if err := p.Store.PruneLinks(stored); err != nil {
		return err
	}
	p.Events.Publish(v1.EventKind_EVENT_KIND_MODEL, v1.EventAction_EVENT_ACTION_CREATED, key, stored)
	p.AnnounceStore()
	return nil
}

// Ensures one artifact's blob exists and returns its digest
func (p *Puller) fetch(ctx context.Context, h *tasks.Handle, src sources.Source, model *v1.Model, a *v1.Artifact) (string, error) {
	size := int64(a.GetSizeBytes())
	blob, err := src.Open(ctx, model, a)
	if err != nil {
		return "", err
	}
	defer blob.Close()
	// Use ranged downloads when rate limits or pauses apply.
	if r, ok := blob.(sources.Ranged); ok && p.Fetcher.Limited() {
		blob = r.Ranged()
	}
	if whole, ok := blob.(sources.Materializer); ok {
		// Reuse local blobs. Apply pause windows to downloads.
		if _, onDisk := blob.(interface{ Name() string }); !onDisk {
			if err := p.Fetcher.Hold(ctx); err != nil {
				return "", err
			}
		}
		h.Message("fetching " + a.GetPath())
		var moved int64
		path, err := whole.Materialize(ctx, func(d int64) {
			moved += d
			h.Add(d)
		})
		if err != nil {
			return "", err
		}
		h.Message("hashing " + a.GetPath())
		hexDigest, err := transfer.HashFile(path, func(d int64) {
			if moved == 0 {
				h.Add(d)
			}
		})
		if err != nil {
			return "", err
		}
		if a.GetSha256() != "" && hexDigest != a.GetSha256() {
			return "", fmt.Errorf("%w: got %s want %s", transfer.ErrDigestMismatch, hexDigest, a.GetSha256())
		}
		digest := store.Digest(hexDigest)
		unlock := p.Store.Lock("blob:" + digest)
		defer unlock()
		if p.Store.HasBlob(digest) {
			h.Logf("%s already stored", a.GetPath())
			return digest, nil
		}
		if err := p.Store.Adopt(path, digest); err != nil {
			return "", err
		}
		h.Logf("%s adopted as %s from %s", a.GetPath(), digest, model.GetSourceId())
		return digest, nil
	}
	key := partialKey(model, a)
	lock := "blob:" + key
	if a.GetSha256() != "" {
		lock = "blob:" + store.Digest(a.GetSha256())
	}
	unlock := p.Store.Lock(lock)
	defer unlock()
	if a.GetSha256() != "" && p.Store.HasBlob(store.Digest(a.GetSha256())) {
		h.Add(size)
		h.Logf("%s already stored", a.GetPath())
		return store.Digest(a.GetSha256()), nil
	}
	h.Message("downloading " + a.GetPath())
	noted := transfer.WithNotes(ctx, func(line string) { h.Logf("%s: %s", a.GetPath(), line) })
	hexDigest, err := p.Fetcher.Fetch(noted, blob, p.Store.PartialPath(key), a.GetSha256(), func(d int64) { h.Add(d) })
	if err != nil {
		return "", err
	}
	digest := store.Digest(hexDigest)
	if err := p.Store.Commit(p.Store.PartialPath(key), digest); err != nil {
		return "", err
	}
	h.Logf("%s verified %s from %s", a.GetPath(), digest, model.GetSourceId())
	return digest, nil
}

// The partial file's key for an artifact: its digest when the source states one, the same key
// the mesh path lands it under, else a name for the source, repo, and path until it is hashed
func partialKey(model *v1.Model, a *v1.Artifact) string {
	if a.GetSha256() != "" {
		return blobKey(store.Digest(a.GetSha256()))
	}
	sum := sha256.Sum256([]byte(model.GetSourceId() + "\x00" + model.GetRepo() + "\x00" + a.GetPath()))
	return "pending-" + hex.EncodeToString(sum[:16])
}

// Returns requested stored models, or all models for an empty request.
func (p *Puller) selectManifests(sourceID, repo, group string) ([]*v1.StoredModel, error) {
	manifests, err := p.Store.ListManifests()
	if err != nil {
		return nil, err
	}
	var selected []*v1.StoredModel
	for _, m := range manifests {
		if sourceID != "" && m.GetSourceId() != sourceID || repo != "" && m.GetRepo() != repo || group != "" && m.GetGroup() != group {
			continue
		}
		selected = append(selected, m)
	}
	if len(selected) == 0 && (sourceID != "" || repo != "" || group != "") {
		return nil, fmt.Errorf("%w: nothing matches %s %s %s", store.ErrNotStored, sourceID, repo, group)
	}
	return selected, nil
}

// Total bytes for task progress.
func sizeOf(models []*v1.StoredModel) uint64 {
	var total uint64
	for _, m := range models {
		total += m.GetBytes()
	}
	return total
}

// A count of models in words, one model or several
func models(n int) string {
	if n == 1 {
		return "1 model"
	}
	return fmt.Sprintf("%d models", n)
}

// Starts a task that rehashes blobs and drops corrupt ones
func (p *Puller) Verify(ctx context.Context, req *v1.VerifyRequest) (*v1.Task, error) {
	selected, err := p.selectManifests(req.GetSourceId(), req.GetRepo(), req.GetGroup())
	if err != nil {
		return nil, err
	}
	title := fmt.Sprintf("verify %s", models(len(selected)))
	return p.Tasks.Start(kindVerify, title, nil, func(ctx context.Context, h *tasks.Handle) error {
		return p.verify(ctx, h, selected)
	}), nil
}

func (p *Puller) verify(ctx context.Context, h *tasks.Handle, models []*v1.StoredModel) error {
	total := sizeOf(models)
	h.ProgressBytes(0, total, "hashing")
	bad := 0
	for _, m := range models {
		for _, sa := range m.GetArtifacts() {
			if err := ctx.Err(); err != nil {
				return err
			}
			h.Message("hashing " + sa.GetArtifact().GetPath())
			if !p.Store.HasBlob(sa.GetDigest()) {
				bad++
				h.Logf("%s %s missing blob %s", m.GetRepo(), sa.GetArtifact().GetPath(), sa.GetDigest())
				h.Add(int64(sa.GetArtifact().GetSizeBytes()))
				continue
			}
			// Block concurrent downloads while verifying this blob.
			unlock := p.Store.Lock("blob:" + sa.GetDigest())
			got, err := transfer.HashFile(p.Store.BlobPath(sa.GetDigest()), func(d int64) { h.Add(d) })
			if err != nil {
				unlock()
				return err
			}
			if store.Digest(got) != sa.GetDigest() {
				bad++
				h.Logf("%s %s corrupt, removing blob %s", m.GetRepo(), sa.GetArtifact().GetPath(), sa.GetDigest())
				if err := p.Store.RemoveBlob(sa.GetDigest()); err != nil {
					unlock()
					return err
				}
				p.Events.Publish(v1.EventKind_EVENT_KIND_MODEL, v1.EventAction_EVENT_ACTION_UPDATED, store.Key(m.GetSourceId(), m.GetRepo(), m.GetGroup()), m)
			}
			unlock()
		}
	}
	h.ProgressBytes(total, total, "done")
	if bad > 0 {
		p.AnnounceStore()
		return fmt.Errorf("%d artifacts failed verification, pull again to repair", bad)
	}
	return nil
}
