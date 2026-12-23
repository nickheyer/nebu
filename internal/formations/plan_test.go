package formations

import (
	"maps"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/instances"
	planner "github.com/lotekrelay/nebu/pkg/estimate/mesh"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Each node takes the caps keyed for it by pool id, this node its bare keys too
func TestPoolCapsForEachNode(t *testing.T) {
	caps := map[string]uint64{"gpu0": 8, "self/host": 16, "far/gpu0": 4, "far/host": 2}
	cases := []struct {
		name   string
		nodeID string
		self   bool
		want   map[string]uint64
	}{
		{"this node", "self", true, map[string]uint64{"gpu0": 8, "host": 16}},
		{"another node", "far", false, map[string]uint64{"gpu0": 4, "host": 2}},
		{"a node with no caps", "near", false, map[string]uint64{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := poolCapsFor(caps, c.nodeID, c.self); !maps.Equal(got, c.want) {
				t.Fatalf("caps %v, want %v", got, c.want)
			}
		})
	}
	profile := &v1.HostProfile{Pools: []*v1.MemoryPool{{Id: "gpu0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "gpu0", TotalBytes: 24, FreeBytes: 20}, {Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 64, FreeBytes: 1}}}
	far := instances.Constrain(profile, nil, 0, v1.Placement_PLACEMENT_UNSPECIFIED, poolCapsFor(caps, "far", false))
	if got := far.GetPools(); got[0].GetTotalBytes() != 4 || got[0].GetFreeBytes() != 4 || got[1].GetTotalBytes() != 2 || got[1].GetFreeBytes() != 1 {
		t.Fatalf("the far node's pools under its caps %v", got)
	}
}

func TestCheckMemberISA(t *testing.T) {
	in := &v1.Install{
		Id:        "llamacpp-abc",
		RuntimeId: "llamacpp",
		Facts:     map[string]string{"isa_flags": "avx512f,amx_tile"},
	}
	portable := &v1.Install{
		Id:        "llamacpp-port",
		RuntimeId: "llamacpp",
		Facts:     map[string]string{"isa_flags": "portable"},
	}
	noFacts := &v1.Install{Id: "llamacpp-old", RuntimeId: "llamacpp"}

	compat := &v1.Node{Name: "zen4", Profile: &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 avx512f amx_tile"}}}}}
	incompat := &v1.Node{Name: "zen2", Profile: &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU, Facts: map[string]string{"flags": "avx2 fma"}}}}}
	unprobed := &v1.Node{Name: "legacy", Profile: &v1.HostProfile{Devices: []*v1.Device{{Kind: v1.DeviceKind_DEVICE_KIND_CPU}}}}

	if err := checkMemberISA(compat, &planner.Node{Install: in}); err != nil {
		t.Fatalf("compatible node rejected: %v", err)
	}
	if err := checkMemberISA(unprobed, &planner.Node{Install: in}); err != nil {
		t.Fatalf("unprobed node rejected: %v", err)
	}
	if err := checkMemberISA(incompat, &planner.Node{Install: portable}); err != nil {
		t.Fatalf("portable install rejected: %v", err)
	}
	if err := checkMemberISA(incompat, &planner.Node{Install: noFacts}); err != nil {
		t.Fatalf("install without isa_flags rejected: %v", err)
	}
	err := checkMemberISA(incompat, &planner.Node{Install: in})
	if err == nil {
		t.Fatal("expected ISA incompatibility error")
	}
	for _, want := range []string{"zen2", "llamacpp-abc", "avx512f", "amx_tile"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q missing %q", err.Error(), want)
		}
	}
}
