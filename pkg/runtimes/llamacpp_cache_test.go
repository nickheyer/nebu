package runtimes

import (
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// The cache and slot params render as llama-server spells them, switches as --flag or --no-flag, none passed while unset
func TestLlamaCppCacheFlags(t *testing.T) {
	rt := LlamaCpp{}
	plain := layered(4)
	for _, c := range []struct {
		name      string
		overrides map[string]string
		want      string
		emitted   map[string]string
	}{
		{name: "nothing set", emitted: map[string]string{"metrics": "true"}},
		{name: "ram cache and similarity", overrides: map[string]string{"cache_ram": "32768", "slot_prompt_similarity": "0.5"}, want: "--slot-prompt-similarity 0.5 --cache-ram 32768", emitted: map[string]string{"cache_ram": "32768", "slot_prompt_similarity": "0.5"}},
		{name: "checkpoints", overrides: map[string]string{"ctx_checkpoints": "64", "checkpoint_min_step": "2048", "cache_reuse": "512"}, want: "--ctx-checkpoints 64 --checkpoint-min-step 2048 --cache-reuse 512"},
		{name: "reuse off", overrides: map[string]string{"cache_reuse": "0"}, want: "--cache-reuse 0", emitted: map[string]string{"cache_reuse": "0"}},
		{name: "unified pool", overrides: map[string]string{"kv_unified": "true"}, want: "--kv-unified", emitted: map[string]string{"kv_unified": "on"}},
		{name: "pool split by slot", overrides: map[string]string{"kv_unified": "off"}, want: "--no-kv-unified", emitted: map[string]string{"kv_unified": "off"}},
		{name: "idle slots on", overrides: map[string]string{"cache_idle_slots": "on"}, want: "--cache-idle-slots", emitted: map[string]string{"cache_idle_slots": "on"}},
		{name: "idle slots off", overrides: map[string]string{"cache_idle_slots": "off"}, want: "--no-cache-idle-slots", emitted: map[string]string{"cache_idle_slots": "off"}},
		{name: "prompt caching off", overrides: map[string]string{"cache_prompt": "off"}, want: "--no-cache-prompt", emitted: map[string]string{"cache_prompt": "off"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			params, err := Resolve(rt, c.overrides)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := rt.Launch(Launch{Name: "m", Params: params, Artifacts: map[string]string{"weights": "/w.gguf"}, Host: "127.0.0.1", Port: 9, Install: Install{Path: "/bin/llama-server"}, Descriptor: plain, InstallRecord: recorded(map[string]string{})})
			if err != nil {
				t.Fatal(err)
			}
			args := " " + strings.Join(cmd.Args, " ") + " "
			for _, flag := range []string{"--cache-ram", "--slot-prompt-similarity", "--ctx-checkpoints", "--checkpoint-min-step", "--cache-reuse", "--kv-unified", "--no-kv-unified", "--cache-idle-slots", "--no-cache-idle-slots", "--cache-prompt", "--no-cache-prompt", "--batch-size", "--ubatch-size", "--threads", "--parallel", "--flash-attn", "--log-verbosity", "--n-gpu-layers", "--n-cpu-moe", "--ctx-size", "--jinja"} {
				if strings.Contains(args, " "+flag+" ") != strings.Contains(" "+c.want+" ", " "+flag+" ") {
					t.Fatalf("flags %q, want %q among them", args, c.want)
				}
			}
			for _, pair := range strings.Split(c.want, " --") {
				if pair != "" && !strings.Contains(args, " --"+strings.TrimPrefix(pair, "--")+" ") {
					t.Fatalf("flags %q lack %q", args, pair)
				}
			}
			for k, v := range c.emitted {
				if cmd.Params[k] != v {
					t.Fatalf("emitted %v lacks %s=%s", cmd.Params, k, v)
				}
			}
			if _, ok := cmd.Params["cache_idle_slots"]; ok && c.emitted["cache_idle_slots"] == "" {
				t.Fatalf("an unset switch is left to llama.cpp, got %v", cmd.Params)
			}
			if !strings.Contains(args, " --metrics ") {
				t.Fatalf("the metrics endpoint the gateway reads is always on: %q", args)
			}
		})
	}
}

// Parallel sequences split the context pool unless the pool is unified, as llama.cpp divides --ctx-size
func TestLlamaCppSequencesSplitTheContext(t *testing.T) {
	for _, c := range []struct {
		params estimate.Params
		want   int64
	}{
		{params: estimate.Params{}, want: 1},
		{params: estimate.Params{"n_parallel": int64(3)}, want: 3},
		{params: estimate.Params{"n_parallel": int64(3), "kv_unified": "on"}, want: 1},
		{params: estimate.Params{"n_parallel": int64(0)}, want: 1},
		{params: estimate.Params{"n_parallel": int64(-1)}, want: 1},
		{params: estimate.Params{"n_parallel": int64(-1), "kv_unified": "off"}, want: 1},
	} {
		if got := llamaSequences(&estimate.Scope{Params: c.params}); got != c.want {
			t.Errorf("%v: %d sequences, want %d", c.params, got, c.want)
		}
	}
}

// Any count of parallel sequences resolves, zero among them, which is llama.cpp's to answer
func TestLlamaParallelResolvesAnyCount(t *testing.T) {
	for _, raw := range []string{"0", "-1", "1", "8"} {
		if _, err := Resolve(LlamaCpp{}, map[string]string{"n_parallel": raw}); err != nil {
			t.Errorf("n_parallel %s: %v", raw, err)
		}
	}
}

func TestLlamaCppPolicyMoEAndCompute(t *testing.T) {
	pol := (LlamaCpp{}).Policy()

	// Experts rule uses layer-index cutoff semantics on host count.
	var foundExperts bool
	for _, g := range pol.Groups {
		if g.Kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			foundExperts = true
			if g.Param != "n_cpu_moe" || !g.ParamCountsHost || !g.ParamIndexesLayer {
				t.Fatalf("experts rule %+v", g)
			}
		}
	}
	if !foundExperts {
		t.Fatal("missing experts group rule")
	}

	// ComputeBytes returns scratch portion alone; OverheadBytes adds 384 MiB and moe_cache_mib.
	s := &estimate.Scope{
		Model:  formats.Params{Embedding: 4096},
		Params: estimate.Params{"n_ctx": int64(32768), "n_ubatch": int64(1024), "moe_cache_mib": int64(2048)},
	}
	wantCompute := uint64(32768*1024*10 + 1024*4096*16)
	if got := pol.ComputeBytes(s); got != wantCompute {
		t.Fatalf("ComputeBytes = %d, want %d", got, wantCompute)
	}
	wantOverhead := uint64(384<<20) + wantCompute + uint64(2048<<20)
	if got := pol.OverheadBytes(s); got != wantOverhead {
		t.Fatalf("OverheadBytes = %d, want %d", got, wantOverhead)
	}

	// CPU-only host (no device pools) emits no n_ubatch device memory warning.
	cpuOnly := &estimate.Scope{
		Model:  formats.Params{Embedding: 4096},
		Host:   &v1.HostProfile{Pools: []*v1.MemoryPool{{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 256 << 30}}},
		Params: estimate.Params{"n_ctx": int64(262144), "n_ubatch": int64(2048), "n_cpu_moe": int64(10)},
	}
	if w := llamaWarning(cpuOnly); w != "" {
		t.Fatalf("CPU-only host should not warn about device compute buffers: %q", w)
	}

	// Unmarked sliding window and oversized n_ubatch combine cleanly into one warning string.
	both := &estimate.Scope{
		Descriptor: &v1.Descriptor{
			Architecture: "custommoe",
			Family:       "default",
			Groups:       []*v1.TensorGroup{{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: 1 << 30}},
		},
		Model:  formats.Params{Embedding: 4096, SlidingWindow: 1024},
		Host:   &v1.HostProfile{Pools: []*v1.MemoryPool{{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30}}},
		Params: estimate.Params{"n_ctx": int64(262144), "n_ubatch": int64(2048), "n_cpu_moe": int64(5)},
		Plan:   &v1.MemoryPlan{Verdict: v1.FitVerdict_FIT_VERDICT_PARTIAL, ComputeBytes: 5 << 30},
	}
	w := llamaWarning(both)
	if !strings.Contains(w, "sliding window of 1024 tokens") || !strings.Contains(w, "n_ubatch=2048") {
		t.Fatalf("expected combined warning, got %q", w)
	}

	// cpu_moe=true with fit=off keeps experts pinned to host instead of setting n_cpu_moe=0.
	moeDesc := &v1.Descriptor{
		Architecture: "nemotron_h_moe",
		Family:       "default",
		Params:       map[string]float64{"n_layer": 52, "n_head_kv": 8, "head_dim": 128, "head_dim_v": 128, "n_embd": 4096, "n_vocab": 32000, "n_ctx_train": 65536},
		ExpertLayers: []int32{1, 3, 5, 41, 45, 51},
	}
	for i := int32(0); i < 52; i++ {
		moeDesc.Groups = append(moeDesc.Groups, &v1.TensorGroup{Id: "layer", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: i, Bytes: 10 << 20})
	}
	for _, layer := range moeDesc.ExpertLayers {
		moeDesc.Groups = append(moeDesc.Groups, &v1.TensorGroup{Id: "experts", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: layer, Bytes: 500 << 20})
	}
	solveScope := &estimate.Scope{
		Descriptor: moeDesc,
		Model:      formats.ParamsOf(moeDesc.GetParams()),
		Params:     estimate.Params{"fit": "off", "cpu_moe": true, "n_gpu_layers": estimate.Auto, "n_cpu_moe": estimate.Auto},
	}
	pol.Solve(solveScope)
	if solveScope.Params.Int("n_cpu_moe") != 52 {
		t.Fatalf("cpu_moe=true with fit=off set n_cpu_moe=%v, want 52", solveScope.Params["n_cpu_moe"])
	}
	if !llamaUnderPressure(&estimate.Scope{Descriptor: moeDesc, Params: estimate.Params{"cpu_moe": true}}) {
		t.Fatal("cpu_moe=true with experts should report under pressure")
	}
	// When a plan is present, llamaUnderPressure uses actual host expert layers rather than raw n_cpu_moe.
	if !llamaUnderPressure(&estimate.Scope{
		Descriptor: moeDesc,
		Params:     estimate.Params{"n_cpu_moe": int64(0)},
		Plan:       &v1.MemoryPlan{Verdict: v1.FitVerdict_FIT_VERDICT_FITS, HostExpertLayers: []int32{1, 3}},
	}) {
		t.Fatal("plan with HostExpertLayers should report under pressure")
	}
	if llamaUnderPressure(&estimate.Scope{
		Descriptor: moeDesc,
		Params:     estimate.Params{"n_cpu_moe": int64(1)},
		Plan:       &v1.MemoryPlan{Verdict: v1.FitVerdict_FIT_VERDICT_FITS, DeviceExpertLayers: []int32{1, 3, 5}},
	}) {
		t.Fatal("plan with zero host experts should not report under pressure despite n_cpu_moe=1")
	}

	// States uses actual max expert layer + 1 for n_cpu_moe slider max.
	moeDescShort := &v1.Descriptor{ExpertLayers: []int32{2, 5, 19}}
	states := pol.States(&estimate.Scope{
		Descriptor: moeDescShort,
		Model:      formats.Params{Layers: 40, ContextTrain: 8192},
		Host:       &v1.HostProfile{},
		Params:     estimate.Params{"n_ctx": int64(4096), "n_batch": int64(2048)},
	})
	var moeState *v1.ParamState
	for _, st := range states {
		if st.GetName() == "n_cpu_moe" {
			moeState = st
			break
		}
	}
	if moeState == nil || moeState.GetMax() != 20 {
		t.Fatalf("n_cpu_moe state = %+v, want max 20", moeState)
	}

	// Dense descriptors without expert layers omit n_cpu_moe from States.
	denseDesc := &v1.Descriptor{
		Architecture: "llama",
		Family:       "default",
		Groups:       []*v1.TensorGroup{{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 100 << 20}},
	}
	denseStates := pol.States(&estimate.Scope{
		Descriptor: denseDesc,
		Model:      formats.Params{Layers: 40, ContextTrain: 8192},
		Host:       &v1.HostProfile{},
		Params:     estimate.Params{"n_ctx": int64(4096), "n_batch": int64(2048)},
	})
	for _, st := range denseStates {
		if st.GetName() == "n_cpu_moe" {
			t.Fatalf("dense descriptor should omit n_cpu_moe from States, got %+v", st)
		}
	}

	// override_tensor and n_cpu_ffn emit placement override warnings.
	if w := llamaWarning(&estimate.Scope{Params: estimate.Params{"override_tensor": "blk.0.ffn_.*_exps=CPU"}}); !strings.Contains(w, "override_tensor") {
		t.Fatalf("expected override_tensor warning, got %q", w)
	}
	if w := llamaWarning(&estimate.Scope{Params: estimate.Params{"n_cpu_ffn": int64(4)}}); !strings.Contains(w, "n_cpu_ffn") {
		t.Fatalf("expected n_cpu_ffn warning, got %q", w)
	}
	if w := llamaWarning(&estimate.Scope{Params: estimate.Params{"override_tensor": "x=CPU", "n_cpu_ffn": int64(2)}}); !strings.Contains(w, "override_tensor") || !strings.Contains(w, "n_cpu_ffn") {
		t.Fatalf("expected combined placement override warning, got %q", w)
	}
}
