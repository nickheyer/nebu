package runtimes

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/estimate"
)

// The help of a fit tool that prints sizes, as far as the flags a projection may pass
const fitHelp = `-m,    --model FNAME
-c,    --ctx-size N
-b,    --batch-size N
-ub,   --ubatch-size N
-ctk,  --cache-type-k TYPE
-ctv,  --cache-type-v TYPE
--swa-full
-fa,   --flash-attn [on|off|auto]
-dev,  --device <dev1,dev2,..>
-np,   --parallel N
-fit,  --fit [on|off]
-fitp, --fit-print [on|off]
`

func projection(t *testing.T, help string, overrides map[string]string) (*Command, estimate.Params) {
	t.Helper()
	rt := LlamaCpp{}
	params, err := Resolve(rt, overrides)
	if err != nil {
		t.Fatal(err)
	}
	cmd, sized, err := rt.Project(Launch{Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}}, "/bin/llama-fit-params", help)
	if err != nil {
		t.Fatal(err)
	}
	return cmd, sized
}

// The fit tool sizes a launch at its context, batches and cache types on the CPU backend, with
// every device hidden, whether fit is on or off, and is asked nothing while the context is unset
func TestLlamaCppProjectCommand(t *testing.T) {
	cmd, sized := projection(t, fitHelp, map[string]string{"n_ctx": "32768", "n_parallel": "4", "kv_unified": "off", "cache_type_k": "q8_0", "swa_full": "true", "n_batch": "2048", "n_ubatch": "512", "flash_attn": "auto"})
	if cmd == nil {
		t.Fatal("a set context with the fit on is sized")
	}
	args := " " + strings.Join(cmd.Args, " ") + " "
	for _, want := range []string{" --model /w.gguf ", " --device none ", " --fit off ", " --fit-print on ", " --ctx-size 32768 ", " --batch-size 2048 ", " --ubatch-size 512 ", " --cache-type-k q8_0 ", " --swa-full ", " --flash-attn auto ", " --parallel 4 "} {
		if !strings.Contains(args, want) {
			t.Fatalf("args %q lack %q", args, want)
		}
	}
	if cmd.Command != "/bin/llama-fit-params" || cmd.Env["CUDA_VISIBLE_DEVICES"] != "" || cmd.Env["GGML_NO_BACKTRACE"] != "1" || len(sized) != 0 {
		t.Fatalf("command %q env %v sized %v", cmd.Command, cmd.Env, sized)
	}
	if _, hidden := cmd.Env["CUDA_VISIBLE_DEVICES"]; !hidden {
		t.Fatal("the devices are hidden from the tool")
	}
	// With fit off the tool still sizes the launch's buffers
	if cmd, _ := projection(t, fitHelp, map[string]string{"n_ctx": "32768", "fit": "off"}); cmd == nil {
		t.Fatal("fit off is still sized by llama-fit-params")
	}
	// A unified pool, which the tool takes no flag for, is sized as the one sequence whose cells it is
	for _, overrides := range []map[string]string{{"n_ctx": "32768"}, {"n_ctx": "32768", "n_parallel": "4", "kv_unified": "on"}} {
		cmd, sized = projection(t, fitHelp, overrides)
		if cmd == nil || strings.Contains(strings.Join(cmd.Args, " "), "--parallel") || sized.Int("n_parallel") != 1 || sized.Str("kv_unified") != "off" {
			t.Fatalf("%v: unified pool sized as %v with %v", overrides, sized, cmd)
		}
	}
	// A tool without the parallel flag sizes a split pool as one sequence too
	cmd, sized = projection(t, strings.ReplaceAll(fitHelp, "-np,   --parallel N\n", ""), map[string]string{"n_ctx": "32768", "n_parallel": "4", "kv_unified": "off"})
	if cmd == nil || sized.Int("n_parallel") != 1 {
		t.Fatalf("no parallel flag: %v %v", cmd, sized)
	}
	for name, c := range map[string]struct {
		help      string
		overrides map[string]string
	}{
		"an unset context":               {fitHelp, nil},
		"a tool that prints no sizes":    {strings.ReplaceAll(fitHelp, "-fitp, --fit-print [on|off]\n", ""), map[string]string{"n_ctx": "32768"}},
		"a tool lacking a launch's flag": {strings.ReplaceAll(fitHelp, "--swa-full\n", ""), map[string]string{"n_ctx": "32768", "swa_full": "true"}},
	} {
		if cmd, _ := projection(t, c.help, c.overrides); cmd != nil {
			t.Fatalf("%s is not sized, got %v", name, cmd.Args)
		}
	}
	if cmd, _, err := (LlamaCpp{}).Project(Launch{Params: estimate.Params{"n_ctx": int64(4096)}}, "/bin/llama-fit-params", fitHelp); cmd != nil || err != nil {
		t.Fatalf("no weights file is not sized: %v %v", cmd, err)
	}
}

// The tool prints one row for each device and one for host memory, MiB of model, context and compute
func TestLlamaCppProjected(t *testing.T) {
	rt := LlamaCpp{}
	got, err := rt.Projected("Host 909 814 575 \n")
	if err != nil || got.Cache != 814<<20 || got.Compute != 575<<20 {
		t.Fatalf("%+v %v", got, err)
	}
	got, err = rt.Projected("0.00.068.488 I llama_fit_params: printing estimated memory in MiB to stdout (device, model, context, compute) ...\nCUDA0 17904 384 898 \nCUDA1 100 16 2 \nHost 58259 0 12 \n")
	if err != nil || got.Cache != 400<<20 || got.Compute != 912<<20 {
		t.Fatalf("rows summed over devices and host: %+v %v", got, err)
	}
	if _, err := rt.Projected("error: failed to load model\n"); err == nil {
		t.Fatal("output without a row is an error")
	}
}

// The tool sits beside the server, or in the source tree of a build made before the recipe kept it
func TestFitParamsCandidates(t *testing.T) {
	got := fitParamsCandidates(Install{Path: "/b/abc/out/llama-server", Dir: "/b/abc/out"})
	if len(got) != 2 || got[0] != filepath.FromSlash("/b/abc/out/llama-fit-params") || got[1] != filepath.FromSlash("/b/abc/src/build/bin/llama-fit-params") {
		t.Fatalf("%v", got)
	}
	if (LlamaCpp{}).ProjectTool(recorded(map[string]string{factFitParams: " /x/llama-fit-params "})) != "/x/llama-fit-params" {
		t.Fatal("the tool is the install's fact")
	}
}

func projectionWithInstall(t *testing.T, help string, facts, overrides map[string]string) (*Command, estimate.Params) {
	t.Helper()
	rt := LlamaCpp{}
	params, err := Resolve(rt, overrides)
	if err != nil {
		t.Fatal(err)
	}
	in := Launch{
		Params:    params,
		Artifacts: map[string]string{"weights": "/w.gguf"},
	}
	if facts != nil {
		in.InstallRecord = recorded(facts)
	}
	cmd, sized, err := rt.Project(in, "/bin/llama-fit-params", help)
	if err != nil {
		t.Fatal(err)
	}
	return cmd, sized
}

func TestLlamaCppProjectMoeCache(t *testing.T) {
	helpWithMoe := fitHelp + "--moe-cache-mib N\n"
	cmd, _ := projection(t, helpWithMoe, map[string]string{"n_ctx": "8192", "moe_cache_mib": "4096"})
	if cmd == nil {
		t.Fatal("expected projection command")
	}
	args := " " + strings.Join(cmd.Args, " ") + " "
	if !strings.Contains(args, " --moe-cache-mib 4096 ") {
		t.Fatalf("args %q lack --moe-cache-mib 4096", args)
	}
	// Zero or unset moe_cache_mib is not forwarded
	for _, overrides := range []map[string]string{{"n_ctx": "8192"}, {"n_ctx": "8192", "moe_cache_mib": "0"}} {
		cmd, _ = projection(t, helpWithMoe, overrides)
		if cmd == nil || strings.Contains(strings.Join(cmd.Args, " "), "--moe-cache-mib") {
			t.Fatalf("%v should omit --moe-cache-mib: %v", overrides, cmd)
		}
	}
	// A fit tool lacking --moe-cache-mib still projects without aborting
	cmd, _ = projection(t, fitHelp, map[string]string{"n_ctx": "8192", "moe_cache_mib": "4096"})
	if cmd == nil || strings.Contains(strings.Join(cmd.Args, " "), "--moe-cache-mib") {
		t.Fatalf("missing optional --moe-cache-mib should still project: %v", cmd)
	}
}

func TestLlamaCppProjectDraftFlags(t *testing.T) {
	modernHelp := fitHelp + "--spec-type TYPE\n--spec-draft-model FNAME\n--spec-draft-ngl N\n--spec-draft-type-k TYPE\n--spec-draft-type-v TYPE\n"
	modernFacts := map[string]string{
		factDraftModel:  "--spec-draft-model",
		factDraftLayers: "--spec-draft-ngl",
		factDraftCacheK: "--spec-draft-type-k",
		factDraftCacheV: "--spec-draft-type-v",
	}
	overrides := map[string]string{
		"n_ctx":              "16384",
		"draft_model":        "/draft.gguf",
		"spec_type":          "draft-simple",
		"draft_layers":       "all",
		"draft_cache_type_k": "q8_0",
		"draft_cache_type_v": "q4_0",
	}
	// Modern build forwards all supported draft sizing flags
	cmd, _ := projectionWithInstall(t, modernHelp, modernFacts, overrides)
	if cmd == nil {
		t.Fatal("expected projection command")
	}
	args := " " + strings.Join(cmd.Args, " ") + " "
	for _, want := range []string{
		" --spec-draft-model /draft.gguf ",
		" --spec-type draft-simple ",
		" --spec-draft-ngl all ",
		" --spec-draft-type-k q8_0 ",
		" --spec-draft-type-v q4_0 ",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("modern draft args %q lack %q", args, want)
		}
	}
	// Unprobed install falls back to newest spellings
	cmd, _ = projectionWithInstall(t, modernHelp, nil, overrides)
	if cmd == nil || !strings.Contains(" "+strings.Join(cmd.Args, " ")+" ", " --spec-draft-model /draft.gguf ") {
		t.Fatalf("unprobed install should forward newest draft flags: %v", cmd)
	}
	// Legacy build forwards legacy draft flag spellings
	legacyHelp := fitHelp + "--spec-type TYPE\n--model-draft FNAME\n--n-gpu-layers-draft N\n--cache-type-k-draft TYPE\n--cache-type-v-draft TYPE\n"
	legacyFacts := map[string]string{
		factDraftModel:  "--model-draft",
		factDraftLayers: "--n-gpu-layers-draft",
		factDraftCacheK: "--cache-type-k-draft",
		factDraftCacheV: "--cache-type-v-draft",
	}
	cmd, _ = projectionWithInstall(t, legacyHelp, legacyFacts, overrides)
	if cmd == nil {
		t.Fatal("expected legacy projection command")
	}
	args = " " + strings.Join(cmd.Args, " ") + " "
	for _, want := range []string{
		" --model-draft /draft.gguf ",
		" --spec-type draft-simple ",
		" --n-gpu-layers-draft all ",
		" --cache-type-k-draft q8_0 ",
		" --cache-type-v-draft q4_0 ",
	} {
		if !strings.Contains(args, want) {
			t.Fatalf("legacy draft args %q lack %q", args, want)
		}
	}
	// Partial draft support in llama-fit-params forwards only flags listed in help without aborting
	partialHelp := fitHelp + "--spec-draft-model FNAME\n--spec-draft-ngl N\n"
	cmd, _ = projectionWithInstall(t, partialHelp, modernFacts, overrides)
	if cmd == nil {
		t.Fatal("partial draft help must not abort projection")
	}
	args = " " + strings.Join(cmd.Args, " ") + " "
	if !strings.Contains(args, " --spec-draft-model /draft.gguf ") || !strings.Contains(args, " --spec-draft-ngl all ") {
		t.Fatalf("partial draft args %q lack supported flags", args)
	}
	for _, absent := range []string{"--spec-type", "--spec-draft-type-k", "--spec-draft-type-v"} {
		if strings.Contains(args, absent) {
			t.Fatalf("partial draft args %q should omit unsupported %s", args, absent)
		}
	}
	// A fit tool lacking the draft model flag still projects without emitting any draft flags
	cmd, _ = projectionWithInstall(t, fitHelp, modernFacts, overrides)
	if cmd == nil {
		t.Fatal("missing draft flag must not abort projection")
	}
	if line := strings.Join(cmd.Args, " "); strings.Contains(line, "draft") || strings.Contains(line, "spec-type") {
		t.Fatalf("tool without draft flag emitted draft args: %s", line)
	}
	// Unset or "none" draft_model forwards no draft flags
	for _, draftVal := range []string{"", None} {
		cmd, _ = projectionWithInstall(t, modernHelp, modernFacts, map[string]string{
			"n_ctx":        "16384",
			"draft_model":  draftVal,
			"spec_type":    "draft-mtp",
			"draft_layers": "all",
		})
		if cmd == nil {
			t.Fatalf("draft_model=%q should still project", draftVal)
		}
		if line := strings.Join(cmd.Args, " "); strings.Contains(line, "draft") || strings.Contains(line, "spec-type") {
			t.Fatalf("draft_model=%q emitted draft args: %s", draftVal, line)
		}
	}
}
