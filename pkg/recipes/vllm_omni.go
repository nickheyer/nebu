package recipes

import (
	"time"

	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// vllm and its Omni plugin from PyPI in a virtual environment, on a Python uv fetches for it. The steps are the
// ones that installed vllm 0.32.0 and vllm-omni 0.32.0 on a host whose only Python was 3.14, which neither takes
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
		{Name: "version", Label: "Version", Description: "version of vllm-omni and of the vllm it is built against, latest when empty"},
		{Name: "python", Label: "Python", Default: "3.12", Description: "Python version uv fetches for the environment, one vllm takes: 3.11 to 3.13 for vllm 0.32"},
		{Name: "extras", Label: "Extra packages", Description: "more requirements installed with it, space separated"},
	}
}

func (VLLMOmni) Variants() []Variant {
	return []Variant{
		{
			ID:          "cuda",
			Description: "The PyPI wheels, built for CUDA, with the torch build for this driver",
			Requires:    "an NVIDIA device",
			Applies:     func(h *v1.HostProfile) bool { return host.HasVendor(h, "nvidia") },
			Vars: func(*v1.HostProfile) map[string]string {
				return map[string]string{"backend": "--torch-backend=auto"}
			},
		},
	}
}

func (VLLMOmni) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// The host's Python only bootstraps uv. uv then fetches the Python the environment runs on into the install's own
// directory, makes the environment on it, and resolves the wheels with the torch build for the installed driver
func (VLLMOmni) Steps(b *Build) []Step {
	boot := b.Out + "/boot"
	uv := boot + "/bin/uv"
	python := b.Out + "/venv/bin/python"
	env := map[string]string{"UV_PYTHON_INSTALL_DIR": b.Out + "/python"}
	version := arg(b.Vars, "version")
	// The plugin names the vllm it needs, so an unpinned install lets it choose
	wheels := []string{"vllm-omni"}
	if version != "" {
		wheels = []string{pin("vllm", version), pin("vllm-omni", version)}
	}
	install := append(command(uv, "pip", "install", "--python", python), wheels...)
	install = append(install, args(b.Vars, "extras")...)
	install = append(install, command(arg(b.Vars, "backend"))...)
	return []Step{
		{Name: "boot", Command: command("python3", "-m", "venv", boot)},
		{Name: "uv", Command: command(boot+"/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv")},
		{Name: "venv", Command: command(uv, "venv", "--python", arg(b.Vars, "python"), b.Out+"/venv"), Env: env},
		{Name: "install", Command: install, Env: env},
	}
}

func (VLLMOmni) Outputs() []string      { return nil }
func (VLLMOmni) Binary() string         { return "venv/bin/vllm" }
func (VLLMOmni) Timeout() time.Duration { return time.Hour }
func (VLLMOmni) Patches() []Patch       { return nil }
