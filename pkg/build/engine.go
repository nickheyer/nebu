package build

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/archive"
	"github.com/lotekrelay/nebu/pkg/build/sandbox"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/text"
	"github.com/lotekrelay/nebu/pkg/transfer"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const cacheDirName = "cache"

// Reports which step is running
type Progress func(done, total int, name string)

// Runs builds under one root directory
type Engine struct {
	Root string
	Jobs int
	// Where a latest ref reads releases from
	Sources *sources.Registry
	// Moves archives and patches under the transfer limits
	Fetcher *transfer.Fetcher
	Log     *slog.Logger
}

// Creates a build record without network access.
func (s *Selection) Build() *v1.Build {
	return &v1.Build{
		RecipeId:  s.Recipe.ID(),
		RuntimeId: s.Recipe.RuntimeID(),
		Variant:   s.Variant.ID,
		Ref:       s.Ref,
		Sandbox:   s.Sandbox,
		Image:     s.Image,
		Vars:      s.Vars,
		Facts:     s.Facts,
		Patches:   s.Patches,
		CreatedAt: timestamppb.Now(),
	}
}

// Resolved build inputs using sandbox paths.
func (s *Selection) context(b *v1.Build, runner sandbox.Runner, jobs int) *recipes.Build {
	out := &recipes.Build{Ref: b.GetRef(), Commit: b.GetCommit(), Variant: b.GetVariant(), Vars: b.GetVars(), Jobs: jobs, Host: s.profile}
	if runner != nil {
		out.Root, out.Src, out.Out = runner.Path(""), runner.Path(srcDir), runner.Path(outDir)
	}
	return out
}

// Parallel jobs a build's steps may run
func (e *Engine) jobs() int {
	if e.Jobs > 0 {
		return e.Jobs
	}
	return runtime.NumCPU()
}

// What a resolved build would run, in the form a request sends back: its steps with the build's directories left as
// templates, what it copies out, its binary, its source and its time limit
func (e *Engine) Preview(s *Selection, b *v1.Build) *v1.PreviewBuildResponse {
	return &v1.PreviewBuildResponse{
		Build:     b,
		Steps:     s.Templates(b, e.jobs()),
		Outputs:   s.Outputs(),
		Binary:    s.Binary(),
		Source:    s.Source.String(),
		TimeoutMs: uint32(s.Timeout() / time.Millisecond),
	}
}

// Resolves the ref, selects patches, and assigns id and directory
func (e *Engine) Resolve(ctx context.Context, s *Selection, b *v1.Build) error {
	rc := s.Recipe
	src := s.Source
	if src.Releases != "" && (b.Ref == "" || b.Ref == Latest) {
		tag, err := latestTag(ctx, e.Sources, recipes.ReleaseSource, src.Releases)
		if err != nil {
			return fmt.Errorf("resolve release: %w", err)
		}
		b.Ref = tag
	}
	if src.Archive != nil && b.Ref == "" {
		return fmt.Errorf("%w: recipe %s needs a ref for its archive", ErrSelection, rc.ID())
	}
	if src.Releases != "" {
		commit, err := pinRef(ctx, e.Sources, recipes.ReleaseSource, src.Releases, b.Ref)
		if err != nil {
			return fmt.Errorf("resolve %s: %w", b.Ref, err)
		}
		b.Commit = commit
	}
	s.Ref = b.Ref
	b.Vars = s.Vars
	if b.Image != "" || s.Sandbox != v1.SandboxKind_SANDBOX_KIND_OCI {
		b.Image = s.Image
	}
	b.Patches = s.Patches
	selected := map[string]bool{}
	for _, id := range b.Patches {
		selected[id] = true
	}
	contents := map[string][]byte{}
	for _, p := range s.patches() {
		if !selected[p.ID] {
			continue
		}
		if len(p.Content) > 0 {
			contents[p.ID] = p.Content
		} else {
			contents[p.ID] = []byte(p.URL)
		}
		for _, form := range p.Older {
			contents[p.ID] = append(append(append([]byte(nil), contents[p.ID]...), 0), form...)
		}
	}
	id, err := hashBuild(s, b, s.context(b, nil, 1), contents)
	if err != nil {
		return err
	}
	b.Id = id
	b.Dir = filepath.Join(e.Root, rc.RuntimeID(), b.Id)
	return nil
}

// Fetches, patches, runs steps, and collects outputs, writing a transcript
func (e *Engine) Run(ctx context.Context, s *Selection, b *v1.Build, out io.Writer, progress Progress) error {
	rc := s.Recipe
	if progress == nil {
		progress = func(int, int, string) {}
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timeout())
	defer cancel()
	if b.Dir == "" {
		return fmt.Errorf("build has no directory, resolve it first")
	}
	for _, sub := range []string{srcDir, outDir} {
		os.RemoveAll(filepath.Join(b.Dir, sub))
	}
	if err := os.MkdirAll(filepath.Join(b.Dir, outDir), 0o755); err != nil {
		return err
	}
	fmt.Fprintf(out, "build %s recipe %s variant %s ref %s sandbox %s\n", b.GetId(), rc.ID(), b.GetVariant(), b.GetRef(), text.Enum(b.GetSandbox()))
	for _, kv := range sortedPairs(redact.Env(b.GetVars())) {
		fmt.Fprintf(out, "var %s\n", kv)
	}
	runner, err := e.runner(s, b)
	if err != nil {
		return err
	}
	bctx := s.context(b, runner, e.jobs())
	steps, err := s.Steps(bctx)
	if err != nil {
		return err
	}
	total := len(steps) + 3
	progress(0, total, "fetching source")
	commit, err := e.fetch(ctx, s, b, out)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	b.Commit = commit
	bctx.Commit = commit
	progress(1, total, "applying patches")
	if err := e.patch(ctx, s, b, out); err != nil {
		return err
	}
	// The steps again, now that the commit the fetch landed on is known to them
	if steps, err = s.Steps(bctx); err != nil {
		return err
	}
	shared, err := renderEnv(s.Env, bctx)
	if err != nil {
		return err
	}
	for _, kv := range sortedPairs(redact.Env(shared)) {
		fmt.Fprintf(out, "env %s\n", kv)
	}
	for i, st := range steps {
		name := st.Name
		if name == "" {
			name = fmt.Sprintf("step %d", i+1)
		}
		if len(st.Command) == 0 {
			return fmt.Errorf("%s: empty command", name)
		}
		progress(2+i, total, name)
		dir := srcDir
		if st.Dir != "" {
			dir = filepath.Join(srcDir, filepath.FromSlash(st.Dir))
		}
		env := st.Env
		if len(shared) > 0 {
			env = map[string]string{}
			maps.Copy(env, shared)
			maps.Copy(env, st.Env)
		}
		fmt.Fprintf(out, "--- %s: %s\n", name, strings.Join(redact.Args(st.Command), " "))
		started := time.Now()
		if err := runner.Run(ctx, sandbox.Step{Name: name, Command: st.Command, Env: env, Dir: dir}, out); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Fprintf(out, "--- %s done in %s\n", name, time.Since(started).Round(time.Second))
	}
	progress(total-1, total, "collecting outputs")
	if err := e.collect(s, b, out); err != nil {
		return err
	}
	progress(total, total, "done")
	return nil
}

func (e *Engine) runner(s *Selection, b *v1.Build) (sandbox.Runner, error) {
	if b.GetSandbox() != v1.SandboxKind_SANDBOX_KIND_OCI {
		return sandbox.NewHost(b.GetDir()), nil
	}
	if s.CLI == "" || b.GetImage() == "" {
		return nil, fmt.Errorf("%w: container sandbox needs a cli and an image", ErrSelection)
	}
	return sandbox.NewOCI(b.GetDir(), s.CLI, b.GetImage(), s.Recipe.Sandbox().Args), nil
}

func (e *Engine) fetch(ctx context.Context, s *Selection, b *v1.Build, out io.Writer) (string, error) {
	src := s.Source
	dest := filepath.Join(b.GetDir(), srcDir)
	switch {
	case src.Archive != nil:
		// The archive of the pinned commit, so a moved tag cannot change what is built
		at := b.GetCommit()
		if at == "" {
			at = b.GetRef()
		}
		if err := e.fetchArchive(ctx, src.Archive(at), dest, src.Subdir, out); err != nil {
			return "", err
		}
		return at, nil
	case src.Repo != "":
		// Respect paused windows before starting git.
		if e.Fetcher != nil {
			if err := e.Fetcher.Hold(ctx); err != nil {
				return "", err
			}
		}
		sha, err := sources.Checkout(ctx, src.Repo, b.GetRef(), dest, out)
		if err != nil {
			return "", err
		}
		if pinned := b.GetCommit(); pinned != "" && !strings.HasPrefix(sha, pinned) {
			return "", fmt.Errorf("%s now points at %s, not the %s the build was resolved to", b.GetRef(), sha, pinned)
		}
		return sha, nil
	}
	return b.GetRef(), os.MkdirAll(dest, 0o755)
}

// Applies every patch the build selected, in order. A patch comes as the diff for the source as it is now and may
// carry diffs of the same change for older layouts, the first that fits the tree being the one applied. One that
// fits in no form stops the build, unless the recipe marks it optional: then the build goes on without it, the
// transcript says so, and the build no longer lists it
func (e *Engine) patch(ctx context.Context, s *Selection, b *v1.Build, out io.Writer) error {
	tree := filepath.Join(b.GetDir(), srcDir)
	selected := map[string]bool{}
	for _, id := range b.GetPatches() {
		selected[id] = true
	}
	var applied []string
	for _, p := range s.patches() {
		if !selected[p.ID] {
			fmt.Fprintf(out, "patch %s left out\n", p.ID)
			continue
		}
		data := p.Content
		if len(data) == 0 {
			cached := filepath.Join(e.Root, cacheDirName, cacheName(p.URL))
			if err := e.download(ctx, p.URL, cached, out); err != nil {
				return fmt.Errorf("patch %s: %w", p.ID, err)
			}
			var err error
			if data, err = os.ReadFile(cached); err != nil {
				return err
			}
		}
		strip := p.Strip
		if strip == 0 {
			strip = 1
		}
		touched, form, err := applyForms(tree, append([][]byte{data}, p.Older...), strip)
		switch {
		case err == nil:
			older := ""
			if form > 0 {
				older = ", in the form written for an older source"
			}
			applied = append(applied, p.ID)
			fmt.Fprintf(out, "patch %s applied to %s%s\n", p.ID, strings.Join(touched, ", "), older)
		case !misfit(err):
			return fmt.Errorf("patch %s: %w", p.ID, err)
		case p.Optional:
			fmt.Fprintf(out, "patch %s does not fit %s and is left out, the build goes on without it: %v\n", p.ID, sourceName(b), err)
		default:
			return fmt.Errorf("patch %s does not fit %s: %w", p.ID, sourceName(b), err)
		}
	}
	b.Patches = applied
	return nil
}

// The source a build fetched, as its ref and the commit it was pinned to
func sourceName(b *v1.Build) string {
	ref, commit := b.GetRef(), b.GetCommit()
	if len(commit) > 12 {
		commit = commit[:12]
	}
	switch {
	case ref == "" && commit == "":
		return "this source"
	case ref == "" || ref == commit || commit == "":
		return ref + commit
	}
	return ref + " at " + commit
}

// Copies outputs into out and checks the binary is present
func (e *Engine) collect(s *Selection, b *v1.Build, out io.Writer) error {
	tree := filepath.Join(b.GetDir(), srcDir)
	dest := filepath.Join(b.GetDir(), outDir)
	copied := map[string]string{}
	for _, pattern := range s.Outputs() {
		pattern = strings.TrimSpace(pattern)
		matches, err := filepath.Glob(filepath.Join(tree, filepath.FromSlash(pattern)))
		if err != nil {
			return err
		}
		if len(matches) == 0 && !strings.ContainsAny(pattern, "*?[") {
			return fmt.Errorf("output %s not produced", pattern)
		}
		for _, m := range matches {
			dst := filepath.Join(dest, filepath.Base(m))
			if err := copyEntry(m, dst); err != nil {
				return err
			}
			copied[dst] = m
		}
	}
	// Dereference any preserved relative symlink whose sibling target was not collected into out.
	for dst, src := range copied {
		info, err := os.Lstat(dst)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if _, err := os.Stat(dst); err != nil {
			if err := copyDereferenced(src, dst); err != nil {
				return err
			}
		}
	}
	binary := s.Binary()
	b.Binary = filepath.Join(dest, filepath.FromSlash(binary))
	info, err := os.Stat(b.Binary)
	if err != nil || info.IsDir() {
		return fmt.Errorf("binary %s not produced", binary)
	}
	if err := os.Chmod(b.Binary, 0o755); err != nil {
		return err
	}
	fmt.Fprintf(out, "binary %s\n", b.Binary)
	return nil
}

// Copies a file or directory tree into dst, dereferencing absolute or out-of-directory symlinks
// while preserving intra-directory relative symlinks such as shared library soname chains.
func copyEntry(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if symlinkStaysInParent(src, target) {
			os.Remove(dst)
			return os.Symlink(filepath.Clean(target), dst)
		}
		return copyDereferenced(src, dst)
	case info.IsDir():
		return copyDir(src, dst)
	}
	return copyFile(src, dst, info.Mode().Perm())
}

// Reports whether a symlink at src with raw link target stays strictly inside src's parent directory.
func symlinkStaysInParent(src, target string) bool {
	if filepath.IsAbs(target) {
		return false
	}
	clean := filepath.Clean(target)
	if clean == "." || clean == ".." || filepath.Dir(clean) != "." {
		return false
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return false
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(src))
	if err != nil {
		parent = filepath.Clean(filepath.Dir(src))
	}
	return filepath.Clean(filepath.Dir(resolved)) == filepath.Clean(parent)
}

func copyDereferenced(src, dst string) error {
	resolved, err := os.Stat(src)
	if err != nil {
		return err
	}
	if resolved.IsDir() {
		if linfo, err := os.Lstat(dst); err == nil && !linfo.IsDir() {
			if err := os.Remove(dst); err != nil {
				return err
			}
		}
		return copyDir(src, dst)
	}
	return copyFile(src, dst, resolved.Mode().Perm())
}

func copyDir(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := copyEntry(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := archive.WriteFile(dst, in, mode); err != nil {
		return err
	}
	if mode != 0 {
		return os.Chmod(dst, mode)
	}
	return nil
}
