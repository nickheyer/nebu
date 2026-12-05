package runtimes

import (
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/nebu/pkg/estimate"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/triage"
)

// Nabus transcription server, cmd/nebu-hear
type Hear struct{}

const (
	hearServer  = "nebu-hear"
	hearLibrary = "library"
)

// Where the host's packages install shared libraries.
var hearHostDirs = func() []string {
	switch runtime.GOOS {
	case "windows":
		return nil
	case "darwin":
		return []string{"/opt/homebrew/lib", "/usr/local/lib"}
	case "linux":
		dirs := []string{"/usr/lib", "/usr/lib64", "/usr/local/lib"}
		if triple := map[string]string{"amd64": "x86_64-linux-gnu", "arm64": "aarch64-linux-gnu"}[runtime.GOARCH]; triple != "" {
			dirs = append(dirs, "/usr/lib/"+triple)
		}
		return dirs
	}
	return []string{"/usr/local/lib", "/usr/lib"}
}()

// Where a launch that names no library looks for ONNX Runtime's, in order: beside the server, where a release and the
// recipe keep it, then where the host's packages install one.
func hearLibraries(in Install) []string {
	name := "libonnxruntime.so"
	switch runtime.GOOS {
	case "windows":
		name = "onnxruntime.dll"
	case "darwin":
		name = "libonnxruntime.dylib"
	}
	places := []string{filepath.Join(filepath.Dir(in.Path), name)}
	for _, dir := range hearHostDirs {
		places = append(places, filepath.Join(dir, name))
	}
	return places
}

func (Hear) ID() string   { return hearServer }
func (Hear) Name() string { return "NebuHear" }
func (Hear) Description() string {
	return "Transcribes with a NeMo transducer in ONNX form, run by nebu's own server on ONNX Runtime, on the CPU"
}

func (Hear) Formats() []string { return []string{"onnx"} }

// The model types of a NeMo ONNX export's config the engine decodes.
func (Hear) Architectures() []string { return []string{"nemo-conformer-tdt", "nemo-conformer-rnnt"} }

// The engine decodes those exports and nothing else.
func (Hear) OwnAlone() {}

func (Hear) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_TRANSCRIPTION }
func (Hear) API() v1.ApiFlavor  { return v1.ApiFlavor_API_FLAVOR_OPENAI }

func (Hear) Requirements() []string         { return nil }
func (Hear) Unmet(*v1.HostProfile) []string { return nil }

func (Hear) Methods() []Method {
	var rules []PrebuiltRule
	for _, system := range []struct{ id, name string }{{"linux", "linux"}, {"macos", "darwin"}, {"windows", "windows"}, {"freebsd", "freebsd"}} {
		for _, arch := range []struct{ id, name string }{{"x64", "amd64"}, {"arm64", "arm64"}} {
			binary, suffix := hearServer, ".tar.gz"
			if system.name == "windows" {
				binary, suffix = hearServer+".exe", ".zip"
			}
			rules = append(rules, PrebuiltRule{
				ID:      system.id + "-" + arch.id,
				Applies: func(h *v1.HostProfile) bool { return host.Is(h, system.name, arch.name) },
				Assets:  []Asset{{Prefix: hearServer + "_", Contains: "_" + system.name + "_", Suffix: "_" + arch.name + suffix}},
				Binary:  binary,
			})
		}
	}
	return []Method{
		{ID: "adopt", Description: "Use an installed nebu-hear", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{hearServer}},
		{ID: "release", Description: "Download nebu-hear from GitHub releases, with ONNX Runtime's library beside it", Kind: v1.InstallKind_INSTALL_KIND_PREBUILT, Releases: "nickheyer/nebu", Rules: rules},
		{ID: "source", Description: "Build nebu-hear for this host, with ONNX Runtime's library from its package on PyPI", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "nebu-hear"},
	}
}

func (Hear) Params() []*v1.Param {
	return []*v1.Param{
		{Name: "threads", Label: "Threads", Type: v1.ParamType_PARAM_TYPE_INT, Min: 1, Step: 1, Group: "Compute", Flag: "--threads", Placeholder: "by ONNX Runtime",
			Description: "CPU threads per graph"},
		{Name: hearLibrary, Label: "ONNX Runtime", Type: v1.ParamType_PARAM_TYPE_PATH, Group: "Compute", Flag: "--library", Placeholder: "the install's own, else the host's",
			Description: "ONNX Runtime's shared library, release 1.23 or later, such as /usr/lib/libonnxruntime.so"},
	}
}

// Runs the installs server
func (r Hear) Launch(in Launch) (*Command, error) {
	if strings.Contains(filepath.Base(in.Install.Path), "onnxruntime") {
		return nil, fmt.Errorf("%w: install %s is ONNX Runtime's library and no server, install nebu-hear and set %s to this library", ErrParam, in.Install.Path, hearLibrary)
	}
	args := []string{"--listen", net.JoinHostPort(in.Host, strconv.Itoa(in.Port)), "--model", in.Model.GetPath(), "--served", in.Name}
	flags, env, emitted := Flags(r.Params(), in.Params)
	if _, named := emitted[hearLibrary]; !named {
		places, found := hearLibraries(in.Install), ""
		for _, place := range places {
			if fileExists(place) {
				found = place
				break
			}
		}
		if found == "" {
			return nil, fmt.Errorf("%w: the install keeps no ONNX Runtime at %s and the host has none installed, install a release of nebu-hear that carries one or set %s to the path of its shared library", ErrParam, places[0], hearLibrary)
		}
		flags, emitted[hearLibrary] = append(flags, "--library", found), found
	}
	return &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted, Port: in.Port}, nil
}

func (Hear) Prepares(string) bool             { return false }
func (Hear) Prepare(Launch) (*Command, error) { return nil, nil }
func (Hear) PrepareTimeout() time.Duration    { return 0 }
func (Hear) StopGrace() time.Duration         { return 5 * time.Second }
func (Hear) Measure([]string) []*v1.Measurement {
	return nil
}

func (Hear) Probes() []Probe {
	return []Probe{{Key: "version", Args: []string{"--version"}, Parse: versionField}}
}
func (Hear) Triage() []triage.Set { return []triage.Set{triage.Hear{}} }

func (Hear) Health() Health {
	return Health{Path: "/health", Interval: time.Second, SlowAfter: 2 * time.Minute}
}

// The graphs are held in host memory.
func (Hear) Policy() *estimate.Policy {
	policy := &estimate.Policy{Margin: 0.05, OverheadBytes: func(*estimate.Scope) uint64 { return 1 << 30 }}
	for _, kind := range []v1.TensorGroupKind{v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, v1.TensorGroupKind_TENSOR_GROUP_KIND_EXPERTS, v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT,
		v1.TensorGroupKind_TENSOR_GROUP_KIND_VISION, v1.TensorGroupKind_TENSOR_GROUP_KIND_AUDIO, v1.TensorGroupKind_TENSOR_GROUP_KIND_DRAFT, v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER} {
		policy.Groups = append(policy.Groups, estimate.GroupRule{Kind: kind, Pool: v1.PoolKind_POOL_KIND_HOST})
	}
	policy.States = func(*estimate.Scope) []*v1.ParamState {
		return []*v1.ParamState{bounds("threads", 1, 256, 1)}
	}
	return policy
}

func (Hear) Shapes(*v1.Install) []v1.Shape { return []v1.Shape{v1.Shape_SHAPE_SOLO} }

func (Hear) Roles(shape v1.Shape) []Role {
	if shape == v1.Shape_SHAPE_SOLO {
		return soloRoles()
	}
	return nil
}

func (r Hear) LaunchSeat(in Launch) (*Command, error) {
	if in.Seat == nil {
		return nil, fmt.Errorf("%w: a seat launch needs a seat block", ErrParam)
	}
	if _, err := RoleOf(r, in.Seat); err != nil {
		return nil, err
	}
	return r.Launch(in)
}

func (Hear) Transport([]string) string                           { return "" }
func (Hear) Metrics() *v1.MetricNames                            { return &v1.MetricNames{HealthPath: "/health"} }
func (Hear) MetricsPort(_ map[string]string, port int) int       { return port }
func (Hear) AppProtocol(map[string]string) v1.AppProtocol        { return v1.AppProtocol_APP_PROTOCOL_HTTP }
func (Hear) GRPCPort(map[string]string, int) int                 { return 0 }
func (Hear) PortSpan(Launch) int                                 { return 1 }
func (Hear) Ranks(map[string]string) int                         { return 1 }
func (Hear) ExpertParallel(map[string]string) int                { return 1 }
func (Hear) Capacity(map[string]string) uint32                   { return 0 }
func (Hear) KVCapacity(map[string]string, *v1.MemoryPlan) uint32 { return 0 }
func (Hear) Adapters(string, map[string]string) AdapterClient    { return nil }
func (Hear) Sleeper(string, map[string]string) SleepClient       { return nil }

func (Hear) Inventory(Launch, map[string]string) (*v1.RuntimeInventory, error) {
	return &v1.RuntimeInventory{Modalities: []string{ModalityTranscription}, Accelerator: "cpu"}, nil
}

func (Hear) Audio(map[string]string, *v1.RuntimeInventory) ([]string, bool) {
	return []string{CapabilityTranscription}, false
}

// It answers json, text and verbose_json with word times. The gateway makes subtitles of those.
func (Hear) Transcription(map[string]string, *v1.Descriptor) *TranscriptionTraits {
	return &TranscriptionTraits{Timestamps: true, Formats: []string{"json", "text", "verbose_json"}}
}

func (Hear) PortRule() triage.Rule { return Relay{}.PortRule() }

// Exports carry their config's model type as a tag.
func (r Hear) Catalog() (string, []string) { return TaskTranscription, r.Architectures() }
