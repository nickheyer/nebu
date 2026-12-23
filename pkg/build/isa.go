package build

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

var (
	// RequiredISAFlags lists the portable x86-64 CPU flags expected when portable builds are selected.
	RequiredISAFlags = []string{"sse4_2", "avx", "avx2", "fma", "f16c", "bmi2"}

	// ForbiddenISAPatterns matches x86-64 instruction mnemonics outside the portable AVX2/FMA/F16C/BMI2 baseline.
	ForbiddenISAPatterns = []ISAPattern{
		{Category: "GFNI", Pattern: regexp.MustCompile(`^v?gf2p8(?:affine(?:inv)?qb|mulb)$`)},
		{Category: "AVX-VNNI/AVX512-VNNI", Pattern: regexp.MustCompile(`^vpdp(?:busd|busds|wssd|wssds|bssd|bssds|bsud|bsuds|buud|buuds)$`)},
		{Category: "AVX512-BF16", Pattern: regexp.MustCompile(`^(?:vdpbf16ps|vcvtne2?ps2bf16)$`)},
		{Category: "AVX512-VBMI", Pattern: regexp.MustCompile(`^vperm(?:b|i2b|t2b)$`)},
		{Category: "AVX512-BW", Pattern: regexp.MustCompile(`^vperm(?:w|i2w|t2w)$`)},
		{Category: "AVX512-VPOPCNTDQ", Pattern: regexp.MustCompile(`^vpopcnt[dq]$`)},
		{Category: "AVX512-BITALG", Pattern: regexp.MustCompile(`^vpopcnt[bw]$`)},
		{Category: "AVX512-OPMASK", Pattern: regexp.MustCompile(`^k(?:(?:mov|and|andn|or|xor|xnor|not|add|shiftl|shiftr|test|ortest)[bwdq]|unpck(?:bw|wd|dq))$`)},
		{Category: "AMX", Pattern: regexp.MustCompile(`^(?:ldtilecfg|sttilecfg|tile(?:loadd|loaddt1|stored|release|zero)|tdp(?:bssd|bsud|busd|buud|bf16ps|fp16ps))$`)},
	}
)

// ISAPattern pairs a CPU extension category with a compiled instruction or operand matcher.
type ISAPattern struct {
	Category string
	Pattern  *regexp.Regexp
}

// ISAViolation records one instruction outside the portable x86-64 AVX2/FMA/F16C/BMI2 baseline.
type ISAViolation struct {
	Category string
	Function string
	Line     string
}

// ISAReport summarizes ISA scanning across checked ELF binaries.
type ISAReport struct {
	Checked       int
	Violations    map[string][]ISAViolation
	RequiredFlags []string
}

// ScanDisassembly scans objdump -d --no-show-raw-insn output for instructions outside the portable baseline.
// Each instruction line records every distinct matching category (EVEX prefix, mnemonics, and operands).
// Trailing # comments are stripped from operands so symbol names do not produce false positives.
// A non-positive maxViolations uses the default limit of 20.
func ScanDisassembly(disasm string, maxViolations int) []ISAViolation {
	if maxViolations <= 0 {
		maxViolations = defaultMaxISAViolations
	}
	var violations []ISAViolation
	currentFunc := "<unknown>"
	sc := bufio.NewScanner(strings.NewReader(disasm))
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		rawLine := sc.Text()
		if hdr := funcHeaderRE.FindStringSubmatch(rawLine); hdr != nil {
			currentFunc = hdr[1]
			continue
		}
		match := insnLineRE.FindStringSubmatch(rawLine)
		if match == nil {
			continue
		}
		prefixes := strings.ToLower(match[1])
		mnemonic := strings.ToLower(match[2])
		operands := strings.ToLower(match[3])
		if hash := strings.IndexByte(operands, '#'); hash >= 0 {
			operands = operands[:hash]
		}
		operands = strings.TrimSpace(operands)

		var categories []string
		addCategory := func(cat string) {
			if !slices.Contains(categories, cat) {
				categories = append(categories, cat)
			}
		}
		if strings.Contains(prefixes, "{evex}") {
			addCategory("AVX512-EVEX")
		}
		for _, pat := range ForbiddenISAPatterns {
			if pat.Pattern.MatchString(mnemonic) {
				addCategory(pat.Category)
			}
		}
		if operands != "" {
			for _, pat := range forbiddenOperandPatterns {
				if pat.Pattern.MatchString(operands) {
					addCategory(pat.Category)
				}
			}
		}
		trimmed := strings.TrimSpace(rawLine)
		for _, category := range categories {
			violations = append(violations, ISAViolation{
				Category: category,
				Function: currentFunc,
				Line:     trimmed,
			})
			if len(violations) >= maxViolations {
				return violations
			}
		}
	}
	return violations
}

// VerifyBundleISA disassembles ELF binaries under root (or root itself if a file) using objdumpPath.
// Symlinks, non-ELF files, and CUDA redistributables (libcudart, libcublas, libcublasLt, libnccl) are skipped.
// An empty objdumpPath defaults to "objdump". Disallowed instructions are returned in ISAReport rather than as an error.
func VerifyBundleISA(ctx context.Context, root string, objdumpPath string, requireGGMLCPU bool) (*ISAReport, error) {
	if objdumpPath == "" {
		objdumpPath = "objdump"
	}
	resolvedObjdump, err := resolveExecutable(objdumpPath)
	if err != nil {
		return nil, err
	}
	targets, err := collectISATargets(root)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no ELF binaries found under %s", root)
	}
	if requireGGMLCPU && !hasGGMLCPU(targets) {
		return nil, fmt.Errorf("no libggml-cpu*.so* found under %s", root)
	}
	report := &ISAReport{
		Checked:    len(targets),
		Violations: map[string][]ISAViolation{},
	}
	for _, bin := range targets {
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, resolvedObjdump, "-d", "--no-show-raw-insn", bin)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("objdump failed for %s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
		}
		if found := ScanDisassembly(stdout.String(), defaultMaxISAViolations); len(found) > 0 {
			report.Violations[filepath.Base(bin)] = found
		}
	}
	report.RequiredFlags = RequiredCPUFlags(report)
	return report, nil
}

// RequiredCPUFlags returns the sorted, deduplicated Linux /proc/cpuinfo flag requirements corresponding
// to every violation category present in report. Categories satisfiable by either of two extensions are
// emitted as pipe-separated alternatives such as avx_vnni|avx512_vnni.
func RequiredCPUFlags(report *ISAReport) []string {
	if report == nil || len(report.Violations) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, list := range report.Violations {
		for _, v := range list {
			for _, flag := range categoryCPUFlags[v.Category] {
				seen[flag] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for flag := range seen {
		out = append(out, flag)
	}
	sort.Strings(out)
	return out
}

// CheckISACompatibility reports whether targetHost's CPU device Facts["flags"] satisfies every entry
// in requiredFlags. It returns (true, nil) when requiredFlags is empty or when targetHost has no probed
// CPU flags. Entries containing pipe-separated alternatives succeed when any listed flag is present.
func CheckISACompatibility(requiredFlags []string, targetHost *v1.HostProfile) (ok bool, missing []string) {
	if len(requiredFlags) == 0 {
		return true, nil
	}
	rawFlags := cpuFlagsFact(targetHost)
	if rawFlags == "" {
		return true, nil
	}
	present := map[string]bool{}
	for _, f := range strings.Fields(strings.ToLower(rawFlags)) {
		present[f] = true
	}
	for _, req := range requiredFlags {
		req = strings.TrimSpace(strings.ToLower(req))
		if req == "" {
			continue
		}
		if flagSatisfied(present, req) {
			continue
		}
		missing = append(missing, req)
	}
	return len(missing) == 0, missing
}

func flagSatisfied(present map[string]bool, req string) bool {
	if !strings.ContainsRune(req, '|') {
		return present[req]
	}
	for _, alt := range strings.Split(req, "|") {
		if present[strings.TrimSpace(alt)] {
			return true
		}
	}
	return false
}

func cpuFlagsFact(h *v1.HostProfile) string {
	for _, d := range h.GetDevices() {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
			continue
		}
		if flags := strings.TrimSpace(d.GetFacts()["flags"]); flags != "" {
			return flags
		}
	}
	return ""
}

func resolveExecutable(path string) (string, error) {
	if filepath.Base(path) == path {
		resolved, err := exec.LookPath(path)
		if err != nil {
			return "", fmt.Errorf("objdump not found: %q: %w", path, err)
		}
		return resolved, nil
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("objdump not found: %q", path)
	}
	return path, nil
}

func collectISATargets(root string) ([]string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		if !isELFFile(root) {
			return nil, fmt.Errorf("not an ELF binary: %s", root)
		}
		return []string{root}, nil
	}
	binDir := root
	if sub := filepath.Join(root, "bin"); isDir(sub) {
		binDir = sub
	}
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return nil, err
	}
	var targets []string
	for _, entry := range entries {
		if entry.Type()&os.ModeSymlink != 0 || entry.IsDir() {
			continue
		}
		name := entry.Name()
		if shouldSkipISABinary(name) {
			continue
		}
		full := filepath.Join(binDir, name)
		if isELFFile(full) {
			targets = append(targets, full)
		}
	}
	return targets, nil
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func shouldSkipISABinary(name string) bool {
	for _, prefix := range cudaRedistSkipPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func hasGGMLCPU(targets []string) bool {
	for _, t := range targets {
		if strings.Contains(filepath.Base(t), "libggml-cpu") {
			return true
		}
	}
	return false
}

func isELFFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic [4]byte
	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return false
	}
	return bytes.Equal(magic[:], elfMagic)
}

const defaultMaxISAViolations = 20

var (
	forbiddenOperandPatterns = []ISAPattern{
		{Category: "AVX512-ZMM", Pattern: regexp.MustCompile(`(?:^|[\s,(\[])%?zmm(?:[12]?[0-9]|3[01])\b`)},
		{Category: "AVX512-OPMASK", Pattern: regexp.MustCompile(`\{%?[kK][1-7]\}`)},
		{Category: "AVX512-OPMASK", Pattern: regexp.MustCompile(`(?:^|[\s,])%k[0-7]\b`)},
	}

	categoryCPUFlags = map[string][]string{
		"GFNI":                 {"gfni"},
		"AVX-VNNI/AVX512-VNNI": {"avx_vnni|avx512_vnni"},
		"AVX512-BF16":          {"avx512_bf16"},
		"AVX512-VBMI":          {"avx512_vbmi"},
		"AVX512-BW":            {"avx512bw"},
		"AVX512-VPOPCNTDQ":     {"avx512_vpopcntdq"},
		"AVX512-BITALG":        {"avx512_bitalg"},
		"AVX512-OPMASK":        {"avx512f"},
		"AVX512-ZMM":           {"avx512f"},
		"AVX512-EVEX":          {"avx512f"},
		"AMX":                  {"amx_tile"},
	}

	cudaRedistSkipPrefixes = []string{
		"libcudart.so",
		"libcublas.so",
		"libcublasLt.so",
		"libnccl.so",
	}

	elfMagic     = []byte("\x7fELF")
	funcHeaderRE = regexp.MustCompile(`^[0-9a-fA-F]+\s+<([^>]+)>:\s*$`)
	insnLineRE   = regexp.MustCompile(`^\s*[0-9a-fA-F]+:\s+((?:\{[a-zA-Z0-9_]+\}\s+)*)([a-zA-Z][a-zA-Z0-9_]*)(?:\s+(.*))?$`)
)
