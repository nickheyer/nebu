package inspect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/text"
)

const (
	// Longest a runtime's tool may take to size a launch or print its help
	projectTimeout = 20 * time.Second
	// Times a plan whose values move under the tool's sizes is sized again before it is taken as it stands
	projectRounds = 3
	// Sizes kept, every one dropped once more are held
	projectKept = 512
)

// What a runtime's tools printed, kept so a plan drawn again asks a tool nothing twice
type projections struct {
	mu    sync.Mutex
	help  map[string]helped
	sizes map[string]sizing
}

// What a tool answered when asked for its help: the text it printed, or why it printed none
type helped struct {
	text   string
	failed string
}

// What a tool answered one command with: the sizes it printed, or why it printed none
type sizing struct {
	got    runtimes.Projected
	failed string
}

// Resolves a runtime's sizing tool, its help text, and the stored model's artifact paths
func (i *Inspector) projectorSetup(ctx context.Context, rt runtimes.Runtime, self *v1.StoredModel, installID string) (pj runtimes.Projector, install *v1.Install, tool, help string, artifacts map[string]string, ok bool) {
	pj, ok = rt.(runtimes.Projector)
	if !ok || i.Install == nil || self == nil {
		return nil, nil, "", "", nil, false
	}
	install, err := i.Install(ctx, rt.ID(), installID)
	// An install of another runtime, as a slot keeps pinned while a launch names a runtime of its
	// own, runs no launch of this one: the launch takes the runtime's default, and so does its plan
	if err == nil && install != nil && installID != "" && install.GetRuntimeId() != "" && install.GetRuntimeId() != rt.ID() {
		install, err = i.Install(ctx, rt.ID(), "")
	}
	if err != nil || install == nil {
		return nil, nil, "", "", nil, false
	}
	tool = pj.ProjectTool(install)
	if tool == "" {
		return nil, nil, "", "", nil, false
	}
	help, said, err := i.toolHelp(ctx, tool)
	if err != nil {
		// A tool that prints no help says so once, each plan after it keeping the formulas quietly
		if !said && ctx.Err() == nil {
			i.warn("the tool that sizes launches printed no help", "tool", tool, "err", err)
		}
		return nil, nil, "", "", nil, false
	}
	artifacts = map[string]string{"weights_dir": self.GetPath()}
	for _, sa := range self.GetArtifacts() {
		if key := text.Enum(sa.GetArtifact().GetRole()); artifacts[key] == "" {
			artifacts[key] = sa.GetPath()
		}
	}
	return pj, install, tool, help, artifacts, true
}

// Draws a plan again on what the runtime's own tool sizes for it, when the runtime has such a
// tool, the install carries it and the model is stored here. The tool sizes the values the plan
// resolved, the policy's formulas are corrected to what it prints, and a plan whose values move
// under the correction is sized again. A launch the tool does not size keeps the formulas' plan
func (i *Inspector) projected(ctx context.Context, rt runtimes.Runtime, in estimate.Input, plan *v1.MemoryPlan, self *v1.StoredModel, installID string) (estimate.Input, *v1.MemoryPlan) {
	if in.Part || plan.GetRemote() {
		return in, plan
	}
	pj, install, tool, help, artifacts, ok := i.projectorSetup(ctx, rt, self, installID)
	if !ok {
		return in, plan
	}
	policy := rt.Policy()
	for round := 0; round < projectRounds; round++ {
		launch := runtimes.Launch{
			Params:        estimate.Resolved(in, plan),
			Artifacts:     artifacts,
			Install:       runtimes.Install{Path: install.GetPath(), Dir: install.GetDir(), Version: install.GetVersion()},
			InstallRecord: install,
			Descriptor:    in.Descriptor,
			Model:         self,
		}
		cmd, sized, err := pj.Project(launch, tool, help)
		if err != nil || cmd == nil {
			return in, plan
		}
		got, said, err := i.size(ctx, pj, cmd, artifacts["weights"])
		if err != nil {
			// A tool that cannot size a launch says so once, each plan of the launch after it keeping the formulas quietly
			if !said && ctx.Err() == nil {
				i.warn("launch not sized by the runtime's tool, the plan keeps the planner's sizes", "tool", tool, "model", self.GetRepo(), "group", self.GetGroup(), "err", err)
			}
			return in, plan
		}
		if got.Cache == 0 {
			return in, plan
		}
		cache, overhead, serr := policy.Sized(in, plan, sized)
		baseOverhead := overhead
		if policy.ComputeBytes != nil {
			baseOverhead = policy.SizedCompute(in, plan, sized)
		}
		next := in
		next.Projected = true
		next.ProjectedCompute = got.Compute
		next.OverheadDelta = float64(got.Compute) - float64(baseOverhead)
		if serr == nil && cache > 0 {
			next.CacheRatio = float64(got.Cache) / float64(cache)
			next.ProjectedCachePerToken = 0
		} else if policy.ContextParam != "" {
			ctxTokens := launch.Params.Int(policy.ContextParam)
			if ctxTokens <= 0 {
				return in, plan
			}
			next.CacheRatio = 0
			next.ProjectedCachePerToken = float64(got.Cache) / float64(ctxTokens)
		} else {
			return in, plan
		}
		again, err := policy.Plan(next)
		if err != nil {
			return in, plan
		}
		settled := maps.Equal(again.GetParams(), plan.GetParams())
		in, plan = next, again
		if settled {
			break
		}
	}
	return in, plan
}

// Sizes a launch directly with the runtime's own tool when the policy's header formulas cannot
// size the architecture (for example, missing or unfamiliar attention keys in the header)
func (i *Inspector) projectFallback(ctx context.Context, rt runtimes.Runtime, in estimate.Input, self *v1.StoredModel, installID string) (estimate.Input, *v1.MemoryPlan, bool) {
	policy := rt.Policy()
	if in.Part || policy == nil || policy.ContextParam == "" {
		return in, nil, false
	}
	pj, install, tool, help, artifacts, ok := i.projectorSetup(ctx, rt, self, installID)
	if !ok {
		return in, nil, false
	}
	params := in.Params.Clone()
	s := &estimate.Scope{Descriptor: in.Descriptor, Model: formats.ParamsOf(in.Descriptor.GetParams()), Host: in.Host, Params: params, Companions: in.Companions, Repo: in.Repo, Draft: in.Draft, DraftFamily: in.DraftFamily, Part: in.Part}
	if policy.Solve != nil {
		policy.Solve(s)
	}
	if s.Params.IsAuto(policy.ContextParam) {
		lo, hi, _ := policy.ContextBounds(s)
		switch {
		case hi > 0:
			s.Params[policy.ContextParam] = hi
		case lo > 0:
			s.Params[policy.ContextParam] = lo
		default:
			s.Params[policy.ContextParam] = int64(4096)
		}
	}
	ctxTokens := s.Params.Int(policy.ContextParam)
	if ctxTokens <= 0 {
		return in, nil, false
	}
	launch := runtimes.Launch{
		Params:        s.Params,
		Artifacts:     artifacts,
		Install:       runtimes.Install{Path: install.GetPath(), Dir: install.GetDir(), Version: install.GetVersion()},
		InstallRecord: install,
		Descriptor:    in.Descriptor,
		Model:         self,
	}
	cmd, sized, err := pj.Project(launch, tool, help)
	if err != nil || cmd == nil {
		return in, nil, false
	}
	got, said, err := i.size(ctx, pj, cmd, artifacts["weights"])
	if err != nil {
		if !said && ctx.Err() == nil {
			i.warn("launch not sized by the runtime's tool", "tool", tool, "model", self.GetRepo(), "group", self.GetGroup(), "err", err)
		}
		return in, nil, false
	}
	if got.Cache == 0 {
		return in, nil, false
	}
	var baseOverhead uint64
	osScope := *s
	osScope.Params = s.Params.Clone()
	for k, v := range sized {
		osScope.Params[k] = v
	}
	switch {
	case policy.ComputeBytes != nil:
		baseOverhead = policy.ComputeBytes(&osScope)
	case policy.OverheadBytes != nil:
		baseOverhead = policy.OverheadBytes(&osScope)
	}
	next := in
	next.Projected = true
	next.ProjectedCompute = got.Compute
	next.CacheRatio = 0
	next.ProjectedCachePerToken = float64(got.Cache) / float64(ctxTokens)
	next.OverheadDelta = float64(got.Compute) - float64(baseOverhead)
	plan, err := policy.Plan(next)
	if err != nil {
		return in, nil, false
	}
	if estimate.Resolved(next, plan).Int(policy.ContextParam) != ctxTokens {
		next, plan = i.projected(ctx, rt, next, plan, self, installID)
	}
	return next, plan, true
}

// What a tool sizes for a command, asked once for the same command over the same files, a failure
// kept like an answer. Said is whether the answer was one already given
func (i *Inspector) size(ctx context.Context, pj runtimes.Projector, cmd *runtimes.Command, weights string) (got runtimes.Projected, said bool, err error) {
	key := strings.Join(append([]string{stamp(cmd.Command), stamp(weights)}, cmd.Args...), "\x00")
	i.projections.mu.Lock()
	kept, ok := i.projections.sizes[key]
	i.projections.mu.Unlock()
	if ok {
		if kept.failed != "" {
			return runtimes.Projected{}, true, errors.New(kept.failed)
		}
		return kept.got, true, nil
	}
	out, err := i.run(ctx, cmd)
	if err == nil {
		got, err = pj.Projected(out)
	}
	// A request given up on is no answer of the tool's
	if err != nil && ctx.Err() != nil {
		return runtimes.Projected{}, false, err
	}
	kept = sizing{got: got}
	if err != nil {
		kept.failed = err.Error()
	}
	i.projections.mu.Lock()
	if i.projections.sizes == nil || len(i.projections.sizes) >= projectKept {
		i.projections.sizes = map[string]sizing{}
	}
	i.projections.sizes[key] = kept
	i.projections.mu.Unlock()
	return got, false, err
}

// The help a tool prints, asked for once for the file as it stands, a failure kept like an answer
// so a tool that cannot run is not started again by every plan. Said is whether the answer was one
// already given
func (i *Inspector) toolHelp(ctx context.Context, tool string) (help string, said bool, err error) {
	key := stamp(tool)
	i.projections.mu.Lock()
	kept, ok := i.projections.help[key]
	i.projections.mu.Unlock()
	if ok {
		if kept.failed != "" {
			return "", true, errors.New(kept.failed)
		}
		return kept.text, true, nil
	}
	help, err = i.run(ctx, &runtimes.Command{Command: tool, Args: []string{"--help"}})
	// A request given up on is no answer of the tool's
	if err != nil && ctx.Err() != nil {
		return "", false, err
	}
	kept = helped{text: help}
	if err != nil {
		kept.failed = err.Error()
	}
	i.projections.mu.Lock()
	if i.projections.help == nil || len(i.projections.help) >= projectKept {
		i.projections.help = map[string]helped{}
	}
	i.projections.help[key] = kept
	i.projections.mu.Unlock()
	return help, false, err
}

// Runs a tool to its end and returns what it wrote to its output, through the daemon's own runner when it set one
func (i *Inspector) run(ctx context.Context, cmd *runtimes.Command) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, projectTimeout)
	defer cancel()
	if i.Run != nil {
		return i.Run(ctx, cmd)
	}
	c := exec.CommandContext(ctx, cmd.Command, cmd.Args...)
	// The environment every child of the daemon starts with, its own settings and hidden credentials left out
	c.Env = toolEnv(proc.Environ(), cmd.Env, cmd.Command)
	var out, errs bytes.Buffer
	c.Stdout, c.Stderr = &out, &errs
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, lastLine(errs.String()))
	}
	return out.String(), nil
}

// A file's path with its size and the time it last changed, which differ once the file does
func stamp(path string) string {
	info, err := os.Stat(path)
	if err != nil {
		return path
	}
	return fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano())
}

// The last line a tool wrote that says anything
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func (i *Inspector) warn(msg string, args ...any) {
	if i.Log != nil {
		i.Log.Warn(msg, args...)
	}
}

func toolEnv(base []string, overrides map[string]string, command string) []string {
	out := make([]string, 0, len(base)+len(overrides)+1)
	for _, kv := range base {
		if len(overrides) > 0 {
			if name, _, ok := strings.Cut(kv, "="); ok {
				if _, replaced := overrides[name]; replaced {
					continue
				}
			}
		}
		out = append(out, kv)
	}
	if len(overrides) > 0 {
		keys := make([]string, 0, len(overrides))
		for k := range overrides {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			out = append(out, k+"="+overrides[k])
		}
	}
	if dir := filepath.Dir(strings.TrimSpace(command)); dir != "" && dir != "." {
		out = proc.WithLibraryDir(out, dir)
	}
	return out
}
