package runtimes

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/speech"
)

// The stored parts of a speech checkpoint among the models stored beside it, by group name.
func omniParts(model *v1.StoredModel, d *v1.Descriptor, stored []*v1.StoredModel) map[string]*v1.StoredModel {
	named := speech.PartsOf(d.GetMetadata())
	out := map[string]*v1.StoredModel{}
	for _, m := range stored {
		if m.GetSourceId() != model.GetSourceId() || m.GetRepo() != model.GetRepo() || m.GetGroup() == model.GetGroup() {
			continue
		}
		if slices.Contains(named, m.GetGroup()) {
			out[m.GetGroup()] = m
		} else if sub, ok := speech.PartOf(model.GetGroup(), m.GetGroup()); ok && slices.Contains(named, sub) {
			out[sub] = m
		}
	}
	return out
}

// The directory of its repository a stored checkpoint's weights sit in, empty for the root.
func storedDir(m *v1.StoredModel) string {
	for _, sa := range m.GetArtifacts() {
		if sa.GetArtifact().GetRole() != v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			continue
		}
		if dir := path.Dir(sa.GetArtifact().GetPath()); dir != "." {
			return dir
		}
		return ""
	}
	return ""
}

// Lays out a directory as the launch's repository was published: a link to every stored file of it, whichever
// group keeps the file.
func repoLayout(dir string, in Launch) error {
	model := in.Model
	if model == nil {
		return nil
	}
	want := map[string]string{}
	for _, m := range append([]*v1.StoredModel{model}, in.Stored...) {
		if m.GetSourceId() != model.GetSourceId() || m.GetRepo() != model.GetRepo() {
			continue
		}
		for _, sa := range m.GetArtifacts() {
			at := filepath.Clean(filepath.FromSlash(sa.GetArtifact().GetPath()))
			if at == "." || filepath.IsAbs(at) || strings.HasPrefix(at, "..") {
				continue
			}
			want[at] = sa.GetPath()
		}
	}
	return layOut(dir, want)
}

// Makes a directory hold a link for each name wanted and nothing else.
func layOut(dir string, want map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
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

// Points a link at a file in one rename, leaving one that already does alone.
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

// Writes a deploy config naming another as its base, with the first stage's settings and step count over it.
func omniDeploy(file, base string, stage map[string]any, steps int64) error {
	quote := func(v any) (string, error) {
		out, err := json.Marshal(v)
		return string(out), err
	}
	based, err := quote(base)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("base_config: ")
	b.WriteString(based)
	b.WriteString("\n")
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
		b.WriteString("    ")
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(v)
		b.WriteString("\n")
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
