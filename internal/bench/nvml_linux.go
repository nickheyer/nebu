//go:build linux

package bench

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

const (
	nvmlSuccess           uint32 = 0
	nvmlErrorNotSupported uint32 = 3
	nvmlErrorNoPermission uint32 = 4

	nvmlPcieUtilTxBytes uint32 = 0
	nvmlPcieUtilRxBytes uint32 = 1

	nvmlClockGraphics uint32 = 0
	nvmlClockSM       uint32 = 1
	nvmlClockMem      uint32 = 2

	nvmlTempGPU uint32 = 0
)

type nvmlUtilization struct {
	gpu    uint32
	memory uint32
}

type nvmlMemory struct {
	_    uint64 // total
	_    uint64 // free
	used uint64
}

type nvmlAPI struct {
	initV2              func() uint32
	shutdown            func() uint32
	deviceGetCountV2    func(count *uint32) uint32
	deviceGetHandleIdx  func(index uint32, dev *uintptr) uint32
	deviceGetHandleUUID func(uuid *byte, dev *uintptr) uint32
	deviceGetUtil       func(dev uintptr, util *nvmlUtilization) uint32
	deviceGetMemory     func(dev uintptr, mem *nvmlMemory) uint32
	deviceGetPower      func(dev uintptr, mw *uint32) uint32
	deviceGetPcieThru   func(dev uintptr, counter uint32, kbps *uint32) uint32
	deviceGetClockInfo  func(dev uintptr, clockType uint32, mhz *uint32) uint32
	deviceGetPstate     func(dev uintptr, pstate *uint32) uint32
	deviceGetTemp       func(dev uintptr, sensor uint32, temp *uint32) uint32
	deviceGetPcieGen    func(dev uintptr, gen *uint32) uint32
	deviceGetPcieWidth  func(dev uintptr, width *uint32) uint32
	deviceGetUUID       func(dev uintptr, buf *byte, length uint32) uint32
	deviceGetIndex      func(dev uintptr, idx *uint32) uint32
}

type nvmlDevice struct {
	handle uintptr
	id     string
	index  uint32
	hasIdx bool
}

var (
	nvmlOnce sync.Once
	nvmlLib  *nvmlAPI
	nvmlErr  error
)

func loadNVML() (*nvmlAPI, error) {
	nvmlOnce.Do(func() {
		candidates := []string{
			"libnvidia-ml.so.1",
			"/usr/lib64/libnvidia-ml.so.1",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/libnvidia-ml.so.1",
		}
		var handle uintptr
		var lastErr error
		for _, path := range candidates {
			h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil {
				handle = h
				break
			}
			lastErr = err
		}
		if handle == 0 {
			nvmlErr = fmt.Errorf("dlopen libnvidia-ml.so.1: %w", lastErr)
			return
		}

		api := &nvmlAPI{}
		bind := func(fn any, names ...string) error {
			for _, name := range names {
				sym, err := purego.Dlsym(handle, name)
				if err == nil && sym != 0 {
					purego.RegisterFunc(fn, sym)
					return nil
				}
			}
			return fmt.Errorf("missing NVML symbol %s", strings.Join(names, "/"))
		}
		for _, req := range []struct {
			fn    any
			names []string
		}{
			{&api.initV2, []string{"nvmlInit_v2", "nvmlInit"}},
			{&api.shutdown, []string{"nvmlShutdown"}},
			{&api.deviceGetCountV2, []string{"nvmlDeviceGetCount_v2", "nvmlDeviceGetCount"}},
			{&api.deviceGetHandleIdx, []string{"nvmlDeviceGetHandleByIndex_v2", "nvmlDeviceGetHandleByIndex"}},
			{&api.deviceGetHandleUUID, []string{"nvmlDeviceGetHandleByUUID"}},
			{&api.deviceGetUtil, []string{"nvmlDeviceGetUtilizationRates"}},
			{&api.deviceGetMemory, []string{"nvmlDeviceGetMemoryInfo"}},
			{&api.deviceGetPower, []string{"nvmlDeviceGetPowerUsage"}},
		} {
			if err := bind(req.fn, req.names...); err != nil {
				nvmlErr = err
				return
			}
		}
		// Optional telemetry symbols; older drivers or vGPU slices may omit individual queries.
		_ = bind(&api.deviceGetPcieThru, "nvmlDeviceGetPcieThroughput")
		_ = bind(&api.deviceGetClockInfo, "nvmlDeviceGetClockInfo")
		_ = bind(&api.deviceGetPstate, "nvmlDeviceGetPerformanceState")
		_ = bind(&api.deviceGetTemp, "nvmlDeviceGetTemperature")
		_ = bind(&api.deviceGetPcieGen, "nvmlDeviceGetCurrPcieLinkGeneration")
		_ = bind(&api.deviceGetPcieWidth, "nvmlDeviceGetCurrPcieLinkWidth")
		_ = bind(&api.deviceGetUUID, "nvmlDeviceGetUUID")
		_ = bind(&api.deviceGetIndex, "nvmlDeviceGetIndex")
		nvmlLib = api
	})
	return nvmlLib, nvmlErr
}

type nvmlSession struct {
	api               *nvmlAPI
	devices           []nvmlDevice
	pcieWarned        bool
	pcieEnabled       bool
	pcieSampled       bool
	pcieUnavailReason string
	closed            bool
}

func openNVMLPoller(gpuIDs []string) (gpuPoller, error) {
	api, err := loadNVML()
	if err != nil {
		return nil, err
	}
	if rc := api.initV2(); rc != nvmlSuccess {
		return nil, fmt.Errorf("nvmlInit_v2 failed with code %d", rc)
	}

	resolveMeta := func(dev uintptr, fallbackID string, fallbackIdx uint32, hasFallbackIdx bool) nvmlDevice {
		d := nvmlDevice{handle: dev, id: fallbackID, index: fallbackIdx, hasIdx: hasFallbackIdx}
		if api.deviceGetIndex != nil {
			var idx uint32
			if api.deviceGetIndex(dev, &idx) == nvmlSuccess {
				d.index, d.hasIdx = idx, true
			}
		}
		if d.id == "" && api.deviceGetUUID != nil {
			var buf [96]byte
			if api.deviceGetUUID(dev, &buf[0], uint32(len(buf))) == nvmlSuccess {
				if n := bytes.IndexByte(buf[:], 0); n >= 0 {
					d.id = string(buf[:n])
				} else {
					d.id = string(buf[:])
				}
			}
		}
		return d
	}

	var devices []nvmlDevice
	if len(gpuIDs) > 0 {
		for _, id := range gpuIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			var dev uintptr
			if idx, err := strconv.Atoi(id); err == nil && idx >= 0 {
				if api.deviceGetHandleIdx(uint32(idx), &dev) == nvmlSuccess && dev != 0 {
					devices = append(devices, resolveMeta(dev, "", uint32(idx), true))
				}
				continue
			}
			cstr, err := syscall.BytePtrFromString(id)
			if err != nil {
				continue
			}
			if api.deviceGetHandleUUID(cstr, &dev) == nvmlSuccess && dev != 0 {
				devices = append(devices, resolveMeta(dev, id, 0, false))
			}
		}
	}
	if len(devices) == 0 {
		var count uint32
		if rc := api.deviceGetCountV2(&count); rc != nvmlSuccess || count == 0 {
			api.shutdown()
			if rc != nvmlSuccess {
				return nil, fmt.Errorf("nvmlDeviceGetCount_v2 failed with code %d", rc)
			}
			return nil, errors.New("NVML reported zero NVIDIA GPUs")
		}
		for i := range count {
			var dev uintptr
			if api.deviceGetHandleIdx(i, &dev) == nvmlSuccess && dev != 0 {
				devices = append(devices, resolveMeta(dev, "", i, true))
			}
		}
	}
	if len(devices) == 0 {
		api.shutdown()
		return nil, errors.New("no matching NVML GPU handles resolved")
	}

	s := &nvmlSession{
		api:         api,
		devices:     devices,
		pcieEnabled: api.deviceGetPcieThru != nil,
	}
	if !s.pcieEnabled {
		s.pcieUnavailReason = "nvmlDeviceGetPcieThroughput symbol missing in libnvidia-ml.so.1"
	}
	return s, nil
}

func (s *nvmlSession) source() string { return "nvml" }

func (s *nvmlSession) pcieStatus() (source, unavailableReason string) {
	if s.pcieSampled {
		return "nvml", ""
	}
	if s.pcieUnavailReason != "" {
		return "none", s.pcieUnavailReason
	}
	if !s.pcieEnabled {
		return "none", "NVML PCIe throughput counter unavailable"
	}
	return "none", "NVML PCIe throughput returned no readings"
}

func (s *nvmlSession) poll() ([]gpuSampleRow, []string) {
	rows := make([]gpuSampleRow, 0, len(s.devices))
	var warnings []string
	var pcieErrCode uint32
	pciePermanentErr := s.pcieEnabled

	for _, dev := range s.devices {
		row := gpuSampleRow{
			deviceID:  dev.id,
			deviceIdx: dev.index,
			hasIdx:    dev.hasIdx,
		}
		var util nvmlUtilization
		if s.api.deviceGetUtil(dev.handle, &util) == nvmlSuccess {
			row.gpuUtil, row.hasGPUUtil = float64(util.gpu), true
			row.memUtil, row.hasMemUtil = float64(util.memory), true
		}
		var mem nvmlMemory
		if s.api.deviceGetMemory(dev.handle, &mem) == nvmlSuccess {
			row.vramBytes, row.hasVRAM = mem.used, true
		}
		var mw uint32
		if s.api.deviceGetPower(dev.handle, &mw) == nvmlSuccess {
			row.powerWatts, row.hasPower = float64(mw)/1000.0, true
		}
		if s.api.deviceGetClockInfo != nil {
			var smMHz uint32
			if s.api.deviceGetClockInfo(dev.handle, nvmlClockSM, &smMHz) == nvmlSuccess && smMHz > 0 {
				row.smClockMHz = smMHz
			} else if s.api.deviceGetClockInfo(dev.handle, nvmlClockGraphics, &smMHz) == nvmlSuccess && smMHz > 0 {
				row.smClockMHz = smMHz
			}
			var memMHz uint32
			if s.api.deviceGetClockInfo(dev.handle, nvmlClockMem, &memMHz) == nvmlSuccess && memMHz > 0 {
				row.memClockMHz = memMHz
			}
		}
		if s.api.deviceGetPstate != nil {
			var ps uint32
			if s.api.deviceGetPstate(dev.handle, &ps) == nvmlSuccess && ps <= 15 {
				row.pstate = fmt.Sprintf("P%d", ps)
			}
		}
		if s.api.deviceGetTemp != nil {
			var tc uint32
			if s.api.deviceGetTemp(dev.handle, nvmlTempGPU, &tc) == nvmlSuccess {
				row.tempC, row.hasTemp = float64(tc), true
			}
		}
		if s.api.deviceGetPcieGen != nil {
			var gen uint32
			if s.api.deviceGetPcieGen(dev.handle, &gen) == nvmlSuccess && gen > 0 {
				row.pcieGen = gen
			}
		}
		if s.api.deviceGetPcieWidth != nil {
			var width uint32
			if s.api.deviceGetPcieWidth(dev.handle, &width) == nvmlSuccess && width > 0 {
				row.pcieWidth = width
			}
		}
		if s.pcieEnabled {
			var txKB, rxKB uint32
			rcTx := s.api.deviceGetPcieThru(dev.handle, nvmlPcieUtilTxBytes, &txKB)
			rcRx := s.api.deviceGetPcieThru(dev.handle, nvmlPcieUtilRxBytes, &rxKB)
			if rcTx == nvmlSuccess {
				row.pcieTxMbps, row.hasPCIeTx = float64(txKB)/1024.0, true
				s.pcieSampled = true
				pciePermanentErr = false
			} else if pcieErrCode == 0 {
				pcieErrCode = rcTx
			}
			if rcRx == nvmlSuccess {
				row.pcieRxMbps, row.hasPCIeRx = float64(rxKB)/1024.0, true
				s.pcieSampled = true
				pciePermanentErr = false
			} else if pcieErrCode == 0 {
				pcieErrCode = rcRx
			}
			if rcTx != nvmlErrorNotSupported && rcRx != nvmlErrorNotSupported &&
				rcTx != nvmlErrorNoPermission && rcRx != nvmlErrorNoPermission {
				pciePermanentErr = false
			}
		}
		if row.hasGPUUtil || row.hasMemUtil || row.hasVRAM || row.hasPower || row.hasPCIeTx || row.hasPCIeRx {
			rows = append(rows, row)
		}
	}

	if s.pcieEnabled && pciePermanentErr {
		s.pcieEnabled = false
		switch pcieErrCode {
		case nvmlErrorNoPermission:
			s.pcieUnavailReason = "NVML_ERROR_NO_PERMISSION (insufficient permissions for NVML PCIe throughput counters)"
		default:
			s.pcieUnavailReason = "NVML_ERROR_NOT_SUPPORTED (GPU or driver does not expose PCIe throughput counters)"
		}
		if !s.pcieWarned {
			s.pcieWarned = true
			warnings = append(warnings, s.pcieUnavailReason)
		}
	} else if !s.pcieSampled && pcieErrCode != 0 && s.pcieUnavailReason == "" {
		s.pcieUnavailReason = fmt.Sprintf("nvmlDeviceGetPcieThroughput returned NVML error code %d", pcieErrCode)
	}
	return rows, warnings
}

func (s *nvmlSession) close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.api.shutdown()
}
