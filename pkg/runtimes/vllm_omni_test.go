package runtimes

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/speech"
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
		a := &v1.Artifact{Path: name}
		if strings.HasSuffix(name, ".safetensors") || strings.HasSuffix(name, ".pth") || strings.HasSuffix(name, ".pt") {
			a.Role = v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS
		}
		m.Artifacts = append(m.Artifacts, &v1.StoredArtifact{Artifact: a, Path: p})
	}
	return m
}

// OmniVoice as a pull stores it: the checkpoint, the codec beside it, and the descriptor that names the codec's directory
func omniVoiceStored(t *testing.T) (*v1.StoredModel, *v1.StoredModel, *v1.Descriptor) {
	t.Helper()
	root := t.TempDir()
	model := storedGroup(t, root, "k2-fsa/OmniVoice", "default", "model.safetensors", "config.json", "tokenizer.json", "tokenizer_config.json", "chat_template.jinja")
	part := storedGroup(t, root, "k2-fsa/OmniVoice", "audio_tokenizer", "model.safetensors", "config.json", "preprocessor_config.json")
	// A stored file keeps the path its repository had it at, which for a part is below the checkpoint
	for _, sa := range part.GetArtifacts() {
		sa.Artifact.Path = "audio_tokenizer/" + sa.GetArtifact().GetPath()
	}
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

// The launch directory holds a link to each of the checkpoint's files where its repository had it and to each of
// the part's under the part's subdirectory, and a later launch leaves what is right and removes what is not
func TestOmniLaunchLaysOutCheckpointAndParts(t *testing.T) {
	in, prepared := omniLaunch(t, nil)
	if _, err := (VLLMOmni{}).Launch(in); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(prepared, "model", "OmniVoice")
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

// A model type the install names no deploy config for still launches with a step count and stage settings, as
// flags of the server's own, and overrides that are no JSON go to the server as they were written
func TestOmniLaunchWithoutADeployConfig(t *testing.T) {
	in, _ := omniLaunch(t, map[string]string{"num_inference_steps": "16", "max_num_seqs": "2", "stage_overrides": `{"1":{"max_num_seqs":4}}`})
	in.InstallRecord = &v1.Install{Id: "omni", Path: "/opt/omni/venv/bin/vllm"}
	cmd, err := (VLLMOmni{}).Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := audioFlag(cmd, "--default-sampling-params"); got != `{"0":{"num_inference_steps":16}}` {
		t.Fatalf("sampling defaults %q in %v", got, cmd.Args)
	}
	if got := audioFlag(cmd, "--stage-overrides"); got != `{"0":{"max_num_seqs":2},"1":{"max_num_seqs":4}}` || slices.Contains(cmd.Args, "--deploy-config") {
		t.Fatalf("stage overrides %q in %v", got, cmd.Args)
	}
	in, _ = omniLaunch(t, map[string]string{"max_num_seqs": "2", "stage_overrides": "not json"})
	in.InstallRecord = &v1.Install{Id: "omni", Path: "/opt/omni/venv/bin/vllm"}
	if cmd, err = (VLLMOmni{}).Launch(in); err != nil || audioFlag(cmd, "--stage-overrides") != "not json" {
		t.Fatalf("command %v, err %v", cmd, err)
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

// The health answer vLLM-Omni gives once its engine is dead or two requests in a row have failed is final, the
// only answer that is: a refused connection, a busy server and a healthy one are each waited on
func TestOmniFinalHealth(t *testing.T) {
	var final HealthFinal = VLLMOmni{}
	why, is := final.FinalHealth(http.StatusServiceUnavailable, `{"status":"unhealthy"}`)
	if !is || !strings.Contains(why, "restart") {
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

// A model type the install's pipelines do not list is launched all the same on either Omni runtime: whether the
// server loads it is the server's to say
func TestOmniLaunchesAModelNoPipelineLists(t *testing.T) {
	in, _ := omniLaunch(t, nil)
	in.Descriptor = &v1.Descriptor{FormatId: "safetensors", Architecture: "nope", Kind: v1.ModelKind_MODEL_KIND_SPEECH, Metadata: map[string]string{"model_type": "nope"}}
	if cmd, err := (VLLMOmni{}).Launch(in); err != nil || cmd == nil {
		t.Fatalf("vllm-omni: command %v, err %v", cmd, err)
	}
	params, err := Resolve(SGLangOmni{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	in.Params, in.Install, in.InstallRecord = params, Install{Path: "/opt/sgl/venv/bin/sgl-omni"}, &v1.Install{Id: "sgl", Facts: map[string]string{}}
	in.Artifacts["prepared_dir"] = t.TempDir()
	if cmd, err := (SGLangOmni{}).Launch(in); err != nil || cmd == nil || cmd.Args[0] != "serve" {
		t.Fatalf("sglang-omni: command %v, err %v", cmd, err)
	}
}
