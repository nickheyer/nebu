package bench

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

func findParitySetting(list []*v1.BenchmarkParitySetting, name string) *v1.BenchmarkParitySetting {
	for _, s := range list {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

func TestParityMoeCacheFitAndCPUShare(t *testing.T) {
	// 1. parseSlotServerArgs handles bare, explicit-on, and explicit-off forms of --moe-cache-fit and --moe-cache-cpu-share.
	for _, tc := range []struct {
		args      string
		wantFit   string
		wantShare string
	}{
		{"--moe-cache-fit --moe-cache-cpu-share 0.35", "true", "0.35"},
		{"--moe-cache-fit=0 --moe-cache-cpu-share=0.5", "false", "0.5"},
		{"--moe-cache-fit=false", "false", ""},
		{"--moe-cache-fit=off", "false", ""},
		{"--moe-cache-fit=1", "true", ""},
		{"--moe-cache-fit off", "false", ""},
	} {
		parsed := parseSlotServerArgs(&v1.Slot{Args: tc.args}, nil, "/m.gguf", nil, nil, nil)
		if got := parsed.params["moe_cache_fit"]; got != tc.wantFit {
			t.Errorf("parseSlotServerArgs(%q) moe_cache_fit = %q, want %q", tc.args, got, tc.wantFit)
		}
		if got := parsed.params["moe_cache_cpu_share"]; got != tc.wantShare {
			t.Errorf("parseSlotServerArgs(%q) moe_cache_cpu_share = %q, want %q", tc.args, got, tc.wantShare)
		}
		if len(parsed.omitted) != 0 {
			t.Errorf("parseSlotServerArgs(%q) unexpectedly omitted %+v", tc.args, parsed.omitted)
		}
	}

	slot := &v1.Slot{
		Id:        "slot-moe",
		Name:      "moe",
		RuntimeId: "llamacpp",
		Args:      "--moe-cache-fit --moe-cache-cpu-share 0.4",
	}

	// 2. Supported by caps -> inherited and emitted by buildLlamaBenchArgs.
	supportedCaps := runtimes.ParseBenchHelp(`usage: llama-bench [options]
  -m, --model <filename>
  -o, --output <csv|json|jsonl>
  --moe-cache-fit
  --moe-cache-cpu-share <f>
`)
	eff, parity := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: slot.GetId()}, slot, nil, nil, nil, supportedCaps, "/m.gguf", nil, nil, nil)
	if !eff.moeCacheFit || eff.moeCacheCPUShare != "0.4" {
		t.Fatalf("expected moeCacheFit=true moeCacheCPUShare=0.4, got %v / %q", eff.moeCacheFit, eff.moeCacheCPUShare)
	}
	if findParitySetting(parity.GetInherited(), "moe_cache_fit") == nil || findParitySetting(parity.GetInherited(), "moe_cache_cpu_share") == nil {
		t.Fatalf("expected moe_cache_fit and moe_cache_cpu_share in parity.inherited, got %+v", parity.GetInherited())
	}
	args, err := buildLlamaBenchArgs("/m.gguf", eff, supportedCaps)
	if err != nil {
		t.Fatalf("buildLlamaBenchArgs: %v", err)
	}
	joined := strings.Join(args, " ")
	if !slices.Contains(args, "--moe-cache-fit") || !strings.Contains(joined, "--moe-cache-cpu-share 0.4") {
		t.Fatalf("built args %q missing moe-cache flags", joined)
	}

	// Value-taking --moe-cache-fit cap emits "--moe-cache-fit 1".
	valCaps := runtimes.ParseBenchHelp(`usage: llama-bench [options]
  -m, --model <filename>
  -o, --output <csv|json|jsonl>
  --moe-cache-fit <0|1>
  --moe-cache-cpu-share <f>
`)
	valArgs, err := buildLlamaBenchArgs("/m.gguf", eff, valCaps)
	if err != nil {
		t.Fatalf("buildLlamaBenchArgs (value cap): %v", err)
	}
	if !strings.Contains(strings.Join(valArgs, " "), "--moe-cache-fit 1") {
		t.Fatalf("expected '--moe-cache-fit 1' in %v", valArgs)
	}

	// 3. Unsupported by caps -> omitted with clear reason.
	unsupportedCaps := runtimes.ParseBenchHelp(`usage: llama-bench [options]
  -m, --model <filename>
  -o, --output <csv|json|jsonl>
`)
	effUnsup, parityUnsup := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: slot.GetId()}, slot, nil, nil, nil, unsupportedCaps, "/m.gguf", nil, nil, nil)
	if effUnsup.moeCacheFit || effUnsup.moeCacheCPUShare != "" {
		t.Fatalf("unsupported flags should not be enabled: fit=%v share=%q", effUnsup.moeCacheFit, effUnsup.moeCacheCPUShare)
	}
	fitOmit := findParitySetting(parityUnsup.GetOmitted(), "moe_cache_fit")
	shareOmit := findParitySetting(parityUnsup.GetOmitted(), "moe_cache_cpu_share")
	if fitOmit == nil || fitOmit.GetReason() != "installed llama-bench binary does not support --moe-cache-fit" {
		t.Fatalf("unexpected moe_cache_fit omission: %+v", fitOmit)
	}
	if shareOmit == nil || shareOmit.GetReason() != "installed llama-bench binary does not support --moe-cache-cpu-share" {
		t.Fatalf("unexpected moe_cache_cpu_share omission: %+v", shareOmit)
	}

	// 4. Explicit extraArgs overrides slot flags.
	_, parityOv := resolveOfflineEffectiveWithParity(
		&v1.OfflineSweepSpec{SlotId: slot.GetId()},
		slot, nil, nil,
		[]string{"--moe-cache-fit=0", "--moe-cache-cpu-share", "0.2"},
		supportedCaps, "/m.gguf", nil, nil, nil,
	)
	if findParitySetting(parityOv.GetOverridden(), "moe_cache_fit") == nil || findParitySetting(parityOv.GetOverridden(), "moe_cache_cpu_share") == nil {
		t.Fatalf("expected moe_cache_fit and moe_cache_cpu_share in parity.overridden, got %+v", parityOv.GetOverridden())
	}

	// 5. Explicit false moe_cache_fit is a no-op (not omitted).
	falseSlot := &v1.Slot{Id: "slot-off", Name: "off", Args: "--moe-cache-fit=0"}
	_, parityFalse := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: falseSlot.GetId()}, falseSlot, nil, nil, nil, unsupportedCaps, "/m.gguf", nil, nil, nil)
	if findParitySetting(parityFalse.GetOmitted(), "moe_cache_fit") != nil {
		t.Fatalf("moe_cache_fit=false should be skipped as no-op, got omitted=%+v", parityFalse.GetOmitted())
	}
}

func TestParityChonkEnvPropagationAndPrecedence(t *testing.T) {
	params := map[string]string{
		"chonk_moe_prefetch":            "1",
		"chonk_graph_cache":             "1",
		"cuda_graph_slots":              "4",
		"moe_cache_fill_ctas":           "8",
		"moe_cache_borrow":              "1",
		"moe_cache_max_in_graph":        "64",
		"moe_prefill_stream":            "1",
		"moe_prefill_stream_selective":  "1",
		"moe_prefill_stream_min_tokens": "256",
		"moe_prefill_stream_lookahead":  "1",
		"moe_prefill_lookahead_k":       "2",
		"moe_cache_split_join":          "1",
		"target_greedy_argmax":          "1",
		"draft_gpu_argmax":              "1",
		"nemochonk_gdp3":                "1",
		"spec_verify_buckets":           "1,2,4",
		"moe_pin_experts":               "1",
		"moe_cache_willneed":            "1",
		"moe_cache_stats":               "1",
		"chonk_profile":                 "", // Empty must be skipped.
		// Explicit env.<VAR> must override the mapped param.
		"env.LLAMA_CHONK_MOE_PREFETCH": "0",
	}

	slot := &v1.Slot{Id: "slot-chonk", Name: "chonk", Params: params}
	eff, parity := resolveOfflineEffectiveWithParity(&v1.OfflineSweepSpec{SlotId: slot.GetId()}, slot, nil, nil, nil, nil, "/m.gguf", nil, nil, nil)

	wantEnv := map[string]string{
		"LLAMA_CHONK_MOE_PREFETCH":            "0", // overridden by env.LLAMA_CHONK_MOE_PREFETCH
		"LLAMA_CHONK_GRAPH_CACHE":             "1",
		"LLAMA_CUDA_GRAPH_SLOTS":              "4",
		"LLAMA_MOE_CACHE_FILL_CTAS":           "8",
		"LLAMA_MOE_CACHE_BORROW":              "1",
		"LLAMA_MOE_CACHE_MAX_IN_GRAPH":        "64",
		"LLAMA_MOE_PREFILL_STREAM":            "1",
		"LLAMA_MOE_PREFILL_STREAM_SELECTIVE":  "1",
		"LLAMA_MOE_PREFILL_STREAM_MIN_TOKENS": "256",
		"LLAMA_MOE_PREFILL_STREAM_LOOKAHEAD":  "1",
		"LLAMA_MOE_PREFILL_LOOKAHEAD_K":       "2",
		"LLAMA_MOE_CACHE_SPLIT_JOIN":          "1",
		"LLAMA_TARGET_GREEDY_ARGMAX":          "1",
		"LLAMA_DRAFT_GPU_ARGMAX":              "1",
		"LLAMA_NEMOCHONK_GDP3":                "1",
		"LLAMA_SPEC_VERIFY_BUCKETS":           "1,2,4",
		"LLAMA_MOE_PIN_EXPERTS":               "1",
		"LLAMA_MOE_CACHE_WILLNEED":            "1",
		"LLAMA_MOE_CACHE_STATS":               "1",
	}
	for k, want := range wantEnv {
		if got := eff.env[k]; got != want {
			t.Errorf("eff.env[%s] = %q, want %q", k, got, want)
		}
	}
	if _, exists := eff.env["LLAMA_CHONK_PROFILE"]; exists {
		t.Errorf("empty chonk_profile must not be propagated into eff.env: %q", eff.env["LLAMA_CHONK_PROFILE"])
	}
	if findParitySetting(parity.GetInherited(), "chonk_moe_prefetch") != nil {
		t.Errorf("chonk_moe_prefetch should not appear in parity.inherited when overridden by env.LLAMA_CHONK_MOE_PREFETCH")
	}
	if findParitySetting(parity.GetInherited(), "env.LLAMA_CHONK_MOE_PREFETCH") == nil {
		t.Errorf("env.LLAMA_CHONK_MOE_PREFETCH should appear in parity.inherited")
	}
	if got := findParitySetting(parity.GetInherited(), "moe_cache_stats"); got == nil || got.GetBenchFlag() != "env:LLAMA_MOE_CACHE_STATS=1" {
		t.Errorf("unexpected moe_cache_stats parity entry: %+v", got)
	}
	if findParitySetting(parity.GetOmitted(), "chonk_moe_prefetch") != nil || findParitySetting(parity.GetOmitted(), "chonk_profile") != nil {
		t.Errorf("chonk params must not be classified as omitted: %+v", parity.GetOmitted())
	}
}
