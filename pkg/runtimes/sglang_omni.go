package runtimes

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/estimate"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/triage"
)

// SGLangOmni serves speech and transcription models through SGLang's Omni pipelines on NVIDIA GPUs.
type SGLangOmni struct{}

func (SGLangOmni) ID() string   { return "sglang-omni" }
func (SGLangOmni) Name() string { return "SGLang-Omni" }
func (SGLangOmni) Description() string {
	return "Serves speech and transcription models through SGLang's Omni pipelines on NVIDIA GPUs"
}

// Its loaders read safetensors and torch checkpoints.
func (SGLangOmni) Formats() []string  { return []string{"safetensors", "diffusion"} }
func (SGLangOmni) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_SPEECH }

// Its pipelines speak or transcribe, by the model.
func (SGLangOmni) Kinds() []v1.ModelKind {
	return []v1.ModelKind{v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
}

func (SGLangOmni) API() v1.ApiFlavor { return v1.ApiFlavor_API_FLAVOR_OPENAI }
func (SGLangOmni) Requirements() []string {
	return []string{"an NVIDIA GPU"}
}

func (SGLangOmni) Unmet(h *v1.HostProfile) []string {
	if host.HasVendor(h, "nvidia") {
		return nil
	}
	return []string{"an NVIDIA GPU"}
}

func (SGLangOmni) Methods() []Method {
	return []Method{
		{ID: "adopt", Description: "Use an installed sgl-omni", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"sgl-omni"}},
		{ID: "source", Description: "Install sglang-omni from PyPI or its repository in a virtual environment using Python downloaded by uv", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "sglang-omni"},
	}
}

func (SGLangOmni) Params() []*v1.Param {
	seconds := func(name, label, env, description string) *v1.Param {
		return &v1.Param{Name: name, Label: label, Type: v1.ParamType_PARAM_TYPE_INT, Unit: "seconds", Min: 1, Step: 60, Group: "Start", Env: env, Advanced: true, Placeholder: "600", Description: description}
	}
	return []*v1.Param{
		{Name: "served_model_name", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: "Identity", Flag: "--model-name", Placeholder: "Launch name"},
		{Name: "config", Label: "Pipeline config", Type: v1.ParamType_PARAM_TYPE_PATH, Group: "Pipeline", Flag: "--config", Advanced: true, Placeholder: "Pipeline default",
			Description: "Pipeline configuration file that overrides the server default"},
		{Name: "pipeline_overrides", Label: "Pipeline overrides", Type: v1.ParamType_PARAM_TYPE_STRING, Group: "Pipeline", Advanced: true,
			Description: "JSON settings using SGLang's dotted configuration keys, for example {\"enable_deterministic_inference\":true,\"tts_engine.engine.max_running_requests\":1}"},
		{Name: "mem_fraction_static", Label: "Static memory fraction", Type: v1.ParamType_PARAM_TYPE_FLOAT, Min: 0.05, Max: 1, Step: 0.01, Group: "Memory", Flag: "--mem-fraction-static", Placeholder: "SGLang default",
			Description: "Fraction of device memory reserved for weights and cache in each engine stage"},
		seconds("startup_timeout", "Stage start timeout", "SGLANG_OMNI_STARTUP_TIMEOUT", "Maximum startup time for each stage"),
		seconds("warmup_timeout", "Warmup timeout", "SGLANG_OMNI_WARMUP_TIMEOUT", "Maximum time for warmup requests"),
	}
}

func (r SGLangOmni) Launch(in Launch) (*Command, error) {
	prepared := in.Artifacts["prepared_dir"]
	p := in.Params.Clone()
	if p.Str("served_model_name") == "" {
		p["served_model_name"] = in.Name
	}
	// Preserve the repository layout, then launch from the selected weight group's directory.
	dir := in.Model.GetPath()
	if prepared != "" && in.Model != nil {
		root := filepath.Join(prepared, omniModelDir, path.Base(in.Model.GetRepo()))
		if err := repoLayout(root, in); err != nil {
			return nil, err
		}
		dir = filepath.Join(root, filepath.FromSlash(storedDir(in.Model)))
	}
	args := []string{"serve", "--model-path", dir, "--host", in.Host, "--port", strconv.Itoa(in.Port)}
	overrides, err := sglOverrides(p.Str("pipeline_overrides"))
	if err != nil {
		return nil, err
	}
	args = append(args, overrides...)
	flags, env, emitted := Flags(r.Params(), p)
	// Fail on a taken port instead of moving to another
	env["SGLANG_OMNI_STRICT_PORT"] = "1"
	if prepared != "" {
		env["SPEAKER_SAMPLES_DIR"] = filepath.Join(prepared, omniSpeakersDir)
	}
	// Print each failure on one line
	env["TYPER_USE_RICH"] = "0"
	env["PYTHONUNBUFFERED"] = "1"
	devices, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	pinEnv(env, devices)
	return &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted, Devices: devices, Port: in.Port}, nil
}

// SGLang accepts pipeline-specific options as dotted key/value arguments.
func sglOverrides(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &values); err != nil || values == nil {
		return nil, fmt.Errorf("%w: pipeline overrides must be a JSON object", ErrParam)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var args []string
	for _, key := range keys {
		value := string(values[key])
		// A string is given bare, as the server's own flags take one
		if len(value) > 0 && value[0] == '"' {
			_ = json.Unmarshal(values[key], &value)
		}
		args = append(args, "--"+key, value)
	}
	return args, nil
}

func (SGLangOmni) Prepares(string) bool             { return false }
func (SGLangOmni) Prepare(Launch) (*Command, error) { return nil, nil }
func (SGLangOmni) PrepareTimeout() time.Duration    { return 0 }

// Health answers 503 until the warmup is done.
func (SGLangOmni) Health() Health {
	return Health{Path: "/health", Interval: 2 * time.Second, SlowAfter: 20 * time.Minute}
}
func (SGLangOmni) StopGrace() time.Duration { return 30 * time.Second }
func (SGLangOmni) Triage() []triage.Set     { return []triage.Set{triage.SGLangOmni{}} }

// The JSON schema of the install's speech request.
const factSGLSpeech = "speech_request"

const sglSpeechProbe = "import json; from sglang_omni.serve.protocol import CreateSpeechRequest as R; print(json.dumps(R.model_json_schema(), separators=(',', ':')))"

// The command has no version flag, so the version is the package's.
func (SGLangOmni) Probes() []Probe {
	return []Probe{
		{Key: "version", Command: pythonOf, Args: []string{"-c", "import importlib.metadata as m; print(m.version('sglang-omni'))"}, Timeout: time.Minute, Parse: versionField},
		{Key: factSGLSpeech, Command: pythonOf, Args: []string{"-c", sglSpeechProbe}, Timeout: time.Minute, Parse: jsonLine},
	}
}

// The last line of a probe's output that is a JSON object.
func jsonLine(output string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); strings.HasPrefix(line, "{") && json.Valid([]byte(line)) {
			return line, true
		}
	}
	return "", false
}

func (SGLangOmni) Measure([]string) []*v1.Measurement { return nil }

func (SGLangOmni) Policy() *estimate.Policy {
	policy := omniPolicy(omniOverheadBytes, "Estimated runtime overhead: 3 GiB. Actual memory use depends on the pipeline.")
	policy.Margin = 0.1
	policy.States = func(*estimate.Scope) []*v1.ParamState {
		return []*v1.ParamState{bounds("mem_fraction_static", 0.05, 1, 0.01)}
	}
	return policy
}
