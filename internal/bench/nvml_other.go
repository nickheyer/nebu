//go:build !linux

package bench

import "errors"

func openNVMLPoller([]string) (gpuPoller, error) {
	return nil, errors.New("NVML direct polling is unavailable on this platform")
}
