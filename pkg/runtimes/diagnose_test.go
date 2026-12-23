package runtimes

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestDiagnosticsForRuntimes(t *testing.T) {
	queryNames := func(target DiagnosticTarget) []string {
		out := make([]string, len(target.Queries))
		for i, q := range target.Queries {
			out[i] = q.Name
		}
		return out
	}
	targetMap := func(rt Runtime) map[string]DiagnosticTarget {
		out := map[string]DiagnosticTarget{}
		for _, target := range DiagnosticsFor(rt) {
			out[target.Name] = target
		}
		return out
	}

	llama := targetMap(LlamaCpp{})
	for targetName, wantQueries := range map[string][]string{
		"server": {"help", "version", "list_devices"},
		"bench":  {"help", "version", "list_devices"},
		"rpc":    {"help"},
		"fit":    {"help", "version", "list_devices"},
	} {
		target, ok := llama[targetName]
		if !ok {
			t.Fatalf("LlamaCpp missing target %q", targetName)
		}
		if got := queryNames(target); !slices.Equal(got, wantQueries) {
			t.Fatalf("LlamaCpp target %s queries = %v, want %v", targetName, got, wantQueries)
		}
	}

	vllm := targetMap(VLLM{})
	if got := queryNames(vllm["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("VLLM server queries = %v", got)
	}
	if !slices.Equal(vllm["server"].Queries[0].Args, []string{"serve", "--help"}) {
		t.Fatalf("VLLM help args = %v", vllm["server"].Queries[0].Args)
	}
	for _, q := range vllm["server"].Queries {
		if q.Timeout != time.Minute {
			t.Fatalf("VLLM query %s timeout = %v, want 1m", q.Name, q.Timeout)
		}
	}

	vllmOmni := targetMap(VLLMOmni{})
	if got := queryNames(vllmOmni["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("VLLMOmni server queries = %v", got)
	}
	if got := queryNames(vllmOmni["python"]); !slices.Equal(got, []string{"version"}) {
		t.Fatalf("VLLMOmni python queries = %v", got)
	}
	if vllmOmni["server"].Queries[0].Timeout != time.Minute || vllmOmni["python"].Queries[0].Timeout != time.Minute {
		t.Fatalf("VLLMOmni timeouts = %v / %v, want 1m", vllmOmni["server"].Queries[0].Timeout, vllmOmni["python"].Queries[0].Timeout)
	}

	sglang := targetMap(SGLang{})
	if got := queryNames(sglang["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("SGLang server queries = %v", got)
	}
	if !slices.Equal(sglang["server"].Queries[0].Args, []string{"-m", "sglang.launch_server", "--help"}) {
		t.Fatalf("SGLang help args = %v", sglang["server"].Queries[0].Args)
	}
	for _, q := range sglang["server"].Queries {
		if q.Timeout != time.Minute {
			t.Fatalf("SGLang query %s timeout = %v, want 1m", q.Name, q.Timeout)
		}
	}

	sglangOmni := targetMap(SGLangOmni{})
	if got := queryNames(sglangOmni["server"]); !slices.Equal(got, []string{"help"}) {
		t.Fatalf("SGLangOmni server queries = %v", got)
	}
	if !slices.Equal(sglangOmni["server"].Queries[0].Args, []string{"serve", "--help"}) {
		t.Fatalf("SGLangOmni help args = %v", sglangOmni["server"].Queries[0].Args)
	}
	if got := queryNames(sglangOmni["python"]); !slices.Equal(got, []string{"version"}) {
		t.Fatalf("SGLangOmni python queries = %v", got)
	}
	if sglangOmni["server"].Queries[0].Timeout != time.Minute || sglangOmni["python"].Queries[0].Timeout != time.Minute {
		t.Fatalf("SGLangOmni timeouts = %v / %v, want 1m", sglangOmni["server"].Queries[0].Timeout, sglangOmni["python"].Queries[0].Timeout)
	}

	nemo := targetMap(NeMo{})
	if got := queryNames(nemo["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("NeMo server queries = %v", got)
	}
	if !slices.Equal(nemo["server"].Queries[0].Args, []string{"deploy_ray_inframework.py", "--help"}) {
		t.Fatalf("NeMo help args = %v", nemo["server"].Queries[0].Args)
	}
	for _, q := range nemo["server"].Queries {
		if q.Timeout != time.Minute {
			t.Fatalf("NeMo query %s timeout = %v, want 1m", q.Name, q.Timeout)
		}
	}
	nemoDir := t.TempDir()
	nemoPy := filepath.Join(nemoDir, "venv", "bin", "python")
	if runtime.GOOS == "windows" {
		nemoPy = filepath.Join(nemoDir, "venv", "Scripts", "python.exe")
	}
	if err := os.MkdirAll(filepath.Dir(nemoPy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nemoPy, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := nemo["server"].Resolve(&v1.Install{Dir: nemoDir, Path: filepath.Join(nemoDir, "deploy_ray_inframework.py")}); got != nemoPy {
		t.Fatalf("NeMo Resolve = %q, want %q", got, nemoPy)
	}

	audio := targetMap(AudioCpp{})
	if got := queryNames(audio["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("AudioCpp server queries = %v", got)
	}
	if got := queryNames(audio["cli"]); !slices.Equal(got, []string{"help", "list_loaders"}) {
		t.Fatalf("AudioCpp cli queries = %v", got)
	}

	sd := targetMap(SDCpp{})
	if got := queryNames(sd["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("SDCpp server queries = %v", got)
	}
	if got := queryNames(sd["rpc"]); !slices.Equal(got, []string{"help"}) {
		t.Fatalf("SDCpp rpc queries = %v", got)
	}

	// Default fallback for runtimes without Diagnoser.
	hear := targetMap(Hear{})
	if got := queryNames(hear["server"]); !slices.Equal(got, []string{"help", "version"}) {
		t.Fatalf("default fallback queries = %v", got)
	}
}

func TestLlamaCppDiagnosticResolvePrefersArtifactDir(t *testing.T) {
	dir := t.TempDir()
	outDir := filepath.Join(dir, "out")
	srcDir := filepath.Join(dir, "src", "build", "bin")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	server := filepath.Join(outDir, "llama-server")
	outBench := filepath.Join(outDir, "llama-bench")
	srcBench := filepath.Join(srcDir, "llama-bench")
	for _, p := range []string{server, outBench, srcBench} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	in := &v1.Install{
		Path:  server,
		Dir:   outDir,
		Facts: map[string]string{FactBench: srcBench},
	}
	var benchTarget DiagnosticTarget
	for _, target := range DiagnosticsFor(LlamaCpp{}) {
		if target.Name == "bench" {
			benchTarget = target
			break
		}
	}
	if got := benchTarget.Resolve(in); got != outBench {
		t.Fatalf("bench target resolved %q, want artifact binary %q", got, outBench)
	}
}

func TestResolveArtifactBinarySkipsSymlinkToDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}
	dir := t.TempDir()
	subDir := filepath.Join(dir, "nested")
	targetDir := filepath.Join(dir, "real-dir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink named llama-bench inside nested/ pointing to a directory.
	if err := os.Symlink(targetDir, filepath.Join(subDir, "llama-bench")); err != nil {
		t.Fatal(err)
	}
	if got := resolveArtifactBinary(Install{Dir: dir, Path: filepath.Join(dir, "llama-server")}, "llama-bench"); got != "" {
		t.Fatalf("resolveArtifactBinary returned directory symlink %q, want empty", got)
	}
}
