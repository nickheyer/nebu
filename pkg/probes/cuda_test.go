package probes

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestParseNVCCVersion(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want string
		ok   bool
	}{
		{
			name: "cuda 12.8 standard output",
			out: "nvcc: NVIDIA (R) Cuda compiler driver\n" +
				"Copyright (c) 2005-2025 NVIDIA Corporation\n" +
				"Built on Wed_Jan_15_19:20:09_PST_2025\n" +
				"Cuda compilation tools, release 12.8, V12.8.61\n" +
				"Build cuda_12.8.r12.8/compiler.35404655_0\n",
			want: "12.8.61",
			ok:   true,
		},
		{
			name: "cuda 13.0 output",
			out:  "Cuda compilation tools, release 13.0, V13.0.48\n",
			want: "13.0.48",
			ok:   true,
		},
		{
			name: "release fallback without V token",
			out:  "Cuda compilation tools, release 12.9\n",
			want: "12.9",
			ok:   true,
		},
		{
			name: "unparseable output",
			out:  "not a cuda compiler\n",
			want: "",
			ok:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseNVCCVersion([]byte(tc.out))
			if ok != tc.ok || got != tc.want {
				t.Fatalf("parseNVCCVersion = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCUDAToolkitProbe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell script stub")
	}
	dir := t.TempDir()
	fakeNVCC := filepath.Join(dir, "nvcc")
	script := "#!/bin/sh\necho 'nvcc: NVIDIA (R) Cuda compiler driver'\necho 'Cuda compilation tools, release 12.8, V12.8.93'\n"
	if err := os.WriteFile(fakeNVCC, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	res := (cudaToolkit{bin: fakeNVCC}).Run(context.Background())
	if res.Status != v1.ProbeStatus_PROBE_STATUS_OK {
		t.Fatalf("status = %v detail=%q, want OK", res.Status, res.Detail)
	}
	if got := res.Facts["nvcc_version"]; got != "12.8.93" {
		t.Fatalf("nvcc_version = %q, want 12.8.93", got)
	}

	// Missing explicit binary reports skipped.
	missing := (cudaToolkit{bin: filepath.Join(dir, "missing-nvcc")}).Run(context.Background())
	if missing.Status != v1.ProbeStatus_PROBE_STATUS_SKIPPED {
		t.Fatalf("missing nvcc status = %v, want SKIPPED", missing.Status)
	}

	// Discovers nvcc under CUDA_HOME/bin when absent from PATH.
	cudaRoot := filepath.Join(dir, "cuda")
	cudaBin := filepath.Join(cudaRoot, "bin")
	if err := os.MkdirAll(cudaBin, 0o755); err != nil {
		t.Fatal(err)
	}
	envNVCC := filepath.Join(cudaBin, "nvcc")
	if err := os.WriteFile(envNVCC, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CUDA_HOME", cudaRoot)
	t.Setenv("CUDA_PATH", "")
	if got := findNVCCBinary(""); got != envNVCC {
		t.Fatalf("findNVCCBinary with CUDA_HOME = %q, want %q", got, envNVCC)
	}

	// Malformed output reports failed.
	badNVCC := filepath.Join(dir, "nvcc-bad")
	if err := os.WriteFile(badNVCC, []byte("#!/bin/sh\necho 'unknown'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := (cudaToolkit{bin: badNVCC}).Run(context.Background())
	if bad.Status != v1.ProbeStatus_PROBE_STATUS_FAILED {
		t.Fatalf("malformed nvcc status = %v, want FAILED", bad.Status)
	}
}
