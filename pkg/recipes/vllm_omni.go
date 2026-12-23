package recipes

import (
	"slices"
	"time"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// vllm and its Omni plugin from PyPI in a virtual environment, on a Python uv fetches for it. The steps are the
// ones that installed vllm and vllm-omni, 0.32.0 pinned and 0.34.0 unpinned, on a host whose only Python was 3.14,
// which neither takes
type VLLMOmni struct{}

func (VLLMOmni) ID() string        { return "vllm-omni" }
func (VLLMOmni) RuntimeID() string { return "vllm-omni" }
func (VLLMOmni) Description() string {
	return "vllm and vllm-omni from PyPI in a virtual environment, on a Python uv fetches for it"
}
func (VLLMOmni) Source() Source  { return Source{} }
func (VLLMOmni) Tools() []string { return []string{"python3"} }
func (VLLMOmni) Facts() []string { return []string{"device.vendor", "device.compute_capability"} }

// vllm-omni takes one vllm version and no other, so one version names both
func (VLLMOmni) Vars() []Var {
	return []Var{
		{Name: "version", Label: "Version", Description: "Matching vllm-omni and vllm version. Leave empty for the latest."},
		{Name: "python", Label: "Python", Default: "3.12", Description: "Python version downloaded by uv. Must be supported by vllm. For vllm 0.32, use 3.11 to 3.13."},
		{Name: "extras", Label: "Extra packages", Description: "Additional packages to install, separated by spaces"},
	}
}

func (VLLMOmni) Variants() []Variant {
	return []Variant{
		{
			ID:          "cuda",
			Description: "The PyPI wheels, built for CUDA, with the torch build for this driver",
			Requires:    "an NVIDIA device",
			Applies:     func(h *v1.HostProfile) bool { return posix(h) && host.HasVendor(h, "nvidia") },
			Vars: func(*v1.HostProfile) map[string]string {
				return map[string]string{"backend": "--torch-backend=auto"}
			},
		},
	}
}

func (VLLMOmni) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// What the unpinned install runs in the environment's Python, on the install command it is handed: it reads the
// version of the plugin already in the environment and has the command install the vllm of that version beside it
const omniPair = `import importlib.metadata as m, os, sys; v = m.version("vllm-omni"); cmd = [*sys.argv[1:], "vllm==" + v, "vllm-omni==" + v]; print(*cmd, flush=True); os.execv(cmd[0], cmd)`

// The host's Python only bootstraps uv. uv then fetches the Python the environment runs on into the install's own
// directory, makes the environment on it, and resolves the wheels with the torch build for the installed driver.
// vllm-omni names no vllm among its requirements, so installing the plugin alone brings no vllm and no venv/bin/vllm.
// Pinned, one install names both. Unpinned, the plugin goes in first without its requirements, which settles the
// latest version this Python takes, and the install that follows pins vllm to the version that landed
func (VLLMOmni) Steps(b *Build) []Step {
	boot := b.Out + "/boot"
	uv := boot + "/bin/uv"
	python := b.Out + "/venv/bin/python"
	env := map[string]string{"UV_PYTHON_INSTALL_DIR": b.Out + "/python"}
	install := command(uv, "pip", "install", "--python", python)
	rest := append(args(b.Vars, "extras"), command(arg(b.Vars, "backend"))...)
	steps := []Step{
		{Name: "boot", Command: command("python3", "-m", "venv", boot)},
		{Name: "uv", Command: command(boot+"/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv")},
		{Name: "venv", Command: command(uv, "venv", "--python", arg(b.Vars, "python"), b.Out+"/venv"), Env: env},
	}
	if version := arg(b.Vars, "version"); version != "" {
		pins := []string{pin("vllm", version), pin("vllm-omni", version)}
		return append(steps, Step{Name: "install", Command: slices.Concat(install, pins, rest), Env: env})
	}
	return append(steps,
		Step{Name: "plugin", Command: slices.Concat(install, []string{"--no-deps", "vllm-omni"}), Env: env},
		Step{Name: "install", Command: slices.Concat([]string{python, "-c", omniPair}, install, rest), Env: env},
	)
}

func (VLLMOmni) Outputs() []string      { return nil }
func (VLLMOmni) Binary() string         { return "venv/bin/vllm" }
func (VLLMOmni) Timeout() time.Duration { return time.Hour }
func (VLLMOmni) Patches() []Patch       { return nil }
