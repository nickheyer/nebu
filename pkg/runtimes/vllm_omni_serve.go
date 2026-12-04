package runtimes

import (
	"encoding/json"
	"fmt"
	"maps"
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

// The plugin's own gauges. Their model_name label is the loaded directory, so none is matched.
func (VLLMOmni) Metrics() *v1.MetricNames {
	return &v1.MetricNames{
		QueuedRequests:  "vllm_omni:num_requests_waiting",
		RunningRequests: "vllm_omni:num_requests_running",
		WorkCounter:     "vllm_omni:requests_success_total",
		MetricsPath:     "/metrics",
		HealthPath:      "/health",
	}
}

func (VLLMOmni) MetricsPort(_ map[string]string, port int) int { return port }

func (VLLMOmni) AppProtocol(map[string]string) v1.AppProtocol {
	return v1.AppProtocol_APP_PROTOCOL_HTTP
}

func (VLLMOmni) GRPCPort(map[string]string, int) int { return 0 }

func (VLLMOmni) PortSpan(Launch) int { return 1 }

func (VLLMOmni) Ranks(map[string]string) int { return 1 }

func (VLLMOmni) ExpertParallel(map[string]string) int { return 1 }

func (VLLMOmni) Capacity(params map[string]string) uint32 { return perEngine(params, "max_num_seqs") }

func (VLLMOmni) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }

func (VLLMOmni) Adapters(string, map[string]string) AdapterClient { return nil }

func (VLLMOmni) Sleeper(string, map[string]string) SleepClient { return nil }

// The tasks the server logged, speech alone until it has.
func omniTasks(params map[string]string) []string {
	if tasks := strings.TrimSpace(params[VLLMSupportedTasks]); tasks != "" {
		return strings.Split(tasks, ",")
	}
	return []string{"speech"}
}

func (VLLMOmni) Inventory(in Launch, params map[string]string) (*v1.RuntimeInventory, error) {
	inv, err := baseInventory(in, params)
	if err != nil {
		return nil, err
	}
	tasks := omniTasks(params)
	if slices.Contains(tasks, "generate") {
		inv.Modalities = append(inv.Modalities, "text")
	}
	if slices.Contains(tasks, "speech") {
		inv.Modalities = append(inv.Modalities, ModalitySpeech)
	}
	if dtype := strings.TrimSpace(params["dtype"]); dtype != "" {
		inv.Quantization = dtype
	}
	return inv, nil
}

func (VLLMOmni) PortRule() triage.Rule { return pythonPortRule("vLLM-Omni") }

func (VLLMOmni) Shapes(*v1.Install) []v1.Shape {
	return []v1.Shape{v1.Shape_SHAPE_SOLO, v1.Shape_SHAPE_REPLICAS}
}

// A seat's node is sent the checkpoint and the parts stored beside it.
func (VLLMOmni) Roles(shape v1.Shape) []Role {
	switch shape {
	case v1.Shape_SHAPE_REPLICAS:
		return []Role{{Name: RoleReplica, Phase: 1, Files: FilesParts, Health: RoleHealth{Kind: HealthHTTP}, Listens: true, Head: true, ConnectsFrom: []string{RoleConductor}}}
	case v1.Shape_SHAPE_SOLO:
		return []Role{{Name: RoleHead, Phase: 1, Files: FilesParts, Health: RoleHealth{Kind: HealthHTTP}, Head: true}}
	}
	return nil
}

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

func (VLLMOmni) Audio(_ map[string]string, inv *v1.RuntimeInventory) ([]string, bool) {
	var caps []string
	if slices.Contains(inv.GetModalities(), ModalitySpeech) {
		caps = append(caps, CapabilitySpeech)
	}
	return caps, slices.Contains(inv.GetModalities(), "text")
}

// The endpoint takes a clip, instructions, a language, a seed and extra params for every model and refuses what a
// model has no use for. Its settings are the sampling defaults of the launch's deploy config and the members its
// schema lists.
func (VLLMOmni) Speech(params map[string]string, d *v1.Descriptor) *SpeechTraits {
	if !slices.Contains(omniTasks(params), "speech") {
		return nil
	}
	traits := &SpeechTraits{
		Reference: true, Instructions: true, Language: true, Seeds: true, Extras: true, AnyVoice: true,
		Formats:   []string{"wav", "pcm", "flac", "mp3", "opus"},
		Rate:      speech.RateOf(d.GetMetadata()),
		Languages: speech.LanguagesOf(d.GetMetadata()),
		Queries:   []SpeechQuery{VoicesAt(voicesPath), SchemaAt("/openapi.json")},
	}
	var sampling map[string]any
	if json.Unmarshal([]byte(params[omniSampling]), &sampling) == nil {
		for _, name := range slices.Sorted(maps.Keys(sampling)) {
			if p := settingOf(name, sampling[name]); p != nil {
				traits.Params = append(traits.Params, p)
			}
		}
	}
	return traits
}

// The server answers health as unhealthy for good once its engine is dead.
func (VLLMOmni) FinalHealth(status int, body string) (string, bool) {
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"unhealthy"`) {
		return "", false
	}
	return "vLLM-Omni reported an engine failure and requires a restart", true
}

// Bytes the server holds beyond the weights, which no log line states.
const omniOverheadBytes = 3 << 30

// Whether the launch runs single precision weights at half.
func omniHalves(s *estimate.Scope) bool {
	switch s.Params.Str("dtype") {
	case "float16", "bfloat16":
		return s.Descriptor.GetPrecision().GetBits() == 32
	}
	return false
}

// The group a part's weights are counted under.
const omniPartPrefix = "part."

// Include component weights and account for a half-precision launch of full-precision weights.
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
	for sub, c := range omniCompanions(s) {
		bytes := c.GetDescriptor_().GetTotalBytes()
		if bytes == 0 {
			bytes = c.GetBytes()
		}
		widened.Groups = append(widened.Groups, &v1.TensorGroup{Id: omniPartPrefix + sub, Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, Layer: -1, Bytes: bytes})
		widened.TotalBytes += bytes
	}
	s.Descriptor = widened
}

// The parts of a plan's checkpoint among the models counted beside it.
func omniCompanions(s *estimate.Scope) map[string]*v1.StoredModel {
	var beside []*v1.StoredModel
	for _, c := range s.Companions {
		if c.GetRepo() == s.Repo {
			beside = append(beside, c)
		}
	}
	source := ""
	if len(beside) > 0 {
		source = beside[0].GetSourceId()
	}
	return omniParts(&v1.StoredModel{Repo: s.Repo, Group: s.Descriptor.GetGroup(), SourceId: source}, s.Descriptor, beside)
}

// The parts a checkpoint names that are not stored beside it.
func omniMissing(s *estimate.Scope) []estimate.Missing {
	held := omniCompanions(s)
	for _, sub := range speech.PartsOf(s.Descriptor.GetMetadata()) {
		if held[sub] == nil {
			return []estimate.Missing{{Slot: blueprint.SlotPart}}
		}
	}
	return nil
}

// Every group on the device, with a flat overhead.
func omniPolicy(overhead uint64, warning string) *estimate.Policy {
	policy := &estimate.Policy{
		Margin: 0.05, Solve: omniSolve, Missing: omniMissing,
		OverheadBytes: func(*estimate.Scope) uint64 { return overhead },
		Warning:       func(*estimate.Scope) string { return warning },
	}
	for _, kind := range []v1.TensorGroupKind{v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT,
		v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER} {
		policy.Groups = append(policy.Groups, estimate.GroupRule{Kind: kind, Pool: v1.PoolKind_POOL_KIND_DEVICE})
	}
	return policy
}

func (VLLMOmni) Policy() *estimate.Policy {
	policy := omniPolicy(omniOverheadBytes, "Estimated runtime overhead: 3 GiB. Stage memory reservations may require more.")
	policy.Deferred = map[string]func([]string) (string, bool){VLLMSupportedTasks: vllmTasks}
	policy.States = func(*estimate.Scope) []*v1.ParamState {
		return []*v1.ParamState{
			bounds("max_num_seqs", 1, 32, 1),
			bounds("num_inference_steps", 1, 128, 1),
			bounds("gpu_memory_utilization", 0.05, 1, 0.01),
		}
	}
	return policy
}
