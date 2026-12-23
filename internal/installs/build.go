package installs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/build"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	kindBuild                = "build"
	buildLog                 = "build.log"
	isaFactsKey              = "isa_flags"
	isaPortable              = "portable"
	maxReportedISAViolations = 5
)

// Returned when a build id is not known
var ErrUnknownBuild = errors.New("unknown build")

// Lists recipes with host selections.
func (m *Manager) ListRecipes(ctx context.Context, runtimeID string) ([]*v1.RecipeStatus, error) {
	profile, err := m.Host.Profile(ctx, false)
	if err != nil {
		return nil, err
	}
	var out []*v1.RecipeStatus
	for _, rc := range m.Recipes.List() {
		if runtimeID != "" && rc.RuntimeID() != runtimeID {
			continue
		}
		sel, err := build.Select(rc, profile, build.Options{Defaults: m.Defaults})
		if err != nil {
			out = append(out, &v1.RecipeStatus{Recipe: build.Describe(rc, profile), Unmet: []string{err.Error()}})
			continue
		}
		out = append(out, sel.Status())
	}
	return out, nil
}

// Uses the requested recipe or the runtime manifest's default.
func (m *Manager) recipe(req *v1.BuildRequest) (recipes.Recipe, error) {
	if req.GetRecipeId() != "" {
		rc, err := m.Recipes.Get(req.GetRecipeId())
		if err != nil {
			return nil, err
		}
		if req.GetRuntimeId() != "" && rc.RuntimeID() != req.GetRuntimeId() {
			return nil, fmt.Errorf("%w: recipe %s builds %s, not %s", build.ErrSelection, rc.ID(), rc.RuntimeID(), req.GetRuntimeId())
		}
		return rc, nil
	}
	if req.GetRuntimeId() == "" {
		return nil, fmt.Errorf("%w: runtime or recipe required", build.ErrSelection)
	}
	rt, err := m.Runtimes.Get(req.GetRuntimeId())
	if err != nil {
		return nil, err
	}
	if ids := runtimes.RecipeIDs(rt); len(ids) == 1 {
		return m.Recipes.Get(ids[0])
	} else if len(ids) > 1 {
		return nil, fmt.Errorf("%w: %s builds from recipes %s, pass one", build.ErrSelection, req.GetRuntimeId(), strings.Join(ids, ", "))
	}
	candidates := m.Recipes.ForRuntime(req.GetRuntimeId())
	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("%w: no recipe builds %s", build.ErrUnknownRecipe, req.GetRuntimeId())
	case 1:
		return candidates[0], nil
	}
	var ids []string
	for _, c := range candidates {
		ids = append(ids, c.ID())
	}
	return nil, fmt.Errorf("%w: %s has recipes %s, pass one", build.ErrSelection, req.GetRuntimeId(), strings.Join(ids, ", "))
}

// Resolves a request to a build, reusing a finished one
func (m *Manager) Build(ctx context.Context, req *v1.BuildRequest) (*v1.Build, *v1.Task, error) {
	sel, b, err := m.resolveBuild(ctx, req)
	if err != nil {
		return nil, nil, err
	}
	m.buildMu.Lock()
	defer m.buildMu.Unlock()
	if task, ok := m.building[b.GetId()]; ok {
		existing, err := m.DB.GetBuild(ctx, b.GetId())
		if err == nil {
			return existing, task, nil
		}
	}
	if !req.GetForce() {
		if existing, install := m.cached(ctx, b.GetId()); existing != nil {
			task := m.Tasks.Start(kindBuild, "build "+sel.Recipe.ID()+" "+b.GetVariant(), map[string]string{"build": b.GetId(), "runtime": b.GetRuntimeId(), "cached": "true"}, func(ctx context.Context, h *tasks.Handle) error {
				h.Logf("build %s already done, install %s at %s", existing.GetId(), install.GetId(), install.GetPath())
				h.Progress(1, 1, "cached")
				return nil
			})
			return existing, task, nil
		}
	}
	b.State = v1.BuildState_BUILD_STATE_RUNNING
	title := fmt.Sprintf("build %s %s %s", sel.Recipe.ID(), b.GetVariant(), b.GetRef())
	// Give the task its own copy after assigning IDs.
	var job *v1.Build
	ready := make(chan struct{})
	task := m.Tasks.Start(kindBuild, title, map[string]string{"build": b.GetId(), "runtime": b.GetRuntimeId(), "recipe": sel.Recipe.ID()}, func(ctx context.Context, h *tasks.Handle) error {
		<-ready
		err := m.runBuild(ctx, h, sel, job)
		m.buildMu.Lock()
		delete(m.building, job.GetId())
		m.buildMu.Unlock()
		return err
	})
	b.TaskId = task.GetId()
	job = proto.Clone(b).(*v1.Build)
	if m.building == nil {
		m.building = map[string]*v1.Task{}
	}
	m.building[b.GetId()] = task
	// Store and publish the running state before the task can finish.
	if err = m.saveBuild(ctx, b, v1.EventAction_EVENT_ACTION_CREATED); err != nil {
		delete(m.building, b.GetId())
		m.Tasks.Cancel(task.GetId())
	}
	close(ready)
	if err != nil {
		return nil, nil, err
	}
	return proto.Clone(b).(*v1.Build), task, nil
}

// Resolves host build settings and the build hash.
func (m *Manager) resolveBuild(ctx context.Context, req *v1.BuildRequest) (*build.Selection, *v1.Build, error) {
	rc, err := m.recipe(req)
	if err != nil {
		return nil, nil, err
	}
	profile, err := m.Host.Profile(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	sel, err := build.Select(rc, profile, build.Options{
		Variant:     req.GetVariant(),
		Vars:        req.GetVars(),
		Sandbox:     req.GetSandbox(),
		Image:       req.GetImage(),
		Ref:         req.GetRef(),
		SkipPatches: req.GetSkipPatches(),
		Repo:        req.GetRepo(),
		Steps:       req.GetSteps(),
		Env:         req.GetEnv(),
		Outputs:     req.GetOutputs(),
		Binary:      req.GetBinary(),
		Patches:     req.GetPatches(),
		Timeout:     time.Duration(req.GetTimeoutMs()) * time.Millisecond,
		Defaults:    m.Defaults,
	})
	if err != nil {
		return nil, nil, err
	}
	if err := sel.Err(); err != nil {
		return nil, nil, err
	}
	b := sel.Build()
	b.Request = proto.Clone(req).(*v1.BuildRequest)
	if err := m.Engine.Resolve(ctx, sel, b); err != nil {
		return nil, nil, err
	}
	return sel, b, nil
}

// Resolves a request to the build it would make and what that build would run, building nothing. The build answered
// is the one already made when this exact build exists
func (m *Manager) Preview(ctx context.Context, req *v1.BuildRequest) (*v1.PreviewBuildResponse, error) {
	sel, b, err := m.resolveBuild(ctx, req)
	if err != nil {
		return nil, err
	}
	out := m.Engine.Preview(sel, b)
	if existing, _ := m.cached(ctx, b.GetId()); existing != nil {
		out.Build = existing
	}
	return out, nil
}

// Runs a build in the caller's task, reusing completed builds and waiting for active ones.
func (m *Manager) buildInline(ctx context.Context, h *tasks.Handle, req *v1.BuildRequest) error {
	sel, b, err := m.resolveBuild(ctx, req)
	if err != nil {
		return err
	}
	m.buildMu.Lock()
	if task, ok := m.building[b.GetId()]; ok {
		m.buildMu.Unlock()
		h.Logf("build %s is already running as task %s", b.GetId(), task.GetId())
		return m.Tasks.WaitOK(ctx, task.GetId())
	}
	if existing, install := m.cached(ctx, b.GetId()); existing != nil {
		m.buildMu.Unlock()
		h.Logf("build %s already done, install %s at %s", existing.GetId(), install.GetId(), install.GetPath())
		h.Progress(1, 1, "installed "+install.GetPath())
		return nil
	}
	b.State, b.TaskId = v1.BuildState_BUILD_STATE_RUNNING, h.Task().GetId()
	if err := m.saveBuild(ctx, b, v1.EventAction_EVENT_ACTION_CREATED); err != nil {
		m.buildMu.Unlock()
		return err
	}
	if m.building == nil {
		m.building = map[string]*v1.Task{}
	}
	m.building[b.GetId()] = h.Task()
	m.buildMu.Unlock()
	err = m.runBuild(ctx, h, sel, b)
	m.buildMu.Lock()
	delete(m.building, b.GetId())
	m.buildMu.Unlock()
	return err
}

// Returns a finished build and install when both still exist
func (m *Manager) cached(ctx context.Context, id string) (*v1.Build, *v1.Install) {
	existing, err := m.DB.GetBuild(ctx, id)
	if err != nil || existing.GetState() != v1.BuildState_BUILD_STATE_SUCCEEDED {
		return nil, nil
	}
	if info, err := os.Stat(existing.GetBinary()); err != nil || info.IsDir() {
		return nil, nil
	}
	install, err := m.DB.GetInstall(ctx, existing.GetInstallId())
	if err != nil {
		return nil, nil
	}
	return existing, install
}

func (m *Manager) runBuild(ctx context.Context, h *tasks.Handle, sel *build.Selection, b *v1.Build) error {
	if err := os.MkdirAll(b.GetDir(), 0o755); err != nil {
		return m.finishBuild(ctx, b, err)
	}
	logPath := filepath.Join(b.GetDir(), buildLog)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return m.finishBuild(ctx, b, err)
	}
	_ = os.Chmod(logPath, 0o600)
	defer logFile.Close()
	out := &lineWriter{fn: func(line string) { h.Logf("%s", line) }}
	w := io.MultiWriter(logFile, out)
	err = m.Engine.Run(ctx, sel, b, w, func(done, total int, name string) { h.Progress(uint64(done), uint64(total), name) })
	out.flush()
	if err != nil {
		fmt.Fprintf(logFile, "error: %s\n", redact.String(err.Error()))
		return m.finishBuild(ctx, b, err)
	}
	if left := leftOut(sel.Patches, b.GetPatches()); len(left) > 0 {
		h.Logf("built without %s, which no longer fits this source", strings.Join(left, ", "))
	}
	rt, err := m.Runtimes.Get(b.GetRuntimeId())
	if err != nil {
		return m.finishBuild(ctx, b, err)
	}
	in := &v1.Install{
		Id:        installID(b.GetRuntimeId(), b.GetBinary()),
		RuntimeId: b.GetRuntimeId(),
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      b.GetBinary(),
		Dir:       filepath.Dir(b.GetBinary()),
		Version:   b.GetRef(),
		Origin:    "recipe " + b.GetRecipeId() + " " + b.GetVariant(),
		BuildId:   b.GetId(),
		CreatedAt: timestamppb.Now(),
	}
	if in.Version == "" {
		in.Version = b.GetCommit()
	}
	m.probe(ctx, rt, in)
	in.Facts["recipe"] = b.GetRecipeId()
	in.Facts["variant"] = b.GetVariant()
	in.Facts["build"] = b.GetId()
	if len(b.GetPatches()) > 0 {
		in.Facts["patches"] = strings.Join(b.GetPatches(), ",")
	}
	if b.GetCommit() != "" {
		in.Facts["commit"] = b.GetCommit()
	}
	isaFlags, err := m.verifyBuildISA(ctx, h, b)
	if err != nil {
		fmt.Fprintf(logFile, "error: %s\n", redact.String(err.Error()))
		return m.finishBuild(ctx, b, err)
	}
	if isaFlags != "" {
		in.Facts[isaFactsKey] = isaFlags
	}
	if err := m.saveInstall(ctx, in); err != nil {
		return m.finishBuild(ctx, b, err)
	}
	b.InstallId = in.GetId()
	h.Logf("installed %s at %s", in.GetId(), in.GetPath())
	return m.finishBuild(ctx, b, nil)
}

// CheckISACompat reports an error naming missing CPU flags when a built llamacpp
// install records required ISA flags that profile's CPU lacks. Installs without
// recorded flags, portable installs, and hosts without probed CPU flags pass.
func CheckISACompat(in *v1.Install, profile *v1.HostProfile) error {
	if in == nil || in.GetRuntimeId() != "llamacpp" {
		return nil
	}
	raw := strings.TrimSpace(in.GetFacts()[isaFactsKey])
	if raw == "" || strings.EqualFold(raw, isaPortable) {
		return nil
	}
	var required []string
	for _, f := range strings.Split(raw, ",") {
		if f = strings.TrimSpace(f); f != "" {
			required = append(required, f)
		}
	}
	if ok, missing := build.CheckISACompatibility(required, profile); !ok {
		return fmt.Errorf("install %s requires CPU flags %s missing on host", in.GetId(), strings.Join(missing, ", "))
	}
	return nil
}

// verifyBuildISA scans built Linux llamacpp bundles, records required CPU flags
// (or "portable" when clean), and fails portable builds containing disallowed instructions.
func (m *Manager) verifyBuildISA(ctx context.Context, h *tasks.Handle, b *v1.Build) (string, error) {
	if b.GetRuntimeId() != "llamacpp" || runtime.GOOS != "linux" {
		return "", nil
	}
	verify := m.verifyISA
	if verify == nil {
		verify = build.VerifyBundleISA
	}
	report, err := verify(ctx, filepath.Dir(b.GetBinary()), "objdump", false)
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) || strings.Contains(err.Error(), "objdump not found") {
			h.Logf("isa check skipped: %v", err)
			return "", nil
		}
		return "", err
	}
	reqFlags := build.RequiredCPUFlags(report)
	if strings.EqualFold(strings.TrimSpace(b.GetVars()["portable"]), "true") && report != nil && len(report.Violations) > 0 {
		return "", formatISAViolationError(report, reqFlags)
	}
	if len(reqFlags) > 0 {
		joined := strings.Join(reqFlags, ",")
		h.Logf("isa: binary requires CPU flags %s", joined)
		return joined, nil
	}
	return isaPortable, nil
}

func formatISAViolationError(report *build.ISAReport, reqFlags []string) error {
	var samples []string
	total := 0
	for _, bin := range slices.Sorted(maps.Keys(report.Violations)) {
		for _, v := range report.Violations[bin] {
			total++
			if len(samples) < maxReportedISAViolations {
				samples = append(samples, fmt.Sprintf("%s %s [%s]: %s", bin, v.Function, v.Category, v.Line))
			}
		}
	}
	msg := fmt.Sprintf("portable llamacpp build contains %d non-portable instruction(s)", total)
	if len(reqFlags) > 0 {
		msg += fmt.Sprintf(" (requires CPU flags %s)", strings.Join(reqFlags, ","))
	}
	if len(samples) > 0 {
		msg += ": " + strings.Join(samples, "; ")
		if total > len(samples) {
			msg += fmt.Sprintf("; ... (%d more)", total-len(samples))
		}
	}
	return errors.New(msg)
}

// The patches a build selected that it did not apply, in the order selected
func leftOut(selected, applied []string) []string {
	var out []string
	for _, id := range selected {
		if !slices.Contains(applied, id) {
			out = append(out, id)
		}
	}
	return out
}

func (m *Manager) finishBuild(ctx context.Context, b *v1.Build, err error) error {
	b.FinishedAt = timestamppb.Now()
	if err != nil {
		b.State = v1.BuildState_BUILD_STATE_FAILED
		b.Error = err.Error()
	} else {
		b.State = v1.BuildState_BUILD_STATE_SUCCEEDED
	}
	if perr := m.saveBuild(context.Background(), b, v1.EventAction_EVENT_ACTION_UPDATED); perr != nil {
		m.Log.Warn("build record write failed", "id", b.GetId(), "err", perr)
	}
	return err
}

// Lists builds newest first
func (m *Manager) ListBuilds(ctx context.Context, runtimeID string) ([]*v1.Build, error) {
	return m.DB.ListBuilds(ctx, runtimeID)
}

// Returns one build by id
func (m *Manager) GetBuild(ctx context.Context, id string) (*v1.Build, error) {
	b, err := m.DB.GetBuild(ctx, id)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrUnknownBuild, id)
	}
	return b, err
}

// Removes a build, its tree, and the install it produced
func (m *Manager) RemoveBuild(ctx context.Context, id string) (*v1.Build, error) {
	b, err := m.GetBuild(ctx, id)
	if err != nil {
		return nil, err
	}
	m.buildMu.Lock()
	_, running := m.building[id]
	m.buildMu.Unlock()
	if running {
		return nil, fmt.Errorf("build %s is still running, cancel its task first", id)
	}
	if b.GetInstallId() != "" {
		if in, err := m.DB.GetInstall(ctx, b.GetInstallId()); err == nil {
			if err := m.dropInstall(ctx, in); err != nil {
				return nil, err
			}
		}
	}
	return b, m.dropBuild(ctx, b)
}

// Removes the build record and tree, then publishes the removal.
func (m *Manager) dropBuild(ctx context.Context, b *v1.Build) error {
	if _, err := m.DB.DeleteBuild(ctx, b.GetId()); err != nil {
		return err
	}
	if b.GetDir() != "" && m.Engine != nil && strings.HasPrefix(b.GetDir(), m.Engine.Root) {
		if err := os.RemoveAll(b.GetDir()); err != nil {
			return err
		}
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_BUILD, v1.EventAction_EVENT_ACTION_DELETED, b.GetId(), SanitizeBuild(b))
	return nil
}

// SanitizeBuild returns a copy of b with secret environment variables, build
// variables, step commands/scripts, patch/repo URLs, and errors redacted.
func SanitizeBuild(b *v1.Build) *v1.Build {
	if b == nil {
		return nil
	}
	out := proto.Clone(b).(*v1.Build)
	if out.Error != "" {
		out.Error = redact.String(out.Error)
	}
	if len(out.Vars) > 0 {
		out.Vars = redact.Env(out.Vars)
	}
	if req := out.Request; req != nil {
		if len(req.Vars) > 0 {
			req.Vars = redact.Env(req.Vars)
		}
		if len(req.Env) > 0 {
			req.Env = redact.Env(req.Env)
		}
		if req.Repo != "" {
			req.Repo = redact.URL(req.Repo)
		}
		for _, st := range req.Steps {
			sanitizeBuildStep(st)
		}
		for _, p := range req.Patches {
			if p.GetUrl() != "" {
				p.Url = redact.URL(p.Url)
			}
		}
	}
	return out
}

// SanitizePreviewBuild returns a copy of p with secret build inputs redacted.
func SanitizePreviewBuild(p *v1.PreviewBuildResponse) *v1.PreviewBuildResponse {
	if p == nil {
		return nil
	}
	out := proto.Clone(p).(*v1.PreviewBuildResponse)
	out.Build = SanitizeBuild(out.Build)
	for _, st := range out.Steps {
		sanitizeBuildStep(st)
	}
	if out.Source != "" {
		out.Source = redact.URL(out.Source)
	}
	return out
}

func sanitizeBuildStep(st *v1.BuildStep) {
	if st == nil {
		return
	}
	if len(st.Env) > 0 {
		st.Env = redact.Env(st.Env)
	}
	if len(st.Command) > 0 {
		st.Command = redact.Args(st.Command)
	}
	if st.Script != "" {
		st.Script = redact.String(st.Script)
	}
}

// Marks builds a previous daemon left running as failed
func (m *Manager) RecoverBuilds(ctx context.Context) error {
	n, err := m.DB.FailUnfinishedBuilds(ctx)
	if err != nil {
		return err
	}
	if n > 0 {
		m.Log.Info("marked unfinished builds from the previous daemon as failed", "builds", n)
	}
	return nil
}

// Splits a stream into lines for the task log
type lineWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(data[:i]), "\r")
		w.buf.Next(i + 1)
		if strings.TrimSpace(line) != "" {
			w.fn(line)
		}
	}
	return len(p), nil
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		w.fn(strings.TrimRight(w.buf.String(), "\r\n"))
		w.buf.Reset()
	}
}
