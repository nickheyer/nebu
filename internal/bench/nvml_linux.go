//go:build linux

package bench

import (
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
	nvmlPcieUtilTxBytes   uint32 = 0
	nvmlPcieUtilRxBytes   uint32 = 1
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
		// PCIe throughput is optional; older/vGPU libraries may omit or return NOT_SUPPORTED.
		_ = bind(&api.deviceGetPcieThru, "nvmlDeviceGetPcieThroughput")
		nvmlLib = api
	})
	return nvmlLib, nvmlErr
}

type nvmlSession struct {
	api         *nvmlAPI
	handles     []uintptr
	pcieWarned  bool
	pcieEnabled bool
	closed      bool
}

func openNVMLPoller(gpuIDs []string) (gpuPoller, error) {
	api, err := loadNVML()
	if err != nil {
		return nil, err
	}
	if rc := api.initV2(); rc != nvmlSuccess {
		return nil, fmt.Errorf("nvmlInit_v2 failed with code %d", rc)
	}

	var handles []uintptr
	if len(gpuIDs) > 0 {
		for _, id := range gpuIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			var dev uintptr
			if idx, err := strconv.Atoi(id); err == nil && idx >= 0 {
				if api.deviceGetHandleIdx(uint32(idx), &dev) == nvmlSuccess && dev != 0 {
					handles = append(handles, dev)
				}
				continue
			}
			cstr, err := syscall.BytePtrFromString(id)
			if err != nil {
				continue
			}
			if api.deviceGetHandleUUID(cstr, &dev) == nvmlSuccess && dev != 0 {
				handles = append(handles, dev)
			}
		}
	}
	if len(handles) == 0 {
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
				handles = append(handles, dev)
			}
		}
	}
	if len(handles) == 0 {
		api.shutdown()
		return nil, errors.New("no matching NVML GPU handles resolved")
	}

	return &nvmlSession{
		api:         api,
		handles:     handles,
		pcieEnabled: api.deviceGetPcieThru != nil,
	}, nil
}

func (s *nvmlSession) poll() ([]gpuSampleRow, []string) {
	rows := make([]gpuSampleRow, 0, len(s.handles))
	var warnings []string
	pcieUnsupported := s.pcieEnabled

	for _, dev := range s.handles {
		var row gpuSampleRow
		var util nvmlUtilization
		if s.api.deviceGetUtil(dev, &util) == nvmlSuccess {
			row.gpuUtil, row.hasGPUUtil = float64(util.gpu), true
			row.memUtil, row.hasMemUtil = float64(util.memory), true
		}
		var mem nvmlMemory
		if s.api.deviceGetMemory(dev, &mem) == nvmlSuccess {
			row.vramBytes, row.hasVRAM = mem.used, true
		}
		var mw uint32
		if s.api.deviceGetPower(dev, &mw) == nvmlSuccess {
			row.powerWatts, row.hasPower = float64(mw)/1000.0, true
		}
		if s.pcieEnabled {
			var txKB, rxKB uint32
			rcTx := s.api.deviceGetPcieThru(dev, nvmlPcieUtilTxBytes, &txKB)
			rcRx := s.api.deviceGetPcieThru(dev, nvmlPcieUtilRxBytes, &rxKB)
			if rcTx == nvmlSuccess {
				row.pcieTxMbps, row.hasPCIeTx = float64(txKB)/1024.0, true
				pcieUnsupported = false
			}
			if rcRx == nvmlSuccess {
				row.pcieRxMbps, row.hasPCIeRx = float64(rxKB)/1024.0, true
				pcieUnsupported = false
			}
			if rcTx != nvmlErrorNotSupported && rcRx != nvmlErrorNotSupported {
				pcieUnsupported = false
			}
		}
		if row.hasGPUUtil || row.hasMemUtil || row.hasVRAM || row.hasPower || row.hasPCIeTx || row.hasPCIeRx {
			rows = append(rows, row)
		}
	}

	if s.pcieEnabled && pcieUnsupported {
		s.pcieEnabled = false
		if !s.pcieWarned {
			s.pcieWarned = true
			warnings = append(warnings, "NVML PCIe throughput counter is not supported on this GPU")
		}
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
