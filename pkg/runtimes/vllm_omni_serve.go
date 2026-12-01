package runtimes

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/nickheyer/nebu/pkg/blueprint"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/speech"
	"github.com/nickheyer/nebu/pkg/triage"
	"google.golang.org/protobuf/proto"
)

// The plugin serves gauges of its own under its own prefix, and none of vLLM's. Each carries the directory the
// server loaded as its model_name, never the served name, so no label is matched
func (VLLMOmni) Metrics() *v1.MetricNames {
	return &v1.MetricNames{
		QueuedRequests:  "vllm_omni:num_requests_waiting",
		RunningRequests: "vllm_omni:num_requests_running",
		// Counts every request that ended, one that failed among them
		WorkCounter: "vllm_omni:requests_success_total",
		MetricsPath: "/metrics",
		HealthPath:  "/health",
	}
}

func (VLLMOmni) MetricsPort(_ map[string]string, port int) int { return port }

func (VLLMOmni) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (VLLMOmni) GRPCPort(map[string]string, int) int { return 0 }

// The server binds the one port it is given
func (VLLMOmni) PortSpan(Launch) int { return 1 }

func (VLLMOmni) Ranks(map[string]string) int { return 1 }

func (VLLMOmni) ExpertParallel(map[string]string) int { return 1 }

// The requests one step of the first stage runs at once, zero for a launch that left the count to its deploy config
func (VLLMOmni) Capacity(params map[string]string) uint32 { return perEngine(params, "max_num_seqs") }

func (VLLMOmni) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }

func (VLLMOmni) Adapters(string, map[string]string) AdapterClient { return nil }

func (VLLMOmni) Sleeper(string, map[string]string) SleepClient { return nil }

// A checkpoint with a thinker beside its talker answers in text as well as audio, any other in audio alone
func (VLLMOmni) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	inv.Modalities = []string{ModalitySpeech}
	if in.Descriptor.GetMetadata()[speech.KeyChats] != "" {
		inv.Modalities = []string{"text", ModalitySpeech}
	}
	// The type the launch runs the weights in stands over the one the checkpoint keeps them in
	if dtype := strings.TrimSpace(params["dtype"]); dtype != "" {
		inv.Quantization = dtype
	}
	return inv, nil
}

func (VLLMOmni) PortRule() triage.Rule { return pythonPortRule("vLLM-Omni") }

// Each replica serves alone: the plugin has no rank or handoff protocol nebu drives
func (VLLMOmni) Shapes(*v1.Install) []v1.Shape {
	return []v1.Shape{v1.Shape_SHAPE_SOLO, v1.Shape_SHAPE_REPLICAS}
}

// A seat loads the checkpoint and the parts stored beside it, so its node is sent both
func (VLLMOmni) Roles(shape v1.Shape) []Role {
	switch shape {
	case v1.Shape_SHAPE_REPLICAS:
		return []Role{{Name: RoleReplica, Phase: 1, Files: FilesParts, Health: RoleHealth{Kind: HealthHTTP}, Listens: true, Head: true, ConnectsFrom: []string{RoleConductor}}}
	case v1.Shape_SHAPE_SOLO:
		return []Role{{Name: RoleHead, Phase: 1, Files: FilesParts, Health: RoleHealth{Kind: HealthHTTP}, Head: true}}
	}
	return nil
}

// A replica rendezvouses with no other, so its log names no transport
func (VLLMOmni) Transport([]string) string { return "" }

func (r VLLMOmni) LaunchSeat(in Launch) (*Command, error) {
	if in.Seat == nil {
		return nil, fmt.Errorf("%w: a seat launch needs a seat block", ErrParam)
	}
	if _, err := RoleOf(r, in.Seat); err != nil {
		return nil, err
	}
	if in.Seat.GetShape() == v1.Shape_SHAPE_REPLICAS {
		return r.Launch(exposedLaunch(in))
	}
	return r.Launch(in)
}

// Every launch speaks. The server's log names no task and its routes are all mounted whatever the model does, so
// what else a launch serves is what its checkpoint is: one that only speaks answers no chat
func (VLLMOmni) Audio(_ map[string]string, inv *v1.RuntimeInventory) ([]string, bool) {
	return []string{CapabilitySpeech}, slices.Contains(inv.GetModalities(), "text")
}

// The response formats the server's speech endpoint encodes, aac being the one of OpenAI's it refuses
var omniSpeechFormats = []string{"wav", "pcm", "flac", "mp3", "opus"}

// What a launch's speech endpoint takes, by the family of its checkpoint. The endpoint takes a clip as a data URL
// with its transcript, a language, a seed and extra params for every family; what a family does with a description,
// with names of its own and with a long text is the family's. OmniVoice's answers were observed: one whole body per
// request whatever a request says of streaming, pcm at the family's rate with nothing naming it, and no voice but
// default. The other rows are the table's, read from the plugin and not run
func (VLLMOmni) Speech(_ map[string]string, d *v1.Descriptor) *SpeechTraits {
	meta := d.GetMetadata()
	id := speech.FamilyOf(meta)
	if id == "" {
		return nil
	}
	family := speech.Of(id)
	traits := &SpeechTraits{
		Reference:    family.Clones,
		Transcript:   family.Clones && family.Transcript,
		Instructions: family.Designs || family.Presets,
		Language:     true,
		Seeds:        true,
		Extras:       true,
		Streams:      family.Streams,
		MaxInput:     family.MaxInput,
		Formats:      slices.Clone(omniSpeechFormats),
		Rate:         speech.RateOf(meta),
		// A family the table does not hold is given the name it was asked for, and its refusal is the answer
		AnyVoice: speech.Get(id) == nil,
	}
	if family.Presets {
		traits.Presets = speech.PresetsOf(meta)
	}
	if family.Task != "" {
		traits.Always = map[string]string{"task_type": family.Task}
	}
	// A family that denoises fails inside the engine on a step count below one, where it should refuse it, and two
	// such failures in a row end the engine
	if family.Steps > 0 {
		traits.Least = map[string]float64{"num_inference_steps": 1}
	}
	return traits
}

// The engine refuses its health for good once it is dead or two executions in a row have failed in it. The process
// lives on, and may even answer requests, while its health says unhealthy until it is restarted
func (VLLMOmni) FinalHealth(status int, body string) (string, bool) {
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"unhealthy"`) {
		return "", false
	}
	return "vLLM-Omni answers its health as unhealthy, which it does once its engine is dead or two requests in a row have failed inside it, and keeps doing until it is restarted", true
}

// What serving a family holds on the device beyond its weights, measured on vLLM-Omni 0.32.0 with an RTX 3080 Ti
type omniCost struct {
	// Requests one step runs at once when a launch names no count
	Seqs int64
	// Bytes the server's two processes hold idle before any slot: their device contexts and the first graphs
	Base uint64
	// Bytes each slot adds idle, the graphs captured for a batch of its size
	Slot uint64
	// Bytes a request holds for each character of its text while it runs, kept by the allocator after
	Char uint64
	// Bytes less the server holds idle, before any slot and for each slot, when it runs single precision weights at half
	HalfBase, HalfSlot uint64
}

// OmniVoice idle at 1, 2, 4 and 8 slots held 4580, 4736, 5112 and 5492 MiB over 3105 MiB of weights, and a request
// added 64 to 100 MiB at 240 characters and 214 to 237 MiB at 500. At float16 it held 3472 MiB idle at 2 slots and
// 3700 at 4, with half the checkpoint's 2337 MiB gone. The figures below sit at or above each of those
var omniCosts = map[string]omniCost{
	"omnivoice": {Seqs: omniSeqs, Base: 1500 << 20, Slot: 130 << 20, Char: 1 << 19, HalfBase: 190 << 20, HalfSlot: 16 << 20},
}

// What a family of no measured cost is taken to hold: the plugin's own slot count and vLLM's usual overhead
var omniUnmeasured = omniCost{Seqs: 8, Base: 3 << 30}

// The measured cost of a descriptor's family, and whether it was measured at all
func omniCostOf(d *v1.Descriptor) (omniCost, bool) {
	c, ok := omniCosts[speech.FamilyOf(d.GetMetadata())]
	if !ok {
		return omniUnmeasured, false
	}
	return c, true
}

// The requests a plan counts for a launch: the count it names, else the family's
func omniSlots(s *estimate.Scope) int64 {
	if n := s.Params.Int("max_num_seqs"); n > 0 {
		return n
	}
	c, _ := omniCostOf(s.Descriptor)
	return c.Seqs
}

// The bytes a half precision type leaves of a checkpoint stored at single precision, one for any other pair
func omniHalves(s *estimate.Scope) bool {
	switch s.Params.Str("dtype") {
	case "float16", "bfloat16":
		return s.Descriptor.GetPrecision().GetBits() == 32
	}
	return false
}

// The group a part's weights are counted under
const omniPartPrefix = "part."

// Adds each stored part's weights to the checkpoint's, since the server loads them onto the same device, and
// halves the checkpoint's own when the launch runs single precision weights at half. A part keeps the type it
// was stored in: measured, OmniVoice at float16 held its codec whole
func omniSolve(s *estimate.Scope) {
	d := s.Descriptor
	widened := proto.Clone(d).(*v1.Descriptor)
	if omniHalves(s) {
		widened.TotalBytes = 0
		for _, g := range widened.GetGroups() {
			g.Bytes /= 2
			widened.TotalBytes += g.GetBytes()
		}
	}
	for _, c := range s.Companions {
		if c.GetRepo() != s.Repo {
			continue
		}
		sub, ok := speech.PartOf(d.GetGroup(), c.GetGroup())
		if !ok {
			continue
		}
		bytes := c.GetDescriptor_().GetTotalBytes()
		if bytes == 0 {
			bytes = c.GetBytes()
		}
		widened.Groups = append(widened.Groups, &v1.TensorGroup{Id: omniPartPrefix + sub, Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Layer: -1, Bytes: bytes})
		widened.TotalBytes += bytes
	}
	s.Descriptor = widened
}

// What the server holds beyond weights once it is loaded: its idle footprint at the launch's slot count, which is
// smaller when the weights run at half the precision they are stored in
func omniOverhead(s *estimate.Scope) uint64 {
	cost, _ := omniCostOf(s.Descriptor)
	base, slot := cost.Base, cost.Slot
	if omniHalves(s) {
		base, slot = base-min(base, cost.HalfBase), slot-min(slot, cost.HalfSlot)
	}
	return base + uint64(omniSlots(s))*slot
}

// What requests add while they run: every slot's at the longest text the family takes in one request. The server
// holds none of it when it comes up, so a launch that measures itself then learns nothing about it
func omniServing(s *estimate.Scope) uint64 {
	cost, _ := omniCostOf(s.Descriptor)
	longest := uint64(speech.Of(speech.FamilyOf(s.Descriptor.GetMetadata())).MaxInput)
	return uint64(omniSlots(s)) * longest * cost.Char
}

// The parts a checkpoint's descriptor names that are not among the models stored beside it
func omniMissing(s *estimate.Scope) []estimate.Missing {
	held := map[string]bool{}
	for _, c := range s.Companions {
		if c.GetRepo() != s.Repo {
			continue
		}
		if sub, ok := speech.PartOf(s.Descriptor.GetGroup(), c.GetGroup()); ok {
			held[sub] = true
		}
	}
	for _, sub := range speech.PartsOf(s.Descriptor.GetMetadata()) {
		if !held[sub] {
			// One answer stands for every part missing, since each fills the same slot and is named by its directory
			return []estimate.Missing{{Slot: blueprint.SlotPart}}
		}
	}
	return nil
}

// What a plan says it could not count: a family whose cost on the device nobody measured
func omniWarning(s *estimate.Scope) string {
	if _, measured := omniCostOf(s.Descriptor); measured {
		return ""
	}
	family := speech.FamilyOf(s.Descriptor.GetMetadata())
	return fmt.Sprintf("the memory %s takes beyond its weights is not measured, so the plan counts 3 GiB for it. A stage under vLLM's engine takes the share of the device its deploy config gives it", family)
}

func (VLLMOmni) Policy() *estimate.Policy {
	device := v1.PoolKind_POOL_KIND_DEVICE
	return &estimate.Policy{
		Groups: []estimate.GroupRule{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Pool: device},
		},
		OverheadBytes: omniOverhead,
		ServingBytes:  omniServing,
		Margin:        0.05,
		Solve:         omniSolve,
		Missing:       omniMissing,
		Warning:       omniWarning,
		States: func(*estimate.Scope) []*v1.ParamState {
			return []*v1.ParamState{
				bounds("max_num_seqs", 1, 32, 1),
				bounds("num_inference_steps", 1, 128, 1),
				bounds("gpu_memory_utilization", 0.05, 1, 0.01),
			}
		},
	}
}
