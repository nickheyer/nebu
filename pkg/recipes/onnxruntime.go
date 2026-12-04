package recipes

import (
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
)

// ONNXRuntime fetches ONNX Runtime's shared library from its package on PyPI.
type ONNXRuntime struct{}

func (ONNXRuntime) ID() string        { return "onnxruntime" }
func (ONNXRuntime) RuntimeID() string { return "nebu-hear" }
func (ONNXRuntime) Description() string {
	return "ONNX Runtime's library from its package on PyPI, on a Python uv fetches for it"
}
func (ONNXRuntime) Source() Source  { return Source{} }
func (ONNXRuntime) Tools() []string { return []string{"python3"} }
func (ONNXRuntime) Facts() []string { return nil }

func (ONNXRuntime) Vars() []Var {
	return []Var{
		{Name: "version", Label: "Version", Description: "PyPI version, 1.23 or later, latest when empty"},
		{Name: "python", Label: "Python", Default: "3.12", Description: "Python version uv fetches for the environment"},
	}
}

func (ONNXRuntime) Variants() []Variant {
	return []Variant{
		{
			ID:          "cpu",
			Description: "CPU library",
			Applies:     func(*v1.HostProfile) bool { return true },
			Vars:        func(*v1.HostProfile) map[string]string { return nil },
		},
	}
}

func (ONNXRuntime) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

// The host's Python bootstraps uv, which fetches the Python the package installs under. The last step links the
// versioned library to the name an install is known by.
func (ONNXRuntime) Steps(b *Build) []Step {
	boot := b.Out + "/boot"
	uv := boot + "/bin/uv"
	env := map[string]string{"UV_PYTHON_INSTALL_DIR": b.Out + "/python"}
	return []Step{
		{Name: "boot", Command: command("python3", "-m", "venv", boot)},
		{Name: "uv", Command: command(boot+"/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv")},
		{Name: "venv", Command: command(uv, "venv", "--python", arg(b.Vars, "python"), b.Out+"/venv"), Env: env},
		{Name: "install", Command: command(uv, "pip", "install", "--python", b.Out+"/venv/bin/python", pin("onnxruntime", arg(b.Vars, "version"))), Env: env},
		{Name: "library", Command: command("sh", "-c", `ln -sf "$(ls "$0"/venv/lib/python*/site-packages/onnxruntime/capi/libonnxruntime.so.* | head -n 1)" "$0"/libonnxruntime.so && test -e "$0"/libonnxruntime.so`, b.Out)},
	}
}

func (ONNXRuntime) Outputs() []string      { return nil }
func (ONNXRuntime) Binary() string         { return "libonnxruntime.so" }
func (ONNXRuntime) Timeout() time.Duration { return 20 * time.Minute }
func (ONNXRuntime) Patches() []Patch       { return nil }
