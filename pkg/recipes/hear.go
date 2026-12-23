package recipes

import (
	"strings"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Compiles nebu's transcription server and fetches ONNX Runtime's shared library
type NebuHear struct{}

func (NebuHear) ID() string        { return "nebu-hear" }
func (NebuHear) RuntimeID() string { return "nebu-hear" }
func (NebuHear) Description() string {
	return "nebu-hear compiled from a tag, branch, or commit of nebu, with ONNX Runtime's library from its package on PyPI, on a Python uv fetches for it"
}

func (NebuHear) Source() Source {
	return Source{
		Releases: "lotekrelay/nebu",
		Archive: func(ref string) string {
			return "https://github.com/lotekrelay/nebu/archive/" + ref + ".tar.gz"
		},
	}
}

func (NebuHear) Tools() []string { return []string{"go", "python3"} }
func (NebuHear) Facts() []string { return nil }

func (NebuHear) Vars() []Var {
	return []Var{
		{Name: "onnxruntime", Label: "ONNX Runtime", Description: "ONNX Runtime's version on PyPI, 1.23 or later, latest when empty"},
		{Name: "python", Label: "Python", Default: "3.12", Description: "Python version uv fetches for the environment"},
	}
}

func (NebuHear) Variants() []Variant {
	return []Variant{
		{
			ID:          "cpu",
			Description: "CPU library on Linux",
			Requires:    "Linux",
			Applies:     func(h *v1.HostProfile) bool { return h.GetOs() == "linux" },
			Vars:        func(*v1.HostProfile) map[string]string { return nil },
		},
	}
}

func (NebuHear) Sandbox() Sandbox {
	return Sandbox{Kind: v1.SandboxKind_SANDBOX_KIND_HOST, CLIs: []string{"podman", "docker", "nerdctl"}}
}

func (NebuHear) Steps(b *Build) []Step {
	tmp := b.Src + "/.ort-build"
	boot := tmp + "/boot"
	uv := boot + "/bin/uv"
	venv := tmp + "/venv"
	env := map[string]string{"UV_PYTHON_INSTALL_DIR": tmp + "/python"}
	return []Step{
		{Name: "server", Command: command("go", "build", "-trimpath", "-ldflags=-s -w -X main.releaseVersion="+strings.TrimPrefix(b.Ref, "v"), "-o", b.Out+"/nebu-hear", "./cmd/nebu-hear"),
			Env: map[string]string{"CGO_ENABLED": "0"}},
		{Name: "boot", Command: command("python3", "-m", "venv", boot)},
		{Name: "uv", Command: command(boot+"/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv")},
		{Name: "venv", Command: command(uv, "venv", "--python", arg(b.Vars, "python"), venv), Env: env},
		{Name: "install", Command: command(uv, "pip", "install", "--python", venv+"/bin/python", pin("onnxruntime", arg(b.Vars, "onnxruntime"))), Env: env},
		{Name: "library", Command: command("sh", "-c", `lib="$(ls "$1"/lib/python*/site-packages/onnxruntime/capi/libonnxruntime.so.* | head -n 1)" && cp -L "$lib" "$0"/libonnxruntime.so && test -s "$0"/libonnxruntime.so`, b.Out, venv)},
	}
}

func (NebuHear) Outputs() []string      { return nil }
func (NebuHear) Binary() string         { return "nebu-hear" }
func (NebuHear) Timeout() time.Duration { return 20 * time.Minute }
func (NebuHear) Patches() []Patch       { return nil }
