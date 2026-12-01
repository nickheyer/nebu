package runtimes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
)

// The stored parts of a speech checkpoint among the models stored beside it, by the directory each sits in below
// the checkpoint's own: the groups of its repository in a subdirectory of its group
func omniParts(model *v1.StoredModel, stored []*v1.StoredModel) map[string]*v1.StoredModel {
	out := map[string]*v1.StoredModel{}
	for _, m := range stored {
		if m.GetSourceId() != model.GetSourceId() || m.GetRepo() != model.GetRepo() {
			continue
		}
		if sub, ok := speech.PartOf(model.GetGroup(), m.GetGroup()); ok {
			out[sub] = m
		}
	}
	return out
}

// The parts a checkpoint's descriptor names that the store does not hold, in name order
func omniLacks(d *v1.Descriptor, parts map[string]*v1.StoredModel) []string {
	var out []string
	for _, sub := range speech.PartsOf(d.GetMetadata()) {
		if parts[sub] == nil {
			out = append(out, sub)
		}
	}
	sort.Strings(out)
	return out
}

// Lays out the directory the server loads: a link to each of the checkpoint's files where its repository had it,
// and to each part's files under the part's own subdirectory, so the loader finds every part beside the checkpoint
// and reaches for nothing else. A part the checkpoint's repository lists and the store lacks refuses the launch
// here, with the pull that fetches it, since the server would only fail on it after loading the rest
func omniLayout(dir string, in Launch) error {
	model := in.Model
	if model == nil {
		return fmt.Errorf("%w: a launch needs its stored checkpoint to lay out", ErrParam)
	}
	parts := omniParts(model, in.Stored)
	if lacks := omniLacks(in.Descriptor, parts); len(lacks) > 0 {
		return fmt.Errorf("%w: %s loads %s from its repository, which is not stored. Pull %s again without alone and its parts come with it", ErrParam, model.GetGroup(), list(lacks), model.GetRepo())
	}
	want := map[string]string{}
	place := func(m *v1.StoredModel, under string) error {
		for _, sa := range m.GetArtifacts() {
			rel, err := filepath.Rel(m.GetPath(), sa.GetPath())
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
				return fmt.Errorf("%w: %s %s keeps %s outside its directory", ErrParam, m.GetRepo(), m.GetGroup(), sa.GetPath())
			}
			want[filepath.Join(under, rel)] = sa.GetPath()
		}
		return nil
	}
	if err := place(model, ""); err != nil {
		return err
	}
	subs := make([]string, 0, len(parts))
	for sub := range parts {
		subs = append(subs, sub)
	}
	sort.Strings(subs)
	for _, sub := range subs {
		if err := place(parts[sub], filepath.FromSlash(sub)); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// What an earlier launch laid out and this one does not want goes first, deepest first so emptied directories go too
	var stale []string
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		if e.IsDir() {
			for name := range want {
				if strings.HasPrefix(name, rel+string(filepath.Separator)) {
					return nil
				}
			}
			stale = append(stale, p)
			return fs.SkipDir
		}
		if _, wanted := want[rel]; !wanted {
			stale = append(stale, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range stale {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := omniLink(want[name], filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// Points a link at a file, leaving one that already does alone so a launch beside a running one moves nothing
// under it, and swapping any other in one rename
func omniLink(target, link string) error {
	if have, err := os.Readlink(link); err == nil && have == target {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	next := link + ".next"
	if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, next); err != nil {
		return err
	}
	return os.Rename(next, link)
}

// Names joined as a sentence lists them
func list(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// Writes the deploy config a launch serves under: the config the model starts from, named as its base, with the
// first stage's settings and the step count a request runs when it names none laid over it. vLLM-Omni merges the
// two by stage, and a base named by an absolute path stands wherever this file is
func omniDeploy(file, base string, stage map[string]any, steps int64) error {
	quote := func(v any) (string, error) {
		// YAML reads a JSON scalar as the same scalar
		out, err := json.Marshal(v)
		return string(out), err
	}
	based, err := quote(base)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Written by nebu at launch: the settings of this launch over the deploy config the model starts from\n")
	b.WriteString("base_config: " + based + "\n")
	b.WriteString("stages:\n  - stage_id: 0\n")
	keys := make([]string, 0, len(stage))
	for k := range stage {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, err := quote(stage[k])
		if err != nil {
			return err
		}
		b.WriteString("    " + k + ": " + v + "\n")
	}
	if steps > 0 {
		fmt.Fprintf(&b, "    default_sampling_params:\n      num_inference_steps: %d\n", steps)
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	next := file + ".next"
	if err := os.WriteFile(next, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(next, file)
}
