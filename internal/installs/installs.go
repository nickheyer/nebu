// Package installs records runtime copies and obtains new ones.
package installs

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/archive"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/text"
	"github.com/lotekrelay/nebu/pkg/transfer"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	probeTimeout = 20 * time.Second
	kindInstall  = "install"
)

// Returned when an install id is not known
var ErrUnknownInstall = errors.New("unknown install")

// Returned when a slot, a live formation or a live instance still names the install
var ErrInUse = errors.New("install in use")

// Records installs in the store and obtains new ones
type Manager struct {
	DB          *db.DB
	RuntimesDir string
	Runtimes    *runtimes.Registry
	Recipes     *build.Registry
	Engine      *build.Engine
	Defaults    *v1.Builds
	Host        *host.Prober
	Tasks       *tasks.Manager
	Fetcher     *transfer.Fetcher
	Sources     *sources.Registry
	Events      *events.Bus
	Log         *slog.Logger

	buildMu    sync.Mutex
	building   map[string]*v1.Task
	installing map[string]*v1.Task
	// Scans a built llamacpp bundle for instructions outside the portable baseline,
	// build.VerifyBundleISA unless a test replaces it.
	verifyISA func(ctx context.Context, root, objdumpPath string, requireGGMLCPU bool) (*build.ISAReport, error)
}

// Writes an install row with its generation and observed status and tells the stream
func (m *Manager) saveInstall(ctx context.Context, in *v1.Install) error {
	if err := m.observe(ctx, in); err != nil {
		return err
	}
	if err := m.DB.PutInstall(ctx, in); err != nil {
		return err
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_INSTALL, v1.EventAction_EVENT_ACTION_CREATED, in.GetId(), in)
	return nil
}

// Drops an install row and tells the stream
func (m *Manager) dropInstall(ctx context.Context, in *v1.Install) error {
	if _, err := m.DB.DeleteInstall(ctx, in.GetId()); err != nil {
		return err
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_INSTALL, v1.EventAction_EVENT_ACTION_DELETED, in.GetId(), in)
	return nil
}

// Writes a build row and tells the stream
func (m *Manager) saveBuild(ctx context.Context, b *v1.Build, action v1.EventAction) error {
	if err := m.DB.PutBuild(ctx, b); err != nil {
		return err
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_BUILD, action, b.GetId(), SanitizeBuild(b))
	return nil
}

// Lists installs newest first, optionally for one runtime
func (m *Manager) List(ctx context.Context, runtimeID string) ([]*v1.Install, error) {
	return m.DB.ListInstalls(ctx, runtimeID)
}

// Returns one install by id
func (m *Manager) Get(ctx context.Context, id string) (*v1.Install, error) {
	in, err := m.DB.GetInstall(ctx, id)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrUnknownInstall, id)
	}
	return in, err
}

// Returns the newest install of a runtime
func (m *Manager) Default(ctx context.Context, runtimeID string) (*v1.Install, error) {
	list, err := m.List(ctx, runtimeID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("%w: no install for runtime %s, adopt or install one", ErrUnknownInstall, runtimeID)
	}
	return list[0], nil
}

// Binary names used for PATH adoption.
func adoptNames(rt runtimes.Runtime) []string {
	var names []string
	for _, m := range rt.Methods() {
		if m.Kind == v1.InstallKind_INSTALL_KIND_ADOPTED {
			names = append(names, m.Binaries...)
		}
	}
	return names
}

// Records a binary already on the host
func (m *Manager) Adopt(ctx context.Context, runtimeID, path string) (*v1.Install, error) {
	rt, err := m.Runtimes.Get(runtimeID)
	if err != nil {
		return nil, err
	}
	if path == "" {
		names := adoptNames(rt)
		path = onPath(names)
		if path == "" {
			return nil, fmt.Errorf("%w: %s, pass a path", runtimes.ErrParam, notOnPath(names))
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(abs); err != nil || info.IsDir() {
		return nil, fmt.Errorf("%s is not an executable file", abs)
	}
	in := &v1.Install{
		Id:        installID(runtimeID, abs),
		RuntimeId: runtimeID,
		Kind:      v1.InstallKind_INSTALL_KIND_ADOPTED,
		Path:      abs,
		Dir:       filepath.Dir(abs),
		Origin:    abs,
		CreatedAt: timestamppb.Now(),
	}
	m.probe(ctx, rt, in)
	if err := m.saveInstall(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// The origin of the install the daemon makes of its own binary, which follows the binary the daemon runs from, where an
// install a person adopted stays on the binary they pointed it at
const OriginSelf = "nebu daemon"

// Points an adopted install at another binary, keeping its id for the slots, formations and instances naming it, its
// origin the binary's path unless one is given
func (m *Manager) Readopt(ctx context.Context, id, path, origin string) (*v1.Install, error) {
	in, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if in.GetKind() != v1.InstallKind_INSTALL_KIND_ADOPTED {
		return nil, fmt.Errorf("%w: install %s was not adopted", runtimes.ErrParam, id)
	}
	rt, err := m.Runtimes.Get(in.GetRuntimeId())
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(abs); err != nil || info.IsDir() {
		return nil, fmt.Errorf("%s is not an executable file", abs)
	}
	in.Path, in.Dir, in.Origin, in.Version = abs, filepath.Dir(abs), cmp.Or(origin, abs), ""
	m.probe(ctx, rt, in)
	if err := m.saveInstall(ctx, in); err != nil {
		return nil, err
	}
	return in, nil
}

// Reports missing binaries by name.
func notOnPath(names []string) string {
	if len(names) == 1 {
		return names[0] + " is not on PATH"
	}
	return "none of " + strings.Join(names, ", ") + " is on PATH"
}

// Returns the first binary found on PATH, or empty.
func onPath(names []string) string {
	for _, name := range names {
		if found, err := exec.LookPath(name); err == nil {
			return found
		}
	}
	return ""
}

// Install method setting names.
const (
	fieldPath    = "path"
	fieldBuild   = "build"
	fieldRelease = "release"
	fieldVariant = "variant"
	fieldRef     = "ref"
	fieldSandbox = "sandbox"
	fieldImage   = "image"
	fieldForce   = "force"
	varPrefix    = "var."
	patchPrefix  = "patch."
)

var sandboxNames = []string{"host", "oci"}

// Describes install methods and host-specific defaults.
func (m *Manager) Options(ctx context.Context, rt runtimes.Runtime, profile *v1.HostProfile) ([]*v1.InstallOption, error) {
	var out []*v1.InstallOption
	for _, im := range rt.Methods() {
		opt := &v1.InstallOption{Method: &v1.InstallMethod{Id: im.ID, Description: im.Description, Kind: im.Kind, Binaries: im.Binaries, Releases: im.Releases, RecipeId: im.RecipeID}}
		switch im.Kind {
		case v1.InstallKind_INSTALL_KIND_ADOPTED:
			found := onPath(im.Binaries)
			opt.Fields = []*v1.ConfigField{{Name: fieldPath, Label: "Binary", Type: v1.ConfigType_CONFIG_TYPE_PATH, Required: found == "", Default: found, Description: "Path of " + strings.Join(im.Binaries, " or ")}}
			if found == "" {
				opt.Unmet = []string{notOnPath(im.Binaries) + ", give its path"}
			}
		case v1.InstallKind_INSTALL_KIND_PREBUILT:
			// Offer compatible builds, defaulting to the first.
			var ids []string
			for _, r := range im.HostRules(profile) {
				ids = append(ids, r.ID)
			}
			opt.Fields = []*v1.ConfigField{
				{Name: fieldBuild, Label: "Build", Type: v1.ConfigType_CONFIG_TYPE_STRING, Required: true, Default: first(ids), Choices: ids, Description: "Published build to download"},
				{Name: fieldRelease, Label: "Release", Type: v1.ConfigType_CONFIG_TYPE_STRING, RevisionSource: recipes.ReleaseSource, RevisionRepo: im.Releases, Description: "A release tag of " + im.Releases + ". Leave empty for the newest release containing this build."},
			}
			if len(ids) == 0 {
				opt.Unmet = []string{"no build of " + im.Releases + " is published for " + profile.GetOs() + "/" + profile.GetArch()}
			}
		case v1.InstallKind_INSTALL_KIND_BUILT:
			rc, err := m.Recipes.Get(im.RecipeID)
			if err != nil {
				return nil, err
			}
			sel, err := build.Select(rc, profile, build.Options{Defaults: m.Defaults})
			if err != nil {
				opt.Unmet = []string{err.Error()}
				opt.Recipe = &v1.RecipeStatus{Recipe: build.Describe(rc, profile), Unmet: opt.Unmet}
				break
			}
			opt.Recipe = sel.Status()
			opt.Unmet = sel.Unmet
			opt.Fields = buildFields(rc, sel, profile, m.Defaults)
		}
		out = append(out, opt)
	}
	return out, nil
}

// Build settings for this host: variant, source ref, sandbox, image, rebuild flag,
// and recipe variables in declaration order.
func buildFields(rc recipes.Recipe, sel *build.Selection, profile *v1.HostProfile, defaults *v1.Builds) []*v1.ConfigField {
	var fields []*v1.ConfigField
	if variants := build.Variants(rc, profile); len(variants) > 0 {
		var ids []string
		for _, v := range variants {
			ids = append(ids, v.ID)
		}
		fields = append(fields, &v1.ConfigField{Name: fieldVariant, Label: "Variant", Type: v1.ConfigType_CONFIG_TYPE_STRING, Required: true, Default: sel.Variant.ID, Choices: ids, Description: "Backend to build (default: first compatible variant)"})
	}
	if src := rc.Source(); src.Fetched() {
		fields = append(fields, refField(src))
	}
	sandbox := &v1.ConfigField{
		Name: fieldSandbox, Label: "Sandbox", Type: v1.ConfigType_CONFIG_TYPE_STRING, Default: text.Enum(sel.Sandbox), Choices: sandboxNames,
		ChoiceLabels: map[string]string{"host": "Host toolchain", "oci": "Container"},
		Description:  "Where the steps run: on this host with its toolchain, or in a container",
	}
	if sel.CLI != "" {
		sandbox.Description += " run by " + filepath.Base(sel.CLI)
	} else {
		sandbox.ChoiceUnmet = map[string]string{"oci": "none of " + strings.Join(sel.CLIs, ", ") + " is on PATH"}
	}
	fields = append(fields,
		sandbox,
		&v1.ConfigField{Name: fieldImage, Label: "Container image", Type: v1.ConfigType_CONFIG_TYPE_STRING, Default: build.Image(rc, sel.Variant, defaults), Placeholder: "registry/image:tag", Description: "Container image providing the build toolchain"},
		&v1.ConfigField{Name: fieldForce, Label: "Rebuild", Type: v1.ConfigType_CONFIG_TYPE_BOOL, Default: "false", Description: "Build again even when this exact build exists"},
	)
	for _, v := range rc.Vars() {
		fields = append(fields, &v1.ConfigField{Name: varPrefix + v.Name, Label: firstOr(v.Label, v.Name), Type: v1.ConfigType_CONFIG_TYPE_STRING, Default: sel.Vars[v.Name], Choices: v.Choices, Description: v.Description})
	}
	for _, p := range rc.Patches() {
		def := "true"
		if p.OptIn {
			def = "false"
		}
		fields = append(fields, &v1.ConfigField{Name: patchPrefix + p.ID, Label: "Patch " + p.ID, Type: v1.ConfigType_CONFIG_TYPE_BOOL, Default: def, Description: p.Description})
	}
	return fields
}

// Source ref: tag, branch, or commit. Defaults to the newest available release.
func refField(src recipes.Source) *v1.ConfigField {
	f := &v1.ConfigField{Name: fieldRef, Label: "Ref", Type: v1.ConfigType_CONFIG_TYPE_STRING}
	switch {
	case src.Releases != "":
		f.RevisionSource, f.RevisionRepo = recipes.ReleaseSource, src.Releases
		f.Description = "A tag, branch, or commit of " + src.String() + ", the newest release when empty"
	case src.Repo != "":
		f.Description = "A tag, branch, or commit of " + src.Repo + ", the default branch when empty"
	default:
		f.Required = true
		f.Description = "The ref whose archive holds the source"
	}
	return f
}

func firstOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}

func first(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}

// Resolved install plan.
type installPlan struct {
	method  runtimes.Method
	path    string
	rule    runtimes.PrebuiltRule
	release string
	build   *v1.BuildRequest
	// The build the request resolves to, for a built install
	buildID string
}

// What tells one install of a runtime from another, so asking twice for the same one answers its running task and
// asking for a different one starts it
func (p *installPlan) key(runtimeID string) string {
	return strings.Join([]string{runtimeID, p.method.ID, p.path, p.rule.ID, p.release, p.buildID}, "\x00")
}

// Builds an install plan and rejects unknown settings.
func (m *Manager) plan(ctx context.Context, rt runtimes.Runtime, profile *v1.HostProfile, method string, settings map[string]string) (*installPlan, error) {
	im, err := runtimes.MethodOf(rt, method)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, name := range []string{fieldPath, fieldBuild, fieldRelease, fieldVariant, fieldRef, fieldSandbox, fieldImage, fieldForce} {
		known[name] = true
	}
	for k := range settings {
		if !known[k] && !strings.HasPrefix(k, varPrefix) && !strings.HasPrefix(k, patchPrefix) {
			return nil, fmt.Errorf("%w: install method %s does not support setting %q", runtimes.ErrParam, method, k)
		}
	}
	p := &installPlan{method: im}
	switch im.Kind {
	case v1.InstallKind_INSTALL_KIND_ADOPTED:
		p.path = strings.TrimSpace(settings[fieldPath])
		if p.path == "" {
			p.path = onPath(im.Binaries)
		}
		if p.path == "" {
			return nil, fmt.Errorf("%w: %s, set path", runtimes.ErrParam, notOnPath(im.Binaries))
		}
	case v1.InstallKind_INSTALL_KIND_PREBUILT:
		if id := strings.TrimSpace(settings[fieldBuild]); id != "" {
			if p.rule, err = im.Rule(id); err != nil {
				return nil, err
			}
		} else if rules := im.HostRules(profile); len(rules) > 0 {
			p.rule = rules[0]
		} else {
			return nil, fmt.Errorf("%w: no build of %s is published for %s/%s, set build", runtimes.ErrParam, im.Releases, profile.GetOs(), profile.GetArch())
		}
		p.release = strings.TrimSpace(settings[fieldRelease])
	case v1.InstallKind_INSTALL_KIND_BUILT:
		p.build = &v1.BuildRequest{RuntimeId: rt.ID(), RecipeId: im.RecipeID, Variant: settings[fieldVariant], Ref: settings[fieldRef], Image: settings[fieldImage], Vars: map[string]string{}}
		switch strings.ToLower(strings.TrimSpace(settings[fieldSandbox])) {
		case "":
		case "host":
			p.build.Sandbox = v1.SandboxKind_SANDBOX_KIND_HOST
		case "oci":
			p.build.Sandbox = v1.SandboxKind_SANDBOX_KIND_OCI
		default:
			return nil, fmt.Errorf("%w: sandbox %q, one of %s", runtimes.ErrParam, settings[fieldSandbox], strings.Join(sandboxNames, ", "))
		}
		if v := strings.TrimSpace(settings[fieldForce]); v != "" {
			if p.build.Force, err = strconv.ParseBool(v); err != nil {
				return nil, fmt.Errorf("%w: force: %v", runtimes.ErrParam, err)
			}
		}
		var optIn map[string]bool
		if rc, err := m.Recipes.Get(im.RecipeID); err == nil {
			for _, rp := range rc.Patches() {
				if rp.OptIn {
					if optIn == nil {
						optIn = map[string]bool{}
					}
					optIn[rp.ID] = true
				}
			}
		}
		for k, v := range settings {
			if strings.HasPrefix(k, varPrefix) {
				p.build.Vars[strings.TrimPrefix(k, varPrefix)] = v
			}
			if id, named := strings.CutPrefix(k, patchPrefix); named && strings.TrimSpace(v) != "" {
				on, err := strconv.ParseBool(strings.TrimSpace(v))
				if err != nil {
					return nil, fmt.Errorf("%w: %s: %v", runtimes.ErrParam, k, err)
				}
				if optIn[id] {
					if on {
						p.build.Patches = append(p.build.Patches, &v1.Patch{Id: id})
					}
				} else if !on {
					p.build.SkipPatches = append(p.build.SkipPatches, id)
				}
			}
		}
		slices.Sort(p.build.SkipPatches)
		slices.SortFunc(p.build.Patches, func(a, b *v1.Patch) int { return cmp.Compare(a.GetId(), b.GetId()) })
		// Validate before starting work.
		_, b, err := m.resolveBuild(ctx, p.build)
		if err != nil {
			return nil, err
		}
		p.buildID = b.GetId()
	}
	return p, nil
}

// Installs a runtime using the selected method and settings. Returns an existing
// install task if one is already running for the same install of that runtime.
func (m *Manager) Install(ctx context.Context, runtimeID, method string, settings map[string]string) (*v1.Task, error) {
	rt, err := m.Runtimes.Get(runtimeID)
	if err != nil {
		return nil, err
	}
	profile, err := m.Host.Profile(ctx, false)
	if err != nil {
		return nil, err
	}
	if ok, unmet := runtimes.Compatible(rt, profile); !ok {
		return nil, fmt.Errorf("%w: %s needs %s", runtimes.ErrParam, runtimeID, strings.Join(unmet, ", "))
	}
	p, err := m.plan(ctx, rt, profile, method, settings)
	if err != nil {
		return nil, err
	}
	key := p.key(runtimeID)
	m.buildMu.Lock()
	defer m.buildMu.Unlock()
	if task, ok := m.installing[key]; ok {
		if t, _, err := m.Tasks.Get(task.GetId()); err == nil && !terminal(t.GetState()) {
			return t, nil
		}
	}
	task := m.Tasks.Start(kindInstall, "install "+rt.Name(), map[string]string{"runtime": runtimeID, "method": method}, func(ctx context.Context, h *tasks.Handle) error {
		defer func() {
			m.buildMu.Lock()
			delete(m.installing, key)
			m.buildMu.Unlock()
		}()
		return m.install(ctx, h, rt, p)
	})
	if m.installing == nil {
		m.installing = map[string]*v1.Task{}
	}
	m.installing[key] = task
	return task, nil
}

func terminal(s v1.TaskState) bool {
	return s == v1.TaskState_TASK_STATE_SUCCEEDED || s == v1.TaskState_TASK_STATE_FAILED || s == v1.TaskState_TASK_STATE_CANCELED
}

// Carries out one install plan
func (m *Manager) install(ctx context.Context, h *tasks.Handle, rt runtimes.Runtime, p *installPlan) error {
	switch p.method.Kind {
	case v1.InstallKind_INSTALL_KIND_ADOPTED:
		h.Logf("adopting %s", p.path)
		in, err := m.Adopt(ctx, rt.ID(), p.path)
		if err != nil {
			return err
		}
		h.Logf("adopted %s at %s", in.GetVersion(), in.GetPath())
		h.Progress(1, 1, "adopted "+in.GetPath())
		return nil
	case v1.InstallKind_INSTALL_KIND_PREBUILT:
		h.Logf("downloading build %s of %s", p.rule.ID, p.method.Releases)
		return m.download(ctx, h, rt, p.method, p.rule, p.release)
	case v1.InstallKind_INSTALL_KIND_BUILT:
		h.Logf("building recipe %s", p.method.RecipeID)
		return m.buildInline(ctx, h, p.build)
	}
	return fmt.Errorf("install method %s does nothing", p.method.ID)
}

// Matched release asset opened for download.
type asset struct {
	name string
	size int64
	blob sources.Blob
}

// Release assets required by a rule.
type release struct {
	tag    string
	assets []asset
}

func (r *release) close() {
	for _, a := range r.assets {
		a.blob.Close()
	}
}

func (m *Manager) download(ctx context.Context, h *tasks.Handle, rt runtimes.Runtime, method runtimes.Method, rule runtimes.PrebuiltRule, tag string) error {
	h.Progress(0, 0, "resolving release")
	rel, err := m.resolveAssets(ctx, method.Releases, rule, tag)
	if err != nil {
		return err
	}
	defer rel.close()
	dir := filepath.Join(m.RuntimesDir, rt.ID(), rel.tag)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var total uint64
	for _, a := range rel.assets {
		total += uint64(a.size)
		h.Logf("release %s asset %s", rel.tag, a.name)
	}
	h.ProgressBytes(0, total, "downloading")
	for _, a := range rel.assets {
		h.Message("downloading " + a.name)
		noted := transfer.WithNotes(ctx, func(line string) { h.Logf("%s: %s", a.name, line) })
		reused, err := m.Fetcher.Land(noted, a.blob, filepath.Join(dir, a.name), func(d int64) { h.Add(d) })
		if err != nil {
			return err
		}
		if reused {
			h.Logf("%s already downloaded", a.name)
		}
	}
	for _, a := range rel.assets {
		h.Message("extracting " + a.name)
		if err := archive.Extract(filepath.Join(dir, a.name), dir); err != nil {
			return err
		}
	}
	binary, err := findBinary(dir, rule.Binary)
	if err != nil {
		return err
	}
	if err := os.Chmod(binary, 0o755); err != nil {
		return err
	}
	in := &v1.Install{
		Id:        installID(rt.ID(), binary),
		RuntimeId: rt.ID(),
		Kind:      v1.InstallKind_INSTALL_KIND_PREBUILT,
		Path:      binary,
		Dir:       dir,
		Version:   rel.tag,
		Origin:    method.Releases + "@" + rel.tag + "/" + rel.assets[0].name,
		CreatedAt: timestamppb.Now(),
	}
	m.probe(ctx, rt, in)
	if err := m.saveInstall(ctx, in); err != nil {
		return err
	}
	h.Logf("installed %s at %s", in.GetId(), binary)
	return nil
}

// Opens assets from the requested release or the newest release containing all of them.
func (m *Manager) resolveAssets(ctx context.Context, releases string, rule runtimes.PrebuiltRule, tag string) (*release, error) {
	if m.Sources == nil {
		return nil, fmt.Errorf("no sources to read releases from")
	}
	src, err := m.Sources.Get(recipes.ReleaseSource)
	if err != nil {
		return nil, err
	}
	var revisions []*v1.Revision
	if tag != "" {
		revisions = []*v1.Revision{{Name: tag, SizeBytes: 1}}
	} else if revisions, err = src.Revisions(ctx, releases); err != nil {
		return nil, err
	}
	var wanted []string
	for _, a := range rule.Assets {
		wanted = append(wanted, a.String())
	}
	for _, r := range revisions {
		// Branches, tags, and revisions without downloadable bytes have no assets.
		if r.GetSizeBytes() == 0 {
			continue
		}
		model, err := src.Resolve(ctx, releases, r.GetName())
		if err != nil {
			return nil, err
		}
		var picked []*v1.Artifact
		for _, want := range rule.Assets {
			for _, a := range model.GetArtifacts() {
				if want.Matches(a.GetPath()) {
					picked = append(picked, a)
					break
				}
			}
		}
		if len(picked) != len(rule.Assets) {
			if tag != "" {
				return nil, fmt.Errorf("release %s of %s lacks an asset for %s", tag, releases, strings.Join(wanted, ", "))
			}
			continue
		}
		rel := &release{tag: r.GetName()}
		for _, a := range picked {
			blob, err := src.Open(ctx, model, a)
			if err != nil {
				rel.close()
				return nil, err
			}
			rel.assets = append(rel.assets, asset{name: a.GetPath(), size: blob.Size(), blob: blob})
		}
		return rel, nil
	}
	return nil, fmt.Errorf("no release of %s at %s carries every asset of %s", releases, recipes.ReleaseSource, strings.Join(wanted, ", "))
}

// Removes an install record and its downloaded directory, refusing one a slot, formation or instance still names
func (m *Manager) Remove(ctx context.Context, id string) (*v1.Install, error) {
	in, err := m.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if holder, err := m.holder(ctx, id); err != nil {
		return nil, err
	} else if holder != "" {
		return nil, fmt.Errorf("%w: %s names install %s", ErrInUse, holder, id)
	}
	if err := m.dropInstall(ctx, in); err != nil {
		return nil, err
	}
	if in.GetKind() == v1.InstallKind_INSTALL_KIND_PREBUILT && strings.HasPrefix(in.GetDir(), m.RuntimesDir) {
		if err := os.RemoveAll(in.GetDir()); err != nil {
			return nil, err
		}
	}
	if in.GetKind() == v1.InstallKind_INSTALL_KIND_BUILT && in.GetBuildId() != "" {
		if b, err := m.DB.GetBuild(ctx, in.GetBuildId()); err == nil {
			m.dropBuild(ctx, b)
		}
	}
	return in, nil
}

// The slot, live formation or live instance naming the install, empty when nothing does
func (m *Manager) holder(ctx context.Context, id string) (string, error) {
	slots, err := m.DB.ListSlots(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range slots {
		if s.GetInstallId() == id {
			return "slot " + s.GetName(), nil
		}
	}
	formations, err := m.DB.ListFormations(ctx)
	if err != nil {
		return "", err
	}
	for _, f := range formations {
		if f.GetState() == v1.FormationState_FORMATION_STATE_STOPPED || f.GetState() == v1.FormationState_FORMATION_STATE_FAILED {
			continue
		}
		if f.GetRequest().GetInstallId() == id || slices.ContainsFunc(f.GetSeats(), func(s *v1.Seat) bool { return s.GetInstallId() == id }) {
			return "formation " + f.GetName(), nil
		}
	}
	instances, err := m.DB.ListInstances(ctx)
	if err != nil {
		return "", err
	}
	for _, in := range instances {
		if in.GetInstallId() == id && in.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPED && in.GetState() != v1.InstanceState_INSTANCE_STATE_FAILED {
			return "instance " + in.GetName(), nil
		}
	}
	return "", nil
}

// Reads every install's facts again and saves the ones that changed, keeping the facts a build
// recorded that no probe owns
func (m *Manager) Refresh(ctx context.Context) {
	list, err := m.List(ctx, "")
	if err != nil {
		return
	}
	for _, in := range list {
		rt, err := m.Runtimes.Get(in.GetRuntimeId())
		if err != nil {
			continue
		}
		before := in.GetFacts()
		was := proto.Clone(in).(*v1.Install)
		owned := map[string]bool{}
		for _, p := range rt.Probes() {
			owned[p.Key] = true
			for _, key := range p.Keys {
				owned[key] = true
			}
		}
		m.probe(ctx, rt, in)
		for k, v := range before {
			if _, ok := in.Facts[k]; !ok && !owned[k] {
				in.Facts[k] = v
			}
		}
		if err := m.observe(ctx, in); err != nil {
			m.Log.Warn("install status", "id", in.GetId(), "err", err)
			continue
		}
		if !maps.Equal(before, in.Facts) || !proto.Equal(was.GetStatus(), in.GetStatus()) {
			if err := m.saveInstall(ctx, in); err != nil {
				m.Log.Warn("install facts", "id", in.GetId(), "err", err)
			}
		}
	}
}

// Runs the runtime's probes against an install and stores what they read: a file probe records
// the first of its candidate files present, a command probe what its parser reads from the output
func (m *Manager) probe(ctx context.Context, rt runtimes.Runtime, in *v1.Install) {
	in.Facts = map[string]string{}
	view := runtimes.Install{Path: in.GetPath(), Dir: in.GetDir(), Version: in.GetVersion()}
	for _, p := range rt.Probes() {
		if p.Files != nil {
			if found := firstFile(in, view, p.Files(view)); found != "" {
				in.Facts[p.Key] = found
			}
			continue
		}
		timeout := probeTimeout
		if p.Timeout > 0 {
			timeout = p.Timeout
		}
		command := in.GetPath()
		if p.Command != nil {
			command = p.Command(view)
		}
		if strings.TrimSpace(command) == "" {
			continue
		}
		if isManagedInstall(in) && !allowedManagedBinary(in, command) {
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(pctx, command, p.Args...)
		env := proc.WithLibraryDir(proc.Environ(), in.GetDir())
		cmd.Env = proc.WithLibraryDir(env, filepath.Dir(command))
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		_ = proc.Run(cmd)
		cancel()
		if p.Facts != nil {
			for key, value := range p.Facts(out.String()) {
				if value = strings.TrimSpace(value); value != "" {
					in.Facts[key] = value
				}
			}
			continue
		}
		if value, ok := p.Parse(out.String()); ok {
			in.Facts[p.Key] = strings.TrimSpace(value)
		}
	}
	if in.Version == "" {
		in.Version = in.Facts["version"]
	}
}

// The first candidate file present: each as given, then beside the install's binary, then by name
// anywhere under the install's directory, where an archive keeps its bin directory
func firstFile(rec *v1.Install, in runtimes.Install, candidates []string) string {
	managed := isManagedInstall(rec)
	allowed := func(p string) bool {
		if managed && !WithinArtifactDir(rec, p) {
			return false
		}
		info, err := os.Stat(p)
		return err == nil && !info.IsDir()
	}
	for _, c := range candidates {
		base := filepath.Base(c)
		for _, place := range []string{c, filepath.Join(filepath.Dir(in.Path), base)} {
			if allowed(place) {
				return place
			}
		}
		if in.Dir != "" {
			if found, err := findBinary(in.Dir, base); err == nil && allowed(found) {
				return found
			}
		}
	}
	return ""
}

func installID(runtimeID, path string) string {
	sum := sha256.Sum256([]byte(path))
	return runtimeID + "-" + hex.EncodeToString(sum[:4])
}

// Finds the named binary anywhere under dir
func findBinary(dir, name string) (string, error) {
	var found string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == name && found == "" {
			if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
				found = p
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", fmt.Errorf("%s not found in archive", name)
	}
	return found, nil
}
