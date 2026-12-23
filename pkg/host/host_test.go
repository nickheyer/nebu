package host

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

type fakeProbe struct {
	id  string
	res Result
}

func (p fakeProbe) ID() string          { return p.id }
func (p fakeProbe) Description() string { return p.id }
func (fakeProbe) Runs(string, string) bool {
	return true
}
func (p fakeProbe) Run(context.Context) Result { return p.res }

// Two probes seeing one GPU leave one device, the first probe's numbers with the second's facts
func TestProbesMergeDevicesByID(t *testing.T) {
	first := fakeProbe{id: "tool", res: Result{Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Devices: []*v1.Device{{Id: "amd-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "Radeon", MemoryTotalBytes: 100, MemoryFreeBytes: 90, Facts: map[string]string{"index": "0"}}},
		Pools:   []*v1.MemoryPool{{Id: "amd-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "amd-1", TotalBytes: 100, FreeBytes: 90}}}}
	second := fakeProbe{id: "sysfs", res: Result{Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Devices: []*v1.Device{{Id: "amd-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "Navi", MemoryTotalBytes: 100, MemoryFreeBytes: 50, Facts: map[string]string{"index": "7", "driver": "amdgpu"}}, {Id: "intel-1", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "Arc", MemoryTotalBytes: 16}},
		Pools:   []*v1.MemoryPool{{Id: "amd-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "amd-1", TotalBytes: 100, FreeBytes: 50}, {Id: "intel-1", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "intel-1", TotalBytes: 16, FreeBytes: 16}}}}
	p := New([]Probe{first, second}, nil, time.Minute)
	profile, err := p.Profile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.GetDevices()) != 2 || len(profile.GetPools()) != 2 {
		t.Fatalf("devices %v pools %v", profile.GetDevices(), profile.GetPools())
	}
	d := profile.GetDevices()[0]
	if d.GetName() != "Radeon" || d.GetMemoryFreeBytes() != 90 || d.GetFacts()["index"] != "0" || d.GetFacts()["driver"] != "amdgpu" {
		t.Fatalf("merged device %v", d)
	}
	if profile.GetPools()[0].GetFreeBytes() != 90 || profile.GetDevices()[1].GetId() != "intel-1" {
		t.Fatalf("pool %v second device %v", profile.GetPools()[0], profile.GetDevices()[1])
	}
}

// Processes merge by device and pid, the decorator stamps every fresh profile before callers and the cache see it
func TestProcessesMergeAndTheDecoratorStampsFreshProfiles(t *testing.T) {
	first := fakeProbe{id: "smi", res: Result{Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Devices:   []*v1.Device{{Id: "gpu", Kind: v1.DeviceKind_DEVICE_KIND_GPU, MemoryTotalBytes: 100, MemoryFreeBytes: 40}},
		Pools:     []*v1.MemoryPool{{Id: "gpu", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu", TotalBytes: 100, FreeBytes: 40}},
		Processes: []*v1.ProcessUse{{DeviceId: "gpu", Pid: 7, Bytes: 50}, {DeviceId: "gpu", Pid: 9, Bytes: 10}}}}
	second := fakeProbe{id: "fdinfo", res: Result{Status: v1.ProbeStatus_PROBE_STATUS_OK,
		Processes: []*v1.ProcessUse{{DeviceId: "gpu", Pid: 7, Bytes: 1}, {DeviceId: "other", Pid: 7, Bytes: 5}}}}
	p := New([]Probe{first, second}, nil, time.Minute)
	p.Decorate = func(profile *v1.HostProfile) {
		for _, pu := range profile.GetProcesses() {
			if pu.GetPid() == 7 {
				pu.InstanceId, pu.InstanceName = "in1", "model"
			}
		}
	}
	var published *v1.HostProfile
	p.OnProbe = func(profile *v1.HostProfile) { published = profile }
	profile, err := p.Profile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(profile.GetProcesses()) != 3 || profile.GetProcesses()[0].GetBytes() != 50 {
		t.Fatalf("processes %v", profile.GetProcesses())
	}
	if InstanceBytes(profile, "in1") != 55 || InstanceBytes(profile, "in2") != 0 || InstanceBytes(profile, "") != 0 {
		t.Fatalf("instance bytes %d", InstanceBytes(profile, "in1"))
	}
	if published == nil || InstanceBytes(published, "in1") != 55 || published.GetProcesses()[0].GetInstanceName() != "model" {
		t.Fatalf("published %v", published)
	}
	cached, err := p.Profile(context.Background(), false)
	if err != nil || InstanceBytes(cached, "in1") != 55 {
		t.Fatalf("cached %v %v", cached, err)
	}
}

// A probe that counts its runs and blocks until released
type gateProbe struct {
	runs    *atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (gateProbe) ID() string               { return "gate" }
func (gateProbe) Description() string      { return "gate" }
func (gateProbe) Runs(string, string) bool { return true }
func (g gateProbe) Run(context.Context) Result {
	g.runs.Add(1)
	g.started <- struct{}{}
	<-g.release
	return Result{Status: v1.ProbeStatus_PROBE_STATUS_OK, Devices: []*v1.Device{{Id: "cpu", Kind: v1.DeviceKind_DEVICE_KIND_CPU}}}
}

// Concurrent refreshes share one probe, and a cached read never waits behind it
func TestConcurrentProfilesShareOneProbe(t *testing.T) {
	g := gateProbe{runs: &atomic.Int32{}, started: make(chan struct{}, 8), release: make(chan struct{})}
	p := New([]Probe{g}, nil, time.Hour)
	first := make(chan error, 1)
	go func() {
		_, err := p.Profile(context.Background(), true)
		first <- err
	}()
	<-g.started
	close(g.release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	g.release = make(chan struct{})
	p.probes = []Probe{g}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	var entered sync.WaitGroup
	entered.Add(8)
	for range 8 {
		wg.Go(func() {
			entered.Done()
			profile, err := p.Profile(context.Background(), true)
			if err == nil && len(profile.GetDevices()) != 1 {
				err = fmt.Errorf("devices %v", profile.GetDevices())
			}
			errs <- err
		})
	}
	<-g.started
	cached := make(chan error, 1)
	go func() {
		_, err := p.Profile(context.Background(), false)
		cached <- err
	}()
	select {
	case err := <-cached:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a cached read waited behind the probe")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Profile(ctx, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller whose context ends leaves the shared probe: %v", err)
	}
	entered.Wait()
	time.Sleep(50 * time.Millisecond)
	close(g.release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := g.runs.Load(); n != 2 {
		t.Fatalf("probe ran %d times, want one for the first read and one shared by eight refreshes", n)
	}
}

// Devices name their pools, an accelerator no pool backs leaves with its processes, a unified pool takes every device
func TestLinkPoolsKeepsOnlyDevicesAPoolBacks(t *testing.T) {
	gpu := &v1.Device{Id: "gpu", Kind: v1.DeviceKind_DEVICE_KIND_GPU}
	igpu := &v1.Device{Id: "igpu", Kind: v1.DeviceKind_DEVICE_KIND_GPU}
	cpu := &v1.Device{Id: "cpu", Kind: v1.DeviceKind_DEVICE_KIND_CPU}
	profile := &v1.HostProfile{
		Devices:   []*v1.Device{gpu, igpu, cpu},
		Pools:     []*v1.MemoryPool{{Id: "gpu", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu"}, {Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST}},
		Processes: []*v1.ProcessUse{{DeviceId: "igpu", Pid: 1, Bytes: 1}, {DeviceId: "gpu", Pid: 2, Bytes: 2}},
	}
	linkPools(profile)
	if len(profile.GetDevices()) != 2 || profile.GetDevices()[0] != gpu || profile.GetDevices()[1] != cpu {
		t.Fatalf("devices %v, want the gpu and the cpu", profile.GetDevices())
	}
	if gpu.GetPoolId() != "gpu" || cpu.GetPoolId() != "host" {
		t.Fatalf("pools %q %q", gpu.GetPoolId(), cpu.GetPoolId())
	}
	if len(profile.GetProcesses()) != 1 || profile.GetProcesses()[0].GetDeviceId() != "gpu" {
		t.Fatalf("processes %v, want the gpu's alone", profile.GetProcesses())
	}
	for _, d := range profile.GetDevices() {
		if !OwnMemory(profile, d) {
			t.Fatalf("%s stays in the profile without memory to run on", d.GetId())
		}
	}
	profile = &v1.HostProfile{Devices: []*v1.Device{gpu, igpu, cpu}, Pools: []*v1.MemoryPool{
		{Id: "gpu", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu"},
		{Id: "unified", Kind: v1.PoolKind_POOL_KIND_UNIFIED},
	}}
	linkPools(profile)
	if len(profile.GetDevices()) != 3 || gpu.GetPoolId() != "gpu" || igpu.GetPoolId() != "unified" || cpu.GetPoolId() != "unified" {
		t.Fatalf("pools with unified %q %q %q over %d devices", gpu.GetPoolId(), igpu.GetPoolId(), cpu.GetPoolId(), len(profile.GetDevices()))
	}
	profile = &v1.HostProfile{Devices: []*v1.Device{cpu, gpu}}
	linkPools(profile)
	if len(profile.GetDevices()) != 1 || profile.GetDevices()[0] != cpu || cpu.GetPoolId() != "" {
		t.Fatalf("without pools %v %q, want the cpu alone naming none", profile.GetDevices(), cpu.GetPoolId())
	}
}

func TestOwnMemoryAndDevice(t *testing.T) {
	gpu := &v1.Device{Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Name: "big"}
	reported := &v1.Device{Id: "nv0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, MemoryTotalBytes: 1 << 30}
	p := &v1.HostProfile{Devices: []*v1.Device{gpu, reported}, Pools: []*v1.MemoryPool{
		{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 1},
		{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 1},
	}}
	if !OwnMemory(p, gpu) || !OwnMemory(p, reported) || !OwnMemory(nil, reported) || OwnMemory(nil, gpu) {
		t.Fatal("a device pool or a reported total is memory the device runs on")
	}
	blind := &v1.Device{Id: "blind", Kind: v1.DeviceKind_DEVICE_KIND_GPU}
	if OwnMemory(p, blind) {
		t.Fatal("a GPU the probes found no memory for has none to run on")
	}
	cpu := &v1.Device{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Name: "cpu"}
	if !OwnMemory(p, cpu) || OwnMemory(nil, cpu) {
		t.Fatal("the host pool is a CPU's own memory")
	}
	unified := &v1.HostProfile{Pools: []*v1.MemoryPool{{Id: "unified", Kind: v1.PoolKind_POOL_KIND_UNIFIED, TotalBytes: 1}}}
	if !OwnMemory(unified, gpu) {
		t.Fatal("a unified pool is shared with every device")
	}
	if Device(p, "gpu0") != gpu || Device(p, "nope") != nil || Device(nil, "gpu0") != nil {
		t.Fatal("device lookup by id")
	}
}

func TestInstancePoolBytes(t *testing.T) {
	p := &v1.HostProfile{
		Devices: []*v1.Device{
			{Id: "gpu0", PoolId: "pool-a"},
			{Id: "gpu1", PoolId: "pool-b"},
		},
		Processes: []*v1.ProcessUse{
			{DeviceId: "gpu0", InstanceId: "i1", Bytes: 100},
			{DeviceId: "gpu0", InstanceId: "i1", Bytes: 50},
			{DeviceId: "gpu1", InstanceId: "i1", Bytes: 200},
			{DeviceId: "gpu1", InstanceId: "i2", Bytes: 999},
		},
	}
	got := InstancePoolBytes(p, "i1")
	if len(got) != 2 || got["pool-a"] != 150 || got["pool-b"] != 200 {
		t.Fatalf("InstancePoolBytes = %v", got)
	}
	if InstancePoolBytes(p, "") != nil || InstancePoolBytes(p, "missing") != nil {
		t.Fatal("empty or unknown instance should return nil")
	}
}

func TestRecordPCIePeakCompactAndSelectFields(t *testing.T) {
	probe := fakeProbe{
		id: "nvidia",
		res: Result{
			Status: v1.ProbeStatus_PROBE_STATUS_OK,
			Devices: []*v1.Device{
				{
					Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090",
					MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 30 << 30,
					Facts: map[string]string{
						"pcie_gen": "1", "pcie_width": "16",
						"pcie_max_gen": "5", "pcie_max_width": "16",
						"pstate": "P8", "gpu_util_pct": "0", "flags": "huge-flag-list",
					},
				},
			},
			Pools: []*v1.MemoryPool{{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 32 << 30, FreeBytes: 30 << 30}},
			Numa: &v1.NumaTopology{
				AllowedNodes: []uint32{0},
				AllowedCpus:  []uint32{0, 1, 2, 3},
				Nodes: []*v1.NumaNode{{
					Id:           0,
					Cpus:         []uint32{0, 1, 2, 3},
					PhysicalCpus: []uint32{0, 1},
					CacheDomains: []*v1.CacheDomain{{Id: 0, SizeBytes: 32 << 20, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
				}},
			},
			Memory: &v1.MemorySubsystem{
				PopulatedDimms: 2, TotalSlots: 4, MemoryType: "DDR5", ConfiguredSpeedMts: 4800,
				Dimms: []*v1.DimmInfo{{Locator: "DIMM_A1", SizeBytes: 32 << 30}},
			},
			GPUTopology: []*v1.GpuTopology{
				{DeviceId: "gpu0", PciBusId: "0000:81:00.0", NumaNode: 0, PcieRootComplex: "pci0000:80"},
				{DeviceId: "gpu1", PciBusId: "0000:82:00.0", NumaNode: 0, PcieRootComplex: "pci0000:80"},
			},
			Telemetry: &v1.TelemetryCapabilities{PerfAvailable: true, PerfBackend: "perf_event_open"},
		},
	}

	p := New([]Probe{probe}, nil, time.Minute)
	prof1, err := p.Profile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if f := prof1.GetDevices()[0].GetFacts(); f["pcie_peak_gen"] != "1" || f["pcie_peak_width"] != "16" {
		t.Fatalf("initial peak facts = %v, want Gen1 x16", f)
	}

	// Simulate observing Gen5 x16 under load during a benchmark, then re-probing while idle at Gen1.
	p.RecordPCIePeak("gpu0", 5, 16)
	prof2, err := p.Profile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if f := prof2.GetDevices()[0].GetFacts(); f["pcie_gen"] != "1" || f["pcie_peak_gen"] != "5" || f["pcie_peak_width"] != "16" {
		t.Fatalf("peak not retained across idle re-probe: %v", f)
	}
	if rel := prof2.GetGpuTopology()[0].GetPeerLinks()["gpu1"]; rel != "PHB" {
		t.Fatalf("peer link = %q, want PHB", rel)
	}

	compact := CompactProfile(prof2)
	if len(compact.GetProbes()) != 0 {
		t.Fatalf("expected probes stripped in compact profile")
	}
	if _, hasFlags := compact.GetDevices()[0].GetFacts()["flags"]; hasFlags {
		t.Fatalf("expected flags stripped in compact profile")
	}
	if len(compact.GetMemory().GetDimms()) != 0 || compact.GetMemory().GetPopulatedDimms() != 2 {
		t.Fatalf("expected dimms stripped but summary kept: %+v", compact.GetMemory())
	}
	if len(compact.GetNuma().GetAllowedCpus()) != 0 || compact.GetNuma().GetAllowedCpusRange() != "0-3" {
		t.Fatalf("expected compact numa ranges, got %+v", compact.GetNuma())
	}
	if len(compact.GetNuma().GetNodes()[0].GetCpus()) != 0 || compact.GetNuma().GetNodes()[0].GetCpusRange() != "0-3" {
		t.Fatalf("expected compact node cpus, got %+v", compact.GetNuma().GetNodes()[0])
	}

	sel, err := SelectProfileFields(prof2, []string{"memory", "telemetry"})
	if err != nil {
		t.Fatalf("SelectProfileFields: %v", err)
	}
	if sel.GetMemory() == nil || sel.GetTelemetry() == nil || len(sel.GetDevices()) != 0 || sel.GetNuma() != nil {
		t.Fatalf("SelectProfileFields returned unexpected sections: %+v", sel)
	}
	if _, err := SelectProfileFields(prof2, []string{"bogus"}); !errors.Is(err, ErrInvalidField) {
		t.Fatalf("expected ErrInvalidField, got %v", err)
	}
}

func TestProberConcurrentProfileAndRecordPCIePeakRace(t *testing.T) {
	probe := fakeProbe{
		id: "nvidia",
		res: Result{
			Status: v1.ProbeStatus_PROBE_STATUS_OK,
			Devices: []*v1.Device{{
				Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090",
				MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 30 << 30,
				Facts: map[string]string{"pcie_gen": "1", "pcie_width": "16"},
			}},
			Pools: []*v1.MemoryPool{{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 32 << 30, FreeBytes: 30 << 30}},
		},
	}
	p := New([]Probe{probe}, nil, time.Millisecond)
	p.OnProbe = func(prof *v1.HostProfile) {
		for _, d := range prof.GetDevices() {
			_ = d.GetFacts()["pcie_peak_gen"]
		}
	}

	ctx := context.Background()
	if _, err := p.Profile(ctx, true); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 40 {
				prof, err := p.Profile(ctx, (i+id)%3 == 0)
				if err != nil {
					t.Errorf("Profile failed: %v", err)
					return
				}
				if d := Device(prof, "gpu0"); d != nil {
					_ = d.GetFacts()["pcie_peak_gen"]
					_ = d.GetFacts()["pcie_peak_width"]
					// Mutate caller copy to confirm isolation from cached profile.
					d.Facts["caller_mutation"] = "ok"
				}
			}
		}(g)
	}
	for w := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 60 {
				p.RecordPCIePeak("gpu0", uint32(1+(i+id)%5), uint32(8+((i+id)%2)*8))
			}
		}(w)
	}
	wg.Wait()

	final, err := p.Profile(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	f := Device(final, "gpu0").GetFacts()
	if f["pcie_peak_gen"] != "5" || f["pcie_peak_width"] != "16" {
		t.Fatalf("final peak facts = %v, want Gen5 x16", f)
	}
	if _, leaked := f["caller_mutation"]; leaked {
		t.Fatal("caller map mutation leaked into cached profile")
	}
}

func TestLinkPoolsPrunesDroppedGPUFromTopologyAndPeerLinks(t *testing.T) {
	probe := fakeProbe{
		id: "gpus",
		res: Result{
			Status: v1.ProbeStatus_PROBE_STATUS_OK,
			Devices: []*v1.Device{
				{Id: "gpu0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "Backed GPU"},
				{Id: "igpu", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "intel", Name: "Unbacked iGPU"},
			},
			Pools: []*v1.MemoryPool{
				{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 24 << 30, FreeBytes: 20 << 30},
			},
			GPUTopology: []*v1.GpuTopology{
				{DeviceId: "gpu0", PciBusId: "0000:81:00.0", NumaNode: 0, PcieRootComplex: "pci0000:80"},
				{DeviceId: "igpu", PciBusId: "0000:82:00.0", NumaNode: 0, PcieRootComplex: "pci0000:80"},
			},
		},
	}
	p := New([]Probe{probe}, nil, time.Minute)
	prof, err := p.Profile(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(prof.GetDevices()) != 1 || prof.GetDevices()[0].GetId() != "gpu0" {
		t.Fatalf("expected only backed gpu0, got %+v", prof.GetDevices())
	}
	if len(prof.GetGpuTopology()) != 1 || prof.GetGpuTopology()[0].GetDeviceId() != "gpu0" {
		t.Fatalf("expected dropped igpu pruned from GpuTopology, got %+v", prof.GetGpuTopology())
	}
	if len(prof.GetGpuTopology()[0].GetPeerLinks()) != 0 {
		t.Fatalf("expected dropped igpu absent from PeerLinks, got %+v", prof.GetGpuTopology()[0].GetPeerLinks())
	}
}
