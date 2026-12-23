package runtimes

import (
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/speech"
	"github.com/lotekrelay/nebu/pkg/text"
	"github.com/lotekrelay/nebu/pkg/triage"
	"google.golang.org/protobuf/proto"
)

// AudioCpp serves the model families of audio.cpp, speech and transcription among them, through audiocpp_server.
type AudioCpp struct{ BaseRuntime }

func (AudioCpp) ID() string   { return "audiocpp" }
func (AudioCpp) Name() string { return "audio.cpp" }
func (AudioCpp) Description() string {
	return "Serves the speech and transcription families of audio.cpp from GGUF and safetensors on CPU, CUDA, ROCm, Vulkan, and Metal"
}

// A family loads from a GGUF, its own or the model's publisher's, or from the publisher's safetensors.
func (AudioCpp) Formats() []string  { return []string{"gguf", "safetensors"} }
func (AudioCpp) Kind() v1.ModelKind { return v1.ModelKind_MODEL_KIND_SPEECH }

// The server speaks or transcribes, by the task of the launch.
func (AudioCpp) Kinds() []v1.ModelKind {
	return []v1.ModelKind{v1.ModelKind_MODEL_KIND_SPEECH, v1.ModelKind_MODEL_KIND_TRANSCRIPTION}
}

// What a GGUF is by the tasks of the spec its header carries: a speech model where the speech route answers one,
// a transcription model where it transcribes, both where it does both. A header with no spec does not say.
func (AudioCpp) HeaderKinds(header map[string]string) []v1.ModelKind {
	var spec audioSpec
	if json.Unmarshal([]byte(header[audioSpecKey]), &spec) != nil {
		return nil
	}
	var speaks, hears bool
	for _, task := range spec.Tasks {
		if named, ok := audioTaskNames[task]; ok {
			task = named
		}
		speaks = speaks || task != "" && audioSpeaks(map[string]string{"task": task})
		hears = hears || task == audioHearTask
	}
	var kinds []v1.ModelKind
	if speaks {
		kinds = append(kinds, v1.ModelKind_MODEL_KIND_SPEECH)
	}
	if hears {
		kinds = append(kinds, v1.ModelKind_MODEL_KIND_TRANSCRIPTION)
	}
	return kinds
}

// The architecture a GGUF made by audio.cpp's converter names.
func (AudioCpp) Architectures() []string { return []string{"audiocpp"} }
func (AudioCpp) API() v1.ApiFlavor       { return v1.ApiFlavor_API_FLAVOR_OPENAI }
func (AudioCpp) Requirements() []string {
	return []string{"at least one probed device"}
}

func (AudioCpp) Unmet(h *v1.HostProfile) []string {
	if len(h.GetDevices()) == 0 {
		return []string{"at least one probed device"}
	}
	return nil
}

// The portable builds pick their CPU kernels at start. Linux has no published CUDA build.
func (AudioCpp) Methods() []Method {
	on := func(os, arch string, more func(*v1.HostProfile) bool) func(*v1.HostProfile) bool {
		return func(h *v1.HostProfile) bool { return host.Is(h, os, arch) && (more == nil || more(h)) }
	}
	nvidia := func(h *v1.HostProfile) bool { return host.HasVendor(h, "nvidia") }
	nvidia580 := func(h *v1.HostProfile) bool {
		return nvidia(h) && text.CompareVersions(driverVersion(h, "nvidia"), "580") >= 0
	}
	bin := func(contains, suffix string) Asset {
		return Asset{Prefix: "audio-", Contains: "-bin-" + contains, Suffix: suffix}
	}
	cudart := func(contains string) Asset {
		return Asset{Prefix: "audio-", Contains: "-cudart-" + contains, Suffix: ".zip"}
	}
	const server, exe = "audiocpp_server", "audiocpp_server.exe"
	return []Method{
		{ID: "adopt", Description: "Use an installed audiocpp_server", Kind: v1.InstallKind_INSTALL_KIND_ADOPTED, Binaries: []string{server}},
		{
			ID: "release", Description: "Download audiocpp_server from GitHub releases", Kind: v1.InstallKind_INSTALL_KIND_PREBUILT, Releases: "0xShug0/audio.cpp",
			Rules: []PrebuiltRule{
				{ID: "linux-vulkan", Applies: on("linux", "amd64", host.HasGPU), Assets: []Asset{bin("ubuntu-x64-vulkan-portable", ".tar.gz")}, Binary: server},
				{ID: "linux-cpu", Applies: on("linux", "amd64", nil), Assets: []Asset{bin("ubuntu-x64-cpu-portable", ".tar.gz")}, Binary: server},
				{ID: "macos-arm64", Applies: on("darwin", "arm64", nil), Assets: []Asset{bin("macos-arm64-metal", ".tar.gz")}, Binary: server},
				{ID: "macos-x64", Applies: on("darwin", "amd64", nil), Assets: []Asset{bin("macos-x64-metal", ".tar.gz")}, Binary: server},
				{ID: "windows-cuda13", Applies: on("windows", "amd64", nvidia580), Assets: []Asset{bin("windows-x64-cuda13.", ".zip"), cudart("windows-x64-cuda13.")}, Binary: exe},
				{ID: "windows-cuda12", Applies: on("windows", "amd64", nvidia), Assets: []Asset{bin("windows-x64-cuda12.", ".zip"), cudart("windows-x64-cuda12.")}, Binary: exe},
				{ID: "windows-vulkan", Applies: on("windows", "amd64", host.HasGPU), Assets: []Asset{bin("windows-x64-vulkan-portable", ".zip")}, Binary: exe},
				{ID: "windows-cpu", Applies: on("windows", "amd64", nil), Assets: []Asset{bin("windows-x64-cpu-portable", ".zip")}, Binary: exe},
			},
		},
		{ID: "source", Description: "Build audiocpp_server for this host", Kind: v1.InstallKind_INSTALL_KIND_BUILT, RecipeID: "audiocpp"},
	}
}

const (
	// GGUF keys: the family that loads the file, and its spec as JSON.
	audioFamilyKey = "audiocpp.model_spec.family"
	audioSpecKey   = "audiocpp.model_spec.json"
	// Install facts: the backends the server was built with, and the families it loads.
	factAudioBackends = "backends"
	factAudioFamilies = "families"
	// Kept in the launch's prepared directory: the model's spec, and what the server unpacks of a GGUF.
	audioSpecFile = "model_spec.json"
	audioTempDir  = "tmp"
	// The directory beside the server that holds the spec of each family it loads.
	audioSpecsDir = "model_specs"
)

// The tasks the server takes.
var audioTasks = []string{"", "tts", "clon", "vdes", "asr", "s2s", "vc", "svc", "gen", "align", "vad", "diar", "sep", "spk", "midi", "turn", "wake", "cls"}

// A spec's task names that differ from the server's.
var audioTaskNames = map[string]string{"clone": "clon", "design": "vdes", "music": "gen", "sfx": "gen", "edit": "gen", "audio_generation": "gen", "speaker": "spk", "wake_word": "wake", "classify": "cls"}

// The backend for each vendor's devices, then the ones that drive any.
var (
	audioVendorBackends = map[string]string{"nvidia": "cuda", "amd": "hip", "intel": "sycl"}
	audioAnyBackends    = []string{"vulkan", "metal"}
)

const audioCPU = "cpu"

// The task of a launch that transcribes.
const audioHearTask = "asr"

func (AudioCpp) Params() []*v1.Param {
	const (
		groupIdentity    = "Identity"
		groupModel       = "Model"
		groupCompute     = "Compute"
		groupDiagnostics = "Diagnostics"
	)
	return []*v1.Param{
		{Name: "served_model_name", Label: "Served name", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupIdentity, Advanced: true, Flag: "--model-id", Placeholder: "Launch name",
			Description: "Model name exposed by the API"},
		{Name: "family", Label: "Family", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupModel, Flag: "--family", Placeholder: "Model default",
			Description: "audio.cpp model family"},
		{Name: "task", Label: "Task", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: audioTasks, Group: groupModel, Flag: "--task", Placeholder: "Automatic",
			Description: "Audio inference task (tts, asr, gen)"},
		{Name: "mode", Label: "Mode", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"", "offline", "streaming"}, Group: groupModel, Flag: "--mode", Placeholder: "offline",
			Description: "Inference execution mode (offline or streaming)"},
		{Name: "directory", Label: "Load the directory", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupModel, Advanced: true,
			Description: "Load model directory instead of single GGUF file"},
		{Name: "session_options", Label: "Session options", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupModel, Advanced: true, Placeholder: "family.key=value",
			Description: "Space-separated session key=value options"},
		{Name: "load_options", Label: "Load options", Type: v1.ParamType_PARAM_TYPE_STRING, Group: groupModel, Advanced: true, Placeholder: "key=value",
			Description: "Space-separated load key=value options"},
		{Name: "on_device", Label: "Model on device", Type: v1.ParamType_PARAM_TYPE_INT, Default: Auto, Solved: true, Min: 0, Max: 1, Step: 1, Group: groupCompute,
			Names:       []*v1.ParamName{{Value: "0", Label: "system memory"}, {Value: "1", Label: "device"}},
			Description: "Place weights on GPU (1) or CPU (0)",
			Rule:        "1 if the model fits on a device, otherwise 0"},
		{Name: "backend", Label: "Backend", Type: v1.ParamType_PARAM_TYPE_STRING, Choices: []string{"", audioCPU, "cuda", "hip", "vulkan", "metal", "sycl", "webgpu"}, Group: groupCompute, Flag: "--backend", Placeholder: "Automatic",
			Description: "Compute backend (cpu, cuda, vulkan, metal)"},
		{Name: "threads", Label: "Threads", Type: v1.ParamType_PARAM_TYPE_INT, Unit: "threads", Min: 1, Step: 1, Group: groupCompute, Flag: "--threads", Placeholder: "Automatic",
			Description: "CPU threads for audio inference"},
		{Name: "log", Label: "Log requests and timings", Type: v1.ParamType_PARAM_TYPE_BOOL, Default: "false", Group: groupDiagnostics, Flag: "--log", Advanced: true,
			Description: "Log incoming requests and inference timings"},
	}
}

// The values an install offers for family and backend.
func (AudioCpp) Choices(in *v1.Install) map[string][]string {
	out := map[string][]string{}
	for param, fact := range map[string]string{"family": factAudioFamilies, "backend": factAudioBackends} {
		if v := strings.TrimSpace(in.GetFacts()[fact]); v != "" {
			out[param] = strings.Split(v, ",")
		}
	}
	return out
}

// What a launch reads of a family's spec, from a GGUF's header or the install's catalog.
type audioSpec struct {
	Family       string              `json:"family"`
	Tasks        []string            `json:"tasks"`
	Languages    []string            `json:"languages"`
	Capabilities map[string][]string `json:"capabilities"`
	Options      struct {
		Request []audioOption `json:"request"`
	} `json:"options"`
	UI struct {
		Voices  []string `json:"builtin_voices"`
		Default string   `json:"default_voice"`
	} `json:"ui"`
}

// One request option a spec lists.
type audioOption struct {
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Default     any      `json:"default"`
	Min         float64  `json:"min"`
	Max         float64  `json:"max"`
	Values      []string `json:"values"`
	Required    bool     `json:"required"`
}

// The task a launch runs when it names none: tts where listed, else the spec's first.
func (s *audioSpec) task() string {
	if len(s.Tasks) == 0 {
		return ""
	}
	if slices.Contains(s.Tasks, "tts") {
		return "tts"
	}
	if named, ok := audioTaskNames[s.Tasks[0]]; ok {
		return named
	}
	return s.Tasks[0]
}

// One family of an install's catalog: its name, the repositories it is published in and the files of each package.
type audioEntry struct {
	Family   string `json:"family"`
	Name     string `json:"display_name"`
	Defaults struct {
		Download audioDownload `json:"download"`
	} `json:"package_defaults"`
	Packages []struct {
		Format   string        `json:"format"`
		Files    []string      `json:"files"`
		Download audioDownload `json:"download"`
	} `json:"packages"`
	Sources []audioSource `json:"sources"`
	// The spec's own file.
	file string
}

type audioDownload struct {
	Repo string `json:"repo"`
}

// One form a family loads a model from, with the files it reads, each written as root:path.
type audioSource struct {
	Format   string                     `json:"format"`
	Roots    map[string]string          `json:"roots"`
	Files    map[string]string          `json:"files"`
	Optional map[string]string          `json:"optional_files"`
	Tensors  map[string]json.RawMessage `json:"tensors"`
}

// The files a source reads, each from the model's root.
func (s *audioSource) paths() []string {
	var out []string
	add := func(ref string) {
		root, rel, ok := strings.Cut(ref, ":")
		at, named := s.Roots[root]
		if !ok || rel == "" || !named || strings.HasPrefix(at, "$") {
			return
		}
		if p := path.Join(at, rel); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	for _, refs := range []map[string]string{s.Files, s.Optional} {
		for _, name := range slices.Sorted(maps.Keys(refs)) {
			add(refs[name])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Tensors)) {
		var ref string
		if json.Unmarshal(s.Tensors[name], &ref) == nil {
			add(ref)
		}
	}
	return out
}

// The files of each package of the family that a repository publishes.
func (e *audioEntry) packages(repo string) [][]string {
	var out [][]string
	for _, pkg := range e.Packages {
		from := pkg.Download.Repo
		if from == "" {
			from = e.Defaults.Download.Repo
		}
		if strings.EqualFold(from, repo) {
			out = append(out, pkg.Files)
		}
	}
	return out
}

// The catalog an install keeps beside its server, a spec for each family, empty for an install that keeps none.
func audioCatalog(server string) []*audioEntry {
	if server == "" {
		return nil
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(server), audioSpecsDir, "*.json"))
	var out []*audioEntry
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		e := &audioEntry{file: file}
		if json.Unmarshal(raw, e) == nil && e.Family != "" {
			out = append(out, e)
		}
	}
	return out
}

// A name as its letters and digits, which is how a family's name is matched with what a model calls itself.
func audioWord(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return -1
	}, name)
}

// A model type as audio.cpp spells a family: lowercase, its words joined by underscores.
func audioSpelled(name string) string {
	fields := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	return strings.Join(fields, "_")
}

// The family the catalog files a repository's file under: the one with a package holding the file, else the only
// one published in the repository.
func audioFiled(catalog []*audioEntry, repo, at string) *audioEntry {
	var in []*audioEntry
	for _, e := range catalog {
		packages := e.packages(repo)
		if len(packages) == 0 {
			continue
		}
		for _, files := range packages {
			if slices.Contains(files, at) {
				return e
			}
		}
		in = append(in, e)
	}
	if len(in) == 1 {
		return in[0]
	}
	return nil
}

// The family a launch that names none loads its model as: the header's, else the one the install's catalog files
// the repository under, else the one the install lists under a name the model goes by. A config's type that no
// family is listed under is given as it is, and the server answers for it.
func audioFamily(in Launch, at string, header map[string]string, catalog []*audioEntry) string {
	if family := header[audioFamilyKey]; family != "" {
		return family
	}
	if e := audioFiled(catalog, in.Model.GetRepo(), at); e != nil {
		return e.Family
	}
	listed := audioListed(in.InstallRecord, catalog)
	meta := in.Descriptor.GetMetadata()
	kind := meta["model_type"]
	for _, name := range []string{kind, speech.FamilyOf(meta), in.Descriptor.GetArchitecture(), header["general.architecture"], path.Base(in.Model.GetRepo())} {
		if family := listed[audioWord(name)]; family != "" {
			return family
		}
	}
	return audioSpelled(kind)
}

// The families an install loads, each by its name as a word, and by its display name where no family is named
// the same.
func audioListed(in *v1.Install, catalog []*audioEntry) map[string]string {
	listed := map[string]string{}
	for _, family := range strings.Split(in.GetFacts()[factAudioFamilies], ",") {
		if family = strings.TrimSpace(family); family != "" {
			listed[audioWord(family)] = family
		}
	}
	for _, e := range catalog {
		listed[audioWord(e.Family)] = e.Family
	}
	for _, e := range catalog {
		if word := audioWord(e.Name); word != "" && listed[word] == "" {
			listed[word] = e.Family
		}
	}
	return listed
}

// The files the install's catalog says load with a repository's file. In a repository a package is published in,
// the rest of the smallest package that holds the file. In any other, the files the family listed under the
// repository's name reads from a model of the file's format.
func (AudioCpp) Beside(in *v1.Install, repo, at string) []string {
	catalog := audioCatalog(in.GetPath())
	var smallest []string
	for _, e := range catalog {
		for _, files := range e.packages(repo) {
			if slices.Contains(files, at) && (smallest == nil || len(files) < len(smallest)) {
				smallest = files
			}
		}
	}
	if smallest != nil {
		return slices.DeleteFunc(slices.Clone(smallest), func(file string) bool { return file == at })
	}
	family := audioListed(in, catalog)[audioWord(path.Base(repo))]
	format := strings.TrimPrefix(path.Ext(at), ".")
	for _, e := range catalog {
		if e.Family != family {
			continue
		}
		for _, s := range e.Sources {
			if s.Format != format {
				continue
			}
			paths := s.paths()
			// The model's root is where the file sits as the source names it, else the file's directory
			root := path.Dir(at)
			for _, p := range paths {
				if at == p || strings.HasSuffix(at, "/"+p) {
					root = strings.TrimSuffix(strings.TrimSuffix(at, p), "/")
					break
				}
			}
			out := []string{}
			for _, p := range paths {
				if file := path.Join(root, p); file != at && !strings.HasPrefix(file, "..") {
					out = append(out, file)
				}
			}
			return out
		}
	}
	return nil
}

// The stored file a launch gives the server: the group's first GGUF, else its first weights, else its first file.
func audioModel(m *v1.StoredModel) *v1.StoredArtifact {
	var weights *v1.StoredArtifact
	for _, sa := range m.GetArtifacts() {
		if strings.HasSuffix(sa.GetPath(), ".gguf") {
			return sa
		}
		if weights == nil && sa.GetArtifact().GetRole() == v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			weights = sa
		}
	}
	if weights == nil && len(m.GetArtifacts()) > 0 {
		weights = m.GetArtifacts()[0]
	}
	return weights
}

// Lays out the repository with the launched GGUFs as files, not links: the server resolves a model's path before
// it looks for what a package keeps beside it.
func audioLayout(dir string, in Launch) error {
	if err := repoLayout(dir, in); err != nil {
		return err
	}
	for _, sa := range in.Model.GetArtifacts() {
		link := filepath.Join(dir, filepath.FromSlash(sa.GetArtifact().GetPath()))
		if _, err := os.Lstat(link); err != nil || !strings.HasSuffix(sa.GetPath(), ".gguf") {
			continue
		}
		next := link + ".next"
		if err := os.Remove(next); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := placeLink(sa.GetPath(), next); err != nil {
			return err
		}
		if err := os.Rename(next, link); err != nil {
			return err
		}
	}
	return nil
}

// The backend a launch runs on when it names none: cpu for a model in system memory, else the first backend of the
// build that drives a device of the launch.
func audioBackend(in Launch, devices []*v1.Device) string {
	if in.Placement == v1.Placement_PLACEMENT_HOST || in.Plan.GetParams()["on_device"] == "0" {
		return audioCPU
	}
	fact := strings.TrimSpace(in.InstallRecord.GetFacts()[factAudioBackends])
	if fact == "" {
		return ""
	}
	built := strings.Split(fact, ",")
	gpus := gpusOf(devices)
	for _, d := range gpus {
		if b := audioVendorBackends[d.GetVendor()]; b != "" && slices.Contains(built, b) {
			return b
		}
	}
	for _, b := range audioAnyBackends {
		if len(gpus) > 0 && slices.Contains(built, b) {
			return b
		}
	}
	return audioCPU
}

// Physical cores of the host's processors.
func cpuCores(h *v1.HostProfile) int64 {
	var n int64
	for _, d := range h.GetDevices() {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
			continue
		}
		if v, err := strconv.ParseInt(d.GetFacts()["cores"], 10, 64); err == nil {
			n += v
		}
	}
	return n
}

func (r AudioCpp) Launch(in Launch) (*Command, error) {
	p := in.Params.Clone()
	if p.Str("served_model_name") == "" {
		p["served_model_name"] = in.Name
	}
	// The server is given the file where the repository's stored files are laid out around it. A group that
	// holds no file gives its directory
	prepared := in.Artifacts["prepared_dir"]
	stored := audioModel(in.Model)
	model, at := in.Model.GetPath(), ""
	if stored != nil {
		model, at = stored.GetPath(), stored.GetArtifact().GetPath()
	}
	if prepared != "" && filepath.IsLocal(filepath.FromSlash(at)) {
		dir := filepath.Join(prepared, omniModelDir)
		if err := audioLayout(dir, in); err != nil {
			return nil, err
		}
		model = filepath.Join(dir, filepath.FromSlash(at))
	}
	if p.Bool("directory") && stored != nil {
		model = filepath.Dir(model)
	}
	header, _ := ggufMetadata(stored.GetPath())
	catalog := audioCatalog(in.Install.Path)
	if p.Str("family") == "" {
		p["family"] = audioFamily(in, at, header, catalog)
	}
	// The spec the launch reads: the header's, kept beside the layout so the header is read once, else the
	// catalog's for the family
	var spec audioSpec
	specFile := ""
	if raw := header[audioSpecKey]; raw != "" && json.Unmarshal([]byte(raw), &spec) == nil {
		if prepared != "" {
			specFile = filepath.Join(prepared, audioSpecFile)
			if err := os.WriteFile(specFile+".next", []byte(raw), 0o644); err != nil {
				return nil, err
			}
			if err := os.Rename(specFile+".next", specFile); err != nil {
				return nil, err
			}
		}
	} else if e := slices.IndexFunc(catalog, func(e *audioEntry) bool { return e.Family == p.Str("family") }); e >= 0 {
		if raw, err := os.ReadFile(catalog[e].file); err == nil && json.Unmarshal(raw, &spec) == nil {
			specFile = catalog[e].file
		}
	}
	if p.Str("task") == "" {
		p["task"] = spec.task()
	}
	devices, err := launchDevices(in)
	if err != nil {
		return nil, err
	}
	// The server's own default is cuda whatever it was built with
	if p.Str("backend") == "" {
		p["backend"] = audioBackend(in, devices)
	}
	if p.Int("threads") <= 0 && p.Str("backend") == audioCPU {
		if n := cpuCores(in.Profile); n > 0 {
			p["threads"] = n
		}
	}
	args := []string{"--model", model, "--host", in.Host, "--port", strconv.Itoa(in.Port), "--no-ui"}
	flags, env, emitted := Flags(r.Params(), p)
	for _, option := range strings.Fields(p.Str("session_options")) {
		flags = append(flags, "--session-option", option)
	}
	for _, option := range strings.Fields(p.Str("load_options")) {
		flags = append(flags, "--load-option", option)
	}
	emitted["model"] = model
	if specFile != "" {
		emitted["model_spec"] = specFile
	}
	// The server unpacks a GGUF's files into the temporary directory and leaves them there
	if prepared != "" {
		env["TMPDIR"] = filepath.Join(prepared, audioTempDir)
		if err := os.MkdirAll(env["TMPDIR"], 0o755); err != nil {
			return nil, err
		}
	}
	cmd := &Command{Command: in.Install.Path, Args: append(args, flags...), Env: env, Params: emitted}
	if p.Str("backend") == audioCPU {
		hideDevices(env)
		return cmd, nil
	}
	pinEnv(env, devices)
	cmd.Devices = devices
	return cmd, nil
}

func (AudioCpp) Health() Health {
	return Health{Path: "/health", Interval: time.Second, SlowAfter: 10 * time.Minute}
}
func (AudioCpp) StopGrace() time.Duration { return 15 * time.Second }
func (AudioCpp) Triage() []triage.Set     { return []triage.Set{triage.AudioCpp{}} }

// Reads --version: "audio.cpp 0.9.7" and "backends: cpu,vulkan".
func audioFacts(out string) map[string]string {
	facts := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "audio.cpp "); ok {
			facts["version"] = v
		}
		if v, ok := strings.CutPrefix(line, "backends: "); ok {
			facts[factAudioBackends] = strings.ReplaceAll(v, " ", "")
		}
	}
	return facts
}

// Reads audiocpp_cli --list-loaders: one "family: tasks" line for each family the build loads.
func audioFamilies(out string) (string, bool) {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && !strings.ContainsAny(name, " =") {
			names = append(names, name)
		}
	}
	return strings.Join(names, ","), len(names) > 0
}

func (AudioCpp) Probes() []Probe {
	cli := func(in Install) string { return filepath.Join(filepath.Dir(in.Path), "audiocpp_cli") }
	return []Probe{
		{Key: "version", Args: []string{"--version"}, Facts: audioFacts, Keys: []string{"version", factAudioBackends}},
		{Key: factAudioFamilies, Command: cli, Args: []string{"--list-loaders"}, Parse: audioFamilies},
	}
}

// With --log the server prints each part's weights in MiB, then the ggml buffer that holds them.
func (AudioCpp) Measure(lines []string) []*v1.Measurement {
	var m measurements
	var mib float64
	sized := false
	for _, line := range lines {
		if _, rest, ok := strings.Cut(line, ".weights.buffer_mb "); ok {
			var err error
			mib, err = strconv.ParseFloat(strings.TrimSpace(rest), 64)
			sized = err == nil
			continue
		}
		if _, name, ok := strings.Cut(line, ".weights.buffer_name "); ok && sized {
			m.add(memorySide(strings.TrimSpace(name))+".weights", uint64(mib*(1<<20)), line)
			sized = false
		}
	}
	return m.list
}

// Counted for the server's graphs, which differ by family.
const audioGraphBytes = 1 << 30

// The server holds a model whole on one backend, so a plan counts one group.
func audioSolve(s *estimate.Scope) {
	whole := proto.Clone(s.Descriptor).(*v1.Descriptor)
	whole.Groups = []*v1.TensorGroup{{Id: "model", Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Layer: -1, Bytes: whole.GetTotalBytes()}}
	s.Descriptor = whole
	if s.Params.Str("backend") == audioCPU && s.Params.IsAuto("on_device") {
		s.Params["on_device"] = int64(0)
	}
}

// The line the server prints when it runs on the cpu backend.
func audioOnProcessors(lines []string) (string, bool) {
	for _, line := range lines {
		if strings.Contains(line, "The cpu server backend is intended for portability and testing") {
			return "0", true
		}
	}
	return "", false
}

func (AudioCpp) Policy() *estimate.Policy {
	return &estimate.Policy{
		Groups:     []estimate.GroupRule{{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OTHER, Pool: v1.PoolKind_POOL_KIND_DEVICE, Param: "on_device"}},
		GroupCache: func(*estimate.Scope, *v1.TensorGroup) (uint64, error) { return audioGraphBytes, nil },
		Margin:     0.1,
		Solve:      audioSolve,
		Stated:     map[string]func([]string) (string, bool){"on_device": audioOnProcessors},
		States: func(s *estimate.Scope) []*v1.ParamState {
			return []*v1.ParamState{bounds("on_device", 0, 1, 1), bounds("threads", 1, cpuThreads(s.Host), 1)}
		},
		Warning: func(*estimate.Scope) string {
			return "Estimated runtime overhead: 1 GiB. Actual memory use depends on the model."
		},
	}
}
