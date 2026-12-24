package runtimes

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
)

func registry(t *testing.T) *Registry {
	t.Helper()
	r, err := New(All())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestShippedRuntimesAreComplete(t *testing.T) {
	r := registry(t)
	if len(r.List()) != 12 {
		t.Fatalf("runtimes %d", len(r.List()))
	}
	for _, rt := range r.List() {
		// A relay places nothing and reads no log of an engine; an opaque custom
		// runtime imposes no format, policy, triage, or fixed health path.
		_, relay := rt.(Relay)
		opaque := IsOpaque(rt)
		if rt.Name() == "" || rt.Description() == "" || len(rt.Methods()) == 0 || rt.Remote() != relay {
			t.Fatalf("%s is missing something it describes", rt.ID())
		}
		if opaque {
			if len(rt.Formats()) != 0 || rt.Policy() != nil || len(rt.Triage()) != 0 || rt.API() != v1.ApiFlavor_API_FLAVOR_OPAQUE {
				t.Fatalf("opaque runtime %s should remain unclassified", rt.ID())
			}
		} else if len(rt.Formats()) == 0 || (rt.Policy() == nil) != relay || (len(rt.Triage()) == 0) != relay || rt.Health().Path == "" {
			t.Fatalf("%s is missing something it describes", rt.ID())
		}
		if strings.Contains(strings.ToLower(rt.Description()), "launch_server") || strings.Contains(rt.Description(), "{{") {
			t.Fatalf("%s describes launch mechanics: %s", rt.ID(), rt.Description())
		}
		for _, p := range rt.Params() {
			if p.GetLabel() == "" {
				t.Fatalf("%s param %s needs a label", rt.ID(), p.GetName())
			}
			if p.GetSolved() && (p.GetRule() == "" || !strings.EqualFold(p.GetDefault(), Auto)) {
				t.Fatalf("%s solved param %s needs a rule and an auto default", rt.ID(), p.GetName())
			}
		}
		d := Describe(rt)
		if d.GetId() != rt.ID() || d.GetCustom() != opaque || len(d.GetMethods()) != len(rt.Methods()) || len(d.GetParams()) != len(rt.Params()) {
			t.Fatalf("describe %v", d)
		}
	}
	if r.API("llamacpp") != v1.ApiFlavor_API_FLAVOR_OPENAI || r.API("nope") != v1.ApiFlavor_API_FLAVOR_OPENAI || r.API("relay-anthropic") != v1.ApiFlavor_API_FLAVOR_ANTHROPIC {
		t.Fatal("api")
	}
	if _, err := r.Get("nope"); err == nil {
		t.Fatal("unknown runtime")
	}
}

// Configurable runtime for registry validation tests.
type shaped struct {
	LlamaCpp
	id      string
	params  []*v1.Param
	methods []Method
}

func (s shaped) ID() string          { return s.id }
func (s shaped) Params() []*v1.Param { return s.params }
func (s shaped) Methods() []Method   { return s.methods }
func (shaped) Policy() *estimate.Policy {
	return nil
}
func (shaped) Triage() []triage.Set { return nil }

func TestRegistryRefusesBrokenRuntimes(t *testing.T) {
	adopt := []Method{{ID: "adopt", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"x"}}}
	cases := map[string]shaped{
		"no id":                 {params: nil, methods: adopt},
		"duplicate param":       {id: "a", params: []*v1.Param{{Name: "p"}, {Name: "p"}}, methods: adopt},
		"solved without rule":   {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true}}, methods: adopt},
		"solved not auto":       {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Default: "5", Solved: true, Rule: "r"}}, methods: adopt},
		"rule on plain param":   {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Default: "5", Rule: "r"}}, methods: adopt},
		"bad default":           {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Default: "x"}}, methods: adopt},
		"bounds on string":      {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_STRING, Min: 1}}, methods: adopt},
		"min above max":         {id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Min: 5, Max: 1}}, methods: adopt},
		"adopt without binary":  {id: "a", methods: []Method{{ID: "adopt", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED}}},
		"prebuilt without rule": {id: "a", methods: []Method{{ID: "rel", Kind: v1.InstallKind_INSTALL_KIND_PREBUILT, Releases: "o/r"}}},
		"built without recipe":  {id: "a", methods: []Method{{ID: "src", Kind: v1.InstallKind_INSTALL_KIND_BUILT}}},
		"method without kind":   {id: "a", methods: []Method{{ID: "m"}}},
	}
	for name, rt := range cases {
		if _, err := New([]Runtime{rt}); err == nil {
			t.Errorf("%s should be refused", name)
		}
	}
	if _, err := New([]Runtime{shaped{id: "a", methods: adopt}, shaped{id: "a", methods: adopt}}); err == nil {
		t.Fatal("duplicate id should be refused")
	}
}

func TestNamesStandForNumbersOffTheScale(t *testing.T) {
	limit := &v1.Param{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Min: 1, Placeholder: "-1", Names: []*v1.ParamName{{Value: "-1", Label: "no limit"}}}
	if err := checkForm(limit); err != nil {
		t.Fatalf("a named number under the scale: %v", err)
	}
	for name, p := range map[string]*v1.Param{
		"on a string":              {Name: "p", Type: v1.ParamType_PARAM_TYPE_STRING, Names: []*v1.ParamName{{Value: "-1", Label: "auto"}}},
		"for text":                 {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Names: []*v1.ParamName{{Value: "auto", Label: "auto"}}},
		"for a fraction of an int": {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Names: []*v1.ParamName{{Value: "0.5", Label: "half"}}},
		"without a label":          {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Names: []*v1.ParamName{{Value: "-1"}}},
		"given twice":              {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Names: []*v1.ParamName{{Value: "-1", Label: "auto"}, {Value: "-1.0", Label: "none"}}},
	} {
		if err := checkForm(p); err == nil || !strings.Contains(err.Error(), "name") {
			t.Errorf("a name %s should be refused: %v", name, err)
		}
	}
	for name, p := range map[string]*v1.Param{
		"default":     {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Min: 1, Default: "-1"},
		"placeholder": {Name: "p", Type: v1.ParamType_PARAM_TYPE_FLOAT, Placeholder: "-1"},
	} {
		if err := checkForm(p); err == nil || !strings.Contains(err.Error(), "below its scale") {
			t.Errorf("an unnamed %s under the scale should be refused: %v", name, err)
		}
	}
	named := 0
	for _, rt := range registry(t).List() {
		for _, p := range rt.Params() {
			for _, n := range p.GetNames() {
				named++
				if v, err := strconv.ParseFloat(n.GetValue(), 64); err != nil || v < 0 && p.GetMin() <= v {
					t.Errorf("%s param %s keeps %s on its scale", rt.ID(), p.GetName(), n.GetValue())
				}
			}
		}
	}
	if named == 0 {
		t.Fatal("no shipped param names a number")
	}
}

func TestPlaceholderOnlyFillsEmptyControls(t *testing.T) {
	if err := checkForm(&v1.Param{Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Placeholder: "8192"}); err != nil {
		t.Fatalf("a placeholder on a param without a default: %v", err)
	}
	for name, p := range map[string]*v1.Param{
		"over a default": {Name: "p", Type: v1.ParamType_PARAM_TYPE_INT, Default: "5", Placeholder: "5"},
		"on a bool":      {Name: "p", Type: v1.ParamType_PARAM_TYPE_BOOL, Placeholder: "off"},
	} {
		if err := checkForm(p); err == nil || !strings.Contains(err.Error(), "placeholder") {
			t.Errorf("a placeholder %s should be refused: %v", name, err)
		}
	}
	if _, err := New([]Runtime{shaped{id: "a", params: []*v1.Param{{Name: "p", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Placeholder: "off"}}, methods: []Method{{ID: "adopt", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{"x"}}}}}); err == nil {
		t.Fatal("a registry should refuse a runtime whose bool param has a placeholder")
	}
}

// Slider spans name real params and follow the model, a set value past a span staying as set
func TestSliderSpansFollowTheModel(t *testing.T) {
	for _, rt := range registry(t).List() {
		if rt.Policy() == nil {
			continue
		}
		set := map[string]string{}
		if rt.ID() == "llamacpp" {
			set["n_ctx"] = "999999"
		}
		params, err := Assume(rt, set)
		if err != nil {
			t.Fatal(err)
		}
		if rt.Policy().States == nil {
			t.Fatalf("%s reports no slider spans", rt.ID())
		}
		known := map[string]bool{}
		for _, p := range rt.Params() {
			known[p.GetName()] = true
		}
		spans := map[string]*v1.ParamState{}
		for _, s := range rt.Policy().States(&estimate.Scope{Model: formats.Params{ContextTrain: 4096, Layers: 2}, Host: &v1.HostProfile{}, Params: params}) {
			if !known[s.GetName()] {
				t.Fatalf("%s spans %s, which is no param of it", rt.ID(), s.GetName())
			}
			spans[s.GetName()] = s
		}
		if rt.ID() != "llamacpp" {
			continue
		}
		if spans["n_ctx"].GetMax() != 4096 || spans["n_gpu_layers"].GetMax() != 2 {
			t.Fatalf("llama.cpp spans %v", spans)
		}
		if params.Int("n_ctx") != 999999 {
			t.Fatalf("a context set past its span is kept as set, got %d", params.Int("n_ctx"))
		}
	}
}

// A context length draws its slider before any model bounds it
func TestContextLengthSpansWithoutAModel(t *testing.T) {
	seen := 0
	for _, rt := range registry(t).List() {
		for _, p := range rt.Params() {
			if p.GetName() != "n_ctx" {
				continue
			}
			seen++
			if p.GetMax() != contextSpan || p.GetMin() >= p.GetMax() || p.GetStep() <= 0 {
				t.Fatalf("%s context length spans %g to %g by %g", rt.ID(), p.GetMin(), p.GetMax(), p.GetStep())
			}
		}
	}
	if seen == 0 {
		t.Fatal("no runtime has a context length")
	}
}

func TestResolveAndFlags(t *testing.T) {
	rt := LlamaCpp{}
	params, err := Resolve(rt, map[string]string{"n_ctx": "4096", "flash_attn": "on", "n_batch": "64"})
	if err != nil {
		t.Fatal(err)
	}
	if params.Int("n_ctx") != 4096 || params.Str("flash_attn") != "on" || params.Int("n_batch") != 64 || len(params) != 3 {
		t.Fatalf("a launch holds the three params set and no other: %v", params)
	}
	// Empty text and auto leave a param unset, so a launch holds nothing for it
	if unset, err := Resolve(rt, map[string]string{"n_ctx": "auto", "n_gpu_layers": " AUTO ", "n_batch": "", "cpu_moe": "", "flash_attn": " "}); err != nil || len(unset) != 0 {
		t.Fatalf("unset params: %v %v", unset, err)
	}
	// A plan reckons with what llama.cpp keeps for each param left unset
	assumed, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_batch": ""})
	if err != nil || assumed.Int("n_ctx") != 4096 || !assumed.IsAuto("n_gpu_layers") || assumed.Int("n_batch") != 2048 || assumed.Int("n_ubatch") != 512 || assumed.Int("n_parallel") != -1 || assumed.Int("log_verbosity") != 3 || assumed["cache_ram"] != nil || assumed["cache_reuse"] != nil {
		t.Fatalf("assumed params: %v %v", assumed, err)
	}
	for _, bad := range []map[string]string{{"nope": "1"}, {"n_ctx": "many"}, {"cpu_moe": "maybe"}} {
		if _, err := Resolve(rt, bad); err == nil {
			t.Errorf("%v should be refused", bad)
		}
	}
	// A choice outside the suggestions passes, the runtime judging it
	if params, err := Resolve(rt, map[string]string{"cache_type_k": "q9", "flash_attn": "maybe"}); err != nil || params.Str("cache_type_k") != "q9" || params.Str("flash_attn") != "maybe" {
		t.Fatalf("a choice outside the suggestions: %v %v", params, err)
	}
	args, env, emitted := Flags(rt.Params(), params)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--ctx-size 4096") || !strings.Contains(joined, "--flash-attn on") || strings.Contains(joined, "--n-gpu-layers") || strings.Contains(joined, "--alias") {
		t.Fatalf("args %v", args)
	}
	if len(env) != 0 || emitted["n_ctx"] != "4096" || emitted["n_gpu_layers"] != "" {
		t.Fatalf("env %v emitted %v", env, emitted)
	}
	in := Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf", "projector": "/p.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{{Id: "GPU-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "0"}}}}
	cmd, err := rt.Launch(in)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(cmd.Args, " ")
	if cmd.Command != "/bin/llama-server" || !strings.HasPrefix(line, "--model /w.gguf --host 127.0.0.1 --port 9") || !strings.Contains(line, "--alias m") {
		t.Fatalf("launch %v", cmd)
	}
	// A stored projector stays off until the param names it, and unset settings carry no flag
	for _, flag := range []string{"--mmproj", "--cache-type-k", "--cache-type-v", "--spec-", "--draft"} {
		if strings.Contains(line, flag) {
			t.Fatalf("%s without a value set: %s", flag, line)
		}
	}
	named, err := Resolve(rt, map[string]string{"n_ctx": "4096", "mmproj": "/p.gguf", "cache_type_k": "q4_0"})
	if err != nil {
		t.Fatal(err)
	}
	in.Params = named
	if cmd, err = rt.Launch(in); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--mmproj /p.gguf") || !strings.Contains(strings.Join(cmd.Args, " "), "--cache-type-k q4_0") || cmd.Params["mmproj"] != "/p.gguf" {
		t.Fatalf("named projector and cache type %v %v", cmd, err)
	}
	if cmd.Env["CUDA_VISIBLE_DEVICES"] != "GPU-1" || cmd.Env["GGML_VK_VISIBLE_DEVICES"] != "0" || cmd.Env["ROCR_VISIBLE_DEVICES"] != "" {
		t.Fatalf("env %v", cmd.Env)
	}
	// A group with no weights file is given to the server as its directory, which is the server's to load or refuse
	if cmd, err = rt.Launch(Launch{Params: params, Model: &v1.StoredModel{Path: "/store/group"}}); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--model /store/group") {
		t.Fatalf("a launch without a weights file %v %v", cmd, err)
	}
}

func TestDeviceFactsFeedRules(t *testing.T) {
	h := &v1.HostProfile{Os: "windows", Arch: "amd64", Devices: []*v1.Device{
		{Id: "c0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"threads": "16"}},
		{Id: "c1", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"threads": "16"}},
		{Id: "g", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"driver_version": "580.65"}},
	}}
	if driverVersion(h, "nvidia") != "580.65" || driverVersion(h, "amd") != "" {
		t.Fatal("device facts")
	}
	release, err := MethodOf(LlamaCpp{}, "release")
	if err != nil {
		t.Fatal(err)
	}
	ids := func(rules []PrebuiltRule) string {
		var out []string
		for _, r := range rules {
			out = append(out, r.ID)
		}
		return strings.Join(out, ",")
	}
	if got := ids(release.HostRules(h)); got != "windows-cuda13,windows-cuda12,windows-vulkan,windows-cpu" {
		t.Fatalf("a 580 driver takes the cuda 13 build first: %s", got)
	}
	h.Devices[2].Facts["driver_version"] = "550.1"
	if got := ids(release.HostRules(h)); got != "windows-cuda12,windows-vulkan,windows-cpu" {
		t.Fatalf("an older driver skips cuda 13: %s", got)
	}
	if _, err := release.Rule("nope"); err == nil {
		t.Fatal("unknown rule")
	}
	if _, err := MethodOf(LlamaCpp{}, "nope"); err == nil {
		t.Fatal("unknown method")
	}
	if !Accepts(LlamaCpp{}, "gguf", v1.ModelKind_MODEL_KIND_LANGUAGE) || Accepts(LlamaCpp{}, "safetensors", v1.ModelKind_MODEL_KIND_LANGUAGE) || Accepts(LlamaCpp{}, "gguf", v1.ModelKind_MODEL_KIND_DIFFUSION) {
		t.Fatal("accepts")
	}
	// Match runtime model kinds, default unspecified to language, and reject components.
	if !Accepts(SDCpp{}, "gguf", v1.ModelKind_MODEL_KIND_DIFFUSION) || Accepts(SDCpp{}, "gguf", v1.ModelKind_MODEL_KIND_UNSPECIFIED) || Accepts(SDCpp{}, "gguf", v1.ModelKind_MODEL_KIND_COMPONENT) || Accepts(LlamaCpp{}, "gguf", v1.ModelKind_MODEL_KIND_COMPONENT) {
		t.Fatal("kinds")
	}
	if ok, unmet := Compatible(LlamaCpp{}, &v1.HostProfile{}); ok || len(unmet) != 1 {
		t.Fatal("a host without devices is unmet")
	}
	if ids := RecipeIDs(LlamaCpp{}); len(ids) != 1 || ids[0] != "llamacpp" {
		t.Fatalf("recipes %v", ids)
	}
}

func TestMeasureAndProbes(t *testing.T) {
	lines := []string{
		"load_tensors: CUDA0 model buffer size = 5000.00 MiB",
		"load_tensors: CPU_Mapped model buffer size = 275.00 MiB",
		"llama_kv_cache: CUDA0 KV buffer size = 1280.00 MiB",
		"llama_context: CUDA0 compute buffer size = 120.00 MiB",
		"llama_context: CUDA_Host compute buffer size = 28.00 MiB",
		"nothing here",
	}
	llama := LlamaCpp{}
	m := llama.Measure(lines)
	byKey := map[string]uint64{}
	for _, x := range m {
		byKey[x.GetKey()] = x.GetBytes()
	}
	if byKey["device.weights"] != 5000<<20 || byKey["host.weights"] != 275<<20 || byKey["device.cache"] != 1280<<20 || byKey["device.compute"] != 120<<20 || byKey["host.compute"] != 28<<20 || len(m) != 5 {
		t.Fatalf("measurements %v", byKey)
	}
	vllm, sglang := VLLM{}, SGLang{}
	if got := vllm.Measure([]string{"INFO Model loading took 12.5 GiB and 3 seconds"}); len(got) != 1 || got[0].GetBytes() != uint64(12.5*float64(1<<30)) {
		t.Fatalf("vllm %v", got)
	}
	if got := sglang.Measure([]string{"Load weight end. type=X, dtype=bf16, avail mem=10 GB, mem usage=3.50 GB"}); len(got) != 1 || got[0].GetBytes() != uint64(3.5*float64(1<<30)) {
		t.Fatalf("sglang %v", got)
	}
	version := llama.Probes()[0]
	if v, ok := version.Parse("version: 6100 (abc123)\nbuilt with gcc"); !ok || v != "6100" {
		t.Fatalf("version %q %v", v, ok)
	}
	devices := llama.Probes()[1]
	if v, ok := devices.Parse("Available devices:\n  CUDA0: NVIDIA RTX (12000 MiB, 11000 MiB free)\n  Vulkan0: Something (1 MiB)\n"); !ok || v != "CUDA0,Vulkan0" {
		t.Fatalf("devices %q %v", v, ok)
	}
	if v, ok := versionField("vllm 0.10.1 something"); !ok || v != "0.10.1" {
		t.Fatalf("version field %q", v)
	}
	// What vllm 0.34.0 answers --version with under torch 2.14, its warnings ahead of the version
	if v, ok := versionField("W1201 04:10:38.633000 3031322 torch/_opaque_base.py:6] torch._opaque_base is deprecated, use torch._custom_class_base instead\n0.34.0\n"); !ok || v != "0.34.0" {
		t.Fatalf("version behind a warning read as %q", v)
	}
	if _, ok := versionField("no numbers"); ok {
		t.Fatal("no version")
	}
	nemo := NeMo{}
	if nemo.PrepareTimeout() != 2*time.Hour || !nemo.Prepares("nemo") || nemo.Prepares("nemo2") {
		t.Fatal("nemo prepare")
	}
}

func TestMerge(t *testing.T) {
	out := Merge(map[string]string{"a": "1", "b": "1"}, nil, map[string]string{"b": "2"})
	if len(out) != 2 || out["a"] != "1" || out["b"] != "2" {
		t.Fatalf("merge %v", out)
	}
}

// A llama.cpp log names the allocations that failed, on its own device and on an rpc device, and
// its memory breakdown gives each device's total, free, and unaccounted bytes as of the latest print
func TestLlamaCppMeasuresFailedAllocationsAndBreakdown(t *testing.T) {
	lines := []string{
		"load_tensors: RPC0 model buffer size = 8500.00 MiB",
		"ggml_backend_cuda_buffer_type_alloc_buffer: allocating 2974.77 MiB on device 0: cudaMalloc failed: out of memory",
		"ggml_backend_cuda_buffer_type_alloc_buffer: allocating 1577.29 MiB on device 0: cudaMalloc failed: out of memory",
		"ggml_backend_cuda_buffer_type_alloc_buffer: allocating 512.00 MiB on device 0",
		"alloc_tensor_range: failed to allocate RPC0 buffer of size 3119317504",
		"llama_kv_cache: failed to allocate buffer for kv cache",
		"0.00.538.566 I common_memory_breakdown_print: | memory breakdown [MiB]    | total   free    self   model   context   compute    unaccounted |",
		"0.00.538.568 I common_memory_breakdown_print: |   - Vulkan0 (RTX 3080 Ti) | 12534 = 9533 + (7262 =  4812 +    2226 +     224) +       -4262 |",
		"0.00.538.568 I common_memory_breakdown_print: |   - Host                  |                  689 =   545 +       0 +     144                |",
		"0.49.208.248 I common_memory_breakdown_print: |   - Vulkan0 (RTX 3080 Ti) | 12534 = 2260 + (7262 =  4812 +    2226 +     224) +        3010 |",
	}
	got := map[string]*v1.Measurement{}
	for _, ms := range (LlamaCpp{}).Measure(lines) {
		got[ms.GetKey()] = ms
	}
	mib := float64(1 << 20)
	failed := uint64(2974.77*mib) + uint64(1577.29*mib)
	if got["device.failed"].GetBytes() != failed || !strings.Contains(got["device.failed"].GetLine(), "2974.77 MiB") {
		t.Fatalf("device.failed %v", got["device.failed"])
	}
	if got["rpc.failed"].GetBytes() != 3119317504 || got["rpc.weights"].GetBytes() != 8500<<20 {
		t.Fatalf("rpc %v %v", got["rpc.failed"], got["rpc.weights"])
	}
	if got["device.total"].GetBytes() != 12534<<20 || got["device.free"].GetBytes() != 2260<<20 || got["device.unaccounted"].GetBytes() != 3010<<20 {
		t.Fatalf("breakdown %v %v %v", got["device.total"], got["device.free"], got["device.unaccounted"])
	}
	if got["device.self"].GetBytes() != 7262<<20 || got["device.weights"].GetBytes() != 4812<<20 || got["device.cache"].GetBytes() != 2226<<20 || got["device.compute"].GetBytes() != 224<<20 {
		t.Fatalf("device breakdown fallback: self=%v weights=%v cache=%v compute=%v", got["device.self"], got["device.weights"], got["device.cache"], got["device.compute"])
	}
	if got["host.self"].GetBytes() != 689<<20 || got["host.weights"].GetBytes() != 545<<20 || got["host.compute"].GetBytes() != 144<<20 {
		t.Fatalf("host breakdown fallback: self=%v weights=%v compute=%v", got["host.self"], got["host.weights"], got["host.compute"])
	}
	if !strings.Contains(got["device.free"].GetLine(), "0.49.208.248") {
		t.Fatalf("the latest print stands: %v", got["device.free"])
	}
	for _, key := range []string{"host.total", "host.free", "host.failed", "host.cache"} {
		if _, ok := got[key]; ok {
			t.Fatalf("%s is not in these lines: %v", key, got[key])
		}
	}
	// Explicit buffer lines take precedence over integer-rounded breakdown values, while breakdown fills missing ones and multi-GPU devices sum.
	withBuffers := (LlamaCpp{}).Measure([]string{
		"load_tensors: CUDA0 model buffer size = 4812.50 MiB",
		"0.10.000.000 I common_memory_breakdown_print: |   - CUDA0 (RTX 5090) | 32607 = 20000 + (12000 = 4812 + 2000 + 500) + 607 |",
		"0.10.000.001 I common_memory_breakdown_print: |   - CUDA1 (RTX 5090) | 32607 = 21000 + (11000 = 4000 + 1500 + 400) + 607 |",
	})
	byKey := map[string]uint64{}
	for _, ms := range withBuffers {
		byKey[ms.GetKey()] = ms.GetBytes()
	}
	if byKey["device.weights"] != uint64(4812.50*mib) || byKey["device.cache"] != (2000+1500)<<20 || byKey["device.compute"] != (500+400)<<20 || byKey["device.self"] != (12000+11000)<<20 {
		t.Fatalf("buffer precedence and multi-GPU sum: %v", byKey)
	}
	// One refused allocation the backend and the allocator both log counts once
	once := (LlamaCpp{}).Measure([]string{
		"0.16.151.840 E ggml_backend_cuda_buffer_type_alloc_buffer: allocating 301196.26 MiB on device 0: cudaMalloc failed: out of memory",
		"0.16.151.846 E ggml_gallocr_reserve_n_impl: failed to allocate CUDA0 buffer of size 315827167360",
	})
	if len(once) != 1 || once[0].GetKey() != "device.failed" || once[0].GetBytes() != uint64(301196.26*mib) {
		t.Fatalf("one refused allocation logged twice: %v", once)
	}
	if len(got) != 13 {
		t.Fatalf("measurements %d: %v", len(got), got)
	}
	// breakdownRow rejects non-integer hyphen tokens like "---" while clamping negative integers to zero.
	if _, ok := breakdownRow("0.10.000.000 I common_memory_breakdown_print: |   - CUDA0 | 32607 = 20000 + (12000 = 4812 + 2000 + ---) + 607 |"); ok {
		t.Fatal("breakdownRow must reject non-integer hyphen placeholder token")
	}
	if row, ok := breakdownRow("0.10.000.000 I common_memory_breakdown_print: |   - CUDA0 | 32607 = 20000 + (12000 = 4812 + 2000 + 500) + -12 |"); !ok || row.unaccounted != 0 {
		t.Fatalf("breakdownRow should clamp negative integer to 0: row=%+v ok=%v", row, ok)
	}
}

func TestLlamaCPUMoELogReadback(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
		ok    bool
	}{
		{
			name:  "direct n_cpu_moe fit line",
			lines: []string{"llama_params_fit_impl: setting n_cpu_moe = 36"},
			want:  "36",
			ok:    true,
		},
		{
			name:  "flag spelling in fit output",
			lines: []string{"llama_params_fit: using --n-cpu-moe 41"},
			want:  "41",
			ok:    true,
		},
		{
			name: "tensor overrides to CPU derive max layer + 1",
			lines: []string{
				"load_tensors: tensor blk.12.ffn_gate_exps.weight buffer type overriden to CPU",
				"load_tensors: tensor blk.39.ffn_up_exps.weight buffer type overriden to CPU",
				"load_tensors: tensor blk.41.ffn_gate_exps.weight assigned to CUDA0",
			},
			want: "40",
			ok:   true,
		},
		{
			name:  "regex pattern override line",
			lines: []string{`llama_params_fit_impl: -ot "blk\.(0|1|35)\.ffn_.*_exps\.=CPU"`},
			want:  "36",
			ok:    true,
		},
		{
			name:  "escaped single-layer override pattern",
			lines: []string{`llama_params_fit_impl: -ot "blk\.41\.ffn_.*_exps\.=CPU"`},
			want:  "42",
			ok:    true,
		},
		{
			name:  "character class regex override pattern",
			lines: []string{`llama_params_fit_impl: -ot "blk\.([0-9]|[12][0-9]|3[0-5])\.ffn_.*_exps\.=CPU"`},
			want:  "36",
			ok:    true,
		},
		{
			name:  "non-capturing group with digit ranges",
			lines: []string{`llama_params_fit_impl: -ot "blk\.(?:[0-9]|1[0-9]|2[0-5])\.ffn_.*_exps\.=CPU"`},
			want:  "26",
			ok:    true,
		},
		{
			name: "debug trial lines do not clobber non-debug final override",
			lines: []string{
				`0.10.000.000 D llama_params_fit_impl: trial -ot "blk\.(0|1|50)\.ffn_.*_exps\.=CPU"`,
				`0.10.000.001 I llama_params_fit_impl: final -ot "blk\.([0-9]|1[0-9]|2[0-5])\.ffn_.*_exps\.=CPU"`,
			},
			want: "26",
			ok:   true,
		},
		{
			name: "debug trial override used only as fallback when no non-debug line exists",
			lines: []string{
				`0.10.000.000 D llama_params_fit_impl: trial -ot "blk\.([0-9]|1[0-4])\.ffn_.*_exps\.=CPU"`,
			},
			want: "15",
			ok:   true,
		},
		{
			name:  "ignores unrelated lines",
			lines: []string{"llama_model_load: loaded 52 layers"},
			ok:    false,
		},
	}
	reader := (LlamaCpp{}).Policy().Stated["n_cpu_moe"]
	if reader == nil {
		t.Fatal("LlamaCpp.Policy().Stated missing n_cpu_moe reader")
	}
	for _, c := range cases {
		got, ok := reader(c.lines)
		if ok != c.ok || got != c.want {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestParamDescriptionsAreConciseAndDemoted(t *testing.T) {
	demoted := map[string]map[string]bool{
		"llamacpp":     {"slot_prompt_similarity": true, "cache_ram": true, "alias": true, "fit": true},
		"vllm":         {"served_model_name": true},
		"sglang":       {"served_model_name": true},
		"audiocpp":     {"served_model_name": true},
		"nemo":         {"served_model_name": true},
		"vllm-omni":    {"served_model_name": true},
		"sglang-omni":  {"served_model_name": true},
	}
	for _, rt := range registry(t).List() {
		wantAdv := demoted[rt.ID()]
		for _, p := range rt.Params() {
			if words := len(strings.Fields(p.GetDescription())); words > 10 {
				t.Errorf("%s param %s description has %d words (>10): %q", rt.ID(), p.GetName(), words, p.GetDescription())
			}
			if wantAdv[p.GetName()] && !p.GetAdvanced() {
				t.Errorf("%s param %s should be Advanced", rt.ID(), p.GetName())
			}
		}
	}
}
