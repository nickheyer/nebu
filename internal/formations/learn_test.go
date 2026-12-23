package formations

import (
	"context"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/perf"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A solo request teaches bytes read per token from weights and cache, and parameters touched with experts at their share
func TestSoloSample(t *testing.T) {
	d := &v1.Descriptor{Params: map[string]float64{"n_expert": 8, "n_expert_used": 2}}
	d.Groups = append(d.Groups,
		&v1.TensorGroup{Id: "embedding", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 1 << 30, Elements: 500e6},
		&v1.TensorGroup{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 40 << 30, Elements: 20e9},
		&v1.TensorGroup{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: 16 << 30, Elements: 8e9},
	)
	plan := &v1.MemoryPlan{
		CacheBytes: 2 << 30,
		Params:     map[string]string{"n_ctx": "8192"},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 40 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 16 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, PoolId: "host", Bytes: 1 << 30},
		},
	}
	trace := &v1.Trace{PromptTokens: 1000, CompletionTokens: 200}
	s, err := soloSample("gpu0", plan, "n_ctx", d, trace, 1.5, 0.05)
	if err != nil {
		t.Fatal(err)
	}
	perToken := float64(2<<30) / 8192
	wantBytes := float64(40<<30) + float64(16<<30)*0.25 + perToken*1200
	if math.Abs(s.BytesPerToken-wantBytes) > 1 {
		t.Fatalf("bytes per token %.0f, want %.0f", s.BytesPerToken, wantBytes)
	}
	if want := 500e6 + 20e9 + 8e9*0.25; s.Parameters != want {
		t.Fatalf("parameters %.0f, want %.0f", s.Parameters, want)
	}
	if s.DeviceID != "gpu0" || s.PromptTokens != 1000 || s.TimeToFirst != 1.5 || s.TimePerToken != 0.05 || !s.Decode || !s.Prefill {
		t.Fatalf("sample %+v", s)
	}
	// Short requests teach nothing on the side they are short on
	short, err := soloSample("gpu0", plan, "n_ctx", d, &v1.Trace{PromptTokens: 100, CompletionTokens: 8}, 0.2, 0.05)
	if err != nil || short.Decode || short.Prefill {
		t.Fatalf("short request %+v %v", short, err)
	}
	// Cached prefix skips prefill, only fresh tokens teach compute
	cached, err := soloSample("gpu0", plan, "n_ctx", d, &v1.Trace{PromptTokens: 1000, CachedTokens: 900, CompletionTokens: 200}, 0.1, 0.05)
	if err != nil || cached.PromptTokens != 100 || cached.Prefill || !cached.Decode || math.Abs(cached.BytesPerToken-wantBytes) > 1 {
		t.Fatalf("cached request %+v %v", cached, err)
	}
	if prefilled(&v1.Trace{PromptTokens: 10, CachedTokens: 10}) != 0 || prefilled(&v1.Trace{PromptTokens: 10, CachedTokens: 400}) != 0 {
		t.Fatal("a cache serving the whole prompt leaves nothing prefilled")
	}
	// A cache with no context length behind it is an error, not a guess
	if _, err := soloSample("gpu0", plan, "", d, trace, 1.5, 0.05); err == nil || !strings.Contains(err.Error(), "context param") {
		t.Fatalf("no context param: %v", err)
	}
	if _, err := soloSample("gpu0", &v1.MemoryPlan{CacheBytes: 1, Params: map[string]string{}}, "n_ctx", d, trace, 1.5, 0.05); err == nil || !strings.Contains(err.Error(), "n_ctx") {
		t.Fatalf("missing context: %v", err)
	}
	// A descriptor without groups counts its header's parameters
	flat, err := soloSample("gpu0", plan, "n_ctx", &v1.Descriptor{ParameterCount: 7e9}, trace, 1.5, 0.05)
	if err != nil || flat.Parameters != 7e9 {
		t.Fatalf("header parameters %+v %v", flat, err)
	}
}

// A plan's prediction re-prices its cost model at the request's prompt length, taking the largest piece, before the ratio
func TestPredicted(t *testing.T) {
	plan := &v1.FormationPlan{
		PrefillCost:                []*v1.PrefillCost{{FixedSeconds: 1, SecondsPerPromptToken: 0.001}, {FixedSeconds: 0.5, SecondsPerPromptToken: 0.002}},
		ModelDecodeSecondsPerToken: 0.04,
		PrefillSeconds:             9,
		DecodeSecondsPerToken:      0.08,
	}
	ttft, tpt := predicted(plan, 1000)
	if math.Abs(ttft-2.5) > 1e-9 || tpt != 0.04 {
		t.Fatalf("predicted %v %v", ttft, tpt)
	}
	if ttft, _ := predicted(plan, 100); math.Abs(ttft-1.1) > 1e-9 {
		t.Fatalf("the other piece wins at short prompts: %v", ttft)
	}
	if ttft, tpt := predicted(&v1.FormationPlan{}, 100); ttft != 0 || tpt != 0 {
		t.Fatal("a plan without a cost model predicts nothing")
	}
}

// Only relay traces through both seats measure the relay, decode-only requests are solo ones, failed prefills teach nothing
func TestRelayPath(t *testing.T) {
	if relayPath(v1.Shape_SHAPE_CHAIN, &v1.Trace{}) != pathFormation {
		t.Fatal("every other shape's trace measures the formation")
	}
	cases := map[string]learnPath{relayBoth: pathFormation, relayDecode: pathDecodeAlone, "prefill-failed": pathNone, "": pathNone}
	for mark, want := range cases {
		if got := relayPath(v1.Shape_SHAPE_RELAY, &v1.Trace{Relay: mark}); got != want {
			t.Fatalf("relay %q: %v, want %v", mark, got, want)
		}
	}
}

// Tool rounds, failures, forwards, other kinds and unfinished traces teach nothing
func TestLearnable(t *testing.T) {
	now := timestamppb.Now()
	chat := func(mod func(t *v1.Trace)) *v1.Trace {
		tr := &v1.Trace{Kind: v1.TraceKind_TRACE_KIND_CHAT, FinishedAt: now, PromptTokens: 300, CompletionTokens: 40}
		mod(tr)
		return tr
	}
	tests := []struct {
		name  string
		trace *v1.Trace
		want  bool
	}{
		{"plain chat", chat(func(*v1.Trace) {}), true},
		{"generate", chat(func(t *v1.Trace) { t.Kind = v1.TraceKind_TRACE_KIND_GENERATE }), true},
		{"client held tool call", chat(func(t *v1.Trace) { t.ToolCalls = []*v1.TraceToolCall{{Id: "c1", Name: "lookup"}} }), true},
		{"gateway ran a tool", chat(func(t *v1.Trace) {
			t.ToolCalls = []*v1.TraceToolCall{{Id: "c1", Name: "fake__echo", Server: "fake", Result: "echo: hi"}}
		}), false},
		{"unfinished", chat(func(t *v1.Trace) { t.FinishedAt = nil }), false},
		{"failed", chat(func(t *v1.Trace) { t.Error = "boom" }), false},
		{"forwarded", chat(func(t *v1.Trace) { t.Forwarded = true }), false},
		{"embed", chat(func(t *v1.Trace) { t.Kind = v1.TraceKind_TRACE_KIND_EMBED }), false},
		{"nil", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := learnable(tc.trace); got != tc.want {
				t.Fatalf("learnable = %v, want %v", got, tc.want)
			}
		})
	}
}

type learnProbe struct {
	devices []*v1.Device
	pools   []*v1.MemoryPool
}

func (learnProbe) ID() string               { return "learn-test" }
func (learnProbe) Description() string      { return "test host devices for learnSolo" }
func (learnProbe) Runs(string, string) bool { return true }
func (p learnProbe) Run(context.Context) host.Result {
	return host.Result{Status: v1.ProbeStatus_PROBE_STATUS_OK, Devices: p.devices, Pools: p.pools}
}

func TestHybridMoESoloSample(t *testing.T) {
	d := &v1.Descriptor{Params: map[string]float64{"n_expert": 8, "n_expert_used": 2}}
	d.Groups = append(d.Groups,
		&v1.TensorGroup{Id: "embedding", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 1 << 30, Elements: 500e6},
		&v1.TensorGroup{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 10 << 30, Elements: 5e9},
		&v1.TensorGroup{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: 40 << 30, Elements: 20e9},
	)
	hybridPlan := &v1.MemoryPlan{
		CacheBytes: 2 << 30,
		Params:     map[string]string{"n_ctx": "8192"},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 10 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 8 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "host", Bytes: 32 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, PoolId: "host", Bytes: 1 << 30},
		},
	}
	share := expertShare(d)
	// Embedding on host is excluded; host experts are scaled by expertShare (2/8 = 0.25).
	wantHost := float64(32<<30) * 0.25
	if got := hostActiveBytes(hybridPlan, share); math.Abs(got-wantHost) > 1 {
		t.Fatalf("hostActiveBytes = %.0f, want %.0f", got, wantHost)
	}
	// Non-embedding host layers add directly alongside host experts.
	withHostLayer := &v1.MemoryPlan{
		Placements: append(append([]*v1.GroupPlacement{}, hybridPlan.Placements...), &v1.GroupPlacement{
			Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "host", Bytes: 2 << 30,
		}),
	}
	if got := hostActiveBytes(withHostLayer, share); math.Abs(got-(wantHost+float64(2<<30))) > 1 {
		t.Fatalf("hostActiveBytes with host layer = %.0f, want %.0f", got, wantHost+float64(2<<30))
	}

	trace := &v1.Trace{PromptTokens: 1000, CompletionTokens: 200}
	s, err := soloSample("gpu0", hybridPlan, "n_ctx", d, trace, 1.5, 0.05)
	if err != nil {
		t.Fatal(err)
	}
	// Hybrid run must not record decode against the GPU, while keeping prefill intact.
	if s.Decode {
		t.Fatalf("hybrid soloSample must have Decode=false to protect GPU bandwidth: %+v", s)
	}
	if !s.Prefill || s.TimeToFirst != 1.5 {
		t.Fatalf("hybrid soloSample must keep prefill intact: %+v", s)
	}

	// cpuDecodeSample subtracts estimated GPU streaming time when positive and less than tpt.
	gpuStream := 1792e9
	cpu, ok := cpuDecodeSample("cpu0", wantHost, s.BytesPerToken, gpuStream, trace, 0.05)
	if !ok {
		t.Fatal("expected CPU decode sample")
	}
	wantCPUTime := 0.05 - s.BytesPerToken/gpuStream
	if cpu.DeviceID != "cpu0" || !cpu.Decode || cpu.Prefill || math.Abs(cpu.BytesPerToken-wantHost) > 1 || math.Abs(cpu.TimePerToken-wantCPUTime) > 1e-9 {
		t.Fatalf("cpuDecodeSample = %+v, want cpuTime=%.9f", cpu, wantCPUTime)
	}

	// When estimated GPU time exceeds tpt or GPU stream is zero, record host bytes directly over tpt.
	for _, stream := range []float64{0, s.BytesPerToken / 0.10} {
		direct, ok := cpuDecodeSample("cpu0", wantHost, s.BytesPerToken, stream, trace, 0.05)
		if !ok || math.Abs(direct.TimePerToken-0.05) > 1e-9 || math.Abs(direct.BytesPerToken-wantHost) > 1 {
			t.Fatalf("fallback cpuDecodeSample(stream=%.0f) = %+v, ok=%v", stream, direct, ok)
		}
	}

	// Short completions or missing CPU device emit no CPU decode sample.
	if _, ok := cpuDecodeSample("", wantHost, s.BytesPerToken, gpuStream, trace, 0.05); ok {
		t.Fatal("empty cpu device should not emit sample")
	}
	if _, ok := cpuDecodeSample("cpu0", wantHost, s.BytesPerToken, gpuStream, &v1.Trace{PromptTokens: 1000, CompletionTokens: 8}, 0.05); ok {
		t.Fatal("short completion should not emit CPU decode sample")
	}
}

func TestLearnSoloHybridProtectsGPUBandwidthAndRecordsCPU(t *testing.T) {
	ctx := context.Background()
	openManager := func(t *testing.T, devices []*v1.Device) (*Manager, *perf.Table) {
		t.Helper()
		database, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { database.Close() })
		table, err := perf.Open(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(table.Flush)
		pools := []*v1.MemoryPool{
			{Id: "gpu0", DeviceId: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, TotalBytes: 96 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 256 << 30},
		}
		prober := host.New([]host.Probe{learnProbe{devices: devices, pools: pools}}, nil, time.Minute)
		return &Manager{
			Instances: &instances.Manager{Host: prober},
			Perf:      table,
			Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		}, table
	}

	gpuDev := &v1.Device{Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "NVIDIA RTX PRO 6000"}
	cpuDev := &v1.Device{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Name: "AMD EPYC"}

	d := &v1.Descriptor{Params: map[string]float64{"n_expert": 8, "n_expert_used": 2}}
	d.Groups = append(d.Groups,
		&v1.TensorGroup{Id: "embedding", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Layer: -1, Bytes: 1 << 30, Elements: 500e6},
		&v1.TensorGroup{Id: "layer.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Layer: 0, Bytes: 10 << 30, Elements: 5e9},
		&v1.TensorGroup{Id: "experts.0", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Layer: 0, Bytes: 40 << 30, Elements: 20e9},
	)
	hybridPlan := &v1.MemoryPlan{
		CacheBytes: 2 << 30,
		Params:     map[string]string{"n_ctx": "8192"},
		Placements: []*v1.GroupPlacement{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 10 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 8 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "host", Bytes: 32 << 30},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, PoolId: "host", Bytes: 1 << 30},
		},
	}
	trace := &v1.Trace{Route: "moe", PromptTokens: 1000, CompletionTokens: 200}

	t.Run("hybrid MoE protects RTX PRO 6000 stream and teaches CPU", func(t *testing.T) {
		m, table := openManager(t, []*v1.Device{gpuDev, cpuDev})
		// Seed a prior pure-GPU measurement at 1700 GB/s.
		table.Record(perf.Sample{DeviceID: "gpu0", BytesPerToken: 17e9, TimePerToken: 0.01, Decode: true})
		before := table.Numbers(gpuDev)
		if before.StreamSamples != 1 || math.Abs(before.Stream-1700e9) > 1e6 {
			t.Fatalf("seeded GPU numbers: %+v", before)
		}

		// Slow CPU-bound 20 t/s hybrid decode (tpt = 0.05s) with prefill (ttft = 1.0s).
		m.learnSolo(ctx, "gpu0", hybridPlan, "n_ctx", d, trace, 1.0, 0.05)

		afterGPU := table.Numbers(gpuDev)
		if afterGPU.StreamSamples != 1 || math.Abs(afterGPU.Stream-1700e9) > 1e6 {
			t.Fatalf("hybrid decode corrupted GPU bandwidth: %+v", afterGPU)
		}
		if afterGPU.ComputeSamples != 1 {
			t.Fatalf("hybrid prefill should still record GPU compute: %+v", afterGPU)
		}

		afterCPU := table.Numbers(cpuDev)
		if afterCPU.StreamSamples != 1 {
			t.Fatalf("hybrid decode should teach CPU stream: %+v", afterCPU)
		}
		devBytes := float64(10<<30) + float64(8<<30)*0.25 + (float64(2<<30)/8192)*1200
		hostBytes := float64(32<<30) * 0.25
		wantCPUStream := hostBytes / (0.05 - devBytes/1700e9)
		if math.Abs(afterCPU.Stream-wantCPUStream)/wantCPUStream > 1e-6 {
			t.Fatalf("CPU stream = %.3e, want %.3e", afterCPU.Stream, wantCPUStream)
		}
	})

	t.Run("hybrid MoE uses builtin GPU profile before GPU has learned samples", func(t *testing.T) {
		m, table := openManager(t, []*v1.Device{gpuDev, cpuDev})
		m.learnSolo(ctx, "gpu0", hybridPlan, "n_ctx", d, trace, 1.0, 0.05)

		afterGPU := table.Numbers(gpuDev)
		if afterGPU.StreamSamples != 0 || afterGPU.Stream != 1792e9 {
			t.Fatalf("GPU stream should stay at RTX PRO 6000 profile: %+v", afterGPU)
		}
		afterCPU := table.Numbers(cpuDev)
		devBytes := float64(10<<30) + float64(8<<30)*0.25 + (float64(2<<30)/8192)*1200
		hostBytes := float64(32<<30) * 0.25
		wantCPUStream := hostBytes / (0.05 - devBytes/1792e9)
		if afterCPU.StreamSamples != 1 || math.Abs(afterCPU.Stream-wantCPUStream)/wantCPUStream > 1e-6 {
			t.Fatalf("CPU stream = %.3e (samples=%d), want %.3e", afterCPU.Stream, afterCPU.StreamSamples, wantCPUStream)
		}
	})

	t.Run("hybrid MoE without CPU device on profile suppresses GPU decode cleanly", func(t *testing.T) {
		m, table := openManager(t, []*v1.Device{gpuDev})
		m.learnSolo(ctx, "gpu0", hybridPlan, "n_ctx", d, trace, 1.0, 0.05)

		afterGPU := table.Numbers(gpuDev)
		if afterGPU.StreamSamples != 0 || afterGPU.ComputeSamples != 1 {
			t.Fatalf("GPU numbers without CPU device: %+v", afterGPU)
		}
		if len(table.Throughputs()) != 1 || table.Throughputs()[0].GetDeviceId() != "gpu0" {
			t.Fatalf("unexpected throughput rows: %+v", table.Throughputs())
		}
	})

	t.Run("GPU-only run keeps normal GPU decode learning", func(t *testing.T) {
		m, table := openManager(t, []*v1.Device{gpuDev, cpuDev})
		gpuOnly := &v1.MemoryPlan{
			CacheBytes: 2 << 30,
			Params:     map[string]string{"n_ctx": "8192"},
			Placements: []*v1.GroupPlacement{
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, PoolId: "device", Bytes: 10 << 30},
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, PoolId: "device", Bytes: 40 << 30},
				{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, PoolId: "host", Bytes: 1 << 30},
			},
		}
		m.learnSolo(ctx, "gpu0", gpuOnly, "n_ctx", d, trace, 1.0, 0.015)

		afterGPU := table.Numbers(gpuDev)
		afterCPU := table.Numbers(cpuDev)
		if afterGPU.StreamSamples != 1 || afterGPU.ComputeSamples != 1 {
			t.Fatalf("GPU-only run should teach GPU decode and prefill: %+v", afterGPU)
		}
		if afterCPU.StreamSamples != 0 {
			t.Fatalf("GPU-only run should not touch CPU: %+v", afterCPU)
		}
	})
}
