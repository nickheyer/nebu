package runtimes

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// QueryCapabilities names the built-in diagnostic query that returns persisted install facts
// and available diagnostic targets without running an external command.
const QueryCapabilities = "capabilities"

// DiagnosticQuery defines one allowlisted read-only command invocation for a runtime binary.
type DiagnosticQuery struct {
	Name        string
	Args        []string
	Description string
	Timeout     time.Duration
}

// DiagnosticTarget identifies one inspectable binary in an install and its allowlisted queries.
type DiagnosticTarget struct {
	Name        string
	Description string
	Resolve     func(in *v1.Install) string
	Queries     []DiagnosticQuery
}

// Diagnoser exposes allowlisted read-only diagnostic targets for a runtime's installed binaries.
type Diagnoser interface {
	Diagnostics() []DiagnosticTarget
}

var (
	_ Diagnoser = LlamaCpp{}
	_ Diagnoser = VLLM{}
	_ Diagnoser = VLLMOmni{}
	_ Diagnoser = SGLang{}
	_ Diagnoser = SGLangOmni{}
	_ Diagnoser = NeMo{}
	_ Diagnoser = AudioCpp{}
	_ Diagnoser = SDCpp{}
)

// Diagnostics returns allowlisted read-only diagnostic targets for llama.cpp installs.
func (LlamaCpp) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "llama-server HTTP inference server",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show llama-server flags and defaults"},
				{Name: "version", Args: []string{"--version"}, Description: "Show llama-server version and build info"},
				{Name: "list_devices", Args: []string{"--list-devices"}, Description: "List compute devices visible to llama-server"},
			},
		},
		{
			Name:        "bench",
			Description: "llama-bench offline benchmark tool",
			Resolve: func(in *v1.Install) string {
				return resolveInstallTool(in, FactBench, "llama-bench")
			},
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show llama-bench flags, choices, and defaults"},
				{Name: "version", Args: []string{"--version"}, Description: "Show llama-bench version and build info"},
				{Name: "list_devices", Args: []string{"--list-devices"}, Description: "List compute devices visible to llama-bench"},
			},
		},
		{
			Name:        "rpc",
			Description: "ggml RPC stage server",
			Resolve: func(in *v1.Install) string {
				return resolveInstallTool(in, factRPC, rpcServerNames...)
			},
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show rpc-server flags and usage"},
			},
		},
		{
			Name:        "fit",
			Description: "llama-fit-params memory sizing helper",
			Resolve: func(in *v1.Install) string {
				return resolveInstallTool(in, factFitParams, "llama-fit-params")
			},
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show llama-fit-params flags and usage"},
				{Name: "version", Args: []string{"--version"}, Description: "Show llama-fit-params version and build info"},
				{Name: "list_devices", Args: []string{"--list-devices"}, Description: "List compute devices visible to llama-fit-params"},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for vLLM installs.
func (VLLM) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "vLLM server CLI",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"serve", "--help"}, Description: "Show vllm serve flags and defaults", Timeout: time.Minute},
				{Name: "version", Args: []string{"--version"}, Description: "Show vLLM version", Timeout: time.Minute},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for vLLM-Omni installs.
func (VLLMOmni) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "vLLM-Omni server CLI",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"serve", "--help"}, Description: "Show vllm serve flags and defaults", Timeout: time.Minute},
				{Name: "version", Args: []string{"--version"}, Description: "Show vLLM version", Timeout: time.Minute},
			},
		},
		{
			Name:        "python",
			Description: "vLLM-Omni Python environment",
			Resolve:     installPython,
			Queries: []DiagnosticQuery{
				{Name: "version", Args: []string{"-c", "import importlib.metadata as m; print(m.version('vllm-omni'))"}, Description: "Show installed vllm-omni package version", Timeout: time.Minute},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for SGLang installs.
func (SGLang) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "SGLang launch_server module",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"-m", "sglang.launch_server", "--help"}, Description: "Show sglang.launch_server flags and defaults", Timeout: time.Minute},
				{Name: "version", Args: []string{"-c", "import sglang; print(sglang.__version__)"}, Description: "Show installed sglang package version", Timeout: time.Minute},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for SGLang-Omni installs.
func (SGLangOmni) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "SGLang-Omni server CLI",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"serve", "--help"}, Description: "Show sgl-omni serve flags and defaults", Timeout: time.Minute},
			},
		},
		{
			Name:        "python",
			Description: "SGLang-Omni Python environment",
			Resolve:     installPython,
			Queries: []DiagnosticQuery{
				{Name: "version", Args: []string{"-c", "import importlib.metadata as m; print(m.version('sglang-omni'))"}, Description: "Show installed sglang-omni package version", Timeout: time.Minute},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for NeMo installs.
func (NeMo) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "NeMo deploy Python environment",
			Resolve:     installPython,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"deploy_ray_inframework.py", "--help"}, Description: "Show NeMo deploy_ray_inframework.py flags and defaults", Timeout: time.Minute},
				{Name: "version", Args: []string{"-c", "from nemo_export_deploy_common.package_info import __version__; print(__version__)"}, Description: "Show installed nemo-export-deploy package version", Timeout: time.Minute},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for audio.cpp installs.
func (AudioCpp) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "audiocpp_server HTTP audio server",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show audiocpp_server flags and defaults"},
				{Name: "version", Args: []string{"--version"}, Description: "Show audiocpp_server version and compiled backends"},
			},
		},
		{
			Name:        "cli",
			Description: "audiocpp_cli helper tool",
			Resolve: func(in *v1.Install) string {
				return resolveInstallTool(in, "", "audiocpp_cli")
			},
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show audiocpp_cli flags and usage"},
				{Name: "list_loaders", Args: []string{"--list-loaders"}, Description: "List model family loaders compiled into audio.cpp"},
			},
		},
	}
}

// Diagnostics returns allowlisted read-only diagnostic targets for stable-diffusion.cpp installs.
func (SDCpp) Diagnostics() []DiagnosticTarget {
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "sd-server diffusion server",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show sd-server flags and defaults"},
				{Name: "version", Args: []string{"--version"}, Description: "Show sd-server version and commit"},
			},
		},
		{
			Name:        "rpc",
			Description: "ggml RPC denoiser stage server",
			Resolve: func(in *v1.Install) string {
				return resolveInstallTool(in, factRPC, rpcServerNames...)
			},
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show rpc-server flags and usage"},
			},
		},
	}
}

// DiagnosticsFor returns the allowlisted read-only diagnostic targets for rt.
// Runtimes that do not implement [Diagnoser] default to a "server" target with "help" and "version".
func DiagnosticsFor(rt Runtime) []DiagnosticTarget {
	if d, ok := rt.(Diagnoser); ok {
		return d.Diagnostics()
	}
	return []DiagnosticTarget{
		{
			Name:        "server",
			Description: "Primary runtime executable",
			Resolve:     installPath,
			Queries: []DiagnosticQuery{
				{Name: "help", Args: []string{"--help"}, Description: "Show command-line usage and flags"},
				{Name: "version", Args: []string{"--version"}, Description: "Show binary version and build info"},
			},
		},
	}
}

func installPath(in *v1.Install) string {
	return strings.TrimSpace(in.GetPath())
}

func installPython(in *v1.Install) string {
	if in == nil {
		return ""
	}
	view := Install{Path: in.GetPath(), Dir: in.GetDir(), Version: in.GetVersion()}
	for _, name := range toolNames("python", "python3") {
		for _, dir := range artifactDirs(view.Path, view.Dir) {
			cand := filepath.Join(dir, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand
			}
		}
	}
	if dir := strings.TrimSpace(view.Dir); dir != "" {
		for _, name := range toolNames("python", "python3") {
			for _, sub := range []string{"bin", "Scripts"} {
				cand := filepath.Join(dir, "venv", sub, name)
				if info, err := os.Stat(cand); err == nil && !info.IsDir() {
					return cand
				}
			}
		}
	}
	if strings.TrimSpace(view.Path) != "" {
		if p := pythonOf(view); p != "" && p != "python3" {
			return p
		}
	}
	return ""
}

func toolNames(names ...string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
			name += ".exe"
		}
		out = append(out, name)
	}
	return out
}

func artifactDirs(path, dir string) []string {
	var dirs []string
	add := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if strings.TrimSpace(path) != "" {
		add(filepath.Dir(path))
	}
	if strings.TrimSpace(dir) != "" {
		add(dir)
		add(filepath.Join(dir, "bin"))
	}
	return dirs
}

// resolveArtifactBinary looks for the first matching executable strictly within the install artifact directory.
func resolveArtifactBinary(in Install, names ...string) string {
	targets := toolNames(names...)
	for _, dir := range artifactDirs(in.Path, in.Dir) {
		for _, name := range targets {
			cand := filepath.Join(dir, name)
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return cand
			}
		}
	}
	if dir := strings.TrimSpace(in.Dir); dir != "" {
		var found string
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if slices.Contains(targets, d.Name()) {
				if info, statErr := os.Stat(p); statErr == nil && !info.IsDir() {
					found = p
					return fs.SkipAll
				}
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

func resolveInstallTool(in *v1.Install, factKey string, names ...string) string {
	if in == nil {
		return ""
	}
	view := Install{Path: in.GetPath(), Dir: in.GetDir(), Version: in.GetVersion()}
	if found := resolveArtifactBinary(view, names...); found != "" {
		return found
	}
	if factKey != "" {
		return strings.TrimSpace(in.GetFacts()[factKey])
	}
	return ""
}
