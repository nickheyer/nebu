package build

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestScanDisassemblyPortableClean(t *testing.T) {
	disasm := `
0000000000001000 <ggml_vec_dot_q4_0_q8_0>:
    1000: vmovdqu (%rdi),%ymm0
    1004: vfmadd231ps %ymm1,%ymm2,%ymm0
    1009: vcvtph2ps %xmm0,%ymm3
    100e: pext %eax,%ebx,%ecx
    1013: call 2000 <foo_zmm0_evex_k1> # 2000 <gf2p8affineqb_zmm31_%k7>
    1018: ret
`
	if got := ScanDisassembly(disasm, 0); len(got) != 0 {
		t.Fatalf("expected clean AVX2/FMA/F16C/BMI2 disassembly, got %+v", got)
	}
}

func TestScanDisassemblyDetectsForbiddenCategories(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{"GFNI", "    1000: vgf2p8affineqb $0x0,%ymm0,%ymm1,%ymm2", "GFNI"},
		{"AVX-VNNI", "    1004: vpdpbusd %ymm0,%ymm1,%ymm2", "AVX-VNNI/AVX512-VNNI"},
		{"AVX512-BF16", "    1008: vdpbf16ps %ymm0,%ymm1,%ymm2", "AVX512-BF16"},
		{"AVX512-VBMI", "    100c: vpermb %ymm0,%ymm1,%ymm2", "AVX512-VBMI"},
		{"AVX512-BW", "    100e: vpermw %ymm0,%ymm1,%ymm2", "AVX512-BW"},
		{"AVX512-VPOPCNTDQ", "    1010: vpopcntd %ymm0,%ymm1", "AVX512-VPOPCNTDQ"},
		{"AVX512-BITALG", "    1012: vpopcntb %ymm0,%ymm1", "AVX512-BITALG"},
		{"AVX512-OPMASK mnemonic", "    1014: kmovw %eax,%k1", "AVX512-OPMASK"},
		{"AVX512-OPMASK kunpck", "    1016: kunpckbw %k0,%k1,%k2", "AVX512-OPMASK"},
		{"AVX512-OPMASK brace", "    1018: vaddps %ymm0,%ymm1,%ymm2{%k1}{z}", "AVX512-OPMASK"},
		{"AVX512-OPMASK reg", "    101c: vptestmd %ymm0,%ymm1,%k2", "AVX512-OPMASK"},
		{"AVX512-ZMM", "    1020: vaddps %zmm0,%zmm1,%zmm2", "AVX512-ZMM"},
		{"AVX512-EVEX", "    1024: {evex} vpaddd %ymm0,%ymm1,%ymm2", "AVX512-EVEX"},
		{"AMX", "    1028: tdpbf16ps %tmm0,%tmm1,%tmm2", "AMX"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disasm := "0000000000001000 <bad_fn>:\n" + tc.line + "\n"
			got := ScanDisassembly(disasm, 20)
			if len(got) == 0 || got[0].Function != "bad_fn" || !slices.ContainsFunc(got, func(v ISAViolation) bool { return v.Category == tc.want }) {
				t.Fatalf("got %+v, want category %s in bad_fn", got, tc.want)
			}
		})
	}
}

func TestScanDisassemblyReportsMultipleCategoriesPerInstruction(t *testing.T) {
	disasm := "0000000000001000 <combo>:\n    1000: {evex} vgf2p8affineqb $0x0,%ymm0,%ymm1,%ymm2\n"
	got := ScanDisassembly(disasm, 20)
	var cats []string
	for _, v := range got {
		cats = append(cats, v.Category)
	}
	if !slices.Equal(cats, []string{"AVX512-EVEX", "GFNI"}) {
		t.Fatalf("categories = %v, want [AVX512-EVEX GFNI]", cats)
	}
}

func TestScanDisassemblyRespectsMaxViolations(t *testing.T) {
	var b strings.Builder
	b.WriteString("0000000000001000 <fn>:\n")
	for range 5 {
		b.WriteString("    1000: vaddps %zmm0,%zmm1,%zmm2\n")
	}
	if got := ScanDisassembly(b.String(), 2); len(got) != 2 {
		t.Fatalf("got %d violations, want 2", len(got))
	}
}

func TestRequiredCPUFlagsAndCompatibility(t *testing.T) {
	report := &ISAReport{
		Checked: 2,
		Violations: map[string][]ISAViolation{
			"libggml-cpu.so": {
				{Category: "AVX512-ZMM"},
				{Category: "AVX512-EVEX"},
				{Category: "AVX512-OPMASK"},
				{Category: "AVX512-BW"},
				{Category: "AVX512-VPOPCNTDQ"},
				{Category: "AVX512-BITALG"},
				{Category: "GFNI"},
				{Category: "AVX-VNNI/AVX512-VNNI"},
			},
		},
	}
	gotFlags := RequiredCPUFlags(report)
	wantFlags := []string{"avx512_bitalg", "avx512_vpopcntdq", "avx512bw", "avx512f", "avx_vnni|avx512_vnni", "gfni"}
	if !slices.Equal(gotFlags, wantFlags) {
		t.Fatalf("RequiredCPUFlags = %v, want %v", gotFlags, wantFlags)
	}

	if ok, missing := CheckISACompatibility(nil, nil); !ok || len(missing) != 0 {
		t.Fatalf("empty required flags: ok=%v missing=%v", ok, missing)
	}
	if ok, missing := CheckISACompatibility([]string{"gfni"}, &v1.HostProfile{}); !ok || len(missing) != 0 {
		t.Fatalf("unprobed host flags should pass: ok=%v missing=%v", ok, missing)
	}

	vnniReport := &ISAReport{
		Violations: map[string][]ISAViolation{
			"libggml-cpu.so": {{Category: "AVX-VNNI/AVX512-VNNI"}},
		},
	}
	vnniFlags := RequiredCPUFlags(vnniReport)
	if !slices.Equal(vnniFlags, []string{"avx_vnni|avx512_vnni"}) {
		t.Fatalf("vnni RequiredCPUFlags = %v", vnniFlags)
	}
	avxVnniOnly := &v1.HostProfile{
		Devices: []*v1.Device{{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 avx_vnni"}}},
	}
	avx512VnniOnly := &v1.HostProfile{
		Devices: []*v1.Device{{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 avx512f avx512_vnni"}}},
	}
	if ok, missing := CheckISACompatibility(vnniFlags, avxVnniOnly); !ok || len(missing) != 0 {
		t.Fatalf("avx_vnni-only host should pass: ok=%v missing=%v", ok, missing)
	}
	if ok, missing := CheckISACompatibility(vnniFlags, avx512VnniOnly); !ok || len(missing) != 0 {
		t.Fatalf("avx512_vnni-only host should pass: ok=%v missing=%v", ok, missing)
	}

	target := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "sse4_2 avx avx2 fma gfni avx512f avx512bw"}},
		},
	}
	if ok, missing := CheckISACompatibility([]string{"gfni", "avx512f", "avx512bw"}, target); !ok || len(missing) != 0 {
		t.Fatalf("matching host: ok=%v missing=%v", ok, missing)
	}
	if ok, missing := CheckISACompatibility([]string{"gfni", "amx_tile"}, target); ok || !slices.Equal(missing, []string{"amx_tile"}) {
		t.Fatalf("missing flag: ok=%v missing=%v", ok, missing)
	}
	if ok, missing := CheckISACompatibility(vnniFlags, target); ok || !slices.Equal(missing, []string{"avx_vnni|avx512_vnni"}) {
		t.Fatalf("alt flag missing: ok=%v missing=%v", ok, missing)
	}
}

func TestVerifyBundleISASkipsCUDARedistributables(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub objdump test requires POSIX shell")
	}
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeELF := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("\x7fELFstub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeELF("llama-server")
	writeELF("libggml-cpu.so")
	writeELF("libcudart.so.12")
	writeELF("libcublas.so.12")
	writeELF("libcublasLt.so.12")
	writeELF("libnccl.so.2")
	if err := os.WriteFile(filepath.Join(binDir, "README.txt"), []byte("not elf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("libggml-cpu.so", filepath.Join(binDir, "libggml-cpu.so.0")); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(root, "fake-objdump")
	script := `#!/bin/sh
target="$3"
case "$target" in
  *libcudart*|*libcublas*|*libnccl*)
    echo "should have skipped $target" >&2
    exit 9
    ;;
  *libggml-cpu.so)
    printf '0000000000001000 <cpu_fn>:\n    1000: vgf2p8affineqb $0x0,%%ymm0,%%ymm1,%%ymm2\n'
    ;;
  *)
    printf '0000000000001000 <main>:\n    1000: vaddps %%ymm0,%%ymm1,%%ymm2\n'
    ;;
esac
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	report, err := VerifyBundleISA(context.Background(), root, stub, true)
	if err != nil {
		t.Fatal(err)
	}
	if report.Checked != 2 {
		t.Fatalf("Checked = %d, want 2 (llama-server and libggml-cpu.so)", report.Checked)
	}
	if len(report.Violations) != 1 || len(report.Violations["libggml-cpu.so"]) != 1 || report.Violations["libggml-cpu.so"][0].Category != "GFNI" {
		t.Fatalf("Violations = %+v", report.Violations)
	}
	if !slices.Equal(report.RequiredFlags, []string{"gfni"}) {
		t.Fatalf("RequiredFlags = %v, want [gfni]", report.RequiredFlags)
	}

	// requireGGMLCPU fails when only non-ggml-cpu binaries are present.
	soloDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(soloDir, "llama-server"), []byte("\x7fELFstub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBundleISA(context.Background(), soloDir, stub, true); err == nil {
		t.Fatal("expected error when libggml-cpu is required and missing")
	}
}
