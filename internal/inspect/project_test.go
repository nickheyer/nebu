package inspect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

const mib = 1 << 20

// A stored copy of the fixture model, an install whose fit tool is a file of this test, and a
// runner standing in for the tool: sized answers a sizing command with the rows it would print
func projecting(t *testing.T, sized func(args []string) (string, error)) (*Inspector, *v1.StoredModel, *v1.Descriptor, *v1.HostProfile, *[][]string) {
	t.Helper()
	i := inspector(t)
	dir := t.TempDir()
	weights := filepath.Join(dir, "tiny-Q4_K_M.gguf")
	tool := filepath.Join(dir, "llama-fit-params")
	if err := os.WriteFile(weights, ggufFixture(), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tool, []byte("tool"), 0o755); err != nil {
		t.Fatal(err)
	}
	resp, err := i.Inspect(context.Background(), &v1.InspectRequest{SourceId: "disk", Repo: "org/model"})
	if err != nil || len(resp.GetDescriptors()) != 1 {
		t.Fatalf("%v %v", resp.GetDescriptors(), err)
	}
	d := resp.GetDescriptors()[0]
	self := &v1.StoredModel{SourceId: "disk", Repo: "org/model", Group: "Q4_K_M", FormatId: "gguf", Path: dir, Descriptor_: d,
		Artifacts: []*v1.StoredArtifact{{Artifact: &v1.Artifact{Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS}, Path: weights}}}
	i.Install = func(context.Context, string, string) (*v1.Install, error) {
		return &v1.Install{Id: "in", RuntimeId: "llamacpp", Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{"fit_params": tool}}, nil
	}
	var asked [][]string
	i.Run = func(_ context.Context, cmd *runtimes.Command) (string, error) {
		if len(cmd.Args) == 1 && cmd.Args[0] == "--help" {
			return "--model --ctx-size --batch-size --ubatch-size --cache-type-k --cache-type-v --swa-full --flash-attn --device --parallel --fit --fit-print", nil
		}
		asked = append(asked, cmd.Args)
		return sized(cmd.Args)
	}
	profile, err := i.Host.Profile(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return i, self, d, profile, &asked
}

// The value a command gives one of its flags
func flagOf(args []string, flag string) string {
	for n, a := range args {
		if a == flag && n+1 < len(args) {
			return args[n+1]
		}
	}
	return ""
}

// A plan of a stored model on an install that carries the fit tool holds the cache and compute
// buffers the tool prints for the values the plan resolved, and asks the tool once for the same launch
func TestPlanHoldsWhatTheRuntimeSizes(t *testing.T) {
	i, self, d, profile, asked := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	rt, _ := i.Runtimes.Get("llamacpp")
	ctx := context.Background()
	formula, _, err := i.Plan(ctx, rt, d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", nil, nil)
	if err != nil || formula.GetProjected() || formula.GetCacheBytes() != 4096*128*2 {
		t.Fatalf("a model not stored here keeps the formulas: %+v %v", formula, err)
	}
	plan, _, err := i.PlanOn(ctx, rt, "in", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.GetProjected() || plan.GetCacheBytes() != 3*mib || plan.GetComputeBytes() != 100*mib || plan.GetOverheadBytes() != (384+100)*mib || plan.GetParams()["n_ctx"] != "4096" {
		t.Fatalf("cache %d compute %d overhead %d projected %v params %v", plan.GetCacheBytes(), plan.GetComputeBytes(), plan.GetOverheadBytes(), plan.GetProjected(), plan.GetParams())
	}
	if len(*asked) != 1 || flagOf((*asked)[0], "--ctx-size") != "4096" || flagOf((*asked)[0], "--model") == "" || flagOf((*asked)[0], "--device") != "none" || flagOf((*asked)[0], "--fit-print") != "on" {
		t.Fatalf("asked %v", *asked)
	}
	if _, _, err := i.PlanOn(ctx, rt, "in", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil); err != nil || len(*asked) != 1 {
		t.Fatalf("the same launch is sized once: %d %v", len(*asked), err)
	}
	// With the fit off the tool still sizes the launch; only a tool failure or missing tool keeps the formulas
	off, _, err := i.PlanOn(ctx, rt, "in", d, profile, map[string]string{"fit": "off", "n_ctx": "4096"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !off.GetProjected() || off.GetCacheBytes() != 3*mib {
		t.Fatalf("fit off should still project: %+v %v", off, err)
	}
	failures := 0
	i.Run = func(_ context.Context, cmd *runtimes.Command) (string, error) {
		failures++
		return "", errors.New("exit status 1: failed to load model")
	}
	for range 2 {
		failed, _, err := i.PlanOn(ctx, rt, "in", d, profile, map[string]string{"n_ctx": "2048"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
		if err != nil || failed.GetProjected() || failed.GetCacheBytes() != 2048*128*2 {
			t.Fatalf("a failed tool leaves the formulas' plan: %+v %v", failed, err)
		}
	}
	if failures != 1 {
		t.Fatalf("a launch the tool cannot size is asked of it once, asked %d times", failures)
	}
	i.Install = func(context.Context, string, string) (*v1.Install, error) {
		return &v1.Install{Id: "bare", RuntimeId: "llamacpp"}, nil
	}
	bare, _, err := i.PlanOn(ctx, rt, "bare", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || bare.GetProjected() {
		t.Fatalf("an install without the tool: %+v %v", bare, err)
	}
}

// A cache the tool sizes far over the formulas cuts the context the plan settles on, and the plan
// is sized again at that context until what it holds is what the tool prints for it
func TestPlanSettlesOnTheSizedContext(t *testing.T) {
	// Eight MiB of cache for every token, so the trained 4096 tokens would need 32 GiB of the card's 20 free
	i, self, d, profile, asked := projecting(t, func(args []string) (string, error) {
		n, err := strconv.Atoi(flagOf(args, "--ctx-size"))
		if err != nil {
			return "", fmt.Errorf("no context in %s", strings.Join(args, " "))
		}
		return fmt.Sprintf("Host 10 %d 100 \n", n*8), nil
	})
	rt, _ := i.Runtimes.Get("llamacpp")
	plan, _, err := i.PlanOn(context.Background(), rt, "in", d, profile, map[string]string{"fit_ctx": "256"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(plan.GetParams()["n_ctx"])
	if !plan.GetProjected() || n >= 4096 || n < 1024 || plan.GetCacheBytes() != uint64(n)*8*mib || plan.GetVerdict() != v1.FitVerdict_FIT_VERDICT_FITS {
		t.Fatalf("context %d cache %d verdict %v projected %v", n, plan.GetCacheBytes(), plan.GetVerdict(), plan.GetProjected())
	}
	if len(*asked) < 2 || flagOf((*asked)[0], "--ctx-size") != "4096" || flagOf((*asked)[len(*asked)-1], "--ctx-size") != strconv.Itoa(n) {
		t.Fatalf("sized first at the trained context and last at the settled one: %v", *asked)
	}
}

// The tool starts with the environment every child of the daemon starts with: the daemon's own
// settings and the credentials it hides reach no tool, what the command sets does
func TestToolStartsWithoutTheDaemonsOwnEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand in tool is a shell script")
	}
	t.Setenv("NEBU_PROJECT_TEST_SETTING", "the daemon's own")
	t.Setenv("PROJECT_TEST_HIDDEN_TOKEN", "a credential")
	t.Setenv("PROJECT_TEST_PLAIN", "kept")
	proc.Hide("PROJECT_TEST_HIDDEN_TOKEN")
	tool := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := (&Inspector{}).run(context.Background(), &runtimes.Command{Command: tool, Env: map[string]string{"GGML_NO_BACKTRACE": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	// Only whether each name reached the tool is reported, never the environment itself
	has := func(name string) bool { return strings.Contains(out, name+"=") }
	if has("NEBU_PROJECT_TEST_SETTING") || has("PROJECT_TEST_HIDDEN_TOKEN") {
		t.Fatalf("the tool was handed the daemon's own setting %v or a hidden credential %v", has("NEBU_PROJECT_TEST_SETTING"), has("PROJECT_TEST_HIDDEN_TOKEN"))
	}
	if !has("PROJECT_TEST_PLAIN") || !strings.Contains(out, "GGML_NO_BACKTRACE=1") {
		t.Fatalf("the tool lost the plain environment %v or the command's own %v", !has("PROJECT_TEST_PLAIN"), !strings.Contains(out, "GGML_NO_BACKTRACE=1"))
	}
}

// A tool that prints no help is asked for it once for the file as it stands and said so once,
// every plan after it keeping the formulas without running it again
func TestToolWithoutHelpIsAskedOnce(t *testing.T) {
	i, self, d, profile, asked := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	rt, _ := i.Runtimes.Get("llamacpp")
	var warned bytes.Buffer
	i.Log = slog.New(slog.NewTextHandler(&warned, nil))
	helps := 0
	i.Run = func(_ context.Context, cmd *runtimes.Command) (string, error) {
		helps++
		return "", errors.New("exec format error")
	}
	for range 3 {
		plan, _, err := i.PlanOn(context.Background(), rt, "in", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
		if err != nil || plan.GetProjected() {
			t.Fatalf("a tool without help leaves the formulas' plan: %+v %v", plan, err)
		}
	}
	if helps != 1 || len(*asked) != 0 || strings.Count(warned.String(), "printed no help") != 1 {
		t.Fatalf("asked for help %d times, sized %d, warned:\n%s", helps, len(*asked), warned.String())
	}
	// A request given up on is no answer of the tool's, so the next plan asks again
	fresh, self, d, profile, _ := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	gone, cancel := context.WithCancel(context.Background())
	helps = 0
	fresh.Run = func(_ context.Context, cmd *runtimes.Command) (string, error) {
		helps++
		if helps == 1 {
			cancel()
			return "", context.Canceled
		}
		if len(cmd.Args) == 1 && cmd.Args[0] == "--help" {
			return "--model --ctx-size --batch-size --ubatch-size --cache-type-k --cache-type-v --swa-full --flash-attn --device --parallel --fit --fit-print", nil
		}
		return "Host 10 3 100 \n", nil
	}
	if plan, _, err := fresh.PlanOn(gone, rt, "in", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil); err != nil || plan.GetProjected() {
		t.Fatalf("a plan whose request ended: %+v %v", plan, err)
	}
	if plan, _, err := fresh.PlanOn(context.Background(), rt, "in", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil); err != nil || !plan.GetProjected() {
		t.Fatalf("the plan after it asks the tool again: %+v %v", plan, err)
	}
}

// A plan is sized by an install of the runtime it plans: one of another runtime, as a slot keeps
// pinned while a launch names a runtime of its own, gives way to the runtime's default as the launch does
func TestPlanIsSizedByAnInstallOfItsRuntime(t *testing.T) {
	i, self, d, profile, asked := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	rt, _ := i.Runtimes.Get("llamacpp")
	tool := filepath.Join(self.GetPath(), "llama-fit-params")
	var wanted []string
	i.Install = func(_ context.Context, runtimeID, installID string) (*v1.Install, error) {
		wanted = append(wanted, runtimeID+"/"+installID)
		if installID == "other" {
			return &v1.Install{Id: "other", RuntimeId: "vllm", Facts: map[string]string{"fit_params": filepath.Join(self.GetPath(), "not-llama")}}, nil
		}
		return &v1.Install{Id: "newest", RuntimeId: "llamacpp", Path: filepath.Join(self.GetPath(), "llama-server"), Dir: self.GetPath(), Facts: map[string]string{"fit_params": tool}}, nil
	}
	plan, _, err := i.PlanOn(context.Background(), rt, "other", d, profile, nil, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !plan.GetProjected() || len(*asked) != 1 {
		t.Fatalf("plan %+v %v, asked %v", plan, err, *asked)
	}
	if !slices.Equal(wanted, []string{"llamacpp/other", "llamacpp/"}) {
		t.Fatalf("installs asked for %v", wanted)
	}
}

// Constrains every slot to one runtime and pinned install
type pinned struct{ runtimeID, installID string }

func (p pinned) Constrain(_ context.Context, _ string, profile *v1.HostProfile) (*Constraint, error) {
	return &Constraint{Profile: profile, RuntimeID: p.runtimeID, InstallID: p.installID}, nil
}

// An estimate is sized on the install its launch runs: the one it names, else its slot's pin while
// the launch would take it, which a request carrying every setting itself or naming another runtime does not
func TestEstimateSizesOnTheInstallTheLaunchRuns(t *testing.T) {
	i, self, _, _, _ := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	i.Stored = func() ([]*v1.StoredModel, error) { return []*v1.StoredModel{self}, nil }
	tool := filepath.Join(self.GetPath(), "llama-fit-params")
	var wanted []string
	i.Install = func(_ context.Context, runtimeID, installID string) (*v1.Install, error) {
		wanted = append(wanted, installID)
		return &v1.Install{Id: installID, RuntimeId: runtimeID, Path: filepath.Join(self.GetPath(), "llama-server"), Dir: self.GetPath(), Facts: map[string]string{"fit_params": tool}}, nil
	}
	for name, c := range map[string]struct {
		slot pinned
		req  *v1.EstimateRequest
		want string
	}{
		"the install named":                   {pinned{"llamacpp", "pin"}, &v1.EstimateRequest{InstallId: "named"}, "named"},
		"the slot's pin":                      {pinned{"llamacpp", "pin"}, &v1.EstimateRequest{}, "pin"},
		"every setting carried, none pinned":  {pinned{"llamacpp", "pin"}, &v1.EstimateRequest{Exact: true}, ""},
		"a runtime other than the slot's own": {pinned{"vllm", "pin"}, &v1.EstimateRequest{RuntimeId: "llamacpp"}, ""},
	} {
		wanted = nil
		i.Constrain = c.slot
		c.req.SourceId, c.req.Repo, c.req.Group, c.req.SlotId, c.req.Free = "disk", "org/model", "Q4_K_M", "s1", true
		resp, err := i.Estimate(context.Background(), c.req)
		if err != nil || !resp.GetPlan().GetProjected() {
			t.Fatalf("%s: %+v %v", name, resp.GetPlan(), err)
		}
		if len(wanted) == 0 || wanted[0] != c.want {
			t.Fatalf("%s: sized on install %q, want %q", name, wanted, c.want)
		}
	}
}

// A brand-new architecture whose header lacks known KV fields or carries an unmarked sliding window
// is still sized cleanly by llama-fit-params with no false warning about unknown layouts
func TestPlanProjectsNovelArchitecturesCleanly(t *testing.T) {
	i, self, d, profile, _ := projecting(t, func([]string) (string, error) { return "Host 10 3230 6342 \n", nil })
	rt, _ := i.Runtimes.Get("llamacpp")
	ctx := context.Background()

	// Unmarked sliding window architecture (like deepseek41): projected by tool, zero warning
	d.Architecture, d.Family = "deepseek41", "default"
	d.Params["n_swa"] = 128
	plan, warning, err := i.PlanOn(ctx, rt, "in", d, profile, map[string]string{"n_ctx": "4096"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !plan.GetProjected() || plan.GetCacheBytes() != 3230*mib || warning != "" {
		t.Fatalf("projected deepseek41: plan=%+v warning=%q err=%v", plan, warning, err)
	}

	// Architecture missing KV header fields altogether: fallback projects via llama-fit-params instead of failing
	novel := &v1.Descriptor{
		FormatId: "gguf", Group: "Q4_K_M", Architecture: "future_arch_2028", Family: "default",
		Kind: v1.ModelKind_MODEL_KIND_LANGUAGE, TotalBytes: 80 * mib,
		Params: map[string]float64{"n_layer": 2, "n_ctx_train": 4096},
		Groups: []*v1.TensorGroup{
			{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 40 * mib},
			{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 40 * mib},
		},
	}
	plan, warning, err = i.PlanOn(ctx, rt, "in", novel, profile, map[string]string{"n_ctx": "4096"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !plan.GetProjected() || plan.GetCacheBytes() != 3230*mib || plan.GetOverheadBytes() != (384+6342)*mib || plan.GetComputeBytes() != 6342*mib || warning != "" {
		t.Fatalf("novel arch without KV header keys: plan=%+v warning=%q err=%v", plan, warning, err)
	}
}

func TestPlanProjectionCarriesComputeBytesAndMoECache(t *testing.T) {
	i, self, d, profile, _ := projecting(t, func([]string) (string, error) { return "Host 10 3 100 \n", nil })
	rt, _ := i.Runtimes.Get("llamacpp")
	ctx := context.Background()

	// Projected plan populates ComputeBytes from llama-fit-params while preserving 384 MiB base GPU overhead.
	plain, _, err := i.PlanOn(ctx, rt, "in", d, profile, map[string]string{"n_ctx": "4096"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !plain.GetProjected() || plain.GetComputeBytes() != 100*mib || plain.GetOverheadBytes() != (384+100)*mib {
		t.Fatalf("projected compute_bytes: compute=%d overhead=%d err=%v", plain.GetComputeBytes(), plain.GetOverheadBytes(), err)
	}

	// Explicit moe_cache_mib and 384 MiB base GPU overhead both survive projection while ComputeBytes remains exact tool output.
	withCache, _, err := i.PlanOn(ctx, rt, "in", d, profile, map[string]string{"n_ctx": "4096", "moe_cache_mib": "1024"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !withCache.GetProjected() || withCache.GetComputeBytes() != 100*mib || withCache.GetOverheadBytes() != (384+100+1024)*mib {
		t.Fatalf("projected with moe_cache_mib: compute=%d overhead=%d err=%v", withCache.GetComputeBytes(), withCache.GetOverheadBytes(), err)
	}

	// Fallback projection also preserves 384 MiB base GPU overhead + moe_cache_mib and sets ComputeBytes.
	novel := &v1.Descriptor{
		FormatId: "gguf", Group: "Q4_K_M", Architecture: "future_arch_2028", Family: "default",
		Kind: v1.ModelKind_MODEL_KIND_LANGUAGE, TotalBytes: 80 * mib,
		Params: map[string]float64{"n_layer": 2, "n_ctx_train": 4096},
		Groups: []*v1.TensorGroup{
			{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 40 * mib},
			{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 40 * mib},
		},
	}
	fb, _, err := i.PlanOn(ctx, rt, "in", novel, profile, map[string]string{"n_ctx": "4096", "moe_cache_mib": "512"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self, nil)
	if err != nil || !fb.GetProjected() || fb.GetComputeBytes() != 100*mib || fb.GetOverheadBytes() != (384+100+512)*mib {
		t.Fatalf("fallback projected with moe_cache_mib: compute=%d overhead=%d err=%v", fb.GetComputeBytes(), fb.GetOverheadBytes(), err)
	}

	// Projected oversized compute buffer at n_ubatch=2048 with spilling MoE experts emits actionable warning.
	i2, self2, _, _, _ := projecting(t, func([]string) (string, error) { return "Host 10 2048 6144 \n", nil })
	moe := &v1.Descriptor{
		FormatId: "gguf", Group: "Q4_K_M", Architecture: "deepseek2", Family: "default",
		Kind: v1.ModelKind_MODEL_KIND_LANGUAGE,
		Params: map[string]float64{
			"n_layer": 16, "n_head_kv": 8, "head_dim": 128, "head_dim_v": 128, "n_embd": 4096, "n_vocab": 32000, "n_ctx_train": 65536,
		},
	}
	for layer := int32(0); layer < 16; layer++ {
		moe.Groups = append(moe.Groups,
			&v1.TensorGroup{Id: fmt.Sprintf("layer.%d", layer), Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: layer, Bytes: 50 * mib},
			&v1.TensorGroup{Id: fmt.Sprintf("experts.%d", layer), Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: layer, Bytes: 1024 * mib},
		)
	}
	tightProfile := &v1.HostProfile{Pools: []*v1.MemoryPool{
		{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30, FreeBytes: 24 << 30},
		{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
	}}
	projPlan, warn, err := i2.PlanOn(ctx, rt, "in", moe, tightProfile, map[string]string{"n_ctx": "4096", "n_ubatch": "2048"}, true, v1.Placement_PLACEMENT_UNSPECIFIED, "org/model", self2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !projPlan.GetProjected() || projPlan.GetComputeBytes() != 6144*mib || projPlan.GetParams()["n_ubatch"] != "2048" {
		t.Fatalf("projected MoE plan: projected=%v compute=%d params=%v", projPlan.GetProjected(), projPlan.GetComputeBytes(), projPlan.GetParams())
	}
	for _, want := range []string{"6.0 GB", "n_ubatch=2048", "512", "4.5 GB", "~4 expert blocks"} {
		if !strings.Contains(warn, want) {
			t.Fatalf("projected warning %q missing %q", warn, want)
		}
	}
}

func TestInspectorRunSetsLibraryDirWithoutDuplicateEnvKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX dynamic library search path does not apply on Windows")
	}
	libVar := "LD_LIBRARY_PATH"
	if runtime.GOOS == "darwin" {
		libVar = "DYLD_LIBRARY_PATH"
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "llama-fit-params")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nenv\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(libVar, "/host/lib")
	insp := &Inspector{}
	out, err := insp.run(context.Background(), &runtimes.Command{
		Command: bin,
		Env:     map[string]string{libVar: "/custom/lib"},
	})
	if err != nil {
		t.Fatalf("Inspector.run: %v", err)
	}
	want := dir + string(os.PathListSeparator) + "/custom/lib"
	count := 0
	var got string
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, libVar+"="); ok {
			count++
			got = v
		}
	}
	if count != 1 || got != want {
		t.Fatalf("tool %s count=%d val=%q, want 1 and %q", libVar, count, got, want)
	}
}
