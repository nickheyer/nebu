package probes

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lotekrelay/nebu/pkg/host"
)

var (
	nvccVVersionRE       = regexp.MustCompile(`\bV(\d+\.\d+(?:\.\d+)?)`)
	nvccReleaseVersionRE = regexp.MustCompile(`(?i)\brelease\s+(\d+\.\d+(?:\.\d+)?)`)
	cudaToolkitDirs      = []string{"/usr/local/cuda/bin", "/opt/cuda/bin"}
)

// cudaToolkit probes the installed CUDA compiler version via nvcc --version.
type cudaToolkit struct {
	bin string
}

func (cudaToolkit) ID() string          { return "cuda-toolkit" }
func (cudaToolkit) Description() string { return "CUDA compiler toolkit version" }
func (cudaToolkit) Runs(string, string) bool {
	return true
}

func (p cudaToolkit) Run(ctx context.Context) host.Result {
	path := findNVCCBinary(p.bin)
	if path == "" {
		return skipped("nvcc not found")
	}
	out, res, ok := command(ctx, 0, path, "--version")
	if !ok {
		return res
	}
	ver, ok := parseNVCCVersion(out)
	if !ok {
		return failed(fmt.Errorf("nvcc --version printed no recognizable release version"))
	}
	return found(nil, nil, map[string]string{"nvcc_version": ver}, "nvcc "+ver)
}

// findNVCCBinary locates nvcc from an explicit override, PATH, CUDA_HOME/CUDA_PATH,
// or standard toolkit directories.
func findNVCCBinary(explicit string) string {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		path, err := exec.LookPath(explicit)
		if err != nil {
			return ""
		}
		return path
	}
	if path, err := exec.LookPath("nvcc"); err == nil {
		return path
	}
	var dirs []string
	for _, env := range []string{"CUDA_HOME", "CUDA_PATH"} {
		if root := strings.TrimSpace(os.Getenv(env)); root != "" {
			dirs = append(dirs, filepath.Join(root, "bin"))
		}
	}
	dirs = append(dirs, cudaToolkitDirs...)
	for _, dir := range dirs {
		if path, err := exec.LookPath(filepath.Join(dir, "nvcc")); err == nil {
			return path
		}
	}
	return ""
}

// parseNVCCVersion extracts the CUDA compiler release version from nvcc --version output.
func parseNVCCVersion(out []byte) (string, bool) {
	text := string(out)
	if m := nvccVVersionRE.FindStringSubmatch(text); m != nil {
		return m[1], true
	}
	if m := nvccReleaseVersionRE.FindStringSubmatch(text); m != nil {
		return m[1], true
	}
	return "", false
}
