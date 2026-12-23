package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/text"
)

func runRuntimes(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("runtimes"), args, 0, 0, "runtimes"); err != nil {
		return err
	}
	resp, err := e.cl.runtimes.ListRuntimes(ctx, connect.NewRequest(&v1.ListRuntimesRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, rt := range resp.Msg.GetRuntimes() {
			m := rt.GetRuntime()
			rows = append(rows, []string{m.GetId(), m.GetName(), servedKinds(m), strings.Join(m.GetFormats(), ","), yes(rt.GetCompatible()), strings.Join(rt.GetUnmet(), ", ")})
		}
		table(w, []string{"ID", "NAME", "SERVES", "FORMATS", "COMPATIBLE", "UNMET"}, rows)
	})
}

// Prints runtime install methods and supported params
func runRuntimesShow(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("runtimes show"), args, 1, 1, "runtimes show <runtime>")
	if err != nil {
		return err
	}
	resp, err := e.cl.runtimes.GetRuntime(ctx, connect.NewRequest(&v1.GetRuntimeRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	rt := resp.Msg.GetRuntime()
	return e.print(rt, func(w io.Writer) {
		m := rt.GetRuntime()
		table(w, nil, [][]string{{"id", m.GetId()}, {"name", m.GetName()}, {"serves", servedKinds(m) + " models"}, {"formats", strings.Join(m.GetFormats(), ", ")}, {"api", text.Enum(m.GetApi())}, {"compatible", yes(rt.GetCompatible())}, {"unmet", strings.Join(rt.GetUnmet(), ", ")}})
		for _, opt := range rt.GetInstalls() {
			im := opt.GetMethod()
			section(w, "install "+im.GetId())
			rows := [][]string{{"how", methodText(im)}}
			if im.GetDescription() != "" {
				rows = append(rows, []string{"about", im.GetDescription()})
			}
			if len(opt.GetUnmet()) > 0 {
				rows = append(rows, []string{"unmet", strings.Join(opt.GetUnmet(), ", ")})
			}
			table(w, nil, rows)
			rows = nil
			for _, f := range opt.GetFields() {
				name := f.GetName()
				if f.GetRequired() {
					name += "*"
				}
				rows = append(rows, []string{name, text.Enum(f.GetType()), orDash(f.GetDefault()), strings.Join(f.GetChoices(), ","), f.GetDescription()})
			}
			table(w, []string{"SETTING", "TYPE", "DEFAULT", "CHOICES", "DESCRIPTION"}, rows)
		}
		section(w, "params")
		var rows [][]string
		for _, p := range m.GetParams() {
			rows = append(rows, []string{p.GetName(), text.Enum(p.GetType()), cmp.Or(p.GetDefault(), p.GetPlaceholder()), strings.Join(p.GetChoices(), ","), p.GetDescription()})
		}
		table(w, []string{"NAME", "TYPE", "UNSET", "CHOICES", "DESCRIPTION"}, rows)
	})
}

// Summarizes an install method
func methodText(im *v1.InstallMethod) string {
	switch im.GetKind() {
	case v1.InstallKind_INSTALL_KIND_ADOPTED:
		return "adopt " + strings.Join(im.GetBinaries(), " or ") + " from PATH"
	case v1.InstallKind_INSTALL_KIND_PREBUILT:
		return "download a release of " + im.GetReleases()
	case v1.InstallKind_INSTALL_KIND_BUILT:
		return "build recipe " + im.GetRecipeId()
	}
	return "-"
}

func runRuntimesInstalls(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("runtimes installs"), args, 0, 1, "runtimes installs [runtime]")
	if err != nil {
		return err
	}
	req := &v1.ListInstallsRequest{}
	if len(positional) == 1 {
		req.RuntimeId = positional[0]
	}
	resp, err := e.cl.runtimes.ListInstalls(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { installsTable(w, resp.Msg.GetInstalls()) })
}

func installsTable(w io.Writer, list []*v1.Install) {
	var rows [][]string
	for _, in := range list {
		rows = append(rows, []string{in.GetId(), in.GetRuntimeId(), text.Enum(in.GetKind()), in.GetVersion(), in.GetPath(), installCapabilities(in.GetFacts()), compact(otherInstallFacts(in.GetFacts()))})
	}
	table(w, []string{"ID", "RUNTIME", "KIND", "VERSION", "PATH", "CAPABILITIES", "FACTS"}, rows)
}

func installCapabilities(facts map[string]string) string {
	var caps []string
	if b := strings.TrimSpace(facts[runtimes.FactBench]); b != "" {
		caps = append(caps, "bench="+filepath.Base(b))
	}
	if blm := strings.TrimSpace(facts[runtimes.FactBenchLoadMode]); blm != "" {
		caps = append(caps, "bench_load_mode="+blm)
	}
	if strings.TrimSpace(facts["moe_cache"]) != "" {
		caps = append(caps, "moe_cache")
	}
	if st := strings.TrimSpace(facts[runtimes.FactSpecTypes]); st != "" {
		caps = append(caps, "spec_types="+st)
	}
	if feat := strings.TrimSpace(facts[runtimes.FactFeatures]); feat != "" {
		caps = append(caps, "features="+feat)
	}
	if len(caps) == 0 {
		return "-"
	}
	return strings.Join(caps, " ")
}

func otherInstallFacts(facts map[string]string) map[string]string {
	if len(facts) == 0 {
		return nil
	}
	out := make(map[string]string, len(facts))
	for k, v := range facts {
		switch k {
		case runtimes.FactBench, runtimes.FactBenchCaps, runtimes.FactBenchLoadMode, runtimes.FactSpecTypes, runtimes.FactFeatures, "moe_cache":
			continue
		}
		out[k] = v
	}
	return out
}

func runRuntimesInspect(ctx context.Context, e *env, args []string) error {
	fs := e.flags("runtimes inspect")
	runtimeID := fs.String("runtime", "", "runtime id when install id is omitted, such as llamacpp")
	target := fs.String("target", "", "binary target to inspect, such as server, bench, rpc, fit, or cli")
	query := fs.String("query", "", "read-only diagnostic query: capabilities, help, version, list-devices, or list-loaders")
	usage := "runtimes inspect [<install-id>] [--runtime R] [--target server|bench|...] [--query help|version|list-devices|capabilities]"
	positional, err := e.parse(fs, args, 0, 1, usage)
	if err != nil {
		return err
	}
	req := &v1.InspectInstallRequest{
		RuntimeId: strings.TrimSpace(*runtimeID),
		Target:    strings.TrimSpace(*target),
		Query:     strings.TrimSpace(*query),
	}
	if len(positional) == 1 {
		req.InstallId = strings.TrimSpace(positional[0])
	}
	if req.InstallId == "" && req.RuntimeId == "" {
		return fmt.Errorf("usage: nebu %s", usage)
	}
	resp, err := e.cl.runtimes.InspectInstall(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { renderInspectInstall(w, resp.Msg) })
}

func renderInspectInstall(w io.Writer, res *v1.InspectInstallResponse) {
	rows := [][]string{
		{"install", res.GetInstallId()},
		{"runtime", res.GetRuntimeId()},
		{"target", res.GetTarget()},
		{"query", res.GetQuery()},
		{"binary", orDash(res.GetBinary())},
		{"exit_code", fmt.Sprintf("%d", res.GetExitCode())},
	}
	if len(res.GetCommand()) > 0 {
		rows = append(rows, []string{"command", strings.Join(res.GetCommand(), " ")})
	}
	if res.GetDurationMs() > 0 {
		rows = append(rows, []string{"duration", (time.Duration(res.GetDurationMs()) * time.Millisecond).String()})
	}
	table(w, nil, rows)

	if res.GetQuery() == runtimes.QueryCapabilities {
		if len(res.GetAvailableTargets()) > 0 {
			section(w, "targets")
			var trows [][]string
			for _, t := range res.GetAvailableTargets() {
				qnames := make([]string, 0, len(t.GetQueries()))
				for _, q := range t.GetQueries() {
					qnames = append(qnames, q.GetName())
				}
				trows = append(trows, []string{t.GetName(), yes(t.GetAvailable()), orDash(t.GetBinary()), strings.Join(qnames, ", ")})
			}
			table(w, []string{"TARGET", "AVAILABLE", "BINARY", "QUERIES"}, trows)
		}
		if facts := res.GetFacts(); len(facts) > 0 {
			section(w, "facts")
			shown := make(map[string]string, len(facts))
			for k, v := range facts {
				if k == runtimes.FactBenchCaps {
					if caps, err := runtimes.DecodeBenchCapabilities(v); err == nil && caps != nil {
						shown[k] = fmt.Sprintf("%d flags", len(caps.Flags))
						continue
					}
				}
				shown[k] = v
			}
			table(w, nil, rowsOf(shown))
		}
	}

	if res.GetStdout() != "" {
		header := "stdout"
		if res.GetStdoutTruncated() {
			header = fmt.Sprintf("stdout (truncated, %d bytes total)", res.GetStdoutBytes())
		}
		section(w, header)
		fmt.Fprintln(w, strings.TrimRight(res.GetStdout(), "\n"))
	}
	if res.GetStderr() != "" {
		header := "stderr"
		if res.GetStderrTruncated() {
			header = fmt.Sprintf("stderr (truncated, %d bytes total)", res.GetStderrBytes())
		}
		section(w, header)
		fmt.Fprintln(w, strings.TrimRight(res.GetStderr(), "\n"))
	}
}

func runRuntimesAdopt(ctx context.Context, e *env, args []string) error {
	fs := e.flags("runtimes adopt")
	path := fs.String("path", "", "executable path, searched on PATH when empty")
	positional, err := e.parse(fs, args, 1, 1, "runtimes adopt <runtime> [--path P]")
	if err != nil {
		return err
	}
	resp, err := e.cl.runtimes.AdoptInstall(ctx, connect.NewRequest(&v1.AdoptInstallRequest{RuntimeId: positional[0], Path: *path}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { installsTable(w, []*v1.Install{resp.Msg.GetInstall()}) })
}

func runRuntimesInstall(ctx context.Context, e *env, args []string) error {
	fs := e.flags("runtimes install")
	method := fs.String("method", "", "install method id, see nebu runtimes show")
	var settings multi
	fs.Var(&settings, "set", "method setting as name=value, repeatable, see nebu runtimes show")
	usage := "runtimes install <runtime> --method ID [--set name=value]..."
	positional, err := e.parse(fs, args, 1, 1, usage)
	if err != nil {
		return err
	}
	if *method == "" {
		return fmt.Errorf("usage: nebu %s", usage)
	}
	values, err := pairs(settings, "setting")
	if err != nil {
		return err
	}
	resp, err := e.cl.runtimes.Install(ctx, connect.NewRequest(&v1.InstallRequest{RuntimeId: positional[0], Method: *method, Settings: values}))
	if err != nil {
		return err
	}
	return e.done(e.follow(ctx, resp.Msg.GetTask().GetId()))
}

func runRuntimesRemove(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("runtimes remove"), args, 1, 1, "runtimes remove <install-id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.runtimes.RemoveInstall(ctx, connect.NewRequest(&v1.RemoveInstallRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "removed %s\n", resp.Msg.GetInstall().GetId()) })
}

func runRuntimesRecipes(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("runtimes recipes"), args, 0, 1, "runtimes recipes [runtime]")
	if err != nil {
		return err
	}
	req := &v1.ListRecipesRequest{}
	if len(positional) == 1 {
		req.RuntimeId = positional[0]
	}
	resp, err := e.cl.builds.ListRecipes(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, rs := range resp.Msg.GetRecipes() {
			r := rs.GetRecipe()
			variants := make([]string, 0, len(r.GetVariants()))
			for _, v := range r.GetVariants() {
				variants = append(variants, v.GetId())
			}
			rows = append(rows, []string{r.GetId(), r.GetRuntimeId(), rs.GetVariant(), strings.Join(variants, ","), text.Enum(rs.GetSandbox()), strings.Join(rs.GetUnmet(), ", "), r.GetDescription()})
		}
		table(w, []string{"ID", "RUNTIME", "SELECTED", "VARIANTS", "SANDBOX", "UNMET", "DESCRIPTION"}, rows)
		for _, rs := range resp.Msg.GetRecipes() {
			var patches [][]string
			for _, p := range rs.GetRecipe().GetPatches() {
				patches = append(patches, []string{p.GetId(), p.GetDescription()})
			}
			if len(patches) > 0 {
				section(w, rs.GetRecipe().GetId()+" patches")
				table(w, []string{"PATCH", "DESCRIPTION"}, patches)
			}
		}
	})
}

func runBuild(ctx context.Context, e *env, args []string) error {
	fs := e.flags("build")
	recipe := fs.String("recipe", "", "recipe id, the one the runtime builds from when empty")
	variant := fs.String("variant", "", "variant id, selected from host facts when empty")
	sandboxName := fs.String("sandbox", "", "host or oci, config default when empty")
	image := fs.String("image", "", "container image for the oci sandbox")
	ref := fs.String("ref", "", "source ref, the recipe default when empty")
	force := fs.Bool("force", false, "rebuild even when this exact build already exists")
	detach := fs.Bool("detach", false, "start the task and return its id")
	repo := fs.String("repo", "", "git repository to build in place of the recipe's source, a URL or a GitHub owner/name")
	binary := fs.String("binary", "", "server binary path within the build output, overriding the recipe default")
	timeout := fs.Duration("timeout", 0, "maximum build duration. Set 0 to use the recipe timeout.")
	preview := fs.Bool("preview", false, "preview build commands without running them")
	var vars, skip, envs, steps, outputs, patches multi
	fs.Var(&vars, "var", "recipe var as name=value, repeatable")
	fs.Var(&skip, "no-patch", "recipe patch id to leave out, repeatable, see nebu runtimes recipes")
	fs.Var(&envs, "env", "environment variable of every step as NAME=value, repeatable")
	fs.Var(&steps, "step", "shell script for a custom build step. Repeatable. Replaces the recipe steps. Use --preview to see the defaults.")
	fs.Var(&outputs, "output", "output path in the source tree. Supports globs. Repeatable. Replaces the recipe output paths.")
	fs.Var(&patches, "patch", "unified diff applied after the recipe's patches, a URL or a file, repeatable")
	usage := "build <runtime> [flags]"
	positional, err := e.parse(fs, args, 0, 1, usage)
	if err != nil {
		return err
	}
	if len(positional) == 0 && *recipe == "" {
		return fmt.Errorf("usage: nebu %s", usage)
	}
	if *detach {
		if err := e.requireDaemon(); err != nil {
			return err
		}
	}
	varMap, err := pairs(vars, "var")
	if err != nil {
		return err
	}
	envMap, err := pairs(envs, "env")
	if err != nil {
		return err
	}
	req := &v1.BuildRequest{RecipeId: *recipe, Variant: *variant, Image: *image, Ref: *ref, Force: *force, Vars: varMap, SkipPatches: skip, Repo: *repo, Env: envMap, Outputs: outputs, Binary: *binary, TimeoutMs: uint32(*timeout / time.Millisecond)}
	if len(positional) == 1 {
		req.RuntimeId = positional[0]
	}
	for _, script := range steps {
		req.Steps = append(req.Steps, &v1.BuildStep{Script: script})
	}
	for _, patch := range patches {
		if strings.Contains(patch, "://") {
			req.Patches = append(req.Patches, &v1.Patch{Url: patch})
			continue
		}
		diff, err := os.ReadFile(patch)
		if err != nil {
			return err
		}
		req.Patches = append(req.Patches, &v1.Patch{Id: filepath.Base(patch), Content: string(diff)})
	}
	switch strings.ToLower(*sandboxName) {
	case "":
	case "host":
		req.Sandbox = v1.SandboxKind_SANDBOX_KIND_HOST
	case "oci", "container":
		req.Sandbox = v1.SandboxKind_SANDBOX_KIND_OCI
	default:
		return fmt.Errorf("sandbox %q: expected host or oci", *sandboxName)
	}
	if *preview {
		resp, err := e.cl.builds.PreviewBuild(ctx, connect.NewRequest(&v1.PreviewBuildRequest{Build: req}))
		if err != nil {
			return err
		}
		return e.print(resp.Msg, func(w io.Writer) { buildPreview(w, resp.Msg) })
	}
	resp, err := e.cl.builds.Build(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	b := resp.Msg.GetBuild()
	if *detach {
		return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "%s %s\n", b.GetId(), resp.Msg.GetTask().GetId()) })
	}
	e.text("build %s recipe %s variant %s ref %s sandbox %s\n", b.GetId(), b.GetRecipeId(), b.GetVariant(), b.GetRef(), text.Enum(b.GetSandbox()))
	if _, err := e.follow(ctx, resp.Msg.GetTask().GetId()); err != nil {
		return err
	}
	final, err := e.cl.builds.GetBuild(ctx, connect.NewRequest(&v1.GetBuildRequest{Id: b.GetId()}))
	if err != nil {
		return err
	}
	fb := final.Msg.GetBuild()
	if fb.GetState() != v1.BuildState_BUILD_STATE_SUCCEEDED {
		return fmt.Errorf("build %s %s: %s", fb.GetId(), text.Enum(fb.GetState()), fb.GetError())
	}
	return e.print(final.Msg, func(w io.Writer) { fmt.Fprintf(w, "install %s at %s\n", fb.GetInstallId(), fb.GetBinary()) })
}

// One step as a line, a script as it was written and a command with the words that need it quoted
func stepLine(st *v1.BuildStep) string {
	if st.GetScript() != "" {
		return st.GetScript()
	}
	words := make([]string, 0, len(st.GetCommand()))
	for _, w := range st.GetCommand() {
		if w == "" || strings.ContainsAny(w, " \t\n\"'\\$&|;<>()*?[]#~`") {
			w = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
		}
		words = append(words, w)
	}
	return strings.Join(words, " ")
}

// The steps of a build as rows, each with its directory and environment when it has any
func stepRows(steps []*v1.BuildStep) [][]string {
	var rows [][]string
	for i, st := range steps {
		name := st.GetName()
		if name == "" {
			name = fmt.Sprintf("step %d", i+1)
		}
		rows = append(rows, []string{name, stepLine(st), st.GetDir(), compact(st.GetEnv())})
	}
	return rows
}

// What a build would run: where its source comes from, its steps in order, and what it keeps
func buildPreview(w io.Writer, p *v1.PreviewBuildResponse) {
	b := p.GetBuild()
	state := "not built"
	if b.GetState() != v1.BuildState_BUILD_STATE_UNSPECIFIED {
		state = loud(b.GetState())
	}
	fmt.Fprintf(w, "%s %s %s\n", b.GetId(), b.GetRecipeId(), state)
	table(w, nil, [][]string{
		{"source", p.GetSource()},
		{"ref", b.GetRef()},
		{"commit", b.GetCommit()},
		{"variant", b.GetVariant()},
		{"sandbox", strings.TrimSpace(text.Enum(b.GetSandbox()) + " " + b.GetImage())},
		{"patches", strings.Join(b.GetPatches(), ", ")},
		{"outputs", strings.Join(p.GetOutputs(), ", ")},
		{"binary", p.GetBinary()},
		{"timeout", (time.Duration(p.GetTimeoutMs()) * time.Millisecond).String()},
		{"install", b.GetInstallId()},
	})
	section(w, "vars")
	table(w, nil, rowsOf(b.GetVars()))
	section(w, "steps")
	table(w, []string{"STEP", "RUNS", "DIR", "ENV"}, stepRows(p.GetSteps()))
}

func runBuildsList(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("builds list"), args, 0, 1, "builds list [runtime]")
	if err != nil {
		return err
	}
	req := &v1.ListBuildsRequest{}
	if len(positional) == 1 {
		req.RuntimeId = positional[0]
	}
	resp, err := e.cl.builds.ListBuilds(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, b := range resp.Msg.GetBuilds() {
			rows = append(rows, []string{b.GetId(), b.GetRuntimeId(), b.GetRecipeId(), b.GetVariant(), b.GetRef(), loud(b.GetState()), text.Enum(b.GetSandbox()), b.GetInstallId(), b.GetError()})
		}
		table(w, []string{"ID", "RUNTIME", "RECIPE", "VARIANT", "REF", "STATE", "SANDBOX", "INSTALL", "ERROR"}, rows)
	})
}

func runBuildsShow(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("builds show"), args, 1, 1, "builds show <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.builds.GetBuild(ctx, connect.NewRequest(&v1.GetBuildRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		b := resp.Msg.GetBuild()
		fmt.Fprintf(w, "%s %s %s\n", b.GetId(), b.GetRecipeId(), loud(b.GetState()))
		rows := [][]string{
			{"runtime", b.GetRuntimeId()},
			{"variant", b.GetVariant()},
			{"ref", b.GetRef()},
			{"commit", b.GetCommit()},
			{"sandbox", text.Enum(b.GetSandbox()) + " " + b.GetImage()},
			{"dir", b.GetDir()},
			{"binary", b.GetBinary()},
			{"install", b.GetInstallId()},
			{"task", b.GetTaskId()},
			{"created", when(b.GetCreatedAt(), time.RFC3339)},
			{"finished", when(b.GetFinishedAt(), time.RFC3339)},
			{"patches", strings.Join(b.GetPatches(), ", ")},
		}
		if b.GetError() != "" {
			rows = append(rows, []string{"error", b.GetError()})
		}
		// What the request set in place of the recipe's
		if req := b.GetRequest(); req != nil {
			if req.GetRepo() != "" {
				rows = append(rows, []string{"repo", req.GetRepo()})
			}
			if len(req.GetOutputs()) > 0 {
				rows = append(rows, []string{"outputs", strings.Join(req.GetOutputs(), ", ")})
			}
			if req.GetTimeoutMs() > 0 {
				rows = append(rows, []string{"timeout", (time.Duration(req.GetTimeoutMs()) * time.Millisecond).String()})
			}
		}
		table(w, nil, rows)
		section(w, "vars")
		table(w, nil, rowsOf(b.GetVars()))
		section(w, "facts")
		table(w, nil, rowsOf(b.GetFacts()))
		if env := b.GetRequest().GetEnv(); len(env) > 0 {
			section(w, "env")
			table(w, nil, rowsOf(env))
		}
		if steps := b.GetRequest().GetSteps(); len(steps) > 0 {
			section(w, "steps")
			table(w, []string{"STEP", "RUNS", "DIR", "ENV"}, stepRows(steps))
		}
	})
}

func runBuildsRemove(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("builds remove"), args, 1, 1, "builds remove <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.builds.RemoveBuild(ctx, connect.NewRequest(&v1.RemoveBuildRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "removed %s\n", resp.Msg.GetBuild().GetId()) })
}

// The kinds of model a runtime serves, its own first
func servedKinds(m *v1.Runtime) string {
	kinds := m.GetKinds()
	if len(kinds) == 0 {
		kinds = []v1.ModelKind{m.GetKind()}
	}
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = text.Enum(k)
	}
	return strings.Join(names, ", ")
}
