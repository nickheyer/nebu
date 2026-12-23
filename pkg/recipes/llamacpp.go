package recipes

import (
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Builds llama-server with the host backend.
type LlamaCpp struct{}

func (LlamaCpp) ID() string        { return "llamacpp" }
func (LlamaCpp) RuntimeID() string { return "llamacpp" }
func (LlamaCpp) Description() string {
	return "llama-server compiled from a tag, branch, or commit of llama.cpp"
}

func (LlamaCpp) Source() Source {
	return Source{
		Releases: "ggml-org/llama.cpp",
		// GitHub serves a tag, a branch, or a commit alike at this path
		Archive: func(ref string) string {
			return "https://github.com/ggml-org/llama.cpp/archive/" + ref + ".tar.gz"
		},
	}
}

// cmake configures and drives the build, cc and c++ compile it
func (LlamaCpp) Tools() []string { return []string{"cmake", "cc", "c++"} }

// Facts lists host and device properties folded into the build identity hash, including CPU name
// and ISA flags so native builds hash per host microarchitecture.
func (LlamaCpp) Facts() []string {
	return []string{"device.vendor", "device.name", "device.flags", "device.compute_capability", "device.driver_version", "nvcc_version"}
}
func (LlamaCpp) Vars() []Var {
	return []Var{
		{Name: "build_type", Label: "Build type", Default: "Release", Description: "The cmake build type", Choices: []string{"Release", "RelWithDebInfo", "Debug", "MinSizeRel"}},
		{Name: "portable", Label: "Portable CPU ISA", Default: "false", Description: "Disable native tuning and restrict x86-64 builds to AVX2/FMA/F16C/BMI2", Choices: []string{"false", "true"}},
		{Name: "cuda_fa_quants", Label: "CUDA FA quants", Default: "", Description: "CUDA flash-attention quantization set, such as all. Leave empty for default."},
		{Name: "extra", Label: "Extra cmake flags", Description: "Space-separated CMake flags, such as -DGGML_CUDA_F16=ON. These override recipe flags."},
		{Name: "targets", Label: "Targets", Description: "Space-separated CMake targets, such as llama-server. Leave empty to build all targets."},
	}
}

// Builds on Linux and macOS. Windows uses published builds.
func posix(h *v1.HostProfile) bool { return h.GetOs() != "windows" }

func (LlamaCpp) Variants() []Variant {
	return []Variant{
		{
			ID:          "cuda",
			Description: "CUDA kernels for the probed compute capabilities",
			Tools:       []string{"nvcc"},
			Requires:    "an NVIDIA device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "nvidia") },
			Vars: func(h *v1.HostProfile) map[string]string {
				return map[string]string{"backend": "-DGGML_CUDA=ON", "archs": cudaArchFlag(h)}
			},
		},
		{
			ID:          "rocm",
			Description: "HIP kernels for AMD devices",
			Tools:       []string{"hipcc"},
			Requires:    "an AMD device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "amd") },
			Vars:        func(*v1.HostProfile) map[string]string { return map[string]string{"backend": "-DGGML_HIP=ON"} },
		},
		{
			ID:          "metal",
			Description: "Metal on Apple silicon",
			Requires:    "Apple silicon",
			Applies:     func(h *v1.HostProfile) bool { return host.Is(h, "darwin", "arm64") },
			Vars:        func(*v1.HostProfile) map[string]string { return map[string]string{"backend": "-DGGML_METAL=ON"} },
		},
		{
			ID:          "vulkan",
			Description: "Vulkan shaders, works on any GPU with a Vulkan driver",
			Tools:       []string{"glslc"},
			Requires:    "a GPU",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasGPU(h) },
			Vars:        func(*v1.HostProfile) map[string]string { return map[string]string{"backend": "-DGGML_VULKAN=ON"} },
		},
		{
			ID:          "cpu",
			Description: "CPU only with native instruction selection",
			Applies:     posix,
			Vars:        func(*v1.HostProfile) map[string]string { return map[string]string{"backend": "-DGGML_NATIVE=ON"} },
		},
	}
}

// cudaArchitectures formats unique NVIDIA compute capabilities for CMake, such as 8.6 to 86.
func cudaArchitectures(h *v1.HostProfile) string {
	var out []string
	seen := map[string]bool{}
	for _, d := range host.Vendor(h, "nvidia") {
		nvccVer := cudaToolkitVersion(h, d)
		arch := cudaArchForDevice(d.GetFacts()["compute_capability"], nvccVer)
		if arch == "" || seen[arch] {
			continue
		}
		seen[arch] = true
		out = append(out, arch)
	}
	return strings.Join(out, ";")
}

// cudaArchForDevice maps a compute capability string to a CMake CUDA architecture target.
// Blackwell 12.x devices use the arch-specific <cc>a-real target when nvcc is 12.8 or newer.
func cudaArchForDevice(cc, nvccVer string) string {
	norm := strings.ReplaceAll(strings.TrimSpace(cc), ".", "")
	if norm == "" {
		return ""
	}
	if len(norm) == 3 && strings.HasPrefix(norm, "12") && isASCIIDigits(norm) && nvccAtLeast(nvccVer, 12, 8) {
		return norm + "a-real"
	}
	return norm
}

func cudaToolkitVersion(h *v1.HostProfile, d *v1.Device) string {
	for _, v := range []string{
		d.GetFacts()["nvcc_version"],
		h.GetFacts()["nvcc_version"],
		d.GetFacts()["cuda_version"],
		h.GetFacts()["cuda_version"],
	} {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// nvccAtLeast reports whether ver parses to a major.minor version at least minMajor.minMinor.
func nvccAtLeast(ver string, minMajor, minMinor int) bool {
	m := cudaVersionRE.FindStringSubmatch(ver)
	if m == nil {
		return false
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	minor := 0
	if m[2] != "" {
		minor, err = strconv.Atoi(m[2])
		if err != nil {
			return false
		}
	}
	return major > minMajor || (major == minMajor && minor >= minMinor)
}

func isASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// Emits -DCMAKE_CUDA_ARCHITECTURES only when compute capabilities were probed.
func cudaArchFlag(h *v1.HostProfile) string {
	if cc := cudaArchitectures(h); cc != "" {
		return "-DCMAKE_CUDA_ARCHITECTURES=" + cc
	}
	return ""
}

func (LlamaCpp) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// Steps configures and compiles llama.cpp, leaving out the prebuilt web UI and OpenSSL by default.
func (LlamaCpp) Steps(b *Build) []Step {
	portable := strings.EqualFold(arg(b.Vars, "portable"), "true")
	backend := arg(b.Vars, "backend")
	if portable && backend == "-DGGML_NATIVE=ON" {
		backend = ""
	}
	configure := command("cmake", "-S", ".", "-B", "build",
		"-DCMAKE_BUILD_TYPE="+arg(b.Vars, "build_type"), backend, arg(b.Vars, "archs"),
		"-DBUILD_SHARED_LIBS=OFF", "-DLLAMA_BUILD_TESTS=OFF", "-DLLAMA_BUILD_EXAMPLES=OFF", "-DLLAMA_BUILD_SERVER=ON", "-DLLAMA_BUILD_TOOLS=ON", "-DGGML_RPC=ON",
		"-DLLAMA_USE_PREBUILT_UI=OFF", "-DLLAMA_OPENSSL=OFF")
	if portable {
		if b.Host == nil || b.Host.GetArch() == "" || b.Host.GetArch() == "amd64" {
			configure = append(configure, portableCPUFlags...)
		} else {
			configure = append(configure, "-DGGML_NATIVE=OFF")
		}
	}
	if faQuants := arg(b.Vars, "cuda_fa_quants"); faQuants != "" && strings.Contains(backend, "GGML_CUDA=ON") {
		configure = append(configure, "-DGGML_CUDA_FA_QUANTS="+faQuants)
	}
	configure = append(configure, rpathFlags(b.Host)...)
	configure = append(configure, args(b.Vars, "extra")...)
	return []Step{
		{Name: "configure", Command: configure},
		{Name: "compile", Command: cmakeBuild(b)},
	}
}

// Emits relative install RPATH flags so collected binaries resolve sibling shared libraries without the build tree.
func rpathFlags(h *v1.HostProfile) []string {
	osName := h.GetOs()
	if osName == "" {
		osName = runtime.GOOS
	}
	switch osName {
	case "windows":
		return nil
	case "darwin":
		return []string{"-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON", "-DCMAKE_INSTALL_RPATH=@loader_path"}
	default:
		return []string{"-DCMAKE_BUILD_WITH_INSTALL_RPATH=ON", "-DCMAKE_INSTALL_RPATH=$ORIGIN"}
	}
}

// Compiles a configured CMake tree, the targets a build names or else every one
func cmakeBuild(b *Build) []string {
	compile := command("cmake", "--build", "build", "--config", arg(b.Vars, "build_type"), "-j", strconv.Itoa(b.Jobs))
	if targets := args(b.Vars, "targets"); len(targets) > 0 {
		compile = append(append(compile, "--target"), targets...)
	}
	return compile
}

// Outputs lists the server, helper binaries, and shared libraries collected into the install directory.
func (LlamaCpp) Outputs() []string {
	return []string{
		"build/bin/llama-server",
		"build/bin/*rpc-server*",
		"build/bin/llama-fit-param*",
		"build/bin/llama-bench*",
		"build/bin/*.so*",
		"build/bin/*.dylib*",
		"build/bin/*.dll",
		"build/lib/*.so*",
		"build/lib/*.dylib*",
	}
}
func (LlamaCpp) Binary() string         { return "llama-server" }
func (LlamaCpp) Timeout() time.Duration { return 3 * time.Hour }

var (
	cudaVersionRE = regexp.MustCompile(`(\d+)(?:\.(\d+))?`)

	// portableCPUFlags disables host-specific x86-64 extensions above the AVX2/FMA/F16C/BMI2 baseline.
	portableCPUFlags = []string{
		"-DGGML_NATIVE=OFF",
		"-DGGML_SSE42=ON",
		"-DGGML_AVX=ON",
		"-DGGML_AVX2=ON",
		"-DGGML_FMA=ON",
		"-DGGML_F16C=ON",
		"-DGGML_BMI2=ON",
		"-DGGML_AVX_VNNI=OFF",
		"-DGGML_AVX512=OFF",
		"-DGGML_AVX512_VBMI=OFF",
		"-DGGML_AVX512_VNNI=OFF",
		"-DGGML_AVX512_BF16=OFF",
		"-DGGML_AMX_TILE=OFF",
		"-DGGML_AMX_INT8=OFF",
		"-DGGML_AMX_BF16=OFF",
	}
)
