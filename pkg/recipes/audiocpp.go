package recipes

import (
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// Builds audiocpp_server with the host backend.
type AudioCpp struct{}

func (AudioCpp) ID() string        { return "audiocpp" }
func (AudioCpp) RuntimeID() string { return "audiocpp" }
func (AudioCpp) Description() string {
	return "audiocpp_server compiled from a tag, branch, or commit of audio.cpp"
}

func (AudioCpp) Source() Source {
	return Source{
		Releases: "0xShug0/audio.cpp",
		Archive: func(ref string) string {
			return "https://github.com/0xShug0/audio.cpp/archive/" + ref + ".tar.gz"
		},
	}
}

func (AudioCpp) Tools() []string { return []string{"cmake", "cc", "c++"} }
func (AudioCpp) Facts() []string {
	return []string{"device.vendor", "device.compute_capability", "device.driver_version"}
}
func (AudioCpp) Vars() []Var {
	return []Var{
		{Name: "build_type", Label: "Build type", Default: "Release", Description: "The cmake build type", Choices: []string{"Release", "RelWithDebInfo", "Debug", "MinSizeRel"}},
		{Name: "extra", Label: "Extra cmake flags", Description: "Space-separated CMake flags, such as -DENGINE_ENABLE_NATIVE_CPU=OFF"},
		{Name: "targets", Label: "Targets", Default: "audiocpp_server audiocpp_cli", Description: "Space-separated CMake targets to build. Leave empty to build all targets."},
	}
}

func (AudioCpp) Variants() []Variant {
	return []Variant{
		{
			ID:          "cuda",
			Description: "CUDA kernels for the probed compute capabilities",
			Tools:       []string{"nvcc"},
			Requires:    "an NVIDIA device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "nvidia") },
			Vars: func(h *v1.HostProfile) map[string]string {
				return map[string]string{"backend": "-DENGINE_ENABLE_CUDA=ON", "archs": "-DCMAKE_CUDA_ARCHITECTURES=" + cudaArchitectures(h)}
			},
		},
		{
			ID:          "rocm",
			Description: "HIP kernels for AMD devices",
			Tools:       []string{"hipcc"},
			Requires:    "an AMD device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "amd") },
			Vars:        func(*v1.HostProfile) map[string]string { return map[string]string{"backend": "-DENGINE_ENABLE_HIP=ON"} },
		},
		{
			ID:          "metal",
			Description: "Metal on Apple silicon",
			Requires:    "Apple silicon",
			Applies:     func(h *v1.HostProfile) bool { return host.Is(h, "darwin", "arm64") },
			Vars: func(*v1.HostProfile) map[string]string {
				return map[string]string{"backend": "-DENGINE_ENABLE_METAL=ON"}
			},
		},
		{
			ID:          "vulkan",
			Description: "Vulkan shaders, works on any GPU with a Vulkan driver",
			Tools:       []string{"glslc"},
			Requires:    "a GPU",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasGPU(h) },
			Vars: func(*v1.HostProfile) map[string]string {
				return map[string]string{"backend": "-DENGINE_ENABLE_VULKAN=ON"}
			},
		},
		{
			ID:          "cpu",
			Description: "CPU only, with native instructions enabled by default",
			Applies:     posix,
			Vars:        func(*v1.HostProfile) map[string]string { return nil },
		},
	}
}

func (AudioCpp) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// A deployment build compiles every family's spec into the server.
func (AudioCpp) Steps(b *Build) []Step {
	configure := command("cmake", "-S", ".", "-B", "build",
		"-DCMAKE_BUILD_TYPE="+arg(b.Vars, "build_type"), arg(b.Vars, "backend"), arg(b.Vars, "archs"),
		"-DAUDIOCPP_DEPLOYMENT_BUILD=ON", "-DAUDIOCPP_VERSION="+strings.TrimPrefix(b.Ref, "v"))
	configure = append(configure, args(b.Vars, "extra")...)
	return []Step{
		{Name: "configure", Command: configure},
		{Name: "compile", Command: cmakeBuild(b)},
	}
}

// The server, the CLI that lists the families the build loads, and the catalog of their specs, which a release
// ships beside its server.
func (AudioCpp) Outputs() []string {
	return []string{"build/bin/audiocpp_server", "build/bin/audiocpp_cli*", "model_specs*"}
}
func (AudioCpp) Binary() string         { return "audiocpp_server" }
func (AudioCpp) Timeout() time.Duration { return 3 * time.Hour }
func (AudioCpp) Patches() []Patch       { return nil }
