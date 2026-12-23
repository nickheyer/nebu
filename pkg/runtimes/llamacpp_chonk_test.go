package runtimes

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

func TestChonkReleaseMethodRules(t *testing.T) {
	rt := LlamaCpp{}
	m, err := MethodOf(rt, "chonk-release")
	if err != nil {
		t.Fatalf("MethodOf(chonk-release): %v", err)
	}
	if m.Kind != v1.InstallKind_INSTALL_KIND_PREBUILT || m.Releases != "V3sr/chonk.cpp" {
		t.Fatalf("chonk-release method metadata = %+v", m)
	}

	cases := []struct {
		name  string
		host  *v1.HostProfile
		want  []string
		asset map[string]string
	}{
		{
			name: "linux nvidia",
			host: &v1.HostProfile{Os: "linux", Arch: "amd64", Devices: []*v1.Device{
				{Id: "g0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia"},
			}},
			want:  []string{"linux-cuda", "linux-vulkan"},
			asset: map[string]string{"linux-cuda": "chonk-v1.1-linux-x64-cuda.tar.gz", "linux-vulkan": "chonk-v1.1-linux-x64-vulkan.tar.gz"},
		},
		{
			name: "linux amd",
			host: &v1.HostProfile{Os: "linux", Arch: "amd64", Devices: []*v1.Device{
				{Id: "g0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "amd"},
			}},
			want:  []string{"linux-vulkan"},
			asset: map[string]string{"linux-vulkan": "chonk-v1.1-linux-x64-vulkan.tar.gz"},
		},
		{
			name: "windows nvidia",
			host: &v1.HostProfile{Os: "windows", Arch: "amd64", Devices: []*v1.Device{
				{Id: "g0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia"},
			}},
			want:  []string{"windows-cuda", "windows-vulkan"},
			asset: map[string]string{"windows-cuda": "chonk-v1.1-windows-x64-cuda.zip", "windows-vulkan": "chonk-v1.1-windows-x64-vulkan.zip"},
		},
		{
			name: "windows amd",
			host: &v1.HostProfile{Os: "windows", Arch: "amd64", Devices: []*v1.Device{
				{Id: "g0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "amd"},
			}},
			want:  []string{"windows-vulkan"},
			asset: map[string]string{"windows-vulkan": "chonk-v1.1-windows-x64-vulkan.zip"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rules := m.HostRules(tc.host)
			var got []string
			for _, r := range rules {
				got = append(got, r.ID)
				wantBin := "llama-server"
				if tc.host.GetOs() == "windows" {
					wantBin = "llama-server.exe"
				}
				if r.Binary != wantBin {
					t.Fatalf("rule %s binary = %q, want %q", r.ID, r.Binary, wantBin)
				}
				assetName := tc.asset[r.ID]
				if len(r.Assets) != 1 || !r.Assets[0].Matches(assetName) {
					t.Fatalf("rule %s assets %+v failed to match %q", r.ID, r.Assets, assetName)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("HostRules = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestChonkHelpProbesAndCapabilityHelpers(t *testing.T) {
	probe := llamaHelpProbe()
	for _, key := range []string{FactMoeCacheFit, FactMoeCacheCPUShare, FactMmprojDevice, FactChonkCaps} {
		if !slices.Contains(probe.Keys, key) {
			t.Fatalf("llamaHelpProbe keys %v missing %q", probe.Keys, key)
		}
	}
	help := strings.Join([]string{
		"  --load-mode MODE",
		"  --moe-cache-mib N",
		"  --moe-cache-fit",
		"  --moe-cache-cpu-share F",
		"  --mmproj-device DEV",
		"  --pin-experts",
		"  --disk-stream",
		"  LLAMA_CHONK_MOE_PREFETCH=1",
		"  LLAMA_CHONK_GRAPH_CACHE=1",
		"  LLAMA_MOE_CACHE_FILL_CTAS=N",
		"  LLAMA_MOE_PREFILL_STREAM=1",
		"  LLAMA_NEMOCHONK_GDP3=compact",
		"  LLAMA_MOE_CACHE_STATS=1",
		"  LLAMA_CHONK_PROFILE=1",
	}, "\n")
	facts := probe.Facts(help)
	for key, want := range map[string]string{
		FactMoeCacheFit:      "--moe-cache-fit",
		FactMoeCacheCPUShare: "--moe-cache-cpu-share",
		FactMmprojDevice:     "--mmproj-device",
	} {
		if facts[key] != want {
			t.Errorf("fact %s = %q, want %q", key, facts[key], want)
		}
	}
	in := &v1.Install{Facts: facts}
	if !SupportsFlag(in, FactMoeCacheFit) || !SupportsFlag(in, FactMoeCacheCPUShare) || !SupportsFlag(in, FactMmprojDevice) {
		t.Fatalf("SupportsFlag failed for probed flags: %v", facts)
	}
	for _, cap := range []string{"chonk", "moe_cache_fit", "moe_cache_cpu_share", "mmproj_device", "pin_experts", "disk_stream", "prefetch", "graph_cache", "cache_fill", "prefill_stream", "gdp3", "moe_cache_stats", "chonk_profile"} {
		if !InstallHasChonkCap(in, cap) {
			t.Errorf("InstallHasChonkCap(%q) = false, chonk_caps=%q", cap, facts[FactChonkCaps])
		}
	}
	if !IsChonkCapable(in) {
		t.Fatal("IsChonkCapable should return true for probed chonk capabilities")
	}
	if !IsChonkCapable(&v1.Install{Origin: "https://github.com/V3sr/chonk.cpp/releases"}) {
		t.Fatal("IsChonkCapable should return true for chonk origin")
	}
	if !IsChonkCapable(&v1.Install{Facts: map[string]string{"patches": "base,chonk-v1.1"}}) {
		t.Fatal("IsChonkCapable should return true for chonk- patch")
	}
	if !IsChonkCapable(&v1.Install{Facts: map[string]string{"patches": "llama-mmap-prefetch"}}) {
		t.Fatal("IsChonkCapable should return true for llama-mmap-prefetch patch")
	}
	if IsChonkCapable(&v1.Install{Origin: "ggml-org/llama.cpp", Facts: map[string]string{FactMoeCacheFit: "--moe-cache-fit"}}) {
		t.Fatal("IsChonkCapable should return false without chonk origin, patches, or prefetch/graph/fill caps")
	}
}

func TestChonkParamsAndLaunchValidation(t *testing.T) {
	rt := LlamaCpp{}
	wantParams := []string{
		"moe_cache_fit", "moe_cache_cpu_share",
		"chonk_moe_prefetch", "chonk_graph_cache", "cuda_graph_slots",
		"moe_cache_fill_ctas", "moe_cache_borrow", "moe_cache_max_in_graph",
		"moe_prefill_stream", "moe_prefill_stream_selective", "moe_prefill_stream_min_tokens",
		"moe_prefill_stream_lookahead", "moe_prefill_lookahead_k", "moe_cache_split_join",
		"target_greedy_argmax", "draft_gpu_argmax", "nemochonk_gdp3",
		"spec_verify_buckets", "moe_pin_experts", "moe_cache_willneed",
		"moe_cache_stats", "chonk_profile",
	}
	byName := map[string]*v1.Param{}
	for _, p := range rt.Params() {
		byName[p.GetName()] = p
	}
	for _, name := range wantParams {
		p := byName[name]
		if p == nil {
			t.Fatalf("missing param %q", name)
		}
		if !p.GetAdvanced() {
			t.Errorf("param %q must be Advanced", name)
		}
		if wc := len(strings.Fields(p.GetDescription())); wc == 0 || wc > 10 {
			t.Errorf("param %q description has %d words: %q", name, wc, p.GetDescription())
		}
	}

	gpu := &v1.Device{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 32 << 30, Facts: map[string]string{"index": "0"}}
	profile := &v1.HostProfile{
		Devices: []*v1.Device{gpu},
		Pools:   []*v1.MemoryPool{{Id: "gpu0", DeviceId: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 32 << 30}},
	}

	// moe_cache_cpu_share > 0 rejected with speculative drafting.
	draftParams, err := Resolve(rt, map[string]string{"moe_cache_cpu_share": "0.25", "draft_model": "/d.gguf"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Launch(Launch{Params: draftParams, Artifacts: map[string]string{"weights": "/w.gguf"}, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu}, Profile: profile}); err == nil {
		t.Fatal("expected error for moe_cache_cpu_share > 0 with draft_model")
	}

	// Probed install missing --moe-cache-fit or --moe-cache-cpu-share rejects explicit use.
	stock := recorded(map[string]string{factLoadMode: "--load-mode", factMoeCache: "--moe-cache-mib"})
	fitParams, err := Resolve(rt, map[string]string{"moe_cache_fit": "true"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Launch(Launch{Params: fitParams, Artifacts: map[string]string{"weights": "/w.gguf"}, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu}, Profile: profile, InstallRecord: stock}); err == nil {
		t.Fatal("expected error for moe_cache_fit on probed install lacking --moe-cache-fit")
	}
	shareParams, err := Resolve(rt, map[string]string{"moe_cache_cpu_share": "0"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Launch(Launch{Params: shareParams, Artifacts: map[string]string{"weights": "/w.gguf"}, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu}, Profile: profile, InstallRecord: stock}); err == nil {
		t.Fatal("expected error for moe_cache_cpu_share on probed install lacking --moe-cache-cpu-share")
	}

	// Empty string from direct Launch callers is ignored; numeric 0 is rejected when flag is absent.
	emptyShare := Launch{Params: estimate.Params{"moe_cache_cpu_share": " "}, Artifacts: map[string]string{"weights": "/w.gguf"}, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu}, Profile: profile, InstallRecord: stock}
	if _, err := rt.Launch(emptyShare); err != nil {
		t.Fatalf("empty string moe_cache_cpu_share should be ignored: %v", err)
	}

	// Install advertising both flags accepts them and emits CLI flags.
	chonkInst := recorded(map[string]string{factLoadMode: "--load-mode", FactMoeCacheFit: "--moe-cache-fit", FactMoeCacheCPUShare: "--moe-cache-cpu-share"})
	okParams, err := Resolve(rt, map[string]string{"moe_cache_fit": "true", "moe_cache_cpu_share": "0.3"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := rt.Launch(Launch{Params: okParams, Artifacts: map[string]string{"weights": "/w.gguf"}, Install: Install{Path: "/bin/llama-server"}, Devices: []*v1.Device{gpu}, Profile: profile, InstallRecord: chonkInst})
	if err != nil {
		t.Fatalf("unexpected error with supported chonk flags: %v", err)
	}
	line := strings.Join(cmd.Args, " ")
	if !strings.Contains(line, "--moe-cache-fit") || !strings.Contains(line, "--moe-cache-cpu-share 0.3") {
		t.Fatalf("missing chonk flags in %q", line)
	}
}

func TestChonkAutoFillCTAsAndNemochonkMirror(t *testing.T) {
	rt := LlamaCpp{}
	gpu := &v1.Device{
		Id:               "GPU-0",
		Kind:             v1.DeviceKind_DEVICE_KIND_GPU,
		Vendor:           "nvidia",
		MemoryTotalBytes: 32 << 30,
		Facts: map[string]string{
			"index":              "0",
			"sm_count":           "170",
			"compute_capability": "12.0",
			"pcie_gen":           "5",
			"pcie_width":         "16",
		},
	}
	profile := &v1.HostProfile{
		Devices: []*v1.Device{gpu},
		Pools:   []*v1.MemoryPool{{Id: "gpu0", DeviceId: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 32 << 30}},
	}
	chonkInst := &v1.Install{Facts: map[string]string{FactChonkCaps: "chonk,prefetch,cache_fill"}}

	params, err := Resolve(rt, map[string]string{"cpu_moe": "true", "chonk_moe_prefetch": "1"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := rt.Launch(Launch{
		Name:          "m",
		Params:        params,
		Artifacts:     map[string]string{"weights": "/w.gguf"},
		Install:       Install{Path: "/bin/llama-server"},
		Descriptor:    &v1.Descriptor{Architecture: "NemoChonk_MoE"},
		Devices:       []*v1.Device{gpu},
		Profile:       profile,
		InstallRecord: chonkInst,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["LLAMA_NEMOCHONK_MOE_PREFETCH"] != "1" {
		t.Fatalf("expected LLAMA_NEMOCHONK_MOE_PREFETCH=1, got %v", cmd.Env)
	}
	// sm_120 base=8 * sqrt(Gen5/Gen4)=1.414 -> 11, capped by min(170/8=21, 64) = 11.
	if cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"] != "11" || cmd.Params["moe_cache_fill_ctas"] != "11" {
		t.Fatalf("expected auto LLAMA_MOE_CACHE_FILL_CTAS=11, got env=%v params=%v", cmd.Env, cmd.Params)
	}

	// Explicit user value must not be overridden.
	explicit, err := Resolve(rt, map[string]string{"cpu_moe": "true", "moe_cache_fill_ctas": "16"})
	if err != nil {
		t.Fatal(err)
	}
	cmd, err = rt.Launch(Launch{
		Params:        explicit,
		Artifacts:     map[string]string{"weights": "/w.gguf"},
		Install:       Install{Path: "/bin/llama-server"},
		Devices:       []*v1.Device{gpu},
		Profile:       profile,
		InstallRecord: chonkInst,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"] != "16" {
		t.Fatalf("explicit moe_cache_fill_ctas overridden: %v", cmd.Env)
	}

	// Non-chonk build must not auto-populate LLAMA_MOE_CACHE_FILL_CTAS.
	nonChonk := &v1.Install{Origin: "ggml-org/llama.cpp"}
	cmd, err = rt.Launch(Launch{
		Params:        params,
		Artifacts:     map[string]string{"weights": "/w.gguf"},
		Install:       Install{Path: "/bin/llama-server"},
		Devices:       []*v1.Device{gpu},
		Profile:       profile,
		InstallRecord: nonChonk,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"] != "" {
		t.Fatalf("non-chonk build should not set LLAMA_MOE_CACHE_FILL_CTAS: %v", cmd.Env)
	}

	// Auto-offloaded MoE plan (HostExpertLayers non-empty) triggers LLAMA_MOE_CACHE_FILL_CTAS even without cpu_moe/n_cpu_moe.
	autoPlanParams, err := Resolve(rt, nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd, err = rt.Launch(Launch{
		Params:        autoPlanParams,
		Artifacts:     map[string]string{"weights": "/w.gguf"},
		Install:       Install{Path: "/bin/llama-server"},
		Devices:       []*v1.Device{gpu},
		Profile:       profile,
		InstallRecord: chonkInst,
		Plan:          &v1.MemoryPlan{HostExpertLayers: []int32{0, 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"] != "11" {
		t.Fatalf("expected HostExpertLayers to trigger auto fill CTAs=11, got %v", cmd.Env)
	}

	// Idle P8 Gen1 link must use pcie_max_gen/pcie_peak_gen rather than throttling CTAs to 3.
	idleGPU := &v1.Device{
		Id:               "GPU-idle",
		Kind:             v1.DeviceKind_DEVICE_KIND_GPU,
		Vendor:           "nvidia",
		MemoryTotalBytes: 96 << 30,
		Facts: map[string]string{
			"index":              "0",
			"sm_count":           "188",
			"compute_capability": "12.0",
			"pcie_gen":           "1",
			"pcie_width":         "16",
			"pcie_peak_gen":      "1",
			"pcie_peak_width":    "16",
			"pcie_max_gen":       "4",
			"pcie_max_width":     "16",
			"pstate":             "P8",
		},
	}
	idleProfile := &v1.HostProfile{
		Devices: []*v1.Device{idleGPU},
		Pools:   []*v1.MemoryPool{{Id: "gpu0", DeviceId: "GPU-idle", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 96 << 30}},
	}
	cmd, err = rt.Launch(Launch{
		Params:        params,
		Artifacts:     map[string]string{"weights": "/w.gguf"},
		Install:       Install{Path: "/bin/llama-server"},
		Devices:       []*v1.Device{idleGPU},
		Profile:       idleProfile,
		InstallRecord: chonkInst,
	})
	if err != nil {
		t.Fatal(err)
	}
	// sm_120 base=8 * sqrt(Gen4 x16 / Gen4 x16)=1.0 -> 8 (not 3 from idle Gen1).
	if cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"] != "8" || cmd.Params["moe_cache_fill_ctas"] != "8" {
		t.Fatalf("idle P8 GPU got LLAMA_MOE_CACHE_FILL_CTAS=%q (params=%q), want 8", cmd.Env["LLAMA_MOE_CACHE_FILL_CTAS"], cmd.Params["moe_cache_fill_ctas"])
	}

	// Active peak Gen4 beats idle Gen1 even when pcie_max_gen is absent.
	if gen, width := effectivePCIeLink(map[string]string{"pcie_gen": "1", "pcie_width": "1", "pcie_peak_gen": "4", "pcie_peak_width": "16"}); gen != 4 || width != 16 {
		t.Fatalf("effectivePCIeLink peak = (%d, %d), want (4, 16)", gen, width)
	}
	// Genuine Gen1 link without peak/max falls back to current link.
	if gen, width := effectivePCIeLink(map[string]string{"pcie_gen": "1", "pcie_width": "16"}); gen != 1 || width != 16 {
		t.Fatalf("effectivePCIeLink gen1 = (%d, %d), want (1, 16)", gen, width)
	}
}

func TestPinDevicesIncludesCompanionGPU(t *testing.T) {
	rt := LlamaCpp{}
	gpu0 := &v1.Device{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 32 << 30, Facts: map[string]string{"index": "0"}}
	gpu1 := &v1.Device{Id: "GPU-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "1"}}
	profile := &v1.HostProfile{
		Devices: []*v1.Device{gpu0, gpu1},
		Pools: []*v1.MemoryPool{
			{Id: "gpu0", DeviceId: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 32 << 30},
			{Id: "gpu1", DeviceId: "GPU-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30},
		},
	}

	for _, tc := range []struct {
		name      string
		overrides map[string]string
		wantCUDA  string
		wantVK    string
	}{
		{name: "single gpu default", overrides: nil, wantCUDA: "GPU-0", wantVK: "0"},
		{name: "companion none", overrides: map[string]string{"mmproj_device": "none", "draft_device": "none"}, wantCUDA: "GPU-0", wantVK: "0"},
		{name: "mmproj on CUDA1", overrides: map[string]string{"mmproj_device": "CUDA1"}, wantCUDA: "GPU-0,GPU-1", wantVK: "0,1"},
		{name: "mmproj_offload=off skips mmproj_device", overrides: map[string]string{"mmproj_device": "CUDA1", "mmproj_offload": "off"}, wantCUDA: "GPU-0", wantVK: "0"},
		{name: "draft on CUDA1", overrides: map[string]string{"draft_device": "CUDA1"}, wantCUDA: "GPU-0,GPU-1", wantVK: "0,1"},
		{name: "rpc draft skipped", overrides: map[string]string{"draft_device": "RPC0"}, wantCUDA: "GPU-0", wantVK: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Resolve(rt, tc.overrides)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := rt.Launch(Launch{
				Params:    p,
				Artifacts: map[string]string{"weights": "/w.gguf"},
				Install:   Install{Path: "/bin/llama-server"},
				Devices:   []*v1.Device{gpu0},
				Profile:   profile,
			})
			if err != nil {
				t.Fatal(err)
			}
			if cmd.Env["CUDA_VISIBLE_DEVICES"] != tc.wantCUDA || cmd.Env["GGML_VK_VISIBLE_DEVICES"] != tc.wantVK {
				t.Fatalf("visibility got CUDA=%q VK=%q, want CUDA=%q VK=%q", cmd.Env["CUDA_VISIBLE_DEVICES"], cmd.Env["GGML_VK_VISIBLE_DEVICES"], tc.wantCUDA, tc.wantVK)
			}
		})
	}

	// Mixed-vendor Vulkan1 resolves by profile GPU order rather than colliding per-vendor index=0 facts.
	amdGPU := &v1.Device{Id: "AMD-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "amd", MemoryTotalBytes: 24 << 30, Facts: map[string]string{"index": "0"}}
	mixed := withCompanionDevices([]*v1.Device{gpu0}, []*v1.Device{gpu0, amdGPU}, "Vulkan1")
	if len(mixed) != 2 || mixed[1].GetId() != "AMD-0" {
		t.Fatalf("mixed-vendor Vulkan1 got %v, want [GPU-0, AMD-0]", mixed)
	}
	if !llamaSecondaryGPU("RPC0", 0, []*v1.Device{gpu0, amdGPU}) || !llamaSecondaryGPU("MTL1", 0, nil) || !llamaSecondaryGPU("AMD-0", 0, []*v1.Device{gpu0, amdGPU}) {
		t.Fatal("llamaSecondaryGPU should recognize RPC0, MTL1, and non-primary device IDs")
	}
	// When main_gpu=1, index 0 is secondary and index 1 is primary.
	if !llamaSecondaryGPU("CUDA0", 1, []*v1.Device{gpu0, gpu1}) || llamaSecondaryGPU("CUDA1", 1, []*v1.Device{gpu0, gpu1}) {
		t.Fatal("llamaSecondaryGPU should respect main_gpu=1")
	}
}

func TestChonkTelemetryMeasureAndDiagnostics(t *testing.T) {
	lines := []string{
		`MOE_CACHE_STATS {"layers":24,"tokens":100,"lookups":1000,"hits":800,"gpu_misses":150,"cpu_misses":50,"hit_rate_pct":80.0,"h2d_bytes":1048576,"h2d_mib_per_tok":0.01,"prefetch_issued":0,"prefetch_hits":0,"prefetch_bytes":0,"prefill_stream_batches":2,"prefill_layers_staged":8,"prefill_h2d_bytes":2097152,"prefill_d2d_bytes":524288,"prefill_cached_pairs_reused":4,"prefill_h2d_pairs":12,"prefill_leased_mib":64.5,"prefill_fallback_count":3,"prefill_selective":1,"prefill_selected_pairs":16,"prefill_skipped_pairs":4,"prefill_ids_sync_ms":0.4,"prefill_stage_ms":2.5,"prefill_drain_ms":1.1}`,
		`CHONK_PROFILE cuda_context=0x1234 device=0 graph_replays=500 graph_captures=10 graph_updates=20 graph_update_fails=2 graph_eager=5 eager_disabled=1 eager_incompatible=0 eager_warmup=2 warmup_resets=1 evictions=4 invalidations=12`,
	}
	st, raw, ok := ParseMoECacheStats(append(slices.Clone(lines), `MOE_CACHE_STATS {}`, `MOE_CACHE_STATS {"other":1}`))
	if !ok || !strings.HasPrefix(raw, "MOE_CACHE_STATS ") || st.Lookups != 1000 || st.Hits != 800 || st.PrefillSelective != 1 || st.PrefillFallbackCount != 3 {
		t.Fatalf("ParseMoECacheStats got st=%+v raw=%q ok=%v", st, raw, ok)
	}
	prof, rawProf, ok := ParseChonkProfile(lines)
	if !ok || !strings.HasPrefix(rawProf, "CHONK_PROFILE ") || prof.CUDAContext != "0x1234" || prof.GraphUpdateFails != 2 || prof.Invalidations != 12 {
		t.Fatalf("ParseChonkProfile got prof=%+v raw=%q ok=%v", prof, rawProf, ok)
	}
	got := map[string]uint64{}
	for _, ms := range (LlamaCpp{}).Measure(lines) {
		got[ms.GetKey()] = ms.GetBytes()
	}
	for key, want := range map[string]uint64{
		"moe_cache.h2d_bytes":              1048576,
		"moe_cache.lookups":                1000,
		"moe_cache.hits":                   800,
		"moe_cache.gpu_misses":             150,
		"moe_cache.cpu_misses":             50,
		"moe_cache.prefetch_issued":        0,
		"moe_cache.prefill_h2d_bytes":      2097152,
		"moe_cache.prefill_d2d_bytes":      524288,
		"moe_cache.prefill_fallback_count": 3,
		"chonk.graph_replays":              500,
		"chonk.graph_captures":             10,
		"chonk.graph_updates":              20,
		"chonk.graph_update_fails":         2,
		"chonk.graph_eager":                5,
		"chonk.evictions":                  4,
		"chonk.invalidations":              12,
	} {
		val, exists := got[key]
		if !exists || val != want {
			t.Errorf("measure %s = (%d, %v), want %d", key, val, exists, want)
		}
	}
	diags := DiagnoseChonkStats(lines, map[string]string{
		"LLAMA_CHONK_MOE_PREFETCH": "1",
		"LLAMA_MOE_PREFILL_STREAM": "1",
	})
	joined := strings.Join(diags, " | ")
	for _, needle := range []string{"prefetch_issued=0", "prefill streaming fell back 3", "graph_update_fails", "invalidations"} {
		if !strings.Contains(joined, needle) {
			t.Errorf("DiagnoseChonkStats missing %q in %q", needle, joined)
		}
	}
}

func TestProjectorAndDraftHostPoolAccounting(t *testing.T) {
	dir := t.TempDir()
	mmproj := filepath.Join(dir, "mmproj.gguf")
	draft := filepath.Join(dir, "draft.gguf")
	if err := os.WriteFile(mmproj, make([]byte, 512<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(draft, make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	desc := &v1.Descriptor{
		FormatId:     "gguf",
		Architecture: "llama",
		Family:       "default",
		Params:       map[string]float64{"n_layer": 2, "n_embd": 512, "n_head": 8, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64, "n_ctx_train": 4096},
		Groups: []*v1.TensorGroup{
			{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 100 << 20},
			{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 100 << 20},
			{Id: "audio.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Layer: -1, Bytes: 1 << 20},
		},
		Metadata: map[string]string{llamaWritesAudioKey: "true"},
	}
	hp := &v1.HostProfile{Pools: []*v1.MemoryPool{
		{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30, FreeBytes: 24 << 30},
		{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 64 << 30, FreeBytes: 64 << 30},
	}}
	rt := LlamaCpp{}
	hostPool := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	devPool := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)

	for _, tc := range []struct {
		name     string
		override map[string]string
		wantVis  string
		wantAud  string
		wantDrf  string
	}{
		{
			name:     "mmproj_offload=off moves projector to host",
			override: map[string]string{"n_ctx": "2048", "mmproj": mmproj, "mmproj_offload": "off", "draft_model": draft},
			wantVis:  hostPool,
			wantDrf:  devPool,
		},
		{
			name:     "mmproj_device=none moves vision and audio to host",
			override: map[string]string{"n_ctx": "2048", "mmproj_device": "none", "draft_device": "none", "draft_model": draft},
			wantAud:  hostPool,
			wantDrf:  hostPool,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params, err := Assume(rt, tc.override)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := rt.Policy().Plan(estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: hp, Params: params})
			if err != nil {
				t.Fatal(err)
			}
			got := map[v1.TensorGroupKind]string{}
			for _, pl := range plan.GetPlacements() {
				got[pl.GetKind()] = pl.GetPoolId()
			}
			if tc.wantVis != "" && got[v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION] != tc.wantVis {
				t.Fatalf("vision pool = %q, want %q", got[v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION], tc.wantVis)
			}
			if tc.wantAud != "" && got[v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO] != tc.wantAud {
				t.Fatalf("audio pool = %q, want %q", got[v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO], tc.wantAud)
			}
			if tc.wantDrf != "" && got[v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT] != tc.wantDrf {
				t.Fatalf("draft pool = %q, want %q", got[v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT], tc.wantDrf)
			}
		})
	}
}

func TestChonkMoECacheAnalysisAndWarnings(t *testing.T) {
	dir := t.TempDir()
	draft := filepath.Join(dir, "draft.gguf")
	if err := os.WriteFile(draft, make([]byte, 16<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := LlamaCpp{}
	pol := rt.Policy()

	makeDesc := func(expertBytes uint64, draftBytes uint64, visBytes uint64) *v1.Descriptor {
		d := &v1.Descriptor{
			FormatId:     "gguf",
			Architecture: "nemotron_h_moe",
			Family:       "default",
			Params:       map[string]float64{"n_layer": 2, "n_embd": 1024, "n_head": 16, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64, "n_ctx_train": 8192},
			Groups: []*v1.TensorGroup{
				{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 2 << 30},
				{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 2 << 30},
				{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: expertBytes},
			},
		}
		if draftBytes > 0 {
			d.Groups = append(d.Groups, &v1.TensorGroup{Id: "draft.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, Layer: -1, Bytes: draftBytes})
		}
		if visBytes > 0 {
			d.Groups = append(d.Groups, &v1.TensorGroup{Id: llamaProjectorGroup, Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, Layer: -1, Bytes: visBytes})
		}
		return d
	}

	singleGPU := &v1.HostProfile{
		Devices: []*v1.Device{{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 12 << 30}},
		Pools: []*v1.MemoryPool{
			{Id: "gpu0", DeviceId: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 12 << 30, FreeBytes: 12 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
		},
	}

	// Single GPU with draft taking 4 GiB leaves tiny residual MoE cache (<25%), triggering cliff + disable-draft warning.
	desc := makeDesc(20<<30, 4<<30, 0)
	params, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "spec_type": "draft-mtp", "moe_cache_fit": "true"})
	if err != nil {
		t.Fatal(err)
	}
	in := estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: singleGPU, Params: params}
	plan, err := pol.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if plan.GetMoeCacheBytes() == 0 || plan.GetMoeCacheRatio() >= 0.25 {
		t.Fatalf("expected cliff ratio in (0, 0.25), got bytes=%d ratio=%.3f", plan.GetMoeCacheBytes(), plan.GetMoeCacheRatio())
	}
	w := pol.PlanWarning(in, plan)
	if !strings.Contains(w, "cache-thrashing cliff") || !strings.Contains(w, "disabling speculative drafting") {
		t.Fatalf("expected cliff + disable draft warning, got %q", w)
	}

	// Multi-GPU host advises offloading draft and mmproj off GPU 0, and adds companion bytes back when placed on CUDA1.
	multiGPU := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 12 << 30, Facts: map[string]string{"index": "0"}},
			{Id: "GPU-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", MemoryTotalBytes: 12 << 30, Facts: map[string]string{"index": "1"}},
		},
		Pools: []*v1.MemoryPool{
			{Id: "gpu0", DeviceId: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 12 << 30, FreeBytes: 12 << 30},
			{Id: "gpu1", DeviceId: "GPU-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 12 << 30, FreeBytes: 12 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
		},
	}
	multiDesc := makeDesc(40<<30, 4<<30, 2<<30)
	mp, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "spec_type": "draft-mtp", "moe_cache_fit": "true"})
	if err != nil {
		t.Fatal(err)
	}
	inMulti := estimate.Input{Descriptor: multiDesc, Family: archs.Default{}, Host: multiGPU, Params: mp}
	planGPU0, err := pol.Plan(inMulti)
	if err != nil {
		t.Fatal(err)
	}
	wm := pol.PlanWarning(inMulti, planGPU0)
	if !strings.Contains(wm, "--mmproj-device CUDA1") || !strings.Contains(wm, "--spec-draft-device CUDA1") {
		t.Fatalf("expected multi-GPU companion advisories, got %q", wm)
	}

	mpOff, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "spec_type": "draft-mtp", "moe_cache_fit": "true", "mmproj_device": "CUDA1", "draft_device": "CUDA1"})
	if err != nil {
		t.Fatal(err)
	}
	inOff := estimate.Input{Descriptor: multiDesc, Family: archs.Default{}, Host: multiGPU, Params: mpOff}
	planOff, err := pol.Plan(inOff)
	if err != nil {
		t.Fatal(err)
	}
	if planOff.GetMoeCacheBytes() <= planGPU0.GetMoeCacheBytes() {
		t.Fatalf("offloading companions to CUDA1 should enlarge residual MoE cache: off=%d base=%d", planOff.GetMoeCacheBytes(), planGPU0.GetMoeCacheBytes())
	}
	// Verify primary-GPU-only residual math does not double-count GPU 1's 12 GiB capacity.
	primaryCap := uint64(12 << 30)
	primaryUsable := uint64(float64(primaryCap) * (1 - llamaMargin))
	if planOff.GetMoeCacheBytes() >= primaryUsable || planOff.GetMoeCacheBytes() < (5<<30) || planOff.GetMoeCacheBytes() > (7<<30) {
		t.Fatalf("expected primary-GPU-only residual cache around 6 GiB (below %d), got %d", primaryUsable, planOff.GetMoeCacheBytes())
	}
	if planOff.GetMoeCacheBytes()-planGPU0.GetMoeCacheBytes() < (5<<30) || planOff.GetMoeCacheBytes()-planGPU0.GetMoeCacheBytes() > (6<<30+128<<20) {
		t.Fatalf("expected offloading 6 GiB of companions to reclaim ~6 GiB, got delta=%d (off=%d base=%d)", planOff.GetMoeCacheBytes()-planGPU0.GetMoeCacheBytes(), planOff.GetMoeCacheBytes(), planGPU0.GetMoeCacheBytes())
	}
	if wo := pol.PlanWarning(inOff, planOff); strings.Contains(wo, "--mmproj-device CUDA1") || strings.Contains(wo, "--spec-draft-device CUDA1") {
		t.Fatalf("offloaded companions should silence advisories, got %q", wo)
	}

	// Oversubscribed GPU 0 computes reclaimedRatio from residual capacity after removing draftBytes, not MoeCacheBytes+draftBytes.
	overScope := &estimate.Scope{
		Host:   singleGPU,
		Params: estimate.Params{"spec_type": "draft-mtp", "main_gpu": int64(0), "moe_cache_fit": true},
		Plan: &v1.MemoryPlan{
			MoeCacheBytes: 0,
			MoeCacheRatio: 0,
			Pools:         []*v1.PoolUsage{{PoolId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, CapacityBytes: 12 << 30, UsedBytes: 14 << 30}},
			Placements: []*v1.GroupPlacement{
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: text.Enum(v1.PoolKind_POOL_KIND_HOST), Bytes: 20 << 30},
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, PoolId: text.Enum(v1.PoolKind_POOL_KIND_DEVICE), Bytes: 4 << 30},
			},
		},
	}
	overWarn := strings.Join(llamaChonkWarnings(overScope), ". ")
	// usable=11.4 GiB, usedNoDraft=10 GiB -> reclaimed=1.4 GiB -> 1.4/20 = 7% (not 4/20 = 20%).
	if strings.Contains(overWarn, "20%") || strings.Contains(overWarn, "raise MoE cache coverage to 20%") {
		t.Fatalf("oversubscribed reclaimedRatio overstated coverage: %q", overWarn)
	}
	// When freeing 4 GiB raises coverage from 0% to 12% (>=10% gain), assert the exact 7% is NOT overstated and test a 14% case.
	overScope13 := &estimate.Scope{
		Host:   singleGPU,
		Params: estimate.Params{"spec_type": "draft-mtp", "main_gpu": int64(0), "moe_cache_fit": true},
		Plan: &v1.MemoryPlan{
			MoeCacheBytes: 0,
			MoeCacheRatio: 0,
			Pools:         []*v1.PoolUsage{{PoolId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, CapacityBytes: 12 << 30, UsedBytes: 13 << 30}},
			Placements: []*v1.GroupPlacement{
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: text.Enum(v1.PoolKind_POOL_KIND_HOST), Bytes: 20 << 30},
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, PoolId: text.Enum(v1.PoolKind_POOL_KIND_DEVICE), Bytes: 4 << 30},
			},
		},
	}
	overWarn13 := strings.Join(llamaChonkWarnings(overScope13), ". ")
	// usable=11.4 GiB, usedNoDraft=9 GiB -> reclaimed=2.4 GiB -> 2.4/20 = 12% (not 20%).
	if !strings.Contains(overWarn13, "12%") {
		t.Fatalf("expected oversubscribed reclaimedRatio of 12%%, got %q", overWarn13)
	}

	// Non-NVIDIA multi-GPU host recommends ROCm1 instead of hardcoded CUDA1.
	amdMulti := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "AMD-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "amd", MemoryTotalBytes: 12 << 30, Facts: map[string]string{"index": "0"}},
			{Id: "AMD-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "amd", MemoryTotalBytes: 12 << 30, Facts: map[string]string{"index": "1"}},
		},
		Pools: []*v1.MemoryPool{
			{Id: "gpu0", DeviceId: "AMD-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 12 << 30, FreeBytes: 12 << 30},
			{Id: "gpu1", DeviceId: "AMD-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 12 << 30, FreeBytes: 12 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
		},
	}
	amdWarn := pol.PlanWarning(estimate.Input{Descriptor: multiDesc, Family: archs.Default{}, Host: amdMulti, Params: mp}, planGPU0)
	if !strings.Contains(amdWarn, "--mmproj-device ROCm1") || !strings.Contains(amdWarn, "--spec-draft-device ROCm1") {
		t.Fatalf("expected ROCm1 companion advisories, got %q", amdWarn)
	}
}

func TestChonkPinnedVsMmapAndPlacementTiers(t *testing.T) {
	rt := LlamaCpp{}
	pol := rt.Policy()

	makeHost := func(avail uint64) *v1.HostProfile {
		return &v1.HostProfile{
			Pools: []*v1.MemoryPool{
				{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30, FreeBytes: 24 << 30},
				{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
			},
			Numa: &v1.NumaTopology{
				Nodes: []*v1.NumaNode{{Id: 0, MemoryAvailableBytes: avail}},
			},
		}
	}
	moeDesc := &v1.Descriptor{
		FormatId:     "gguf",
		Architecture: "nemotron_h_moe",
		Family:       "default",
		Params:       map[string]float64{"n_layer": 2, "n_embd": 1024, "n_head": 16, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64, "n_ctx_train": 8192},
		Groups: []*v1.TensorGroup{
			{Id: "embd", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 10 << 30},
			{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 1 << 30},
			{Id: "layer.1", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 1, Bytes: 1 << 30},
			{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: 50 << 30},
		},
	}

	// Tier: vram-resident when no experts are on host.
	dense := &v1.Descriptor{
		FormatId:     "gguf",
		Architecture: "llama",
		Family:       "default",
		Params:       map[string]float64{"n_layer": 1, "n_embd": 1024, "n_head": 16, "n_head_kv": 4, "head_dim": 64, "head_dim_v": 64, "n_ctx_train": 8192},
		Groups:       []*v1.TensorGroup{{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 1 << 30}},
	}
	pDense, err := Assume(rt, map[string]string{"n_ctx": "4096"})
	if err != nil {
		t.Fatal(err)
	}
	planDense, err := pol.Plan(estimate.Input{Descriptor: dense, Family: archs.Default{}, Host: makeHost(96 << 30), Params: pDense})
	if err != nil || planDense.GetPlacementTier() != "vram-resident" {
		t.Fatalf("dense tier = %q err=%v, want vram-resident", planDense.GetPlacementTier(), err)
	}

	// Tier: pinned-ram-cache + load_mode=none pins all host weights.
	pNone, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "load_mode": "none", "cache_ram": "0"})
	if err != nil {
		t.Fatal(err)
	}
	planPin, err := pol.Plan(estimate.Input{Descriptor: moeDesc, Family: archs.Default{}, Host: makeHost(96 << 30), Params: pNone})
	if err != nil {
		t.Fatal(err)
	}
	if planPin.GetPlacementTier() != "pinned-ram-cache" || planPin.GetPinnedHostBytes() != 60<<30 || planPin.GetMmapHostBytes() != 0 {
		t.Fatalf("pinned-ram-cache got tier=%q pinned=%d mmap=%d", planPin.GetPlacementTier(), planPin.GetPinnedHostBytes(), planPin.GetMmapHostBytes())
	}

	// Tier: selective-pin + moe_pin_experts=1 pins only experts and mmaps embedding.
	pSel, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "load_mode": "mmap", "cache_ram": "0"})
	if err != nil {
		t.Fatal(err)
	}
	inSel := estimate.Input{Descriptor: moeDesc, Family: archs.Default{}, Host: makeHost(56 << 30), Params: pSel}
	planSel, err := pol.Plan(inSel)
	if err != nil {
		t.Fatal(err)
	}
	if planSel.GetPlacementTier() != "selective-pin" || planSel.GetPinnedHostBytes() != 0 || planSel.GetMmapHostBytes() != 60<<30 {
		t.Fatalf("selective-pin (mmap) got tier=%q pinned=%d mmap=%d", planSel.GetPlacementTier(), planSel.GetPinnedHostBytes(), planSel.GetMmapHostBytes())
	}
	if w := pol.PlanWarning(inSel, planSel); !strings.Contains(w, "moe_pin_experts=1") {
		t.Fatalf("expected selective-pin recommendation, got %q", w)
	}

	pSelOn, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "moe_pin_experts": "1", "cache_ram": "0"})
	if err != nil {
		t.Fatal(err)
	}
	planSelOn, err := pol.Plan(estimate.Input{Descriptor: moeDesc, Family: archs.Default{}, Host: makeHost(56 << 30), Params: pSelOn})
	if err != nil {
		t.Fatal(err)
	}
	if planSelOn.GetPinnedHostBytes() != 50<<30 || planSelOn.GetMmapHostBytes() != 10<<30 {
		t.Fatalf("moe_pin_experts=1 got pinned=%d mmap=%d, want 50G/10G", planSelOn.GetPinnedHostBytes(), planSelOn.GetMmapHostBytes())
	}

	// Tier: nvme-stream + pinned RAM OOM warning when load_mode=none exceeds MemAvailable.
	pTight, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "load_mode": "none", "cache_ram": "0"})
	if err != nil {
		t.Fatal(err)
	}
	inTight := estimate.Input{Descriptor: moeDesc, Family: archs.Default{}, Host: makeHost(40 << 30), Params: pTight}
	planTight, err := pol.Plan(inTight)
	if err != nil {
		t.Fatal(err)
	}
	if planTight.GetPlacementTier() != "nvme-stream" {
		t.Fatalf("nvme-stream tier = %q", planTight.GetPlacementTier())
	}
	wt := pol.PlanWarning(inTight, planTight)
	if !strings.Contains(wt, "exceeds available RAM") || !strings.Contains(wt, "switch load_mode to mmap") || !strings.Contains(wt, "moe_cache_willneed=1") {
		t.Fatalf("expected OOM + mmap + nvme-stream warnings, got %q", wt)
	}

	// load_mode=dio accounts neither pinned nor mmap.
	pDIO, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_cpu_moe": "2", "load_mode": "dio", "cache_ram": "0"})
	if err != nil {
		t.Fatal(err)
	}
	planDIO, err := pol.Plan(estimate.Input{Descriptor: moeDesc, Family: archs.Default{}, Host: makeHost(96 << 30), Params: pDIO})
	if err != nil {
		t.Fatal(err)
	}
	if planDIO.GetPinnedHostBytes() != 0 || planDIO.GetMmapHostBytes() != 0 {
		t.Fatalf("dio got pinned=%d mmap=%d, want 0/0", planDIO.GetPinnedHostBytes(), planDIO.GetMmapHostBytes())
	}
}

func TestChonkRecurrentStateBytes(t *testing.T) {
	rt := LlamaCpp{}
	pol := rt.Policy()
	desc := &v1.Descriptor{
		FormatId:     "gguf",
		Architecture: "nemotron_h_moe",
		Family:       "default",
		Params: map[string]float64{
			"n_layer":               4,
			"n_embd":                1024,
			"n_head":                16,
			"n_head_kv":             4,
			"head_dim":              64,
			"head_dim_v":            64,
			"n_ctx_train":           8192,
			"ssm_state_size":        128,
			"ssm_inner_size":        1024,
			"ssm_group_count":       16,
			"ssm_householder_count": 3,
		},
		Groups: []*v1.TensorGroup{{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 100 << 20}},
	}
	hp := &v1.HostProfile{Pools: []*v1.MemoryPool{
		{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 24 << 30, FreeBytes: 24 << 30},
		{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 64 << 30, FreeBytes: 64 << 30},
	}}

	pSq, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_parallel": "1"})
	if err != nil {
		t.Fatal(err)
	}
	planSq, err := pol.Plan(estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: hp, Params: pSq})
	if err != nil {
		t.Fatal(err)
	}
	pCompact, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_parallel": "1", "nemochonk_gdp3": "compact"})
	if err != nil {
		t.Fatal(err)
	}
	planCompact, err := pol.Plan(estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: hp, Params: pCompact})
	if err != nil {
		t.Fatal(err)
	}
	if planSq.GetRecurrentStateBytes() == 0 || planCompact.GetRecurrentStateBytes()*2 != planSq.GetRecurrentStateBytes() {
		t.Fatalf("expected compact GDP state to halve square state: square=%d compact=%d", planSq.GetRecurrentStateBytes(), planCompact.GetRecurrentStateBytes())
	}

	pMTP, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_parallel": "1", "nemochonk_gdp3": "compact", "spec_type": "draft-mtp"})
	if err != nil {
		t.Fatal(err)
	}
	planMTP, err := pol.Plan(estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: hp, Params: pMTP})
	if err != nil {
		t.Fatal(err)
	}
	if planMTP.GetRecurrentStateBytes() != planCompact.GetRecurrentStateBytes()*2 {
		t.Fatalf("draft-mtp rollback depth 2 should double recurrent state: mtp=%d compact=%d", planMTP.GetRecurrentStateBytes(), planCompact.GetRecurrentStateBytes())
	}

	pSimple, err := Assume(rt, map[string]string{"n_ctx": "4096", "n_parallel": "1", "nemochonk_gdp3": "compact", "spec_type": "draft-simple"})
	if err != nil {
		t.Fatal(err)
	}
	planSimple, err := pol.Plan(estimate.Input{Descriptor: desc, Family: archs.Default{}, Host: hp, Params: pSimple})
	if err != nil {
		t.Fatal(err)
	}
	if planSimple.GetRecurrentStateBytes() != planCompact.GetRecurrentStateBytes()*3 {
		t.Fatalf("non-MTP drafting default rollback depth 3 should triple recurrent state: simple=%d compact=%d", planSimple.GetRecurrentStateBytes(), planCompact.GetRecurrentStateBytes())
	}
}

func TestAutoNumaForLaunch(t *testing.T) {
	gpu := &v1.Device{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Facts: map[string]string{"numa_node": "0"}}
	topo := &v1.NumaTopology{
		CpuAffinityPermitted:  true,
		MemoryPolicyPermitted: true,
		Nodes: []*v1.NumaNode{
			{Id: 0, MemoryAvailableBytes: 32 << 30},
			{Id: 1, MemoryAvailableBytes: 32 << 30},
		},
	}
	profile := &v1.HostProfile{Devices: []*v1.Device{gpu}, Numa: topo}

	// Non-pinned load_mode returns nil.
	if got := AutoNumaForLaunch(Launch{Profile: profile, Devices: []*v1.Device{gpu}, Params: estimate.Params{"load_mode": "mmap", "cpu_moe": true}}); got != nil {
		t.Fatalf("mmap should not request auto NUMA, got %+v", got)
	}

	// Pinned bytes fitting local node -> BIND.
	bind := AutoNumaForLaunch(Launch{
		Profile: profile,
		Devices: []*v1.Device{gpu},
		Params:  estimate.Params{"load_mode": "none", "cpu_moe": true},
		Plan:    &v1.MemoryPlan{PinnedHostBytes: 24 << 30},
	})
	if bind == nil || bind.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_BIND || bind.GetNumaNode() != "auto" {
		t.Fatalf("expected BIND auto, got %+v", bind)
	}

	// Pinned bytes exceeding local node -> INTERLEAVE across 0-1.
	inter := AutoNumaForLaunch(Launch{
		Profile: profile,
		Devices: []*v1.Device{gpu},
		Params:  estimate.Params{"load_mode": "none", "n_cpu_moe": int64(20)},
		Plan:    &v1.MemoryPlan{PinnedHostBytes: 48 << 30},
	})
	if inter == nil || inter.GetMemoryPolicy() != v1.MemoryPolicy_MEMORY_POLICY_INTERLEAVE || inter.GetNumaNode() != "0-1" {
		t.Fatalf("expected INTERLEAVE 0-1, got %+v", inter)
	}
}
