//go:build !linux

package probes

import v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"

func attachNvidiaSMCounts([]*v1.Device) {}
