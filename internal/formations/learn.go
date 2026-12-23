package formations

import (
	"context"
	"fmt"
	"strconv"

	"github.com/lotekrelay/nebu/pkg/formats"
	"github.com/lotekrelay/nebu/pkg/perf"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"google.golang.org/protobuf/proto"
)

const (
	// Completion tokens a trace needs before it teaches decode bandwidth
	learnCompletion = 16
	// Prompt tokens a trace needs before it teaches prefill compute
	learnPrompt = 256
	// The relay trace mark the gateway writes when the decode seat answered alone, beside relayBoth
	relayDecode = "decode-only"
)

// Learns node numbers from traces, bandwidth and prefill compute from solo instances, timing ratios from formations, acceptance from both
func (m *Manager) learn(ctx context.Context) {
	sub := m.Events.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_TRACE})
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-sub.Events():
			if t := ev.GetTrace(); learnable(t) {
				m.learnTrace(ctx, t)
			}
		}
	}
}

// Whether a trace teaches timings, a finished local chat or generate answered without a gateway run tool
func learnable(t *v1.Trace) bool {
	if t == nil || t.GetFinishedAt() == nil || t.GetError() != "" || t.GetForwarded() {
		return false
	}
	if t.GetKind() != v1.TraceKind_TRACE_KIND_CHAT && t.GetKind() != v1.TraceKind_TRACE_KIND_GENERATE {
		return false
	}
	return !ranTools(t)
}

// Whether the gateway ran a tool for the trace, its stamps then spanning the tool and later rounds
func ranTools(t *v1.Trace) bool {
	for _, c := range t.GetToolCalls() {
		if c.GetServer() != "" {
			return true
		}
	}
	return false
}

func (m *Manager) learnTrace(ctx context.Context, t *v1.Trace) {
	if m.Perf == nil || t.GetInstanceId() == "" {
		return
	}
	ttft, tpt := timings(t)
	if t.GetCompletionTokens() < learnCompletion {
		tpt = 0
	}
	if f := m.servedBy(t.GetInstanceId()); f != nil {
		m.learnFormation(ctx, f, t, ttft, tpt)
		return
	}
	in, err := m.Instances.Get(t.GetInstanceId())
	if err != nil || in.GetSeat() != nil || in.GetPlan() == nil {
		return
	}
	device := m.primaryDevice(in.GetPlan())
	if device == "" {
		return
	}
	if t.GetDraftOffered() > 0 {
		m.Perf.RecordAcceptance(device, t.GetDraftOffered(), t.GetDraftAccepted())
	}
	stored, err := m.Store.ReadManifest(in.GetSourceId(), in.GetRepo(), in.GetGroup())
	if err != nil {
		return
	}
	rt, err := m.Runtimes.Get(in.GetRuntimeId())
	if err != nil {
		return
	}
	pol := rt.Policy()
	if pol == nil {
		return
	}
	m.learnSolo(ctx, device, in.GetPlan(), pol.ContextParam, stored.GetDescriptor_(), t, ttft, tpt)
}

// The formation conducted here one of whose seats is the instance, nil when none is
func (m *Manager) servedBy(instanceID string) *v1.Formation {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, f := range m.list {
		if f.GetConductor() != m.self() {
			continue
		}
		for _, s := range f.GetSeats() {
			if s.GetInstanceId() == instanceID {
				return proto.Clone(f).(*v1.Formation)
			}
		}
	}
	return nil
}

// Learns timing ratios and draft acceptance from a formation's trace, a decode-only relay request teaching that seat's node numbers
func (m *Manager) learnFormation(ctx context.Context, f *v1.Formation, t *v1.Trace, ttft, tpt float64) {
	plan := f.GetPlan()
	if t.GetDraftOffered() > 0 {
		if head := m.headSeat(f); head != nil && len(head.GetDeviceIds()) > 0 {
			m.Perf.RecordAcceptance(head.GetDeviceIds()[0], t.GetDraftOffered(), t.GetDraftAccepted())
		}
	}
	switch relayPath(f.GetShape(), t) {
	case pathFormation:
		predictedTTFT, predictedTPT := predicted(plan, prefilled(t))
		m.Perf.RecordRatio(f.GetShape(), f.GetRuntimeId(), plan.GetLinkClass(), predictedTTFT, ttft, predictedTPT, tpt)
	case pathDecodeAlone:
		head := m.headSeat(f)
		if head == nil || head.GetNodeId() != m.self() || len(head.GetDeviceIds()) == 0 {
			return
		}
		stored, err := m.Store.ReadManifest(f.GetSourceId(), f.GetRepo(), f.GetGroup())
		if err != nil {
			return
		}
		rt, err := m.Runtimes.Get(f.GetRuntimeId())
		if err != nil {
			return
		}
		pol := rt.Policy()
		if pol == nil {
			return
		}
		m.learnSolo(ctx, head.GetDeviceIds()[0], head.GetMemory(), pol.ContextParam, stored.GetDescriptor_(), t, ttft, tpt)
	}
}

// What a formation's trace teaches
type learnPath int

const (
	// Nothing, the request went a way the model does not price
	pathNone learnPath = iota
	// The formation ratio, the request crossed every seat the plan prices
	pathFormation
	// The decode seat's own numbers, the decode seat answered a relay request alone
	pathDecodeAlone
)

// Which numbers a formation trace feeds, only relay traces through both seats measuring the priced relay
func relayPath(shape v1.Shape, t *v1.Trace) learnPath {
	if shape != v1.Shape_SHAPE_RELAY {
		return pathFormation
	}
	switch t.GetRelay() {
	case relayBoth:
		return pathFormation
	case relayDecode:
		return pathDecodeAlone
	}
	return pathNone
}

// Prompt tokens the runtime computed, less what its cache served
func prefilled(t *v1.Trace) uint32 {
	if t.GetCachedTokens() >= t.GetPromptTokens() {
		return 0
	}
	return t.GetPromptTokens() - t.GetCachedTokens()
}

// The plan's own prediction for a request, prefill re-priced at its prompt length and decode per token, before the ratio
func predicted(plan *v1.FormationPlan, prompt uint32) (ttft, tpt float64) {
	for i, p := range plan.GetPrefillCost() {
		if v := p.GetFixedSeconds() + p.GetSecondsPerPromptToken()*float64(prompt); i == 0 || v > ttft {
			ttft = v
		}
	}
	return ttft, plan.GetModelDecodeSecondsPerToken()
}

// Learns a node's numbers from a request one seat or instance answered alone
func (m *Manager) learnSolo(ctx context.Context, device string, plan *v1.MemoryPlan, ctxParam string, d *v1.Descriptor, t *v1.Trace, ttft, tpt float64) {
	sample, err := soloSample(device, plan, ctxParam, d, t, ttft, tpt)
	if err != nil {
		if m.Log != nil {
			m.Log.Warn("throughput sample skipped", "route", t.GetRoute(), "err", err)
		}
		return
	}
	m.Perf.Record(sample)
	hostBytes := hostActiveBytes(plan, expertShare(d))
	if hostBytes <= 0 {
		return
	}
	cpuDev, gpuDev := m.hostDevices(ctx, device)
	if cpuDev == nil {
		return
	}
	var gpuStream float64
	if gpuDev == nil && device != "" && device != cpuDev.GetId() {
		gpuDev = &v1.Device{Id: device}
	}
	if gpuDev != nil && gpuDev.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
		gpuStream = m.Perf.Numbers(gpuDev).Stream
	}
	if cpu, ok := cpuDecodeSample(cpuDev.GetId(), hostBytes, sample.BytesPerToken, gpuStream, t, tpt); ok {
		m.Perf.Record(cpu)
	}
}

// The sample a request teaches, bytes read per token over time per token, parameters touched over time to first
func soloSample(device string, plan *v1.MemoryPlan, ctxParam string, d *v1.Descriptor, t *v1.Trace, ttft, tpt float64) (perf.Sample, error) {
	share := expertShare(d)
	// A placement names the kind of pool it landed in, device class or host
	deviceKind, unifiedKind := text.Enum(v1.PoolKind_POOL_KIND_DEVICE), text.Enum(v1.PoolKind_POOL_KIND_UNIFIED)
	var deviceWeights float64
	for _, p := range plan.GetPlacements() {
		if p.GetPoolId() != deviceKind && p.GetPoolId() != unifiedKind {
			continue
		}
		b := float64(p.GetBytes())
		if p.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			b *= share
		}
		deviceWeights += b
	}
	var perToken float64
	if plan.GetCacheBytes() > 0 {
		if ctxParam == "" {
			return perf.Sample{}, fmt.Errorf("the plan holds %d cache bytes but the runtime names no context param, so the cache per token is unknown", plan.GetCacheBytes())
		}
		ctx, err := strconv.ParseFloat(plan.GetParams()[ctxParam], 64)
		if err != nil || ctx <= 0 {
			return perf.Sample{}, fmt.Errorf("the plan's %s %q is not a context length", ctxParam, plan.GetParams()[ctxParam])
		}
		perToken = float64(plan.GetCacheBytes()) / ctx
	}
	context := float64(t.GetPromptTokens() + t.GetCompletionTokens())
	hostWeights := hostActiveBytes(plan, share)
	return perf.Sample{
		DeviceID:      device,
		BytesPerToken: deviceWeights + perToken*context,
		TimePerToken:  tpt,
		Parameters:    activeParams(d, share),
		PromptTokens:  float64(prefilled(t)),
		TimeToFirst:   ttft,
		Decode:        hostWeights == 0 && t.GetCompletionTokens() >= learnCompletion && tpt > 0,
		Prefill:       prefilled(t) >= learnPrompt && ttft > 0,
	}, nil
}

// hostActiveBytes sums active decode bytes placed in host memory.
// Embeddings are excluded because decode looks up one token row instead of streaming the table.
func hostActiveBytes(plan *v1.MemoryPlan, share float64) float64 {
	hostKind := text.Enum(v1.PoolKind_POOL_KIND_HOST)
	var total float64
	for _, p := range plan.GetPlacements() {
		if p.GetPoolId() != hostKind || p.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING {
			continue
		}
		b := float64(p.GetBytes())
		if p.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			b *= share
		}
		total += b
	}
	return total
}

// cpuDecodeSample constructs a CPU decode sample for a hybrid run with host-offloaded weights.
// When gpuStream is known and its estimated share of token latency is under tpt, that time is
// subtracted so the CPU sample reflects host streaming latency.
func cpuDecodeSample(cpuDevice string, hostBytes, deviceBytes, gpuStream float64, t *v1.Trace, tpt float64) (perf.Sample, bool) {
	if cpuDevice == "" || hostBytes <= 0 || t.GetCompletionTokens() < learnCompletion || tpt <= 0 {
		return perf.Sample{}, false
	}
	cpuTime := tpt
	if gpuStream > 0 && deviceBytes > 0 {
		if gpuTime := deviceBytes / gpuStream; gpuTime < tpt {
			cpuTime = tpt - gpuTime
		}
	}
	return perf.Sample{
		DeviceID:      cpuDevice,
		BytesPerToken: hostBytes,
		TimePerToken:  cpuTime,
		Decode:        true,
	}, true
}

// hostDevices returns the host profile's CPU device and the device matching deviceID.
func (m *Manager) hostDevices(ctx context.Context, deviceID string) (cpu, gpu *v1.Device) {
	if m.Instances == nil || m.Instances.Host == nil {
		return nil, nil
	}
	profile, err := m.Instances.Host.Profile(ctx, false)
	if err != nil || profile == nil {
		return nil, nil
	}
	for _, dev := range profile.GetDevices() {
		if cpu == nil && dev.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU && dev.GetId() != "" {
			cpu = dev
		}
		if gpu == nil && dev.GetId() == deviceID {
			gpu = dev
		}
	}
	return cpu, gpu
}

// Share of expert parameters a token reads, one for a dense model
func expertShare(d *v1.Descriptor) float64 {
	p := formats.ParamsOf(d.GetParams())
	if p.Experts > 0 && p.ExpertsUsed > 0 {
		return p.ExpertsUsed / p.Experts
	}
	return 1
}

// Parameters a token touches, experts at their share, or the header's count when the descriptor lists no groups
func activeParams(d *v1.Descriptor, share float64) float64 {
	if len(d.GetGroups()) == 0 {
		return float64(d.GetParameterCount())
	}
	var out float64
	for _, g := range d.GetGroups() {
		n := float64(g.GetElements())
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS {
			n *= share
		}
		out += n
	}
	return out
}

// Seconds to the first token and seconds per later token, from the trace's stamps
func timings(t *v1.Trace) (ttft, tpt float64) {
	if t.GetStartedAt() != nil && t.GetFirstTokenAt() != nil {
		ttft = t.GetFirstTokenAt().AsTime().Sub(t.GetStartedAt().AsTime()).Seconds()
	}
	if t.GetFirstTokenAt() != nil && t.GetFinishedAt() != nil && t.GetCompletionTokens() > 1 {
		tpt = t.GetFinishedAt().AsTime().Sub(t.GetFirstTokenAt().AsTime()).Seconds() / float64(t.GetCompletionTokens()-1)
	}
	return ttft, tpt
}

// The device an instance's plan puts the most bytes on, by the pool's device id
func (m *Manager) primaryDevice(plan *v1.MemoryPlan) string {
	var best *v1.PoolUsage
	for _, p := range plan.GetPools() {
		if p.GetKind() != v1.PoolKind_POOL_KIND_DEVICE && p.GetKind() != v1.PoolKind_POOL_KIND_UNIFIED {
			continue
		}
		if best == nil || p.GetUsedBytes() > best.GetUsedBytes() {
			best = p
		}
	}
	if best == nil {
		return ""
	}
	profile, err := m.Instances.Host.Profile(context.Background(), false)
	if err != nil {
		return best.GetPoolId()
	}
	for _, pool := range profile.GetPools() {
		if pool.GetId() == best.GetPoolId() {
			if pool.GetDeviceId() != "" {
				return pool.GetDeviceId()
			}
			// A unified pool belongs to the accelerator sharing it
			for _, d := range profile.GetDevices() {
				if d.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
					return d.GetId()
				}
			}
		}
	}
	return best.GetPoolId()
}
