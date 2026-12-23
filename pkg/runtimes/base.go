package runtimes

import (
	"context"
	"fmt"
	"maps"
	"time"

	"github.com/lotekrelay/nebu/pkg/datalayer/scrape"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
)

// BaseRuntime provides default implementations for optional and single-rank Runtime methods.
// Concrete runtimes embed BaseRuntime and override only the capabilities they actually support.
type BaseRuntime struct{}

func (BaseRuntime) Remote() bool                                       { return false }
func (BaseRuntime) Requirements() []string                             { return nil }
func (BaseRuntime) Unmet(*v1.HostProfile) []string                     { return nil }
func (BaseRuntime) Params() []*v1.Param                                { return nil }
func (BaseRuntime) Prepares(string) bool                               { return false }
func (BaseRuntime) Prepare(Launch) (*Command, error)                   { return nil, nil }
func (BaseRuntime) PrepareTimeout() time.Duration                      { return 0 }
func (BaseRuntime) StopGrace() time.Duration                           { return DefaultStopGrace }
func (BaseRuntime) Probes() []Probe                                    { return nil }
func (BaseRuntime) Measure([]string) []*v1.Measurement                 { return nil }
func (BaseRuntime) Triage() []triage.Set                               { return nil }
func (BaseRuntime) Shapes(*v1.Install) []v1.Shape                      { return []v1.Shape{v1.Shape_SHAPE_SOLO} }
func (BaseRuntime) Transport([]string) string                          { return "" }
func (BaseRuntime) Metrics() *v1.MetricNames                           { return &v1.MetricNames{HealthPath: "/health"} }
func (BaseRuntime) MetricsPort(_ map[string]string, port int) int      { return port }
func (BaseRuntime) AppProtocol(map[string]string) v1.AppProtocol       { return v1.AppProtocol_APP_PROTOCOL_HTTP }
func (BaseRuntime) GRPCPort(map[string]string, int) int                { return 0 }
func (BaseRuntime) PortSpan(Launch) int                                { return 1 }
func (BaseRuntime) Ranks(map[string]string) int                        { return 1 }
func (BaseRuntime) ExpertParallel(map[string]string) int               { return 1 }
func (BaseRuntime) Capacity(map[string]string) uint32                  { return 0 }
func (BaseRuntime) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }
func (BaseRuntime) Adapters(string, map[string]string) AdapterClient   { return nil }
func (BaseRuntime) Sleeper(string, map[string]string) SleepClient      { return nil }

func (BaseRuntime) Roles(shape v1.Shape) []Role {
	if shape == v1.Shape_SHAPE_SOLO {
		return soloRoles()
	}
	return nil
}

// CapabilityProber is implemented by runtimes that probe live HTTP endpoints after startup
// to populate dynamic capabilities (such as diffusion modes/defaults or speech voices/schema)
// directly onto the persisted RuntimeInventory.
type CapabilityProber interface {
	ProbeCapabilities(ctx context.Context, endpoint string, inv *v1.RuntimeInventory) error
}

// Validates a seat launch and delegates to r.Launch, exposing the address on replica seats.
func seatLaunch(r Runtime, in Launch, exposeReplicas bool) (*Command, error) {
	if in.Seat == nil {
		return nil, fmt.Errorf("%w: a seat launch needs a seat block", ErrParam)
	}
	if _, err := RoleOf(r, in.Seat); err != nil {
		return nil, err
	}
	if exposeReplicas && in.Seat.GetShape() == v1.Shape_SHAPE_REPLICAS {
		return r.Launch(exposedLaunch(in))
	}
	return r.Launch(in)
}

// Builds a v1.MetricNames from the single-source-of-truth scrape.Capabilities table.
func metricNamesOf(runtimeID string) *v1.MetricNames {
	c, ok := scrape.Capabilities(runtimeID)
	if !ok {
		return &v1.MetricNames{HealthPath: "/health"}
	}
	return &v1.MetricNames{
		QueuedRequests:       c.QueuedRequests,
		QueuedRequestsMatch:  maps.Clone(c.QueuedRequestsMatch),
		RunningRequests:      c.RunningRequests,
		RunningRequestsMatch: maps.Clone(c.RunningRequestsMatch),
		KvCacheUtilization:   c.KVCacheUtilization,
		KvCacheUtilizationMatch: maps.Clone(c.KVCacheUtilizationMatch),
		CacheConfigInfo:      c.CacheConfigInfo,
		BlockSizeLabel:       c.BlockSizeLabel,
		NumBlocksLabel:       c.NumBlocksLabel,
		BlockSize:            c.BlockSize,
		BlockSizeMatch:       maps.Clone(c.BlockSizeMatch),
		NumBlocks:            c.NumBlocks,
		NumBlocksMatch:       maps.Clone(c.NumBlocksMatch),
		LoraInfo:             c.LoRAInfo,
		MaxLoraLabel:         c.MaxLoRALabel,
		RunningAdaptersLabel: c.RunningAdaptersLabel,
		WaitingAdaptersLabel: c.WaitingAdaptersLabel,
		AdaptersPath:         c.AdaptersPath,
		AdaptersFormat:       c.AdaptersFormat,
		MaxLoraPath:          c.MaxLoRAPath,
		MaxLoraField:         c.MaxLoRAField,
		StaticCache:          c.StaticCache,
		ReplicaLabel:         c.ReplicaLabel,
		WorkCounter:          c.WorkCounter,
		MetricsPath:          c.Path,
		HealthPath:           c.HealthPath,
		SlotsPath:            c.SlotsPath,
	}
}
