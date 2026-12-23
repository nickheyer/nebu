//go:build linux

package probes

import (
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestFormatCUDAUUIDAndApplyNvidiaSMCounts(t *testing.T) {
	raw := [16]byte{0x41, 0x91, 0x97, 0xc2, 0x4f, 0x17, 0x63, 0xf0, 0x0a, 0x61, 0x92, 0x8c, 0xce, 0x73, 0x2e, 0x34}
	uuid := formatCUDAUUID(raw)
	if want := "GPU-419197c2-4f17-63f0-0a61-928cce732e34"; uuid != want {
		t.Fatalf("formatCUDAUUID = %q, want %q", uuid, want)
	}

	devs := []*v1.Device{
		{
			Id:     uuid,
			Kind:   v1.DeviceKind_DEVICE_KIND_GPU,
			Vendor: "nvidia",
			Facts:  map[string]string{"pci_bus_id": "00000000:81:00.0"},
		},
		{
			Id:     "GPU-other",
			Kind:   v1.DeviceKind_DEVICE_KIND_GPU,
			Vendor: "nvidia",
			Facts:  map[string]string{"pci_bus_id": "00000000:c1:00.0"},
		},
		{
			Id:     "GPU-preset",
			Kind:   v1.DeviceKind_DEVICE_KIND_GPU,
			Vendor: "nvidia",
			Facts:  map[string]string{"sm_count": "128", "pci_bus_id": "00000000:c1:00.0"},
		},
		{
			Id:     "amd-0",
			Kind:   v1.DeviceKind_DEVICE_KIND_GPU,
			Vendor: "amd",
			Facts:  map[string]string{"pci_bus_id": "0000:c1:00.0"},
		},
	}

	applyNvidiaSMCounts(devs, []nvidiaSMInfo{
		{uuid: uuid, smCount: 188},
		{pciBusID: "0000:c1:00.0", smCount: 170},
	})

	if got := devs[0].GetFacts()["sm_count"]; got != "188" {
		t.Fatalf("uuid-matched sm_count = %q, want 188", got)
	}
	if got := devs[1].GetFacts()["sm_count"]; got != "170" {
		t.Fatalf("pci-bus-matched sm_count = %q, want 170", got)
	}
	if got := devs[2].GetFacts()["sm_count"]; got != "128" {
		t.Fatalf("preset sm_count overwritten: %q", got)
	}
	if got := devs[3].GetFacts()["sm_count"]; got != "" {
		t.Fatalf("non-nvidia device got sm_count=%q", got)
	}
}

func TestSMCountFromCores(t *testing.T) {
	cases := []struct {
		cores int
		cc    string
		want  int
	}{
		{24064, "12.0", 188}, // RTX PRO 6000 Blackwell
		{21760, "12.0", 170}, // RTX 5090
		{16384, "8.9", 128},  // RTX 4090
		{6912, "8.0", 108},   // A100
		{1000, "12.0", 0},    // non-divisible
		{24064, "99.0", 0},   // unknown arch
		{0, "12.0", 0},
	}
	for _, tc := range cases {
		if got := smCountFromCores(tc.cores, tc.cc); got != tc.want {
			t.Errorf("smCountFromCores(%d, %q) = %d, want %d", tc.cores, tc.cc, got, tc.want)
		}
	}
}
