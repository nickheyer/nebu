package installs

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/build"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/recipes"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/triage"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func timestampNow() *timestamppb.Timestamp { return timestamppb.Now() }

// Test recipe building a binary that prints its version and configured greeting.
type fakeRuntime struct{ runtimes.BaseRuntime }

func (fakeRuntime) ID() string                                         { return "fake" }
func (fakeRuntime) Name() string                                       { return "Fake" }
func (fakeRuntime) Description() string                                { return "A runtime for tests" }
func (fakeRuntime) Formats() []string                                  { return []string{"gguf"} }
func (fakeRuntime) API() v1.ApiFlavor                                  { return v1.ApiFlavor_API_FLAVOR_OPENAI }
func (fakeRuntime) Kind() v1.ModelKind                                 { return v1.ModelKind_MODEL_KIND_LANGUAGE }
func (fakeRuntime) Requirements() []string                             { return nil }
func (fakeRuntime) Unmet(*v1.HostProfile) []string                     { return nil }
func (fakeRuntime) Params() []*v1.Param                                { return nil }
func (fakeRuntime) Prepares(string) bool                               { return false }
func (fakeRuntime) Prepare(runtimes.Launch) (*runtimes.Command, error) { return nil, nil }
func (fakeRuntime) PrepareTimeout() time.Duration                      { return 0 }
func (fakeRuntime) Health() runtimes.Health {
	return runtimes.Health{Path: "/health", Interval: time.Second}
}
func (fakeRuntime) StopGrace() time.Duration                              { return time.Second }
func (fakeRuntime) Policy() *estimate.Policy                              { return nil }
func (fakeRuntime) Measure([]string) []*v1.Measurement                    { return nil }
func (fakeRuntime) Triage() []triage.Set                                  { return nil }
func (fakeRuntime) Shapes(*v1.Install) []v1.Shape                         { return []v1.Shape{v1.Shape_SHAPE_SOLO} }
func (fakeRuntime) Roles(v1.Shape) []runtimes.Role                        { return nil }
func (fakeRuntime) LaunchSeat(runtimes.Launch) (*runtimes.Command, error) { return nil, nil }
func (fakeRuntime) Transport([]string) string                             { return "" }
func (fakeRuntime) Metrics() *v1.MetricNames                              { return nil }
func (fakeRuntime) MetricsPort(_ map[string]string, port int) int         { return port }
func (fakeRuntime) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}
func (fakeRuntime) GRPCPort(map[string]string, int) int                 { return 0 }
func (fakeRuntime) PortSpan(runtimes.Launch) int                        { return 1 }
func (fakeRuntime) Ranks(map[string]string) int                         { return 1 }
func (fakeRuntime) ExpertParallel(map[string]string) int                { return 1 }
func (fakeRuntime) Capacity(map[string]string) uint32                   { return 1 }
func (fakeRuntime) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }
func (fakeRuntime) Adapters(string, map[string]string) runtimes.AdapterClient {
	return nil
}
func (fakeRuntime) Sleeper(string, map[string]string) runtimes.SleepClient { return nil }
func (fakeRuntime) Inventory(runtimes.Launch, map[string]string) (*v1.RuntimeInventory, error) {
	return &v1.RuntimeInventory{Accelerator: "cpu", Modalities: []string{"text"}, ThroughputClass: "host"}, nil
}
func (fakeRuntime) PortRule() triage.Rule {
	return triage.Rule{ID: "port-in-use", Summary: "port taken", Hint: "reserve another port", Match: func(line string) (map[string]string, bool) {
		return nil, strings.Contains(line, "address already in use")
	}}
}

func (fakeRuntime) Methods() []runtimes.Method {
	return []runtimes.Method{{ID: "source", Description: "Build from source", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "fake"}}
}

func (fakeRuntime) Launch(in runtimes.Launch) (*runtimes.Command, error) {
	return &runtimes.Command{Command: in.Install.Path}, nil
}

func (fakeRuntime) Probes() []runtimes.Probe {
	return []runtimes.Probe{{Key: "version", Args: []string{"--version"}, Parse: func(out string) (string, bool) {
		_, rest, ok := strings.Cut(out, "fake version ")
		if !ok {
			return "", false
		}
		if f := strings.Fields(rest); len(f) > 0 {
			return f[0], true
		}
		return "", false
	}}}
}

// Source-free recipe that installs a shell script.
type fakeRecipe struct{}

func (fakeRecipe) ID() string             { return "fake" }
func (fakeRecipe) RuntimeID() string      { return "fake" }
func (fakeRecipe) Description() string    { return "Writes a script" }
func (fakeRecipe) Source() recipes.Source { return recipes.Source{} }
func (fakeRecipe) Tools() []string        { return []string{"sh"} }
func (fakeRecipe) Facts() []string        { return nil }
func (fakeRecipe) Vars() []recipes.Var {
	return []recipes.Var{{Name: "greeting", Label: "Greeting", Default: "hello", Description: "The word the script prints"}}
}
func (fakeRecipe) Variants() []recipes.Variant { return nil }
func (fakeRecipe) Sandbox() recipes.Sandbox {
	return recipes.Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST}
}
func (fakeRecipe) Outputs() []string      { return nil }
func (fakeRecipe) Binary() string         { return "fakebin" }
func (fakeRecipe) Timeout() time.Duration { return time.Minute }
func (fakeRecipe) Patches() []recipes.Patch {
	return []recipes.Patch{{ID: "motd", Description: "Adds a message file", Content: []byte("--- /dev/null\n+++ b/motd.txt\n@@ -0,0 +1 @@\n+hi\n")}}
}

func (fakeRecipe) Steps(b *recipes.Build) []recipes.Step {
	script := "#!/bin/sh\necho fake version 4.5.6 " + b.Vars["greeting"] + "\n"
	return []recipes.Step{{Command: []string{"sh", "-c", "printf '%s' \"$1\" > " + b.Out + "/fakebin && chmod +x " + b.Out + "/fakebin", "sh", script}}}
}

// Test recipe using a nonexistent container CLI to report an unmet dependency.
type cliLessRecipe struct{ fakeRecipe }

func (cliLessRecipe) ID() string { return "clifree" }
func (cliLessRecipe) Sandbox() recipes.Sandbox {
	return recipes.Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"definitely-missing-cli-xyz"}}
}

// Test recipe with repository releases for source ref selection.
type releasedRecipe struct{ fakeRecipe }

func (releasedRecipe) ID() string { return "released" }
func (releasedRecipe) Source() recipes.Source {
	return recipes.Source{Releases: "o/r", Archive: func(ref string) string { return "https://example.com/" + ref + ".tar.gz" }}
}

func fieldNamed(fields []*v1.ConfigField, name string) *v1.ConfigField {
	for _, f := range fields {
		if f.GetName() == name {
			return f
		}
	}
	return nil
}

func TestBuildFieldsDescribeSandboxAndRef(t *testing.T) {
	profile := &v1.HostProfile{Os: "linux", Arch: "amd64"}
	defaults := &v1.Builds{}
	sel, err := build.Select(cliLessRecipe{}, profile, build.Options{Defaults: defaults})
	if err != nil {
		t.Fatal(err)
	}
	fields := buildFields(cliLessRecipe{}, sel, profile, defaults)
	sandbox := fieldNamed(fields, "sandbox")
	if sandbox.GetChoiceLabels()["oci"] != "Container" || sandbox.GetChoiceLabels()["host"] != "Host toolchain" {
		t.Fatalf("sandbox choices need words: %v", sandbox.GetChoiceLabels())
	}
	if !strings.Contains(sandbox.GetChoiceUnmet()["oci"], "definitely-missing-cli-xyz") || sandbox.GetChoiceUnmet()["host"] != "" {
		t.Fatalf("a container needs a cli the host lacks: %v", sandbox.GetChoiceUnmet())
	}
	if fieldNamed(fields, "ref") != nil {
		t.Fatal("a recipe without a source takes no ref")
	}
	if image := fieldNamed(fields, "image"); image.GetPlaceholder() == "" || image.GetRequired() {
		t.Fatalf("the image shows its shape and is required only under a container: %v", image)
	}
	if greeting := fieldNamed(fields, "var.greeting"); greeting.GetDefault() != "hello" || greeting.GetDescription() == "" {
		t.Fatalf("recipe variables carry their default and description: %v", greeting)
	}

	sel, err = build.Select(releasedRecipe{}, profile, build.Options{Defaults: defaults})
	if err != nil {
		t.Fatal(err)
	}
	ref := fieldNamed(buildFields(releasedRecipe{}, sel, profile, defaults), "ref")
	if ref == nil || ref.GetDefault() != "" || ref.GetPlaceholder() != "" || ref.GetRevisionSource() != recipes.ReleaseSource || ref.GetRevisionRepo() != "o/r" || !strings.Contains(ref.GetDescription(), "github.com/o/r") {
		t.Fatalf("a released source takes a ref, the newest release listed at the release source when empty: %v", ref)
	}
}

func buildManager(t *testing.T) *Manager {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	rts, err := runtimes.New([]runtimes.Runtime{fakeRuntime{}})
	if err != nil {
		t.Fatal(err)
	}
	book, err := build.New([]recipes.Recipe{fakeRecipe{}})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	root := t.TempDir()
	return &Manager{
		DB:       store,
		Runtimes: rts,
		Recipes:  book,
		Engine:   &build.Engine{Root: root, Log: log},
		Defaults: &v1.Builds{},
		Host:     host.New(nil, nil, time.Minute),
		Tasks:    tasks.New(context.Background(), log, store, nil),
		Events:   events.New(),
		Log:      log,
	}
}

func TestBuildCacheAndRemove(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	recipes, err := m.ListRecipes(ctx, "")
	if err != nil || len(recipes) != 1 || recipes[0].GetVariant() != build.DefaultVariant || len(recipes[0].GetUnmet()) != 0 {
		t.Fatalf("recipes %v %v", recipes, err)
	}
	b, task, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake", Vars: map[string]string{"greeting": "world"}})
	if err != nil {
		t.Fatal(err)
	}
	final, err := m.Tasks.Wait(ctx, task.GetId())
	if err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("build task %v %v", final, err)
	}
	done, err := m.GetBuild(ctx, b.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if done.GetState() != v1.BuildState_BUILD_STATE_SUCCEEDED || done.GetInstallId() == "" || done.GetVars()["greeting"] != "world" {
		t.Fatalf("finished build %v", done)
	}
	in, err := m.Get(ctx, done.GetInstallId())
	if err != nil {
		t.Fatal(err)
	}
	if in.GetKind() != v1.InstallKind_INSTALL_KIND_BUILT || in.GetBuildId() != b.GetId() || in.GetFacts()["version"] != "4.5.6" || in.GetFacts()["variant"] != build.DefaultVariant {
		t.Fatalf("install %v", in)
	}
	again, task2, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake", Vars: map[string]string{"greeting": "world"}})
	if err != nil {
		t.Fatal(err)
	}
	if again.GetId() != b.GetId() || task2.GetLabels()["cached"] != "true" {
		t.Fatalf("second build should hit the cache: %v %v", again, task2)
	}
	m.Tasks.Wait(ctx, task2.GetId())
	other, _, err := m.Build(ctx, &v1.BuildRequest{RecipeId: "fake", Vars: map[string]string{"greeting": "moon"}})
	if err != nil {
		t.Fatal(err)
	}
	if other.GetId() == b.GetId() {
		t.Fatal("different vars should be a different build")
	}
	m.Tasks.Wait(ctx, other.GetTaskId())
	forced, _, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake", Vars: map[string]string{"greeting": "world"}, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	m.Tasks.Wait(ctx, forced.GetTaskId())
	if forced.GetId() != b.GetId() {
		t.Fatal("force keeps the id")
	}
	removed, err := m.RemoveBuild(ctx, b.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(removed.GetDir()); !os.IsNotExist(err) {
		t.Fatal("build dir should be gone")
	}
	if _, err := m.Get(ctx, removed.GetInstallId()); err == nil {
		t.Fatal("install should be gone with the build")
	}
	if _, err := m.GetBuild(ctx, b.GetId()); err == nil {
		t.Fatal("build row should be gone")
	}
	if _, _, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "nope"}); err == nil {
		t.Fatal("unknown runtime should fail")
	}
	if _, _, err := m.Build(ctx, &v1.BuildRequest{RecipeId: "fake", RuntimeId: "other"}); err == nil {
		t.Fatal("recipe runtime mismatch should fail")
	}
	if _, _, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake", Variant: "nope"}); err == nil {
		t.Fatal("unknown variant should fail")
	}
}

func TestInstallByMethod(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	rt, _ := m.Runtimes.Get("fake")
	profile, _ := m.Host.Profile(ctx, false)
	options, err := m.Options(ctx, rt, profile)
	if err != nil || len(options) != 1 || options[0].GetMethod().GetId() != "source" || options[0].GetRecipe().GetVariant() != build.DefaultVariant {
		t.Fatalf("options %v %v", options, err)
	}
	var names []string
	for _, f := range options[0].GetFields() {
		names = append(names, f.GetName())
	}
	if want := []string{"sandbox", "image", "force", "var.greeting", "patch.motd"}; strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("fields %v", names)
	}
	if _, err := m.Install(ctx, "fake", "source", map[string]string{"nope": "1"}); err == nil {
		t.Fatal("an unknown setting should be refused")
	}
	if _, err := m.Install(ctx, "fake", "source", map[string]string{"sandbox": "cloud"}); err == nil {
		t.Fatal("an unknown sandbox should be refused")
	}
	if _, err := m.Install(ctx, "fake", "nope", nil); err == nil {
		t.Fatal("unknown method should fail")
	}
	if _, err := m.Install(ctx, "fake", "source", map[string]string{"patch.nope": "false"}); err == nil {
		t.Fatal("a patch the recipe lacks should be refused")
	}
	if _, err := m.Install(ctx, "fake", "source", map[string]string{"patch.motd": "maybe"}); err == nil {
		t.Fatal("a patch toggle that is no boolean should be refused")
	}
	task, err := m.Install(ctx, "fake", "source", map[string]string{"var.greeting": "moon", "patch.motd": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if task.GetLabels()["method"] != "source" {
		t.Fatalf("labels %v", task.GetLabels())
	}
	again, err := m.Install(ctx, "fake", "source", map[string]string{"patch.motd": "false", "var.greeting": "moon"})
	if err != nil || again.GetId() != task.GetId() {
		t.Fatalf("asking for the same install again should return the running task: %v %v", again, err)
	}
	final, err := m.Tasks.Wait(ctx, task.GetId())
	if err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("install task %v %v", final, err)
	}
	list, _ := m.List(ctx, "fake")
	if len(list) != 1 || list[0].GetKind() != v1.InstallKind_INSTALL_KIND_BUILT {
		t.Fatalf("installs %v", list)
	}
	builds, _ := m.ListBuilds(ctx, "fake")
	if len(builds) != 1 || builds[0].GetVars()["greeting"] != "moon" || builds[0].GetTaskId() != task.GetId() || len(builds[0].GetPatches()) != 0 {
		t.Fatalf("the install's build should carry its var and task and leave the patch out: %v", builds)
	}
	patched, _, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake", Vars: map[string]string{"greeting": "moon"}})
	if err != nil || patched.GetId() == builds[0].GetId() || strings.Join(patched.GetPatches(), ",") != "motd" {
		t.Fatalf("a build with every patch is a build of its own: %v %v", patched, err)
	}
	if final, err := m.Tasks.Wait(ctx, patched.GetTaskId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("patched build task %v %v", final, err)
	}
}

func TestRemoveInstallDropsBuild(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	b, task, _ := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake"})
	m.Tasks.Wait(ctx, task.GetId())
	done, _ := m.GetBuild(ctx, b.GetId())
	if _, err := m.Remove(ctx, done.GetInstallId()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.GetBuild(ctx, b.GetId()); err == nil {
		t.Fatal("removing the install should drop the build")
	}
	if _, err := os.Stat(done.GetDir()); !os.IsNotExist(err) {
		t.Fatal("build dir should be gone")
	}
}

func TestRecoverBuilds(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	m.DB.PutBuild(ctx, &v1.Build{Id: "stuck", RecipeId: "fake", RuntimeId: "fake", Variant: "default", State: v1.BuildState_BUILD_STATE_RUNNING, CreatedAt: timestampNow()})
	if err := m.RecoverBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	b, _ := m.GetBuild(ctx, "stuck")
	if b.GetState() != v1.BuildState_BUILD_STATE_FAILED || b.GetError() != db.RestartNote {
		t.Fatalf("recovered %v", b)
	}
}

// A preview answers what a request would run and builds nothing, and a build made from a request of its own keeps it
func TestPreviewAndBuildOfARequestsOwnSteps(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	preview, err := m.Preview(ctx, &v1.BuildRequest{RuntimeId: "fake", Vars: map[string]string{"greeting": "sun"}})
	if err != nil {
		t.Fatal(err)
	}
	if steps := preview.GetSteps(); len(steps) != 1 || !strings.Contains(strings.Join(steps[0].GetCommand(), " "), "{{.Out}}/fakebin") || !strings.Contains(strings.Join(steps[0].GetCommand(), " "), "sun") {
		t.Fatalf("previewed steps %v", steps)
	}
	if preview.GetBinary() != "fakebin" || preview.GetTimeoutMs() != 60_000 || preview.GetBuild().GetId() == "" || preview.GetBuild().GetState() != v1.BuildState_BUILD_STATE_UNSPECIFIED {
		t.Fatalf("preview %v", preview)
	}
	if builds, _ := m.ListBuilds(ctx, ""); len(builds) != 0 {
		t.Fatalf("a preview builds nothing: %v", builds)
	}
	req := &v1.BuildRequest{
		RuntimeId: "fake",
		Steps:     []*v1.BuildStep{{Name: "write", Script: `printf '#!/bin/sh\necho fake version 9.9.9 %s\n' "{{.Vars.greeting}} $WORD" > {{.Out}}/tool && chmod +x {{.Out}}/tool`}},
		Env:       map[string]string{"WORD": "there"},
		Binary:    "tool",
		TimeoutMs: 30_000,
	}
	if again, err := m.Preview(ctx, req); err != nil || again.GetBinary() != "tool" || again.GetTimeoutMs() != 30_000 || again.GetSteps()[0].GetScript() != req.GetSteps()[0].GetScript() {
		t.Fatalf("a request's own steps preview as given: %v %v", again, err)
	}
	b, task, err := m.Build(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if b.GetId() == preview.GetBuild().GetId() {
		t.Fatal("other steps should be another build")
	}
	if final, err := m.Tasks.Wait(ctx, task.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("build task %v %v", final, err)
	}
	done, err := m.GetBuild(ctx, b.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if kept := done.GetRequest(); kept.GetBinary() != "tool" || kept.GetEnv()["WORD"] != "there" || len(kept.GetSteps()) != 1 || kept.GetSteps()[0].GetName() != "write" || kept.GetTimeoutMs() != 30_000 {
		t.Fatalf("the build keeps the request it was made from: %v", kept)
	}
	in, err := m.Get(ctx, done.GetInstallId())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(in.GetPath(), filepath.Join("out", "tool")) || in.GetFacts()["version"] != "9.9.9" {
		t.Fatalf("install %v", in)
	}
	if out, _ := exec.Command(in.GetPath()).Output(); strings.TrimSpace(string(out)) != "fake version 9.9.9 hello there" {
		t.Fatalf("the binary the request's steps wrote prints %q", out)
	}
	// The build already made is the one a preview of the same request answers
	if made, err := m.Preview(ctx, req); err != nil || made.GetBuild().GetState() != v1.BuildState_BUILD_STATE_SUCCEEDED || made.GetBuild().GetInstallId() != in.GetId() {
		t.Fatalf("preview of a build already made %v %v", made, err)
	}
	if _, err := m.Preview(ctx, &v1.BuildRequest{RuntimeId: "fake", Steps: []*v1.BuildStep{{Name: "both", Script: "true", Command: []string{"true"}}}}); err == nil {
		t.Fatal("a step that is a command and a script should be refused")
	}
}

// Installs of one runtime that differ run each as its own task
func TestDifferentInstallsOfARuntimeRunSideBySide(t *testing.T) {
	m := buildManager(t)
	ctx := context.Background()
	one, err := m.Install(ctx, "fake", "source", map[string]string{"var.greeting": "one"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := m.Install(ctx, "fake", "source", map[string]string{"var.greeting": "two"})
	if err != nil || two.GetId() == one.GetId() {
		t.Fatalf("an install with other settings is a task of its own: %v %v", two, err)
	}
	for _, task := range []*v1.Task{one, two} {
		if final, err := m.Tasks.Wait(ctx, task.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
			t.Fatalf("install task %v %v", final, err)
		}
	}
	if list, _ := m.List(ctx, "fake"); len(list) != 2 {
		t.Fatalf("installs %v", list)
	}
}

func TestSanitizeBuildAndPreviewAndLogMode(t *testing.T) {
	const (
		envSecret   = "hf_BuildSecretToken1234567890"
		stepSecret  = "step-api-key-secret"
		repoPass    = "git-repo-secret"
		patchToken  = "patch-url-secret"
		scriptToken = "BSAScriptSecret12345678901234"
	)
	raw := &v1.Build{
		Id:    "b1",
		Error: "failed with " + scriptToken,
		Vars:  map[string]string{"API_KEY": envSecret, "greeting": "hi"},
		Request: &v1.BuildRequest{
			Repo: "https://user:" + repoPass + "@git.example.com/org/repo.git",
			Env:  map[string]string{"HF_TOKEN": envSecret, "CC": "gcc"},
			Vars: map[string]string{"TOKEN": envSecret, "greeting": "hi"},
			Steps: []*v1.BuildStep{{
				Name:    "compile",
				Env:     map[string]string{"AUTH_TOKEN": stepSecret, "JOBS": "4"},
				Command: []string{"make", "--api-key", stepSecret},
				Script:  "curl -H 'Authorization: Bearer " + scriptToken + "' https://example.com",
			}},
			Patches: []*v1.Patch{{Id: "p1", Url: "https://example.com/p.diff?token=" + patchToken}},
		},
	}

	got := SanitizeBuild(raw)
	if got.GetVars()["API_KEY"] != "[REDACTED]" || got.GetVars()["greeting"] != "hi" {
		t.Fatalf("Build.Vars = %v", got.GetVars())
	}
	if strings.Contains(got.GetError(), scriptToken) {
		t.Fatalf("Build.Error leaked secret: %q", got.GetError())
	}
	req := got.GetRequest()
	if req.GetEnv()["HF_TOKEN"] != "[REDACTED]" || req.GetEnv()["CC"] != "gcc" {
		t.Fatalf("Request.Env = %v", req.GetEnv())
	}
	if strings.Contains(req.GetRepo(), repoPass) {
		t.Fatalf("Request.Repo leaked secret: %q", req.GetRepo())
	}
	st := req.GetSteps()[0]
	if st.GetEnv()["AUTH_TOKEN"] != "[REDACTED]" || st.GetEnv()["JOBS"] != "4" {
		t.Fatalf("Step.Env = %v", st.GetEnv())
	}
	if strings.Contains(strings.Join(st.GetCommand(), " "), stepSecret) {
		t.Fatalf("Step.Command leaked secret: %v", st.GetCommand())
	}
	if strings.Contains(st.GetScript(), scriptToken) {
		t.Fatalf("Step.Script leaked secret: %q", st.GetScript())
	}
	if strings.Contains(req.GetPatches()[0].GetUrl(), patchToken) {
		t.Fatalf("Patch.Url leaked secret: %q", req.GetPatches()[0].GetUrl())
	}

	prev := SanitizePreviewBuild(&v1.PreviewBuildResponse{
		Build:  raw,
		Steps:  raw.GetRequest().GetSteps(),
		Source: "https://user:" + repoPass + "@git.example.com/org/repo.git",
	})
	if strings.Contains(prev.GetSource(), repoPass) || prev.GetSteps()[0].GetEnv()["AUTH_TOKEN"] != "[REDACTED]" {
		t.Fatalf("SanitizePreviewBuild leaked secret: %+v", prev)
	}

	// Verify build.log is written with 0600 permissions.
	m := buildManager(t)
	ctx := context.Background()
	b, task, err := m.Build(ctx, &v1.BuildRequest{RuntimeId: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if final, err := m.Tasks.Wait(ctx, task.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("build task %v %v", final, err)
	}
	info, err := os.Stat(filepath.Join(b.GetDir(), buildLog))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("build.log mode = %#o, want 0600", mode)
	}
}

type optInRecipe struct{ fakeRecipe }

func (optInRecipe) ID() string { return "optin" }
func (optInRecipe) Patches() []recipes.Patch {
	return []recipes.Patch{
		{ID: "motd", Description: "Default patch", Content: []byte("--- /dev/null\n+++ b/motd.txt\n@@ -0,0 +1 @@\n+hi\n")},
		{ID: "extra", Description: "Opt-in patch", OptIn: true, Content: []byte("--- /dev/null\n+++ b/extra.txt\n@@ -0,0 +1 @@\n+extra\n")},
	}
}

type optInRuntime struct{ fakeRuntime }

func (optInRuntime) Methods() []runtimes.Method {
	return []runtimes.Method{{ID: "source", Description: "Build from source", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "optin"}}
}

func TestOptInPatchFieldAndPlan(t *testing.T) {
	m := buildManager(t)
	rts, err := runtimes.New([]runtimes.Runtime{optInRuntime{}})
	if err != nil {
		t.Fatal(err)
	}
	book, err := build.New([]recipes.Recipe{optInRecipe{}})
	if err != nil {
		t.Fatal(err)
	}
	m.Runtimes = rts
	m.Recipes = book

	ctx := context.Background()
	rt, _ := m.Runtimes.Get("fake")
	profile, _ := m.Host.Profile(ctx, false)
	opts, err := m.Options(ctx, rt, profile)
	if err != nil {
		t.Fatal(err)
	}
	motd := fieldNamed(opts[0].GetFields(), "patch.motd")
	extra := fieldNamed(opts[0].GetFields(), "patch.extra")
	if motd == nil || motd.GetDefault() != "true" {
		t.Fatalf("default patch field = %v, want default true", motd)
	}
	if extra == nil || extra.GetDefault() != "false" {
		t.Fatalf("opt-in patch field = %v, want default false", extra)
	}

	pDefault, err := m.plan(ctx, rt, profile, "source", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(pDefault.build.GetPatches()) != 0 || len(pDefault.build.GetSkipPatches()) != 0 {
		t.Fatalf("default plan patches=%v skip=%v, want empty", pDefault.build.GetPatches(), pDefault.build.GetSkipPatches())
	}

	pOn, err := m.plan(ctx, rt, profile, "source", map[string]string{"patch.extra": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pOn.build.GetPatches()) != 1 || pOn.build.GetPatches()[0].GetId() != "extra" || len(pOn.build.GetSkipPatches()) != 0 {
		t.Fatalf("opt-in enabled plan patches=%v skip=%v", pOn.build.GetPatches(), pOn.build.GetSkipPatches())
	}
	selOn, bOn, err := m.resolveBuild(ctx, pOn.build)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(selOn.Patches, ","); got != "motd,extra" || strings.Join(bOn.GetPatches(), ",") != "motd,extra" {
		t.Fatalf("resolved patches with opt-in on = sel:%v build:%v", selOn.Patches, bOn.GetPatches())
	}

	pOff, err := m.plan(ctx, rt, profile, "source", map[string]string{"patch.extra": "false", "patch.motd": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if len(pOff.build.GetPatches()) != 0 || strings.Join(pOff.build.GetSkipPatches(), ",") != "motd" {
		t.Fatalf("disabled plan patches=%v skip=%v", pOff.build.GetPatches(), pOff.build.GetSkipPatches())
	}
	selOff, _, err := m.resolveBuild(ctx, pOff.build)
	if err != nil {
		t.Fatal(err)
	}
	if len(selOff.Patches) != 0 {
		t.Fatalf("resolved patches with both off = %v, want empty", selOff.Patches)
	}
}

type llamaFakeRuntime struct{ fakeRuntime }

func (llamaFakeRuntime) ID() string { return "llamacpp" }
func (llamaFakeRuntime) Methods() []runtimes.Method {
	return []runtimes.Method{{ID: "source", Description: "Build from source", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "llama-fake"}}
}

type llamaFakeRecipe struct{ fakeRecipe }

func (llamaFakeRecipe) ID() string        { return "llama-fake" }
func (llamaFakeRecipe) RuntimeID() string { return "llamacpp" }
func (llamaFakeRecipe) Vars() []recipes.Var {
	return []recipes.Var{
		{Name: "greeting", Default: "hello"},
		{Name: "portable", Default: "false", Choices: []string{"false", "true"}},
	}
}
func (llamaFakeRecipe) Patches() []recipes.Patch { return nil }

func TestVerifyBuildISAAndCompat(t *testing.T) {
	newMgr := func(t *testing.T, fn func(context.Context, string, string, bool) (*build.ISAReport, error)) *Manager {
		t.Helper()
		m := buildManager(t)
		rts, err := runtimes.New([]runtimes.Runtime{llamaFakeRuntime{}})
		if err != nil {
			t.Fatal(err)
		}
		book, err := build.New([]recipes.Recipe{llamaFakeRecipe{}})
		if err != nil {
			t.Fatal(err)
		}
		m.Runtimes = rts
		m.Recipes = book
		m.verifyISA = fn
		return m
	}

	violationReport := &build.ISAReport{
		Checked: 1,
		Violations: map[string][]build.ISAViolation{
			"llama-server": {
				{Category: "AVX512-ZMM", Function: "ggml_vec_dot", Line: "100: vfmadd231ps %zmm0,%zmm1,%zmm2"},
				{Category: "GFNI", Function: "ggml_gfni", Line: "120: vgf2p8affineqb $0,%ymm0,%ymm1,%ymm2"},
			},
		},
	}

	ctx := context.Background()

	// Clean scan records "portable".
	mClean := newMgr(t, func(_ context.Context, _ string, _ string, requireGGMLCPU bool) (*build.ISAReport, error) {
		if requireGGMLCPU {
			t.Fatal("expected requireGGMLCPU=false")
		}
		return &build.ISAReport{Checked: 1, Violations: map[string][]build.ISAViolation{}}, nil
	})
	bClean, taskClean, err := mClean.Build(ctx, &v1.BuildRequest{RuntimeId: "llamacpp", Vars: map[string]string{"greeting": "clean"}})
	if err != nil {
		t.Fatal(err)
	}
	if final, err := mClean.Tasks.Wait(ctx, taskClean.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("clean build failed: %v %v", final, err)
	}
	doneClean, _ := mClean.GetBuild(ctx, bClean.GetId())
	inClean, _ := mClean.Get(ctx, doneClean.GetInstallId())
	if got := inClean.GetFacts()["isa_flags"]; got != "portable" {
		t.Fatalf("clean isa_flags = %q, want portable", got)
	}

	// Non-portable build with violations succeeds, logs required flags, and records isa_flags.
	mNative := newMgr(t, func(context.Context, string, string, bool) (*build.ISAReport, error) {
		return violationReport, nil
	})
	bNative, taskNative, err := mNative.Build(ctx, &v1.BuildRequest{RuntimeId: "llamacpp", Vars: map[string]string{"portable": "false"}})
	if err != nil {
		t.Fatal(err)
	}
	if final, err := mNative.Tasks.Wait(ctx, taskNative.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("native build failed: %v %v", final, err)
	}
	_, nativeLogs, _ := mNative.Tasks.Get(taskNative.GetId())
	if !strings.Contains(strings.Join(nativeLogs, "\n"), "isa: binary requires CPU flags avx512f,gfni") {
		t.Fatalf("expected isa log line, got %v", nativeLogs)
	}
	doneNative, _ := mNative.GetBuild(ctx, bNative.GetId())
	inNative, _ := mNative.Get(ctx, doneNative.GetInstallId())
	if got := inNative.GetFacts()["isa_flags"]; got != "avx512f,gfni" {
		t.Fatalf("native isa_flags = %q, want avx512f,gfni", got)
	}

	// Portable build with violations fails loudly naming category, function, and instruction.
	mPort := newMgr(t, func(context.Context, string, string, bool) (*build.ISAReport, error) {
		return violationReport, nil
	})
	_, taskPort, err := mPort.Build(ctx, &v1.BuildRequest{RuntimeId: "llamacpp", Vars: map[string]string{"portable": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	finalPort, err := mPort.Tasks.Wait(ctx, taskPort.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if finalPort.GetState() != v1.TaskState_TASK_STATE_FAILED {
		t.Fatalf("portable build with violations should fail, got %v", finalPort.GetState())
	}
	for _, want := range []string{"llama-server", "ggml_vec_dot", "AVX512-ZMM", "vfmadd231ps", "avx512f,gfni"} {
		if !strings.Contains(finalPort.GetError(), want) {
			t.Fatalf("portable error %q missing %q", finalPort.GetError(), want)
		}
	}

	// Missing objdump skips non-fatally and logs why.
	mSkip := newMgr(t, func(context.Context, string, string, bool) (*build.ISAReport, error) {
		return nil, exec.ErrNotFound
	})
	bSkip, taskSkip, err := mSkip.Build(ctx, &v1.BuildRequest{RuntimeId: "llamacpp", Vars: map[string]string{"portable": "true"}})
	if err != nil {
		t.Fatal(err)
	}
	if final, err := mSkip.Tasks.Wait(ctx, taskSkip.GetId()); err != nil || final.GetState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("missing objdump should not fail build: %v %v", final, err)
	}
	_, skipLogs, _ := mSkip.Tasks.Get(taskSkip.GetId())
	if !strings.Contains(strings.Join(skipLogs, "\n"), "isa check skipped:") {
		t.Fatalf("expected isa check skipped log, got %v", skipLogs)
	}
	doneSkip, _ := mSkip.GetBuild(ctx, bSkip.GetId())
	inSkip, _ := mSkip.Get(ctx, doneSkip.GetInstallId())
	if _, ok := inSkip.GetFacts()["isa_flags"]; ok {
		t.Fatalf("skipped scan should not record isa_flags, got %v", inSkip.GetFacts())
	}

	// CheckISACompat checks CPU flags only when non-portable llamacpp isa_flags and host flags exist.
	compatHost := &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 fma avx512f gfni"}}}}
	incompatHost := &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 fma"}}}}
	unprobedHost := &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU}}}
	if err := CheckISACompat(inNative, compatHost); err != nil {
		t.Fatalf("compatible host rejected: %v", err)
	}
	if err := CheckISACompat(inNative, unprobedHost); err != nil {
		t.Fatalf("unprobed host rejected: %v", err)
	}
	if err := CheckISACompat(inClean, incompatHost); err != nil {
		t.Fatalf("portable install rejected: %v", err)
	}
	if err := CheckISACompat(inNative, incompatHost); err == nil || !strings.Contains(err.Error(), "avx512f") || !strings.Contains(err.Error(), "gfni") {
		t.Fatalf("incompatible host error = %v, want avx512f and gfni", err)
	}
}
