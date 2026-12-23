package estimate

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

// Placeholder for parameters resolved by the planner.
const Auto = "auto"

// Resolved parameters: int64, float64, bool, string, or Auto.
type Params map[string]any

// Integer value, zero if absent or auto.
func (p Params) Int(name string) int64 {
	switch v := p[name].(type) {
	case int64:
		return v
	case float64:
		return int64(v)
	}
	return 0
}

// Numeric value, zero if absent or auto.
func (p Params) Float(name string) float64 {
	switch v := p[name].(type) {
	case int64:
		return float64(v)
	case float64:
		return v
	}
	return 0
}

// String value, empty if absent.
func (p Params) Str(name string) string {
	if v, ok := p[name].(string); ok {
		return v
	}
	return ""
}

// Boolean value, false if absent.
func (p Params) Bool(name string) bool {
	v, _ := p[name].(bool)
	return v
}

// Reports whether a parameter needs resolution.
func (p Params) IsAuto(name string) bool {
	return p[name] == Auto
}

func (p Params) Clone() Params {
	out := make(Params, len(p)+1)
	for k, v := range p {
		out[k] = v
	}
	return out
}

// Inputs to policy rules, including parameters resolved so far.
type Scope struct {
	Descriptor *v1.Descriptor
	Model      formats.Params
	Host       *v1.HostProfile
	Params     Params
	// Cache elements per context token for this run, summed over the descriptor's layers
	CachePerToken float64
	// Cache elements per context token on each layer of the model, by layer index
	CacheLayers []float64
	// Other stored models available as companions.
	Companions []*v1.StoredModel
	// Source repository, preferred when selecting companions.
	Repo string
	// The draft model loaded beside the target, with its attention family, nil when none
	Draft       *v1.Descriptor
	DraftFamily archs.Arch
	// Part of a run whose files the policy already counted, a seat's share or a draft on its node
	Part bool
	// Whether the plan holds sizes from the runtime's own sizing tool
	Projected bool
	// Learned or projected factor on the policy's cache, zero or one when unscaled
	CacheRatio float64
	// Plan being evaluated when computing warnings, nil before planning completes.
	Plan *v1.MemoryPlan
	// Whether pool capacities use currently free memory rather than total memory.
	Free bool
}

// Placement rule for one tensor group kind
type GroupRule struct {
	Kind v1.TensorGroupKind
	Pool v1.PoolKind
	// Parameter counting groups on device. Empty pins the kind to its pool.
	Param string
	// Whether the parameter counts groups on host instead.
	ParamCountsHost bool
	// Whether a host-counting parameter specifies a layer-index cutoff instead of a group count.
	ParamIndexesLayer bool
	// Higher values offload first.
	SpillPriority uint32
	// Kind whose device count limits this kind, such as layers limiting experts.
	Requires v1.TensorGroupKind
	// Whether one group of the kind loads under the params, nil for unconditional loading
	Loaded func(s *Scope, g *v1.TensorGroup) bool
	// Dynamic target pool overriding Pool when non-nil and not POOL_KIND_UNSPECIFIED.
	PoolOf func(s *Scope, g *v1.TensorGroup) v1.PoolKind
}

// Per shape cost facts a runtime declares, what the formation planner prices links with
type ShapeFacts struct {
	// Whether a chain passes activations rank to rank in a ring, or the head carries every crossing in a star
	Ring bool
	// Bytes per hidden unit an activation moves across a link, 4 for float32 and 2 for half precision
	ActivationBytes float64
	// Prompt chunks a chain keeps in flight, dividing the boundary term of prefill
	ChunksInFlight float64
	// Whether relay streams the cache layer by layer while later layers compute
	RelayOverlap bool
	// Whether a relay moves the cache over the RDMA device when the link has one, taking the aggregate bandwidth
	RelayRDMA bool
	// Whether relay writes the cache to disk on one seat and reads it on the other
	RelayDisk bool
	// Reductions per layer per token in lockstep
	ReductionsPerLayer float64
	// Whether a chain's transport takes a link's aggregate bandwidth, as a collective over many connections or
	// the RDMA device does, or one stream, as one TCP connection per stage does
	ChainAggregate bool
	// Whether a chain head keeps the request's speculative settings: a draft beside the head composes with the
	// chain when true, and the settings are off in chain when the runtime does not compose them with pipeline parallel
	ChainSpeculative bool
	// The relay handoff the gateway drives between the prefill and decode seats, one of the Handoff constants
	Handoff string
	// Tokens a draft round proposes when no param sets them, the runtime's own default
	DraftTokens float64
}

// Relay handoffs a runtime declares: vLLM's NIXL connector parameters, SGLang's bootstrap room,
// and llama.cpp's saved slot file
const (
	HandoffNIXL            = "nixl"
	HandoffSGLangBootstrap = "sglang-bootstrap"
	HandoffLlamaSlot       = "llamacpp-slot"
)

// Memory planning rules of one runtime
type Policy struct {
	// Cost facts per shape, nil for a runtime that runs solo only
	Shapes *ShapeFacts
	Groups []GroupRule
	// Cache bytes at the resolved context length.
	CacheBytes func(s *Scope) uint64
	// Memory overhead excluding weights and cache.
	OverheadBytes func(s *Scope) uint64
	// Compute buffer bytes included in OverheadBytes, such as runtime graph scratch buffers.
	ComputeBytes func(s *Scope) uint64
	// Memory requests take while they run, over what the launch holds once it is loaded: planned with the overhead,
	// and no part of what a measurement taken at readiness teaches. Nil when a launch holds all it will at readiness
	ServingBytes func(s *Scope) uint64
	// Share of every pool kept free
	Margin float64
	// Context length parameter, empty if not resolved by the planner.
	ContextParam string
	// Allowed context increments.
	ContextMin, ContextStep int64
	// Smallest auto context under the resolved params, replacing ContextMin when it answers above zero
	ContextFloor func(s *Scope) int64
	// Maximum trained context length, zero if unknown.
	ContextMax func(s *Scope) int64
	// Sequences the context splits over, scaling its bounds and step, nil for one
	ContextScale func(s *Scope) int64
	// Whether the runtime cuts an unset context to fit memory, one that does not running the trained length
	ContextFits func(s *Scope) bool
	// Params the runtime picks when unset and always logs, each read back from its log once it runs
	Deferred map[string]func(lines []string) (string, bool)
	// Params the runtime picks when unset and logs only at some verbosity, each read back when its log states it
	Stated map[string]func(lines []string) (string, bool)
	// Cache a group outside the layers keeps beside its weights, such as a draft context's
	GroupCache func(s *Scope, g *v1.TensorGroup) (uint64, error)
	// Whether the resolved params keep the layers' cache in host memory wherever the layers sit, nil when it always follows them
	CacheOnHost func(s *Scope) bool
	// Device count parameter. Limits capacity to the largest selected pools. Empty uses all devices.
	DevicesParam string
	// Data parallel rank count parameter, each rank taking DevicesParam devices of its own, one rank when empty
	RanksParam string
	// Whether the ranks split a group between them instead of each rank holding it whole
	RankSplit func(s *Scope, g *v1.TensorGroup) bool
	// Context and batch dimensions for cache sizing.
	Shape func(p Params) archs.Run
	// Resolves auto parameters before context sizing. May extend the descriptor with companion groups.
	Solve func(s *Scope)
	// What the plan could not account for under resolved values
	Warning func(s *Scope) string
	// The span each param's slider draws under resolved values, which limits no value
	States func(s *Scope) []*v1.ParamState
	// Params that take no value under the values set, each with why, as the ones the runtime decides itself
	Locks func(s *Scope) map[string]string
	// Host memory the run fills as it serves, given the host bytes its plan leaves
	HostReserve func(params Params, plan *v1.MemoryPlan, room uint64) uint64
	// Required companion slots left unresolved. Nil when the runtime has no companion files.
	Missing func(s *Scope) []Missing
	// Optional recurrent state size (for example SSM or GDP state) recorded on the plan.
	RecurrentBytes func(s *Scope) uint64
	// Optional post-placement hook that populates analytical plan fields before warnings run.
	Analyze func(s *Scope, plan *v1.MemoryPlan)
}

// Unfilled required companion slot.
type Missing struct {
	// Runtime file parameter.
	Param string
	// Blueprint slot ID.
	Slot string
}

// Planning inputs.
type Input struct {
	Descriptor *v1.Descriptor
	Family     archs.Arch
	Host       *v1.HostProfile
	Params     Params
	// Requested holds explicitly requested non-empty, non-auto parameter overrides.
	Requested     map[string]string
	Free          bool
	OverheadDelta float64
	// Learned factor on the policy's cache, zero or one leaving it as the policy sizes it
	CacheRatio float64
	// Whether OverheadDelta and CacheRatio are what the runtime's own tool sizes for this launch
	// against the policy's formulas, instead of what past runs taught. The factor then scales the
	// layers' cache alone, a cache beside them staying as the policy sizes it
	Projected bool
	// Cache bytes per token of context from the runtime's own tool, used when the policy's
	// formula cannot size the model from its header alone
	ProjectedCachePerToken float64
	// Compute buffer bytes reported by the runtime's sizing tool when Projected is true.
	ProjectedCompute uint64
	// Allowed memory placement: shared, device only, or host only.
	Placement v1.Placement
	// Other stored models available as companions.
	Companions []*v1.StoredModel
	// Source repository, preferred when selecting companions.
	Repo string
	// The draft model loaded beside the target, with its attention family, nil when none
	Draft       *v1.Descriptor
	DraftFamily archs.Arch
	// Part of a run whose files the policy already counted, a seat's share or a draft on its node
	Part bool
	// Sizes an unset context to the largest that fits, what a host can reach, instead of what the runtime picks
	Reach bool
}

// Reports header fields required for memory planning.
type MissingError struct {
	Names []string
}

func (e *MissingError) Error() string {
	return fmt.Sprintf("the header gives no %s", joinOr(e.Names))
}

func joinOr(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	out := ""
	for i, n := range names {
		switch {
		case i == 0:
			out = n
		case i == len(names)-1:
			out += " or " + n
		default:
			out += ", " + n
		}
	}
	return out
}

func (p *Policy) scope(in Input, params Params) *Scope {
	return &Scope{Descriptor: in.Descriptor, Model: formats.ParamsOf(in.Descriptor.GetParams()), Host: in.Host, Params: params, Companions: in.Companions, Repo: in.Repo, Draft: in.Draft, DraftFamily: in.DraftFamily, Part: in.Part, Projected: in.Projected, CacheRatio: in.CacheRatio, Free: in.Free}
}

// Plans placement at the values the runtime will pick for unset params, the context it fits or the trained length
func (p *Policy) Plan(in Input) (*v1.MemoryPlan, error) {
	s := p.scope(in, in.Params.Clone())
	if p.Solve != nil {
		p.Solve(s)
	}
	if p.ContextParam != "" && s.Params.IsAuto(p.ContextParam) {
		if in.Reach || p.ContextFits != nil && p.ContextFits(s) {
			return p.solveContext(in, s)
		}
		_, trained, _ := p.ContextBounds(s)
		s.Params[p.ContextParam] = trained
	}
	return p.plan(in, s)
}

// Finds the largest context keeping the floor context's verdict and every weight it put on the device
func (p *Policy) solveContext(in Input, s *Scope) (*v1.MemoryPlan, error) {
	lo, hi, step := p.ContextBounds(s)
	at := func(n int64) (*v1.MemoryPlan, error) {
		ps := s.Params.Clone()
		ps[p.ContextParam] = n
		return p.plan(in, &Scope{Descriptor: s.Descriptor, Model: s.Model, Host: s.Host, Params: ps, Companions: s.Companions, Repo: s.Repo, Draft: s.Draft, DraftFamily: s.DraftFamily, Part: s.Part, Projected: s.Projected, CacheRatio: s.CacheRatio, Free: in.Free})
	}
	floor, err := at(lo)
	if err != nil || floor.GetVerdict() == v1.FitVerdict_FIT_VERDICT_NO {
		return floor, err
	}
	keeps := func(plan *v1.MemoryPlan) bool {
		return plan.GetVerdict() <= floor.GetVerdict() && holdsDevice(plan, floor)
	}
	best := floor
	steps := (hi - lo) / step
	l, r := int64(0), steps
	for l < r {
		mid := (l + r + 1) / 2
		plan, err := at(lo + mid*step)
		if err != nil {
			return nil, err
		}
		if keeps(plan) {
			best, l = plan, mid
		} else {
			r = mid - 1
		}
	}
	// Also try the ceiling when it falls between increments.
	if l == steps && lo+steps*step < hi {
		if plan, err := at(hi); err == nil && keeps(plan) {
			best = plan
		}
	}
	return best, nil
}

// Whether a plan keeps on the device at least the weights of every kind the base plan put there
func holdsDevice(plan, base *v1.MemoryPlan) bool {
	device := text.Enum(v1.PoolKind_POOL_KIND_DEVICE)
	on := func(p *v1.MemoryPlan, kind v1.TensorGroupKind) uint64 {
		var total uint64
		for _, pl := range p.GetPlacements() {
			if pl.GetPoolId() == device && pl.GetKind() == kind {
				total += pl.GetBytes()
			}
		}
		return total
	}
	for _, pl := range base.GetPlacements() {
		if pl.GetPoolId() == device && on(plan, pl.GetKind()) < pl.GetBytes() {
			return false
		}
	}
	return true
}

// Smallest, largest, and step of an auto context, scaled by the sequences and never past the trained length
func (p *Policy) ContextBounds(s *Scope) (lo, hi, step int64) {
	scale := int64(1)
	if p.ContextScale != nil {
		scale = max(p.ContextScale(s), 1)
	}
	step = max(p.ContextStep, 1) * scale
	floor := p.ContextMin
	if p.ContextFloor != nil {
		if f := p.ContextFloor(s); f > 0 {
			floor = f
		}
	}
	lo = floor * scale
	if lo <= 0 {
		lo = step
	}
	hi = lo
	if p.ContextMax != nil {
		if trained := p.ContextMax(s) * scale; trained > 0 {
			hi = trained
		}
	}
	lo = min(lo, hi)
	return lo, hi, step
}

// What the plan could not account for under resolved values
func (p *Policy) PlanWarning(in Input, plan *v1.MemoryPlan) string {
	if p.Warning == nil {
		return ""
	}
	s := p.solvedScope(in, plan)
	if plan != nil {
		s.Plan = plan
		s.Projected = plan.GetProjected()
		s.CacheRatio = plan.GetCacheRatio()
	}
	return p.Warning(s)
}

// The span each param's slider draws under resolved values, which limits no value, and why a
// param takes no value under the values set
func (p *Policy) ParamStates(in Input, plan *v1.MemoryPlan) []*v1.ParamState {
	var out []*v1.ParamState
	if p.States != nil {
		out = p.States(p.solvedScope(in, plan))
	}
	if p.Locks == nil {
		return out
	}
	locks := p.Locks(p.scope(in, in.Params.Clone()))
	names := make([]string, 0, len(locks))
	for name := range locks {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		i := slices.IndexFunc(out, func(st *v1.ParamState) bool { return st.GetName() == name })
		if i < 0 {
			out = append(out, &v1.ParamState{Name: name})
			i = len(out) - 1
		}
		out[i].Locked = locks[name]
	}
	return out
}

// Returns companion slots left unresolved by the plan.
func (p *Policy) MissingParts(in Input, plan *v1.MemoryPlan) []Missing {
	if p.Missing == nil {
		return nil
	}
	return p.Missing(p.solvedScope(in, plan))
}

// The layers' cache and the overhead the policy's formulas give at a plan's resolved values with
// some of them replaced, before any learned or projected correction
func (p *Policy) Sized(in Input, plan *v1.MemoryPlan, replace Params) (cache, overhead uint64, err error) {
	s := p.solvedScope(in, plan)
	for k, v := range replace {
		s.Params[k] = v
	}
	if p.OverheadBytes != nil {
		overhead = p.OverheadBytes(s)
	}
	if p.CacheBytes != nil {
		if err = p.perToken(in, s); err != nil {
			return 0, overhead, err
		}
		cache = p.CacheBytes(s)
	}
	return cache, overhead, nil
}

// SizedCompute returns the compute buffer bytes computed by the policy's formula at a plan's
// resolved values with replace overlaid.
func (p *Policy) SizedCompute(in Input, plan *v1.MemoryPlan, replace Params) uint64 {
	if p.ComputeBytes == nil {
		return 0
	}
	s := p.solvedScope(in, plan)
	for k, v := range replace {
		s.Params[k] = v
	}
	return p.ComputeBytes(s)
}

// Builds the scope with resolved parameter values.
func (p *Policy) solvedScope(in Input, plan *v1.MemoryPlan) *Scope {
	return p.scope(in, Resolved(in, plan))
}

// The params of a plan's input with every value the plan resolved in place of the one it was given
func Resolved(in Input, plan *v1.MemoryPlan) Params {
	params := in.Params.Clone()
	for k, v := range plan.GetParams() {
		params[k] = parsed(v)
	}
	return params
}

// Converts a resolved value to its original parameter type.
func parsed(v string) any {
	switch v {
	case Auto:
		return Auto
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		return f
	}
	return v
}

// Calculates cache elements per token for the run shape.
func (p *Policy) perToken(in Input, s *Scope) error {
	if in.Family == nil {
		return &MissingError{Names: []string{"an attention family"}}
	}
	var run archs.Run
	if p.Shape != nil {
		run = p.Shape(s.Params)
	}
	layers, err := in.Family.CacheLayers(s.Model, run)
	if err != nil {
		var needs *archs.Needs
		if errors.As(err, &needs) {
			return &MissingError{Names: needs.Names}
		}
		return err
	}
	s.CacheLayers = layers
	// The descriptor's layers name their index, so a range of a model carries the cache of its
	// own layers; a header indexing no layer carries the whole model's
	var total float64
	indexed := false
	for _, g := range s.Descriptor.GetGroups() {
		if g.GetKind() != v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER || g.GetLayer() < 0 {
			continue
		}
		if int(g.GetLayer()) >= len(layers) {
			continue
		}
		indexed = true
		total += layers[g.GetLayer()]
	}
	if !indexed {
		for _, l := range layers {
			total += l
		}
	}
	s.CachePerToken = total
	return nil
}

// Tensor group weights and associated cache for placement.
type item struct {
	kind    v1.TensorGroupKind
	layer   int32
	weights uint64
	cache   uint64
}

func (it item) bytes() uint64 { return it.weights + it.cache }

type bucket struct {
	rule         GroupRule
	items        []item
	prefix       []uint64
	kinds        map[v1.TensorGroupKind][]int
	fixed        int
	rawFixed     string
	count        int
	expertLayers []int32
}

type solver struct {
	buckets  []*bucket
	byKind   map[v1.TensorGroupKind]*bucket
	free     bool
	overhead uint64
	// Allowed memory placement: shared, device only, or host only.
	placement v1.Placement
	// Groups pinned to host or device.
	pinned    []item
	hosted    []item
	fixedDev  uint64
	fixedHost uint64
	devCap    uint64
	hostCap   uint64
}

func (s *solver) hostOnly() bool   { return s.placement == v1.Placement_PLACEMENT_HOST }
func (s *solver) deviceOnly() bool { return s.placement == v1.Placement_PLACEMENT_DEVICE }

// Places overhead on device unless the entire model uses host memory.
func (s *solver) beside(n uint64) {
	if s.hostOnly() {
		s.fixedHost += n
	} else {
		s.fixedDev += n
	}
}

// Applies pinned placement, overridden by host-only placement.
func (s *solver) pin(it item, toHost bool) {
	if toHost || s.hostOnly() {
		s.hosted = append(s.hosted, it)
		s.fixedHost += it.bytes()
		return
	}
	s.pinned = append(s.pinned, it)
	s.fixedDev += it.bytes()
}

func (p *Policy) rule(kind v1.TensorGroupKind) (GroupRule, bool) {
	for _, g := range p.Groups {
		if g.Kind == kind {
			return g, true
		}
	}
	return GroupRule{}, false
}

// Plans one rank on the weakest rank's devices, then repeats its device and host use for every rank
func (p *Policy) plan(in Input, s *Scope) (*v1.MemoryPlan, error) {
	primary, host := pools(in.Host)
	ranks := p.rankCount(s.Params)
	groups := p.rankGroups(primary, s.Params, ranks)
	plan, err := p.planRank(in, s, groups[len(groups)-1], host, ranks)
	if err != nil {
		return plan, err
	}
	if ranks > 1 {
		spread(plan, groups, host, ranks, in.Free)
		if len(groups) < ranks {
			per := len(groups[0])
			plan.Verdict = v1.FitVerdict_FIT_VERDICT_NO
			plan.Detail = fmt.Sprintf("%d data parallel ranks of %d devices each need %d devices, the host holds %d", ranks, per, ranks*per, len(primary))
		}
	}
	if !s.Part {
		p.Reserve(plan, s.Params, in.Host, in.Free)
	}
	return plan, nil
}

// Adds the host memory the run fills as it serves to the plan's host pools, failing a fit they cannot hold
func (p *Policy) Reserve(plan *v1.MemoryPlan, params Params, h *v1.HostProfile, free bool) {
	if p.HostReserve == nil {
		return
	}
	_, host := pools(h)
	holds := map[string]uint64{}
	for _, pl := range host {
		holds[pl.GetId()] = uint64(float64(capacity(pl, free)) * (1 - p.Margin))
	}
	var hosted []*v1.PoolUsage
	var capacityBytes, used uint64
	for _, pu := range plan.GetPools() {
		if _, ok := holds[pu.GetPoolId()]; ok {
			hosted = append(hosted, pu)
			used += pu.GetUsedBytes()
		}
	}
	for _, n := range holds {
		capacityBytes += n
	}
	// A host whose memory was not probed bounds nothing, as it bounds no weights
	room := uint64(math.MaxUint64)
	if len(host) > 0 {
		room = capacityBytes - min(used, capacityBytes)
	}
	bytes := p.HostReserve(params, plan, room)
	plan.ReserveBytes = bytes
	if bytes == 0 || len(hosted) == 0 {
		return
	}
	left := bytes
	for i, pu := range hosted {
		take := left
		if i < len(hosted)-1 {
			take = min(left, holds[pu.GetPoolId()]-min(pu.GetUsedBytes(), holds[pu.GetPoolId()]))
		}
		pu.UsedBytes += take
		left -= take
	}
	if bytes > room && plan.GetVerdict() != v1.FitVerdict_FIT_VERDICT_NO {
		plan.Verdict = v1.FitVerdict_FIT_VERDICT_NO
		plan.Detail = fmt.Sprintf("keeps %s in host memory as it serves, %s more than the %s its plan leaves there", Human(bytes), Human(bytes-room), Human(room))
	}
}

// Data parallel ranks the params run, at least one
func (p *Policy) rankCount(params Params) int {
	if p.RanksParam == "" {
		return 1
	}
	return int(max(params.Int(p.RanksParam), 1))
}

// Pools of each rank in turn from the largest, every rank taking the device count parameter's pools,
// only whole groups when there are several ranks and the one partial group when no whole group fits
func (p *Policy) rankGroups(primary []*v1.MemoryPool, params Params, ranks int) [][]*v1.MemoryPool {
	per := len(primary)
	if p.DevicesParam != "" {
		per = int(max(params.Int(p.DevicesParam), 1))
	}
	var out [][]*v1.MemoryPool
	for r := 0; r < ranks && per > 0 && (r+1)*per <= len(primary); r++ {
		out = append(out, primary[r*per:(r+1)*per])
	}
	if len(out) == 0 {
		out = append(out, primary[:min(per, len(primary))])
	}
	return out
}

// Repeats a rank plan's device use on every rank's pools and its host use per rank, totals counting all
func spread(plan *v1.MemoryPlan, groups [][]*v1.MemoryPool, host []*v1.MemoryPool, ranks int, free bool) {
	planned := map[string]bool{}
	for _, pl := range groups[len(groups)-1] {
		planned[pl.GetId()] = true
	}
	var device, hosted uint64
	for _, pu := range plan.GetPools() {
		if planned[pu.GetPoolId()] {
			device += pu.GetUsedBytes()
		} else {
			hosted += pu.GetUsedBytes()
		}
	}
	n := uint64(ranks)
	var out []*v1.PoolUsage
	for _, g := range groups {
		out = append(out, distribute(device, g, free)...)
	}
	plan.Pools = append(out, distribute(hosted*n, host, free)...)
	plan.WeightsBytes *= n
	plan.CacheBytes *= n
	plan.OverheadBytes *= n
	plan.OverheadDelta *= float64(ranks)
	plan.ServingBytes *= n
	plan.ComputeBytes *= n
	for _, pl := range plan.GetPlacements() {
		pl.Bytes *= n
	}
}

// Plans one rank on its pools with a rank's share of host pools, cache sized only when the policy has one
func (p *Policy) planRank(in Input, s *Scope, primary, host []*v1.MemoryPool, ranks int) (*v1.MemoryPlan, error) {
	var cacheTotal, overhead uint64
	if p.CacheBytes != nil {
		if err := p.perToken(in, s); err != nil {
			if !in.Projected || in.ProjectedCachePerToken <= 0 {
				return nil, err
			}
			cacheTotal = projectedCache(p, s, in.ProjectedCachePerToken)
		} else {
			cacheTotal = scaled(p.CacheBytes(s), in.CacheRatio)
			if cacheTotal == 0 && in.Projected && in.ProjectedCachePerToken > 0 {
				cacheTotal = projectedCache(p, s, in.ProjectedCachePerToken)
			}
		}
	}
	if p.OverheadBytes != nil {
		overhead = p.OverheadBytes(s)
	}
	if in.OverheadDelta != 0 {
		overhead = uint64(max(float64(overhead)+in.OverheadDelta, 0))
	}
	// What requests take stands over the learned correction, which a launch measured before it served any
	var serving uint64
	if p.ServingBytes != nil {
		serving = p.ServingBytes(s)
		overhead += serving
	}
	var compute uint64
	switch {
	case in.Projected:
		compute = in.ProjectedCompute
	case p.ComputeBytes != nil:
		compute = p.ComputeBytes(s)
	}
	loads := func(g *v1.TensorGroup) bool {
		rule, known := p.rule(g.GetKind())
		return !known || rule.Loaded == nil || rule.Loaded(s, g)
	}
	// A host with no device memory holds everything in host memory
	placement := in.Placement
	if placement == v1.Placement_PLACEMENT_UNSPECIFIED && len(primary) == 0 {
		placement = v1.Placement_PLACEMENT_HOST
	}
	if placement == v1.Placement_PLACEMENT_HOST {
		primary = nil
	}
	margin := 1 - p.Margin
	sv := &solver{byKind: map[v1.TensorGroupKind]*bucket{}, free: in.Free, overhead: overhead, placement: placement}
	for _, pl := range primary {
		sv.devCap += uint64(float64(capacity(pl, in.Free)) * margin)
	}
	for _, pl := range host {
		sv.hostCap += uint64(float64(capacity(pl, in.Free)) * margin)
	}
	sv.hostCap /= uint64(ranks)
	sv.beside(overhead)
	layers := 0
	for _, g := range s.Descriptor.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER && loads(g) {
			layers++
		}
	}
	// Cache follows its layers, each taking its own share of the total by the family's shape of
	// it, evenly when the header indexes no layer, or the full weight group for unlayered models
	indexed := false
	for _, g := range s.Descriptor.GetGroups() {
		if g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER && g.GetLayer() >= 0 {
			indexed = true
		}
	}
	// A cache the runtime was told to keep off the device is host memory's whole, and no layer carries a share of it
	hosted := p.CacheOnHost != nil && p.CacheOnHost(s) && !sv.hostOnly() && layers > 0
	if hosted {
		sv.pin(item{cache: cacheTotal}, true)
	}
	cacheOf := func(g *v1.TensorGroup) uint64 {
		if hosted {
			return 0
		}
		if !indexed || s.CachePerToken <= 0 || len(s.CacheLayers) == 0 {
			return cacheTotal / uint64(layers)
		}
		if g.GetLayer() < 0 || int(g.GetLayer()) >= len(s.CacheLayers) {
			return 0
		}
		return uint64(float64(cacheTotal) * s.CacheLayers[g.GetLayer()] / s.CachePerToken)
	}
	if layers == 0 {
		sv.beside(cacheTotal)
	}
	byParam := map[string]*bucket{}
	skipped := newPlacements()
	var weights, sideCache uint64
	for _, g := range s.Descriptor.GetGroups() {
		if !loads(g) {
			skipped.add(g.GetKind(), v1.PoolKind_POOL_KIND_UNSPECIFIED, g.GetBytes(), 1)
			continue
		}
		bytes := g.GetBytes()
		if ranks > 1 && p.RankSplit != nil && p.RankSplit(s, g) {
			bytes = (bytes + uint64(ranks) - 1) / uint64(ranks)
		}
		weights += bytes
		it := item{kind: g.GetKind(), layer: g.GetLayer(), weights: bytes}
		switch {
		case g.GetKind() == v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER:
			it.cache = cacheOf(g)
		case p.GroupCache != nil:
			bytes, err := p.GroupCache(s, g)
			if err != nil {
				return nil, err
			}
			it.cache = bytes
			if !in.Projected {
				it.cache = scaled(bytes, in.CacheRatio)
			}
			sideCache += it.cache
		}
		rule, known := p.rule(g.GetKind())
		if !known || rule.Param == "" {
			pool := rule.Pool
			if known && rule.PoolOf != nil {
				if override := rule.PoolOf(s, g); override != v1.PoolKind_POOL_KIND_UNSPECIFIED {
					pool = override
				}
			}
			sv.pin(it, known && pool == v1.PoolKind_POOL_KIND_HOST)
			continue
		}
		b, ok := byParam[rule.Param]
		if !ok {
			b = &bucket{rule: rule, kinds: map[v1.TensorGroupKind][]int{}, fixed: -1}
			byParam[rule.Param] = b
			sv.buckets = append(sv.buckets, b)
		}
		sv.byKind[g.GetKind()] = b
		b.items = append(b.items, it)
	}
	requested := requestedParams(in, p)
	for _, b := range sv.buckets {
		b.prepare(s.Params, requested, s.Descriptor.GetExpertLayers())
	}
	sort.SliceStable(sv.buckets, func(i, j int) bool {
		return sv.buckets[i].rule.SpillPriority > sv.buckets[j].rule.SpillPriority
	})
	plan := &v1.MemoryPlan{
		WeightsBytes:  weights,
		CacheBytes:    cacheTotal + sideCache,
		OverheadBytes: overhead,
		OverheadDelta: in.OverheadDelta,
		ServingBytes:  serving,
		ComputeBytes:  compute,
		CacheRatio:    in.CacheRatio,
		Projected:     in.Projected,
		Params:        stringParams(s.Params),
		Skipped:       skipped.list(),
		AgainstFree:   in.Free,
		PlannedAt:     plannedAt(in.Host),
	}
	finalize := func() {
		if p.RecurrentBytes != nil {
			plan.RecurrentStateBytes = p.RecurrentBytes(s)
		}
		if p.Analyze != nil {
			p.Analyze(s, plan)
		}
		if len(requested) > 0 {
			plan.RequestedParams = maps.Clone(requested)
		}
		plan.EffectiveParams = maps.Clone(plan.Params)
		plan.RecommendedParams = sv.recommend(primary, host, p.ContextParam, plan.Params)
	}
	// Preserve invalid explicit placement in the estimate and say why it does not fit
	if detail := sv.contradiction(); detail != "" {
		plan.Verdict = v1.FitVerdict_FIT_VERDICT_NO
		plan.Detail = detail
		sv.waterfall(plan, primary, host)
		finalize()
		return plan, nil
	}
	if sv.hostOnly() && len(sv.buckets) == 0 {
		plan.Verdict = v1.FitVerdict_FIT_VERDICT_NO
		plan.Detail = "the runtime keeps the whole model in device memory and cannot run in host memory"
		sv.waterfall(plan, primary, host)
		finalize()
		return plan, nil
	}
	if (len(primary) > 0 || sv.hostOnly()) && sv.solve(0) {
		plan.Verdict = v1.FitVerdict_FIT_VERDICT_FITS
		for _, b := range sv.buckets {
			if !sv.hostOnly() && b.count < len(b.items) {
				plan.Verdict = v1.FitVerdict_FIT_VERDICT_PARTIAL
			}
		}
		sv.fill(plan, primary, host)
		finalize()
		return plan, nil
	}
	plan.Verdict = v1.FitVerdict_FIT_VERDICT_NO
	// Record minimum memory requirements before changing group counts.
	for _, b := range sv.buckets {
		switch {
		case sv.hostOnly():
			b.count = 0
		case sv.deviceOnly():
			b.count = len(b.items)
		default:
			b.count = max(b.fixed, 0)
		}
	}
	least, most := sv.devNeed(), sv.hostNeed()
	sv.waterfall(plan, primary, host)
	switch {
	case sv.hostOnly() && sv.hostCap == 0:
		plan.Detail = "no host memory pools probed"
	case sv.hostOnly():
		plan.Detail = fmt.Sprintf("needs %s in host memory, %s more than the %s it holds", Human(most), Human(most-sv.hostCap), Human(sv.hostCap))
	case len(primary) == 0:
		plan.Detail = "no device memory pools probed"
	case sv.deviceOnly() && least > sv.devCap:
		plan.Detail = fmt.Sprintf("needs %s in device memory, %s more than the %s it holds", Human(least), Human(least-sv.devCap), Human(sv.devCap))
	case overflow(plan) > 0:
		plan.Detail = fmt.Sprintf("needs %s, %s more than the %s of memory on this host", Human(need(plan)), Human(overflow(plan)), Human(held(plan)))
	case sv.hostCap > 0 && most > sv.hostCap:
		plan.Detail = fmt.Sprintf("host need %s exceeds capacity %s", Human(most), Human(sv.hostCap))
	default:
		plan.Detail = fmt.Sprintf("device need %s exceeds capacity %s", Human(least), Human(sv.devCap))
	}
	finalize()
	return plan, nil
}

// A cache under a learned factor, untouched by a factor of zero or one
func scaled(n uint64, ratio float64) uint64 {
	if ratio <= 0 || ratio == 1 {
		return n
	}
	return uint64(float64(n) * ratio)
}

// Cache bytes at the scope's context from a per-token size reported by the runtime's own tool
func projectedCache(p *Policy, s *Scope, perToken float64) uint64 {
	if p.ContextParam == "" || perToken <= 0 {
		return 0
	}
	ctx := s.Params.Int(p.ContextParam)
	if ctx <= 0 {
		return 0
	}
	return uint64(float64(ctx) * perToken)
}

// Reports explicit parameters that conflict with placement.
func (s *solver) contradiction() string {
	for _, b := range s.buckets {
		if b.fixed < 0 {
			continue
		}
		switch {
		case s.hostOnly() && b.fixed > 0:
			return fmt.Sprintf("%s %s puts weights on the device, but the slot keeps the model in host memory", b.rule.Param, b.effectiveValue(b.fixed))
		case s.deviceOnly() && b.fixed < len(b.items):
			return fmt.Sprintf("%s %s leaves weights in host memory, but the slot keeps the model on the device", b.rule.Param, b.effectiveValue(b.fixed))
		}
	}
	return ""
}

func requestedParams(in Input, p *Policy) map[string]string {
	out := make(map[string]string, len(in.Requested)+len(p.Groups)+1)
	for k, v := range in.Requested {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || strings.EqualFold(trimmed, Auto) {
			continue
		}
		out[k] = trimmed
	}
	addFromInput := func(name string) {
		if name == "" || out[name] != "" {
			return
		}
		if v, ok := in.Params[name]; ok && v != nil && v != Auto {
			out[name] = fmt.Sprint(v)
		}
	}
	for _, g := range p.Groups {
		addFromInput(g.Param)
	}
	addFromInput(p.ContextParam)
	return out
}

func (b *bucket) prepare(params Params, requested map[string]string, descriptorExperts []int32) {
	sort.SliceStable(b.items, func(i, j int) bool { return rank(b.items[i]) > rank(b.items[j]) })
	b.prefix = make([]uint64, len(b.items)+1)
	hasIndexed := false
	for i, it := range b.items {
		b.prefix[i+1] = b.prefix[i] + it.bytes()
		b.kinds[it.kind] = append(b.kinds[it.kind], i)
		if it.layer >= 0 {
			hasIndexed = true
		}
	}
	if b.rule.Kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && len(descriptorExperts) > 0 {
		b.expertLayers = slices.Clone(descriptorExperts)
		slices.Sort(b.expertLayers)
		b.expertLayers = slices.Compact(b.expertLayers)
	}
	if v, ok := params[b.rule.Param]; ok && v != nil && v != Auto {
		if n, err := text.Number(v); err == nil {
			var count int
			switch {
			case b.rule.ParamIndexesLayer && b.rule.ParamCountsHost:
				if n <= 0 {
					count = len(b.items)
				} else if hasIndexed {
					indexedDev, unindexed := 0, 0
					for _, it := range b.items {
						if it.layer < 0 {
							unindexed++
						} else if float64(it.layer) >= n {
							indexedDev++
						}
					}
					if indexedDev > 0 {
						count = unindexed + indexedDev
					}
				} else if len(b.expertLayers) > 0 {
					devLayers := 0
					for _, layer := range b.expertLayers {
						if float64(layer) >= n {
							devLayers++
						}
					}
					switch {
					case devLayers == 0:
						count = 0
					case devLayers == len(b.expertLayers):
						count = len(b.items)
					case len(b.items) == len(b.expertLayers):
						count = devLayers
					default:
						count = int(math.Round(float64(len(b.items)) * float64(devLayers) / float64(len(b.expertLayers))))
					}
				} else {
					count = len(b.items) - int(n)
				}
			case b.rule.ParamCountsHost:
				count = len(b.items) - int(n)
			default:
				count = int(n)
			}
			b.fixed = min(max(count, 0), len(b.items))
			if raw, explicit := requested[b.rule.Param]; explicit && raw != "" {
				if rawN, err := text.Number(raw); err == nil && rawN == n {
					b.rawFixed = raw
				}
			}
		}
	}
}

// Counts items of a kind among the first n items
func (b *bucket) kindCount(kind v1.TensorGroupKind, n int) int {
	c := 0
	for _, idx := range b.kinds[kind] {
		if idx < n {
			c++
		}
	}
	return c
}

// layerLimit returns the maximum items of b whose layer index sits on device in parent.
func (b *bucket) layerLimit(parent *bucket, req v1.TensorGroupKind) int {
	var count int
	minLayer := int32(math.MaxInt32)
	indexed := true
	for _, idx := range parent.kinds[req] {
		if idx >= parent.count {
			continue
		}
		count++
		layer := parent.items[idx].layer
		if layer < 0 {
			indexed = false
		} else if layer < minLayer {
			minLayer = layer
		}
	}
	if count == 0 || !indexed {
		return count
	}
	hasIndexed, indexedFit, unindexed := false, 0, 0
	for _, it := range b.items {
		if it.layer < 0 {
			unindexed++
			continue
		}
		hasIndexed = true
		if it.layer >= minLayer {
			indexedFit++
		}
	}
	if hasIndexed {
		if indexedFit == 0 {
			return 0
		}
		return indexedFit + unindexed
	}
	if len(b.expertLayers) > 0 {
		onDev := 0
		for _, layer := range b.expertLayers {
			if layer >= minLayer {
				onDev++
			}
		}
		switch {
		case onDev == 0:
			return 0
		case onDev == len(b.expertLayers):
			return len(b.items)
		case len(b.items) == len(b.expertLayers):
			return onDev
		default:
			return int(math.Round(float64(len(b.items)) * float64(onDev) / float64(len(b.expertLayers))))
		}
	}
	return count
}

// Converts the device group count to the parameter value.
func (b *bucket) solved(count int) string {
	if b.rule.ParamIndexesLayer && b.rule.ParamCountsHost {
		if count >= len(b.items) {
			return "0"
		}
		if count < 0 {
			count = 0
		}
		if b.items[count].layer >= 0 {
			return strconv.Itoa(int(b.items[count].layer) + 1)
		}
		for i := count + 1; i < len(b.items); i++ {
			if b.items[i].layer >= 0 {
				return strconv.Itoa(int(b.items[i].layer) + 1)
			}
		}
		if len(b.expertLayers) > 0 {
			_, hosted := splitUnindexedExperts(b.expertLayers, len(b.items), count)
			if len(hosted) == 0 {
				return "0"
			}
			return strconv.Itoa(int(hosted[len(hosted)-1]) + 1)
		}
	}
	if b.rule.ParamCountsHost {
		count = len(b.items) - count
	}
	return strconv.Itoa(count)
}

// effectiveValue preserves explicitly requested parameter values rather than rewriting them.
func (b *bucket) effectiveValue(count int) string {
	if b.fixed >= 0 && b.rawFixed != "" {
		return b.rawFixed
	}
	return b.solved(count)
}

func rank(it item) int64 {
	if it.layer < 0 {
		return math.MaxInt32
	}
	return int64(it.layer)
}

// Searches allowed device counts, largest first.
func (s *solver) solve(bi int) bool {
	if bi == len(s.buckets) {
		return s.fits()
	}
	b := s.buckets[bi]
	upper := len(b.items)
	if req := b.rule.Requires; req != v1.TensorGroupKind_TENSOR_GROUP_KIND_UNSPECIFIED {
		if parent, ok := s.byKind[req]; ok && parent != b {
			limit := parent.kindCount(req, parent.count)
			if b.rule.ParamIndexesLayer {
				limit = b.layerLimit(parent, req)
			}
			upper = min(upper, limit)
		}
	}
	lower := 0
	switch {
	case s.hostOnly():
		upper = 0
	case s.deviceOnly():
		lower = upper
	}
	if b.fixed >= 0 {
		upper, lower = min(b.fixed, upper), min(b.fixed, upper)
	}
	for n := upper; n >= lower; n-- {
		b.count = n
		if s.solve(bi + 1) {
			return true
		}
	}
	return false
}

func (s *solver) devNeed() uint64 {
	need := s.fixedDev
	for _, b := range s.buckets {
		need += b.prefix[b.count]
	}
	return need
}

func (s *solver) hostNeed() uint64 {
	need := s.fixedHost
	for _, b := range s.buckets {
		need += b.prefix[len(b.items)] - b.prefix[b.count]
	}
	return need
}

// Checks host and device capacity. Unknown host capacity is unconstrained unless all weights use
// host memory.
func (s *solver) fits() bool {
	if s.devNeed() > s.devCap {
		return false
	}
	if s.hostCap == 0 {
		return !s.hostOnly()
	}
	return s.hostNeed() <= s.hostCap
}

// Builds the plan with groups assigned to pools in proportion to capacity.
func (s *solver) fill(plan *v1.MemoryPlan, primary, host []*v1.MemoryPool) {
	plan.Pools = append(distribute(s.devNeed(), primary, s.free), distribute(s.hostNeed(), host, s.free)...)
	for _, b := range s.buckets {
		plan.Params[b.rule.Param] = b.effectiveValue(b.count)
	}
	agg := newPlacements()
	var devExperts, hostExperts []int32
	recordExpert := func(it item, onDevice bool) {
		if it.kind != v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS || it.layer < 0 {
			return
		}
		if onDevice {
			devExperts = append(devExperts, it.layer)
		} else {
			hostExperts = append(hostExperts, it.layer)
		}
	}
	for _, it := range s.pinned {
		agg.add(it.kind, v1.PoolKind_POOL_KIND_DEVICE, it.weights, 1)
		recordExpert(it, true)
	}
	for _, it := range s.hosted {
		// A cache held apart from its layers is bytes of the pool and no group of the model
		if it.kind != v1.TensorGroupKind_TENSOR_GROUP_KIND_UNSPECIFIED {
			agg.add(it.kind, v1.PoolKind_POOL_KIND_HOST, it.weights, 1)
			recordExpert(it, false)
		}
	}
	for _, b := range s.buckets {
		indexedExperts := false
		for i, it := range b.items {
			onDevice := i < b.count
			pool := v1.PoolKind_POOL_KIND_DEVICE
			if !onDevice {
				pool = v1.PoolKind_POOL_KIND_HOST
			}
			agg.add(it.kind, pool, it.weights, 1)
			if it.kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && it.layer >= 0 {
				indexedExperts = true
				recordExpert(it, onDevice)
			}
		}
		if !indexedExperts && b.rule.Kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && len(b.expertLayers) > 0 {
			dev, hosted := splitUnindexedExperts(b.expertLayers, len(b.items), b.count)
			devExperts = append(devExperts, dev...)
			hostExperts = append(hostExperts, hosted...)
		}
	}
	plan.Placements = agg.list()
	plan.DeviceExpertLayers = sortedUniqueInt32(devExperts)
	plan.HostExpertLayers = sortedUniqueInt32(hostExperts)
}

func (s *solver) unpinned() *solver {
	out := &solver{
		byKind:    make(map[v1.TensorGroupKind]*bucket, len(s.byKind)),
		free:      s.free,
		overhead:  s.overhead,
		placement: s.placement,
		pinned:    s.pinned,
		hosted:    s.hosted,
		fixedDev:  s.fixedDev,
		fixedHost: s.fixedHost,
		devCap:    s.devCap,
		hostCap:   s.hostCap,
	}
	out.buckets = make([]*bucket, len(s.buckets))
	for i, b := range s.buckets {
		cp := &bucket{
			rule:         b.rule,
			items:        b.items,
			prefix:       b.prefix,
			kinds:        b.kinds,
			fixed:        -1,
			expertLayers: b.expertLayers,
		}
		out.buckets[i] = cp
		for k, orig := range s.byKind {
			if orig == b {
				out.byKind[k] = cp
			}
		}
	}
	return out
}

func (s *solver) recommend(primary, host []*v1.MemoryPool, contextParam string, currentParams map[string]string) map[string]string {
	rec := map[string]string{}
	if contextParam != "" {
		if v := currentParams[contextParam]; v != "" && v != Auto {
			rec[contextParam] = v
		}
	}
	hasPin := false
	for _, b := range s.buckets {
		if b.fixed >= 0 {
			hasPin = true
			break
		}
	}
	if !hasPin {
		for _, b := range s.buckets {
			rec[b.rule.Param] = b.solved(b.count)
		}
	} else {
		un := s.unpinned()
		if (len(primary) > 0 || un.hostOnly()) && un.solve(0) {
			for _, b := range un.buckets {
				rec[b.rule.Param] = b.solved(b.count)
			}
		} else {
			un.waterfall(&v1.MemoryPlan{Params: map[string]string{}}, primary, host)
			for _, b := range un.buckets {
				rec[b.rule.Param] = b.solved(b.count)
			}
		}
	}
	if len(rec) == 0 {
		return nil
	}
	return rec
}

func splitUnindexedExperts(expertLayers []int32, totalItems, devItems int) (dev, hosted []int32) {
	if len(expertLayers) == 0 || totalItems <= 0 {
		return nil, nil
	}
	switch {
	case devItems <= 0:
		return nil, expertLayers
	case devItems >= totalItems:
		return expertLayers, nil
	case totalItems == len(expertLayers):
		hostCount := len(expertLayers) - devItems
		return expertLayers[hostCount:], expertLayers[:hostCount]
	default:
		devCount := int(math.Round(float64(len(expertLayers)) * float64(devItems) / float64(totalItems)))
		devCount = min(max(devCount, 0), len(expertLayers))
		hostCount := len(expertLayers) - devCount
		return expertLayers[hostCount:], expertLayers[:hostCount]
	}
}

func sortedUniqueInt32(in []int32) []int32 {
	if len(in) == 0 {
		return nil
	}
	slices.Sort(in)
	return slices.Compact(in)
}

// One pool as the layout fills it
type slot struct {
	pool *v1.MemoryPool
	side v1.PoolKind
	cap  uint64
	used uint64
}

// Builds an overflow layout when no fit exists. Fills device pools before host pools, preserving
// pinned kinds and spill priority. Excess bytes remain on the last allowed pool to report the
// shortfall.
func (s *solver) waterfall(plan *v1.MemoryPlan, primary, host []*v1.MemoryPool) {
	var chain []*slot
	seen := map[string]bool{}
	for _, pl := range primary {
		if !seen[pl.GetId()] {
			seen[pl.GetId()] = true
			chain = append(chain, &slot{pool: pl, side: v1.PoolKind_POOL_KIND_DEVICE, cap: capacity(pl, s.free)})
		}
	}
	hostStart := len(chain)
	for _, pl := range host {
		if !seen[pl.GetId()] {
			seen[pl.GetId()] = true
			chain = append(chain, &slot{pool: pl, side: v1.PoolKind_POOL_KIND_HOST, cap: capacity(pl, s.free)})
		}
	}
	// Unified memory shares the starting pool for host and device groups.
	if hostStart == len(chain) {
		hostStart = 0
	}
	spillEnd := len(chain)
	if s.deviceOnly() && hostStart > 0 {
		spillEnd = hostStart
	}
	agg := newPlacements()
	var devExperts, hostExperts []int32
	recordExpert := func(it item, side v1.PoolKind) {
		if it.kind != v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS || it.layer < 0 {
			return
		}
		if side == v1.PoolKind_POOL_KIND_DEVICE {
			devExperts = append(devExperts, it.layer)
		} else if side == v1.PoolKind_POOL_KIND_HOST {
			hostExperts = append(hostExperts, it.layer)
		}
	}
	// Places a group across pools starting at from and returns its starting side.
	place := func(it item, from, end int) v1.PoolKind {
		cur := from
		remaining := it.bytes()
		first := v1.PoolKind_POOL_KIND_UNSPECIFIED
		count := uint32(1)
		left := it.weights
		// Split weights proportionally and assign rounding to the last piece.
		record := func(side v1.PoolKind, taken uint64) {
			if first == v1.PoolKind_POOL_KIND_UNSPECIFIED {
				first = side
			}
			share := left
			if taken < remaining {
				share = it.weights * taken / it.bytes()
			}
			left -= share
			if it.kind != v1.TensorGroupKind_TENSOR_GROUP_KIND_UNSPECIFIED {
				agg.add(it.kind, side, share, count)
			}
			count = 0
		}
		for remaining > 0 && end > 0 {
			if cur >= end {
				last := chain[end-1]
				last.used += remaining
				record(last.side, remaining)
				break
			}
			sl := chain[cur]
			if sl.used >= sl.cap {
				cur++
				continue
			}
			take := min(sl.cap-sl.used, remaining)
			sl.used += take
			record(sl.side, take)
			remaining -= take
		}
		return first
	}
	place(item{cache: s.overhead}, 0, spillEnd)
	for _, it := range s.pinned {
		recordExpert(it, place(it, 0, spillEnd))
	}
	for _, b := range s.buckets {
		b.count = 0
		indexedExperts := false
		for i, it := range b.items {
			var side v1.PoolKind
			if b.fixed >= 0 && i >= b.fixed {
				side = place(it, hostStart, len(chain))
			} else {
				side = place(it, 0, spillEnd)
			}
			if side == v1.PoolKind_POOL_KIND_DEVICE {
				b.count++
			}
			if it.kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && it.layer >= 0 {
				indexedExperts = true
				recordExpert(it, side)
			}
		}
		if !indexedExperts && b.rule.Kind == v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS && len(b.expertLayers) > 0 {
			dev, hosted := splitUnindexedExperts(b.expertLayers, len(b.items), b.count)
			devExperts = append(devExperts, dev...)
			hostExperts = append(hostExperts, hosted...)
		}
		plan.Params[b.rule.Param] = b.effectiveValue(b.count)
	}
	for _, it := range s.hosted {
		recordExpert(it, place(it, hostStart, len(chain)))
	}
	for _, sl := range chain {
		plan.Pools = append(plan.Pools, usage(sl.pool, sl.used, sl.cap))
	}
	plan.Placements = agg.list()
	plan.DeviceExpertLayers = sortedUniqueInt32(devExperts)
	plan.HostExpertLayers = sortedUniqueInt32(hostExperts)
}

// Sums placements by kind and side, then sorts them.
type placements struct {
	agg   map[[2]int32]*v1.GroupPlacement
	order [][2]int32
}

func newPlacements() *placements {
	return &placements{agg: map[[2]int32]*v1.GroupPlacement{}}
}

func (p *placements) add(kind v1.TensorGroupKind, pool v1.PoolKind, bytes uint64, count uint32) {
	k := [2]int32{int32(kind), int32(pool)}
	pl, ok := p.agg[k]
	if !ok {
		pl = &v1.GroupPlacement{Kind: kind}
		if pool != v1.PoolKind_POOL_KIND_UNSPECIFIED {
			pl.PoolId = text.Enum(pool)
		}
		p.agg[k] = pl
		p.order = append(p.order, k)
	}
	pl.Bytes += bytes
	pl.Count += count
}

func (p *placements) list() []*v1.GroupPlacement {
	sort.SliceStable(p.order, func(i, j int) bool {
		if p.order[i][0] != p.order[j][0] {
			return p.order[i][0] < p.order[j][0]
		}
		return p.order[i][1] < p.order[j][1]
	})
	out := make([]*v1.GroupPlacement, 0, len(p.order))
	for _, k := range p.order {
		out = append(out, p.agg[k])
	}
	return out
}

func distribute(need uint64, into []*v1.MemoryPool, free bool) []*v1.PoolUsage {
	var out []*v1.PoolUsage
	remaining := need
	var total uint64
	for _, pl := range into {
		total += capacity(pl, free)
	}
	total = max(total, 1)
	for _, pl := range into {
		share := min(uint64(float64(need)*float64(capacity(pl, free))/float64(total)), remaining)
		remaining -= share
		out = append(out, usage(pl, share, capacity(pl, free)))
	}
	if remaining > 0 && len(out) > 0 {
		out[len(out)-1].UsedBytes += remaining
	}
	return out
}

// Pool capacity, free memory, and planned usage for display.
func usage(pl *v1.MemoryPool, used, cap uint64) *v1.PoolUsage {
	return &v1.PoolUsage{PoolId: pl.GetId(), Kind: pl.GetKind(), UsedBytes: used, CapacityBytes: cap, TotalBytes: pl.GetTotalBytes(), FreeBytes: pl.GetFreeBytes()}
}

// Profile timestamp, defaulting to now if absent.
func plannedAt(h *v1.HostProfile) *timestamppb.Timestamp {
	if at := h.GetProbedAt(); at != nil {
		return at
	}
	return timestamppb.Now()
}

// Capacity a plan measures a pool by: free bytes when asked and known, else total
func Capacity(pl *v1.MemoryPool, free bool) uint64 { return capacity(pl, free) }

// Uses free bytes when asked and known, else total
func capacity(pl *v1.MemoryPool, free bool) uint64 {
	if free && pl.GetFreeBytes() > 0 {
		return pl.GetFreeBytes()
	}
	return pl.GetTotalBytes()
}

// DeviceUsedKey is the measurement key for total device memory used by a running instance.
const DeviceUsedKey = "device.used"

// HostUsedKey is the measurement key for total host memory (RSS) used by a running instance.
const HostUsedKey = "host.used"

// PlannedDevice returns the sum of bytes planned onto device and unified memory pools.
func PlannedDevice(plan *v1.MemoryPlan) uint64 {
	var total uint64
	for _, pu := range plan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_DEVICE || pu.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED {
			total += pu.GetUsedBytes()
		}
	}
	return total
}

// PlannedHost returns the sum of bytes planned onto host memory pools.
func PlannedHost(plan *v1.MemoryPlan) uint64 {
	var total uint64
	for _, pu := range plan.GetPools() {
		if pu.GetKind() == v1.PoolKind_POOL_KIND_HOST {
			total += pu.GetUsedBytes()
		}
	}
	return total
}

// IdleHost returns the host memory a plan expects at readiness before serving reserves fill.
func IdleHost(plan *v1.MemoryPlan) uint64 {
	planned := PlannedHost(plan)
	return planned - min(planned, plan.GetReserveBytes())
}

// IdleDevice is the device memory a plan expects a launch to hold once loaded and before it serves, by the policy's
// own formulas: the planned total less the learned correction and less what requests take while they run. It is what
// a measurement taken at readiness is compared with
func IdleDevice(plan *v1.MemoryPlan) uint64 {
	return uint64(max(float64(PlannedDevice(plan))-plan.GetOverheadDelta()-float64(plan.GetServingBytes()), 0))
}

// Sums bytes planned into every pool
func need(plan *v1.MemoryPlan) uint64 {
	var total uint64
	for _, pu := range plan.GetPools() {
		total += pu.GetUsedBytes()
	}
	return total
}

// Sums the capacity of every pool the plan touches
func held(plan *v1.MemoryPlan) uint64 {
	var total uint64
	for _, pu := range plan.GetPools() {
		total += pu.GetCapacityBytes()
	}
	return total
}

// Sums memory shortfalls across pools.
func overflow(plan *v1.MemoryPlan) uint64 {
	var total uint64
	for _, pu := range plan.GetPools() {
		if pu.GetUsedBytes() > pu.GetCapacityBytes() {
			total += pu.GetUsedBytes() - pu.GetCapacityBytes()
		}
	}
	return total
}

func pools(h *v1.HostProfile) (primary, host []*v1.MemoryPool) {
	var unified []*v1.MemoryPool
	for _, pl := range h.GetPools() {
		switch pl.GetKind() {
		case v1.PoolKind_POOL_KIND_DEVICE:
			primary = append(primary, pl)
		case v1.PoolKind_POOL_KIND_HOST:
			host = append(host, pl)
		case v1.PoolKind_POOL_KIND_UNIFIED:
			unified = append(unified, pl)
		}
	}
	if len(primary) == 0 {
		primary = unified
	}
	if len(host) == 0 {
		host = unified
	}
	sort.SliceStable(primary, func(i, j int) bool { return primary[i].GetTotalBytes() > primary[j].GetTotalBytes() })
	return primary, host
}

// Params as text, leaving out the ones left unset
func stringParams(params Params) map[string]string {
	out := make(map[string]string, len(params))
	for k, v := range params {
		if v != nil {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

// Formats bytes for humans
func Human(b uint64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := uint64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
