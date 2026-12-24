// Package runtimes installs, launches, and monitors inference servers.
package runtimes

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/triage"
)

// Placeholder for parameters resolved by the planner.
const Auto = estimate.Auto

// Value of a path parameter the runtime would otherwise resolve, choosing no file at all.
const None = "none"

// Longest context a slider draws while no model bounds it
const contextSpan = 1 << 20

// Default shutdown grace period.
const DefaultStopGrace = 15 * time.Second

// Form groups whose params turn speculative decoding on or tune it, which a formation plan looks for
const (
	GroupSpeculative = "Speculative decoding"
	GroupDraft       = "Draft model"
)

// Shared rule for automatic context length.
const contextRule = "Runtime default: the model training context length"

var (
	// Returned when a runtime id is not known
	ErrUnknownRuntime = errors.New("unknown runtime")
	// Returned when a param override is invalid
	ErrParam = errors.New("invalid param")
)

// Installed runtime path and metadata.
type Install struct {
	Path, Dir, Version string
}

// Launch inputs.
type Launch struct {
	Name   string
	Params estimate.Params
	// Stored paths by role, including weights_dir and prepared_dir.
	Artifacts map[string]string
	Host      string
	Port      int
	Install   Install
	// Devices a slot assigned, empty pinning the devices the plan priced
	Devices []*v1.Device
	// Memory placement. Host placement disables accelerators.
	Placement  v1.Placement
	Descriptor *v1.Descriptor
	// Resolved memory plan, or nil if unsupported.
	Plan *v1.MemoryPlan
	// Host profile the plan was priced against, naming the devices its pools hold
	Profile *v1.HostProfile
	// Other stored models available as components.
	Stored []*v1.StoredModel
	// Stored model and its pipeline files.
	Model *v1.StoredModel
	// The seat this launch takes in a formation, nil for a solo run
	Seat *v1.SeatSpec
	// The install as recorded, for the facts a seat command depends on
	InstallRecord *v1.Install
	// The draft model's weights, for a draft head
	Draft string
	// The data parallel rank the command runs, zero for a launch of one rank
	Rank int
	// Instance and slot identifiers for runtime environment injection.
	InstanceID string
	SlotID     string
	// Persistent directories provided to black-box custom runtimes.
	BundleDir string
	StateDir  string
	CacheDir  string
	TmpDir    string
	// Allocated port numbers keyed by CustomPort.name.
	Ports map[string]int
	// Extra daemon-managed environment variables (such as scoped runtime tokens and loopback URLs).
	RuntimeEnv map[string]string
}

// Resolved command and parameters.
type Command struct {
	Command string
	Args    []string
	Env     map[string]string
	Params  map[string]string
	// Devices the command is pinned to, in the order its visibility variables list them
	Devices []*v1.Device
	// The port the command serves HTTP on, zero when it serves the launch port
	Port int
	// Optional working directory overriding Install.Dir.
	WorkDir string
	// Keep stdin open for interactive console, stdin shutdown, and stdin operations.
	Stdin bool
	// Named ports resolved for this launch.
	Ports map[string]int
}

// Readiness probe of a running instance, SlowAfter the wait that is reported as slow while the process lives
type Health struct {
	Path      string
	Interval  time.Duration
	SlowAfter time.Duration
}

// Release asset filename matcher.
type Asset struct {
	Prefix   string
	Contains string
	Suffix   string
}

func (a Asset) Matches(name string) bool {
	return strings.HasPrefix(name, a.Prefix) && strings.Contains(name, a.Contains) && strings.HasSuffix(name, a.Suffix)
}

// Description of the selected build.
func (a Asset) String() string { return a.Prefix + "*" + a.Contains + "*" + a.Suffix }

// Published build and host requirements.
type PrebuiltRule struct {
	ID      string
	Applies func(h *v1.HostProfile) bool
	Assets  []Asset
	Binary  string
}

// Runtime installation method.
type Method struct {
	ID          string
	Description string
	Kind        v1.InstallKind
	// Binaries looked for on PATH, for an adopted install
	Binaries []string
	// Release repository and available builds.
	Releases string
	Rules    []PrebuiltRule
	// Recipe ID for source builds.
	RecipeID string
}

// Command that extracts one runtime fact.
type Probe struct {
	Key string
	// Command path, defaulting to the installed runtime.
	Command func(in Install) string
	Args    []string
	Timeout time.Duration
	// Parses a fact from command output.
	Parse func(output string) (string, bool)
	// Parses several facts from one command output, each under its own key, instead of Parse
	Facts func(output string) map[string]string
	// Every key Facts may record, so a refresh knows which facts this probe owns
	Keys []string
	// Files whose existence is the fact and whose first present path is its value, instead of a command
	Files func(in Install) []string
}

// Runtime installation, launch, probes, memory policy, and failure rules.
type Runtime interface {
	ID() string
	Name() string
	Description() string
	Formats() []string
	// Supported model kind.
	Kind() v1.ModelKind
	API() v1.ApiFlavor
	// Whether the runtime proxies a remote provider rather than loading local weights on host devices.
	Remote() bool
	// Host requirements.
	Requirements() []string
	// Unmet host requirements.
	Unmet(h *v1.HostProfile) []string
	Methods() []Method
	Params() []*v1.Param
	Launch(in Launch) (*Command, error)
	// Whether a format requires preparation before launch.
	Prepares(formatID string) bool
	// Preparation command, or nil if unnecessary.
	Prepare(in Launch) (*Command, error)
	PrepareTimeout() time.Duration
	Health() Health
	StopGrace() time.Duration
	Policy() *estimate.Policy
	Probes() []Probe
	// Memory allocations parsed from logs, summed by key.
	Measure(lines []string) []*v1.Measurement
	Triage() []triage.Set
	// Shapes the install supports, from its facts: the binaries it ships, the flags it accepts, the modules it imports.
	Shapes(in *v1.Install) []v1.Shape
	// Roles of a shape in launch order: phases launch one after another, seats within a phase together.
	Roles(shape v1.Shape) []Role
	// Renders one seat. The launch carries the seat block: role, rank, rendezvous address, peers with addresses and ports.
	LaunchSeat(in Launch) (*Command, error)
	// The transport a seat negotiated as its log names it: rdma, sockets, or empty until a line says
	Transport(lines []string) string
	// Prometheus names the runtime serves its load gauges under, nil when it serves none
	Metrics() *v1.MetricNames
	// Port a launch on port serves its metrics path on
	MetricsPort(params map[string]string, port int) int
	// Protocol the gateway speaks to a launch with these params
	AppProtocol(params map[string]string) v1.AppProtocol
	// Port a launch on port serves gRPC on, zero when it serves none
	GRPCPort(params map[string]string, port int) int
	// Consecutive ports from the launch port that every rank of the launch binds
	PortSpan(in Launch) int
	// Data parallel ranks a launch with these params runs, each a process serving a port of its own
	Ranks(params map[string]string) int
	// Devices one launch spreads each expert layer over, one for a launch replicating its experts
	ExpertParallel(params map[string]string) int
	// Requests a launch runs at once, zero until the runtime's own pick is recorded in params
	Capacity(params map[string]string) uint32
	// KV cache tokens a launch holds for a runtime that reports KV use per slot, zero for one with block gauges
	KVCapacity(params map[string]string, plan *v1.MemoryPlan) uint32
	// Loads and unloads adapters on a running endpoint, nil when the launch switches none
	Adapters(endpoint string, params map[string]string) AdapterClient
	// Puts a running endpoint to sleep and wakes it, nil when the launch cannot sleep
	Sleeper(endpoint string, params map[string]string) SleepClient
	// Context, quantization, accelerator, modalities and throughput class of a launch
	Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error)
	// Triage rule matching a log line that says a port of the launch was taken, port naming it when the line does
	PortRule() triage.Rule
}

// Runtimes ordered by id
type Registry struct {
	mu     sync.RWMutex
	list   []Runtime
	byID   map[string]Runtime
	custom map[string]Runtime
}

// Indexes runtimes and validates parameter definitions.
func New(list []Runtime) (*Registry, error) {
	r := &Registry{byID: map[string]Runtime{}, custom: map[string]Runtime{}}
	for _, rt := range list {
		if err := validateRuntime(rt); err != nil {
			return nil, err
		}
		if _, dup := r.byID[rt.ID()]; dup {
			return nil, fmt.Errorf("runtime %s: duplicate id", rt.ID())
		}
		r.list = append(r.list, rt)
		r.byID[rt.ID()] = rt
	}
	sort.Slice(r.list, func(i, j int) bool { return r.list[i].ID() < r.list[j].ID() })
	return r, nil
}

func validateRuntime(rt Runtime) error {
	if rt.ID() == "" {
		return fmt.Errorf("runtime without id")
	}
	seen := map[string]bool{}
	for _, p := range rt.Params() {
		if p.GetName() == "" {
			return fmt.Errorf("runtime %s: param without name", rt.ID())
		}
		if seen[p.GetName()] {
			return fmt.Errorf("runtime %s: duplicate param %s", rt.ID(), p.GetName())
		}
		seen[p.GetName()] = true
		if _, err := convert(p, p.GetDefault()); err != nil {
			return fmt.Errorf("runtime %s: %w", rt.ID(), err)
		}
		if err := checkRule(p); err != nil {
			return fmt.Errorf("runtime %s: %w", rt.ID(), err)
		}
		if err := checkForm(p); err != nil {
			return fmt.Errorf("runtime %s: %w", rt.ID(), err)
		}
	}
	if err := checkRefs(rt.Params()); err != nil {
		return fmt.Errorf("runtime %s: %w", rt.ID(), err)
	}
	methods := map[string]bool{}
	for _, m := range rt.Methods() {
		if m.ID == "" || methods[m.ID] {
			return fmt.Errorf("runtime %s: every install method needs its own id", rt.ID())
		}
		methods[m.ID] = true
		switch m.Kind {
		case v1.InstallKind_INSTALL_KIND_ADOPTED:
			if len(m.Binaries) == 0 {
				return fmt.Errorf("runtime %s method %s: adopt needs at least one binary name", rt.ID(), m.ID)
			}
		case v1.InstallKind_INSTALL_KIND_PREBUILT:
			if m.Releases == "" || len(m.Rules) == 0 {
				return fmt.Errorf("runtime %s method %s: prebuilt needs releases and at least one rule", rt.ID(), m.ID)
			}
			for _, rule := range m.Rules {
				if rule.ID == "" || len(rule.Assets) == 0 || rule.Binary == "" || rule.Applies == nil {
					return fmt.Errorf("runtime %s method %s: every rule needs an id, assets, a binary, and an applies rule", rt.ID(), m.ID)
				}
			}
		case v1.InstallKind_INSTALL_KIND_BUILT:
			if m.RecipeID == "" {
				return fmt.Errorf("runtime %s method %s: a built install needs a recipe", rt.ID(), m.ID)
			}
		default:
			return fmt.Errorf("runtime %s method %s: kind required", rt.ID(), m.ID)
		}
	}
	if policy := rt.Policy(); policy != nil && policy.ContextParam != "" && !seen[policy.ContextParam] {
		return fmt.Errorf("runtime %s: context param %s is not a param", rt.ID(), policy.ContextParam)
	}
	if rt.Health().Interval <= 0 {
		return fmt.Errorf("runtime %s: health declares no probe interval", rt.ID())
	}
	return nil
}

// Requires solved parameters to default to auto and define a rule. Unsolved parameters must not
// define rules.
func checkRule(p *v1.Param) error {
	if !p.GetSolved() {
		if p.GetRule() != "" {
			return fmt.Errorf("param %s: a rule belongs to a solved param", p.GetName())
		}
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(p.GetDefault()), Auto) {
		return fmt.Errorf("param %s: a solved param defaults to %s", p.GetName(), Auto)
	}
	if strings.TrimSpace(p.GetRule()) == "" {
		return fmt.Errorf("param %s: a solved param needs a rule saying what auto resolves to", p.GetName())
	}
	return nil
}

// Total probed CPU threads.
func cpuThreads(h *v1.HostProfile) float64 {
	var n float64
	for _, d := range h.GetDevices() {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
			continue
		}
		if v, err := strconv.ParseFloat(d.GetFacts()["threads"], 64); err == nil {
			n += v
		}
	}
	return n
}

// First reported driver version for the vendor, or empty.
func driverVersion(h *v1.HostProfile, vendor string) string {
	for _, d := range h.GetDevices() {
		if d.GetVendor() == vendor {
			if v := d.GetFacts()["driver_version"]; v != "" {
				return v
			}
		}
	}
	return ""
}

// Requires every param a form condition or a scaled list names to exist, and scaled lists to pair rightly
func checkRefs(params []*v1.Param) error {
	byName := map[string]*v1.Param{}
	for _, p := range params {
		byName[p.GetName()] = p
	}
	for _, p := range params {
		for _, w := range p.GetWhen() {
			if byName[w.GetParam()] == nil {
				return fmt.Errorf("param %s: offered by %s, which is no param", p.GetName(), w.GetParam())
			}
			if w.GetSet() == (len(w.GetValues()) > 0) {
				return fmt.Errorf("param %s: its condition on %s names either values or any value", p.GetName(), w.GetParam())
			}
		}
		if p.GetScaledIn() == "" {
			continue
		}
		scaled := byName[p.GetScaledIn()]
		if p.GetList() != v1.ParamList_PARAM_LIST_FILES || scaled.GetList() != v1.ParamList_PARAM_LIST_SCALED {
			return fmt.Errorf("param %s: scaled_in pairs a files list with a scaled list, %s is not one", p.GetName(), p.GetScaledIn())
		}
	}
	return nil
}

// Validates numeric bounds, positive steps, names, and placeholders only on non bool params without a default
func checkForm(p *v1.Param) error {
	if p.GetPlaceholder() != "" && (p.GetDefault() != "" || p.GetType() == v1.ParamType_PARAM_TYPE_BOOL) {
		return fmt.Errorf("param %s: a placeholder belongs to a param with no default that is not a bool", p.GetName())
	}
	numeric := p.GetType() == v1.ParamType_PARAM_TYPE_INT || p.GetType() == v1.ParamType_PARAM_TYPE_FLOAT
	if !numeric && (p.GetMin() != 0 || p.GetMax() != 0 || p.GetStep() != 0) {
		return fmt.Errorf("param %s: min, max, and step apply to int and float params only", p.GetName())
	}
	if p.GetStep() < 0 {
		return fmt.Errorf("param %s: step must be positive", p.GetName())
	}
	if p.GetMax() != 0 && p.GetMin() > p.GetMax() {
		return fmt.Errorf("param %s: min %g is above max %g", p.GetName(), p.GetMin(), p.GetMax())
	}
	if p.GetType() == v1.ParamType_PARAM_TYPE_INT {
		for _, v := range []float64{p.GetMin(), p.GetMax(), p.GetStep()} {
			if v != float64(int64(v)) {
				return fmt.Errorf("param %s: int bounds and step must be whole numbers", p.GetName())
			}
		}
	}
	return checkNames(p, numeric)
}

// Validates that names sit on numeric params, each a distinct number with a label, and that a number
// a param rests on below its scale is one of them
func checkNames(p *v1.Param, numeric bool) error {
	if !numeric {
		if len(p.GetNames()) > 0 {
			return fmt.Errorf("param %s: names apply to int and float params only", p.GetName())
		}
		return nil
	}
	seen := map[float64]bool{}
	for _, n := range p.GetNames() {
		v, err := strconv.ParseFloat(n.GetValue(), 64)
		if err != nil || p.GetType() == v1.ParamType_PARAM_TYPE_INT && v != float64(int64(v)) {
			return fmt.Errorf("param %s: name %q stands for %q, which is not a number of the param's type", p.GetName(), n.GetLabel(), n.GetValue())
		}
		if strings.TrimSpace(n.GetLabel()) == "" {
			return fmt.Errorf("param %s: the name of %s is empty", p.GetName(), n.GetValue())
		}
		if seen[v] {
			return fmt.Errorf("param %s: %s is named twice", p.GetName(), n.GetValue())
		}
		seen[v] = true
	}
	for _, rest := range []string{p.GetDefault(), p.GetPlaceholder()} {
		if v, err := strconv.ParseFloat(rest, 64); err == nil && v < p.GetMin() && !seen[v] {
			return fmt.Errorf("param %s: it rests on %s, below its scale, which needs a name", p.GetName(), rest)
		}
	}
	return nil
}

// List returns all built-in and registered custom runtimes ordered by ID.
func (r *Registry) List() []Runtime {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.custom) == 0 {
		return append([]Runtime(nil), r.list...)
	}
	out := make([]Runtime, 0, len(r.list)+len(r.custom))
	out = append(out, r.list...)
	for _, rt := range r.custom {
		out = append(out, rt)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID() < out[j].ID() })
	return out
}

// IsBuiltIn reports whether id belongs to a compiled built-in runtime.
func (r *Registry) IsBuiltIn(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, ok := r.byID[id]
	return ok
}

// SetCustom registers or updates a dynamic custom runtime in the registry.
func (r *Registry) SetCustom(rt Runtime) error {
	if err := validateRuntime(rt); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, builtIn := r.byID[rt.ID()]; builtIn {
		return fmt.Errorf("%w: runtime id %q is reserved by a built-in runtime", ErrParam, rt.ID())
	}
	if r.custom == nil {
		r.custom = map[string]Runtime{}
	}
	r.custom[rt.ID()] = rt
	return nil
}

// DeleteCustom removes a dynamic custom runtime from the registry.
func (r *Registry) DeleteCustom(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.custom, id)
}

// Returns the runtime's bit by registry order, or zero if unknown or opaque custom.
func (r *Registry) Bit(id string) uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for i, rt := range r.list {
		if rt.ID() == id {
			if IsOpaque(rt) {
				return 0
			}
			return 1 << uint(i)
		}
	}
	return 0
}

// Returns runtimes in the mask, ordered by ID.
func (r *Registry) Named(mask uint32) []Runtime {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []Runtime
	for i, rt := range r.list {
		if !IsOpaque(rt) && mask&(1<<uint(i)) != 0 {
			out = append(out, rt)
		}
	}
	return out
}

// Returns runtimes supporting the format and model kind, independent of host support.
func (r *Registry) Mask(formatID string, kind v1.ModelKind) uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var mask uint32
	for i, rt := range r.list {
		if !IsOpaque(rt) && Accepts(rt, formatID, kind) {
			mask |= 1 << uint(i)
		}
	}
	return mask
}

// Returns runtimes that list themselves for a described model, independent of host support.
func (r *Registry) MaskFor(formatID string, d *v1.Descriptor) uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var mask uint32
	for i, rt := range r.list {
		if !IsOpaque(rt) && Loads(rt, formatID, d) {
			mask |= 1 << uint(i)
		}
	}
	return mask
}

// Returns runtimes supporting any listed format for any of the kinds a model is. Unknown model kinds return zero.
func (r *Registry) MaskOf(formatIDs []string, kinds ...v1.ModelKind) uint32 {
	var mask uint32
	for _, kind := range kinds {
		if kind == v1.ModelKind_MODEL_KIND_UNSPECIFIED {
			continue
		}
		for _, id := range formatIDs {
			mask |= r.Mask(id, kind)
		}
	}
	return mask
}

// Builds API status including runtime mask bits.
func (r *Registry) Status(rt Runtime, profile *v1.HostProfile) *v1.RuntimeStatus {
	st := Status(rt, profile)
	st.Runtime.Bit = r.Bit(rt.ID())
	return st
}

// Returns one runtime by id
func (r *Registry) Get(id string) (Runtime, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if rt, ok := r.byID[id]; ok {
		return rt, nil
	}
	if rt, ok := r.custom[id]; ok {
		return rt, nil
	}
	return nil, fmt.Errorf("%w %q", ErrUnknownRuntime, id)
}

// Returns the server API flavor, defaulting to OpenAI for unknown runtimes.
func (r *Registry) API(id string) v1.ApiFlavor {
	if r != nil {
		if rt, err := r.Get(id); err == nil && rt.API() != v1.ApiFlavor_API_FLAVOR_UNSPECIFIED {
			return rt.API()
		}
	}
	return v1.ApiFlavor_API_FLAVOR_OPENAI
}

// Every runtime nebu ships
func All() []Runtime {
	return append([]Runtime{LlamaCpp{}, AudioCpp{}, VLLM{}, VLLMOmni{}, SGLang{}, SGLangOmni{}, NeMo{}, SDCpp{}, Hear{}, Custom{}}, relays()...)
}

// A runtime that names the architectures of its own files, as a GGUF header gives them.
type ArchOwner interface {
	Architectures() []string
}

// A runtime whose server loads files of its own architectures and no others.
type ArchLoader interface {
	ArchOwner
	OwnAlone()
}

// A runtime that determines model compatibility from descriptor metadata.
type DescriptorLoader interface {
	Loads(formatID string, d *v1.Descriptor) bool
}

// A runtime that names the files of a model's repository its server loads beside the one a launch gives it.
type Besider interface {
	Beside(in *v1.Install, repo, at string) []string
}

// A runtime whose models a catalog files under one task and tags with one of the names given.
type Catalogued interface {
	Catalog() (task string, tags []string)
}

// The catalog task of models that transcribe.
const TaskTranscription = "automatic-speech-recognition"

// A runtime that selects which stored companion artifacts (e.g. VAE, text encoders, audio tokenizers)
// a launch of stored with params will actually read.
type CompanionPicker interface {
	PickCompanions(stored *v1.StoredModel, params map[string]string, companions []*v1.StoredModel) []*v1.StoredModel
}

// CompanionsFor returns the subset of stored companions a runtime needs to launch stored with params.
// Runtimes that do not implement CompanionPicker default to same-repo component artifacts.
func CompanionsFor(rt Runtime, stored *v1.StoredModel, params map[string]string, companions []*v1.StoredModel) []*v1.StoredModel {
	if picker, ok := rt.(CompanionPicker); ok {
		return picker.PickCompanions(stored, params, companions)
	}
	var out []*v1.StoredModel
	for _, c := range companions {
		if c.GetDescriptor_().GetKind() == v1.ModelKind_MODEL_KIND_COMPONENT &&
			c.GetSourceId() == stored.GetSourceId() && c.GetRepo() == stored.GetRepo() {
			out = append(out, c)
		}
	}
	return out
}

// A runtime that serves models of more kinds than its own, its own first.
type KindServer interface {
	Kinds() []v1.ModelKind
}

// Kinds is every kind of model a runtime serves: the ones it names, else its own alone.
func Kinds(rt Runtime) []v1.ModelKind {
	if k, ok := rt.(KindServer); ok {
		return k.Kinds()
	}
	return []v1.ModelKind{rt.Kind()}
}

// A runtime that reads the kinds of a file of its own architecture from the file's header, none when the header
// does not say.
type HeaderKinder interface {
	HeaderKinds(header map[string]string) []v1.ModelKind
}

// ArchKinds is what a file of each architecture a runtime names as its own is, by its header: what the runtime reads
// of it, else the runtime's own kind.
func (r *Registry) ArchKinds() map[string]func(header map[string]string) []v1.ModelKind {
	out := map[string]func(map[string]string) []v1.ModelKind{}
	for _, rt := range r.list {
		a, ok := rt.(ArchOwner)
		if !ok {
			continue
		}
		kinds := func(header map[string]string) []v1.ModelKind {
			if h, ok := rt.(HeaderKinder); ok {
				if got := h.HeaderKinds(header); len(got) > 0 {
					return got
				}
			}
			return []v1.ModelKind{rt.Kind()}
		}
		for _, arch := range a.Architectures() {
			out[arch] = kinds
		}
	}
	return out
}

// LoadsParts reports whether a runtime that lists itself for a model loads its repository as published: the
// files kept beside the model, which the runtime does not name itself.
func (r *Registry) LoadsParts(formatID string, d *v1.Descriptor) bool {
	for _, rt := range r.list {
		if _, names := rt.(Besider); names || !Loads(rt, formatID, d) {
			continue
		}
		for _, role := range rt.Roles(v1.Shape_SHAPE_SOLO) {
			if role.Files == FilesParts {
				return true
			}
		}
	}
	return false
}

// Loads reports whether a runtime lists itself for a described model. It orders and lists runtimes and refuses none.
func Loads(rt Runtime, formatID string, d *v1.Descriptor) bool {
	if IsOpaque(rt) {
		return false
	}
	if loader, ok := rt.(DescriptorLoader); ok {
		return loader.Loads(formatID, d)
	}
	if !slices.ContainsFunc(descriptor.Kinds(d), func(kind v1.ModelKind) bool { return Accepts(rt, formatID, kind) }) {
		return false
	}
	if a, ok := rt.(ArchLoader); ok {
		return slices.Contains(a.Architectures(), d.GetArchitecture())
	}
	return true
}

// AcceptsFormat reports whether rt can launch a stored model with formatID.
// Opaque custom runtimes accept every format, including empty and raw.
func AcceptsFormat(rt Runtime, formatID string) bool {
	if IsOpaque(rt) || formatID == "" {
		return true
	}
	return slices.Contains(rt.Formats(), formatID)
}

// Matches the format and a model kind the runtime serves. Standalone components cannot be served.
func Accepts(rt Runtime, formatID string, kind v1.ModelKind) bool {
	if IsOpaque(rt) {
		return false
	}
	if !slices.Contains(rt.Formats(), formatID) {
		return false
	}
	if kind == v1.ModelKind_MODEL_KIND_UNSPECIFIED {
		kind = v1.ModelKind_MODEL_KIND_LANGUAGE
	}
	return slices.Contains(Kinds(rt), kind)
}

// Checks host requirements.
func Compatible(rt Runtime, profile *v1.HostProfile) (bool, []string) {
	unmet := rt.Unmet(profile)
	return len(unmet) == 0, unmet
}

// Returns unique build recipe IDs in order.
func RecipeIDs(rt Runtime) []string {
	var out []string
	for _, m := range rt.Methods() {
		if m.RecipeID != "" && !slices.Contains(out, m.RecipeID) {
			out = append(out, m.RecipeID)
		}
	}
	return out
}

// One install method by id
func MethodOf(rt Runtime, id string) (Method, error) {
	for _, m := range rt.Methods() {
		if m.ID == id {
			return m, nil
		}
	}
	return Method{}, fmt.Errorf("%w: %s has no install method %q", ErrParam, rt.ID(), id)
}

// Returns builds supported by the host, in rule order.
func (m Method) HostRules(profile *v1.HostProfile) []PrebuiltRule {
	var out []PrebuiltRule
	for _, r := range m.Rules {
		if r.Applies(profile) {
			out = append(out, r)
		}
	}
	return out
}

// One prebuilt rule by id
func (m Method) Rule(id string) (PrebuiltRule, error) {
	for _, r := range m.Rules {
		if r.ID == id {
			return r, nil
		}
	}
	return PrebuiltRule{}, fmt.Errorf("%w: install method %s has no build %q", ErrParam, m.ID, id)
}

// A runtime as the API describes it
func Describe(rt Runtime) *v1.Runtime {
	out := &v1.Runtime{
		Id:           rt.ID(),
		Name:         rt.Name(),
		Description:  rt.Description(),
		Formats:      rt.Formats(),
		Kind:         rt.Kind(),
		Kinds:        Kinds(rt),
		Api:          rt.API(),
		Requirements: rt.Requirements(),
		Params:       rt.Params(),
		Remote:       rt.Remote(),
		Custom:       IsOpaque(rt),
	}
	for _, m := range rt.Methods() {
		out.Methods = append(out.Methods, &v1.InstallMethod{Id: m.ID, Description: m.Description, Kind: m.Kind, Binaries: m.Binaries, Releases: m.Releases, RecipeId: m.RecipeID})
	}
	return out
}

// Builds status for API responses
func Status(rt Runtime, profile *v1.HostProfile) *v1.RuntimeStatus {
	ok, unmet := Compatible(rt, profile)
	return &v1.RuntimeStatus{Runtime: Describe(rt), Compatible: ok, Unmet: unmet}
}

// Typed values of the params a launch sets, a param left unset holding none so no flag carries it
func Resolve(rt Runtime, overrides map[string]string) (estimate.Params, error) {
	return typed(rt, overrides, false)
}

// What a plan reckons with, the set values over what the runtime keeps by itself for each param left unset
func Assume(rt Runtime, overrides map[string]string) (estimate.Params, error) {
	return typed(rt, overrides, true)
}

// Converts the overrides a runtime knows, an empty or auto one counting as unset, over each param's default when
// assumed. An override named env.NAME is an environment variable of the server process, which any runtime takes
func typed(rt Runtime, overrides map[string]string, assumed bool) (estimate.Params, error) {
	params := rt.Params()
	out := make(estimate.Params, len(params))
	byName := map[string]*v1.Param{}
	for _, p := range params {
		byName[p.GetName()] = p
		if !assumed {
			continue
		}
		v, err := convert(p, p.GetDefault())
		if err != nil {
			return nil, err
		}
		out[p.GetName()] = v
	}
	for name, raw := range overrides {
		p, ok := byName[name]
		if !ok {
			if variable, named := envParam(name); named {
				if err := checkEnv(variable, raw); err != nil {
					return nil, err
				}
				if raw != "" {
					out[name] = raw
				}
				continue
			}
			if r, retires := rt.(Retirer); retires && slices.Contains(r.Retired(), name) {
				continue
			}
			return nil, fmt.Errorf("%w: unknown param %q for runtime %s", ErrParam, name, rt.ID())
		}
		if unset(p, raw) {
			continue
		}
		v, err := convert(p, raw)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrParam, err)
		}
		out[name] = v
	}
	return out, nil
}

// Whether a raw value leaves its param unset, empty text for any and auto for a solved one
func unset(p *v1.Param, raw string) bool {
	raw = strings.TrimSpace(raw)
	return raw == "" || p.GetSolved() && strings.EqualFold(raw, Auto)
}

// The param a launch sets to false to keep Claude Code's billing header in the prompts the gateway rewrites for it
const ParamStripBillingHeader = "strip_billing_header"

// A runtime naming params it took once and now sets itself, which a stored launch may still carry
type Retirer interface {
	Retired() []string
}

// A runtime whose launch can run a chat template other than the one its model carries
type TemplateOverrider interface {
	// What the recorded params run in the model's template's place, as text or as a file, both empty when nothing
	TemplateOverride(params map[string]string) (text, file string)
}

// A runtime whose install says what its speech endpoint takes.
type InstallSpeech interface {
	InstallSpeech(in *v1.Install, t *SpeechTraits)
}

// A runtime whose install names the values some params take.
type InstallChoices interface {
	Choices(in *v1.Install) map[string][]string
}

// InstallParamFlags exposes install-specific CLI flag spellings for parameters whose flags changed across revisions.
type InstallParamFlags interface {
	ParamFlags(in *v1.Install) map[string]string
}

// ParamsForInstall returns a cloned copy of rt's parameters overlaid with install-specific choices and flag spellings.
func ParamsForInstall(rt Runtime, in *v1.Install) []*v1.Param {
	base := rt.Params()
	out := make([]*v1.Param, len(base))
	for i, p := range base {
		out[i] = proto.Clone(p).(*v1.Param)
	}
	if in == nil {
		return out
	}
	var choices map[string][]string
	if ic, ok := rt.(InstallChoices); ok {
		choices = ic.Choices(in)
	}
	var flags map[string]string
	if pf, ok := rt.(InstallParamFlags); ok {
		flags = pf.ParamFlags(in)
	}
	for _, p := range out {
		if c, ok := choices[p.GetName()]; ok && len(c) > 0 {
			p.Choices = slices.Clone(c)
		}
		if f, ok := flags[p.GetName()]; ok && f != "" {
			p.Flag = f
		}
	}
	return out
}

// A runtime whose server cannot bind port zero and must be given a reserved port.
type PortNamer interface {
	NamesPort() bool
}

const CapabilityTranscription = "transcription"

type AudioServer interface {
	Audio(params map[string]string, inv *v1.RuntimeInventory) (caps []string, chats bool)
}

// Marks a string parameter as a comma separated list of files, each written the way the list says
func fileList(p *v1.Param, list v1.ParamList) *v1.Param {
	p.List = list
	return p
}

// Names the scaled list that takes this file list's files given a scale, so one control fills both
func scaledIn(scaled string, p *v1.Param) *v1.Param {
	p.ScaledIn = scaled
	return p
}

// Sets the text an empty control shows for what the runtime keeps unset
func placeholder(text string, p *v1.Param) *v1.Param {
	p.Placeholder = text
	return p
}

// Names a numeric value that stands for a state, which a form shows by the name and keeps off its scale
func named(value, label string, p *v1.Param) *v1.Param {
	p.Names = append(p.Names, &v1.ParamName{Value: value, Label: label})
	return p
}

// Merges parameter maps, with later values taking precedence.
func Merge(layers ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, l := range layers {
		for k, v := range l {
			out[k] = v
		}
	}
	return out
}

// A plan's text for a param as the typed value a launch holds
func Value(p *v1.Param, raw string) (any, error) { return convert(p, raw) }

func convert(p *v1.Param, raw string) (any, error) {
	raw = strings.TrimSpace(raw)
	if p.GetSolved() && (raw == "" || strings.EqualFold(raw, Auto)) {
		return Auto, nil
	}
	if p.GetType() == v1.ParamType_PARAM_TYPE_PATH && strings.EqualFold(raw, None) {
		return None, nil
	}
	// An empty number is unset, so no flag carries it and the runtime keeps its own default
	numeric := p.GetType() == v1.ParamType_PARAM_TYPE_INT || p.GetType() == v1.ParamType_PARAM_TYPE_FLOAT
	if numeric && raw == "" {
		return nil, nil
	}
	switch p.GetType() {
	case v1.ParamType_PARAM_TYPE_INT:
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("param %s: %w", p.GetName(), err)
		}
		return n, nil
	case v1.ParamType_PARAM_TYPE_FLOAT:
		f, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return nil, fmt.Errorf("param %s: %w", p.GetName(), err)
		}
		return f, nil
	case v1.ParamType_PARAM_TYPE_BOOL:
		if raw == "" {
			return false, nil
		}
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return nil, fmt.Errorf("param %s: %w", p.GetName(), err)
		}
		return b, nil
	}
	return raw, nil
}

// Converts parameters to flags or environment variables. Skips empty strings, unresolved auto
// values, and paths set to none. True flags stand alone, and flags ending in = join their values.
func Flags(params []*v1.Param, values estimate.Params) (args []string, env map[string]string, emitted map[string]string) {
	env = map[string]string{}
	emitted = map[string]string{}
	for _, p := range params {
		value, ok := values[p.GetName()]
		if !ok {
			continue
		}
		var text string
		switch v := value.(type) {
		case nil:
			continue
		case string:
			if p.GetSolved() && v == Auto {
				continue
			}
			if v == "" || p.GetType() == v1.ParamType_PARAM_TYPE_PATH && v == None {
				continue
			}
			text = v
		case bool:
			text = strconv.FormatBool(v)
		default:
			text = fmt.Sprint(v)
		}
		emitted[p.GetName()] = text
		b, isBool := value.(bool)
		if p.GetEnv() != "" {
			// A switch is exported only when on, since a variable set to anything is set.
			if !isBool {
				env[p.GetEnv()] = text
			} else if b {
				env[p.GetEnv()] = "1"
			}
		}
		if p.GetFlag() == "" {
			continue
		}
		if isBool {
			if b {
				args = append(args, p.GetFlag())
			}
			continue
		}
		if strings.HasSuffix(p.GetFlag(), "=") {
			args = append(args, p.GetFlag()+text)
		} else {
			args = append(args, p.GetFlag(), text)
		}
	}
	return args, env, emitted
}

// Values of a switch a runtime spells as --flag and --no-flag, empty leaving its own default
var switchChoices = []string{"", "on", "off"}

// Flags of on or off switches spelled --flag and --no-flag, by param name in sorted order, each
// value removed from the params so the plain flags skip it
func switchFlags(p estimate.Params, flags map[string]string) ([]string, map[string]string) {
	names := make([]string, 0, len(flags))
	for name := range flags {
		names = append(names, name)
	}
	sort.Strings(names)
	var args []string
	emitted := map[string]string{}
	for _, name := range names {
		flag := flags[name]
		switch v := strings.ToLower(strings.TrimSpace(p.Str(name))); v {
		case "on", "true", "1":
			args = append(args, flag)
			emitted[name] = "on"
		case "off", "false", "0":
			args = append(args, "--no"+strings.TrimPrefix(flag, "-"))
			emitted[name] = "off"
		}
		delete(p, name)
	}
	return args, emitted
}

// Whether a switch param is on, by its value or by the default given for an unset one
func switchOn(p estimate.Params, name string, unset bool) bool {
	switch strings.ToLower(strings.TrimSpace(p.Str(name))) {
	case "on", "true", "1":
		return true
	case "off", "false", "0":
		return false
	}
	return unset
}

// Returns assigned device IDs or driver indexes for the vendor, separated by commas.
func visible(devices []*v1.Device, vendor string, byIndex bool) string {
	var out []string
	for _, d := range devices {
		if vendor != "" && d.GetVendor() != vendor {
			continue
		}
		if vendor == "" && d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU {
			continue
		}
		if byIndex {
			if i := d.GetFacts()["index"]; i != "" {
				out = append(out, i)
			}
			continue
		}
		out = append(out, d.GetId())
	}
	return strings.Join(out, ",")
}

// Sets nonempty device restrictions. Empty leaves all devices visible.
func setEnv(env map[string]string, key, value string) {
	if value != "" {
		env[key] = value
	}
}

// Disables accelerators for host memory placement.
func hideDevices(env map[string]string) {
	env["CUDA_VISIBLE_DEVICES"] = ""
	env["ROCR_VISIBLE_DEVICES"] = ""
}

// Parses a number and unit following a log phrase, such as 5123.45 MiB.
func bytesAfter(line, phrase string) (uint64, bool) {
	i := strings.Index(line, phrase)
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(line[i+len(phrase):])
	if len(fields) < 2 {
		return 0, false
	}
	n, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, false
	}
	unit := strings.ToLower(strings.TrimRight(fields[1], ",.;)"))
	mult := map[string]float64{"b": 1, "kb": 1 << 10, "kib": 1 << 10, "mb": 1 << 20, "mib": 1 << 20, "gb": 1 << 30, "gib": 1 << 30, "tb": 1 << 40, "tib": 1 << 40}[unit]
	if mult == 0 {
		return 0, false
	}
	return uint64(n * mult), true
}

// Measurements summed by key, preserving the first matching line.
type measurements struct {
	byKey map[string]*v1.Measurement
	list  []*v1.Measurement
}

func (m *measurements) add(key string, bytes uint64, line string) {
	m.entry(key, line).Bytes += bytes
}

// Records a reading that stands alone, the latest line replacing an earlier one
func (m *measurements) set(key string, bytes uint64, line string) {
	ms := m.entry(key, line)
	ms.Bytes, ms.Line = bytes, line
}

func (m *measurements) entry(key, line string) *v1.Measurement {
	if m.byKey == nil {
		m.byKey = map[string]*v1.Measurement{}
	}
	ms, ok := m.byKey[key]
	if !ok {
		ms = &v1.Measurement{Key: key, Line: line}
		m.byKey[key] = ms
		m.list = append(m.list, ms)
	}
	return ms
}

// Returns the first dotted version in command output.
func versionField(output string) (string, bool) {
	for _, f := range strings.Fields(output) {
		f = strings.Trim(f, "(),")
		// A warning printed ahead of the version carries the time it was logged, 04:10:38.633000, which no version reads as
		if f != "" && f[0] >= '0' && f[0] <= '9' && strings.Contains(f, ".") && !strings.ContainsAny(f, ":/") {
			return f, true
		}
	}
	return "", false
}

// The span a param's slider draws, a zero max leaving it a plain box
func bounds(name string, min, max, step float64) *v1.ParamState {
	return &v1.ParamState{Name: name, Min: min, Max: max, Step: step}
}
