package inspect

import (
	"context"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/lotekrelay/nebu/pkg/blueprint"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/formats/diffusion"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/speech"
)

// The directory a group's weights sit in, empty for the repository's root.
func groupDir(g *formats.Group) string {
	if len(g.Weights) == 0 {
		return ""
	}
	if dir := path.Dir(g.Weights[0].GetPath()); dir != "." {
		return dir
	}
	return ""
}

// Whether a directory is another or sits below it.
func within(dir, root string) bool {
	return root == "" || dir == root || strings.HasPrefix(dir, root+"/")
}

// Whether two groups of one listing are the same group
func same(a, b *formats.Group) bool { return a.FormatID == b.FormatID && a.Name == b.Name }

// The bytes of a group's weights
func weightBytes(g *formats.Group) uint64 {
	var n uint64
	for _, a := range g.Weights {
		n += a.GetSizeBytes()
	}
	return n
}

// Formats whose files do not self-describe what model kind they are.
func (i *Inspector) bare(g *formats.Group) bool {
	if i.Formats != nil {
		return formats.IsOpaque(i.Formats.Get(g.FormatID))
	}
	return g.FormatID == "diffusion" || g.FormatID == "onnx"
}

// Paths a runtime names, a directory by its closing slash.
type namedPaths map[string]bool

func (n namedPaths) holds(file string) bool {
	if n[file] {
		return true
	}
	for dir := range n {
		if strings.HasSuffix(dir, "/") && strings.HasPrefix(file, dir) {
			return true
		}
	}
	return false
}

// The files of a repository that the runtimes listing themselves for a group say they load beside its weights.
func (i *Inspector) besideOf(repo string, g *formats.Group, d *v1.Descriptor) namedPaths {
	named := namedPaths{}
	for _, rt := range i.Runtimes.List() {
		b, ok := rt.(runtimes.Besider)
		if !ok || !runtimes.Loads(rt, g.FormatID, d) {
			continue
		}
		var install *v1.Install
		if i.Install != nil {
			install, _ = i.Install(context.Background(), rt.ID(), "")
		}
		for _, w := range g.Weights {
			for _, file := range b.Beside(install, repo, w.GetPath()) {
				named[file] = true
			}
		}
	}
	return named
}

// The parts of a speech checkpoint: the weight groups holding the files a runtime says it loads beside it, which
// are the ones said, and every other weight group at or below its directory for a model whose runtime loads its
// repository as published.
func (i *Inspector) speechParts(repo string, groups []*formats.Group, g *formats.Group, d *v1.Descriptor) (parts []*formats.Group, said map[string]bool) {
	named := i.besideOf(repo, g, d)
	published := i.Runtimes.LoadsParts(g.FormatID, d)
	said = map[string]bool{}
	root := groupDir(g)
	for _, pg := range groups {
		if same(pg, g) || len(pg.Weights) == 0 {
			continue
		}
		if slices.ContainsFunc(pg.Weights, func(w *v1.Artifact) bool { return named.holds(w.GetPath()) }) {
			said[pg.Name] = true
		} else if !published || !within(groupDir(pg), root) {
			continue
		}
		parts = append(parts, pg)
	}
	sort.SliceStable(parts, func(a, b int) bool { return parts[a].Name < parts[b].Name })
	return parts, said
}

// The parts of a speech checkpoint by name.
func (i *Inspector) partNames(repo string, groups []*formats.Group, g *formats.Group, d *v1.Descriptor) []string {
	parts, _ := i.speechParts(repo, groups, g, d)
	return groupNames(parts)
}

func groupNames(groups []*formats.Group) []string {
	out := make([]string, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.Name)
	}
	return out
}

// The most groups of one directory read to find the checkpoint a request means when it names none.
const holderMax = 8

// The group a request names. One naming none means the only group, or the one speech checkpoint every other group
// is a part of.
func (i *Inspector) Group(ctx context.Context, src sources.Source, model *v1.Model, name string) (*formats.Group, error) {
	groups := i.Formats.Groups(model)
	g, err := formats.FindGroup(groups, name)
	if err == nil || name != "" {
		return g, err
	}
	depth := func(cg *formats.Group) int {
		if dir := groupDir(cg); dir != "" {
			return 1 + strings.Count(dir, "/")
		}
		return 0
	}
	var top []*formats.Group
	for _, cg := range groups {
		if len(cg.Weights) == 0 {
			continue
		}
		if len(top) == 0 || depth(cg) < depth(top[0]) {
			top = []*formats.Group{cg}
		} else if depth(cg) == depth(top[0]) {
			top = append(top, cg)
		}
	}
	if len(top) == 0 || len(top) > holderMax || slices.ContainsFunc(top, func(cg *formats.Group) bool { return groupDir(cg) != groupDir(top[0]) }) {
		return nil, err
	}
	var found *formats.Group
	for _, cg := range top {
		d, derr := i.Describe(ctx, src, model, cg)
		if derr != nil || d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH {
			continue
		}
		if found != nil {
			return nil, err
		}
		found = cg
	}
	if found == nil {
		return nil, err
	}
	fd, _ := i.Describe(ctx, src, model, found)
	if len(i.partNames(model.GetRepo(), groups, found, fd)) != len(groups)-1 {
		return nil, err
	}
	return found, nil
}

// The checkpoint a group is a part of, nil for none, walking up from the group's directory. A group whose own
// files say it is a speech model settles it. In a repository filed as speech, where no group of a directory says
// what it is, the checkpoint is the directory's largest group, the highest such directory winning. holder reports
// the group itself as that checkpoint.
func (i *Inspector) checkpointOf(ctx context.Context, src sources.Source, model *v1.Model, groups []*formats.Group, g *formats.Group, filed bool) (checkpoint *formats.Group, holder bool) {
	var found *formats.Group
	for dir := groupDir(g); ; dir = path.Dir(dir) {
		if dir == "." {
			dir = ""
		}
		var level []*formats.Group
		for _, cg := range groups {
			if len(cg.Weights) > 0 && groupDir(cg) == dir {
				level = append(level, cg)
			}
		}
		sort.SliceStable(level, func(a, b int) bool { return level[a].Name < level[b].Name })
		own := dir == groupDir(g)
		// The headers of a group's neighbours are read only where one of them could be its checkpoint: above it
		// always, and beside it when the repository is a speech model's or the group says nothing of itself
		silent := true
		for _, cg := range level {
			if i.bare(cg) {
				continue
			}
			silent = false
			if same(cg, g) || own && !filed && !i.bare(g) {
				continue
			}
			cd, err := i.own(ctx, src, model, cg)
			if err != nil {
				i.Log.Debug("neighbouring group not read", "repo", model.GetRepo(), "group", cg.Name, "err", err)
				continue
			}
			if cd.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
				return cg, false
			}
		}
		if filed && silent && len(level) > 0 {
			// The model is the largest of the weights, and of the graphs only where a directory holds nothing else:
			// a model published as torch checkpoints keeps graphs beside them for the parts it runs through ONNX
			largest := level[0]
			for _, cg := range level[1:] {
				if graphs, was := cg.FormatID == "onnx", largest.FormatID == "onnx"; was && !graphs || was == graphs && weightBytes(cg) > weightBytes(largest) {
					largest = cg
				}
			}
			// A directory above may hold the model this one is a part of, so the walk goes on and the highest wins
			found = largest
		}
		if dir == "" {
			break
		}
	}
	if found == nil {
		return nil, false
	}
	if same(found, g) {
		return nil, true
	}
	return found, false
}

// Adds what only a group's repository says: where it stands among a speech checkpoint and its parts, and that it
// transcribes. Weights that say nothing of audio are a transcription model in a repository filed as one, and a speech
// model is both where its repository is filed under both.
func (i *Inspector) placed(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, d *v1.Descriptor) *v1.Descriptor {
	d = i.spoken(ctx, src, model, g, d)
	filed := sources.HitKinds(&v1.SearchHit{Task: model.GetTask(), Tags: model.GetTags()})
	hears := slices.Contains(filed, v1.ModelKind_MODEL_KIND_TRANSCRIPTION)
	if hears && (filed[0] == v1.ModelKind_MODEL_KIND_TRANSCRIPTION || d.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH) {
		d = speech.AsHearing(d)
	}
	return d
}

// A speech checkpoint is told its parts, a weight group at or below one is made its part, and weights that say
// nothing of themselves in a repository filed as speech are made its checkpoint.
func (i *Inspector) spoken(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, d *v1.Descriptor) *v1.Descriptor {
	groups := i.Formats.Groups(model)
	if d.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
		return speech.WithParts(d, i.partNames(model.GetRepo(), groups, g, d))
	}
	if d.GetKind() == v1.ModelKind_MODEL_KIND_DIFFUSION && diffusion.FamilyOf(d) != "" {
		return d
	}
	checkpoint, holder := i.checkpointOf(ctx, src, model, groups, g, speech.Filed(model.GetTask(), model.GetTags()))
	switch {
	case holder:
		made := speech.AsFiled(d)
		return speech.WithParts(made, i.partNames(model.GetRepo(), groups, g, made))
	case checkpoint != nil:
		return speech.AsPart(d, checkpoint.Name)
	}
	return d
}

// The files of a speech checkpoint's repository that belong to no weight group and land in its group: the ones a
// runtime says it loads beside the checkpoint, and every one at or below it for a model whose runtime loads its
// repository as published.
func (i *Inspector) Beside(model *v1.Model, g *formats.Group, d *v1.Descriptor) []*v1.Artifact {
	if d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH {
		return nil
	}
	named := i.besideOf(model.GetRepo(), g, d)
	published := i.Runtimes.LoadsParts(g.FormatID, d)
	if len(named) == 0 && !published {
		return nil
	}
	grouped := map[string]bool{}
	for _, cg := range i.Formats.Groups(model) {
		for _, a := range GroupArtifacts(cg) {
			grouped[a.GetPath()] = true
		}
	}
	root := groupDir(g)
	var out []*v1.Artifact
	for _, a := range model.GetArtifacts() {
		dir := path.Dir(a.GetPath())
		if dir == "." {
			dir = ""
		}
		if !grouped[a.GetPath()] && (named.holds(a.GetPath()) || published && within(dir, root)) {
			out = append(out, a)
		}
	}
	return out
}

// What a speech checkpoint's slots resolve to: the files its group holds, and each part, stored already or pulled
// with it. A part is required where a runtime says it loads it.
func (i *Inspector) speechPicks(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, f *blueprint.Family) []Pick {
	picks := slices.DeleteFunc(i.languagePicks(f, g), func(p Pick) bool { return p.Err != nil })
	d, err := i.Describe(ctx, src, model, g)
	if err != nil {
		return picks
	}
	parts, said := i.speechParts(model.GetRepo(), i.Formats.Groups(model), g, d)
	for _, pg := range parts {
		sub := pg.Name
		// Every part fills the one slot and is named as its group is
		pick := Pick{Subfolder: sub, Fill: blueprint.Fill{Part: blueprint.Part{Kind: "speech", Name: sub}, Slot: blueprint.SlotPart, Required: said[sub]}}
		if m := i.stored(model.GetSourceId(), model.GetRepo(), pg.Name); m != nil {
			pick.Stored = m
		} else {
			pd, err := i.own(ctx, src, model, pg)
			if err != nil {
				// A part whose header does not read still lands, as the component it is by where it sits
				i.Log.Debug("part not read", "repo", model.GetRepo(), "group", pg.Name, "err", err)
				pd = &v1.Descriptor{FormatId: pg.FormatID, Group: pg.Name}
			}
			// A group that is a speech checkpoint by its own files, another of the model's variants kept beside
			// this one, lands as the checkpoint it is
			if pd.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH {
				pd = speech.AsPart(pd, g.Name)
			}
			pick.Source, pick.Model, pick.Group, pick.Descriptor = src, model, pg, pd
		}
		picks = append(picks, pick)
	}
	return picks
}

// The companions a plan counts, with the parts not yet stored standing in at the size of their weights.
func (i *Inspector) withListedParts(companions []*v1.StoredModel, model *v1.Model, groups []*formats.Group, g *formats.Group, d *v1.Descriptor) []*v1.StoredModel {
	if d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH || model == nil || g == nil {
		return companions
	}
	out := companions
	parts, _ := i.speechParts(model.GetRepo(), groups, g, d)
	for _, pg := range parts {
		held := false
		for _, c := range companions {
			if c.GetSourceId() == model.GetSourceId() && c.GetRepo() == model.GetRepo() && c.GetGroup() == pg.Name {
				held = true
				break
			}
		}
		if held {
			continue
		}
		var bytes uint64
		for _, a := range pg.Weights {
			bytes += a.GetSizeBytes()
		}
		if len(out) == len(companions) {
			out = append([]*v1.StoredModel(nil), companions...)
		}
		out = append(out, &v1.StoredModel{SourceId: model.GetSourceId(), Repo: model.GetRepo(), Group: pg.Name, FormatId: pg.FormatID, Bytes: bytes})
	}
	return out
}
