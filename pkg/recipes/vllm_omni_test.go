package recipes

import (
	"slices"
	"strings"
	"testing"
)

// The steps are the ones that built the install OmniVoice was served from: the host's Python makes an environment
// for uv alone, uv fetches the Python the server runs on and makes its environment, and one install resolves vllm
// and the plugin at one version with the torch build for the host's driver
func TestVLLMOmniSteps(t *testing.T) {
	steps := VLLMOmni{}.Steps(&Build{Out: "/out", Vars: map[string]string{"version": "0.32.0", "python": "3.12", "backend": "--torch-backend=auto"}})
	want := [][]string{
		{"python3", "-m", "venv", "/out/boot"},
		{"/out/boot/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv"},
		{"/out/boot/bin/uv", "venv", "--python", "3.12", "/out/venv"},
		{"/out/boot/bin/uv", "pip", "install", "--python", "/out/venv/bin/python", "vllm==0.32.0", "vllm-omni==0.32.0", "--torch-backend=auto"},
	}
	if len(steps) != len(want) {
		t.Fatalf("%d steps", len(steps))
	}
	for i, step := range steps {
		if !slices.Equal(step.Command, want[i]) {
			t.Fatalf("step %s runs %v, want %v", step.Name, step.Command, want[i])
		}
	}
	// The Python uv fetches lands inside the install, so removing the install removes it
	for _, step := range steps[2:] {
		if step.Env["UV_PYTHON_INSTALL_DIR"] != "/out/python" {
			t.Fatalf("step %s fetches its Python to %q", step.Name, step.Env["UV_PYTHON_INSTALL_DIR"])
		}
	}
	// Unpinned, the plugin goes in alone first, since it names no vllm among its requirements and an install of it
	// alone leaves no venv/bin/vllm. The install after it reads the version that landed and pins vllm to it, and
	// extras ride as arguments of their own
	loose := VLLMOmni{}.Steps(&Build{Out: "/out", Vars: map[string]string{"python": "3.12", "extras": " vllm-omni[demo]  soundfile ", "backend": "--torch-backend=auto"}})
	if len(loose) != 5 || loose[3].Name != "plugin" || loose[4].Name != "install" {
		t.Fatalf("unpinned steps %+v", loose)
	}
	if want := []string{"/out/boot/bin/uv", "pip", "install", "--python", "/out/venv/bin/python", "--no-deps", "vllm-omni"}; !slices.Equal(loose[3].Command, want) {
		t.Fatalf("plugin step runs %v, want %v", loose[3].Command, want)
	}
	pair := loose[4].Command
	if !slices.Equal(pair[:2], []string{"/out/venv/bin/python", "-c"}) || !strings.Contains(pair[2], `"vllm==" + v`) || !strings.Contains(pair[2], `"vllm-omni==" + v`) {
		t.Fatalf("unpinned install %v", pair)
	}
	if want := []string{"/out/boot/bin/uv", "pip", "install", "--python", "/out/venv/bin/python", "vllm-omni[demo]", "soundfile", "--torch-backend=auto"}; !slices.Equal(pair[3:], want) || slices.Contains(pair, "") {
		t.Fatalf("unpinned install hands on %v, want %v", pair[3:], want)
	}
	for _, step := range loose[2:] {
		if step.Env["UV_PYTHON_INSTALL_DIR"] != "/out/python" {
			t.Fatalf("step %s fetches its Python to %q", step.Name, step.Env["UV_PYTHON_INSTALL_DIR"])
		}
	}
	r := VLLMOmni{}
	if r.Binary() != "venv/bin/vllm" || r.RuntimeID() != "vllm-omni" || r.Source().Fetched() || !slices.Contains(r.Tools(), "python3") {
		t.Fatalf("recipe %s builds %s from %v", r.ID(), r.Binary(), r.Source())
	}
	variants := r.Variants()
	if len(variants) != 1 || variants[0].ID != "cuda" || !strings.Contains(variants[0].Vars(nvidiaLinux())["backend"], "--torch-backend") {
		t.Fatalf("variants %+v", variants)
	}
	var names []string
	for _, v := range r.Vars() {
		if v.Description == "" {
			t.Fatalf("var %s says nothing of itself", v.Name)
		}
		names = append(names, v.Name)
	}
	if !slices.Equal(names, []string{"version", "python", "extras"}) {
		t.Fatalf("vars %v", names)
	}
	if !slices.ContainsFunc(All(), func(x Recipe) bool { return x.ID() == r.ID() }) {
		t.Fatal("the recipe ships")
	}
}

// sglang-omni goes into an environment of its own on a Python uv fetches, from PyPI as its guide installs it, or
// from the archive of a ref of its repository for a model no release serves yet
func TestSGLangOmniSteps(t *testing.T) {
	r := SGLangOmni{}
	steps := r.Steps(&Build{Out: "/out", Vars: map[string]string{"version": "0.2.0", "python": "3.12"}})
	want := [][]string{
		{"python3", "-m", "venv", "/out/boot"},
		{"/out/boot/bin/python", "-m", "pip", "install", "--upgrade", "pip", "uv"},
		{"/out/boot/bin/uv", "venv", "--python", "3.12", "/out/venv"},
		{"/out/boot/bin/uv", "pip", "install", "--python", "/out/venv/bin/python", "--prerelease=allow", "sglang-omni==0.2.0"},
	}
	for i, step := range steps {
		if len(steps) != len(want) || !slices.Equal(step.Command, want[i]) || i >= 2 && step.Env["UV_PYTHON_INSTALL_DIR"] != "/out/python" {
			t.Fatalf("step %s of %d runs %v with %v, want %v", step.Name, len(steps), step.Command, step.Env, want[i])
		}
	}
	// A ref stands over a version, and extras ride as arguments of their own
	main := r.Steps(&Build{Out: "/out", Vars: map[string]string{"version": "0.2.0", "ref": " main ", "python": "3.11", "extras": " soundfile  sglang-omni[fishaudio] "}})
	if got, want := main[3].Command[6:], []string{"sglang-omni @ https://github.com/sgl-project/sglang-omni/archive/main.tar.gz", "soundfile", "sglang-omni[fishaudio]"}; !slices.Equal(got, want) || main[2].Command[3] != "3.11" {
		t.Fatalf("install from a ref runs %v", main[3].Command)
	}
	if latest := r.Steps(&Build{Out: "/out", Vars: map[string]string{"python": "3.12"}})[3].Command; latest[len(latest)-1] != "sglang-omni" || slices.Contains(latest, "") {
		t.Fatalf("unpinned install %v", latest)
	}
	if r.Binary() != "venv/bin/sgl-omni" || r.RuntimeID() != "sglang-omni" || r.Source().Fetched() || !r.Variants()[0].Applies(nvidiaLinux()) || !slices.ContainsFunc(All(), func(x Recipe) bool { return x.ID() == r.ID() }) {
		t.Fatalf("recipe %s builds %s from %v", r.ID(), r.Binary(), r.Source())
	}
}
