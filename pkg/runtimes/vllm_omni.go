package runtimes

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
	"github.com/nickheyer/nebu/pkg/triage"
)

// vLLM-Omni, serving speech checkpoints and omni models that talk through vLLM's plugin on NVIDIA GPUs. What it
// does here is what vLLM-Omni 0.32.0 did serving OmniVoice: the launch, its environment, its failures and its
// memory were measured, and where a family other than OmniVoice differs the difference was read, not run
type VLLMOmni struct{}

func (VLLMOmni) ID() string   { return "vllm-omni" }
func (VLLMOmni) Name() string { return "vLLM-Omni" }
func (VLLMOmni) Description() string {
	return "Serves speech checkpoints, and omni models that talk, through vLLM's Omni plugin on NVIDIA GPUs"
}
func (VLLMOmni) Formats() []string  { return []string{"safetensors"} }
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
		{ID: "source", Description: "Install vllm and vllm-omni from PyPI in a virtual environment on a Python that uv fetches", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "vllm-omni"},
	}
}

const (
	// What the install probe records: the plugin's version, the directory of the deploy configs it ships, and the
	// model types it serves, each with the deploy config it starts that type from
	factOmniVersion = "omni_version"
	factOmniDeploy  = "omni_deploy"
	factOmniModels  = "omni_models"
	// Requests one step runs at once for a family measured, when a launch names no count. vLLM-Omni's own is 8.
	// Measured, a batch takes as long as its requests would one after another, and every slot keeps graphs of its
	// own in device memory
	omniSeqs = 4
	// What a launch lays out in the directory the store keeps for it: the checkpoint and its parts as the loader
	// expects them, the deploy config carrying the launch's settings, and the server's own voice store
	omniModelDir    = "model"
	omniDeployFile  = "deploy.yaml"
	omniSpeakersDir = "speakers"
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
		{Name: "served_model_name", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Flag: "--served-model-name", Placeholder: "the launch's name"},
		placeholder("4 for OmniVoice, else the deploy config's", &v1.Param{Name: "max_num_seqs", Label: "Max sequences", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "requests", Min: 1, Max: 32, Step: 1, Group: groupServing,
			Description: "requests one step of the first stage runs at once. A batch takes as long as its requests would in turn, and each slot keeps graphs of its own in device memory"}),
		placeholder("the family's own", &v1.Param{Name: "num_inference_steps", Label: "Denoising steps", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "steps", Min: 1, Max: 128, Step: 1, Group: groupServing,
			Description: "steps a request runs when it names none, fewer being faster and rougher"}),
		{Name: "step_execution", Label: "Stop cancelled requests", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "true", Group: groupServing, Advanced: true,
			Description: "run a request step by step, so one whose caller left stops between steps instead of holding the device to its end"},
		placeholder("the checkpoint's", &v1.Param{Name: "dtype", Label: "Weight type", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"", "float32", "float16", "bfloat16"}, Group: groupMemory,
			Description: "type the first stage's weights run in. Half precision halves a float32 checkpoint on the device and more than doubles its speed"}),
		placeholder("the deploy config's", &v1.Param{Name: "gpu_memory_utilization", Label: "GPU memory fraction", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0.05, Max: 1, Step: 0.01, Group: groupMemory, Advanced: true,
			Description: "share of the device the first stage takes when it runs under vLLM's engine. A diffusion stage takes what it uses and ignores it"}),
		placeholder("the one vLLM-Omni ships for the model", &v1.Param{Name: "deploy_config", Label: "Deploy config", Type: v1.ParamType_PARAM_TYPE_PATH, Group: groupStages, Advanced: true,
			Description: "a deploy config of your own, which the settings here are laid over"}),
		{Name: "stage_overrides", Label: "Stage overrides", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupStages, Advanced: true,
			Description: "a JSON object of settings by stage over the deploy config, such as {\"1\":{\"max_num_seqs\":2}}"},
		placeholder("300", &v1.Param{Name: "stage_init_timeout", Label: "Stage start timeout", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "seconds", Min: 1, Step: 30, Group: groupStages, Flag: "--stage-init-timeout", Advanced: true,
			Description: "how long one stage may take to start"}),
		{Name: "trust_remote_code", Label: "Trust remote code", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupModel, Flag: "--trust-remote-code", Advanced: true,
			Description: "run the modeling code a checkpoint ships"},
	}
}

// The model types an install serves, each with the deploy config it starts the type from, empty for a type it
// resolves by the checkpoint. Nil for an install whose probe recorded none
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

// The deploy config a launch's settings are laid over: the one the launch names, else the one the install ships
// for the checkpoint's model type, empty when the install's probe names none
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
	for _, kind := range []string{meta["model_type"], speech.FamilyOf(meta)} {
		if file := models[strings.TrimSpace(kind)]; file != "" {
			return filepath.Join(dir, file)
		}
	}
	return ""
}

// Refuses a checkpoint whose model type the install's probe lists no pipeline for, before a process is started
// to find it out. A launch naming a deploy config of its own names its pipeline there
func omniServes(in Launch, named string) error {
	models := omniModels(in.InstallRecord)
	kind := strings.TrimSpace(in.Descriptor.GetMetadata()["model_type"])
	if models == nil || kind == "" || named != "" {
		return nil
	}
	if _, ok := models[kind]; ok {
		return nil
	}
	return fmt.Errorf("%w: this vLLM-Omni %s has no pipeline for model type %s. Upgrade the install, or name a deploy config that does", ErrParam, in.InstallRecord.GetFacts()[factOmniVersion], kind)
}

func (r VLLMOmni) Launch(in Launch) (*Command, error) {
	prepared := in.Artifacts["prepared_dir"]
	if prepared == "" {
		return nil, fmt.Errorf("%w: the store gave no prepared directory to lay the checkpoint and its parts out in", ErrParam)
	}
	p := in.Params.Clone()
	if p.Str("served_model_name") == "" {
		p["served_model_name"] = in.Name
	}
	// A family whose cost was measured runs the slot count measured with it, any other its deploy config's own
	if cost, measured := omniCostOf(in.Descriptor); measured && p.Int("max_num_seqs") <= 0 {
		p["max_num_seqs"] = cost.Seqs
	}
	named := p.Str("deploy_config")
	if err := omniServes(in, named); err != nil {
		return nil, err
	}
	dir := filepath.Join(prepared, omniModelDir)
	if err := omniLayout(dir, in); err != nil {
		return nil, err
	}
	// The first stage's settings, the ones a launch sets over the deploy config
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
	if steps <= 0 {
		steps = int64(speech.Of(speech.FamilyOf(in.Descriptor.GetMetadata())).Steps)
	}
	stepwise := true
	if v, set := p["step_execution"].(bool); set {
		stepwise = v
	}
	args := []string{"serve", dir, "--omni", "--host", in.Host, "--port", strconv.Itoa(in.Port)}
	overrides := p.Str("stage_overrides")
	delete(p, "stage_overrides")
	delete(p, "deploy_config")
	flags, env, emitted := Flags(r.Params(), p)
	// A step count only reaches the speech endpoint through a deploy config, so the launch writes one over the
	// config the model starts from. Without one to start from the stage's settings ride as overrides, which take
	// no step count, and a request then runs whole since stepping needs the count
	if base := omniBase(in, named); base != "" {
		file := filepath.Join(prepared, omniDeployFile)
		if err := omniDeploy(file, base, stage, steps); err != nil {
			return nil, err
		}
		args = append(args, "--deploy-config", file)
		emitted["deploy_config"] = file
		if steps > 0 {
			emitted["num_inference_steps"] = strconv.FormatInt(steps, 10)
		}
		if stepwise && steps > 0 {
			args = append(args, "--step-execution")
		}
		emitted["step_execution"] = strconv.FormatBool(stepwise && steps > 0)
	} else {
		if p.Int("num_inference_steps") > 0 {
			return nil, fmt.Errorf("%w: num_inference_steps is set through a deploy config, and this install names none for the model. Set deploy_config to one", ErrParam)
		}
		merged, err := omniOverrides(overrides, stage)
		if err != nil {
			return nil, err
		}
		overrides = merged
		emitted["step_execution"] = "false"
		delete(emitted, "num_inference_steps")
	}
	if overrides != "" {
		args = append(args, "--stage-overrides", overrides)
		emitted["stage_overrides"] = overrides
	}
	// The loader reaches for the hub when a file is not in the directory. Offline, it fails at once and says which
	env["HF_HUB_OFFLINE"] = "1"
	env["TRANSFORMERS_OFFLINE"] = "1"
	// The plugin colours its log whatever it writes to, which no reader of the log wants
	env["VLLM_LOGGING_COLOR"] = "0"
	// The server keeps a voice store of its own under the home directory unless told where
	env["SPEAKER_SAMPLES_DIR"] = filepath.Join(prepared, omniSpeakersDir)
	devices, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	pinEnv(env, devices)
	return &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted, Devices: devices, Port: in.Port}, nil
}

// The stage overrides a launch passes when it has no deploy config to write its settings into: the launch's own
// JSON with the first stage's settings under the ones it already names
func omniOverrides(given string, stage map[string]any) (string, error) {
	if strings.TrimSpace(given) == "" && len(stage) == 0 {
		return "", nil
	}
	all := map[string]map[string]any{}
	if strings.TrimSpace(given) != "" {
		if err := json.Unmarshal([]byte(given), &all); err != nil {
			return "", fmt.Errorf("%w: stage_overrides is not a JSON object of settings by stage: %v", ErrParam, err)
		}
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
		return "", err
	}
	return string(out), nil
}

func (VLLMOmni) Prepares(string) bool             { return false }
func (VLLMOmni) Prepare(Launch) (*Command, error) { return nil, nil }
func (VLLMOmni) PrepareTimeout() time.Duration    { return 0 }

// A speech checkpoint answered health within half a minute of its launch, and an omni model of tens of billions
// of weights takes the minutes any checkpoint of its size does
func (VLLMOmni) Health() Health {
	return Health{Path: "/health", Interval: 2 * time.Second, SlowAfter: 10 * time.Minute}
}
func (VLLMOmni) StopGrace() time.Duration { return 30 * time.Second }
func (VLLMOmni) Triage() []triage.Set     { return []triage.Set{triage.VLLMOmni{}} }

// What the install probe runs in the install's Python: the plugin's version from its package metadata, the directory
// of the deploy configs beside its code, and each model type its registry holds with the deploy config the type's
// pipeline starts from. Importing the registry imports vLLM, which takes ten seconds or more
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

// What the line of the probe's answer starts with, the imports before it printing lines of their own
const omniProbeMark = "nebu-omni "

// Reads the probe's answer into the facts it records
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

// A stage under vLLM's engine logs the weights it loaded as vLLM does, Model loading took 12.34 GiB. A diffusion
// stage, as a speech checkpoint's is, logs no size at all
func (VLLMOmni) Measure(lines []string) []*v1.Measurement {
	var m measurements
	for _, line := range lines {
		if n, ok := bytesAfter(line, "Model loading took "); ok {
			m.add("device.weights", n, line)
		}
	}
	return m.list
}
