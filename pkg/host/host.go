package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Finds devices, memory pools, and host facts, a failed probe recorded without failing the profile
type Probe interface {
	ID() string
	Description() string
	// Whether the probe belongs on this operating system and architecture, GOOS and GOARCH names
	Runs(os, arch string) bool
	Run(ctx context.Context) Result
}

// What one probe found
type Result struct {
	Devices []*v1.Device
	Pools   []*v1.MemoryPool
	// Processes holding device memory, as the vendor tool or the kernel lists them
	Processes []*v1.ProcessUse
	Facts     map[string]string
	// NUMA topology and placement permissions, set by the NUMA probe
	Numa *v1.NumaTopology
	// Physical memory subsystem capabilities, set by the memory hardware probe
	Memory *v1.MemorySubsystem
	// PCIe and NUMA locality entries for GPUs found by this probe
	GPUTopology []*v1.GpuTopology
	// Hardware telemetry capability checks, set by the telemetry probe
	Telemetry *v1.TelemetryCapabilities
	Status    v1.ProbeStatus
	Detail    string
}

type pciePeak struct {
	gen   uint32
	width uint32
}

// Runs probes and caches the resulting profile
type Prober struct {
	// Called with a copy after every fresh probe, outside the lock
	OnProbe func(*v1.HostProfile)
	// Called on every fresh profile before it is cached, filling in what only the daemon knows
	Decorate func(*v1.HostProfile)
	probes   []Probe
	uses     []Use
	ttl      time.Duration
	mu       sync.Mutex
	cached   *v1.HostProfile
	// Highest observed PCIe link generation and lane width per device ID across probes and workloads.
	pciePeaks map[string]pciePeak
	// Shares one running probe among every caller that needs a fresh profile
	flight singleflight.Group
}

// A directory nebu puts to one role, store, data or cache, measured on the mount holding it
type Use struct {
	Role string
	Path string
}

// Keeps the probes that run on this OS and architecture and remembers the directories to measure
func New(probes []Probe, uses []Use, ttl time.Duration) *Prober {
	p := &Prober{uses: uses, ttl: ttl}
	for _, pr := range probes {
		if pr.Runs(runtime.GOOS, runtime.GOARCH) {
			p.probes = append(p.probes, pr)
		}
	}
	return p
}

// Returns the cached profile, or joins the one probe running outside the lock when stale or forced
func (p *Prober) Profile(ctx context.Context, refresh bool) (*v1.HostProfile, error) {
	p.mu.Lock()
	if !refresh && p.cached != nil && time.Since(p.cached.GetProbedAt().AsTime()) < p.ttl {
		out := proto.Clone(p.cached).(*v1.HostProfile)
		p.mu.Unlock()
		return out, nil
	}
	p.mu.Unlock()
	// The shared probe outlives any one caller, each probe command bounding itself by its own timeout
	result := p.flight.DoChan("probe", func() (any, error) {
		profile, err := p.probe(context.WithoutCancel(ctx))
		if err != nil {
			return nil, err
		}
		// p.cached is immutable once published so concurrent readers and singleflight
		// waiters can clone it safely while RecordPCIePeak swaps in updated copies.
		published := proto.Clone(profile).(*v1.HostProfile)
		p.mu.Lock()
		p.cached = published
		p.mu.Unlock()
		if p.OnProbe != nil {
			p.OnProbe(proto.Clone(published).(*v1.HostProfile))
		}
		return published, nil
	})
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("probe: %w", ctx.Err())
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return proto.Clone(r.Val.(*v1.HostProfile)).(*v1.HostProfile), nil
	}
}

// RecordPCIePeak updates the highest observed PCIe link generation and lane width for deviceID.
// Active workloads and telemetry samplers call this so idle power-saving Gen1 states are not
// mistaken for degraded hardware links.
func (p *Prober) RecordPCIePeak(deviceID string, gen, width uint32) {
	if p == nil || deviceID == "" || (gen == 0 && width == 0) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pciePeaks == nil {
		p.pciePeaks = map[string]pciePeak{}
	}
	cur := p.pciePeaks[deviceID]
	changed := false
	if gen > cur.gen {
		cur.gen = gen
		changed = true
	}
	if width > cur.width {
		cur.width = width
		changed = true
	}
	if !changed {
		return
	}
	p.pciePeaks[deviceID] = cur
	if p.cached != nil && Device(p.cached, deviceID) != nil {
		updated := proto.Clone(p.cached).(*v1.HostProfile)
		if d := Device(updated, deviceID); d != nil {
			stampPCIePeak(d, cur)
		}
		p.cached = updated
	}
}

func (p *Prober) probe(ctx context.Context) (*v1.HostProfile, error) {
	hostname, _ := os.Hostname()
	profile := &v1.HostProfile{
		Hostname: hostname,
		Os:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Facts: map[string]string{
			"os":   runtime.GOOS,
			"arch": runtime.GOARCH,
		},
		ProbedAt: timestamppb.Now(),
	}
	if home, err := os.UserHomeDir(); err == nil {
		profile.Home = home
	}
	results := make([]Result, len(p.probes))
	var wg sync.WaitGroup
	held := make([]uint64, len(p.uses))
	for i, use := range p.uses {
		if first(p.uses, i) == i {
			wg.Go(func() { held[i] = usage(filepath.Clean(use.Path), nested(p.uses, i)) })
		}
	}
	for i, pr := range p.probes {
		wg.Add(1)
		go func(i int, pr Probe) {
			defer wg.Done()
			results[i] = pr.Run(ctx)
		}(i, pr)
	}
	wg.Wait()
	for i, pr := range p.probes {
		res := results[i]
		profile.Probes = append(profile.Probes, &v1.ProbeResult{ProbeId: pr.ID(), Description: pr.Description(), Status: res.Status, Detail: res.Detail})
		if res.Memory != nil && (profile.Memory == nil || (profile.Memory.GetPopulatedDimms() == 0 && res.Memory.GetPopulatedDimms() > 0)) {
			profile.Memory = res.Memory
		}
		if res.Telemetry != nil {
			profile.Telemetry = res.Telemetry
		}
		if res.Status != v1.ProbeStatus_PROBE_STATUS_OK {
			continue
		}
		profile.Devices = mergeDevices(profile.Devices, res.Devices)
		profile.Pools = mergePools(profile.Pools, res.Pools)
		profile.Processes = mergeProcesses(profile.Processes, res.Processes)
		if res.Numa != nil {
			profile.Numa = res.Numa
		}
		if len(res.GPUTopology) > 0 {
			profile.GpuTopology = mergeGPUTopology(profile.GpuTopology, res.GPUTopology)
		}
		for k, v := range res.Facts {
			profile.Facts[k] = v
		}
	}
	p.applyPCIePeaks(profile)
	byMount := map[string]*v1.Storage{}
	keys := make([]string, len(p.uses))
	for i, use := range p.uses {
		st, err := stat(use.Path)
		if err != nil {
			continue
		}
		if existing, ok := byMount[st.GetPath()]; ok {
			st = existing
		} else {
			st.UseBytes = map[string]uint64{}
			byMount[st.GetPath()] = st
			profile.Storage = append(profile.Storage, st)
		}
		st.Uses = append(st.Uses, use.Role)
		// Uses naming one directory share one measure under their joined names
		if f := first(p.uses, i); f != i {
			joined := keys[f] + ", " + use.Role
			delete(st.UseBytes, keys[f])
			keys[f] = joined
			st.UseBytes[joined] = held[f]
		} else {
			keys[i] = use.Role
			st.UseBytes[use.Role] = held[i]
		}
	}
	linkPools(profile)
	populatePeerLinks(profile.GpuTopology)
	if p.Decorate != nil {
		p.Decorate(profile)
	}
	return profile, nil
}

// Directories of the other uses lying inside the directory of use i, which its own measure leaves out
func nested(uses []Use, i int) []string {
	root := filepath.Clean(uses[i].Path)
	var out []string
	for j, other := range uses {
		path := filepath.Clean(other.Path)
		if j != i && strings.HasPrefix(path, root+string(filepath.Separator)) {
			out = append(out, path)
		}
	}
	return out
}

// Index of the first use naming the directory use i names
func first(uses []Use, i int) int {
	for j, other := range uses[:i] {
		if filepath.Clean(other.Path) == filepath.Clean(uses[i].Path) {
			return j
		}
	}
	return i
}

// Names on each device the pool it draws on and drops an accelerator no pool backs
func linkPools(p *v1.HostProfile) {
	unified, host := "", ""
	for _, pl := range p.GetPools() {
		switch pl.GetKind() {
		case v1.PoolKind_POOL_KIND_UNIFIED:
			if unified == "" {
				unified = pl.GetId()
			}
		case v1.PoolKind_POOL_KIND_HOST:
			if host == "" {
				host = pl.GetId()
			}
		}
	}
	kept := p.GetDevices()[:0]
	dropped := map[string]bool{}
	for _, d := range p.GetDevices() {
		d.PoolId = devicePool(p, d)
		if d.PoolId == "" && unified != "" {
			d.PoolId = unified
		}
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU {
			if d.PoolId == "" {
				d.PoolId = host
			}
			kept = append(kept, d)
			continue
		}
		if d.PoolId == "" {
			dropped[d.GetId()] = true
			continue
		}
		kept = append(kept, d)
	}
	p.Devices = kept
	p.Processes = slices.DeleteFunc(p.GetProcesses(), func(pu *v1.ProcessUse) bool { return dropped[pu.GetDeviceId()] })
	p.GpuTopology = slices.DeleteFunc(p.GetGpuTopology(), func(g *v1.GpuTopology) bool { return dropped[g.GetDeviceId()] })
}

// The device pool holding an accelerator's own memory, empty when the profile lists none
func devicePool(p *v1.HostProfile, d *v1.Device) string {
	if d.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU {
		return ""
	}
	for _, pl := range p.GetPools() {
		if pl.GetKind() == v1.PoolKind_POOL_KIND_DEVICE && (pl.GetDeviceId() == d.GetId() || pl.GetId() == d.GetId()) {
			return pl.GetId()
		}
	}
	return ""
}

// Adds devices by id, one two probes both found keeping the first probe's numbers and
// taking the facts and names it lacked from the second
func mergeDevices(have, more []*v1.Device) []*v1.Device {
	for _, d := range more {
		i := slices.IndexFunc(have, func(h *v1.Device) bool { return h.GetId() == d.GetId() })
		if i == -1 {
			have = append(have, d)
			continue
		}
		h := have[i]
		if h.Name == "" {
			h.Name = d.GetName()
		}
		if h.MemoryTotalBytes == 0 {
			h.MemoryTotalBytes, h.MemoryFreeBytes = d.GetMemoryTotalBytes(), d.GetMemoryFreeBytes()
		}
		if h.Facts == nil && len(d.GetFacts()) > 0 {
			h.Facts = map[string]string{}
		}
		for k, v := range d.GetFacts() {
			if _, ok := h.Facts[k]; !ok {
				h.Facts[k] = v
			}
		}
	}
	return have
}

// Adds pools by id, the first probe's numbers kept for one two probes both found
func mergePools(have, more []*v1.MemoryPool) []*v1.MemoryPool {
	for _, p := range more {
		if !slices.ContainsFunc(have, func(h *v1.MemoryPool) bool { return h.GetId() == p.GetId() }) {
			have = append(have, p)
		}
	}
	return have
}

// Adds processes by device and pid, the first probe's bytes kept for one two probes both listed
func mergeProcesses(have, more []*v1.ProcessUse) []*v1.ProcessUse {
	for _, p := range more {
		if !slices.ContainsFunc(have, func(h *v1.ProcessUse) bool { return h.GetDeviceId() == p.GetDeviceId() && h.GetPid() == p.GetPid() }) {
			have = append(have, p)
		}
	}
	return have
}

func mergeGPUTopology(have, more []*v1.GpuTopology) []*v1.GpuTopology {
	for _, g := range more {
		i := slices.IndexFunc(have, func(h *v1.GpuTopology) bool { return h.GetDeviceId() == g.GetDeviceId() })
		if i == -1 {
			have = append(have, proto.Clone(g).(*v1.GpuTopology))
			continue
		}
		h := have[i]
		if h.PciBusId == "" {
			h.PciBusId = g.GetPciBusId()
		}
		if h.LocalCpusRange == "" {
			h.LocalCpusRange = g.GetLocalCpusRange()
		}
		if h.PcieRootComplex == "" {
			h.PcieRootComplex = g.GetPcieRootComplex()
		}
		if h.PciePath == "" {
			h.PciePath = g.GetPciePath()
		}
	}
	return have
}

func populatePeerLinks(topo []*v1.GpuTopology) {
	if len(topo) < 2 {
		return
	}
	for i, a := range topo {
		for j, b := range topo {
			if i == j || b.GetDeviceId() == "" {
				continue
			}
			link := "SYS"
			switch {
			case a.GetPcieRootComplex() != "" && a.GetPcieRootComplex() == b.GetPcieRootComplex():
				link = "PHB"
			case a.GetNumaNode() >= 0 && a.GetNumaNode() == b.GetNumaNode():
				link = "NODE"
			}
			if a.PeerLinks == nil {
				a.PeerLinks = map[string]string{}
			}
			if _, exists := a.PeerLinks[b.GetDeviceId()]; !exists {
				a.PeerLinks[b.GetDeviceId()] = link
			}
		}
	}
}

func (p *Prober) applyPCIePeaks(profile *v1.HostProfile) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pciePeaks == nil {
		p.pciePeaks = map[string]pciePeak{}
	}
	for _, d := range profile.GetDevices() {
		f := d.GetFacts()
		curGen := parseUint32Fact(f["pcie_gen"])
		curWidth := parseUint32Fact(f["pcie_width"])
		peak := p.pciePeaks[d.GetId()]
		if curGen > peak.gen {
			peak.gen = curGen
		}
		if curWidth > peak.width {
			peak.width = curWidth
		}
		if peak.gen > 0 || peak.width > 0 {
			p.pciePeaks[d.GetId()] = peak
			stampPCIePeak(d, peak)
		}
	}
}

func stampPCIePeak(d *v1.Device, peak pciePeak) {
	if d == nil || (peak.gen == 0 && peak.width == 0) {
		return
	}
	if d.Facts == nil {
		d.Facts = map[string]string{}
	}
	if peak.gen > 0 {
		d.Facts["pcie_peak_gen"] = strconv.FormatUint(uint64(peak.gen), 10)
	}
	if peak.width > 0 {
		d.Facts["pcie_peak_width"] = strconv.FormatUint(uint64(peak.width), 10)
	}
}

func parseUint32Fact(raw string) uint32 {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// Device memory the profile attributes to an instance's processes, summed over every device
func InstanceBytes(p *v1.HostProfile, instanceID string) uint64 {
	var total uint64
	if instanceID == "" {
		return 0
	}
	for _, pu := range p.GetProcesses() {
		if pu.GetInstanceId() == instanceID {
			total += pu.GetBytes()
		}
	}
	return total
}

// InstancePoolBytes returns device memory attributed to instanceID grouped by memory pool ID.
func InstancePoolBytes(p *v1.HostProfile, instanceID string) map[string]uint64 {
	if instanceID == "" {
		return nil
	}
	poolByDev := map[string]string{}
	for _, d := range p.GetDevices() {
		if d.GetPoolId() != "" {
			poolByDev[d.GetId()] = d.GetPoolId()
		}
	}
	var out map[string]uint64
	for _, pu := range p.GetProcesses() {
		if pu.GetInstanceId() != instanceID || pu.GetBytes() == 0 {
			continue
		}
		poolID := poolByDev[pu.GetDeviceId()]
		if poolID == "" {
			poolID = pu.GetDeviceId()
		}
		if poolID == "" {
			continue
		}
		if out == nil {
			out = map[string]uint64{}
		}
		out[poolID] += pu.GetBytes()
	}
	return out
}

// Reads the filesystem holding a path, its mount and free bytes
func Stat(path string) (*v1.Storage, error) {
	return stat(path)
}

// The devices of one vendor
func Vendor(p *v1.HostProfile, vendor string) []*v1.Device {
	var out []*v1.Device
	for _, d := range p.GetDevices() {
		if d.GetVendor() == vendor {
			out = append(out, d)
		}
	}
	return out
}

// The devices of one kind
func Kind(p *v1.HostProfile, kind v1.DeviceKind) []*v1.Device {
	var out []*v1.Device
	for _, d := range p.GetDevices() {
		if d.GetKind() == kind {
			out = append(out, d)
		}
	}
	return out
}

// Whether a device has memory to run on, its own, a pool of its kind, or the host pool for a CPU
func OwnMemory(p *v1.HostProfile, d *v1.Device) bool {
	if d.GetMemoryTotalBytes() > 0 {
		return true
	}
	cpu := d.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU
	for _, pl := range p.GetPools() {
		switch pl.GetKind() {
		case v1.PoolKind_POOL_KIND_UNIFIED:
			return true
		case v1.PoolKind_POOL_KIND_HOST:
			if cpu {
				return true
			}
		case v1.PoolKind_POOL_KIND_DEVICE:
			if !cpu && (pl.GetDeviceId() == d.GetId() || pl.GetId() == d.GetId()) {
				return true
			}
		}
	}
	return false
}

// The profile's device with an id, nil when it holds none
func Device(p *v1.HostProfile, id string) *v1.Device {
	for _, d := range p.GetDevices() {
		if d.GetId() == id {
			return d
		}
	}
	return nil
}

// Whether any device is of the vendor
func HasVendor(p *v1.HostProfile, vendor string) bool { return len(Vendor(p, vendor)) > 0 }

// Whether any device is a GPU
func HasGPU(p *v1.HostProfile) bool { return len(Kind(p, v1.DeviceKind_DEVICE_KIND_GPU)) > 0 }

// Whether the profile is of the operating system and architecture, either empty meaning any
func Is(p *v1.HostProfile, os, arch string) bool {
	return (os == "" || p.GetOs() == os) && (arch == "" || p.GetArch() == arch)
}
