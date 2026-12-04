package runtimes

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
	"github.com/nickheyer/nebu/pkg/triage"
	"sigs.k8s.io/yaml"
)

// VLLMOmni serves speech and omni checkpoints through vLLM's Omni plugin on NVIDIA GPUs.
type VLLMOmni struct{}

func (VLLMOmni) ID() string   { return "vllm-omni" }
func (VLLMOmni) Name() string { return "vLLM-Omni" }
func (VLLMOmni) Description() string {
	return "Runs speech and multimodal audio models with vLLM-Omni on NVIDIA GPUs"
}

// Its loaders read safetensors and torch checkpoints.
func (VLLMOmni) Formats() []string { return []string{"safetensors", "diffusion"} }

func (VLLMOmni) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_SPEECH }
func (VLLMOmni) API() v1.ApiFlavor  { return v1.ApiFlavor_API_FLAVOR_OPENAI }
func (VLLMOmni) Requirements() []string {
	return []string{"an NVIDIA GPU"}
}

func (VLLMOmni) Unmet(h *v1.HostProfile) []string {
	if host.HasVendor(h, "nvidia") {
		return nil
	}
	return []string{"an NVIDIA GPU"}
}

func (VLLMOmni) Methods() []Method {
	return []Method{
		{ID: "adopt", Description: "Use an installed vllm-omni", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"vllm-omni"}},
		{ID: "source", Description: "Install vllm and vllm-omni from PyPI in a virtual environment using Python downloaded by uv", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "vllm-omni"},
	}
}

const (
	// Install facts: the plugin's version, its deploy config directory, and each model type with its deploy config.
	factOmniVersion = "omni_version"
	factOmniDeploy  = "omni_deploy"
	factOmniModels  = "omni_models"
	// Laid out in the launch's prepared directory.
	omniModelDir    = "model"
	omniDeployFile  = "deploy.yaml"
	omniSpeakersDir = "speakers"
	// The sampling defaults of the launch's deploy config, recorded as JSON.
	omniSampling = "sampling_defaults"
)

func (VLLMOmni) Params() []*v1.Param {
	const (
		groupIdentity = "Identity"
		groupServing  = "Serving"
		groupMemory   = "Memory"
		groupModel    = "Model"
		groupStages   = "Stages"
	)
	return []*v1.Param{
		{Name: "served_model_name", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Flag: "--served-model-name", Placeholder: "Launch name"},
		placeholder("Deployment default", &v1.Param{Name: "max_num_seqs", Label: "Max sequences", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "requests", Min: 1, Max: 32, Step: 1, Group: groupServing,
			Description: "Concurrent requests in the first stage"}),
		placeholder("Deployment default", &v1.Param{Name: "num_inference_steps", Label: "Denoising steps", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "steps", Min: 1, Max: 128, Step: 1, Group: groupServing,
			Description: "Default denoising steps when the request does not specify a count"}),
		{Name: "step_execution", Label: "Step execution", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupServing, Flag: "--step-execution", Advanced: true,
			Description: "Allow cancellation between diffusion steps"},
		placeholder("Model default", &v1.Param{Name: "dtype", Label: "Weight type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"", "float32", "float16", "bfloat16"}, Group: groupMemory,
			Description: "Weight data type for the first stage"}),
		placeholder("Deployment default", &v1.Param{Name: "gpu_memory_utilization", Label: "GPU memory fraction", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0.05, Max: 1, Step: 0.01, Group: groupMemory, Advanced: true,
			Description: "Fraction of device memory reserved for the first vLLM stage"}),
		placeholder("Default pipeline for this model", &v1.Param{Name: "deploy_config", Label: "Deploy config", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupStages, Advanced: true,
			Description: "Deployment configuration file. Settings here override its values."}),
		{Name: "stage_overrides", Label: "Stage overrides", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupStages, Advanced: true,
			Description: "JSON settings for each stage, for example {\"1\":{\"max_num_seqs\":2}}"},
		placeholder("300", &v1.Param{Name: "stage_init_timeout", Label: "Stage start timeout", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "seconds", Min: 1, Step: 30, Group: groupStages, Flag: "--stage-init-timeout", Advanced: true,
			Description: "Maximum startup time per stage"}),
		{Name: "trust_remote_code", Label: "Trust remote code", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupModel, Flag: "--trust-remote-code", Advanced: true,
			Description: "Run model code included with the checkpoint"},
	}
}

// The model types an install serves, each with its deploy config.
func omniModels(in *v1.Install) map[string]string {
	fact := strings.TrimSpace(in.GetFacts()[factOmniModels])
	if fact == "" {
		return nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(fact, ",") {
		name, file, _ := strings.Cut(strings.TrimSpace(pair), "=")
		if name != "" {
			out[name] = file
		}
	}
	return out
}

// Use the explicit deploy config, or the installed config for this model type.
func omniBase(in Launch, named string) string {
	if named != "" {
		return named
	}
	dir := strings.TrimSpace(in.InstallRecord.GetFacts()[factOmniDeploy])
	models := omniModels(in.InstallRecord)
	if dir == "" || models == nil {
		return ""
	}
	meta := in.Descriptor.GetMetadata()
	for _, kind := range []string{meta["model_type"], speech.FamilyOf(meta), strings.ToLower(path.Base(in.Model.GetRepo()))} {
		if file := models[strings.TrimSpace(kind)]; file != "" {
			return filepath.Join(dir, file)
		}
	}
	return ""
}

// The scalar default_sampling_params of a deploy config's stages, as JSON, empty when it has none.
func omniSamplingOf(file string) string {
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	var doc struct {
		Stages []struct {
			Sampling map[string]any `json:"default_sampling_params"`
		} `json:"stages"`
	}
	if yaml.Unmarshal(raw, &doc) != nil {
		return ""
	}
	out := map[string]any{}
	for _, stage := range doc.Stages {
		for name, v := range stage.Sampling {
			if _, set := out[name]; !set && settingOf(name, v) != nil {
				out[name] = v
			}
		}
	}
	if len(out) == 0 {
		return ""
	}
	packed, _ := json.Marshal(out)
	return string(packed)
}

func (r VLLMOmni) Launch(in Launch) (*Command, error) {
	prepared := in.Artifacts["prepared_dir"]
	p := in.Params.Clone()
	if p.Str("served_model_name") == "" {
		p["served_model_name"] = in.Name
	}
	// The server resolves some pipelines by the directory's name, so the layout is named as the repository.
	// Without a prepared directory it is given the stored group's own
	dir := in.Model.GetPath()
	if prepared != "" && in.Model != nil {
		root := filepath.Join(prepared, omniModelDir, path.Base(in.Model.GetRepo()))
		if err := repoLayout(root, in); err != nil {
			return nil, err
		}
		dir = filepath.Join(root, filepath.FromSlash(storedDir(in.Model)))
	}
	stage := map[string]any{}
	if v := p.Int("max_num_seqs"); v > 0 {
		stage["max_num_seqs"] = v
	}
	if v := p.Str("dtype"); v != "" {
		stage["dtype"] = v
	}
	if v := p.Float("gpu_memory_utilization"); v > 0 {
		stage["gpu_memory_utilization"] = v
	}
	steps := p.Int("num_inference_steps")
	named := p.Str("deploy_config")
	overrides := p.Str("stage_overrides")
	delete(p, "stage_overrides")
	delete(p, "deploy_config")
	args := []string{"serve", dir, "--omni", "--host", in.Host, "--port", strconv.Itoa(in.Port)}
	flags, env, emitted := Flags(r.Params(), p)
	base := omniBase(in, named)
	switch {
	case base != "" && prepared != "" && (len(stage) > 0 || steps > 0 || named != ""):
		file := filepath.Join(prepared, omniDeployFile)
		if err := omniDeploy(file, base, stage, steps); err != nil {
			return nil, err
		}
		args = append(args, "--deploy-config", file)
		emitted["deploy_config"] = file
	default:
		// With no deploy config to lay them over, the first stage's settings go as stage overrides and its
		// step count as sampling defaults
		overrides = omniOverrides(overrides, stage)
		if steps > 0 {
			args = append(args, "--default-sampling-params", fmt.Sprintf(`{"0":{"num_inference_steps":%d}}`, steps))
		}
		if named != "" {
			args = append(args, "--deploy-config", named)
			emitted["deploy_config"] = named
		}
	}
	if base != "" {
		if sampling := omniSamplingOf(base); sampling != "" {
			emitted[omniSampling] = sampling
		}
	}
	if overrides != "" {
		args = append(args, "--stage-overrides", overrides)
		emitted["stage_overrides"] = overrides
	}
	env["VLLM_LOGGING_COLOR"] = "0"
	env["PYTHONUNBUFFERED"] = "1"
	// The server keeps uploaded voices under the home directory unless told where
	if prepared != "" {
		env["SPEAKER_SAMPLES_DIR"] = filepath.Join(prepared, omniSpeakersDir)
	}
	devices, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	pinEnv(env, devices)
	return &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted, Devices: devices, Port: in.Port}, nil
}

// The launch's stage overrides with the first stage's settings under the ones it already names. Overrides that
// do not read as settings by stage go to the server as they were written.
func omniOverrides(given string, stage map[string]any) string {
	if len(stage) == 0 {
		return strings.TrimSpace(given)
	}
	all := map[string]map[string]any{}
	if strings.TrimSpace(given) != "" && json.Unmarshal([]byte(given), &all) != nil {
		return given
	}
	first := all["0"]
	if first == nil {
		first = map[string]any{}
	}
	for k, v := range stage {
		if _, set := first[k]; !set {
			first[k] = v
		}
	}
	all["0"] = first
	out, err := json.Marshal(all)
	if err != nil {
		return given
	}
	return string(out)
}

func (VLLMOmni) Prepares(string) bool             { return false }
func (VLLMOmni) Prepare(Launch) (*Command, error) { return nil, nil }
func (VLLMOmni) PrepareTimeout() time.Duration    { return 0 }

func (VLLMOmni) Health() Health {
	return Health{Path: "/health", Interval: 2 * time.Second, SlowAfter: 10 * time.Minute}
}
func (VLLMOmni) StopGrace() time.Duration { return 30 * time.Second }
func (VLLMOmni) Triage() []triage.Set     { return []triage.Set{triage.VLLMOmni{}} }

// Run in the install's Python: the plugin's version, its deploy directory, and its registry's model types.
const omniProbeScript = `import json, os
import importlib.metadata as metadata
out = {"version": metadata.version("vllm-omni")}
try:
    import vllm_omni
    from vllm_omni.config.pipeline_registry import OMNI_PIPELINES
    out["deploy"] = os.path.join(os.path.dirname(vllm_omni.__file__), "deploy")
    models = {}
    for name, pipeline in OMNI_PIPELINES.items():
        if callable(pipeline):
            try:
                pipeline = pipeline(None)
            except Exception:
                pipeline = None
        models[name] = getattr(pipeline, "default_deploy_config_name", None) or ""
    out["models"] = models
except Exception as exc:
    out["error"] = str(exc)
print("` + omniProbeMark + `" + json.dumps(out))
`

const omniProbeMark = "nebu-omni "

func omniFacts(out string) map[string]string {
	for _, line := range strings.Split(out, "\n") {
		body, ok := strings.CutPrefix(strings.TrimSpace(line), omniProbeMark)
		if !ok {
			continue
		}
		var answer struct {
			Version string            `json:"version"`
			Deploy  string            `json:"deploy"`
			Models  map[string]string `json:"models"`
		}
		if json.Unmarshal([]byte(body), &answer) != nil {
			return nil
		}
		names := make([]string, 0, len(answer.Models))
		for name := range answer.Models {
			names = append(names, name)
		}
		sort.Strings(names)
		pairs := make([]string, 0, len(names))
		for _, name := range names {
			pairs = append(pairs, name+"="+answer.Models[name])
		}
		return map[string]string{factOmniVersion: answer.Version, factOmniDeploy: answer.Deploy, factOmniModels: strings.Join(pairs, ",")}
	}
	return nil
}

func (VLLMOmni) Probes() []Probe {
	return []Probe{
		{Key: "version", Args: []string{"--version"}, Timeout: time.Minute, Parse: versionField},
		{Key: factOmniVersion, Command: pythonOf, Args: []string{"-c", omniProbeScript}, Timeout: 2 * time.Minute, Facts: omniFacts, Keys: []string{factOmniVersion, factOmniDeploy, factOmniModels}},
	}
}

func (VLLMOmni) Measure(lines []string) []*v1.Measurement {
	var m measurements
	for _, line := range lines {
		if n, ok := bytesAfter(line, "Model loading took "); ok {
			m.add("device.weights", n, line)
		}
	}
	return m.list
}
