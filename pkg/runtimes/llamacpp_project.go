package runtimes

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// The fact naming llama.cpp's fit tool, which fits a launch to memory as the server does and
// prints what a launch allocates when asked to
const factFitParams = "fit_params"

// Where an install keeps the fit tool: beside its server, or in the source tree of a build made
// before the recipe kept the tool among its outputs
func fitParamsCandidates(in Install) []string {
	name := "llama-fit-params"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return []string{filepath.Join(filepath.Dir(in.Path), name), filepath.Join(in.Dir, "..", "src", "build", "bin", name)}
}

// The params that size the cache and the compute buffers of a launch, which the fit tool takes under the server's flags
var llamaSizing = []string{"n_ctx", "n_batch", "n_ubatch", "cache_type_k", "cache_type_v", "swa_full", "flash_attn"}

func (LlamaCpp) ProjectTool(in *v1.Install) string {
	return strings.TrimSpace(in.GetFacts()[factFitParams])
}

// The fit tool printing what the launch allocates at its context, batches and cache types, on the
// CPU backend so no device is touched: the cache holds the same cells on any backend, and the
// compute buffers are those of the same graph. Sizes any launch with a resolved context whether
// fit is on or off. The tool splits its pool by sequence and takes no flag to unify it, so a
// unified pool is sized as the one sequence whose cells it is
func (r LlamaCpp) Project(in Launch, tool, help string) (*Command, estimate.Params, error) {
	p := in.Params
	weights := in.Artifacts["weights"]
	if tool == "" || weights == "" || p.Int("n_ctx") <= 0 {
		return nil, nil, nil
	}
	for _, flag := range []string{"--fit-print", "--fit", "--device"} {
		if !listsFlag(help, flag) {
			return nil, nil, nil
		}
	}
	defs := map[string]*v1.Param{}
	for _, def := range r.Params() {
		defs[def.GetName()] = def
	}
	args := []string{"--model", weights, "--device", "none", "--fit", "off", "--fit-print", "on"}
	for _, name := range llamaSizing {
		def := defs[name]
		value, set := p[name]
		if def == nil || !set {
			continue
		}
		flags, _, _ := Flags([]*v1.Param{def}, estimate.Params{name: value})
		if len(flags) == 0 {
			continue
		}
		// A launch param the tool has no flag for is one it cannot size
		if !listsFlag(help, def.GetFlag()) {
			return nil, nil, nil
		}
		args = append(args, flags...)
	}
	if moeCache := p.Int("moe_cache_mib"); moeCache > 0 && listsFlag(help, "--moe-cache-mib") {
		args = append(args, "--moe-cache-mib", strconv.FormatInt(moeCache, 10))
	}
	if draft := llamaFile(p, "draft_model"); draft != "" {
		if draftFlag := flagOf(in.InstallRecord, factDraftModel); listsFlag(help, draftFlag) {
			args = append(args, draftFlag, draft)
			for _, opt := range []struct{ param, flag string }{
				{"spec_type", "--spec-type"},
				{"draft_layers", flagOf(in.InstallRecord, factDraftLayers)},
				{"draft_cache_type_k", flagOf(in.InstallRecord, factDraftCacheK)},
				{"draft_cache_type_v", flagOf(in.InstallRecord, factDraftCacheV)},
			} {
				if val := strings.TrimSpace(p.Str(opt.param)); val != "" && listsFlag(help, opt.flag) {
					args = append(args, opt.flag, val)
				}
			}
		}
	}
	parallel := p.Int("n_parallel")
	sequences := parallel
	if sequences < 0 {
		sequences = llamaAutoSlots
	}
	sized := estimate.Params{}
	if switchOn(p, "kv_unified", parallel < 0) || sequences <= 1 || !listsFlag(help, "--parallel") {
		sized["n_parallel"], sized["kv_unified"] = int64(1), "off"
	} else {
		args = append(args, "--parallel", strconv.FormatInt(sequences, 10))
	}
	env := map[string]string{"GGML_NO_BACKTRACE": "1"}
	hideDevices(env)
	return &Command{Command: tool, Args: args, Env: env}, sized, nil
}

// The rows the fit tool prints, one for each device and one for host memory, each a name and the
// MiB of its model, context and compute buffers
func (LlamaCpp) Projected(output string) (Projected, error) {
	var out Projected
	rows := 0
	for _, line := range strings.Split(output, "\n") {
		f := strings.Fields(line)
		if len(f) != 4 {
			continue
		}
		var mib [3]uint64
		ok := true
		for i := range mib {
			n, err := strconv.ParseUint(f[i+1], 10, 64)
			if err != nil {
				ok = false
				break
			}
			mib[i] = n
		}
		if !ok {
			continue
		}
		out.Cache += mib[1] << 20
		out.Compute += mib[2] << 20
		rows++
	}
	if rows == 0 {
		return Projected{}, fmt.Errorf("the fit tool printed no memory row: %q", strings.TrimSpace(output))
	}
	return out, nil
}
