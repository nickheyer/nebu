//go:build linux

package probes

import (
	"bytes"
	"encoding/hex"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"

	"github.com/lotekrelay/nebu/pkg/affinity"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	cudaSuccess                       uint32 = 0
	cudaDeviceAttrMultiprocessorCount int32  = 16
)

type cudaDriverBindings struct {
	ready          bool
	cuInit         func(uint32) uint32
	deviceCount    func(*int32) uint32
	deviceGet      func(*int32, int32) uint32
	deviceAttr     func(*int32, int32, int32) uint32
	deviceUUID     func(*[16]byte, int32) uint32
	devicePCIBusID func(*byte, int32, int32) uint32
}

type nvmlCoreBindings struct {
	ready       bool
	initV2      func() uint32
	shutdown    func() uint32
	byUUID      func(*byte, *uintptr) uint32
	numGPUCores func(uintptr, *uint32) uint32
}

type nvidiaSMInfo struct {
	uuid     string
	pciBusID string
	smCount  int
}

var (
	cudaDriverOnce sync.Once
	cudaDriverLib  cudaDriverBindings

	nvmlCoreOnce sync.Once
	nvmlCoreLib  nvmlCoreBindings
)

// attachNvidiaSMCounts populates sm_count on probed NVIDIA GPU devices using the CUDA
// driver API (without creating a CUDA context), falling back to NVML core counts.
func attachNvidiaSMCounts(devices []*v1.Device) {
	if !needsSMCount(devices) {
		return
	}
	if infos := probeCUDAInfo(); len(infos) > 0 {
		applyNvidiaSMCounts(devices, infos)
	}
	if !needsSMCount(devices) {
		return
	}
	attachNVMLFallbackSMCounts(devices)
}

func needsSMCount(devices []*v1.Device) bool {
	for _, d := range devices {
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU && d.GetVendor() == "nvidia" && strings.TrimSpace(d.GetFacts()["sm_count"]) == "" {
			return true
		}
	}
	return false
}

func loadCUDADriverBindings() *cudaDriverBindings {
	cudaDriverOnce.Do(func() {
		candidates := []string{
			"libcuda.so.1",
			"/usr/lib64/libcuda.so.1",
			"/usr/lib/x86_64-linux-gnu/libcuda.so.1",
			"/usr/lib/aarch64-linux-gnu/libcuda.so.1",
			"/usr/lib/libcuda.so.1",
		}
		var handle uintptr
		for _, path := range candidates {
			h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil {
				handle = h
				break
			}
		}
		if handle == 0 {
			return
		}
		bind := func(fn any, names ...string) bool {
			for _, name := range names {
				if sym, err := purego.Dlsym(handle, name); err == nil && sym != 0 {
					purego.RegisterFunc(fn, sym)
					return true
				}
			}
			return false
		}
		if !bind(&cudaDriverLib.cuInit, "cuInit") ||
			!bind(&cudaDriverLib.deviceCount, "cuDeviceGetCount") ||
			!bind(&cudaDriverLib.deviceGet, "cuDeviceGet") ||
			!bind(&cudaDriverLib.deviceAttr, "cuDeviceGetAttribute") {
			return
		}
		hasUUID := bind(&cudaDriverLib.deviceUUID, "cuDeviceGetUuid_v2", "cuDeviceGetUuid")
		hasBus := bind(&cudaDriverLib.devicePCIBusID, "cuDeviceGetPCIBusId")
		if !hasUUID && !hasBus {
			return
		}
		cudaDriverLib.ready = true
	})
	return &cudaDriverLib
}

func probeCUDAInfo() []nvidiaSMInfo {
	lib := loadCUDADriverBindings()
	if !lib.ready {
		return nil
	}
	if lib.cuInit(0) != cudaSuccess {
		return nil
	}
	var count int32
	if lib.deviceCount(&count) != cudaSuccess || count <= 0 {
		return nil
	}
	out := make([]nvidiaSMInfo, 0, count)
	for i := range count {
		var dev int32
		if lib.deviceGet(&dev, i) != cudaSuccess {
			continue
		}
		var mpCount int32
		if lib.deviceAttr(&mpCount, cudaDeviceAttrMultiprocessorCount, dev) != cudaSuccess || mpCount <= 0 {
			continue
		}
		info := nvidiaSMInfo{smCount: int(mpCount)}
		if lib.deviceUUID != nil {
			var raw [16]byte
			if lib.deviceUUID(&raw, dev) == cudaSuccess {
				info.uuid = formatCUDAUUID(raw)
			}
		}
		if lib.devicePCIBusID != nil {
			var buf [64]byte
			if lib.devicePCIBusID(&buf[0], int32(len(buf)), dev) == cudaSuccess {
				if n := bytes.IndexByte(buf[:], 0); n > 0 {
					info.pciBusID = affinity.NormalizePCIBusID(string(buf[:n]))
				}
			}
		}
		if info.uuid != "" || info.pciBusID != "" {
			out = append(out, info)
		}
	}
	return out
}

func loadNVMLCoreBindings() *nvmlCoreBindings {
	nvmlCoreOnce.Do(func() {
		candidates := []string{
			"libnvidia-ml.so.1",
			"/usr/lib64/libnvidia-ml.so.1",
			"/usr/lib/x86_64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/aarch64-linux-gnu/libnvidia-ml.so.1",
			"/usr/lib/libnvidia-ml.so.1",
		}
		var handle uintptr
		for _, path := range candidates {
			h, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
			if err == nil {
				handle = h
				break
			}
		}
		if handle == 0 {
			return
		}
		bind := func(fn any, names ...string) bool {
			for _, name := range names {
				if sym, err := purego.Dlsym(handle, name); err == nil && sym != 0 {
					purego.RegisterFunc(fn, sym)
					return true
				}
			}
			return false
		}
		if !bind(&nvmlCoreLib.initV2, "nvmlInit_v2", "nvmlInit") ||
			!bind(&nvmlCoreLib.shutdown, "nvmlShutdown") ||
			!bind(&nvmlCoreLib.byUUID, "nvmlDeviceGetHandleByUUID") ||
			!bind(&nvmlCoreLib.numGPUCores, "nvmlDeviceGetNumGpuCores") {
			return
		}
		nvmlCoreLib.ready = true
	})
	return &nvmlCoreLib
}

func attachNVMLFallbackSMCounts(devices []*v1.Device) {
	lib := loadNVMLCoreBindings()
	if !lib.ready {
		return
	}
	if lib.initV2() != 0 {
		return
	}
	defer lib.shutdown()

	for _, d := range devices {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU || d.GetVendor() != "nvidia" {
			continue
		}
		if strings.TrimSpace(d.GetFacts()["sm_count"]) != "" || d.GetId() == "" {
			continue
		}
		cstr, err := syscall.BytePtrFromString(d.GetId())
		if err != nil {
			continue
		}
		var handle uintptr
		if lib.byUUID(cstr, &handle) != 0 || handle == 0 {
			continue
		}
		var cores uint32
		if lib.numGPUCores(handle, &cores) != 0 || cores == 0 {
			continue
		}
		if sm := smCountFromCores(int(cores), d.GetFacts()["compute_capability"]); sm > 0 {
			if d.Facts == nil {
				d.Facts = map[string]string{}
			}
			d.Facts["sm_count"] = strconv.Itoa(sm)
		}
	}
}

func formatCUDAUUID(raw [16]byte) string {
	h := hex.EncodeToString(raw[:])
	return "GPU-" + h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func applyNvidiaSMCounts(devices []*v1.Device, infos []nvidiaSMInfo) {
	byUUID := make(map[string]int, len(infos))
	byBus := make(map[string]int, len(infos))
	for _, info := range infos {
		if info.smCount <= 0 {
			continue
		}
		if info.uuid != "" {
			byUUID[strings.ToLower(info.uuid)] = info.smCount
		}
		if info.pciBusID != "" {
			byBus[affinity.NormalizePCIBusID(info.pciBusID)] = info.smCount
		}
	}
	for _, d := range devices {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU || d.GetVendor() != "nvidia" {
			continue
		}
		if strings.TrimSpace(d.GetFacts()["sm_count"]) != "" {
			continue
		}
		sm := byUUID[strings.ToLower(strings.TrimSpace(d.GetId()))]
		if sm == 0 {
			sm = byBus[affinity.NormalizePCIBusID(d.GetFacts()["pci_bus_id"])]
		}
		if sm > 0 {
			if d.Facts == nil {
				d.Facts = map[string]string{}
			}
			d.Facts["sm_count"] = strconv.Itoa(sm)
		}
	}
}

// smCountFromCores derives SM count from NVML total CUDA cores for architectures with
// a known fixed FP32 core-per-SM ratio, returning 0 when unknown or non-divisible.
func smCountFromCores(cores int, computeCap string) int {
	if cores <= 0 {
		return 0
	}
	var perSM int
	switch strings.TrimSpace(computeCap) {
	case "7.0", "7.2", "7.5", "8.0":
		perSM = 64
	case "8.6", "8.7", "8.9", "9.0", "10.0", "10.1", "10.3", "12.0", "12.1":
		perSM = 128
	default:
		return 0
	}
	if cores%perSM != 0 {
		return 0
	}
	return cores / perSM
}
