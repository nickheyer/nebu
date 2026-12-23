package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/internal/inspect"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/archs"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	"github.com/lotekrelay/nebu/pkg/events"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
)

// fakeGateway implements LocalGateway by dispatching requests to an httptest.Server.
type fakeGateway struct {
	srv    *httptest.Server
	routes []*v1.Route
}

func (g *fakeGateway) Client(string) *http.Client { return g.srv.Client() }
func (g *fakeGateway) LocalBase() string          { return g.srv.URL }
func (g *fakeGateway) Routes() []*v1.Route        { return g.routes }

// stubLauncher returns handles backed by an external httptest.Server without spawning child processes.
type stubLauncher struct {
	port    int
	nextPID atomic.Int32
}

type stubHandle struct {
	pid  int
	log  *launch.Log
	done chan struct{}
	once sync.Once
}

func (l *stubLauncher) Launch(_ context.Context, spec launch.Spec) (launch.Handle, error) {
	if spec.OnAffinity != nil && spec.Affinity != nil {
		spec.OnAffinity(affinity.Applied{CPU: spec.Affinity.ApplyCPU, Memory: spec.Affinity.ApplyMemory})
	}
	pid := int(l.nextPID.Add(1)) + 90000
	lg := launch.NewLog(100)
	return &stubHandle{pid: pid, log: lg, done: make(chan struct{})}, nil
}

func (h *stubHandle) Pid() int              { return h.pid }
func (h *stubHandle) Done() <-chan struct{} { return h.done }
func (h *stubHandle) Err() error            { return nil }
func (h *stubHandle) Log() *launch.Log      { return h.log }
func (h *stubHandle) Sync()                 {}
func (h *stubHandle) Stop(context.Context, time.Duration) error {
	h.once.Do(func() {
		h.log.Close()
		close(h.done)
	})
	return nil
}

type testProbe struct {
	mu      sync.Mutex
	devices []*v1.Device
	pools   []*v1.MemoryPool
	procs   []*v1.ProcessUse
	numa    *v1.NumaTopology
}

func (p *testProbe) ID() string               { return "test-host" }
func (p *testProbe) Description() string      { return "test probe" }
func (p *testProbe) Runs(string, string) bool { return true }
func (p *testProbe) Run(context.Context) host.Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	return host.Result{
		Status:    v1.ProbeStatus_PROBE_STATUS_OK,
		Devices:   p.devices,
		Pools:     p.pools,
		Processes: p.procs,
		Numa:      p.numa,
	}
}

func (p *testProbe) setProcesses(procs []*v1.ProcessUse) {
	p.mu.Lock()
	p.procs = procs
	p.mu.Unlock()
}

type onlineHarness struct {
	dir       string
	db        *db.DB
	blobs     *store.Store
	tasks     *tasks.Manager
	events    *events.Bus
	installs  *installs.Manager
	instances *instances.Manager
	slots     *slots.Manager
	prober    *host.Prober
	probe     *testProbe
	slot      *v1.Slot
	instance  *v1.Instance
	install   *v1.Install
}

func newOnlineHarness(t *testing.T, ctx context.Context, srv *httptest.Server) *onlineHarness {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })

	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	modelDir := filepath.Join(dir, "model")
	if err := os.MkdirAll(modelDir, 0o755); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(modelDir, "model.gguf")
	if err := os.WriteFile(weights, []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId: "hf",
		Repo:     "org/qwen3-moe",
		Group:    "Q4_K_M",
		FormatId: fake.Format,
		Path:     modelDir,
		Descriptor_: &v1.Descriptor{
			Kind:         v1.ModelKind_MODEL_KIND_LANGUAGE,
			Architecture: "fake",
			Metadata:     map[string]string{descriptor.RevisionKey: descriptor.Revision},
		},
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:abc",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "model.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	inst := &v1.Install{
		Id:        "install-fake-1",
		RuntimeId: fake.RuntimeID,
		Kind:      v1.InstallKind_INSTALL_KIND_ADOPTED,
		Path:      filepath.Join(dir, "fake-server"),
		Dir:       dir,
		Version:   "b5000",
		Facts:     map[string]string{"commit": "deadbeef1234"},
		CreatedAt: timestamppb.Now(),
	}
	if err := database.PutInstall(ctx, inst); err != nil {
		t.Fatal(err)
	}

	_, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 32 << 30, Facts: map[string]string{"index": "0", "numa_node": "0"}},
			{Id: "cpu0", Kind: v1.DeviceKind_DEVICE_KIND_CPU, Name: "EPYC"},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 32 << 30, FreeBytes: 32 << 30},
			{Id: "host", Kind: v1.PoolKind_POOL_KIND_HOST, TotalBytes: 128 << 30, FreeBytes: 128 << 30},
		},
		numa: &v1.NumaTopology{
			Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
			AllowedNodes:          []uint32{0},
			AllowedCpus:           []uint32{0, 1, 2, 3},
			CpuAffinityPermitted:  true,
			MemoryPolicyPermitted: true,
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)

	rts, err := runtimes.New([]runtimes.Runtime{fake.Runtime{}})
	if err != nil {
		t.Fatal(err)
	}
	families, err := archs.New(archs.All())
	if err != nil {
		t.Fatal(err)
	}
	log := discardLogger()
	bus := events.New()
	work := tasks.New(ctx, log, database, bus)
	instMgr := &installs.Manager{DB: database, Runtimes: rts, Host: prober, Tasks: work, Events: bus, Log: log}
	reg := fake.NewRegistrar()
	traffic := fake.NewTraffic()
	launcher := &stubLauncher{port: port}

	insts := &instances.Manager{
		DB:         database,
		Dir:        filepath.Join(dir, "instances"),
		Store:      blobs,
		Runtimes:   rts,
		Installs:   instMgr,
		Inspector:  &inspect.Inspector{Builder: &descriptor.Builder{Archs: families}, Stored: blobs.ListManifests},
		Launcher:   launcher,
		Tasks:      work,
		Host:       prober,
		Registrar:  reg,
		InFlight:   traffic.InFlight,
		Dispatched: traffic.Dispatched,
		Load:       traffic.Load,
		Listening:  func(int) ([]int, error) { return []int{port}, nil },
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-1",
				MemoryPolicy: "bind:0",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 4 << 30, AnonBytes: 4 << 30}},
			}
		},
		DrainTimeout: 2 * time.Second,
		Events:       bus,
		Log:          log,
	}
	sl := &slots.Manager{
		DB:        database,
		Instances: insts,
		Registrar: reg,
		Routes:    reg,
		Tasks:     work,
		Host:      prober,
		Events:    bus,
		Log:       log,
	}
	insts.Slots = sl
	t.Cleanup(func() { insts.Close() })
	if err := sl.Load(ctx); err != nil {
		t.Fatal(err)
	}

	createdSlot, err := sl.Create(ctx, &v1.CreateSlotRequest{
		Name:      "coder",
		DeviceIds: []string{"GPU-0"},
		RuntimeId: fake.RuntimeID,
		InstallId: inst.GetId(),
		Affinity: &v1.Affinity{
			CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
			PhysicalCoresOnly: true,
			NumaNode:          "0",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, occ, task, err := sl.Swap(ctx, &v1.SwapRequest{
		SlotId: createdSlot.GetId(),
		Run: &v1.RunRequest{
			SourceId:  "hf",
			Repo:      "org/qwen3-moe",
			Group:     "Q4_K_M",
			RuntimeId: fake.RuntimeID,
			InstallId: inst.GetId(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("slot startup failed: %v", err)
	}
	liveSlot, liveInst, err := sl.Get(createdSlot.GetId())
	if err != nil || liveInst == nil {
		t.Fatalf("live slot = %v %v %v", liveSlot, liveInst, err)
	}
	_ = occ

	return &onlineHarness{
		dir:       dir,
		db:        database,
		blobs:     blobs,
		tasks:     work,
		events:    bus,
		installs:  instMgr,
		instances: insts,
		slots:     sl,
		prober:    prober,
		probe:     probe,
		slot:      liveSlot,
		instance:  liveInst,
		install:   inst,
	}
}

func TestOnlineBenchmarkThroughGatewayWithTimingsMetricsAndProfile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var chatCalls atomic.Int32
	var metricsCalls atomic.Int32
	var profileCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			if metricsCalls.Add(1) == 1 {
				fmt.Fprintln(w, "# TYPE llamacpp:tokens_predicted_total counter")
				fmt.Fprintln(w, "llamacpp:tokens_predicted_total 10")
			} else {
				fmt.Fprintln(w, "# TYPE llamacpp:tokens_predicted_total counter")
				fmt.Fprintln(w, "llamacpp:tokens_predicted_total 522")
			}
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if profileCalls.Add(1) == 1 {
				fmt.Fprint(w, `{"sync":{"count":5,"time_ms":2.0},"routing":{"hit_ratio":0.75}}`)
			} else {
				fmt.Fprint(w, `{"sync":{"count":25,"time_ms":14.5},"routing":{"hit_ratio":0.92}}`)
			}
		case "/v1/chat/completions":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if body["stream"] != true {
				http.Error(w, "stream must be true", http.StatusBadRequest)
				return
			}
			n := chatCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set(gateway.TraceHeader, fmt.Sprintf("trace-%d", n))
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)

			// Emit first token after a short pause so TTFT > 0.
			time.Sleep(5 * time.Millisecond)
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello \"}}]}\n\n")
			flusher.Flush()
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}]}\n\n")
			flusher.Flush()

			// Vary predicted_per_second slightly across calls so stddev > 0.
			decodeTPS := 100.0 + float64(n%2)*10.0
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":100,\"prompt_tokens_details\":{\"cached_tokens\":20}},\"timings\":{\"prompt_n\":200,\"prompt_per_second\":2500.0,\"predicted_n\":100,\"predicted_per_second\":%.2f,\"draft_n\":80,\"draft_n_accepted\":60,\"moe_cache_hits\":40,\"custom_sync_ms\":3.5}}\n\n", decodeTPS)
			flusher.Flush()
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	sub := h.events.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_BENCHMARK})

	mgr := &Manager{
		DB:        h.db,
		Slots:     h.slots,
		Instances: h.instances,
		Installs:  h.installs,
		Store:     h.blobs,
		Host:      h.prober,
		Tasks:     h.tasks,
		Events:    h.events,
		Gateway:   &fakeGateway{srv: srv},
		Log:       discardLogger(),
	}

	// Empty Cases triggers the default decode-128 + prefill-1024 suite.
	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target:      "coder",
			ProfilePath: "/profile",
		},
		Tags: []string{"baseline", "qwen3"},
	})
	if err != nil {
		t.Fatalf("Run online: %v", err)
	}
	if run.GetState() != v1.BenchmarkState_BENCHMARK_STATE_RUNNING || run.GetTaskId() != task.GetId() {
		t.Fatalf("initial run = %+v", run)
	}
	if err := h.tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("online task failed: %v", err)
	}

	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
		t.Fatalf("final state = %v error=%q", got.GetState(), got.GetError())
	}

	// Check provenance.
	if got.GetSlotId() != h.slot.GetId() || got.GetInstanceId() != h.instance.GetId() {
		t.Fatalf("provenance slot=%q inst=%q", got.GetSlotId(), got.GetInstanceId())
	}
	if got.GetSourceId() != "hf" || got.GetRepo() != "org/qwen3-moe" || got.GetGroup() != "Q4_K_M" {
		t.Fatalf("provenance model = %s/%s/%s", got.GetSourceId(), got.GetRepo(), got.GetGroup())
	}
	if got.GetInstallId() != h.install.GetId() || got.GetBuildCommit() != "deadbeef1234" {
		t.Fatalf("provenance install=%q commit=%q", got.GetInstallId(), got.GetBuildCommit())
	}
	if got.GetAffinity() == nil || got.GetAffinityReport() == nil {
		t.Fatalf("expected affinity and affinity_report on benchmark run")
	}

	// Check default cases: decode-128 (1 warmup + 3 repeats = 4 calls) and prefill-1024 (1 warmup + 2 repeats = 3 calls).
	if chatCalls.Load() != 7 {
		t.Fatalf("expected 7 chat calls (4 + 3), got %d", chatCalls.Load())
	}
	if len(got.GetTrials()) != 2 {
		t.Fatalf("expected 2 default trials, got %d", len(got.GetTrials()))
	}
	tr0 := got.GetTrials()[0]
	if tr0.GetName() != "decode-128" || tr0.GetPromptTokens() != 200 || tr0.GetCompletionTokens() != 100 || tr0.GetCachedTokens() != 20 {
		t.Fatalf("trial[0] = %+v", tr0)
	}
	if tr0.GetTtftMs() <= 0 || tr0.GetDecodeTokensPerSecond() < 100 || tr0.GetDecodeTpsStddev() <= 0 {
		t.Fatalf("trial[0] metrics = %+v", tr0)
	}
	// Draft metrics: 60/80 = 0.75 acceptance; rounds = 100 - 60 = 40; tokens_per_verify_cycle = 1 + 60/40 = 2.5.
	if !almostEqual(tr0.GetDraftAcceptanceRate(), 0.75, 1e-6) || !almostEqual(tr0.GetTokensPerVerifyCycle(), 2.5, 1e-6) {
		t.Fatalf("trial[0] draft metrics: rate=%v tpvc=%v", tr0.GetDraftAcceptanceRate(), tr0.GetTokensPerVerifyCycle())
	}
	if !strings.HasPrefix(tr0.GetTraceId(), "trace-") {
		t.Fatalf("expected X-Nebu-Trace recorded as trace_id, got %q", tr0.GetTraceId())
	}
	if got.GetTrials()[1].GetName() != "prefill-1024" {
		t.Fatalf("trial[1].Name = %q, want prefill-1024", got.GetTrials()[1].GetName())
	}

	// Summary aggregation.
	if got.GetSummary().GetTrialsTotal() != 2 || got.GetSummary().GetTrialsSucceeded() != 2 {
		t.Fatalf("summary = %+v", got.GetSummary())
	}
	if !almostEqual(got.GetSummary().GetDraftAcceptanceRate(), 0.75, 1e-6) || !almostEqual(got.GetSummary().GetTokensPerVerifyCycle(), 2.5, 1e-6) {
		t.Fatalf("summary draft metrics = %+v", got.GetSummary())
	}

	// Profile counters from all 3 sources: metrics_delta, profile, runtime_timings.
	cats := map[string]int{}
	for _, c := range got.GetProfileCounters() {
		cats[c.GetCategory()]++
	}
	if cats[CategoryMetricsDelta] == 0 || cats[CategoryProfile] == 0 || cats[CategoryRuntimeTimings] == 0 {
		t.Fatalf("expected counters from all 3 categories, got %v (%+v)", cats, got.GetProfileCounters())
	}
	if !strings.Contains(got.GetRawProfileJson(), `"hit_ratio":0.92`) {
		t.Fatalf("raw_profile_json = %q", got.GetRawProfileJson())
	}

	// Check CREATED and UPDATED events were published.
	var actions []v1.EventAction
	deadline := time.After(2 * time.Second)
	for len(actions) < 2 {
		select {
		case ev := <-sub.Events():
			if ev.GetId() == run.GetId() {
				actions = append(actions, ev.GetAction())
			}
		case <-deadline:
			t.Fatalf("timed out waiting for benchmark events, got %v", actions)
		}
	}
	if actions[0] != v1.EventAction_EVENT_ACTION_CREATED || actions[1] != v1.EventAction_EVENT_ACTION_UPDATED {
		t.Fatalf("event actions = %v, want [CREATED UPDATED]", actions)
	}
}

func TestOnlineBenchmarkDirectAndConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	var sawSeed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if _, ok := body["seed"]; ok {
				sawSeed.Store(true)
			}
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			inFlight.Add(-1)

			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":16,\"completion_tokens\":32},\"timings\":{\"predicted_per_second\":50.0,\"prompt_per_second\":400.0}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	mgr := &Manager{
		DB:        h.db,
		Slots:     h.slots,
		Instances: h.instances,
		Installs:  h.installs,
		Host:      h.prober,
		Tasks:     h.tasks,
		Events:    h.events,
		Log:       discardLogger(),
	}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target: h.instance.GetId(),
			Direct: true,
			Cases: []*v1.BenchmarkPromptCase{{
				Name:        "concurrent-3",
				Prompt:      "say ok",
				MaxTokens:   32,
				Repeats:     2,
				Warmup:      0,
				Seed:        -1, // Negative omits seed.
				Concurrency: 3,
			}},
		},
	})
	if err != nil {
		t.Fatalf("Run direct online: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("direct task failed: %v", err)
	}
	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if sawSeed.Load() {
		t.Fatal("negative seed should omit seed field from JSON body")
	}
	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent in-flight requests >= 2, got %d", maxInFlight.Load())
	}
	tr := got.GetTrials()[0]
	if tr.GetPointParams()["concurrency"] != "3" {
		t.Fatalf("point_params = %v", tr.GetPointParams())
	}
	// 3 streams * 50 t/s = 150 t/s aggregate decode throughput.
	if !almostEqual(tr.GetDecodeTokensPerSecond(), 150.0, 1e-6) {
		t.Fatalf("aggregate decode t/s = %v, want 150", tr.GetDecodeTokensPerSecond())
	}
	// Per-stream ms/token = 1000 / 50 = 20 ms.
	if !almostEqual(tr.GetMsPerToken(), 20.0, 1e-6) {
		t.Fatalf("ms_per_token = %v, want 20", tr.GetMsPerToken())
	}
}

func TestOnlineBenchmarkValidationErrors(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)
	mgr := &Manager{
		DB:    database,
		Tasks: tasks.New(ctx, discardLogger(), database, events.New()),
		Log:   discardLogger(),
	}

	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("empty request err = %v, want ErrBenchmark", err)
	}
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online:  &v1.OnlineBenchmarkSpec{Target: "x"},
		Offline: &v1.OfflineSweepSpec{Repo: "org/m"},
	}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("both specs err = %v, want ErrBenchmark", err)
	}
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{Target: "x", ProfilePath: "http://evil/profile"},
	}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("bad profile_path err = %v, want ErrBenchmark", err)
	}
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{Target: "missing"},
	}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("unknown target err = %v, want ErrBenchmark", err)
	}
}

func TestOnlineBenchmarkUpstreamFailureMarksRunFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"message":"backend exploded"}}`)
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	mgr := &Manager{
		DB:        h.db,
		Slots:     h.slots,
		Instances: h.instances,
		Installs:  h.installs,
		Host:      h.prober,
		Tasks:     h.tasks,
		Events:    h.events,
		Gateway:   &fakeGateway{srv: srv},
		Log:       discardLogger(),
	}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target: h.slot.GetId(),
			Cases: []*v1.BenchmarkPromptCase{{
				Name:      "fail-case",
				Prompt:    "hi",
				MaxTokens: 16,
				Repeats:   1,
				Warmup:    0,
			}},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, task.GetId()); err == nil {
		t.Fatal("expected task to fail on HTTP 500")
	}
	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
		t.Fatalf("state = %v, want FAILED", got.GetState())
	}
	if !strings.Contains(got.GetError(), "backend exploded") {
		t.Fatalf("error = %q, want backend exploded", got.GetError())
	}
	if len(got.GetTrials()) != 1 || got.GetTrials()[0].GetError() == "" || got.GetSummary().GetTrialsSucceeded() != 0 {
		t.Fatalf("trials = %+v summary = %+v", got.GetTrials(), got.GetSummary())
	}
}
