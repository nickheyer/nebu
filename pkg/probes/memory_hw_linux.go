//go:build linux

package probes

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	smbiosEntryPath = "/sys/firmware/dmi/tables/smbios_entry_point"
	smbiosDMIPath   = "/sys/firmware/dmi/tables/DMI"
	edacRootPath    = "/sys/devices/system/edac/mc"
)

var (
	socketRe  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(cpu|node|socket|proc|p)[ _-]?([0-9]+)(?:$|[^a-z0-9])`)
	channelRe = regexp.MustCompile(`(?i)(?:channel|chan|ch)[ _-]?([a-z0-9]+)|dimm[ _-]?([a-z])[0-9]`)
)

// memoryHW reads physical memory subsystem capabilities from SMBIOS, dmidecode, or EDAC.
type memoryHW struct{}

func (memoryHW) ID() string          { return "memory-hw" }
func (memoryHW) Description() string { return "Physical memory DIMMs, speed, channels, and bandwidth" }
func (memoryHW) Runs(osName, _ string) bool {
	return osName == "linux"
}

func (memoryHW) Run(ctx context.Context) host.Result {
	var reasons []string

	if dmi, err := os.ReadFile(smbiosDMIPath); err == nil && len(dmi) > 0 {
		entry, _ := os.ReadFile(smbiosEntryPath)
		if mem := parseSMBIOSMemory(entry, dmi); mem != nil && (mem.GetPopulatedDimms() > 0 || mem.GetTotalSlots() > 0) {
			return memoryResult(mem)
		}
		reasons = append(reasons, "SMBIOS DMI table contained no memory device records")
	} else if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			reasons = append(reasons, "SMBIOS DMI table unreadable (requires root or CAP_DAC_READ_SEARCH)")
		} else if !errors.Is(err, fs.ErrNotExist) {
			reasons = append(reasons, fmt.Sprintf("SMBIOS DMI read failed: %v", err))
		}
	}

	if out, _, ok := command(ctx, 0, "dmidecode", "-t", "16,17"); ok {
		if mem := parseDmidecodeMemory(out); mem != nil && (mem.GetPopulatedDimms() > 0 || mem.GetTotalSlots() > 0) {
			return memoryResult(mem)
		}
	}

	if mem := readEDACMemory(edacRootPath); mem != nil && mem.GetPopulatedDimms() > 0 {
		return memoryResult(mem)
	}

	reason := "SMBIOS and EDAC memory hardware tables are unavailable"
	if len(reasons) > 0 {
		reason = strings.Join(reasons, "; ")
	}
	res := skipped(reason)
	res.Memory = &v1.MemorySubsystem{UnavailableReason: reason}
	return res
}

func memoryResult(mem *v1.MemorySubsystem) host.Result {
	var parts []string
	if mem.GetPopulatedDimms() > 0 {
		if mem.GetTotalSlots() > 0 {
			parts = append(parts, fmt.Sprintf("%d/%d DIMMs", mem.GetPopulatedDimms(), mem.GetTotalSlots()))
		} else {
			parts = append(parts, fmt.Sprintf("%d DIMMs", mem.GetPopulatedDimms()))
		}
	}
	if mem.GetMemoryType() != "" {
		if mem.GetConfiguredSpeedMts() > 0 {
			parts = append(parts, fmt.Sprintf("%s-%d", mem.GetMemoryType(), mem.GetConfiguredSpeedMts()))
		} else {
			parts = append(parts, mem.GetMemoryType())
		}
	} else if mem.GetConfiguredSpeedMts() > 0 {
		parts = append(parts, fmt.Sprintf("%d MT/s", mem.GetConfiguredSpeedMts()))
	}
	if mem.GetTheoreticalBandwidthGbps() > 0 {
		parts = append(parts, fmt.Sprintf("%.1f GB/s theoretical", mem.GetTheoreticalBandwidthGbps()))
	}
	if mem.GetEccEnabled() {
		parts = append(parts, "ECC")
	}
	res := found(nil, nil, nil, strings.Join(parts, ", "))
	res.Memory = mem
	return res
}

// parseSMBIOSMemory decodes SMBIOS Type 16 and Type 17 records from raw DMI table bytes.
func parseSMBIOSMemory(entry, dmi []byte) *v1.MemorySubsystem {
	table := dmi
	if maxLen := smbiosTableMaxLen(entry); maxLen > 0 && maxLen < len(table) {
		table = table[:maxLen]
	}

	type rawRecord struct {
		recType   byte
		handle    uint16
		formatted []byte
		strs      []string
	}
	var records []rawRecord
	for off := 0; off+4 <= len(table); {
		recType := table[off]
		recLen := int(table[off+1])
		if recLen < 4 || off+recLen > len(table) {
			break
		}
		handle := binary.LittleEndian.Uint16(table[off+2 : off+4])
		formatted := table[off : off+recLen]
		strs, nextOff := readSMBIOSStrings(table, off+recLen)
		off = nextOff

		if recType == 127 {
			break
		}
		if recType == 16 || recType == 17 {
			records = append(records, rawRecord{
				recType:   recType,
				handle:    handle,
				formatted: formatted,
				strs:      strs,
			})
		}
	}

	var totalSlots uint32
	var arrayECC bool
	sysArrays := map[uint16]bool{}
	allArrays := map[uint16]bool{}

	// Pass 1: collect all Type 16 arrays so Type 17 records appearing before Type 16
	// are filtered accurately and non-system arrays are excluded even when sysArrays is empty.
	for _, rec := range records {
		if rec.recType != 16 || len(rec.formatted) < 15 {
			continue
		}
		allArrays[rec.handle] = true
		use := rec.formatted[5]
		// Use == 0x03 is System Memory.
		if use == 0x03 {
			sysArrays[rec.handle] = true
			errCorr := rec.formatted[6]
			if errCorr == 0x05 || errCorr == 0x06 || errCorr == 0x07 {
				arrayECC = true
			}
			slots := binary.LittleEndian.Uint16(rec.formatted[13:15])
			if slots != 0xFFFF {
				totalSlots += uint32(slots)
			}
		}
	}

	// Pass 2: decode Type 17 memory device records belonging to system memory arrays.
	var dimms []*v1.DimmInfo
	for _, rec := range records {
		if rec.recType != 17 || len(rec.formatted) < 19 {
			continue
		}
		arrHandle := binary.LittleEndian.Uint16(rec.formatted[4:6])
		if len(allArrays) > 0 && !sysArrays[arrHandle] {
			continue
		}
		dimms = append(dimms, decodeType17(rec.formatted, rec.strs))
	}

	if len(dimms) == 0 && totalSlots == 0 {
		return nil
	}
	return summarizeMemorySubsystem(dimms, totalSlots, arrayECC, "smbios")
}

func smbiosTableMaxLen(entry []byte) int {
	if len(entry) >= 24 && string(entry[:5]) == "_SM3_" {
		return int(binary.LittleEndian.Uint32(entry[12:16]))
	}
	if len(entry) >= 24 && string(entry[:4]) == "_SM_" {
		return int(binary.LittleEndian.Uint16(entry[22:24]))
	}
	return 0
}

func readSMBIOSStrings(table []byte, start int) ([]string, int) {
	if start >= len(table) {
		return nil, len(table)
	}
	if start+1 < len(table) && table[start] == 0 && table[start+1] == 0 {
		return nil, start + 2
	}
	var out []string
	i := start
	for i < len(table) {
		if table[i] == 0 {
			return out, i + 1
		}
		end := i
		for end < len(table) && table[end] != 0 {
			end++
		}
		out = append(out, strings.TrimSpace(string(table[i:end])))
		if end >= len(table) {
			return out, len(table)
		}
		i = end + 1
	}
	return out, len(table)
}

func smbiosString(strs []string, idx byte) string {
	if idx == 0 || int(idx) > len(strs) {
		return ""
	}
	s := strings.TrimSpace(strs[idx-1])
	switch strings.ToLower(s) {
	case "", "unknown", "not specified", "no dimm", "none", "to be filled by o.e.m.":
		return ""
	}
	return s
}

func decodeType17(f []byte, strs []string) *v1.DimmInfo {
	totalWidth := binary.LittleEndian.Uint16(f[8:10])
	if totalWidth == 0xFFFF {
		totalWidth = 0
	}
	dataWidth := binary.LittleEndian.Uint16(f[10:12])
	if dataWidth == 0xFFFF {
		dataWidth = 0
	}
	rawSize := binary.LittleEndian.Uint16(f[12:14])
	var sizeBytes uint64
	switch {
	case rawSize == 0 || rawSize == 0xFFFF:
		sizeBytes = 0
	case rawSize == 0x7FFF:
		if len(f) >= 0x20 {
			extMiB := binary.LittleEndian.Uint32(f[0x1C:0x20]) & 0x7FFFFFFF
			sizeBytes = uint64(extMiB) << 20
		}
	case rawSize&0x8000 != 0:
		sizeBytes = uint64(rawSize&0x7FFF) << 10
	default:
		sizeBytes = uint64(rawSize) << 20
	}

	locator := smbiosString(strs, f[0x10])
	bankLocator := smbiosString(strs, f[0x11])
	memType := smbiosMemoryType(f[0x12])

	var maxSpeed uint32
	if len(f) >= 0x17 {
		sp := binary.LittleEndian.Uint16(f[0x15:0x17])
		if sp == 0xFFFF && len(f) >= 0x58 {
			maxSpeed = decodeSMBIOSExtendedSpeed(binary.LittleEndian.Uint32(f[0x54:0x58]))
		} else if sp != 0xFFFF {
			maxSpeed = uint32(sp)
		}
	}
	var manufacturer, partNumber string
	if len(f) >= 0x18 {
		manufacturer = smbiosString(strs, f[0x17])
	}
	if len(f) >= 0x1B {
		partNumber = smbiosString(strs, f[0x1A])
	}
	var confSpeed uint32
	if len(f) >= 0x22 {
		sp := binary.LittleEndian.Uint16(f[0x20:0x22])
		if sp == 0xFFFF && len(f) >= 0x5C {
			confSpeed = decodeSMBIOSExtendedSpeed(binary.LittleEndian.Uint32(f[0x58:0x5C]))
		} else if sp != 0xFFFF {
			confSpeed = uint32(sp)
		}
	}

	socket, channel := inferSocketChannel(locator, bankLocator)
	return &v1.DimmInfo{
		Locator:            locator,
		BankLocator:        bankLocator,
		SizeBytes:          sizeBytes,
		MemoryType:         memType,
		ConfiguredSpeedMts: confSpeed,
		MaxSpeedMts:        maxSpeed,
		DataWidthBits:      uint32(dataWidth),
		TotalWidthBits:     uint32(totalWidth),
		Manufacturer:       manufacturer,
		PartNumber:         partNumber,
		Socket:             socket,
		Channel:            channel,
	}
}

func decodeSMBIOSExtendedSpeed(raw uint32) uint32 {
	if raw == 0xFFFFFFFF {
		return 0
	}
	masked := raw & 0x7FFFFFFF
	if masked == 0x7FFFFFFF {
		return 0
	}
	return masked
}

func smbiosMemoryType(code byte) string {
	switch code {
	case 0x12:
		return "DDR"
	case 0x13:
		return "DDR2"
	case 0x18:
		return "DDR3"
	case 0x1A:
		return "DDR4"
	case 0x1B:
		return "LPDDR"
	case 0x1C:
		return "LPDDR2"
	case 0x1D:
		return "LPDDR3"
	case 0x1E:
		return "LPDDR4"
	case 0x22:
		return "DDR5"
	case 0x23:
		return "LPDDR5"
	default:
		return ""
	}
}

// parseDmidecodeMemory parses `dmidecode -t 16,17` text output.
func parseDmidecodeMemory(out []byte) *v1.MemorySubsystem {
	text := strings.ReplaceAll(string(out), "\r\n", "\n")
	var totalSlots uint32
	var arrayECC bool
	var dimms []*v1.DimmInfo

	for _, block := range strings.Split(text, "\n\n") {
		lines := strings.Split(block, "\n")
		var kind string
		kv := map[string]string{}
		for _, line := range lines {
			trimmed := strings.TrimSpace(line)
			switch {
			case trimmed == "Physical Memory Array":
				kind = "array"
			case trimmed == "Memory Device":
				kind = "dimm"
			default:
				if k, v, ok := strings.Cut(trimmed, ":"); ok {
					kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
		}
		switch kind {
		case "array":
			if use := kv["Use"]; use != "" && !strings.EqualFold(use, "System Memory") {
				continue
			}
			if ecc := strings.ToLower(kv["Error Correction Type"]); strings.Contains(ecc, "ecc") || strings.Contains(ecc, "crc") {
				arrayECC = true
			}
			if n, err := strconv.ParseUint(kv["Number Of Devices"], 10, 32); err == nil {
				totalSlots += uint32(n)
			}
		case "dimm":
			d := &v1.DimmInfo{
				Locator:            cleanDMIValue(kv["Locator"]),
				BankLocator:        cleanDMIValue(kv["Bank Locator"]),
				SizeBytes:          parseDMISize(kv["Size"]),
				MemoryType:         cleanDMIValue(kv["Type"]),
				ConfiguredSpeedMts: parseDMISpeed(kv["Configured Memory Speed"]),
				MaxSpeedMts:        parseDMISpeed(kv["Speed"]),
				DataWidthBits:      parseDMIBits(kv["Data Width"]),
				TotalWidthBits:     parseDMIBits(kv["Total Width"]),
				Manufacturer:       cleanDMIValue(kv["Manufacturer"]),
				PartNumber:         cleanDMIValue(kv["Part Number"]),
			}
			if d.ConfiguredSpeedMts == 0 {
				d.ConfiguredSpeedMts = parseDMISpeed(kv["Configured Clock Speed"])
			}
			d.Socket, d.Channel = inferSocketChannel(d.Locator, d.BankLocator)
			dimms = append(dimms, d)
		}
	}

	if len(dimms) == 0 && totalSlots == 0 {
		return nil
	}
	return summarizeMemorySubsystem(dimms, totalSlots, arrayECC, "dmidecode")
}

func cleanDMIValue(s string) string {
	s = strings.TrimSpace(s)
	switch strings.ToLower(s) {
	case "", "unknown", "not specified", "no module installed", "none", "<out of spec>":
		return ""
	}
	return s
}

func parseDMISize(s string) uint64 {
	s = cleanDMIValue(s)
	if s == "" {
		return 0
	}
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return 0
	}
	n, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return 0
	}
	switch strings.ToUpper(fields[1]) {
	case "KB", "KIB":
		return n << 10
	case "MB", "MIB":
		return n << 20
	case "GB", "GIB":
		return n << 30
	case "TB", "TIB":
		return n << 40
	default:
		return 0
	}
}

func parseDMISpeed(s string) uint32 {
	s = cleanDMIValue(s)
	if s == "" {
		return 0
	}
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0
	}
	n, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

func parseDMIBits(s string) uint32 {
	return parseDMISpeed(s)
}

// readEDACMemory inspects Linux EDAC memory controllers as an unprivileged fallback.
func readEDACMemory(root string) *v1.MemorySubsystem {
	mcs, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var dimms []*v1.DimmInfo
	var ecc bool
	for _, mc := range mcs {
		if !mc.IsDir() || !strings.HasPrefix(mc.Name(), "mc") {
			continue
		}
		mcDir := filepath.Join(root, mc.Name())
		socket := strings.TrimPrefix(mc.Name(), "mc")
		entries, err := os.ReadDir(mcDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() || (!strings.HasPrefix(e.Name(), "dimm") && !strings.HasPrefix(e.Name(), "rank")) {
				continue
			}
			dDir := filepath.Join(mcDir, e.Name())
			mbStr := sysfsValue(dDir, "size")
			mb, err := strconv.ParseUint(mbStr, 10, 64)
			if err != nil || mb == 0 {
				continue
			}
			edacMode := strings.ToUpper(sysfsValue(dDir, "dimm_edac_mode"))
			if edacMode != "" && edacMode != "NONE" {
				ecc = true
			}
			label := sysfsValue(dDir, "dimm_label")
			if label == "" {
				label = mc.Name() + "/" + e.Name()
			}
			memType := normalizeEDACMemType(sysfsValue(dDir, "dimm_mem_type"))
			_, ch := inferSocketChannel(label, "")
			if ch == "" {
				ch = e.Name()
			}
			dimms = append(dimms, &v1.DimmInfo{
				Locator:    label,
				SizeBytes:  mb << 20,
				MemoryType: memType,
				Socket:     socket,
				Channel:    ch,
			})
		}
	}
	if len(dimms) == 0 {
		return nil
	}
	return summarizeMemorySubsystem(dimms, uint32(len(dimms)), ecc, "edac")
}

func normalizeEDACMemType(raw string) string {
	upper := strings.ToUpper(strings.TrimSpace(raw))
	for _, typ := range []string{"LPDDR5", "LPDDR4", "LPDDR3", "DDR5", "DDR4", "DDR3", "DDR2"} {
		if strings.Contains(upper, typ) {
			return typ
		}
	}
	return strings.TrimSpace(raw)
}

func inferSocketChannel(locator, bank string) (socket, channel string) {
	combined := strings.TrimSpace(locator + " " + bank)
	if combined == "" {
		return "", ""
	}
	if m := socketRe.FindStringSubmatch(combined); len(m) == 3 {
		socket = m[2]
	}
	if m := channelRe.FindStringSubmatch(combined); len(m) == 3 {
		if m[1] != "" {
			channel = strings.ToUpper(m[1])
		} else if m[2] != "" {
			channel = strings.ToUpper(m[2])
		}
	}
	return socket, channel
}

func summarizeMemorySubsystem(dimms []*v1.DimmInfo, totalSlots uint32, arrayECC bool, source string) *v1.MemorySubsystem {
	var populated uint32
	ecc := arrayECC
	typeCounts := map[string]int{}
	speedCounts := map[uint32]int{}
	dataWidthCounts := map[uint32]int{}
	socketChannels := map[string]map[string]bool{}
	distinctSockets := map[string]bool{}

	var populatedList []*v1.DimmInfo
	for _, d := range dimms {
		if d.GetSizeBytes() == 0 {
			continue
		}
		populated++
		populatedList = append(populatedList, d)
		if d.GetTotalWidthBits() > d.GetDataWidthBits() && d.GetDataWidthBits() > 0 {
			ecc = true
		}
		if d.GetMemoryType() != "" {
			typeCounts[d.GetMemoryType()]++
		}
		sp := d.GetConfiguredSpeedMts()
		if sp == 0 {
			sp = d.GetMaxSpeedMts()
		}
		if sp > 0 {
			speedCounts[sp]++
		}
		if dw := d.GetDataWidthBits(); dw > 0 {
			dataWidthCounts[dw]++
		}
		sock := d.GetSocket()
		if sock != "" {
			distinctSockets[sock] = true
		}
		if ch := d.GetChannel(); ch != "" {
			if socketChannels[sock] == nil {
				socketChannels[sock] = map[string]bool{}
			}
			socketChannels[sock][ch] = true
		}
	}

	if totalSlots < uint32(len(dimms)) {
		totalSlots = uint32(len(dimms))
	}

	sockets := uint32(len(distinctSockets))
	if sockets == 0 && populated > 0 {
		sockets = 1
	}

	var channelsPerSocket uint32
	if len(socketChannels) > 0 {
		for _, chs := range socketChannels {
			if uint32(len(chs)) > channelsPerSocket {
				channelsPerSocket = uint32(len(chs))
			}
		}
	} else if populated > 0 && sockets > 0 {
		// Fall back to populated DIMMs per socket when locator strings carry no channel tags.
		channelsPerSocket = populated / sockets
		if channelsPerSocket == 0 {
			channelsPerSocket = 1
		}
	}

	memType := mostFrequentString(typeCounts)
	speed := mostFrequentUint32(speedCounts)
	dataWidth := mostFrequentUint32(dataWidthCounts)
	bytesPerTransfer := 8.0
	if dataWidth > 0 && dataWidth < 64 {
		bytesPerTransfer = float64(dataWidth) / 8.0
	}

	var perSocketBW, totalBW float64
	if speed > 0 && channelsPerSocket > 0 && sockets > 0 {
		perSocketBW = math.Round(float64(channelsPerSocket)*float64(speed)*bytesPerTransfer/100.0) / 10.0
		totalBW = math.Round(perSocketBW*float64(sockets)*10.0) / 10.0
	}

	return &v1.MemorySubsystem{
		PopulatedDimms:           populated,
		TotalSlots:               totalSlots,
		MemoryType:               memType,
		ConfiguredSpeedMts:       speed,
		ChannelsPerSocket:        channelsPerSocket,
		Sockets:                  sockets,
		EccEnabled:               ecc,
		TheoreticalBandwidthGbps: totalBW,
		PerSocketBandwidthGbps:   perSocketBW,
		Source:                   source,
		Dimms:                    populatedList,
	}
}

func mostFrequentString(counts map[string]int) string {
	if len(counts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	best := keys[0]
	for _, k := range keys[1:] {
		if counts[k] > counts[best] {
			best = k
		}
	}
	return best
}

func mostFrequentUint32(counts map[uint32]int) uint32 {
	if len(counts) == 0 {
		return 0
	}
	keys := make([]uint32, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	best := keys[0]
	for _, k := range keys[1:] {
		if counts[k] > counts[best] {
			best = k
		}
	}
	return best
}
