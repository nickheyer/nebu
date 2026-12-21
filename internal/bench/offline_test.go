package bench

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/nebu/internal/installs"
	"github.com/nickheyer/nebu/internal/tasks"
	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/events"
	"github.com/nickheyer/nebu/pkg/host"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/store"
)

func writeFakeLlamaBench(t *testing.T, dir, argsFile, envFile string, exitCode int) string {
	t.Helper()
	bin := filepath.Join(dir, "llama-bench")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
printf 'CUDA_VISIBLE_DEVICES=%%s\n' "$CUDA_VISIBLE_DEVICES" > %q
echo "ggml_cuda_init: running sweep" >&2
if [ %d -ne 0 ]; then
  echo "simulated bench failure" >&2
  exit %d
fi
cat <<'JSON'
[
  {"build_commit":"bench999","n_batch":2048,"n_ubatch":256,"n_threads":16,"n_gpu_layers":99,"n_cpu_moe":8,"moe_cache_mib":1024,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":512,"n_gen":0,"n_depth":0,"avg_ns":256000000,"avg_ts":2000.0,"stddev_ts":15.0},
  {"build_commit":"bench999","n_batch":2048,"n_ubatch":256,"n_threads":16,"n_gpu_layers":99,"n_cpu_moe":8,"moe_cache_mib":1024,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":0,"n_gen":128,"n_depth":0,"avg_ns":2560000000,"avg_ts":50.0,"stddev_ts":1.2},
  {"build_commit":"bench999","n_batch":2048,"n_ubatch":512,"n_threads":16,"n_gpu_layers":99,"n_cpu_moe":8,"moe_cache_mib":1024,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":512,"n_gen":0,"n_depth":0,"avg_ns":204800000,"avg_ts":2500.0,"stddev_ts":20.0},
  {"build_commit":"bench999","n_batch":2048,"n_ubatch":512,"n_threads":16,"n_gpu_layers":99,"n_cpu_moe":8,"moe_cache_mib":1024,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":0,"n_gen":128,"n_depth":0,"avg_ns":2133333333,"avg_ts":60.0,"stddev_ts":0.8}
]
JSON
`, argsFile, envFile, exitCode, exitCode)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestOfflineSweepFallbackBinaryArgsEnvAffinityAndParsing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "qwen3.gguf")
	if err := os.WriteFile(weights, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId: "hf",
		Repo:     "org/qwen3-30b",
		Group:    "Q4_K_M",
		FormatId: "gguf",
		Path:     dir,
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:1",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "qwen3.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(dir, "llama-bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(dir, "args.txt")
	envFile := filepath.Join(dir, "env.txt")
	// Install has NO facts["bench"]; locateBenchBinary must fall back to sibling llama-bench beside Path!
	writeFakeLlamaBench(t, binDir, argsFile, envFile, 0)
	serverBin := filepath.Join(binDir, "llama-server")
	if err := os.WriteFile(serverBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	install := &v1.Install{
		Id:        "llama-inst-1",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_BUILT,
		Path:      serverBin,
		Dir:       binDir,
		Version:   "b5100",
		CreatedAt: timestamppb.Now(),
	}
	if err := database.PutInstall(ctx, install); err != nil {
		t.Fatal(err)
	}

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-aaaa", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 32 << 30, Facts: map[string]string{"index": "0", "numa_node": "0"}},
			{Id: "GPU-bbbb", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 32 << 30, Facts: map[string]string{"index": "1", "numa_node": "1"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-aaaa", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-aaaa", TotalBytes: 32 << 30, FreeBytes: 32 << 30},
			{Id: "GPU-bbbb", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-bbbb", TotalBytes: 32 << 30, FreeBytes: 32 << 30},
		},
		numa: &v1.NumaTopology{
			Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1}}, {Id: 1, Cpus: []uint32{2, 3}}},
			AllowedNodes:          []uint32{0, 1},
			AllowedCpus:           []uint32{0, 1, 2, 3},
			CpuAffinityPermitted:  false, // Non-strict affinity exercises plan+evaluate without requiring container syscalls.
			MemoryPolicyPermitted: false,
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)

	mgr := &Manager{
		DB:       database,
		Installs: &installs.Manager{DB: database},
		Store:    blobs,
		Host:     prober,
		Tasks:    work,
		Events:   bus,
		Log:      discardLogger(),
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-1",
				MemoryPolicy: "bind:0",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 2 << 30, AnonBytes: 2 << 30}},
			}
		},
	}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId:     "hf",
			Repo:         "org/qwen3-30b",
			Group:        "Q4_K_M",
			DeviceIds:    []string{"GPU-aaaa"},
			PromptTokens: []uint32{512},
			GenTokens:    []uint32{128},
			DepthTokens:  []uint32{0},
			Ubatches:     []uint32{256, 512},
			Batches:      []uint32{2048},
			Threads:      []uint32{16},
			CpuMoeLayers: []uint32{8},
			GpuLayers:    []uint32{99},
			MoeCacheMib:  []uint32{1024},
			Repetitions:  3,
			FlashAttn:    true,
			CacheTypeK:   "q8_0",
			CacheTypeV:   "q8_0",
			ExtraArgs:    `--mmap 0 -ot "blk\.0\.ffn=CPU"`,
			Affinity: &v1.Affinity{
				CpuPolicy:    v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
				MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
			},
		},
	})
	if err != nil {
		t.Fatalf("Run offline: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("offline sweep task failed: %v", err)
	}

	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
		t.Fatalf("final state = %v error=%q", got.GetState(), got.GetError())
	}

	// Verify args and CUDA_VISIBLE_DEVICES passed to llama-bench.
	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	argLines := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
	joinedArgs := strings.Join(argLines, " ")
	for _, want := range []string{
		"-m " + weights,
		"-o json",
		"-p 512",
		"-n 128",
		"-d 0",
		"-ub 256,512",
		"-b 2048",
		"-t 16",
		"-ncmoe 8",
		"-ngl 99",
		"--moe-cache-mib 1024",
		"-r 3",
		"-fa 1",
		"-ctk q8_0",
		"-ctv q8_0",
		"--mmap 0 -ot blk\\.0\\.ffn=CPU",
	} {
		if !strings.Contains(joinedArgs, want) {
			t.Errorf("llama-bench args %q missing %q", joinedArgs, want)
		}
	}
	envBytes, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(envBytes)) != "CUDA_VISIBLE_DEVICES=GPU-aaaa" {
		t.Fatalf("env = %q, want CUDA_VISIBLE_DEVICES=GPU-aaaa", strings.TrimSpace(string(envBytes)))
	}

	// Verify parsed trials & varying sweep naming.
	if len(got.GetTrials()) != 4 {
		t.Fatalf("got %d trials, want 4", len(got.GetTrials()))
	}
	if got.GetTrials()[0].GetName() != "pp512/n_ubatch=256" || got.GetTrials()[0].GetPromptTokensPerSecond() != 2000.0 || !almostEqual(got.GetTrials()[0].GetTtftMs(), 256.0, 1e-6) {
		t.Fatalf("trial[0] = %+v", got.GetTrials()[0])
	}
	if got.GetTrials()[1].GetName() != "tg128/n_ubatch=256" || got.GetTrials()[1].GetDecodeTokensPerSecond() != 50.0 || !almostEqual(got.GetTrials()[1].GetMsPerToken(), 20.0, 1e-6) || !almostEqual(got.GetTrials()[1].GetDecodeTpsStddev(), 1.2, 1e-6) {
		t.Fatalf("trial[1] = %+v", got.GetTrials()[1])
	}
	if got.GetTrials()[3].GetName() != "tg128/n_ubatch=512" || got.GetTrials()[3].GetPointParams()["moe_cache_mib"] != "1024" {
		t.Fatalf("trial[3] = %+v", got.GetTrials()[3])
	}
	if !almostEqual(got.GetSummary().GetPromptTokensPerSecond(), 2250.0, 1e-6) || !almostEqual(got.GetSummary().GetDecodeTokensPerSecond(), 55.0, 1e-6) {
		t.Fatalf("summary = %+v", got.GetSummary())
	}
	if got.GetAffinityReport() == nil || len(got.GetMeasurements()) == 0 {
		t.Fatalf("expected affinity report and NUMA measurements, got report=%v meas=%v", got.GetAffinityReport(), got.GetMeasurements())
	}
}

func TestOfflineGPUBusyRejectionAndAllowBusy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "m.gguf")
	if err := os.WriteFile(weights, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId: "hf",
		Repo:     "org/m",
		Group:    "q4",
		FormatId: "gguf",
		Path:     dir,
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:1",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "m.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	benchBin := writeFakeLlamaBench(t, dir, filepath.Join(dir, "args"), filepath.Join(dir, "env"), 0)
	if err := database.PutInstall(ctx, &v1.Install{
		Id:        "inst-1",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_ADOPTED,
		Path:      filepath.Join(dir, "llama-server"),
		Dir:       dir,
		Facts:     map[string]string{"bench": benchBin},
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX 5090", MemoryTotalBytes: 32 << 30, MemoryFreeBytes: 10 << 30, Facts: map[string]string{"index": "0"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 32 << 30, FreeBytes: 10 << 30},
		},
		procs: []*v1.ProcessUse{
			{DeviceId: "GPU-0", Pid: 4321, Bytes: 20 << 30, Command: "llama-server", InstanceId: "inst-live", InstanceName: "coder"},
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	mgr := &Manager{
		DB:       database,
		Installs: &installs.Manager{DB: database},
		Store:    blobs,
		Host:     prober,
		Tasks:    work,
		Events:   bus,
		Log:      discardLogger(),
	}

	// Must fail fast with ErrBenchmarkBusy naming occupant, PID, borrow_slot, and allow_busy.
	_, _, err = mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf",
			Repo:     "org/m",
			Group:    "q4",
		},
	})
	if !errors.Is(err, ErrBenchmarkBusy) {
		t.Fatalf("expected ErrBenchmarkBusy, got %v", err)
	}
	for _, want := range []string{"coder", "4321", "borrow_slot", "allow_busy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("busy error %q missing %q", err.Error(), want)
		}
	}

	// allow_busy bypasses the occupancy preflight and succeeds.
	_, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId:  "hf",
			Repo:      "org/m",
			Group:     "q4",
			AllowBusy: true,
		},
	})
	if err != nil {
		t.Fatalf("Run with allow_busy failed: %v", err)
	}
	if err := work.WaitOK(ctx, task.GetId()); err != nil {
		t.Fatalf("allow_busy sweep failed: %v", err)
	}

	// Small VRAM holder (<= 512 MiB, e.g. Xorg/desktop) does not block without allow_busy.
	probe.setProcesses([]*v1.ProcessUse{
		{DeviceId: "GPU-0", Pid: 100, Bytes: 256 << 20, Command: "Xorg"},
	})
	_, task2, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId: "hf",
			Repo:     "org/m",
			Group:    "q4",
		},
	})
	if err != nil {
		t.Fatalf("small VRAM holder should not block: %v", err)
	}
	if err := work.WaitOK(ctx, task2.GetId()); err != nil {
		t.Fatalf("sweep with small VRAM holder failed: %v", err)
	}
}

func TestOfflineBorrowSlotStopsAndAlwaysRelaunches(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	for _, tc := range []struct {
		name     string
		exitCode int
		wantOK   bool
	}{
		{"relaunch after sweep succeeds", 0, true},
		{"relaunch after sweep fails", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			h := newOnlineHarness(t, ctx, srv)
			// Dynamically report GPU occupied whenever the slot holds a live instance.
			h.prober.Decorate = func(prof *v1.HostProfile) {
				if live := h.instances.InSlot(h.slot.GetId()); len(live) > 0 {
					prof.Processes = []*v1.ProcessUse{{
						DeviceId:     "GPU-0",
						Pid:          live[0].GetPid(),
						Bytes:        20 << 30,
						Command:      "fake-server",
						InstanceId:   live[0].GetId(),
						InstanceName: live[0].GetName(),
					}}
				} else {
					prof.Processes = nil
				}
			}

			// Put fake llama-bench beside the slot's install binary and record it in facts["bench"].
			benchBin := writeFakeLlamaBench(t, h.dir, filepath.Join(h.dir, "args"), filepath.Join(h.dir, "env"), tc.exitCode)
			h.install.Facts["bench"] = benchBin
			if err := h.db.PutInstall(ctx, h.install); err != nil {
				t.Fatal(err)
			}

			var observedSlotStopped atomic.Bool
			// Wrap the bench binary to check that the slot had been stopped before llama-bench started.
			checkBin := filepath.Join(h.dir, "llama-bench-check")
			marker := filepath.Join(h.dir, "ran.marker")
			wrapper := fmt.Sprintf("#!/bin/sh\ntouch %q\nexec %q \"$@\"\n", marker, benchBin)
			if err := os.WriteFile(checkBin, []byte(wrapper), 0o755); err != nil {
				t.Fatal(err)
			}
			h.install.Facts["bench"] = checkBin
			if err := h.db.PutInstall(ctx, h.install); err != nil {
				t.Fatal(err)
			}

			sub := h.events.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_SLOT})
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case ev := <-sub.Events():
						if ev.GetSlot().GetId() == h.slot.GetId() && ev.GetSlot().GetState() == v1.SlotState_SLOT_STATE_STOPPED {
							observedSlotStopped.Store(true)
						}
					}
				}
			}()

			mgr := &Manager{
				DB:        h.db,
				Slots:     h.slots,
				Instances: h.instances,
				Installs:  h.installs,
				Store:     h.blobs,
				Host:      h.prober,
				Tasks:     h.tasks,
				Events:    h.events,
				Log:       discardLogger(),
			}

			// Omit source/repo/group/install/runtime so everything is inherited from slot_id!
			run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
				Offline: &v1.OfflineSweepSpec{
					SlotId:     h.slot.GetId(),
					BorrowSlot: true,
				},
			})
			if err != nil {
				t.Fatalf("Run borrow_slot: %v", err)
			}
			waitErr := h.tasks.WaitOK(ctx, task.GetId())
			if tc.wantOK && waitErr != nil {
				t.Fatalf("expected sweep success, got %v", waitErr)
			}
			if !tc.wantOK && waitErr == nil {
				t.Fatal("expected sweep failure")
			}

			got, err := mgr.Get(ctx, run.GetId())
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantOK && got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
				t.Fatalf("state = %v", got.GetState())
			}
			if !tc.wantOK && got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
				t.Fatalf("state = %v, want FAILED", got.GetState())
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("llama-bench never ran: %v", err)
			}

			// Verify the borrowed slot was stopped and then relaunched back to READY!
			deadline := time.Now().Add(15 * time.Second)
			for {
				s, occ, err := h.slots.Get(h.slot.GetId())
				if err == nil && s.GetState() == v1.SlotState_SLOT_STATE_READY && occ != nil && occ.GetId() != h.instance.GetId() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("borrowed slot did not relaunch to READY (slot=%v occ=%v)", s.GetState(), occ)
				}
				time.Sleep(25 * time.Millisecond)
			}
			if !observedSlotStopped.Load() {
				t.Fatal("never observed slot entering STOPPED state before relaunch")
			}
		})
	}
}

func TestOfflineValidationErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "m.gguf")
	if err := os.WriteFile(weights, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId: "hf",
		Repo:     "org/m",
		Group:    "q4",
		FormatId: "gguf",
		Path:     dir,
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:1",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "m.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutInstall(ctx, &v1.Install{
		Id:        "no-bench",
		RuntimeId: "llamacpp",
		Kind:      v1.InstallKind_INSTALL_KIND_ADOPTED,
		Path:      filepath.Join(dir, "missing-dir", "llama-server"),
		Dir:       filepath.Join(dir, "missing-dir"),
		CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		DB:       database,
		Installs: &installs.Manager{DB: database},
		Store:    blobs,
		Tasks:    tasks.New(ctx, discardLogger(), database, events.New()),
		Log:      discardLogger(),
	}

	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{Repo: "org/m", BorrowSlot: true},
	}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("borrow_slot without slot_id err = %v, want ErrBenchmark", err)
	}
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{Repo: "org/m", ExtraArgs: `--unclosed "quote`},
	}); !errors.Is(err, ErrBenchmark) {
		t.Fatalf("bad extra_args err = %v, want ErrBenchmark", err)
	}
	if _, _, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{SourceId: "hf", Repo: "org/m", Group: "q4", InstallId: "no-bench"},
	}); !errors.Is(err, ErrBenchmark) || !strings.Contains(err.Error(), "llama-bench") {
		t.Fatalf("missing llama-bench err = %v", err)
	}
}

func TestOfflineBorrowSlotRelaunchesOnTaskCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	started := filepath.Join(h.dir, "started.marker")
	slowBench := filepath.Join(h.dir, "llama-bench-slow")
	script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexec sleep 30\n", started)
	if err := os.WriteFile(slowBench, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	h.install.Facts["bench"] = slowBench
	if err := h.db.PutInstall(ctx, h.install); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		DB:        h.db,
		Slots:     h.slots,
		Instances: h.instances,
		Installs:  h.installs,
		Store:     h.blobs,
		Host:      h.prober,
		Tasks:     h.tasks,
		Events:    h.events,
		Log:       discardLogger(),
	}

	run, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SlotId:     h.slot.GetId(),
			BorrowSlot: true,
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Wait until llama-bench has started (meaning the slot was stopped).
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for slow llama-bench to start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Cancel the benchmark task.
	if _, err := h.tasks.Cancel(task.GetId()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := h.tasks.Wait(ctx, task.GetId()); err != nil {
		t.Fatalf("Wait: %v", err)
	}

	got, err := mgr.Get(ctx, run.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got.GetState() != v1.BenchmarkState_BENCHMARK_STATE_CANCELLED {
		t.Fatalf("state = %v, want CANCELLED", got.GetState())
	}

	// Verify the borrowed slot was relaunched even though the benchmark was cancelled!
	deadline = time.Now().Add(15 * time.Second)
	for {
		s, occ, err := h.slots.Get(h.slot.GetId())
		if err == nil && s.GetState() == v1.SlotState_SLOT_STATE_READY && occ != nil && occ.GetId() != h.instance.GetId() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("borrowed slot did not relaunch after cancel (slot=%v occ=%v)", s.GetState(), occ)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestOfflineSlotParamInheritanceLoadModeAndMmapWarning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	t.Setenv("NEBU_BENCH_SECRET_TEST", "should-not-leak")
	ctx := context.Background()
	dir := t.TempDir()
	database := openTestDB(t)
	blobs, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "chonk.gguf")
	if err := os.WriteFile(weights, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := blobs.WriteManifest(&v1.StoredModel{
		SourceId: "hf",
		Repo:     "org/chonk",
		Group:    "MXFP4",
		FormatId: "gguf",
		Path:     dir,
		Artifacts: []*v1.StoredArtifact{{
			Digest:   "sha256:1",
			Path:     weights,
			Artifact: &v1.Artifact{Path: "chonk.gguf", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	writeHelpBench := func(name, helpText, argsFile, envFile string) string {
		bin := filepath.Join(dir, name)
		script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--help" ]; then
  cat <<'HELP'
%s
HELP
  exit 0
fi
printf '%%s\n' "$@" > %q
env > %q
cat <<'JSON'
[{"build_commit":"abc123","n_batch":4096,"n_ubatch":512,"n_threads":4,"n_gpu_layers":99,"n_cpu_moe":39,"type_k":"q8_0","type_v":"q8_0","flash_attn":1,"n_prompt":0,"n_gen":128,"n_depth":0,"avg_ns":5000000000,"avg_ts":25.6,"stddev_ts":0.3}]
JSON
`, helpText, argsFile, envFile)
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		return bin
	}

	modernArgs := filepath.Join(dir, "modern.args")
	modernEnv := filepath.Join(dir, "modern.env")
	modernBin := writeHelpBench("llama-bench-modern", "  -lm, --load-mode <mode>\n  -mmp, --mmap <0|1>\n  -nopo, --no-op-offload <0|1>\n  --repack <0|1>\n", modernArgs, modernEnv)

	legacyArgs := filepath.Join(dir, "legacy.args")
	legacyEnv := filepath.Join(dir, "legacy.env")
	legacyBin := writeHelpBench("llama-bench-legacy", "  -mmp, --mmap <0|1>\n", legacyArgs, legacyEnv)

	if err := database.PutInstall(ctx, &v1.Install{
		Id: "inst-modern", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT,
		Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{"bench": modernBin}, CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutInstall(ctx, &v1.Install{
		Id: "inst-legacy", RuntimeId: "llamacpp", Kind: v1.InstallKind_INSTALL_KIND_BUILT,
		Path: filepath.Join(dir, "llama-server"), Dir: dir, Facts: map[string]string{"bench": legacyBin}, CreatedAt: timestamppb.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	probe := &testProbe{
		devices: []*v1.Device{
			{Id: "GPU-0", Kind: v1.DeviceKind_DEVICE_KIND_GPU, Vendor: "nvidia", Name: "RTX PRO 6000", MemoryTotalBytes: 96 << 30, MemoryFreeBytes: 96 << 30, Facts: map[string]string{"index": "0", "numa_node": "0"}},
		},
		pools: []*v1.MemoryPool{
			{Id: "GPU-0", Kind: v1.PoolKind_POOL_KIND_DEVICE, DeviceId: "GPU-0", TotalBytes: 96 << 30, FreeBytes: 96 << 30},
		},
		numa: &v1.NumaTopology{
			Nodes:                 []*v1.NumaNode{{Id: 0, Cpus: []uint32{0, 1, 2, 3}, PhysicalCpus: []uint32{0, 1}}},
			AllowedNodes:          []uint32{0},
			AllowedCpus:           []uint32{0, 1, 2, 3},
			CpuAffinityPermitted:  false,
			MemoryPolicyPermitted: false,
		},
	}
	prober := host.New([]host.Probe{probe}, nil, time.Minute)
	bus := events.New()
	work := tasks.New(ctx, discardLogger(), database, bus)
	slot := &v1.Slot{
		Id: "slot-chonk", Name: "chonk", RuntimeId: "llamacpp", InstallId: "inst-modern",
		DeviceIds: []string{"GPU-0"},
		Request:   &v1.RunRequest{SourceId: "hf", Repo: "org/chonk", Group: "MXFP4"},
		Params: map[string]string{
			"load_mode":          "none",
			"flash_attn":         "on",
			"cache_type_k":       "q8_0",
			"cache_type_v":       "q8_0",
			"n_batch":            "4096",
			"kv_offload":         "off",
			"op_offload":         "off",
			"repack":             "off",
			"split_mode":         "layer",
			"env.GGML_TEST_FLAG": "42",
		},
		Affinity: &v1.Affinity{
			CpuPolicy:         v1.CpuPolicy_CPU_POLICY_GPU_LOCAL,
			MemoryPolicy:      v1.MemoryPolicy_MEMORY_POLICY_BIND,
			PhysicalCoresOnly: true,
		},
	}

	// Verify resolveOfflineEffective inherits slot params and auto-coordinates threads when ApplyCPU is true.
	plan := &affinity.Plan{
		Requested:    slot.GetAffinity(),
		TargetNodes:  []uint32{0},
		TargetCPUs:   []uint32{0, 1, 2, 3},
		MemoryPolicy: v1.MemoryPolicy_MEMORY_POLICY_BIND,
		ApplyCPU:     true,
		ApplyMemory:  true,
	}
	eff := resolveOfflineEffective(&v1.OfflineSweepSpec{
		CpuMoeLayers: []uint32{39, 37},
	}, slot, nil, plan, nil)
	if eff.loadMode != "none" || !eff.flashAttn || eff.cacheTypeK != "q8_0" || eff.cacheTypeV != "q8_0" || !eff.kvOffloadOff || !eff.opOffloadOff || !eff.repackOff || eff.splitMode != "layer" {
		t.Fatalf("slot param inheritance incomplete: %+v", eff)
	}
	if len(eff.batches) != 1 || eff.batches[0] != 4096 {
		t.Fatalf("expected inherited n_batch=4096, got %v", eff.batches)
	}
	if len(eff.threads) != 1 || eff.threads[0] != 4 {
		t.Fatalf("expected affinity-coordinated threads=4, got %v", eff.threads)
	}
	if eff.env["GGML_TEST_FLAG"] != "42" {
		t.Fatalf("expected inherited env.GGML_TEST_FLAG=42, got %v", eff.env)
	}

	// Verify modern llama-bench receives --load-mode none, --no-op-offload 1, --repack 0, and filtered env.
	mgr := &Manager{
		DB:       database,
		Installs: &installs.Manager{DB: database},
		Store:    blobs,
		Host:     prober,
		Tasks:    work,
		Events:   bus,
		Log:      discardLogger(),
		MeasureAffinity: func(int) affinity.Observed {
			return affinity.Observed{
				CPUs:         "0-1",
				MemoryPolicy: "bind:0",
				MemoryNodes:  []*v1.NumaMemory{{Node: 0, Bytes: 150 << 30, AnonBytes: 150 << 30}},
			}
		},
	}

	// Run directly against modern install with explicit load_mode="none" and verify --load-mode none + no mmap warning.
	runModern, taskModern, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId:  "hf",
			Repo:      "org/chonk",
			Group:     "MXFP4",
			InstallId: "inst-modern",
			LoadMode:  "none",
			Affinity:  slot.GetAffinity(),
		},
	})
	if err != nil {
		t.Fatalf("Run modern: %v", err)
	}
	if err := work.WaitOK(ctx, taskModern.GetId()); err != nil {
		t.Fatalf("modern sweep failed: %v", err)
	}
	gotModern, _ := mgr.Get(ctx, runModern.GetId())
	rawModernArgs, _ := os.ReadFile(modernArgs)
	if !strings.Contains(strings.ReplaceAll(string(rawModernArgs), "\n", " "), "--load-mode none") {
		t.Fatalf("expected --load-mode none in modern args, got %q", string(rawModernArgs))
	}
	rawModernEnv, _ := os.ReadFile(modernEnv)
	if strings.Contains(string(rawModernEnv), "NEBU_BENCH_SECRET_TEST") {
		t.Fatalf("daemon NEBU_* env var leaked into llama-bench")
	}
	for _, w := range gotModern.GetAffinityReport().GetWarnings() {
		if strings.Contains(w, "mmap") {
			t.Fatalf("unexpected mmap warning when load_mode=none: %v", gotModern.GetAffinityReport().GetWarnings())
		}
	}
	if gotModern.GetAffinityReport().GetPeakRssBytes() != (150 << 30) {
		t.Fatalf("peak_rss_bytes = %d, want %d", gotModern.GetAffinityReport().GetPeakRssBytes(), uint64(150<<30))
	}

	// Run against legacy install with load_mode="none" and verify -mmp 0 fallback.
	_, taskLegacy, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SourceId:  "hf",
			Repo:      "org/chonk",
			Group:     "MXFP4",
			InstallId: "inst-legacy",
			LoadMode:  "none",
		},
	})
	if err != nil {
		t.Fatalf("Run legacy: %v", err)
	}
	if err := work.WaitOK(ctx, taskLegacy.GetId()); err != nil {
		t.Fatalf("legacy sweep failed: %v", err)
	}
	rawLegacyArgs, _ := os.ReadFile(legacyArgs)
	if !strings.Contains(strings.ReplaceAll(string(rawLegacyArgs), "\n", " "), "-mmp 0") {
		t.Fatalf("expected -mmp 0 fallback in legacy args, got %q", string(rawLegacyArgs))
	}

	// Verify offlineMmapWarning triggers on bind/preferred + mmap and clears when disabled.
	if w := offlineMmapWarning(plan, "mmap", []string{"-m", weights, "-mmp", "1"}); w == "" {
		t.Fatal("expected NUMA + mmap warning for bind + mmap")
	}
	if w := offlineMmapWarning(plan, "none", []string{"-m", weights, "-mmp", "0"}); w != "" {
		t.Fatalf("unexpected warning when load_mode=none: %q", w)
	}
	if w := offlineMmapWarning(plan, "", []string{"-m", weights, "--mmap", "0"}); w != "" {
		t.Fatalf("unexpected warning when --mmap 0 in extra_args: %q", w)
	}
}
