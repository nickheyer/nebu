//go:build linux

package probes

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func buildSMBIOSType16(handle uint16, use, errCorr byte, numDevices uint16) []byte {
	f := make([]byte, 23)
	f[0] = 16
	f[1] = byte(len(f))
	binary.LittleEndian.PutUint16(f[2:4], handle)
	f[4] = 0x03 // System board
	f[5] = use
	f[6] = errCorr
	binary.LittleEndian.PutUint16(f[13:15], numDevices)
	// No strings -> double NUL terminator.
	return append(f, 0, 0)
}

func buildSMBIOSType17(handle, arrayHandle uint16, totalWidth, dataWidth uint16, sizeMiB uint32, memType byte, maxSpeed, confSpeed uint16, locator, bank, mfg, part string) []byte {
	f := make([]byte, 0x22)
	f[0] = 17
	f[1] = byte(len(f))
	binary.LittleEndian.PutUint16(f[2:4], handle)
	binary.LittleEndian.PutUint16(f[4:6], arrayHandle)
	binary.LittleEndian.PutUint16(f[8:10], totalWidth)
	binary.LittleEndian.PutUint16(f[10:12], dataWidth)
	if sizeMiB >= 0x7FFF {
		binary.LittleEndian.PutUint16(f[12:14], 0x7FFF)
		binary.LittleEndian.PutUint32(f[0x1C:0x20], sizeMiB)
	} else {
		binary.LittleEndian.PutUint16(f[12:14], uint16(sizeMiB))
	}
	f[0x10] = 1 // locator
	f[0x11] = 2 // bank
	f[0x12] = memType
	binary.LittleEndian.PutUint16(f[0x15:0x17], maxSpeed)
	f[0x17] = 3 // manufacturer
	f[0x1A] = 4 // part
	binary.LittleEndian.PutUint16(f[0x20:0x22], confSpeed)

	var out bytes.Buffer
	out.Write(f)
	for _, s := range []string{locator, bank, mfg, part} {
		out.WriteString(s)
		out.WriteByte(0)
	}
	out.WriteByte(0)
	return out.Bytes()
}

func TestParseSMBIOSMemory32And64BitEntry(t *testing.T) {
	var dmi bytes.Buffer
	dmi.Write(buildSMBIOSType16(0x1000, 0x03, 0x06, 8))
	// 2 sockets, 2 channels per socket, 64 GiB DDR5-4800 ECC (total 72-bit, data 64-bit).
	dmi.Write(buildSMBIOSType17(0x1100, 0x1000, 72, 64, 65536, 0x22, 5600, 4800, "P0_DIMM_A1", "NODE 0 CHANNEL A", "Samsung", "M321R8GA0BB0"))
	dmi.Write(buildSMBIOSType17(0x1101, 0x1000, 72, 64, 65536, 0x22, 5600, 4800, "P0_DIMM_B1", "NODE 0 CHANNEL B", "Samsung", "M321R8GA0BB0"))
	dmi.Write(buildSMBIOSType17(0x1102, 0x1000, 72, 64, 65536, 0x22, 5600, 4800, "P1_DIMM_A1", "NODE 1 CHANNEL A", "Samsung", "M321R8GA0BB0"))
	dmi.Write(buildSMBIOSType17(0x1103, 0x1000, 72, 64, 65536, 0x22, 5600, 4800, "P1_DIMM_B1", "NODE 1 CHANNEL B", "Samsung", "M321R8GA0BB0"))
	// Empty slot
	dmi.Write(buildSMBIOSType17(0x1104, 0x1000, 0, 0, 0, 0x22, 0, 0, "P1_DIMM_C1", "NODE 1 CHANNEL C", "Unknown", "Unknown"))
	// End-of-table Type 127
	dmi.Write([]byte{127, 4, 0, 0, 0, 0})
	tableBytes := dmi.Bytes()

	// 64-bit _SM3_ entry point
	sm3 := make([]byte, 24)
	copy(sm3[:5], "_SM3_")
	binary.LittleEndian.PutUint32(sm3[12:16], uint32(len(tableBytes)))

	// 32-bit _SM_ entry point
	sm2 := make([]byte, 31)
	copy(sm2[:4], "_SM_")
	binary.LittleEndian.PutUint16(sm2[22:24], uint16(len(tableBytes)))

	for name, entry := range map[string][]byte{"SM3": sm3, "SM2": sm2} {
		t.Run(name, func(t *testing.T) {
			mem := parseSMBIOSMemory(entry, tableBytes)
			if mem == nil {
				t.Fatal("parseSMBIOSMemory returned nil")
			}
			if mem.GetPopulatedDimms() != 4 || mem.GetTotalSlots() != 8 {
				t.Fatalf("dimms = %d/%d, want 4/8", mem.GetPopulatedDimms(), mem.GetTotalSlots())
			}
			if mem.GetMemoryType() != "DDR5" || mem.GetConfiguredSpeedMts() != 4800 {
				t.Fatalf("type/speed = %q / %d, want DDR5 / 4800", mem.GetMemoryType(), mem.GetConfiguredSpeedMts())
			}
			if mem.GetSockets() != 2 || mem.GetChannelsPerSocket() != 2 || !mem.GetEccEnabled() {
				t.Fatalf("topology = sockets:%d ch/sock:%d ecc:%v", mem.GetSockets(), mem.GetChannelsPerSocket(), mem.GetEccEnabled())
			}
			// 4800 MT/s * 8 B/transfer * 2 ch/socket = 76.8 GB/s per socket, 153.6 GB/s total.
			if math.Abs(mem.GetPerSocketBandwidthGbps()-76.8) > 0.1 || math.Abs(mem.GetTheoreticalBandwidthGbps()-153.6) > 0.1 {
				t.Fatalf("bandwidth = %.2f per-socket, %.2f total", mem.GetPerSocketBandwidthGbps(), mem.GetTheoreticalBandwidthGbps())
			}
			if len(mem.GetDimms()) != 4 || mem.GetDimms()[0].GetSizeBytes() != 64<<30 {
				t.Fatalf("dimm[0] = %+v", mem.GetDimms()[0])
			}
		})
	}
}

func TestParseDmidecodeAndEDACMemory(t *testing.T) {
	dmidecodeOut := `
Handle 0x0010, DMI type 16, 23 bytes
Physical Memory Array
	Location: System Board Or Motherboard
	Use: System Memory
	Error Correction Type: Multi-bit ECC
	Number Of Devices: 4

Handle 0x0011, DMI type 17, 92 bytes
Memory Device
	Total Width: 72 bits
	Data Width: 64 bits
	Size: 32 GB
	Locator: CPU0_DIMM_A1
	Bank Locator: NODE 0 CHANNEL A
	Type: DDR5
	Speed: 5600 MT/s
	Manufacturer: Hynix
	Part Number: HMCG88AGBRA
	Configured Memory Speed: 5200 MT/s

Handle 0x0012, DMI type 17, 92 bytes
Memory Device
	Total Width: 72 bits
	Data Width: 64 bits
	Size: 32 GB
	Locator: CPU0_DIMM_B1
	Bank Locator: NODE 0 CHANNEL B
	Type: DDR5
	Speed: 5600 MT/s
	Configured Memory Speed: 5200 MT/s

Handle 0x0013, DMI type 17, 92 bytes
Memory Device
	Size: No Module Installed
	Locator: CPU0_DIMM_C1
`
	mem := parseDmidecodeMemory([]byte(dmidecodeOut))
	if mem == nil {
		t.Fatal("parseDmidecodeMemory returned nil")
	}
	if mem.GetPopulatedDimms() != 2 || mem.GetTotalSlots() != 4 || mem.GetConfiguredSpeedMts() != 5200 || !mem.GetEccEnabled() || mem.GetSource() != "dmidecode" {
		t.Fatalf("dmidecode summary = %+v", mem)
	}

	// Synthetic EDAC sysfs fallback.
	edacRoot := t.TempDir()
	for _, dimm := range []struct {
		dir, label, memType, size, edacMode string
	}{
		{"mc0/dimm0", "CPU0_CH0_DIMM0", "Unbuffered-DDR5", "32768", "SECDED"},
		{"mc0/dimm1", "CPU0_CH1_DIMM0", "Unbuffered-DDR5", "32768", "SECDED"},
	} {
		d := filepath.Join(edacRoot, dimm.dir)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(d, "dimm_label"), []byte(dimm.label+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "dimm_mem_type"), []byte(dimm.memType+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "size"), []byte(dimm.size+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "dimm_edac_mode"), []byte(dimm.edacMode+"\n"), 0o644)
	}
	edac := readEDACMemory(edacRoot)
	if edac == nil || edac.GetPopulatedDimms() != 2 || edac.GetMemoryType() != "DDR5" || !edac.GetEccEnabled() || edac.GetSource() != "edac" {
		t.Fatalf("edac summary = %+v", edac)
	}
}

func TestProbeTelemetryWithExplicitPerfBin(t *testing.T) {
	dir := t.TempDir()
	okPerf := filepath.Join(dir, "perf-ok")
	okScript := "#!/bin/sh\necho '1000,,cycles,100,100.00' >&2\nexit 0\n"
	if err := os.WriteFile(okPerf, []byte(okScript), 0o755); err != nil {
		t.Fatal(err)
	}
	caps := ProbeTelemetry(context.Background(), okPerf)
	if !caps.GetPerfAvailable() || caps.GetPerfBackend() != "perf" || caps.GetPerfBinary() != okPerf {
		t.Fatalf("expected perf available with fake ok script, got %+v", caps)
	}

	blockedPerf := filepath.Join(dir, "perf-blocked")
	blockedScript := "#!/bin/sh\necho 'Access to performance monitoring and observability operations is limited.' >&2\nexit 255\n"
	if err := os.WriteFile(blockedPerf, []byte(blockedScript), 0o755); err != nil {
		t.Fatal(err)
	}
	blocked := ProbeTelemetry(context.Background(), blockedPerf)
	if blocked.GetPerfAvailable() || blocked.GetPerfUnavailableReason() == "" || !strings.Contains(blocked.GetPerfHint(), "CAP_PERFMON") {
		t.Fatalf("expected perf blocked with CAP_PERFMON hint, got %+v", blocked)
	}

	missing := ProbeTelemetry(context.Background(), filepath.Join(dir, "nonexistent-perf"))
	if missing.GetPerfAvailable() || !strings.Contains(missing.GetPerfUnavailableReason(), "not found") {
		t.Fatalf("expected not found reason for missing perf binary, got %+v", missing)
	}
	if got := FindPerfBinary(okPerf); got != okPerf {
		t.Fatalf("FindPerfBinary(%q) = %q, want %q", okPerf, got, okPerf)
	}
}

func TestParseSMBIOSMemoryEdgeCases(t *testing.T) {
	t.Run("Type 17 before Type 16 and non-system array exclusion", func(t *testing.T) {
		var dmi bytes.Buffer
		// Type 17 records appear BEFORE their Type 16 array headers.
		dmi.Write(buildSMBIOSType17(0x1100, 0x1000, 72, 64, 32768, 0x22, 5600, 4800, "CPU0_DIMM_A1", "NODE 0 CH A", "Samsung", "PART1"))
		// DIMM belonging to non-system array 0x2000 (Flash / Video) must be excluded.
		dmi.Write(buildSMBIOSType17(0x1101, 0x2000, 64, 64, 16384, 0x1A, 3200, 3200, "GPU_MEM", "BANK", "Vendor", "PART2"))
		// Type 16 System Memory (Use=0x03) and Non-System Memory (Use=0x05).
		dmi.Write(buildSMBIOSType16(0x1000, 0x03, 0x06, 2))
		dmi.Write(buildSMBIOSType16(0x2000, 0x05, 0x03, 4))
		dmi.Write([]byte{127, 4, 0, 0, 0, 0})

		mem := parseSMBIOSMemory(nil, dmi.Bytes())
		if mem == nil {
			t.Fatal("expected non-nil MemorySubsystem")
		}
		if mem.GetPopulatedDimms() != 1 || mem.GetTotalSlots() != 2 || len(mem.GetDimms()) != 1 || mem.GetDimms()[0].GetLocator() != "CPU0_DIMM_A1" {
			t.Fatalf("Type 17 before Type 16 failed: %+v", mem)
		}
	})

	t.Run("non-system array only returns nil", func(t *testing.T) {
		var dmi bytes.Buffer
		dmi.Write(buildSMBIOSType16(0x2000, 0x05, 0x03, 4)) // Flash memory, not System Memory
		dmi.Write(buildSMBIOSType17(0x1100, 0x2000, 64, 64, 8192, 0x1A, 3200, 3200, "FLASH_0", "", "Vendor", "P"))
		dmi.Write([]byte{127, 4, 0, 0, 0, 0})

		if mem := parseSMBIOSMemory(nil, dmi.Bytes()); mem != nil {
			t.Fatalf("expected nil when only non-system arrays exist, got %+v", mem)
		}
	})

	t.Run("extended speed masking and unknown 0xFFFF/0xFFFFFFFF handling", func(t *testing.T) {
		buildExtType17 := func(handle, arrHandle uint16, rawSize uint16, extSizeMiB uint32, speed16, conf16 uint16, extSpeed, extConf uint32, locator string) []byte {
			f := make([]byte, 0x5C)
			f[0] = 17
			f[1] = byte(len(f))
			binary.LittleEndian.PutUint16(f[2:4], handle)
			binary.LittleEndian.PutUint16(f[4:6], arrHandle)
			binary.LittleEndian.PutUint16(f[8:10], 64)
			binary.LittleEndian.PutUint16(f[10:12], 64)
			binary.LittleEndian.PutUint16(f[12:14], rawSize)
			f[0x10] = 1
			f[0x12] = 0x22 // DDR5
			binary.LittleEndian.PutUint16(f[0x15:0x17], speed16)
			binary.LittleEndian.PutUint32(f[0x1C:0x20], extSizeMiB)
			binary.LittleEndian.PutUint16(f[0x20:0x22], conf16)
			binary.LittleEndian.PutUint32(f[0x54:0x58], extSpeed)
			binary.LittleEndian.PutUint32(f[0x58:0x5C], extConf)
			var out bytes.Buffer
			out.Write(f)
			out.WriteString(locator)
			out.Write([]byte{0, 0})
			return out.Bytes()
		}

		var dmi bytes.Buffer
		dmi.Write(buildSMBIOSType16(0x1000, 0x03, 0x03, 3))
		// Extended speed with reserved bit 31 set (0x80000000 | 72000) -> masked to 72000; extended size 128 GiB.
		dmi.Write(buildExtType17(0x1100, 0x1000, 0x7FFF, 131072, 0xFFFF, 0xFFFF, 0x80000000|80000, 0x80000000|72000, "DIMM_A1"))
		// Unknown size 0xFFFF -> treated as unpopulated.
		dmi.Write(buildExtType17(0x1101, 0x1000, 0xFFFF, 0, 0xFFFF, 0xFFFF, 0xFFFFFFFF, 0x7FFFFFFF, "DIMM_B1"))
		// Unknown extended speed 0xFFFFFFFF / 0x7FFFFFFF -> treated as 0 (not bogus huge speed).
		dmi.Write(buildExtType17(0x1102, 0x1000, 16384, 0, 0xFFFF, 0xFFFF, 0xFFFFFFFF, 0x7FFFFFFF, "DIMM_C1"))
		dmi.Write([]byte{127, 4, 0, 0, 0, 0})

		mem := parseSMBIOSMemory(nil, dmi.Bytes())
		if mem == nil || mem.GetPopulatedDimms() != 2 || len(mem.GetDimms()) != 2 {
			t.Fatalf("extended speed/size summary = %+v", mem)
		}
		if d0 := mem.GetDimms()[0]; d0.GetSizeBytes() != 128<<30 || d0.GetMaxSpeedMts() != 80000 || d0.GetConfiguredSpeedMts() != 72000 {
			t.Fatalf("dimm[0] = %+v, want 128GiB / 80000 / 72000", d0)
		}
		if d1 := mem.GetDimms()[1]; d1.GetMaxSpeedMts() != 0 || d1.GetConfiguredSpeedMts() != 0 {
			t.Fatalf("dimm[1] unknown extended speed should be 0, got %+v", d1)
		}
	})

	t.Run("truncated malformed tables and zero-length strings do not panic", func(t *testing.T) {
		for _, bad := range [][]byte{
			{},
			{16, 2, 0, 0},                        // recLen < 4
			{17, 40, 0, 0, 0, 0},                 // recLen exceeds table length
			{17, 19, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, // no string terminator
			{17, 19, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0}, // zero-length string section
		} {
			_ = parseSMBIOSMemory(nil, bad)
		}
	})
}
