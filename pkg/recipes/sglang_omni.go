package recipes

import (
	"slices"
	"time"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// SGLangOmni installs sglang-omni into a virtual environment of its own, since it pins its sglang, torch and Python.
type SGLangOmni struct{}

func (SGLangOmni) ID() string        { return "sglang-omni" }
func (SGLangOmni) RuntimeID() string { return "sglang-omni" }
func (SGLangOmni) Description() string {
	return "Install SGLang-Omni and its speech dependencies in a dedicated Python environment"
}
func (SGLangOmni) Source() Source  { return Source{} }
func (SGLangOmni) Tools() []string { return []string{"python3"} }
func (SGLangOmni) Facts() []string { return []string{"device.vendor", "device.compute_capability"} }

func (SGLangOmni) Vars() []Var {
	return []Var{
		{Name: "version", Label: "Version", Description: "PyPI version, latest when empty"},
		{Name: "ref", Label: "Source ref", Description: "Branch, tag or commit of sgl-project/sglang-omni to install instead of the PyPI release. Use main for models added since the latest release."},
		{Name: "python", Label: "Python", Default: "3.12", Description: "Python version uv fetches for the environment, 3.11 or 3.12"},
		{Name: "extras", Label: "Extra packages", Description: "Additional packages to install, separated by spaces, such as sglang-omni[fishaudio]"},
	}
}

func (SGLangOmni) Variants() []Variant {
	return []Variant{
		{
			ID:          "cuda",
			Description: "The PyPI wheels, built for CUDA 13",
			Requires:    "an NVIDIA device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "nvidia") },
			Vars:        func(*v1.HostProfile) map[string]string { return nil },
		},
	}
}

func (SGLangOmni) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// The host's Python bootstraps uv, which fetches the Python the environment runs on.
func (SGLangOmni) Steps(b *Build) []Step {
	boot := b.Out + "/boot"
	uv := boot + "/bin/uv"
	python := b.Out + "/venv/bin/python"
	env := map[string]string{"UV_PYTHON_INSTALL_DIR": b.Out + "/python"}
	pkg := pin("sglang-omni", arg(b.Vars, "version"))
	if ref := arg(b.Vars, "ref"); ref != "" {
		pkg = "sglang-omni @ https://github.com/sgl-project/sglang-omni/archive/" + ref + ".tar.gz"
	}
	return []Step{
		{Name: "boot", Command: command("python3", "-m", "venv", boot)},
		{Name: "uv", Command: command(boot+"/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv")},
		{Name: "venv", Command: command(uv, "venv", "--python", arg(b.Vars, "python"), b.Out+"/venv"), Env: env},
		{Name: "install", Command: slices.Concat(command(uv, "pip", "install", "--python", python, "--prerelease=allow", pkg), args(b.Vars, "extras")), Env: env},
	}
}

func (SGLangOmni) Outputs() []string      { return nil }
func (SGLangOmni) Binary() string         { return "venv/bin/sgl-omni" }
func (SGLangOmni) Timeout() time.Duration { return time.Hour }
func (SGLangOmni) Patches() []Patch       { return nil }
