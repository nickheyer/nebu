package runtimes

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/formats"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// FactBench is the install fact holding the path to the llama-bench binary.
	FactBench = "bench"
	// FactSpecTypes is the install fact listing comma-separated --spec-type values from llama-server --help.
	FactSpecTypes = "spec_types"
	// FactFeatures is the install fact listing comma-separated compiled backend and CPU ISA features.
	FactFeatures = "features"
	// FactMoeCacheFit is the install fact recording the --moe-cache-fit flag spelling.
	FactMoeCacheFit = "moe_cache_fit"
	// FactMoeCacheCPUShare is the install fact recording the --moe-cache-cpu-share flag spelling.
	FactMoeCacheCPUShare = "moe_cache_cpu_share"
	// FactMmprojDevice is the install fact recording the --mmproj-device flag spelling.
	FactMmprojDevice = "mmproj_device"
	// FactChonkCaps is the install fact listing comma-separated chonk.cpp capabilities.
	FactChonkCaps = "chonk_caps"
)

var (
	_ InstallChoices    = LlamaCpp{}
	_ InstallParamFlags = LlamaCpp{}
)

// Install facts the llama.cpp shapes and flags depend on, the rpc server beside llama-server
// and the spelling its help lists for each flag that has been renamed across builds
const (
	factRPC         = "rpc"
	factRPCFlag     = "rpc_flag"
	factDraftDevice = "draft_device"
	factDraftModel  = "draft_model"
	factDraftMax    = "draft_max"
	factSlotSave    = "slot_save"
	factFitFlag     = "fit_flag"
	factSlotsFlag   = "slots_flag"
	factLoadMode    = "load_mode"
	// The draft model flags that were renamed when the speculative options took the spec prefix
	factDraftMin          = "draft_min"
	factDraftPMin         = "draft_p_min"
	factDraftPSplit       = "draft_p_split"
	factDraftLayers       = "draft_layers"
	factDraftCacheK       = "draft_cache_k"
	factDraftCacheV       = "draft_cache_v"
	factDraftThreads      = "draft_threads"
	factDraftThreadsBatch = "draft_threads_batch"
	factDraftCPUMoE       = "draft_cpu_moe"
	factDraftNCPUMoE      = "draft_n_cpu_moe"
	factDraftOverride     = "draft_override_tensor"
	// The flags whose removal the launch must know, a build without them taking the older form
	factNoMmap   = "no_mmap"
	factMlock    = "mlock"
	factMoeCache = "moe_cache"
)

// The spellings each flag has had across builds, newest first, what the help probe looks for
var llamaFlags = map[string][]string{
	factRPCFlag:           {"--rpc"},
	factDraftDevice:       {"--spec-draft-device", "--device-draft"},
	factDraftModel:        {"--spec-draft-model", "--model-draft"},
	factDraftMax:          {"--spec-draft-n-max", "--draft-max"},
	factDraftMin:          {"--spec-draft-n-min", "--draft-min"},
	factDraftPMin:         {"--spec-draft-p-min", "--draft-p-min"},
	factDraftPSplit:       {"--spec-draft-p-split", "--draft-p-split"},
	factDraftLayers:       {"--spec-draft-ngl", "--n-gpu-layers-draft"},
	factDraftCacheK:       {"--spec-draft-type-k", "--cache-type-k-draft"},
	factDraftCacheV:       {"--spec-draft-type-v", "--cache-type-v-draft"},
	factDraftThreads:      {"--spec-draft-threads", "--threads-draft"},
	factDraftThreadsBatch: {"--spec-draft-threads-batch", "--threads-batch-draft"},
	factDraftCPUMoE:       {"--spec-draft-cpu-moe", "--cpu-moe-draft"},
	factDraftNCPUMoE:      {"--spec-draft-n-cpu-moe", "--n-cpu-moe-draft"},
	factDraftOverride:     {"--spec-draft-override-tensor", "--override-tensor-draft"},
	factSlotSave:          {"--slot-save-path"},
	factFitFlag:           {"--fit"},
	factSlotsFlag:         {"--slots"},
	factLoadMode:          {"--load-mode", "--direct-io"},
	factNoMmap:            {"--no-mmap"},
	factMlock:             {"--mlock"},
	factMoeCache:          {"--moe-cache-mib"},
	FactMoeCacheFit:       {"--moe-cache-fit"},
	FactMoeCacheCPUShare:  {"--moe-cache-cpu-share"},
	FactMmprojDevice:      {"--mmproj-device"},
}

// A flag as the install's help spelled it, the newest spelling when the help was not read
func flagOf(in *v1.Install, key string) string {
	if f := strings.TrimSpace(in.GetFacts()[key]); f != "" {
		return f
	}
	return llamaFlags[key][0]
}

// The rpc server names ggml ships it under, beside the runtime's own binary
var rpcServerNames = []string{"rpc-server", "ggml-rpc-server", "llama-rpc-server"}

// Paths an rpc server would sit at beside a binary
func rpcServerCandidates(in Install) []string {
	dir := filepath.Dir(in.Path)
	var out []string
	for _, name := range rpcServerNames {
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		out = append(out, filepath.Join(dir, name))
	}
	return out
}

// benchCandidates returns paths inside the install artifact directory where llama-bench may reside.
func benchCandidates(in Install) []string {
	return toolCandidatesInArtifact(in, "llama-bench")
}

// toolCandidatesInArtifact returns unique candidate paths for name inside the install artifact directory.
func toolCandidatesInArtifact(in Install, name string) []string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var out []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return
		}
		cand := filepath.Join(filepath.Clean(dir), name)
		if !slices.Contains(out, cand) {
			out = append(out, cand)
		}
	}
	if strings.TrimSpace(in.Path) != "" {
		add(filepath.Dir(in.Path))
	}
	if strings.TrimSpace(in.Dir) != "" {
		add(in.Dir)
	}
	return out
}

// BenchTool returns the probed path to the install's llama-bench binary, or empty when absent.
func (LlamaCpp) BenchTool(in *v1.Install) string {
	return strings.TrimSpace(in.GetFacts()[FactBench])
}

// Choices returns install-specific parameter choices parsed from llama-server help output.
func (LlamaCpp) Choices(in *v1.Install) map[string][]string {
	if in == nil || len(in.GetFacts()) == 0 {
		return nil
	}
	var out map[string][]string
	if raw := strings.TrimSpace(in.GetFacts()[FactSpecTypes]); raw != "" {
		var specTypes []string
		for _, item := range strings.Split(raw, ",") {
			if item = strings.TrimSpace(item); item != "" {
				specTypes = append(specTypes, item)
			}
		}
		if len(specTypes) > 0 {
			out = map[string][]string{"spec_type": specTypes}
		}
	}
	if !usesLoadModeFlag(in) && in.GetFacts()[factLoadMode] != "--direct-io" {
		if out == nil {
			out = map[string][]string{}
		}
		modes := make([]string, 0, len(llamaLoadModes))
		for _, m := range llamaLoadModes {
			if m != "dio" {
				modes = append(modes, m)
			}
		}
		out["load_mode"] = modes
	}
	return out
}

// ParamFlags returns install-specific CLI flag spellings derived from probed llama-server facts.
func (LlamaCpp) ParamFlags(in *v1.Install) map[string]string {
	if in == nil || len(in.GetFacts()) == 0 {
		return nil
	}
	if usesLoadModeFlag(in) {
		return map[string]string{"load_mode": "--load-mode"}
	}
	var legacy []string
	if has(in, factNoMmap) {
		legacy = append(legacy, in.GetFacts()[factNoMmap])
	}
	if has(in, factMlock) {
		legacy = append(legacy, in.GetFacts()[factMlock])
	}
	if in.GetFacts()[factLoadMode] == "--direct-io" {
		legacy = append(legacy, "--direct-io")
	}
	if len(legacy) == 0 {
		return nil
	}
	return map[string]string{"load_mode": strings.Join(legacy, " / ")}
}

// SupportsFlag reports whether in's probed help output recorded a flag spelling for factKey.
func SupportsFlag(in *v1.Install, factKey string) bool {
	return has(in, factKey)
}

// InstallHasChonkCap reports whether in records capability in FactChonkCaps.
func InstallHasChonkCap(in *v1.Install, capability string) bool {
	want := strings.ToLower(strings.TrimSpace(capability))
	if want == "" {
		return false
	}
	for _, item := range strings.Split(in.GetFacts()[FactChonkCaps], ",") {
		if strings.ToLower(strings.TrimSpace(item)) == want {
			return true
		}
	}
	return false
}

// IsChonkCapable reports whether in is a chonk.cpp-capable build via origin,
// probed capabilities, or applied patch facts.
func IsChonkCapable(in *v1.Install) bool {
	if in == nil {
		return false
	}
	if strings.Contains(strings.ToLower(in.GetOrigin()), "chonk") {
		return true
	}
	for _, c := range []string{"chonk", "prefetch", "graph_cache", "cache_fill"} {
		if InstallHasChonkCap(in, c) {
			return true
		}
	}
	for _, patch := range strings.FieldsFunc(in.GetFacts()["patches"], func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n'
	}) {
		p := strings.ToLower(strings.TrimSpace(patch))
		if strings.HasPrefix(p, "chonk-") || strings.Contains(p, "llama-mmap-prefetch") {
			return true
		}
	}
	return false
}

// Probes recording whether this build ships helper tools, how its help spells renamed flags, which
// speculative methods it supports, llama-bench capabilities, and which CPU/backend features it reports on --version.
func llamaShapeProbes() []Probe {
	return []Probe{
		{Key: factRPC, Files: rpcServerCandidates},
		{Key: factFitParams, Files: fitParamsCandidates},
		{Key: FactBench, Files: benchCandidates},
		llamaHelpProbe(),
		llamaBenchHelpProbe(),
		{Key: FactFeatures, Args: []string{"--version"}, Parse: parseFeatures},
	}
}

// Probes llama-bench --help independently from llama-server using only binaries inside the install directory.
func llamaBenchHelpProbe() Probe {
	return Probe{
		Key:  FactBenchCaps,
		Keys: []string{FactBenchCaps, FactBenchLoadMode},
		Command: func(in Install) string {
			return resolveArtifactBinary(in, "llama-bench")
		},
		Args: []string{"--help"},
		Facts: func(out string) map[string]string {
			caps := ParseBenchHelp(out)
			if caps == nil || len(caps.Flags) == 0 {
				return nil
			}
			facts := map[string]string{
				FactBenchCaps: EncodeBenchCapabilities(caps),
			}
			if summary := caps.LoadModeSummary(); summary != "" {
				facts[FactBenchLoadMode] = summary
			}
			return facts
		},
	}
}

// Reads every renamed flag spelling, --spec-type values, and chonk capabilities from one --help invocation.
func llamaHelpProbe() Probe {
	base := helpProbe([]string{"--help"}, llamaFlags)
	keys := append(append([]string(nil), base.Keys...), FactSpecTypes, FactChonkCaps)
	sort.Strings(keys)
	return Probe{
		Key:  keys[0],
		Keys: keys,
		Args: base.Args,
		Facts: func(out string) map[string]string {
			facts := base.Facts(out)
			if types := parseSpecTypes(out); len(types) > 0 {
				facts[FactSpecTypes] = strings.Join(types, ",")
			}
			if caps := parseChonkCaps(out); len(caps) > 0 {
				facts[FactChonkCaps] = strings.Join(caps, ",")
			}
			return facts
		},
	}
}

func parseChonkCaps(out string) []string {
	found := map[string]bool{}
	lower := strings.ToLower(out)
	if listsFlag(out, "--moe-cache-fit") {
		found["moe_cache_fit"] = true
	}
	if listsFlag(out, "--moe-cache-cpu-share") {
		found["moe_cache_cpu_share"] = true
	}
	if listsFlag(out, "--mmproj-device") {
		found["mmproj_device"] = true
	}
	if listsFlag(out, "--pin-experts") || strings.Contains(out, "LLAMA_MOE_PIN_EXPERTS") {
		found["pin_experts"] = true
	}
	if listsFlag(out, "--disk-stream") || strings.Contains(out, "LLAMA_MOE_CACHE_WILLNEED") {
		found["disk_stream"] = true
	}
	if strings.Contains(out, "LLAMA_CHONK_MOE_PREFETCH") || strings.Contains(out, "LLAMA_NEMOCHONK_MOE_PREFETCH") || strings.Contains(lower, "chonk-prefetch") {
		found["prefetch"] = true
	}
	if strings.Contains(out, "LLAMA_CHONK_GRAPH_CACHE") || strings.Contains(out, "LLAMA_CUDA_GRAPH_SLOTS") {
		found["graph_cache"] = true
	}
	if strings.Contains(out, "LLAMA_MOE_CACHE_FILL_CTAS") || strings.Contains(out, "LLAMA_MOE_CACHE_BORROW") || strings.Contains(out, "LLAMA_MOE_CACHE_MAX_IN_GRAPH") {
		found["cache_fill"] = true
	}
	if strings.Contains(out, "LLAMA_MOE_PREFILL_STREAM") {
		found["prefill_stream"] = true
	}
	if strings.Contains(out, "LLAMA_MOE_CACHE_SPLIT_JOIN") {
		found["split_join"] = true
	}
	if strings.Contains(out, "LLAMA_MOE_CACHE_STATS") {
		found["moe_cache_stats"] = true
	}
	if strings.Contains(out, "LLAMA_CHONK_PROFILE") {
		found["chonk_profile"] = true
	}
	if strings.Contains(out, "LLAMA_NEMOCHONK_GDP3") {
		found["gdp3"] = true
	}
	if strings.Contains(out, "LLAMA_SPEC_VERIFY_BUCKETS") {
		found["spec_verify_buckets"] = true
	}
	if strings.Contains(out, "LLAMA_TARGET_GREEDY_ARGMAX") {
		found["target_greedy_argmax"] = true
	}
	if strings.Contains(out, "LLAMA_DRAFT_GPU_ARGMAX") {
		found["draft_gpu_argmax"] = true
	}
	if strings.Contains(lower, "chonk") {
		found["chonk"] = true
	}
	if len(found) == 0 {
		return nil
	}
	caps := make([]string, 0, len(found))
	for cap := range found {
		caps = append(caps, cap)
	}
	sort.Strings(caps)
	return caps
}

// A probe reading one help text for every flag spelling the map lists, the first listed
// spelling of each key winning, the keys of flags the help lacks left unset
func helpProbe(args []string, flags map[string][]string) Probe {
	keys := make([]string, 0, len(flags))
	for key := range flags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return Probe{Key: keys[0], Keys: keys, Args: args, Facts: func(out string) map[string]string {
		facts := map[string]string{}
		for _, key := range keys {
			for _, f := range flags[key] {
				if listsFlag(out, f) {
					facts[key] = f
					break
				}
			}
		}
		return facts
	}}
}

// Whether a help text lists a flag as a word of its own, not as the prefix of a longer one
func listsFlag(help, flag string) bool {
	for rest := help; ; {
		i := strings.Index(rest, flag)
		if i < 0 {
			return false
		}
		after := rest[i+len(flag):]
		if after == "" || !(after[0] == '-' || after[0] == '_' || after[0] >= 'a' && after[0] <= 'z' || after[0] >= '0' && after[0] <= '9') {
			return true
		}
		rest = after
	}
}

// Reports whether in accepts the unified --load-mode flag rather than legacy separate load flags.
func usesLoadModeFlag(in *v1.Install) bool {
	if in.GetFacts()[factLoadMode] == "--load-mode" {
		return true
	}
	return in.GetFacts()[factLoadMode] == "" && !has(in, factNoMmap) && !has(in, factMlock)
}

// LlamaLoadModeArgs returns the CLI flags that load weights with mode on install.
func LlamaLoadModeArgs(install *v1.Install, mode string) ([]string, error) {
	return loadModeArgs(install, mode)
}

// The arguments that load weights the way a load mode names on this build. A build listing
// --load-mode takes the mode itself. Older builds spell the modes as separate flags, direct io
// as --direct-io, mmap off as --no-mmap, and locking as --mlock, and take mmap and auto as
// their own default.
func loadModeArgs(in *v1.Install, mode string) ([]string, error) {
	if usesLoadModeFlag(in) {
		return []string{"--load-mode", mode}, nil
	}
	switch mode {
	case "auto", "mmap":
		return nil, nil
	case "dio":
		if in.GetFacts()[factLoadMode] != "--direct-io" {
			return nil, fmt.Errorf("%w: load_mode %q is not supported by this llama.cpp install (missing --load-mode and --direct-io)", ErrParam, mode)
		}
		return []string{"--direct-io"}, nil
	case "none":
		return []string{flagOf(in, factNoMmap)}, nil
	case "mlock":
		return []string{flagOf(in, factNoMmap), flagOf(in, factMlock)}, nil
	case "mmap+mlock":
		return []string{flagOf(in, factMlock)}, nil
	default:
		return nil, fmt.Errorf("%w: unsupported load_mode %q", ErrParam, mode)
	}
}

func (LlamaCpp) Shapes(in *v1.Install) []v1.Shape {
	out := []v1.Shape{v1.Shape_SHAPE_SOLO, v1.Shape_SHAPE_REPLICAS}
	if has(in, factRPC) || has(in, factRPCFlag) {
		out = append(out, v1.Shape_SHAPE_CHAIN)
		if has(in, factRPC) || (has(in, factDraftDevice) && has(in, factDraftModel)) {
			out = append(out, v1.Shape_SHAPE_DRAFT)
		}
	}
	if has(in, factSlotSave) {
		out = append(out, v1.Shape_SHAPE_RELAY)
	}
	return out
}

// A stage is a ggml rpc server: alive and answering one hello before the head launches
var rpcStageHealth = RoleHealth{Kind: HealthHello, Interval: time.Second, SlowAfter: 2 * time.Minute}

func (LlamaCpp) Roles(shape v1.Shape) []Role {
	switch shape {
	case v1.Shape_SHAPE_CHAIN, v1.Shape_SHAPE_DRAFT:
		return []Role{
			{Name: RoleStage, Phase: 1, Files: FilesNone, Health: rpcStageHealth, Listens: true, Single: true, Helper: true, ConnectsFrom: []string{RoleHead}},
			{Name: RoleHead, Phase: 2, Files: FilesWeights, Health: RoleHealth{Kind: HealthHTTP}, Head: true},
		}
	case v1.Shape_SHAPE_RELAY:
		return []Role{
			{Name: RolePrefill, Phase: 1, Files: FilesWeights, Health: RoleHealth{Kind: HealthHTTP}, Listens: true, ConnectsFrom: []string{RoleConductor}},
			{Name: RoleDecode, Phase: 1, Files: FilesWeights, Health: RoleHealth{Kind: HealthHTTP}, Listens: true, Head: true, ConnectsFrom: []string{RoleConductor}},
		}
	case v1.Shape_SHAPE_REPLICAS:
		return []Role{{Name: RoleReplica, Phase: 1, Files: FilesWeights, Health: RoleHealth{Kind: HealthHTTP}, Listens: true, Head: true, ConnectsFrom: []string{RoleConductor}}}
	case v1.Shape_SHAPE_SOLO:
		return []Role{{Name: RoleHead, Phase: 1, Files: FilesWeights, Health: RoleHealth{Kind: HealthHTTP}, Head: true}}
	}
	return nil
}

// The transport a llama.cpp seat negotiated. ggml's rpc transport names an upgrade or a failed
// upgrade outright; a connection that stayed on TCP because a peer had no RDMA device logs no
// line of its own, and is known from what follows the hello without an activation: a head
// allocating a model buffer on an rpc device, or a stage saving a streamed tensor to its cache
// after the connection it accepted last
func (LlamaCpp) Transport(lines []string) string {
	if t := transportOf(lines); t != "" {
		return t
	}
	for _, line := range lines {
		if strings.Contains(line, "RPC") && strings.Contains(line, " model buffer size = ") {
			return "sockets"
		}
		if strings.Contains(line, "] saved to '") {
			return "sockets"
		}
	}
	return ""
}

func (r LlamaCpp) LaunchSeat(in Launch) (*Command, error) {
	seat := in.Seat
	if seat == nil {
		return nil, fmt.Errorf("%w: a seat launch needs a seat block", ErrParam)
	}
	role, err := RoleOf(r, seat)
	if err != nil {
		return nil, err
	}
	facts := in.InstallRecord.GetFacts()
	switch role.Name {
	case RoleStage:
		return rpcServerCommand(in, facts[factRPC])
	case RoleHead:
		if seat.GetShape() == v1.Shape_SHAPE_SOLO {
			return r.Launch(in)
		}
		stages := peersOf(seat, RoleStage)
		if len(stages) == 0 {
			return nil, fmt.Errorf("%w: the head of a %s formation has no stage peers", ErrParam, shapeWord(seat.GetShape()))
		}
		in.Params = rpcLogged(in.Params)
		if seat.GetShape() == v1.Shape_SHAPE_DRAFT {
			return r.draftHead(in, stages, facts)
		}
		return r.chainHead(in, stages, facts)
	case RolePrefill, RoleDecode:
		if seat.GetSlotDir() == "" {
			return nil, fmt.Errorf("%w: a relay seat needs a slot directory for its saved caches", ErrParam)
		}
		cmd, err := r.Launch(exposedLaunch(in))
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(seat.GetSlotDir(), 0o755); err != nil {
			return nil, err
		}
		cmd.Args = append(cmd.Args, flagOf(in.InstallRecord, factSlotSave), seat.GetSlotDir())
		cmd.Params["slot_save_path"] = seat.GetSlotDir()
		return cmd, nil
	case RoleReplica:
		return r.Launch(exposedLaunch(in))
	}
	return nil, fmt.Errorf("%w: llama.cpp renders no command for role %s", ErrParam, role.Name)
}

// The log level at which llama.cpp prints the buffers it allocates on rpc devices
const llamaBufferLevel = 4

// Params logging at least the rpc buffers a head's transport is read from
func rpcLogged(p estimate.Params) estimate.Params {
	if p.Int("log_verbosity") >= llamaBufferLevel {
		return p
	}
	p = p.Clone()
	p["log_verbosity"] = int64(llamaBufferLevel)
	return p
}

// A launch bound to the mesh address when the seat is exposed
func exposedLaunch(in Launch) Launch {
	in.Host, in.Port = seatBind(in)
	return in
}

// The stage command: an rpc server on loopback or the mesh address, caching streamed tensors on
// disk, holding the seat's devices, with the threads it computes on, the host's core count unless
// the params say otherwise, and the graph workaround its param asks for
func rpcServerCommand(in Launch, bin string) (*Command, error) {
	if bin == "" {
		return nil, fmt.Errorf("%w: this install ships no rpc server beside its binary. Installs made by nebu, built or downloaded, include it, so reinstall llama.cpp from the Runtimes page", ErrParam)
	}
	if in.Seat.GetCacheDir() == "" {
		return nil, fmt.Errorf("%w: a stage needs a cache directory for the tensors the head streams", ErrParam)
	}
	host, port := seatBind(in)
	args := []string{"-H", host, "-p", strconv.Itoa(port), "-c"}
	pinned, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	devices, err := ggmlDevices(in.InstallRecord, pinned, pinned)
	if err != nil {
		return nil, err
	}
	if len(devices) == 0 {
		for _, d := range pinned {
			if d.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU {
				devices = []string{"CPU"}
			}
		}
	}
	if len(devices) > 0 {
		args = append(args, "-d", strings.Join(devices, ","))
	}
	threads := in.Params.Int("threads")
	if threads <= 0 {
		threads = int64(runtime.NumCPU())
	}
	args = append(args, "-t", strconv.FormatInt(threads, 10))
	if err := os.MkdirAll(in.Seat.GetCacheDir(), 0o755); err != nil {
		return nil, err
	}
	env := map[string]string{"LLAMA_CACHE": in.Seat.GetCacheDir()}
	pinEnv(env, pinned)
	if in.Params.Bool("cuda_disable_graphs") {
		env["GGML_CUDA_DISABLE_GRAPHS"] = "1"
	}
	params := map[string]string{"cache_dir": in.Seat.GetCacheDir(), "host": host, "port": strconv.Itoa(port), "threads": strconv.FormatInt(threads, 10)}
	return &Command{Command: bin, Args: args, Env: env, Params: params, Devices: pinned}, nil
}

// The seat's device with an id
func deviceByID(devices []*v1.Device, id string) *v1.Device {
	for _, d := range devices {
		if d.GetId() == id {
			return d
		}
	}
	return nil
}

// The chain head: the solo command with the rpc list ahead of every other flag, every stage's
// devices as RPC devices before its own, in the plan's order, the plan's layers per device as the
// tensor split with the output counted on the last device, every layer and the output offloaded
// across them, and the runtime's own fitting off. The plan's device list names each stage device
// as <node id>/<device id> and the head's own by their ids, and its layer counts follow the same
// order: each stage's devices together hold the stage's layer range, and the head's own hold its
func (r LlamaCpp) chainHead(in Launch, stages []*v1.SeatPeer, facts map[string]string) (*Command, error) {
	seat := in.Seat
	names, err := rpcDeviceNames(stages)
	if err != nil {
		return nil, err
	}
	ids := seat.GetDevices()
	var addresses, devices []string
	next := 0
	for i, s := range stages {
		addresses = append(addresses, s.GetAddress())
		for _, name := range names[i] {
			if next >= len(ids) || !strings.HasPrefix(ids[next], s.GetNodeId()+"/") {
				return nil, fmt.Errorf("%w: the plan's device list holds %d entries and stage %d on %s exposes %d devices, which come first as %s/<device>", ErrParam, len(ids), s.GetRank(), s.GetNodeId(), s.GetDevices(), s.GetNodeId())
			}
			devices = append(devices, name)
			next++
		}
	}
	var own []*v1.Device
	for _, id := range ids[next:] {
		d := deviceByID(in.Devices, id)
		if d == nil {
			return nil, fmt.Errorf("%w: the plan lists device %s after the stages' devices, which this node's seat does not hold", ErrParam, id)
		}
		if d.GetKind() == v1.DeviceKind_DEVICE_KIND_CPU {
			return nil, fmt.Errorf("%w: CPU %s cannot be included in the head's tensor split. A chain head offloads every layer to the listed devices", ErrParam, id)
		}
		own = append(own, d)
	}
	ownNames, err := ggmlDevices(in.InstallRecord, in.Devices, own)
	if err != nil {
		return nil, err
	}
	devices = append(devices, ownNames...)
	counts := seat.GetDeviceLayers()
	if len(counts) != len(devices) {
		return nil, fmt.Errorf("%w: the plan gives %d device layer counts for %d devices", ErrParam, len(counts), len(devices))
	}
	layers := int(formats.ParamsOf(in.Descriptor.GetParams()).Layers)
	if layers <= 0 {
		return nil, fmt.Errorf("%w: the descriptor counts no layers, so the head cannot say how many to offload", ErrParam)
	}
	at := 0
	for i, s := range stages {
		var held uint32
		for range names[i] {
			held += counts[at]
			at++
		}
		if span := layerSpan(s.GetLayerFrom(), s.GetLayerTo(), layers); held != span {
			return nil, fmt.Errorf("%w: the plan puts %d layers on the devices of stage %d on %s, which holds %d", ErrParam, held, s.GetRank(), s.GetNodeId(), span)
		}
	}
	var mine, total uint32
	for _, c := range counts[at:] {
		mine += c
	}
	if span := layerSpan(seat.GetLayerFrom(), seat.GetLayerTo(), layers); mine != span {
		return nil, fmt.Errorf("%w: the plan puts %d layers on this node's devices and the head holds %d", ErrParam, mine, span)
	}
	for _, c := range counts {
		total += c
	}
	if int(total) != layers {
		return nil, fmt.Errorf("%w: the plan's device layers sum to %d and the model has %d layers", ErrParam, total, layers)
	}
	// llama.cpp counts the output as one more layer than the model has, and offloads it with the last
	split := append([]uint32(nil), counts...)
	split[len(split)-1]++
	p := in.Params.Clone()
	p["device"] = strings.Join(devices, ",")
	p["n_gpu_layers"] = int64(layers + 1)
	p["tensor_split"] = tensorSplit(split)
	p["fit"] = ""
	in.Params = p
	cmd, err := r.Launch(in)
	if err != nil {
		return nil, err
	}
	// llama-server resolves each --device name as it parses that flag, and the rpc devices exist
	// only once --rpc has connected to the stages, so the rpc list leads the command line
	cmd.Args = append([]string{flagOf(in.InstallRecord, factRPCFlag), strings.Join(addresses, ",")}, cmd.Args...)
	fitOff(cmd, in, facts)
	cmd.Params["rpc"] = strings.Join(addresses, ",")
	return cmd, nil
}

// Turns llama.cpp's own fitting off for a head attached to rpc devices. A build that fits by
// default loads the model once without buffers to measure it, over the rpc links here, before it
// finds the layer count and the split already set and abandons the fit, so the head gains nothing
// from it. The environment variable reaches every build that fits, whether or not the install's
// help probe recorded the flag, and the flag joins it on a build whose help lists it
func fitOff(cmd *Command, in Launch, facts map[string]string) {
	if cmd.Env == nil {
		cmd.Env = map[string]string{}
	}
	cmd.Env["LLAMA_ARG_FIT"] = "off"
	if has(in.InstallRecord, factFitFlag) {
		cmd.Args = append(cmd.Args, facts[factFitFlag], "off")
	}
	cmd.Params["fit"] = "off"
}

// Layers a seat holds from its range, every layer of the model when the range is unset
func layerSpan(from, to uint32, layers int) uint32 {
	if from == 0 && to == 0 {
		return uint32(layers)
	}
	return to - from
}

// The solo command with the draft model on the stage's first RPC device, drafting plainly unless a method is set
func (r LlamaCpp) draftHead(in Launch, stages []*v1.SeatPeer, facts map[string]string) (*Command, error) {
	if in.Draft == "" {
		return nil, fmt.Errorf("%w: a draft head needs the draft model's weights", ErrParam)
	}
	names, err := rpcDeviceNames(stages[:1])
	if err != nil {
		return nil, err
	}
	stage, device := stages[0], names[0][0]
	p := in.Params.Clone()
	p["draft_model"] = in.Draft
	p["draft_device"] = device
	p["fit"] = ""
	if p.Str("spec_type") == "" {
		p["spec_type"] = "draft-simple"
	}
	in.Params = p
	cmd, err := r.Launch(in)
	if err != nil {
		return nil, err
	}
	cmd.Args = append(cmd.Args, flagOf(in.InstallRecord, factRPCFlag), stage.GetAddress())
	fitOff(cmd, in, facts)
	cmd.Params["rpc"] = stage.GetAddress()
	return cmd, nil
}

func shapeWord(s v1.Shape) string {
	return strings.ToLower(strings.TrimPrefix(s.String(), "SHAPE_"))
}

// Parses supported --spec-type choice names from llama-server --help output.
func parseSpecTypes(help string) []string {
	block := specTypeBlock(help)
	if len(block) == 0 {
		return nil
	}
	if got := parseBracketedSpecTypes(block); len(got) > 0 {
		return got
	}
	if got := parseBulletSpecTypes(block); len(got) > 0 {
		return got
	}
	if got := parseLabelledSpecTypes(block); len(got) > 0 {
		return got
	}
	return parseFallbackSpecTypes(block)
}

// Extracts the --spec-type option header line and its continuation lines from help output.
func specTypeBlock(help string) []string {
	lines := strings.Split(strings.ReplaceAll(help, "\r\n", "\n"), "\n")
	start := -1
	for i, line := range lines {
		if isOptionHeader(line, "--spec-type") {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	block := []string{lines[start]}
	for _, line := range lines[start+1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "---") || strings.HasPrefix(trimmed, "===") {
			break
		}
		if startsNewOption(trimmed) {
			break
		}
		block = append(block, line)
	}
	return block
}

// Reports whether line declares flag in option-header position (optionally after a short flag).
func isOptionHeader(line, flag string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "-") && !strings.HasPrefix(trimmed, "--") {
		if before, after, ok := strings.Cut(trimmed, ","); ok {
			if len(before) >= 2 && !strings.ContainsAny(before, " \t") {
				trimmed = strings.TrimSpace(after)
			}
		}
	}
	rest, ok := strings.CutPrefix(trimmed, flag)
	if !ok {
		return false
	}
	return rest == "" || !isFlagWordChar(rest[0])
}

// Reports whether a trimmed help line starts a new CLI option rather than a description or bullet.
func startsNewOption(trimmed string) bool {
	if len(trimmed) < 2 || trimmed[0] != '-' {
		return false
	}
	if trimmed[1] == '-' {
		return len(trimmed) >= 3 && isASCIIAlpha(trimmed[2])
	}
	if !isASCIIAlpha(trimmed[1]) {
		return false
	}
	word := strings.Fields(trimmed)[0]
	if strings.HasSuffix(word, ":") {
		return false
	}
	flag, _, _ := strings.Cut(strings.TrimSuffix(word, ","), "=")
	for i := 1; i < len(flag); i++ {
		if !isFlagWordChar(flag[i]) {
			return false
		}
	}
	return true
}

func isASCIIAlpha(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isFlagWordChar(c byte) bool {
	return c == '-' || c == '_' || isASCIIAlpha(c) || c >= '0' && c <= '9'
}

func isSpecTypeToken(s string) bool {
	if len(s) == 0 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func trimQuotes(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '`' && s[len(s)-1] == '`') {
			return strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return s
}

func appendSpecToken(dst []string, seen map[string]bool, raw string) ([]string, bool) {
	tok := trimQuotes(raw)
	if !isSpecTypeToken(tok) {
		return dst, false
	}
	if !seen[tok] {
		seen[tok] = true
		dst = append(dst, tok)
	}
	return dst, true
}

// Extracts choices from [a|b|c], {a,b,c}, or <a|b|c> lists inside the option block.
func parseBracketedSpecTypes(block []string) []string {
	pairs := [][2]byte{{'[', ']'}, {'{', '}'}, {'<', '>'}}
	for _, line := range block {
		for _, pair := range pairs {
			for rest := line; ; {
				open := strings.IndexByte(rest, pair[0])
				if open < 0 {
					break
				}
				closeIdx := strings.IndexByte(rest[open+1:], pair[1])
				if closeIdx < 0 {
					break
				}
				inner := rest[open+1 : open+1+closeIdx]
				rest = rest[open+1+closeIdx+1:]
				if strings.Contains(inner, ":") {
					continue
				}
				sep := ""
				switch {
				case strings.Contains(inner, "|"):
					sep = "|"
				case strings.Contains(inner, ","):
					sep = ","
				default:
					continue
				}
				var out []string
				seen := map[string]bool{}
				valid := true
				for _, part := range strings.Split(inner, sep) {
					part = strings.TrimSpace(part)
					if part == "" {
						continue
					}
					var ok bool
					out, ok = appendSpecToken(out, seen, part)
					if !ok {
						valid = false
						break
					}
				}
				if valid && len(out) >= 2 {
					return out
				}
			}
		}
	}
	return nil
}

// Non-choice bullet headers that may appear in option help text.
var specBulletIgnore = map[string]bool{
	"default": true,
	"env":     true,
	"note":    true,
	"warning": true,
	"example": true,
	"tip":     true,
	"see":     true,
}

// Extracts choices from "- <name>: ..." or "* <name>: ..." bullet lines in the option block.
func parseBulletSpecTypes(block []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, line := range block[1:] {
		t := strings.TrimSpace(line)
		var rest string
		switch {
		case strings.HasPrefix(t, "- "):
			rest = strings.TrimSpace(t[2:])
		case strings.HasPrefix(t, "* "):
			rest = strings.TrimSpace(t[2:])
		default:
			continue
		}
		if rest == "" {
			continue
		}
		// Require a colon, dash separator, or a standalone token so prose bullets are ignored.
		fields := strings.Fields(rest)
		if len(fields) > 1 && !strings.Contains(rest, ":") && !strings.Contains(rest, " - ") {
			continue
		}
		tok := fields[0]
		if before, _, ok := strings.Cut(tok, ":"); ok {
			tok = before
		}
		tok = trimQuotes(strings.TrimRight(tok, ",;"))
		if specBulletIgnore[tok] {
			continue
		}
		out, _ = appendSpecToken(out, seen, tok)
	}
	if len(out) >= 2 || (len(out) == 1 && slices.Contains(llamaSpecTypes, out[0])) {
		return out
	}
	return nil
}

// Extracts choices following explicit labels such as "values:", "choices:", "available:", or "one of:".
func parseLabelledSpecTypes(block []string) []string {
	primary := []string{
		"available types:",
		"available values:",
		"supported types:",
		"supported values:",
		"values:",
		"choices:",
		"available:",
		"one of:",
		"supported:",
		"options:",
		"types:",
	}
	for _, group := range [][]string{primary, {"type:"}} {
		if got := scanSpecLabels(block, group); len(got) > 0 {
			return got
		}
	}
	return nil
}

func scanSpecLabels(block []string, labels []string) []string {
	for i, line := range block {
		lower := strings.ToLower(line)
		for _, label := range labels {
			at := strings.Index(lower, label)
			if at < 0 {
				continue
			}
			// Require a word boundary before the label so substrings inside other words do not match.
			if at > 0 && isASCIIAlpha(lower[at-1]) {
				continue
			}
			if got := collectSpecList(block, i, strings.TrimSpace(line[at+len(label):])); len(got) >= 2 {
				return got
			}
		}
	}
	return nil
}

// Reads a comma- or pipe-separated list of spec-type tokens starting from after on block[idx],
// continuing across subsequent lines while a line ends with a comma.
func collectSpecList(block []string, idx int, after string) []string {
	if after == "" {
		idx++
		if idx >= len(block) {
			return nil
		}
		after = strings.TrimSpace(block[idx])
	}
	var out []string
	seen := map[string]bool{}
	for seg := after; ; {
		stopped := false
		for _, cut := range []string{"(", ")", ";", ". "} {
			if pos := strings.Index(seg, cut); pos >= 0 {
				seg = seg[:pos]
				stopped = true
			}
		}
		seg = strings.TrimSpace(seg)
		if strings.HasSuffix(seg, ".") {
			seg = strings.TrimSpace(strings.TrimSuffix(seg, "."))
			stopped = true
		}
		continues := !stopped && strings.HasSuffix(seg, ",")
		sep := ","
		if strings.Contains(seg, "|") && !strings.Contains(seg, ",") {
			sep = "|"
		}
		for _, item := range strings.Split(seg, sep) {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if strings.Contains(item, ":") {
				stopped = true
				break
			}
			item = strings.TrimSpace(strings.TrimPrefix(item, "or "))
			var ok bool
			out, ok = appendSpecToken(out, seen, item)
			if !ok {
				return nil
			}
		}
		if stopped || !continues {
			break
		}
		idx++
		if idx >= len(block) {
			break
		}
		seg = strings.TrimSpace(block[idx])
	}
	return out
}

// Falls back to quoted tokens or known llamaSpecTypes names after stripping default/env annotations.
func parseFallbackSpecTypes(block []string) []string {
	text := stripParenClauses(strings.Join(block, "\n"))
	var quoted []string
	seen := map[string]bool{}
	for _, q := range []byte{'\'', '"', '`'} {
		for rest := text; ; {
			start := strings.IndexByte(rest, q)
			if start < 0 {
				break
			}
			end := strings.IndexByte(rest[start+1:], q)
			if end < 0 {
				break
			}
			cand := rest[start+1 : start+1+end]
			var ok bool
			quoted, ok = appendSpecToken(quoted, seen, cand)
			if ok {
				rest = rest[start+1+end+1:]
			} else {
				rest = rest[start+1:]
			}
		}
	}
	if len(quoted) >= 2 {
		return quoted
	}
	known := map[string]bool{}
	for _, s := range llamaSpecTypes {
		known[s] = true
	}
	var out []string
	seen = map[string]bool{}
	for _, word := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == ',' || r == ';' || r == ':' || r == '.' || r == '(' || r == ')' || r == '[' || r == ']' || r == '{' || r == '}' || r == '|' || r == '\'' || r == '"' || r == '`'
	}) {
		if known[word] && !seen[word] {
			seen[word] = true
			out = append(out, word)
		}
	}
	if len(out) >= 2 {
		return out
	}
	return nil
}

// Removes parenthesized default/env clauses such as "(default: none)" or "(env: LLAMA_ARG_SPEC_TYPE)".
func stripParenClauses(s string) string {
	var b strings.Builder
	for rest := s; ; {
		open := strings.IndexByte(rest, '(')
		if open < 0 {
			b.WriteString(rest)
			break
		}
		closeIdx := strings.IndexByte(rest[open+1:], ')')
		if closeIdx < 0 {
			b.WriteString(rest)
			break
		}
		inner := strings.ToLower(strings.TrimSpace(rest[open+1 : open+1+closeIdx]))
		if strings.HasPrefix(inner, "default:") || strings.HasPrefix(inner, "env:") {
			b.WriteString(rest[:open])
		} else {
			b.WriteString(rest[:open+1+closeIdx+1])
		}
		rest = rest[open+1+closeIdx+1:]
	}
	return b.String()
}

// Canonical CPU ISA and runtime kernel features reported by ggml system_info.
var llamaCPUFeatures = map[string]string{
	"SSE3":           "SSE3",
	"SSSE3":          "SSSE3",
	"AVX":            "AVX",
	"AVX_VNNI":       "AVX_VNNI",
	"AVX2":           "AVX2",
	"F16C":           "F16C",
	"FMA":            "FMA",
	"BMI2":           "BMI2",
	"AVX512":         "AVX512",
	"AVX512_VBMI":    "AVX512_VBMI",
	"AVX512_VNNI":    "AVX512_VNNI",
	"AVX512_BF16":    "AVX512_BF16",
	"AMX_INT8":       "AMX_INT8",
	"NEON":           "NEON",
	"ARM_FMA":        "ARM_FMA",
	"FP16_VA":        "FP16_VA",
	"DOTPROD":        "DOTPROD",
	"MATMUL_INT8":    "MATMUL_INT8",
	"SVE":            "SVE",
	"I8MM":           "I8MM",
	"SME":            "SME",
	"VSX":            "VSX",
	"LSX":            "LSX",
	"LASX":           "LASX",
	"RISCV_VECT":     "RISCV_VECT",
	"RVV":            "RVV",
	"WASM_SIMD":      "WASM_SIMD",
	"OPENMP":         "OPENMP",
	"REPACK":         "REPACK",
	"AARCH64_REPACK": "AARCH64_REPACK",
	"LLAMAFILE":      "LLAMAFILE",
	"ACCELERATE":     "ACCELERATE",
	"BLAS":           "BLAS",
}

// Canonical accelerator backend feature names reported by ggml init logs and system_info.
var llamaBackendFeatures = map[string]string{
	"CUDA":   "CUDA",
	"ROCM":   "ROCM",
	"HIP":    "ROCM",
	"VULKAN": "VULKAN",
	"METAL":  "METAL",
	"MTL":    "METAL",
	"SYCL":   "SYCL",
	"OPENCL": "OPENCL",
	"BLAS":   "BLAS",
	"CANN":   "CANN",
	"MUSA":   "MUSA",
	"WEBGPU": "WEBGPU",
}

func canonicalFeature(name string) (string, bool) {
	key := strings.ToUpper(strings.TrimSpace(name))
	if f, ok := llamaCPUFeatures[key]; ok {
		return f, true
	}
	if f, ok := llamaBackendFeatures[key]; ok {
		return f, true
	}
	return "", false
}

func isTruthyFlag(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func isFalsyFlag(val string) bool {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// Parses compiled CPU ISA and backend features from llama-server --version or backend init output.
func parseFeatures(out string) (string, bool) {
	found := map[string]bool{}
	add := func(name string) {
		if f, ok := canonicalFeature(name); ok {
			found[f] = true
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		switch {
		case strings.Contains(lower, "ggml_cuda_init"):
			if strings.Contains(lower, "rocm") || strings.Contains(lower, "hip") {
				found["ROCM"] = true
			} else {
				found["CUDA"] = true
			}
		case strings.Contains(lower, "ggml_hip_init"):
			found["ROCM"] = true
		case strings.Contains(lower, "ggml_vulkan"):
			found["VULKAN"] = true
		case strings.Contains(lower, "ggml_metal"):
			found["METAL"] = true
		case strings.Contains(lower, "ggml_sycl"):
			found["SYCL"] = true
		}
		if _, rest, ok := strings.Cut(lower, "loaded "); ok {
			if name, _, ok := strings.Cut(rest, " backend"); ok {
				if f, ok := llamaBackendFeatures[strings.ToUpper(strings.TrimSpace(name))]; ok {
					found[f] = true
				}
			}
		}
		if strings.HasPrefix(line, "  ") {
			if dev, after, ok := strings.Cut(trimmed, ":"); ok && !strings.ContainsAny(dev, " \t") && !isFalsyFlag(after) {
				prefix := strings.TrimRight(dev, "0123456789")
				if f, ok := llamaBackendFeatures[strings.ToUpper(prefix)]; ok {
					found[f] = true
				}
			}
		}
		for _, seg := range strings.Split(trimmed, "|") {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			if colon := strings.Index(seg, ":"); colon >= 0 {
				eq := strings.Index(seg, "=")
				if eq < 0 || colon < eq {
					label := strings.TrimSpace(seg[:colon])
					rest := strings.TrimSpace(seg[colon+1:])
					if f, ok := llamaBackendFeatures[strings.ToUpper(label)]; ok && !isFalsyFlag(rest) {
						found[f] = true
					}
					labelLow := strings.ToLower(label)
					if eq < 0 && (labelLow == "features" || labelLow == "cpu features" || labelLow == "build features" || labelLow == "backends") {
						for _, tok := range strings.FieldsFunc(rest, func(r rune) bool {
							return r == ',' || r == ' ' || r == '\t' || r == ';'
						}) {
							add(tok)
						}
					}
					seg = rest
				}
			}
			if key, val, ok := strings.Cut(seg, "="); ok && isTruthyFlag(val) {
				add(key)
			}
		}
	}
	if len(found) == 0 {
		return "", false
	}
	list := make([]string, 0, len(found))
	for f := range found {
		list = append(list, f)
	}
	sort.Strings(list)
	return strings.Join(list, ","), true
}
