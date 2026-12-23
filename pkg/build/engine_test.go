package build

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/transfer"
)

// A registry whose github source reads releases from a fake API
func githubRegistry(t *testing.T, base string) *sources.Registry {
	t.Helper()
	reg, err := sources.Build([]*v1.Source{{Id: "github", Kind: v1.SourceKind_SOURCE_KIND_GITHUB, Config: map[string]string{"endpoint": base}}})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// Serves the parts of the GitHub API a latest ref touches
func githubHandler(releases []map[string]any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r":
			w.Write([]byte(`{"default_branch":"main"}`))
		case r.URL.Path == "/repos/o/r/releases":
			json.NewEncoder(w).Encode(releases)
		case strings.HasPrefix(r.URL.Path, "/repos/o/r/commits/"):
			w.Write([]byte("c0ffee"))
		case r.URL.Path == "/repos/o/r/branches" || r.URL.Path == "/repos/o/r/tags":
			w.Write([]byte("[]"))
		default:
			http.NotFound(w, r)
		}
	}
}

func sourceTarball(t *testing.T, top string, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		tw.WriteHeader(&tar.Header{Name: top + "/" + name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg})
		tw.Write([]byte(content))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func server(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	downloads := 0
	tarball := sourceTarball(t, "fake-2.1", map[string]string{"bin.in": "#!/bin/sh\necho $STAMP\n", "notes.txt": "hello\nworld\n"})
	github := githubHandler([]map[string]any{
		{"tag_name": "3.0-rc1", "prerelease": true},
		{"tag_name": "2.1", "prerelease": false},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/"):
			github(w, r)
		case r.URL.Path == "/fake-2.1.tar.gz" || r.URL.Path == "/fake-c0ffee.tar.gz":
			if r.Method == http.MethodGet {
				downloads++
			}
			w.Write(tarball)
		case r.URL.Path == "/extra.patch":
			w.Write([]byte("--- a/notes.txt\n+++ b/notes.txt\n@@ -1,3 +1,4 @@\n hello\n patched\n+from url\n world\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &downloads
}

// Test recipe covering refs, variants, optional variables, and sandbox paths.
func engineRecipe(base string) fakeRecipe {
	return fakeRecipe{
		id: "fake", runtimeID: "fake",
		source: recipes.Source{Releases: "o/r", Archive: func(ref string) string { return base + "/fake-" + ref + ".tar.gz" }},
		tools:  []string{"sh"},
		vars:   []recipes.Var{{Name: "unset"}},
		variants: []recipes.Variant{
			{ID: "cpu", Applies: always},
		},
		patches: []recipes.Patch{
			{ID: "inline", Content: []byte("--- a/notes.txt\n+++ b/notes.txt\n@@ -1,2 +1,3 @@\n hello\n+patched\n world\n")},
			{ID: "fromurl", URL: base + "/extra.patch"},
			{ID: "optional", Content: []byte("--- /dev/null\n+++ b/optional.txt\n@@ -0,0 +1 @@\n+opted in\n")},
		},
		steps: func(b *recipes.Build) []recipes.Step {
			steps := []recipes.Step{
				{Name: "render", Command: []string{"sh", "-c", `sed "s/\$STAMP/$STAMP/" bin.in > bin && chmod +x bin`}, Env: map[string]string{"STAMP": "v" + b.Ref + "-" + b.Variant}},
			}
			if b.Variant == "gpu" {
				steps = append(steps, recipes.Step{Name: "conditional", Command: []string{"false"}})
			}
			steps = append(steps,
				recipes.Step{Name: "dropempty", Command: args("sh", "-c", `test "$#" -eq 0`, b.Vars["unset"])},
				recipes.Step{Name: "outfile", Command: []string{"sh", "-c", "cp notes.txt " + b.Out + "/copied.txt && echo commit=" + b.Commit + " jobs=" + strconv.Itoa(b.Jobs) + " root=" + b.Root + " dir=" + b.Src}},
			)
			return steps
		},
		outputs: []string{"bin", "nothing*.opt"},
		binary:  "bin",
	}
}

func TestEngineBuildsFromArchiveWithPatches(t *testing.T) {
	srv, downloads := server(t)
	rc := engineRecipe(srv.URL)
	root := t.TempDir()
	e := &Engine{Root: root, Jobs: 3, Sources: githubRegistry(t, srv.URL), Fetcher: transfer.New(0, 0, 0, slog.Default())}
	host := &v1.HostProfile{Os: "linux", Arch: "amd64", Facts: map[string]string{}}
	sel, err := Select(rc, host, Options{SkipPatches: []string{"optional"}})
	if err != nil {
		t.Fatal(err)
	}
	if sel.Ref != Latest {
		t.Fatalf("ref before resolve %q", sel.Ref)
	}
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	if b.GetRef() != "2.1" || b.GetVars()["unset"] != "" || strings.Join(b.GetPatches(), ",") != "inline,fromurl" || b.GetId() == "" || b.GetDir() != filepath.Join(root, "fake", b.GetId()) {
		t.Fatalf("resolved %v", b)
	}
	var out bytes.Buffer
	var steps []string
	err = e.Run(context.Background(), sel, b, &out, func(done, total int, name string) { steps = append(steps, name) })
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if b.GetCommit() != "c0ffee" || !strings.HasSuffix(b.GetBinary(), filepath.Join("out", "bin")) {
		t.Fatalf("build after run %v", b)
	}
	got, _ := exec.Command(b.GetBinary()).Output()
	if strings.TrimSpace(string(got)) != "v2.1-cpu" {
		t.Fatalf("binary output %q", got)
	}
	notes, _ := os.ReadFile(filepath.Join(b.GetDir(), "out", "copied.txt"))
	if string(notes) != "hello\npatched\nfrom url\nworld\n" {
		t.Fatalf("patches applied in order: %q", notes)
	}
	text := out.String()
	for _, want := range []string{"commit=c0ffee jobs=3", "root=" + b.GetDir(), "dir=" + filepath.Join(b.GetDir(), "src"), "patch inline applied", "patch fromurl applied", "patch optional left out"} {
		if !strings.Contains(text, want) {
			t.Errorf("transcript missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "patch optional applied") || strings.Contains(text, "conditional") {
		t.Error("the patch left out and the gpu only step must not run")
	}
	if _, err := os.Stat(filepath.Join(b.GetDir(), "src", "optional.txt")); !os.IsNotExist(err) {
		t.Errorf("the patch left out touched the tree: %v", err)
	}
	if steps[len(steps)-1] != "done" || len(steps) < 5 {
		t.Errorf("progress %v", steps)
	}
	if *downloads != 1 {
		t.Fatalf("downloads %d", *downloads)
	}
	if err := e.Run(context.Background(), sel, b, &out, nil); err != nil {
		t.Fatal(err)
	}
	if *downloads != 1 {
		t.Fatal("archive cache should be reused")
	}
	// Every patch applies unless left out, a different patch set is a different build, and an unknown id is refused
	full, err := Select(rc, host, Options{})
	if err != nil {
		t.Fatal(err)
	}
	fb := full.Build()
	if err := e.Resolve(context.Background(), full, fb); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fb.GetPatches(), ",") != "inline,fromurl,optional" || fb.GetId() == b.GetId() {
		t.Fatalf("full build %v beside %s", fb, b.GetId())
	}
	if err := e.Run(context.Background(), full, fb, &out, nil); err != nil {
		t.Fatal(err)
	}
	if opted, _ := os.ReadFile(filepath.Join(fb.GetDir(), "src", "optional.txt")); string(opted) != "opted in\n" {
		t.Fatalf("optional patch not applied: %q", opted)
	}
	if _, err := Select(rc, host, Options{SkipPatches: []string{"nope"}}); !errors.Is(err, ErrSelection) {
		t.Fatalf("unknown patch: %v", err)
	}
	if got := Describe(rc, host).GetPatches(); len(got) != 3 || got[2].GetId() != "optional" {
		t.Fatalf("described patches %v", got)
	}
}

func TestEngineFailsOnStepAndMissingOutput(t *testing.T) {
	srv, _ := server(t)
	rc := fakeRecipe{
		id: "bad", runtimeID: "fake",
		source: recipes.Source{Archive: func(ref string) string { return srv.URL + "/fake-" + ref + ".tar.gz" }},
		steps: func(*recipes.Build) []recipes.Step {
			return []recipes.Step{{Name: "boom", Command: []string{"sh", "-c", "echo failing >&2; exit 3"}}}
		},
		outputs: []string{"bin"},
		binary:  "bin",
	}
	e := &Engine{Root: t.TempDir(), Fetcher: transfer.New(0, 0, 0, slog.Default())}
	// An archive needs a ref, and takes the one given
	sel, _ := Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{})
	if err := e.Resolve(context.Background(), sel, sel.Build()); err == nil {
		t.Fatal("an archive without a ref should fail to resolve")
	}
	sel, _ = Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{Ref: "2.1"})
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := e.Run(context.Background(), sel, b, &out, nil)
	if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(out.String(), "failing") {
		t.Fatalf("step failure %v %s", err, out.String())
	}
	rc.id = "noout"
	rc.steps = func(*recipes.Build) []recipes.Step { return []recipes.Step{{Name: "ok", Command: []string{"true"}}} }
	sel, _ = Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{Ref: "2.1"})
	b = sel.Build()
	e.Resolve(context.Background(), sel, b)
	if err := e.Run(context.Background(), sel, b, &out, nil); err == nil || !strings.Contains(err.Error(), "not produced") {
		t.Fatalf("missing output should fail: %v", err)
	}
	rc.id = "empty"
	rc.steps = func(*recipes.Build) []recipes.Step { return []recipes.Step{{Name: "empty"}} }
	sel, _ = Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{Ref: "2.1"})
	b = sel.Build()
	e.Resolve(context.Background(), sel, b)
	if err := e.Run(context.Background(), sel, b, &out, nil); err == nil || !strings.Contains(err.Error(), "empty command") {
		t.Fatalf("an empty command should fail: %v", err)
	}
}

func TestEngineNoSourceAndPatchURLMissing(t *testing.T) {
	rc := fakeRecipe{
		id: "nosrc", runtimeID: "fake",
		steps: func(b *recipes.Build) []recipes.Step {
			return []recipes.Step{{Command: []string{"sh", "-c", "mkdir -p " + b.Out + "/v && printf '#!/bin/sh\\necho ok\\n' > " + b.Out + "/v/tool && chmod +x " + b.Out + "/v/tool"}}}
		},
		binary: "v/tool",
	}
	e := &Engine{Root: t.TempDir(), Fetcher: transfer.New(0, 0, 0, slog.Default())}
	sel, _ := Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{})
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	if err := e.Run(context.Background(), sel, b, &bytes.Buffer{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(b.GetBinary()); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	missing := fakeRecipe{
		id: "mp", runtimeID: "fake",
		patches: []recipes.Patch{{ID: "p", URL: srv.URL + "/nope.patch"}},
		steps:   func(*recipes.Build) []recipes.Step { return []recipes.Step{{Command: []string{"true"}}} },
		binary:  "b",
	}
	sel, _ = Select(missing, &v1.HostProfile{Facts: map[string]string{}}, Options{})
	b = sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	if err := e.Run(context.Background(), sel, b, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), "patch p") {
		t.Fatalf("a patch that cannot be fetched should fail by name: %v", err)
	}
	// A build must be resolved before it runs
	if err := e.Run(context.Background(), sel, sel.Build(), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("an unresolved build should fail")
	}
}

func TestEngineGitSource(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(repo, "tool.sh"), []byte("#!/bin/sh\necho git\n"), 0o755)
	run("add", ".")
	run("commit", "-q", "-m", "one")
	run("tag", "v1")
	rc := fakeRecipe{
		id: "g", runtimeID: "fake",
		source: recipes.Source{Repo: repo},
		steps: func(*recipes.Build) []recipes.Step {
			return []recipes.Step{{Command: []string{"cp", "tool.sh", "tool"}}}
		},
		outputs: []string{"tool"},
		binary:  "tool",
	}
	e := &Engine{Root: t.TempDir()}
	sel, _ := Select(rc, &v1.HostProfile{Facts: map[string]string{}}, Options{Ref: "v1"})
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Run(context.Background(), sel, b, &out, nil); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(b.GetCommit()) != 40 {
		t.Fatalf("commit %q", b.GetCommit())
	}
}

func TestCacheNameAndLatestTag(t *testing.T) {
	if !strings.HasSuffix(cacheName("https://x/y/z.tar.gz?x=1"), ".tar.gz") || !strings.HasSuffix(cacheName("https://x/p.patch"), ".patch") || strings.Contains(cacheName("https://x/plain"), ".") {
		t.Fatal("cache names")
	}
	srv := httptest.NewServer(githubHandler([]map[string]any{{"tag_name": "d", "draft": true}, {"tag_name": "p", "prerelease": true}}))
	defer srv.Close()
	reg := githubRegistry(t, srv.URL)
	if tag, err := latestTag(context.Background(), reg, "github", "o/r"); err != nil || tag != "d" {
		t.Fatalf("fallback %q %v", tag, err)
	}
	if _, err := latestTag(context.Background(), reg, "nope", "o/r"); err == nil {
		t.Fatal("unknown source should fail")
	}
	if _, err := latestTag(context.Background(), nil, "github", "o/r"); err == nil {
		t.Fatal("no registry should fail")
	}
}

func TestCollectDereferencesExternalSymlinksAndPreservesSonames(t *testing.T) {
	rc := fakeRecipe{
		id: "symlinks", runtimeID: "fake",
		steps: func(b *recipes.Build) []recipes.Step {
			script := strings.Join([]string{
				"set -eu",
				"mkdir -p build/bin build/tools",
				"printf '#!/bin/sh\\necho server\\n' > build/bin/llama-server && chmod 755 build/bin/llama-server",
				"printf '#!/bin/sh\\necho bench\\n' > build/tools/llama-bench-real && chmod 755 build/tools/llama-bench-real",
				"printf '#!/bin/sh\\necho fit\\n' > build/tools/llama-fit-real && chmod 755 build/tools/llama-fit-real",
				// Relative out-of-parent symlink
				"ln -s ../tools/llama-bench-real build/bin/llama-bench",
				// Absolute symlink into src/build/tools
				"ln -s \"$(pwd)/build/tools/llama-fit-real\" build/bin/llama-fit-params",
				// Intra-directory soname symlink chain
				"printf 'shared-lib-bytes' > build/bin/libggml.so.0.9.4 && chmod 644 build/bin/libggml.so.0.9.4",
				"ln -s libggml.so.0.9.4 build/bin/libggml.so.0",
				"ln -s libggml.so.0 build/bin/libggml.so",
			}, "\n")
			return []recipes.Step{{Name: "build", Command: []string{"sh", "-c", script}}}
		},
		outputs: []string{"build/bin/llama-server", "build/bin/llama-bench*", "build/bin/llama-fit-param*", "build/bin/*.so*"},
		binary:  "llama-server",
	}
	e := &Engine{Root: t.TempDir()}
	sel, err := Select(rc, &v1.HostProfile{Os: "linux", Arch: "amd64", Facts: map[string]string{}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Run(context.Background(), sel, b, &out, nil); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}

	// Delete src/ completely and verify all outputs in out/ remain self-contained and runnable.
	if err := os.RemoveAll(filepath.Join(b.GetDir(), srcDir)); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(b.GetDir(), outDir)

	// Out-of-tree and absolute symlinks must have been dereferenced to regular executable files.
	for _, tc := range []struct {
		name string
		want string
	}{
		{"llama-bench", "bench"},
		{"llama-fit-params", "fit"},
	} {
		p := filepath.Join(outPath, tc.name)
		linfo, err := os.Lstat(p)
		if err != nil {
			t.Fatalf("%s missing after removing src: %v", tc.name, err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s remained a symlink instead of being dereferenced", tc.name)
		}
		if linfo.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s lost executable bits: %v", tc.name, linfo.Mode())
		}
		got, err := exec.Command(p).Output()
		if err != nil || strings.TrimSpace(string(got)) != tc.want {
			t.Fatalf("exec %s = (%q, %v), want %q", tc.name, string(got), err, tc.want)
		}
	}

	// Intra-directory relative symlinks must remain relative symlinks and resolve to the copied shared lib.
	soLink := filepath.Join(outPath, "libggml.so")
	soTarget, err := os.Readlink(soLink)
	if err != nil || soTarget != "libggml.so.0" {
		t.Fatalf("libggml.so link = (%q, %v), want libggml.so.0", soTarget, err)
	}
	so0Link := filepath.Join(outPath, "libggml.so.0")
	so0Target, err := os.Readlink(so0Link)
	if err != nil || so0Target != "libggml.so.0.9.4" {
		t.Fatalf("libggml.so.0 link = (%q, %v), want libggml.so.0.9.4", so0Target, err)
	}
	data, err := os.ReadFile(soLink)
	if err != nil || string(data) != "shared-lib-bytes" {
		t.Fatalf("reading libggml.so after removing src = (%q, %v)", string(data), err)
	}
}

func TestCollectDereferencesDirectorySymlinks(t *testing.T) {
	rc := fakeRecipe{
		id: "dir-symlinks", runtimeID: "fake",
		steps: func(b *recipes.Build) []recipes.Step {
			script := strings.Join([]string{
				"set -eu",
				"mkdir -p build/bin/uncollected-dir build/external-dir",
				"printf '#!/bin/sh\\necho ok\\n' > build/bin/llama-server && chmod 755 build/bin/llama-server",
				"printf 'sibling-plugin' > build/bin/uncollected-dir/a.txt",
				"printf 'external-plugin' > build/external-dir/b.txt",
				// Intra-directory relative symlink to a directory whose target is NOT collected by Outputs.
				"ln -s uncollected-dir build/bin/plugins",
				// Out-of-parent symlink to a directory.
				"ln -s ../external-dir build/bin/ext-plugins",
			}, "\n")
			return []recipes.Step{{Name: "build", Command: []string{"sh", "-c", script}}}
		},
		outputs: []string{"build/bin/llama-server", "build/bin/plugins", "build/bin/ext-plugins"},
		binary:  "llama-server",
	}
	e := &Engine{Root: t.TempDir()}
	sel, err := Select(rc, &v1.HostProfile{Os: "linux", Arch: "amd64", Facts: map[string]string{}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b := sel.Build()
	if err := e.Resolve(context.Background(), sel, b); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.Run(context.Background(), sel, b, &out, nil); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}

	// Delete src/ completely and verify both dereferenced directory trees remain intact in out/.
	if err := os.RemoveAll(filepath.Join(b.GetDir(), srcDir)); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(b.GetDir(), outDir)
	for _, tc := range []struct {
		rel  string
		want string
	}{
		{"plugins/a.txt", "sibling-plugin"},
		{"ext-plugins/b.txt", "external-plugin"},
	} {
		dirPath := filepath.Join(outPath, filepath.Dir(tc.rel))
		linfo, err := os.Lstat(dirPath)
		if err != nil {
			t.Fatalf("%s missing: %v", dirPath, err)
		}
		if linfo.Mode()&os.ModeSymlink != 0 || !linfo.IsDir() {
			t.Fatalf("%s expected real directory, got mode %v", dirPath, linfo.Mode())
		}
		got, err := os.ReadFile(filepath.Join(outPath, tc.rel))
		if err != nil || string(got) != tc.want {
			t.Fatalf("read %s = (%q, %v), want %q", tc.rel, string(got), err, tc.want)
		}
	}
}
