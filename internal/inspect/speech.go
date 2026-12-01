package inspect

import (
	"context"
	"sort"
	"strings"

	"github.com/nickheyer/nebu/pkg/blueprint"
	"github.com/nickheyer/nebu/pkg/formats"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/sources"
	"github.com/nickheyer/nebu/pkg/speech"
)

// The parts of a speech checkpoint among its repository's groups: every weight group in a subdirectory of its own,
// shallowest first
func speechParts(groups []*formats.Group, g *formats.Group) []*formats.Group {
	var out []*formats.Group
	for _, pg := range groups {
		if _, ok := speech.PartOf(g.Name, pg.Name); ok && len(pg.Weights) > 0 {
			out = append(out, pg)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// The groups a group could be a part of, by where it sits: every group in a directory above its own, nearest first
func above(groups []*formats.Group, g *formats.Group) []*formats.Group {
	var out []*formats.Group
	for _, cg := range groups {
		if _, ok := speech.PartOf(cg.Name, g.Name); ok && len(cg.Weights) > 0 {
			out = append(out, cg)
		}
	}
	depth := func(name string) int {
		if name == "default" {
			return 0
		}
		return 1 + strings.Count(name, "/")
	}
	sort.SliceStable(out, func(a, b int) bool { return depth(out[a].Name) > depth(out[b].Name) })
	return out
}

// The group a request names, or the one it means when it names none: the only group of the repository, or the
// checkpoint of a speech model whose every other group is a part of it, a part being nothing anyone asks for alone
func (i *Inspector) Group(ctx context.Context, src sources.Source, model *v1.Model, name string) (*formats.Group, error) {
	groups := i.Formats.Groups(model)
	g, err := formats.FindGroup(groups, name)
	if err == nil || name != "" {
		return g, err
	}
	names := make([]string, 0, len(groups))
	for _, cg := range groups {
		names = append(names, cg.Name)
	}
	holder, ok := speech.Holder(names)
	if !ok {
		return nil, err
	}
	cg, ferr := formats.FindGroup(groups, holder)
	if ferr != nil {
		return nil, err
	}
	if d, derr := i.own(ctx, src, model, cg); derr != nil || d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH {
		return nil, err
	}
	return cg, nil
}

// Adds to a group's descriptor what only its repository's listing says: a speech checkpoint is told the directories
// its parts sit in, and a weight group in a subdirectory of a speech checkpoint is made the part of it that it is.
// A group above whose header does not read is taken for no checkpoint
func (i *Inspector) placed(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, d *v1.Descriptor) *v1.Descriptor {
	groups := i.Formats.Groups(model)
	if d.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
		var subs []string
		for _, pg := range speechParts(groups, g) {
			sub, _ := speech.PartOf(g.Name, pg.Name)
			subs = append(subs, sub)
		}
		return speech.WithParts(d, subs)
	}
	for _, cg := range above(groups, g) {
		cd, err := i.own(ctx, src, model, cg)
		if err != nil {
			i.Log.Debug("group above not read", "repo", model.GetRepo(), "group", cg.Name, "err", err)
			continue
		}
		if cd.GetKind() == v1.ModelKind_MODEL_KIND_SPEECH {
			return speech.AsPart(d, cg.Name)
		}
	}
	return d
}

// What a speech checkpoint's slots resolve to: its own files, which its group holds, and each part its repository
// keeps in a subdirectory, stored already or pulled with it
func (i *Inspector) speechPicks(ctx context.Context, src sources.Source, model *v1.Model, g *formats.Group, f *blueprint.Family) []Pick {
	picks := languagePicks(f, g)
	for _, pg := range speechParts(i.Formats.Groups(model), g) {
		sub, _ := speech.PartOf(g.Name, pg.Name)
		// Every part fills the one slot and is named by the directory the checkpoint loads it from
		pick := Pick{Subfolder: sub, Fill: blueprint.Fill{Part: blueprint.Part{Kind: "speech", Name: sub}, Slot: blueprint.SlotPart, Required: true}}
		if m := i.stored(model.GetSourceId(), model.GetRepo(), pg.Name); m != nil {
			pick.Stored = m
		} else {
			d, err := i.own(ctx, src, model, pg)
			if err != nil {
				// A part whose header does not read still lands, as the component it is by where it sits
				i.Log.Debug("part not read", "repo", model.GetRepo(), "group", pg.Name, "err", err)
				d = &v1.Descriptor{FormatId: pg.FormatID, Group: pg.Name}
			}
			pick.Source, pick.Model, pick.Group, pick.Descriptor = src, model, pg, speech.AsPart(d, g.Name)
		}
		picks = append(picks, pick)
	}
	return picks
}

// The companions a plan counts for a group, with the parts of a speech checkpoint its repository lists and the store
// does not hold yet standing in at the size of their weights, so a model is sized before it is pulled as it is after
func withListedParts(companions []*v1.StoredModel, model *v1.Model, groups []*formats.Group, g *formats.Group, d *v1.Descriptor) []*v1.StoredModel {
	if d.GetKind() != v1.ModelKind_MODEL_KIND_SPEECH || model == nil || g == nil {
		return companions
	}
	out := companions
	for _, pg := range speechParts(groups, g) {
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
