package runtimes

import (
	"slices"
	"strings"
	"testing"
)

const modernBenchHelpSample = `usage: llama-bench [options]

options:
  -h, --help
  --usage
  --version
  --list-devices
  -m, --model <filename>                (default: models/7B/ggml-model-q4_0.gguf)
  -p, --n-prompt <n>                    (default: 512)
  -n, --n-gen <n>                       (default: 128)
  -pg <pp,tg>                           (default: )
  -d, --n-depth <n>                     (default: 0)
  -b, --batch-size <n>                  (default: 2048)
  -ub, --ubatch-size <n>                (default: 512)
  -ctk, --cache-type-k <t>              (default: f16)
  -ctv, --cache-type-v <t>              (default: f16)
  -t, --threads <n>                     (default: 16)
  -ngl, --n-gpu-layers <n>              (default: 99)
  -ncmoe, --n-cpu-moe <n>               (default: 0)
  --moe-cache-mib <n>                   (default: 0)
  -sm, --split-mode <none|layer|row|tensor> (default: layer)
  -mg, --main-gpu <i>                   (default: 0)
  -nkvo, --no-kv-offload <0|1>          (default: 0)
  -fa, --flash-attn <0|1>               (default: 0)
  -lm, --load-mode <auto|none|mmap|mlock|mmap+mlock|dio> (default: auto)
  -nopo, --no-op-offload <0|1>          (default: 0)
  -rtr, --repack <0|1>                  (default: 1)
  -ts, --tensor-split <ts0/ts1/..>      (default: 0)
  -ot, --override-tensor <tensor name pattern>=<buffer type>;...
  -r, --repetitions <n>                 (default: 5)
  --prio <-1|0|1|2|3>                   (default: 0)
  -o, --output <csv|json|jsonl|md|sql>  (default: md)
  --numa <distribute|isolate|numactl>   (default: disabled)
  -v, --verbose                         (default: 0)
  --progress                            (default: 0)
  --warmup <0|1>                        (default: 1)
`

const legacyBenchHelpSample = `usage: llama-bench [options]

options:
  -h, --help
  -m, --model <filename>                (default: models/7B/ggml-model-q4_0.gguf)
  -p, --n-prompt <n>                    (default: 512)
  -n, --n-gen <n>                       (default: 128)
  -b, --batch-size <n>                  (default: 2048)
  -ub, --ubatch-size <n>                (default: 512)
  -t, --threads <n>                     (default: 8)
  -ngl, --n-gpu-layers <n>              (default: 99)
  -fa, --flash-attn <0|1>               (default: 0)
  -mmp, --mmap <0|1>                    (default: 1)
  -ml, --mlock <0|1>                    (default: 0)
  -r, --repetitions <n>                 (default: 5)
  -o, --output <csv|json|md|sql>        (default: md)
  --no-warmup                           (default: 0)
`

func TestParseBenchHelpUnifiedAndLegacy(t *testing.T) {
	caps := ParseBenchHelp(modernBenchHelpSample)
	if caps.LoadModeFlag != "--load-mode" {
		t.Fatalf("LoadModeFlag = %q, want --load-mode", caps.LoadModeFlag)
	}
	wantModes := []string{"auto", "none", "mmap", "mlock", "mmap+mlock", "dio"}
	if !slices.Equal(caps.LoadModes, wantModes) {
		t.Fatalf("LoadModes = %v, want %v", caps.LoadModes, wantModes)
	}
	if !caps.SupportsJSONL {
		t.Fatal("expected SupportsJSONL = true")
	}
	if !caps.SupportsWarmup || caps.WarmupFlag != "--warmup" {
		t.Fatalf("warmup = (%v, %q), want (true, --warmup)", caps.SupportsWarmup, caps.WarmupFlag)
	}
	if got := caps.LoadModeSummary(); got != "--load-mode:auto,none,mmap,mlock,mmap+mlock,dio" {
		t.Fatalf("LoadModeSummary = %q", got)
	}

	lm, ok := caps.Lookup("-lm")
	if !ok || lm.Canonical != "--load-mode" || !slices.Equal(lm.Aliases, []string{"-lm"}) || !lm.TakesValue || lm.Default != "auto" {
		t.Fatalf("Lookup(-lm) = (%+v, %v)", lm, ok)
	}
	pg, ok := caps.Lookup("-pg")
	if !ok || pg.Canonical != "-pg" || !pg.TakesValue || len(pg.Choices) != 0 || pg.Default != "" {
		t.Fatalf("Lookup(-pg) = (%+v, %v)", pg, ok)
	}
	verb, ok := caps.Lookup("-v")
	if !ok || verb.TakesValue || verb.Default != "0" {
		t.Fatalf("Lookup(-v) = (%+v, %v)", verb, ok)
	}
	ot, ok := caps.Lookup("-ot")
	if !ok || !ot.TakesValue || len(ot.Choices) != 0 {
		t.Fatalf("Lookup(-ot) = (%+v, %v)", ot, ok)
	}

	// JSON encode/decode round-trip.
	encoded := EncodeBenchCapabilities(caps)
	if encoded == "" {
		t.Fatal("EncodeBenchCapabilities returned empty string")
	}
	decoded, err := DecodeBenchCapabilities(encoded)
	if err != nil {
		t.Fatalf("DecodeBenchCapabilities: %v", err)
	}
	if decoded.LoadModeFlag != caps.LoadModeFlag || len(decoded.Flags) != len(caps.Flags) || !decoded.SupportsJSONL {
		t.Fatalf("round-trip mismatch: %+v vs %+v", decoded, caps)
	}
	if nilCaps, err := DecodeBenchCapabilities("  "); err != nil || nilCaps != nil {
		t.Fatalf("empty decode = (%v, %v)", nilCaps, err)
	}
	if _, err := DecodeBenchCapabilities("{bad"); err == nil {
		t.Fatal("invalid JSON should fail to decode")
	}

	// Legacy help parsing.
	legacy := ParseBenchHelp(legacyBenchHelpSample)
	if legacy.LoadModeFlag != "--mmap" {
		t.Fatalf("legacy LoadModeFlag = %q, want --mmap", legacy.LoadModeFlag)
	}
	if want := []string{"auto", "none", "mmap", "mlock", "mmap+mlock"}; !slices.Equal(legacy.LoadModes, want) {
		t.Fatalf("legacy LoadModes = %v, want %v", legacy.LoadModes, want)
	}
	if legacy.SupportsLoadMode("dio") || !legacy.SupportsLoadMode("mlock") || !legacy.SupportsLoadMode("mmap+mlock") {
		t.Fatalf("legacy load mode support wrong: %v", legacy.LoadModes)
	}
	if legacy.SupportsJSONL {
		t.Fatal("legacy binary should not report SupportsJSONL")
	}
	if !legacy.SupportsWarmup || legacy.WarmupFlag != "--no-warmup" {
		t.Fatalf("legacy warmup = (%v, %q), want (true, --no-warmup)", legacy.SupportsWarmup, legacy.WarmupFlag)
	}
	if got := legacy.FlagFor("--load-mode", "-mmp", "--mmap"); got != "-mmp" {
		t.Fatalf("FlagFor = %q, want -mmp", got)
	}
}

func TestBenchCapabilitiesValidateArgs(t *testing.T) {
	caps := ParseBenchHelp(modernBenchHelpSample)
	legacy := ParseBenchHelp(legacyBenchHelpSample)

	// Valid arguments including comma-separated sweeps, negative values, equals form, and boolean flags.
	valid := []string{
		"-m", "/models/qwen.gguf",
		"-o", "json",
		"-p", "512,1024",
		"-n", "128",
		"-fa", "0,1",
		"--load-mode", "none,dio",
		"--prio", "-1",
		"-ot", `blk\.[0-9]+\.ffn=CPU`,
		"--progress",
		"-v",
	}
	if err := caps.ValidateArgs(valid); err != nil {
		t.Fatalf("valid args rejected: %v", err)
	}
	if err := caps.ValidateArgs([]string{"--load-mode=mmap+mlock", "-o=jsonl"}); err != nil {
		t.Fatalf("equals form rejected: %v", err)
	}

	// Unsupported flags with revision-specific replacement suggestions.
	cases := []struct {
		name string
		caps *BenchCapabilities
		args []string
		want []string
	}{
		{
			name: "modern rejects --mmap with --load-mode hint",
			caps: caps,
			args: []string{"-m", "m.gguf", "--mmap", "0"},
			want: []string{"--mmap", "--load-mode"},
		},
		{
			name: "modern rejects -mmp with --load-mode hint",
			caps: caps,
			args: []string{"-m", "m.gguf", "-mmp", "0"},
			want: []string{"-mmp", "--load-mode"},
		},
		{
			name: "modern rejects --direct-io with --load-mode dio hint",
			caps: caps,
			args: []string{"-m", "m.gguf", "--direct-io", "1"},
			want: []string{"--direct-io", "--load-mode dio"},
		},
		{
			name: "modern rejects --no-warmup with --warmup 0 hint",
			caps: caps,
			args: []string{"-m", "m.gguf", "--no-warmup"},
			want: []string{"--no-warmup", "--warmup 0"},
		},
		{
			name: "legacy rejects --load-mode with --mmap hint",
			caps: legacy,
			args: []string{"-m", "m.gguf", "--load-mode", "none"},
			want: []string{"--load-mode", "--mmap"},
		},
		{
			name: "legacy rejects -lm with --mmap hint",
			caps: legacy,
			args: []string{"-m", "m.gguf", "-lm", "none"},
			want: []string{"-lm", "--mmap"},
		},
		{
			name: "legacy rejects --moe-cache-mib",
			caps: legacy,
			args: []string{"-m", "m.gguf", "--moe-cache-mib", "1024"},
			want: []string{"unsupported", "--moe-cache-mib"},
		},
		{
			name: "invalid enum choice for --load-mode",
			caps: caps,
			args: []string{"-m", "m.gguf", "--load-mode", "turbo"},
			want: []string{"invalid value", "turbo", "--load-mode", "dio"},
		},
		{
			name: "invalid choice in comma sweep",
			caps: caps,
			args: []string{"-m", "m.gguf", "-fa", "1,maybe"},
			want: []string{"invalid value", "1,maybe", "-fa"},
		},
		{
			name: "output rejects comma-separated formats",
			caps: caps,
			args: []string{"-m", "m.gguf", "-o", "json,csv"},
			want: []string{"invalid value", "json,csv", "-o"},
		},
		{
			name: "missing trailing value",
			caps: caps,
			args: []string{"-m", "m.gguf", "--load-mode"},
			want: []string{"--load-mode", "requires a value"},
		},
		{
			name: "missing value followed by another flag",
			caps: caps,
			args: []string{"-m", "-o", "json"},
			want: []string{"-m", "requires a value", "-o"},
		},
		{
			name: "boolean flag rejects equals value",
			caps: caps,
			args: []string{"-m", "m.gguf", "--progress=1"},
			want: []string{"--progress", "does not take a value"},
		},
		{
			name: "short boolean flag rejects equals value",
			caps: caps,
			args: []string{"-m", "m.gguf", "-v=1"},
			want: []string{"-v", "does not take a value"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.caps.ValidateArgs(tc.args)
			if err == nil {
				t.Fatalf("expected error for args %v", tc.args)
			}
			for _, sub := range tc.want {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("error %q missing %q", err.Error(), sub)
				}
			}
		})
	}

	// Nil or empty capabilities skips validation without panicking.
	var nilCaps *BenchCapabilities
	if err := nilCaps.ValidateArgs([]string{"--anything"}); err != nil {
		t.Fatalf("nil caps error: %v", err)
	}
	if err := (&BenchCapabilities{}).ValidateArgs([]string{"--anything"}); err != nil {
		t.Fatalf("empty caps error: %v", err)
	}
}

func TestParseBenchHelpSingleDashEqualsAndMlockOnly(t *testing.T) {
	help := `usage: llama-bench [options]
  -p=<n>                   prompt tokens (default: 512)
  -m_fmt=<raw|gguf>        format choice
  -ml, --mlock <0|1>       lock weights (default: 0)
`
	caps := ParseBenchHelp(help)
	pFlag, ok := caps.Lookup("-p")
	if !ok || !pFlag.TakesValue || pFlag.Default != "512" {
		t.Fatalf("Lookup(-p) = (%+v, %v)", pFlag, ok)
	}
	mFmt, ok := caps.Lookup("-m_fmt")
	if !ok || !mFmt.TakesValue || !slices.Equal(mFmt.Choices, []string{"raw", "gguf"}) {
		t.Fatalf("Lookup(-m_fmt) = (%+v, %v)", mFmt, ok)
	}
	if !caps.SupportsLoadMode("mlock") || caps.SupportsLoadMode("mmap+mlock") || caps.SupportsLoadMode("mmap") {
		t.Fatalf("mlock-only load modes = %v", caps.LoadModes)
	}
}
