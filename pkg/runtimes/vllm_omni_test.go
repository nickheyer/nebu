package runtimes

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/pkg/blueprint"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
	"google.golang.org/protobuf/proto"
)

// What the install probe answered on vllm-omni 0.32.0, the environment's own path replaced by a neutral one
func omniProbeAnswer(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "vllm_omni_probe.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// An install record carrying the facts the probe's real answer gives
func omniInstall(t *testing.T) *v1.Install {
	t.Helper()
	facts := omniFacts("some import said a word first\n" + omniProbeAnswer(t))
	if facts == nil {
		t.Fatal("the probe's answer did not parse")
	}
	return &v1.Install{Id: "omni", Path: "/opt/omni/venv/bin/vllm", Facts: facts}
}

// A stored group whose files are on disk under a directory of its own, as a pull leaves one
func storedGroup(t *testing.T, root, repo, group string, files ...string) *v1.StoredModel {
	t.Helper()
	dir := filepath.Join(root, repo, group)
	m := &v1.StoredModel{SourceId: "hf", Repo: repo, Group: group, FormatId: "safetensors", Path: dir}
	for _, name := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(group+"/"+name), 0o644); err != nil {
			t.Fatal(err)
		}
		m.Artifacts = append(m.Artifacts, &v1.StoredArtifact{Artifact: &v1.Artifact{Path: name}, Path: p})
	}
	return m
}

// OmniVoice as a pull stores it: the checkpoint, the codec beside it, and the descriptor that names the codec's directory
func omniVoiceStored(t *testing.T) (*v1.StoredModel, *v1.StoredModel, *v1.Descriptor) {
	t.Helper()
	root := t.TempDir()
	model := storedGroup(t, root, "k2-fsa/OmniVoice", "default", "model.safetensors", "config.json", "tokenizer.json", "tokenizer_config.json", "chat_template.jinja")
	part := storedGroup(t, root, "k2-fsa/OmniVoice", "audio_tokenizer", "model.safetensors", "config.json", "preprocessor_config.json")
	part.Bytes = 805668365
	part.Descriptor_ = &v1.Descriptor{Group: "audio_tokenizer", Kind: v1.ModelKind_MODEL_KIND_COMPONENT, TotalBytes: 805602212, Metadata: map[string]string{speech.KeyPartOf: "default"}}
	d := &v1.Descriptor{
		FormatId: "safetensors", Group: "default", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Architecture: "OmniVoice", TotalBytes: 2450309184,
		Precision: &v1.Precision{Bits: 32},
		Params:    map[string]float64{"n_layer": 28, "n_embd": 1024},
		Groups:    []*v1.TensorGroup{{Id: "embedding", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 621264896}, {Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Bytes: 1761865728}, {Id: "other", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Layer: -1, Bytes: 67178560}},
		Metadata:  map[string]string{"model_type": "omnivoice", speech.KeyFamily: "omnivoice", speech.KeySampleRate: "24000", speech.KeyParts: "audio_tokenizer"},
	}
	model.Descriptor_ = d
	return model, part, d
}

// The launch of OmniVoice as stored, on the probed install, with what the launch sets
func omniLaunch(t *testing.T, set map[string]string) (Launch, string) {
	t.Helper()
	model, part, d := omniVoiceStored(t)
	params, err := Resolve(VLLMOmni{}, set)
	if err != nil {
		t.Fatal(err)
	}
	prepared := t.TempDir()
	return Launch{
		Name: "voice", Params: params, Artifacts: map[string]string{"weights_dir": model.GetPath(), "prepared_dir": prepared},
		Host: "127.0.0.1", Port: 8091, Install: Install{Path: "/opt/omni/venv/bin/vllm"}, InstallRecord: omniInstall(t),
		Descriptor: d, Model: model, Stored: []*v1.StoredModel{part, {SourceId: "hf", Repo: "someone/else", Group: "audio_tokenizer"}},
	}, prepared
}

// Where a link in the launch directory points
func linked(t *testing.T, dir string, name ...string) string {
	t.Helper()
	target, err := os.Readlink(filepath.Join(append([]string{dir}, name...)...))
	if err != nil {
		t.Fatal(err)
	}
	return target
}

// The probe's real answer becomes the plugin's version, where its deploy configs are, and the model types it
// serves with the deploy config each starts from
func TestOmniProbeFacts(t *testing.T) {
	in := omniInstall(t)
	if in.GetFacts()[factOmniVersion] != "0.32.0" || in.GetFacts()[factOmniDeploy] != "/opt/omni/venv/lib/python3.12/site-packages/vllm_omni/deploy" {
		t.Fatalf("facts %v", in.GetFacts())
	}
	models := omniModels(in)
	// A resolver's pipeline names its file like any other, and a type with no file of its own is still served
	if len(models) != 77 || models["omnivoice"] != "omnivoice.yaml" || models["qwen3_tts"] != "qwen3_tts.yaml" || models["cosyvoice3"] != "cosyvoice3.yaml" || models["breeze"] != "breeze_tts_2.yaml" {
		t.Fatalf("models %d %v", len(models), models)
	}
	if file, served := models["qwen3_omni_moe"]; !served || file != "" {
		t.Fatalf("a served type without a deploy config of its own: %q %v", file, served)
	}
	if omniFacts("vllm 0.32.0\nno answer here") != nil || omniFacts(omniProbeMark+"{not json") != nil {
		t.Fatal("an answer that does not parse records nothing")
	}
	if omniModels(&v1.Install{}) != nil {
		t.Fatal("an install that was not probed lists no model")
	}
	probes := (VLLMOmni{}).Probes()
	if v, ok := probes[0].Parse("0.32.0\n"); !ok || v != "0.32.0" {
		t.Fatalf("version %q %v", v, ok)
	}
	if !slices.Equal(probes[1].Keys, []string{factOmniVersion, factOmniDeploy, factOmniModels}) || probes[1].Command == nil || !strings.Contains(probes[1].Args[1], omniProbeMark) {
		t.Fatalf("the probe owns its three facts and runs in the install's Python: %+v", probes[1].Keys)
	}
}

// The command is the one that served OmniVoice: the launch directory, --omni, a deploy config of the launch's
// own, per step execution, and an environment that keeps the server offline, plain and inside the store
func TestOmniLaunchCommand(t *testing.T) {
	in, prepared := omniLaunch(t, nil)
	cmd, err := (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	dir, deploy := filepath.Join(prepared, "model"), filepath.Join(prepared, "deploy.yaml")
	want := []string{"serve", dir, "--omni", "--host", "127.0.0.1", "--port", "8091", "--deploy-config", deploy, "--step-execution", "--served-model-name", "voice"}
	if cmd.Command != "/opt/omni/venv/bin/vllm" || !slices.Equal(cmd.Args, want) || cmd.Port != 8091 {
		t.Fatalf("command %s %v", cmd.Command, cmd.Args)
	}
	for k, v := range map[string]string{"HF_HUB_OFFLINE": "1", "TRANSFORMERS_OFFLINE": "1", "VLLM_LOGGING_COLOR": "0", "SPEAKER_SAMPLES_DIR": filepath.Join(prepared, "speakers")} {
		if cmd.Env[k] != v {
			t.Fatalf("env %s = %q, want %q", k, cmd.Env[k], v)
		}
	}
	for k, v := range map[string]string{"served_model_name": "voice", "max_num_seqs": "4", "num_inference_steps": "32", "step_execution": "true", "deploy_config": deploy} {
		if cmd.Params[k] != v {
			t.Fatalf("recorded %s = %q, want %q: %v", k, cmd.Params[k], v, cmd.Params)
		}
	}
	if (VLLMOmni{}).Capacity(cmd.Params) != 4 {
		t.Fatalf("capacity %d", (VLLMOmni{}).Capacity(cmd.Params))
	}
	body, err := os.ReadFile(deploy)
	if err != nil {
		t.Fatal(err)
	}
	wantDeploy := "# Written by nebu at launch: the settings of this launch over the deploy config the model starts from\n" +
		"base_config: \"/opt/omni/venv/lib/python3.12/site-packages/vllm_omni/deploy/omnivoice.yaml\"\n" +
		"stages:\n  - stage_id: 0\n    max_num_seqs: 4\n    default_sampling_params:\n      num_inference_steps: 32\n"
	if string(body) != wantDeploy {
		t.Fatalf("deploy config:\n%s", body)
	}
}

// The launch directory holds a link to each of the checkpoint's files where its repository had it and to each of
// the part's under the part's subdirectory, and a later launch leaves what is right and removes what is not
func TestOmniLaunchLaysOutCheckpointAndParts(t *testing.T) {
	in, prepared := omniLaunch(t, nil)
	if _, err := (VLLMOmni{}).Launch(in); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(prepared, "model")
	for _, name := range []string{"model.safetensors", "config.json", "tokenizer.json", "tokenizer_config.json", "chat_template.jinja"} {
		if got, want := linked(t, dir, name), filepath.Join(in.Model.GetPath(), name); got != want {
			t.Fatalf("%s links to %s, want %s", name, got, want)
		}
	}
	part := in.Stored[0]
	for _, name := range []string{"model.safetensors", "config.json", "preprocessor_config.json"} {
		if got, want := linked(t, dir, "audio_tokenizer", name), filepath.Join(part.GetPath(), name); got != want {
			t.Fatalf("audio_tokenizer/%s links to %s, want %s", name, got, want)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "audio_tokenizer", "config.json")); err != nil || string(data) != "audio_tokenizer/config.json" {
		t.Fatalf("the loader reads the part's own config through the link: %q %v", data, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 6 {
		t.Fatalf("the directory holds the checkpoint's five files and the part's directory, got %d", len(entries))
	}
	// What an earlier layout left behind goes, and a link that is right is not remade
	stale := filepath.Join(dir, "old_part", "model.safetensors")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stray.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(filepath.Join(dir, "model.safetensors"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (VLLMOmni{}).Launch(in); err != nil {
		t.Fatal(err)
	}
	after, err := os.Lstat(filepath.Join(dir, "model.safetensors"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("a link that already points right is left in place")
	}
	for _, gone := range []string{stale, filepath.Dir(stale), filepath.Join(dir, "stray.bin")} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s outlived the layout: %v", gone, err)
		}
	}
}

// A part the checkpoint's repository lists and the store lacks refuses the launch before a process starts, with
// the pull that fetches it, and so does a model type the install has no pipeline for
func TestOmniLaunchRefusesWhatWouldFail(t *testing.T) {
	in, _ := omniLaunch(t, nil)
	in.Stored = in.Stored[1:]
	_, err := (VLLMOmni{}).Launch(in)
	if err == nil || !strings.Contains(err.Error(), "default loads audio_tokenizer from its repository, which is not stored") || !strings.Contains(err.Error(), "Pull k2-fsa/OmniVoice again without alone") {
		t.Fatalf("a missing part: %v", err)
	}
	in, _ = omniLaunch(t, nil)
	in.Descriptor.Metadata["model_type"] = "some_new_tts"
	_, err = (VLLMOmni{}).Launch(in)
	if err == nil || !strings.Contains(err.Error(), "this vLLM-Omni 0.32.0 has no pipeline for model type some_new_tts") {
		t.Fatalf("an unserved model type: %v", err)
	}
	in, _ = omniLaunch(t, nil)
	in.Artifacts = map[string]string{}
	if _, err := (VLLMOmni{}).Launch(in); err == nil || !strings.Contains(err.Error(), "prepared directory") {
		t.Fatalf("no prepared directory: %v", err)
	}
	in, _ = omniLaunch(t, nil)
	in.Model = nil
	if _, err := (VLLMOmni{}).Launch(in); err == nil {
		t.Fatal("a launch without its stored checkpoint has nothing to lay out")
	}
}

// What a launch sets rides in its deploy config over the one the model starts from, its own or the install's
func TestOmniLaunchSettings(t *testing.T) {
	in, prepared := omniLaunch(t, map[string]string{"max_num_seqs": "2", "num_inference_steps": "16", "dtype": "float16", "gpu_memory_utilization": "0.5",
		"deploy_config": "/etc/nebu/omnivoice.yaml", "stage_overrides": `{"1":{"max_num_seqs":2}}`, "stage_init_timeout": "600", "trust_remote_code": "true", "served_model_name": "narrator"})
	cmd, err := (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(cmd.Args, " ")
	for _, want := range []string{"--deploy-config " + filepath.Join(prepared, "deploy.yaml"), "--step-execution", `--stage-overrides {"1":{"max_num_seqs":2}}`, "--stage-init-timeout 600", "--trust-remote-code", "--served-model-name narrator"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args lack %q: %s", want, args)
		}
	}
	body, err := os.ReadFile(filepath.Join(prepared, "deploy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"base_config: \"/etc/nebu/omnivoice.yaml\"\n", "    dtype: \"float16\"\n", "    gpu_memory_utilization: 0.5\n", "    max_num_seqs: 2\n", "      num_inference_steps: 16\n"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("deploy config lacks %q:\n%s", want, body)
		}
	}
	if cmd.Params["max_num_seqs"] != "2" || cmd.Params["num_inference_steps"] != "16" || cmd.Params["dtype"] != "float16" || (VLLMOmni{}).Capacity(cmd.Params) != 2 {
		t.Fatalf("recorded %v", cmd.Params)
	}
	// Stepping is a setting, and off leaves the step count in the deploy config all the same
	in, _ = omniLaunch(t, map[string]string{"step_execution": "false"})
	cmd, err = (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(cmd.Args, "--step-execution") || cmd.Params["step_execution"] != "false" || cmd.Params["num_inference_steps"] != "32" {
		t.Fatalf("stepping off: %v %v", cmd.Args, cmd.Params)
	}
}

// An install whose probe named no deploy config leaves nothing to write the step count into: the stage's settings
// ride as overrides under the launch's own, requests run whole, and a step count asked for is refused
func TestOmniLaunchWithoutADeployConfig(t *testing.T) {
	in, prepared := omniLaunch(t, map[string]string{"stage_overrides": `{"0":{"max_num_seqs":1,"enforce_eager":true},"1":{"devices":"1"}}`, "dtype": "float16"})
	in.InstallRecord = &v1.Install{Id: "bare", Path: "/usr/bin/vllm-omni"}
	cmd, err := (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(cmd.Args, " ")
	if strings.Contains(args, "--deploy-config") || strings.Contains(args, "--step-execution") {
		t.Fatalf("nothing to extend, nothing to step by: %s", args)
	}
	if !strings.Contains(args, `--stage-overrides {"0":{"dtype":"float16","enforce_eager":true,"max_num_seqs":1},"1":{"devices":"1"}}`) {
		t.Fatalf("the launch's own override stands and its settings join it: %s", args)
	}
	if cmd.Params["step_execution"] != "false" || cmd.Params["num_inference_steps"] != "" {
		t.Fatalf("recorded %v", cmd.Params)
	}
	if _, err := os.Stat(filepath.Join(prepared, "deploy.yaml")); !os.IsNotExist(err) {
		t.Fatalf("no deploy config is written: %v", err)
	}
	in.Params, err = Resolve(VLLMOmni{}, map[string]string{"num_inference_steps": "8"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (VLLMOmni{}).Launch(in); err == nil || !strings.Contains(err.Error(), "num_inference_steps is set through a deploy config") {
		t.Fatalf("a step count with nowhere to go: %v", err)
	}
	in.Params, err = Resolve(VLLMOmni{}, map[string]string{"stage_overrides": "not json"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (VLLMOmni{}).Launch(in); err == nil || !strings.Contains(err.Error(), "stage_overrides is not a JSON object") {
		t.Fatalf("overrides that do not parse: %v", err)
	}
	// A family nobody measured keeps its deploy config's slot count, so a bare install passes no override at all
	in, _ = omniLaunch(t, nil)
	in.InstallRecord = &v1.Install{Id: "bare"}
	in.Descriptor.Metadata[speech.KeyFamily] = "qwen2_5_omni"
	cmd, err = (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(cmd.Args, " "), "--stage-overrides") || cmd.Params["max_num_seqs"] != "" || (VLLMOmni{}).Capacity(cmd.Params) != 0 {
		t.Fatalf("an unmeasured family is left to its deploy config: %v %v", cmd.Args, cmd.Params)
	}
}

// The launch pins the devices its plan priced
func TestOmniLaunchPinsDevices(t *testing.T) {
	profile, plan := plannedHost()
	in, _ := omniLaunch(t, nil)
	in.Plan, in.Profile = plan, profile
	cmd, err := (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-b,GPU-c" || len(cmd.Devices) != 2 {
		t.Fatalf("pins %v devices %v", cmd.Env, cmd.Devices)
	}
}

// The plan counts the checkpoint, the part stored beside it, the server's idle footprint at its slot count, and
// what every slot's request adds at the longest text the family takes. Measured, OmniVoice at 4 slots held 5112 MiB
// idle and 6060 MiB with four requests of 500 characters running, which the plan must not come in under
func TestOmniPlanCountsPartsAndRequests(t *testing.T) {
	_, part, d := omniVoiceStored(t)
	policy := (VLLMOmni{}).Policy()
	host := &v1.HostProfile{
		Devices: []*v1.Device{{Id: "GPU-a", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia"}},
		Pools:   []*v1.MemoryPool{{Id: "GPU-a", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-a", TotalBytes: 12 << 30, FreeBytes: 12 << 30}, {Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 64 << 30, FreeBytes: 64 << 30}},
	}
	plan := func(set map[string]string, companions ...*v1.StoredModel) *v1.MemoryPlan {
		t.Helper()
		params, err := Assume(VLLMOmni{}, set)
		if err != nil {
			t.Fatal(err)
		}
		out, err := policy.Plan(estimate.Input{Descriptor: d, Host: host, Params: params, Companions: companions, Repo: "k2-fsa/OmniVoice"})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	device := func(p *v1.MemoryPlan) uint64 {
		var n uint64
		for _, pu := range p.GetPools() {
			if pu.GetKind() == v1.PoolKind_POOL_KIND_DEVICE {
				n += pu.GetUsedBytes()
			}
		}
		return n
	}
	const mib = 1 << 20
	weights, codec := uint64(2450309184), uint64(805602212)
	// 1500 MiB idle before any slot, 130 MiB a slot, and 500 characters at half a MiB each for every slot
	overhead := func(slots uint64) uint64 { return 1500*mib + slots*130*mib + slots*500*mib/2 }
	base := plan(nil, part)
	if got, want := device(base), weights+codec+overhead(4); got != want || base.GetVerdict() != v1.FitVerdict_FIT_VERDICT_FITS {
		t.Fatalf("four slots: %d bytes on the device, want %d, verdict %s", got, want, base.GetVerdict())
	}
	if mibs := device(base) / mib; mibs < 6060 || mibs > 6060+256 {
		t.Fatalf("the plan of %d MiB covers what four slots held under their longest requests, 6060 MiB, without a quarter GiB to spare", mibs)
	}
	// What requests add is kept apart from what the server holds at rest, which is what a launch measures when it
	// comes up: a correction learned then leaves the requests' share whole
	if base.GetServingBytes() != 4*500*mib/2 || estimate.IdleDevice(base) != weights+codec+1500*mib+4*130*mib {
		t.Fatalf("serving %d idle %d", base.GetServingBytes(), estimate.IdleDevice(base))
	}
	params4, _ := Assume(VLLMOmni{}, nil)
	learned, err := policy.Plan(estimate.Input{Descriptor: d, Host: host, Params: params4, Companions: []*v1.StoredModel{part}, Repo: "k2-fsa/OmniVoice", OverheadDelta: -13 * mib})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := device(learned), device(base)-13*mib; got != want || learned.GetServingBytes() != base.GetServingBytes() {
		t.Fatalf("a launch that came up 13 MiB under its idle plan: %d, want %d", got, want)
	}
	// Idle alone, the same figures cover what each slot count held: 4580, 4736, 5112 and 5492 MiB
	for slots, held := range map[uint64]uint64{1: 4580, 2: 4736, 4: 5112, 8: 5492} {
		if idle := (weights + codec + 1500*mib + slots*130*mib) / mib; idle < held || idle > held+256 {
			t.Fatalf("%d slots idle plan at %d MiB against %d held", slots, idle, held)
		}
	}
	if got, want := device(plan(map[string]string{"max_num_seqs": "8"}, part)), weights+codec+overhead(8); got != want {
		t.Fatalf("eight slots: %d, want %d", got, want)
	}
	// Without the part stored its bytes are not there to count, and the plan says what is missing
	if got, want := device(plan(nil)), weights+overhead(4); got != want {
		t.Fatalf("no part: %d, want %d", got, want)
	}
	params, _ := Assume(VLLMOmni{}, nil)
	in := estimate.Input{Descriptor: d, Host: host, Params: params, Repo: "k2-fsa/OmniVoice"}
	if missing := policy.MissingParts(in, plan(nil)); len(missing) != 1 || missing[0].Slot != blueprint.SlotPart {
		t.Fatalf("missing %v", missing)
	}
	in.Companions = []*v1.StoredModel{part}
	if missing := policy.MissingParts(in, base); len(missing) != 0 {
		t.Fatalf("nothing is missing with the part stored: %v", missing)
	}
	// A part of another repository, or a group beside the checkpoint that is no part of it, counts for nothing
	stranger := &v1.StoredModel{SourceId: "hf", Repo: "someone/else", Group: "audio_tokenizer", Bytes: 1 << 30}
	if got := device(plan(nil, part, stranger)); got != device(base) {
		t.Fatalf("another repository's group was counted: %d", got)
	}
	// Half precision halves the checkpoint, leaves the codec whole and trims what the server holds idle, as it
	// measured: 3700 MiB idle at four slots and 3472 at two
	half := plan(map[string]string{"dtype": "float16"}, part)
	if got, want := device(half), weights/2+codec+overhead(4)-190*mib-4*16*mib; got != want {
		t.Fatalf("float16: %d, want %d", got, want)
	}
	for slots, held := range map[string]uint64{"2": 3472, "4": 3700} {
		p := plan(map[string]string{"dtype": "float16", "max_num_seqs": slots}, part)
		if idle := estimate.IdleDevice(p) / mib; idle < held || idle > held+16 {
			t.Fatalf("float16 at %s slots plans %d MiB idle against %d held", slots, idle, held)
		}
	}
	// A checkpoint already stored at half precision has nothing to halve
	stored16 := proto.Clone(d).(*v1.Descriptor)
	stored16.Precision = &v1.Precision{Bits: 16}
	params16, _ := Assume(VLLMOmni{}, map[string]string{"dtype": "float16"})
	same, err := policy.Plan(estimate.Input{Descriptor: stored16, Host: host, Params: params16, Companions: []*v1.StoredModel{part}, Repo: "k2-fsa/OmniVoice"})
	if err != nil {
		t.Fatal(err)
	}
	if device(same) != device(base) {
		t.Fatalf("a half precision checkpoint run at half: %d, want %d", device(same), device(base))
	}
	if policy.PlanWarning(in, base) != "" {
		t.Fatalf("a measured family warns of nothing: %q", policy.PlanWarning(in, base))
	}
	// A part that landed without a descriptor counts at the size of its files
	bare := &v1.StoredModel{SourceId: "hf", Repo: "k2-fsa/OmniVoice", Group: "audio_tokenizer", Bytes: 805668365}
	if got, want := device(plan(nil, bare)), weights+bare.GetBytes()+overhead(4); got != want {
		t.Fatalf("a part with no descriptor: %d, want %d", got, want)
	}
}

// A family nobody measured is planned at the plugin's own slot count with vLLM's usual overhead, and says so
func TestOmniPlanOfAnUnmeasuredFamily(t *testing.T) {
	_, _, d := omniVoiceStored(t)
	d.Metadata[speech.KeyFamily] = "qwen2_5_omni"
	delete(d.Metadata, speech.KeyParts)
	policy := (VLLMOmni{}).Policy()
	host := &v1.HostProfile{
		Devices: []*v1.Device{{Id: "GPU-a", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia"}},
		Pools:   []*v1.MemoryPool{{Id: "GPU-a", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-a", TotalBytes: 24 << 30, FreeBytes: 24 << 30}},
	}
	params, err := Assume(VLLMOmni{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := estimate.Input{Descriptor: d, Host: host, Params: params}
	plan, err := policy.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	var used uint64
	for _, pu := range plan.GetPools() {
		used += pu.GetUsedBytes()
	}
	if want := uint64(2450309184) + 3<<30; used != want {
		t.Fatalf("plan %d, want %d", used, want)
	}
	if w := policy.PlanWarning(in, plan); !strings.Contains(w, "qwen2_5_omni") || !strings.Contains(w, "not measured") {
		t.Fatalf("warning %q", w)
	}
}

// What the speech endpoint takes follows the family of the checkpoint the launch serves
func TestOmniSpeechTraits(t *testing.T) {
	var _ SpeechServer = VLLMOmni{}
	rt := VLLMOmni{}
	_, _, d := omniVoiceStored(t)
	omni := rt.Speech(nil, d)
	// OmniVoice as observed: a clip with its words, a description, a language, a seed and extra params are taken,
	// nothing streams, no voice has a name, pcm comes at 24 kHz, and a text over 500 characters is the gateway's to cut
	if omni == nil || !omni.Reference || !omni.Transcript || !omni.Instructions || !omni.Language || !omni.Seeds || !omni.Extras || omni.Streams || omni.AnyVoice || len(omni.Presets) != 0 || omni.Rate != 24000 || omni.MaxInput != 500 || omni.Always != nil {
		t.Fatalf("omnivoice traits %+v", omni)
	}
	// A step count below one fails inside the engine, so the gateway is told the least it may be
	if len(omni.Least) != 1 || omni.Least["num_inference_steps"] != 1 {
		t.Fatalf("least %v", omni.Least)
	}
	if !slices.Equal(omni.Formats, []string{"wav", "pcm", "flac", "mp3", "opus"}) || omni.Encodes("aac") || !omni.Encodes("opus") {
		t.Fatalf("formats %v", omni.Formats)
	}
	omni.Formats[0] = "changed"
	if rt.Speech(nil, d).Formats[0] != "wav" {
		t.Fatal("traits handed out have a list of their own")
	}
	custom := rt.Speech(nil, &v1.Descriptor{Metadata: map[string]string{speech.KeyFamily: "qwen3_tts_custom_voice", speech.KeySampleRate: "24000", speech.KeyPresets: "aiden,ryan,vivian"}})
	if custom.Reference || custom.Transcript || !custom.Instructions || !custom.Streams || custom.AnyVoice || !slices.Equal(custom.Presets, []string{"aiden", "ryan", "vivian"}) || custom.Always["task_type"] != "CustomVoice" || custom.MaxInput != 0 || custom.Least != nil {
		t.Fatalf("custom voice traits %+v", custom)
	}
	base := rt.Speech(nil, &v1.Descriptor{Metadata: map[string]string{speech.KeyFamily: "qwen3_tts_base", speech.KeySampleRate: "24000"}})
	if !base.Reference || !base.Transcript || base.Instructions || base.Always["task_type"] != "Base" || len(base.Presets) != 0 {
		t.Fatalf("base traits %+v", base)
	}
	other := rt.Speech(nil, &v1.Descriptor{Metadata: map[string]string{speech.KeyFamily: "qwen2_5_omni"}})
	if !other.Reference || other.Transcript || !other.Instructions || !other.AnyVoice || other.Streams || other.Rate != 0 || other.MaxInput != 0 || other.Always != nil {
		t.Fatalf("a family of no row is given what it is asked and names no rate: %+v", other)
	}
	if rt.Speech(nil, &v1.Descriptor{Kind: v1.ModelKind_MODEL_KIND_LANGUAGE}) != nil || rt.Speech(nil, nil) != nil {
		t.Fatal("a model that does not speak has no speech endpoint")
	}
}

// Every launch speaks, and only a checkpoint with a thinker beside its talker also chats
func TestOmniCapabilities(t *testing.T) {
	var _ AudioServer = VLLMOmni{}
	rt := VLLMOmni{}
	in, _ := omniLaunch(t, nil)
	in.Profile, in.Plan = plannedHost()
	inv, err := rt.Inventory(in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inv.GetModalities(), []string{ModalitySpeech}) {
		t.Fatalf("a launch that only speaks: %v", inv.GetModalities())
	}
	caps, chats := rt.Audio(nil, inv)
	if !slices.Equal(caps, []string{CapabilitySpeech}) || chats {
		t.Fatalf("OmniVoice serves speech and no chat: %v %v", caps, chats)
	}
	in.Descriptor.Metadata[speech.KeyChats] = "true"
	inv, err = rt.Inventory(in, nil)
	if err != nil {
		t.Fatal(err)
	}
	caps, chats = rt.Audio(nil, inv)
	if !slices.Equal(inv.GetModalities(), []string{"text", ModalitySpeech}) || !slices.Equal(caps, []string{CapabilitySpeech}) || !chats {
		t.Fatalf("an omni checkpoint speaks and chats: %v %v %v", inv.GetModalities(), caps, chats)
	}
	if inv.GetQuantization() != "" {
		t.Fatalf("a checkpoint that names no precision is given none: %q", inv.GetQuantization())
	}
	if half, err := rt.Inventory(in, map[string]string{"dtype": "float16"}); err != nil || half.GetQuantization() != "float16" {
		t.Fatalf("the type a launch runs in is the one it reports: %v %v", half.GetQuantization(), err)
	}
	if caps, chats := rt.Audio(nil, nil); !slices.Equal(caps, []string{CapabilitySpeech}) || chats {
		t.Fatalf("with no inventory it still speaks: %v %v", caps, chats)
	}
}

// The health answer vLLM-Omni gives once its engine is dead or two requests in a row have failed is final, the
// only answer that is: a refused connection, a busy server and a healthy one are each waited on
func TestOmniFinalHealth(t *testing.T) {
	var final HealthFinal = VLLMOmni{}
	why, is := final.FinalHealth(http.StatusServiceUnavailable, `{"status":"unhealthy"}`)
	if !is || !strings.Contains(why, "restarted") {
		t.Fatalf("the breaker's answer: %q %v", why, is)
	}
	if _, is := final.FinalHealth(http.StatusServiceUnavailable, `{"status":"unhealthy","reason":"No engine initialized"}`); !is {
		t.Fatal("a server with no engine never serves either")
	}
	for _, c := range []struct {
		status int
		body   string
	}{{http.StatusOK, `{"status":"healthy"}`}, {http.StatusServiceUnavailable, "busy"}, {http.StatusInternalServerError, `{"status":"unhealthy"}`}, {http.StatusBadGateway, ""}} {
		if why, is := final.FinalHealth(c.status, c.body); is || why != "" {
			t.Fatalf("%d %q is not final: %q", c.status, c.body, why)
		}
	}
	for _, rt := range []Runtime{LlamaCpp{}, VLLM{}, SGLang{}, NeMo{}, SDCpp{}} {
		if _, ok := rt.(HealthFinal); ok {
			t.Fatalf("%s calls a health answer final, which no observation of it supports", rt.ID())
		}
	}
}

// The gauges are the plugin's own, and the shapes are the two a server with no rank protocol runs
func TestOmniServing(t *testing.T) {
	rt := VLLMOmni{}
	m := rt.Metrics()
	if m.GetQueuedRequests() != "vllm_omni:num_requests_waiting" || m.GetRunningRequests() != "vllm_omni:num_requests_running" || m.GetWorkCounter() != "vllm_omni:requests_success_total" || m.GetMetricsPath() != "/metrics" || m.GetHealthPath() != "/health" || len(m.GetQueuedRequestsMatch()) != 0 {
		t.Fatalf("metric names %v", m)
	}
	if !slices.Equal(rt.Shapes(nil), []v1.Shape{v1.Shape_SHAPE_SOLO, v1.Shape_SHAPE_REPLICAS}) {
		t.Fatalf("shapes %v", rt.Shapes(nil))
	}
	for _, shape := range rt.Shapes(nil) {
		roles := rt.Roles(shape)
		if len(roles) != 1 || roles[0].Files != FilesParts || !roles[0].Head {
			t.Fatalf("%s: a seat is sent the checkpoint and its parts: %+v", shape, roles)
		}
	}
	if rt.Roles(v1.Shape_SHAPE_CHAIN) != nil || rt.PortSpan(Launch{}) != 1 || rt.Ranks(nil) != 1 || rt.Kind() != v1.ModelKind_MODEL_KIND_SPEECH {
		t.Fatal("one process on one port, serving speech models")
	}
	if got := rt.Measure([]string{"INFO Model loading took 3.20 GiB memory and 4.1 seconds", "[AsyncOmni] AsyncOmniEngine initialized in 18.33 seconds"}); len(got) != 1 || got[0].GetKey() != "device.weights" {
		t.Fatalf("measurements %v", got)
	}
	if got := rt.Measure([]string{"Detected diffusion mode (1 diffusion stage(s))"}); len(got) != 0 {
		t.Fatalf("a diffusion stage logs no size: %v", got)
	}
	if !Accepts(rt, "safetensors", v1.ModelKind_MODEL_KIND_SPEECH) || Accepts(rt, "safetensors", v1.ModelKind_MODEL_KIND_LANGUAGE) || Accepts(VLLM{}, "safetensors", v1.ModelKind_MODEL_KIND_SPEECH) {
		t.Fatal("speech checkpoints go to the speech runtime and language models to vLLM")
	}
}
