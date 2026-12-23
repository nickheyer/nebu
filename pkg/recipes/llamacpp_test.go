package recipes

import (
	"slices"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func nvidiaLinux() *v1.HostProfile {
	return &v1.HostProfile{Os: "linux", Arch: "amd64", Devices: []*v1.Device{{Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"compute_capability": "8.6"}}}}
}

func variant(t *testing.T, id string) Variant {
	t.Helper()
	for _, v := range (LlamaCpp{}).Variants() {
		if v.ID == id {
			return v
		}
	}
	t.Fatalf("no variant %s", id)
	return Variant{}
}

func TestLlamaCppArchiveTakesAnyRef(t *testing.T) {
	src := LlamaCpp{}.Source()
	for _, ref := range []string{"b7000", "master", "0123abcd"} {
		if got, want := src.Archive(ref), "https://github.com/ggml-org/llama.cpp/archive/"+ref+".tar.gz"; got != want {
			t.Fatalf("archive of %s: %s", ref, got)
		}
	}
	if !src.Fetched() || src.String() != "github.com/ggml-org/llama.cpp" {
		t.Fatalf("source %+v", src)
	}
}

func TestLlamaCppExtraFlagsAreSeparateArguments(t *testing.T) {
	steps := LlamaCpp{}.Steps(&Build{Vars: map[string]string{"build_type": "Release", "backend": "-DGGML_CUDA=ON", "archs": "-DCMAKE_CUDA_ARCHITECTURES=86", "extra": " -DGGML_CUDA_F16=ON  -DGGML_LTO=ON "}, Jobs: 4})
	configure := steps[0].Command
	for _, flag := range []string{"-DGGML_CUDA=ON", "-DCMAKE_CUDA_ARCHITECTURES=86", "-DGGML_CUDA_F16=ON", "-DGGML_LTO=ON"} {
		if !slices.Contains(configure, flag) {
			t.Fatalf("configure lacks %s as its own argument: %v", flag, configure)
		}
	}
	bare := LlamaCpp{}.Steps(&Build{Vars: map[string]string{"build_type": "Release"}, Jobs: 1})[0].Command
	if slices.Contains(bare, "") {
		t.Fatalf("an unset variable must not land as an empty argument: %v", bare)
	}
}

func TestLlamaCppVarsAreDescribed(t *testing.T) {
	for _, v := range (LlamaCpp{}).Vars() {
		if v.Label == "" || v.Description == "" {
			t.Fatalf("var %s needs a label and a description: %+v", v.Name, v)
		}
	}
	build := LlamaCpp{}.Vars()[0]
	if build.Name != "build_type" || build.Default != "Release" || !slices.Contains(build.Choices, "Debug") {
		t.Fatalf("build_type %+v", build)
	}
}

func TestLlamaCppVariantsSayWhatTheyRequire(t *testing.T) {
	for _, v := range (LlamaCpp{}).Variants() {
		if v.ID != "cpu" && v.Requires == "" {
			t.Fatalf("variant %s needs a requires phrase", v.ID)
		}
	}
	linux := nvidiaLinux()
	if !variant(t, "cuda").Applies(linux) || !variant(t, "cpu").Applies(linux) || variant(t, "rocm").Applies(linux) {
		t.Fatal("cuda and cpu apply to an NVIDIA linux host, rocm does not")
	}
	if vars := variant(t, "cuda").Vars(linux); vars["archs"] != "-DCMAKE_CUDA_ARCHITECTURES=86" {
		t.Fatalf("cuda vars %v", vars)
	}
	windows := nvidiaLinux()
	windows.Os = "windows"
	for _, v := range (LlamaCpp{}).Variants() {
		if v.Applies(windows) {
			t.Fatalf("variant %s must not apply on windows, where the outputs are not built", v.ID)
		}
	}
}

// Every target is compiled unless a build names its own, each a word after one --target
func TestCMakeRecipesCompileNamedTargets(t *testing.T) {
	for name, steps := range map[string]func(*Build) []Step{"llamacpp": LlamaCpp{}.Steps, "audiocpp": AudioCpp{}.Steps, "sdcpp": SDCpp{}.Steps} {
		all := steps(&Build{Vars: map[string]string{"build_type": "Release"}, Jobs: 4})
		if compile := all[len(all)-1]; compile.Name != "compile" || slices.Contains(compile.Command, "--target") {
			t.Fatalf("%s compiles every target until one is named: %v", name, compile)
		}
		named := steps(&Build{Vars: map[string]string{"build_type": "Release", "targets": " server  rpc-server "}, Jobs: 4})
		compile := named[len(named)-1].Command
		if i := slices.Index(compile, "--target"); i < 0 || !slices.Equal(compile[i:], []string{"--target", "server", "rpc-server"}) {
			t.Fatalf("%s names its targets after one --target: %v", name, compile)
		}
	}
}

// The server's own web page stays out of the build, which then downloads nothing while it compiles, and a flag a
// build gives comes after the recipe's and so wins
func TestLlamaCppLeavesTheWebPageOut(t *testing.T) {
	configure := LlamaCpp{}.Steps(&Build{Vars: map[string]string{"build_type": "Release", "extra": "-DLLAMA_USE_PREBUILT_UI=ON"}, Jobs: 1})[0].Command
	off, on := slices.Index(configure, "-DLLAMA_USE_PREBUILT_UI=OFF"), slices.Index(configure, "-DLLAMA_USE_PREBUILT_UI=ON")
	if off < 0 || on < off {
		t.Fatalf("configure %v", configure)
	}
}

func TestLlamaCppFactsAndOutputs(t *testing.T) {
	r := LlamaCpp{}
	facts := r.Facts()
	for _, want := range []string{"device.vendor", "device.name", "device.flags", "device.compute_capability", "device.driver_version", "nvcc_version"} {
		if !slices.Contains(facts, want) {
			t.Fatalf("facts %v lack %s", facts, want)
		}
	}
	outputs := r.Outputs()
	for _, want := range []string{
		"build/bin/llama-server",
		"build/bin/*rpc-server*",
		"build/bin/llama-fit-param*",
		"build/bin/llama-bench*",
		"build/bin/*.so*",
		"build/bin/*.dylib*",
		"build/bin/*.dll",
		"build/lib/*.so*",
		"build/lib/*.dylib*",
	} {
		if !slices.Contains(outputs, want) {
			t.Fatalf("outputs %v lack %s", outputs, want)
		}
	}

	linuxCfg := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{"build_type": "Release", "extra": "-DCMAKE_INSTALL_RPATH=/custom"}, Jobs: 2})[0].Command
	originIdx := slices.Index(linuxCfg, "-DCMAKE_INSTALL_RPATH=$ORIGIN")
	customIdx := slices.Index(linuxCfg, "-DCMAKE_INSTALL_RPATH=/custom")
	if !slices.Contains(linuxCfg, "-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON") || originIdx < 0 || customIdx < originIdx {
		t.Fatalf("linux rpath flags %v", linuxCfg)
	}

	darwinCfg := r.Steps(&Build{Host: &v1.HostProfile{Os: "darwin", Arch: "arm64"}, Vars: map[string]string{"build_type": "Release"}, Jobs: 2})[0].Command
	if !slices.Contains(darwinCfg, "-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON") || !slices.Contains(darwinCfg, "-DCMAKE_INSTALL_RPATH=@loader_path") {
		t.Fatalf("darwin rpath flags %v", darwinCfg)
	}

	winCfg := r.Steps(&Build{Host: &v1.HostProfile{Os: "windows", Arch: "amd64"}, Vars: map[string]string{"build_type": "Release"}, Jobs: 2})[0].Command
	if slices.Contains(winCfg, "-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON") {
		t.Fatalf("windows should not emit unix rpath flags: %v", winCfg)
	}
}

func TestLlamaCppBlackwellArchMapping(t *testing.T) {
	makeHost := func(hostFacts map[string]string, devices ...*v1.Device) *v1.HostProfile {
		return &v1.HostProfile{Os: "linux", Arch: "amd64", Facts: hostFacts, Devices: devices}
	}
	gpu := func(cc string, facts map[string]string) *v1.Device {
		m := map[string]string{"compute_capability": cc}
		for k, v := range facts {
			m[k] = v
		}
		return &v1.Device{Id: "gpu-" + cc, Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: m}
	}

	cases := []struct {
		name string
		host *v1.HostProfile
		want string
	}{
		{
			name: "12.0 with nvcc 12.8",
			host: makeHost(map[string]string{"nvcc_version": "12.8"}, gpu("12.0", nil)),
			want: "120a-real",
		},
		{
			name: "12.0 with nvcc 12.6",
			host: makeHost(map[string]string{"nvcc_version": "12.6"}, gpu("12.0", nil)),
			want: "120",
		},
		{
			name: "12.0 with unknown nvcc",
			host: makeHost(nil, gpu("12.0", nil)),
			want: "120",
		},
		{
			name: "12.1 with nvcc 13.0",
			host: makeHost(map[string]string{"nvcc_version": "13.0"}, gpu("12.1", nil)),
			want: "121a-real",
		},
		{
			name: "device cuda_version fallback",
			host: makeHost(nil, gpu("12.0", map[string]string{"cuda_version": "release 12.8, V12.8.93"})),
			want: "120a-real",
		},
		{
			name: "host cuda_version fallback",
			host: makeHost(map[string]string{"cuda_version": "12.9"}, gpu("12.0", nil)),
			want: "120a-real",
		},
		{
			name: "device nvcc_version overrides host",
			host: makeHost(map[string]string{"nvcc_version": "12.6"}, gpu("12.0", map[string]string{"nvcc_version": "12.8"})),
			want: "120a-real",
		},
		{
			name: "deduplicates preserving order",
			host: makeHost(map[string]string{"nvcc_version": "12.8"}, gpu("12.0", nil), gpu("8.6", nil), gpu("12.0", nil), gpu("12.1", nil)),
			want: "120a-real;86;121a-real",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cudaArchitectures(tc.host); got != tc.want {
				t.Fatalf("cudaArchitectures = %q, want %q", got, tc.want)
			}
			wantFlag := "-DCMAKE_CUDA_ARCHITECTURES=" + tc.want
			if got := variant(t, "cuda").Vars(tc.host)["archs"]; got != wantFlag {
				t.Fatalf("cuda variant archs = %q, want %q", got, wantFlag)
			}
		})
	}
}

func TestLlamaCppBuildHygieneFlags(t *testing.T) {
	r := LlamaCpp{}

	// OpenSSL defaults OFF and extra placed after can override it.
	sslCfg := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{"build_type": "Release", "extra": "-DLLAMA_OPENSSL=ON"}, Jobs: 1})[0].Command
	sslOff, sslOn := slices.Index(sslCfg, "-DLLAMA_OPENSSL=OFF"), slices.Index(sslCfg, "-DLLAMA_OPENSSL=ON")
	if sslOff < 0 || sslOn < sslOff {
		t.Fatalf("openssl default/override order: %v", sslCfg)
	}

	// Default (portable=false) emits no portable ISA flags.
	defaultCfg := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{"build_type": "Release", "backend": "-DGGML_NATIVE=ON", "portable": "false"}, Jobs: 1})[0].Command
	if slices.Contains(defaultCfg, "-DGGML_NATIVE=OFF") || slices.Contains(defaultCfg, "-DGGML_AVX512=OFF") {
		t.Fatalf("non-portable build emitted portable flags: %v", defaultCfg)
	}

	// portable=true omits conflicting -DGGML_NATIVE=ON on CPU builds and places flags before extra.
	portableCfg := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{
		"build_type": "Release",
		"backend":    "-DGGML_NATIVE=ON",
		"portable":   "true",
		"extra":      "-DGGML_AVX512=ON",
	}, Jobs: 1})[0].Command
	if slices.Contains(portableCfg, "-DGGML_NATIVE=ON") {
		t.Fatalf("portable cpu build kept conflicting -DGGML_NATIVE=ON: %v", portableCfg)
	}
	for _, want := range []string{
		"-DGGML_NATIVE=OFF", "-DGGML_SSE42=ON", "-DGGML_AVX=ON", "-DGGML_AVX2=ON",
		"-DGGML_FMA=ON", "-DGGML_F16C=ON", "-DGGML_BMI2=ON",
		"-DGGML_AVX_VNNI=OFF", "-DGGML_AVX512=OFF", "-DGGML_AVX512_VBMI=OFF",
		"-DGGML_AVX512_VNNI=OFF", "-DGGML_AVX512_BF16=OFF",
		"-DGGML_AMX_TILE=OFF", "-DGGML_AMX_INT8=OFF", "-DGGML_AMX_BF16=OFF",
	} {
		if !slices.Contains(portableCfg, want) {
			t.Fatalf("portable build missing %s: %v", want, portableCfg)
		}
	}
	if off, on := slices.Index(portableCfg, "-DGGML_AVX512=OFF"), slices.Index(portableCfg, "-DGGML_AVX512=ON"); on < off {
		t.Fatalf("extra must follow portable flags: %v", portableCfg)
	}

	// Non-amd64 portable builds disable native tuning without emitting x86-64 flags.
	armPortable := r.Steps(&Build{Host: &v1.HostProfile{Os: "linux", Arch: "arm64"}, Vars: map[string]string{
		"build_type": "Release",
		"backend":    "-DGGML_NATIVE=ON",
		"portable":   "true",
	}, Jobs: 1})[0].Command
	if !slices.Contains(armPortable, "-DGGML_NATIVE=OFF") || slices.Contains(armPortable, "-DGGML_NATIVE=ON") || slices.Contains(armPortable, "-DGGML_AVX2=ON") || slices.Contains(armPortable, "-DGGML_AVX512=OFF") {
		t.Fatalf("arm64 portable flags: %v", armPortable)
	}

	// cuda_fa_quants only applies when backend enables CUDA.
	cudaFA := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{
		"build_type":     "Release",
		"backend":        "-DGGML_CUDA=ON",
		"cuda_fa_quants": "all",
		"extra":          "-DGGML_CUDA_FA_QUANTS=f16",
	}, Jobs: 1})[0].Command
	faAll, faF16 := slices.Index(cudaFA, "-DGGML_CUDA_FA_QUANTS=all"), slices.Index(cudaFA, "-DGGML_CUDA_FA_QUANTS=f16")
	if faAll < 0 || faF16 < faAll {
		t.Fatalf("cuda_fa_quants flag order: %v", cudaFA)
	}
	vulkanFA := r.Steps(&Build{Host: nvidiaLinux(), Vars: map[string]string{
		"build_type":     "Release",
		"backend":        "-DGGML_VULKAN=ON",
		"cuda_fa_quants": "all",
	}, Jobs: 1})[0].Command
	if slices.Contains(vulkanFA, "-DGGML_CUDA_FA_QUANTS=all") {
		t.Fatalf("non-CUDA build emitted cuda_fa_quants: %v", vulkanFA)
	}
}

// audiocpp_server is built from the archive of a ref as the CPU build ran here on 0.9.7: a deployment build that
// says its version, the server alone unless a build names other targets
func TestAudioCppSteps(t *testing.T) {
	r := AudioCpp{}
	vars := map[string]string{}
	for _, v := range r.Vars() {
		vars[v.Name] = v.Default
	}
	want := [][]string{
		{"cmake", "-S", ".", "-B", "build", "-DCMAKE_BUILD_TYPE=Release", "-DAUDIOCPP_DEPLOYMENT_BUILD=ON", "-DAUDIOCPP_VERSION=0.9.7"},
		{"cmake", "--build", "build", "--config", "Release", "-j", "16", "--target", "audiocpp_server", "audiocpp_cli"},
	}
	steps := r.Steps(&Build{Ref: "v0.9.7", Vars: vars, Jobs: 16})
	for i, step := range steps {
		if len(steps) != len(want) || !slices.Equal(step.Command, want[i]) || step.Dir != "" {
			t.Fatalf("step %s of %d runs %v, want %v", step.Name, len(steps), step.Command, want[i])
		}
	}
	// A backend is one flag of the build, and CUDA names the devices it is for
	backends := map[string]string{}
	for _, v := range r.Variants() {
		if v.ID != "cpu" && v.Requires == "" {
			t.Fatalf("variant %s needs a requires phrase", v.ID)
		}
		backends[v.ID] = v.Vars(nvidiaLinux())["backend"]
	}
	if cuda := r.Variants()[0]; !cuda.Applies(nvidiaLinux()) || cuda.Vars(nvidiaLinux())["archs"] != "-DCMAKE_CUDA_ARCHITECTURES=86" || len(backends) != 5 ||
		backends["cuda"] != "-DENGINE_ENABLE_CUDA=ON" || backends["rocm"] != "-DENGINE_ENABLE_HIP=ON" || backends["vulkan"] != "-DENGINE_ENABLE_VULKAN=ON" || backends["metal"] != "-DENGINE_ENABLE_METAL=ON" || backends["cpu"] != "" {
		t.Fatalf("variants set %v", backends)
	}
	src := r.Source()
	if !src.Fetched() || src.String() != "github.com/0xShug0/audio.cpp" || src.Archive("v0.9.7") != "https://github.com/0xShug0/audio.cpp/archive/v0.9.7.tar.gz" {
		t.Fatalf("source %+v", src)
	}
	if r.Binary() != "audiocpp_server" || r.RuntimeID() != "audiocpp" || r.Outputs()[0] != "build/bin/audiocpp_server" || !slices.ContainsFunc(All(), func(x Recipe) bool { return x.ID() == r.ID() }) {
		t.Fatalf("recipe %s builds %s from %v", r.ID(), r.Binary(), r.Outputs())
	}
}
