package bench

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/pkg/launch"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// NEB-19: PreviewBenchmark resolves offline and online specs cleanly with zero side effects.
func TestWave6PreviewBenchmarkOfflineAndOnline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub requires POSIX sh")
	}
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)

	// Install a fake llama-bench binary next to the slot's install dir with capability facts.
	benchBin := writeFakeLlamaBench(t, h.dir, filepath.Join(h.dir, "args.txt"), filepath.Join(h.dir, "env.txt"), 0)
	caps := runtimes.ParseBenchHelp(`
  -m, --model <file>
  -o, --output <fmt>   (default: md) [csv,json,jsonl,md,sql]
  -p, --n-prompt <n>   (default: 512)
  -n, --n-gen <n>      (default: 128)
  -t, --threads <n>    (default: 8)
  -r, --repetitions <n> (default: 5)
  -ub, --ubatch-size <n> (default: 512)
  -lm, --load-mode <mode> (default: auto) [auto,none,mmap,mlock,dio]
  -fa, --flash-attn <0|1> (default: 0)
  --api-key <key>
`)
	capsJSON := runtimes.EncodeBenchCapabilities(caps)
	h.install.Facts[runtimes.FactBench] = benchBin
	h.install.Facts[runtimes.FactBenchCaps] = capsJSON
	if err := h.db.PutInstall(ctx, h.install); err != nil {
		t.Fatal(err)
	}

	// Put a secret env var and slot params on the running slot.
	const secretTok = "hf_PreviewSecretToken9999999"
	updatedSlot, err := h.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:        h.slot.GetId(),
		Name:      h.slot.GetName(),
		DeviceIds: h.slot.GetDeviceIds(),
		RuntimeId: h.slot.GetRuntimeId(),
		InstallId: h.slot.GetInstallId(),
		Affinity:  h.slot.GetAffinity(),
		Params: map[string]string{
			"n_ctx":        "8192",
			"n_ubatch":     "512",
			"env.HF_TOKEN": secretTok,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate busy target GPU so preview reports gpus_busy=true + warning without failing!
	h.probe.setProcesses([]*v1.ProcessUse{{
		DeviceId:     "GPU-0",
		Pid:          4242,
		Bytes:        4 << 30,
		InstanceId:   h.instance.GetId(),
		InstanceName: h.instance.GetName(),
	}})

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

	// 1. Offline preview with slot inheritance, multi-load-modes, borrow_slot=true, busy GPU.
	offPrev, err := mgr.Preview(ctx, &v1.PreviewBenchmarkRequest{
		Offline: &v1.OfflineSweepSpec{
			SlotId:       updatedSlot.GetId(),
			BorrowSlot:   true,
			PromptTokens: []uint32{512},
			GenTokens:    []uint32{128},
			Ubatches:     []uint32{256, 512},
			LoadModes:    []string{"none", "mmap"},
			Repetitions:  3,
			ExtraArgs:    "--api-key " + secretTok,
		},
	})
	if err != nil {
		t.Fatalf("Preview offline failed: %v", err)
	}
	if offPrev.GetKind() != v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE {
		t.Fatalf("kind = %v, want OFFLINE", offPrev.GetKind())
	}
	if offPrev.GetSlotId() != updatedSlot.GetId() || offPrev.GetSlotName() != "coder" {
		t.Fatalf("slot = %s / %s", offPrev.GetSlotId(), offPrev.GetSlotName())
	}
	if offPrev.GetBinary() != benchBin {
		t.Fatalf("binary = %q, want %q", offPrev.GetBinary(), benchBin)
	}
	// 2 load modes * (pp512 + tg128) * 2 ubatches = 8 points * 3 reps = 24 total reps.
	if offPrev.GetTotalPoints() != 8 || offPrev.GetRepetitionsPerPoint() != 3 || offPrev.GetTotalRepetitions() != 24 {
		t.Fatalf("points=%d reps=%d total=%d, want 8/3/24", offPrev.GetTotalPoints(), offPrev.GetRepetitionsPerPoint(), offPrev.GetTotalRepetitions())
	}
	if len(offPrev.GetCommands()) != 2 {
		t.Fatalf("expected 2 load-mode commands, got %d: %v", len(offPrev.GetCommands()), offPrev.GetCommands())
	}
	if !offPrev.GetGpusBusy() {
		t.Fatal("expected gpus_busy=true")
	}
	if offPrev.GetParity() == nil || !offPrev.GetParity().GetSlotInherited() {
		t.Fatalf("expected slot_inherited parity report, got %+v", offPrev.GetParity())
	}
	if offPrev.GetAffinityPreview() == nil || offPrev.GetAffinityPreview().GetTargetNodesRange() != "0" || offPrev.GetAffinityPreview().GetTargetCpusRange() != "0-1" {
		t.Fatalf("unexpected affinity_preview: %+v", offPrev.GetAffinityPreview())
	}
	if offPrev.GetEnvOverrides()["HF_TOKEN"] != redact.Placeholder {
		t.Fatalf("expected HF_TOKEN redacted in env_overrides, got %v", offPrev.GetEnvOverrides())
	}
	if strings.Contains(strings.Join(offPrev.GetCommands(), " "), secretTok) {
		t.Fatalf("preview command leaked secret: %v", offPrev.GetCommands())
	}
	// Must include GPU busy warning AND mmap+bind warning AND production context mismatch warning.
	joinedWarns := strings.Join(offPrev.GetWarnings(), "\n")
	for _, wantSub := range []string{"occupied", "mmap", "smaller than production"} {
		if !strings.Contains(strings.ToLower(joinedWarns), wantSub) {
			t.Errorf("expected preview warning containing %q, got:\n%s", wantSub, joinedWarns)
		}
	}

	// Verify ZERO side effects: no DB benchmark records created and slot is still READY/live!
	listed, err := h.db.ListBenchmarks(ctx, db.BenchmarkQuery{})
	if err != nil || len(listed) != 0 {
		t.Fatalf("Preview must not persist benchmark runs, found %d", len(listed))
	}
	curSlot, curInst, err := h.slots.Get(updatedSlot.GetId())
	if err != nil || !slotIsLive(curSlot, curInst) {
		t.Fatalf("Preview must not stop borrowed slot: slot=%+v inst=%+v err=%v", curSlot, curInst, err)
	}

	// 2. Online sweep preview expands candidates * cases with zero slot mutation.
	onPrev, err := mgr.Preview(ctx, &v1.PreviewBenchmarkRequest{
		Online: &v1.OnlineBenchmarkSpec{
			Target: "coder",
			Cases: []*v1.BenchmarkPromptCase{
				{Name: "short", Prompt: "hello", MaxTokens: 32, Repeats: 3},
				{Name: "long", Prompt: "world", PadTokens: 512, MaxTokens: 32, Repeats: 2},
			},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "ub-256", Params: map[string]string{"n_ubatch": "256"}},
				{Name: "ub-1024", Params: map[string]string{"n_ubatch": "1024"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("Preview online sweep failed: %v", err)
	}
	if onPrev.GetKind() != v1.BenchmarkKind_BENCHMARK_KIND_ONLINE {
		t.Fatalf("kind = %v, want ONLINE", onPrev.GetKind())
	}
	if onPrev.GetTotalPoints() != 4 || onPrev.GetTotalRepetitions() != 10 {
		t.Fatalf("online sweep preview points=%d reps=%d, want 4 / 10", onPrev.GetTotalPoints(), onPrev.GetTotalRepetitions())
	}
	if onPrev.GetEffectiveDefaults()["uncached"] != "true" {
		t.Fatalf("expected uncached=true default for online sweep, got %v", onPrev.GetEffectiveDefaults())
	}
}

// hookLauncher wraps stubLauncher to allow deterministic failure or synchronization on launch.
type hookLauncher struct {
	base   *stubLauncher
	mu     sync.Mutex
	onSpec func(ctx context.Context, spec launch.Spec) error
}

func (l *hookLauncher) Launch(ctx context.Context, spec launch.Spec) (launch.Handle, error) {
	l.mu.Lock()
	fn := l.onSpec
	l.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, spec); err != nil {
			return nil, err
		}
	}
	return l.base.Launch(ctx, spec)
}

// NEB-25: Uncached prompt enforcement, online parameter sweeps, concurrent sweep exclusion,
// and guaranteed restoration on success, partial failure, cancellation, and stopped-slot sweeps.
func TestWave6OnlineSweepUncachedAndGuaranteedRestore(t *testing.T) {
	ctx := context.Background()

	var (
		reqMu            sync.Mutex
		seenPrompts      []string
		seenCachePrompts []any
		reportCached     bool
		blockRequests    chan struct{}
		requestStarted   chan struct{}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var body struct {
			CachePrompt any `json:"cache_prompt"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reqMu.Lock()
		seenCachePrompts = append(seenCachePrompts, body.CachePrompt)
		if len(body.Messages) > 0 {
			seenPrompts = append(seenPrompts, body.Messages[len(body.Messages)-1].Content)
		}
		cached := 0
		if reportCached {
			cached = 16
		}
		blk := blockRequests
		started := requestStarted
		reqMu.Unlock()

		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		if blk != nil {
			select {
			case <-blk:
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":16,\"prompt_tokens_details\":{\"cached_tokens\":%d}},\"timings\":{\"prompt_n\":32,\"prompt_per_second\":800,\"predicted_n\":16,\"predicted_per_second\":60}}\n\n", cached)
		fmt.Fprintf(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	h := newOnlineHarness(t, ctx, srv)
	hl := &hookLauncher{base: h.instances.Launcher.(*stubLauncher)}
	h.instances.Launcher = hl

	const origSecret = "sk-orig-slot-secret-1234567890"
	origSlot, err := h.slots.Update(ctx, &v1.UpdateSlotRequest{
		Id:          h.slot.GetId(),
		Name:        h.slot.GetName(),
		Description: "original prod slot",
		DeviceIds:   h.slot.GetDeviceIds(),
		RuntimeId:   h.slot.GetRuntimeId(),
		InstallId:   h.slot.GetInstallId(),
		Affinity:    h.slot.GetAffinity(),
		Params: map[string]string{
			fake.ParamMaxSeqs: "4",
			"env.HF_TOKEN":    origSecret,
		},
		Args: "--orig-flag",
	})
	if err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{
		DB:         h.db,
		Slots:      h.slots,
		Instances:  h.instances,
		Installs:   h.installs,
		Store:      h.blobs,
		Host:       h.prober,
		Tasks:      h.tasks,
		Events:     h.events,
		Gateway:    &fakeGateway{srv: srv},
		HTTPClient: srv.Client(),
		Log:        discardLogger(),
	}

	// 1. Standalone uncached online benchmark sends cache_prompt=false + unique nonces even with pad_tokens=0,
	// and warns if upstream still reports cached_tokens > 0.
	reqMu.Lock()
	reportCached = true
	reqMu.Unlock()
	uncachedRun, uncachedTask, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "uncached-check",
		Online: &v1.OnlineBenchmarkSpec{
			Target:   "coder",
			Direct:   true,
			Uncached: true,
			Cases: []*v1.BenchmarkPromptCase{{
				Name:      "decode-0",
				Prompt:    "constant prompt",
				PadTokens: 0,
				MaxTokens: 16,
				Repeats:   3,
				Warmup:    0,
			}},
		},
	})
	if err != nil {
		t.Fatalf("uncached Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, uncachedTask.GetId()); err != nil {
		t.Fatalf("uncached task failed: %v", err)
	}
	gotUncached, err := mgr.Get(ctx, uncachedRun.GetId())
	if err != nil {
		t.Fatal(err)
	}
	reqMu.Lock()
	if len(seenCachePrompts) != 3 {
		t.Fatalf("expected 3 requests, saw %d", len(seenCachePrompts))
	}
	for i, cp := range seenCachePrompts {
		if cp != false {
			t.Fatalf("request %d cache_prompt = %v, want false", i, cp)
		}
	}
	if seenPrompts[0] == seenPrompts[1] || seenPrompts[1] == seenPrompts[2] {
		t.Fatalf("expected unique nonce prefixes on every uncached request, got %v", seenPrompts)
	}
	if !strings.Contains(seenPrompts[0], "[bench-nonce:") {
		t.Fatalf("expected [bench-nonce:] prefix, got %q", seenPrompts[0])
	}
	seenPrompts = nil
	seenCachePrompts = nil
	reportCached = false
	reqMu.Unlock()

	if !slices.ContainsFunc(gotUncached.GetWarnings(), func(w string) bool { return strings.Contains(w, "cached prompt tokens") }) {
		t.Fatalf("expected cached_tokens warning in uncached mode, got %v", gotUncached.GetWarnings())
	}

	// 2. Online parameter sweep: 2 candidates with partial launch failure on candidate-fail,
	// verifying snapshot capture, trial tagging, secret redaction, and EXACT restoration of original slot!
	hl.mu.Lock()
	hl.onSpec = func(_ context.Context, spec launch.Spec) error {
		if slices.Contains(spec.Args, "--boom") {
			return errors.New("simulated OOM on candidate")
		}
		return nil
	}
	hl.mu.Unlock()

	sweepRun, sweepTask, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "online-sweep-partial-fail",
		Online: &v1.OnlineBenchmarkSpec{
			Target:     "coder",
			Direct:     true,
			DrainFirst: true,
			Cases: []*v1.BenchmarkPromptCase{{
				Name:      "decode-short",
				Prompt:    "hello",
				MaxTokens: 16,
				Repeats:   2,
				Warmup:    0,
			}},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "bad-cand", Params: map[string]string{fake.ParamMaxSeqs: "32"}, Args: "--boom"},
				{Name: "good-cand", Params: map[string]string{fake.ParamMaxSeqs: "16"}, Args: "--fast"},
			},
		},
	})
	if err != nil {
		t.Fatalf("online sweep Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, sweepTask.GetId()); err != nil {
		t.Fatalf("online sweep task failed: %v", err)
	}
	gotSweep, err := mgr.Get(ctx, sweepRun.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotSweep.GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
		t.Fatalf("sweep state = %v, err=%q", gotSweep.GetState(), gotSweep.GetError())
	}
	if len(gotSweep.GetCandidateSnapshots()) != 2 {
		t.Fatalf("expected 2 candidate snapshots, got %d", len(gotSweep.GetCandidateSnapshots()))
	}
	if gotSweep.GetCandidateSnapshots()[0].GetError() == "" {
		t.Fatalf("expected error on bad-cand snapshot, got %+v", gotSweep.GetCandidateSnapshots()[0])
	}
	goodSnap := gotSweep.GetCandidateSnapshots()[1]
	if goodSnap.GetError() != "" || goodSnap.GetInstanceId() == "" || goodSnap.GetParams()[fake.ParamMaxSeqs] != "16" {
		t.Fatalf("unexpected good-cand snapshot: %+v", goodSnap)
	}
	if goodSnap.GetParams()["env.HF_TOKEN"] != redact.Placeholder {
		t.Fatalf("expected redacted env.HF_TOKEN in snapshot, got %v", goodSnap.GetParams())
	}
	if len(gotSweep.GetTrials()) != 2 || gotSweep.GetTrials()[1].GetName() != "good-cand/decode-short" ||
		gotSweep.GetTrials()[1].GetPointParams()["candidate"] != "good-cand" {
		t.Fatalf("unexpected sweep trials: %+v", gotSweep.GetTrials())
	}

	// Verify original slot settings AND live running state were restored verbatim (including raw secret)!
	restoredSlot, restoredInst, err := h.slots.Get(origSlot.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if !slotIsLive(restoredSlot, restoredInst) {
		t.Fatalf("expected live restored slot, got state=%v inst=%v", restoredSlot.GetState(), restoredInst)
	}
	if restoredSlot.GetParams()[fake.ParamMaxSeqs] != "4" ||
		restoredSlot.GetParams()["env.HF_TOKEN"] != origSecret ||
		restoredSlot.GetArgs() != "--orig-flag" ||
		restoredSlot.GetDescription() != "original prod slot" {
		t.Fatalf("slot not faithfully restored: params=%v args=%q desc=%q",
			restoredSlot.GetParams(), restoredSlot.GetArgs(), restoredSlot.GetDescription())
	}

	// 3. Concurrent sweep exclusivity + cancellation restoration test.
	hl.mu.Lock()
	hl.onSpec = nil
	hl.mu.Unlock()

	reqMu.Lock()
	blockRequests = make(chan struct{})
	requestStarted = make(chan struct{}, 1)
	reqMu.Unlock()

	cancelRun, cancelTask, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "online-sweep-cancel",
		Online: &v1.OnlineBenchmarkSpec{
			Target:     "coder",
			Direct:     true,
			DrainFirst: true,
			Cases:      []*v1.BenchmarkPromptCase{{Name: "c1", Prompt: "hi", MaxTokens: 16, Repeats: 2}},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "temp-cand", Params: map[string]string{fake.ParamMaxSeqs: "8"}, Args: "--temp-arg"},
			},
		},
	})
	if err != nil {
		t.Fatalf("cancel sweep Run: %v", err)
	}

	// Wait until the candidate request is actively blocked in flight, then assert concurrent sweep fails with ErrBenchmarkBusy.
	select {
	case <-requestStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for candidate request to start")
	}

	if _, _, busyErr := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "concurrent-conflict",
		Online: &v1.OnlineBenchmarkSpec{
			Target:     "coder",
			Direct:     true,
			Candidates: []*v1.OnlineSweepCandidate{{Name: "other", Params: map[string]string{fake.ParamMaxSeqs: "2"}}},
		},
	}); !errors.Is(busyErr, ErrBenchmarkBusy) {
		t.Fatalf("expected ErrBenchmarkBusy for concurrent sweep on same slot, got %v", busyErr)
	}

	// Cancel the sweep mid-flight and verify restoration still runs!
	if _, err := h.tasks.Cancel(cancelTask.GetId()); err != nil {
		t.Fatalf("Cancel task: %v", err)
	}
	reqMu.Lock()
	close(blockRequests)
	blockRequests = nil
	requestStarted = nil
	reqMu.Unlock()

	_, _ = h.tasks.Wait(ctx, cancelTask.GetId())
	gotCanceled, err := mgr.Get(ctx, cancelRun.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotCanceled.GetState() != v1.BenchmarkState_BENCHMARK_STATE_CANCELLED {
		t.Fatalf("canceled sweep state = %v, want CANCELLED", gotCanceled.GetState())
	}

	restoredSlot, restoredInst, err = h.slots.Get(origSlot.GetId())
	if err != nil || !slotIsLive(restoredSlot, restoredInst) ||
		restoredSlot.GetParams()[fake.ParamMaxSeqs] != "4" || restoredSlot.GetArgs() != "--orig-flag" {
		t.Fatalf("slot not restored after cancel: state=%v params=%v args=%q inst=%v err=%v",
			restoredSlot.GetState(), restoredSlot.GetParams(), restoredSlot.GetArgs(), restoredInst, err)
	}

	// 4. Stopped slot sweep: starts STOPPED, executes candidate, restores back to STOPPED!
	if _, err := h.slots.Stop(ctx, origSlot.GetId()); err != nil {
		t.Fatalf("Stop slot: %v", err)
	}
	stoppedRun, stoppedTask, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
		Name: "stopped-slot-sweep",
		Online: &v1.OnlineBenchmarkSpec{
			Target:     "coder",
			Direct:     true,
			DrainFirst: true,
			Cases:      []*v1.BenchmarkPromptCase{{Name: "c1", Prompt: "hi", MaxTokens: 16, Repeats: 1}},
			Candidates: []*v1.OnlineSweepCandidate{
				{Name: "from-stopped", Params: map[string]string{fake.ParamMaxSeqs: "8"}},
			},
		},
	})
	if err != nil {
		t.Fatalf("stopped slot sweep Run: %v", err)
	}
	if err := h.tasks.WaitOK(ctx, stoppedTask.GetId()); err != nil {
		t.Fatalf("stopped slot sweep task failed: %v", err)
	}
	gotStopped, err := mgr.Get(ctx, stoppedRun.GetId())
	if err != nil || gotStopped.GetState() != v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED {
		t.Fatalf("stopped sweep = %+v err=%v", gotStopped, err)
	}
	afterStopped, afterInst, err := h.slots.Get(origSlot.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if slotIsLive(afterStopped, afterInst) || afterStopped.GetState() != v1.SlotState_SLOT_STATE_STOPPED {
		t.Fatalf("expected stopped slot restored to STOPPED, got state=%v inst=%v", afterStopped.GetState(), afterInst)
	}
	if afterStopped.GetParams()[fake.ParamMaxSeqs] != "4" {
		t.Fatalf("expected original %s=4 restored, got %v", fake.ParamMaxSeqs, afterStopped.GetParams())
	}
}

// NEB-23: Statistical reliability warnings (insufficient reps, high CV, first-rep outlier)
// and Welch's t-test / overlapping distribution checks.
func TestWave6StatisticalReliabilityWarningsAndSignificance(t *testing.T) {
	// Welch's t-test exact p-value verification: df=2, t=4.30265 -> p ~= 0.05.
	if p := studentTTwoSidedPValue(4.30265, 2.0); !almostEqual(p, 0.05, 1e-4) {
		t.Fatalf("studentTTwoSidedPValue(4.30265, 2) = %v, want ~0.05", p)
	}
	if p := studentTTwoSidedPValue(0, 10); !almostEqual(p, 1.0, 1e-9) {
		t.Fatalf("studentTTwoSidedPValue(0, 10) = %v, want 1.0", p)
	}

	// 1. Single repetition -> critical insufficient_repetitions.
	t1 := &v1.BenchmarkTrial{
		Name:                  "one-rep",
		DecodeTokensPerSecond: 100,
		SamplesTps:            []float64{100},
		DecodeStats:           computeSampleStats([]float64{100}),
	}
	w1 := evaluateTrialReliability(t1)
	if len(w1) != 1 || w1[0].GetCode() != reliabilityCodeInsufficientReps || w1[0].GetSeverity() != severityCritical {
		t.Fatalf("1-rep warnings = %+v", w1)
	}

	// 2. Two repetitions -> warning insufficient_repetitions.
	t2 := &v1.BenchmarkTrial{
		Name:                  "two-rep",
		DecodeTokensPerSecond: 100,
		SamplesTps:            []float64{100, 101},
		DecodeStats:           computeSampleStats([]float64{100, 101}),
	}
	w2 := evaluateTrialReliability(t2)
	if len(w2) != 1 || w2[0].GetCode() != reliabilityCodeInsufficientReps || w2[0].GetSeverity() != severityWarning {
		t.Fatalf("2-rep warnings = %+v", w2)
	}

	// 3. High CV (critical >= 15%) + first-rep outlier detection.
	outlierSamples := []float64{50, 100, 101, 100, 99}
	tOutlier := &v1.BenchmarkTrial{
		Name:                  "cold-start",
		DecodeTokensPerSecond: 90,
		SamplesTps:            outlierSamples,
		DecodeStats:           computeSampleStats(outlierSamples),
	}
	wOut := evaluateTrialReliability(tOutlier)
	hasCode := func(warns []*v1.BenchmarkReliabilityWarning, code, sev string) bool {
		for _, w := range warns {
			if w.GetCode() == code && (sev == "" || w.GetSeverity() == sev) {
				return true
			}
		}
		return false
	}
	if !hasCode(wOut, reliabilityCodeFirstRepOutlier, severityWarning) {
		t.Fatalf("expected first_rep_outlier warning, got %+v", wOut)
	}
	if !hasCode(wOut, reliabilityCodeHighCV, severityCritical) {
		t.Fatalf("expected critical high_cv warning, got %+v", wOut)
	}

	// 4. Clean low-variance 5-rep trial -> zero warnings.
	cleanSamples := []float64{100.0, 100.5, 99.8, 100.2, 99.9}
	tClean := &v1.BenchmarkTrial{
		Name:                  "clean",
		DecodeTokensPerSecond: 100.08,
		SamplesTps:            cleanSamples,
		DecodeStats:           computeSampleStats(cleanSamples),
	}
	if wc := evaluateTrialReliability(tClean); len(wc) != 0 {
		t.Fatalf("expected zero reliability warnings on clean trial, got %+v", wc)
	}

	// 5. Diff significance: well-separated vs overlapping vs insufficient reps.
	baseSep := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 100, SamplesTps: []float64{99, 100, 101, 100, 100}}
	candSep := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 120, SamplesTps: []float64{119, 120, 121, 120, 120}}
	sig, ov, pVal, dw := evaluateDiffReliability(baseSep, candSep)
	if !sig || ov || pVal >= 0.001 || len(dw) != 0 {
		t.Fatalf("separated diff = sig:%v ov:%v p:%v warns:%+v", sig, ov, pVal, dw)
	}

	baseNoisy := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 102.5, SamplesTps: []float64{95, 100, 105, 110}}
	candNoisy := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 107.5, SamplesTps: []float64{100, 105, 110, 115}}
	sig, ov, pVal, dw = evaluateDiffReliability(baseNoisy, candNoisy)
	if sig || !ov || pVal < 0.05 || !hasCode(dw, reliabilityCodeOverlap, severityWarning) {
		t.Fatalf("overlapping diff = sig:%v ov:%v p:%v warns:%+v", sig, ov, pVal, dw)
	}

	// Aggregate-only fallback (no raw samples).
	baseAgg := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 100, DecodeStats: statsFromAggregate(100, 1.0, 5)}
	candAgg := &v1.BenchmarkTrial{Name: "tg128", DecodeTokensPerSecond: 115, DecodeStats: statsFromAggregate(115, 1.0, 5)}
	sig, ov, pVal, _ = evaluateDiffReliability(baseAgg, candAgg)
	if !sig || ov || pVal >= 0.01 {
		t.Fatalf("aggregate separated diff = sig:%v ov:%v p:%v", sig, ov, pVal)
	}
}

// NEB-05: Normalized A/B comparison across incompatible sweeps, aliases, filters, and dimensions.
func TestWave6NormalizedABCompareAndIncompatibilities(t *testing.T) {
	// 1. Core NEB-05 scenario: 2-point sweep (ubatch 512 & 1024) vs 1-point run (ubatch 512).
	sweep2 := &v1.BenchmarkRun{
		Id:     "sweep2",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Repo:   "org/model",
		Group:  "Q4_K_M",
		Params: map[string]string{"n_ubatch": "512,1024", "load_mode": "mmap"},
		Summary: &v1.BenchmarkSummary{
			DecodeTokensPerSecond: 150, // polluted average of 100 and 200
		},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128/n_ubatch=512",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 100,
				SamplesTps:            []float64{99, 100, 101, 100, 100},
				PointParams:           map[string]string{"n_ubatch": "512", "n_threads": "16", "type_k": "q8_0"},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 10 << 30, GpuPowerActiveAvgWatts: 250},
			},
			{
				Name:                  "tg128/n_ubatch=1024",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 200,
				SamplesTps:            []float64{199, 200, 201, 200, 200},
				PointParams:           map[string]string{"n_ubatch": "1024", "n_threads": "16", "type_k": "q8_0"},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 14 << 30, GpuPowerActiveAvgWatts: 300},
			},
		},
	}
	single1 := &v1.BenchmarkRun{
		Id:     "single1",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Repo:   "org/model",
		Group:  "Q4_K_M",
		Params: map[string]string{"ubatch": "512", "threads": "16", "cache_type_k": "q8_0", "load_mode": "none"},
		Summary: &v1.BenchmarkSummary{
			DecodeTokensPerSecond: 120,
		},
		Trials: []*v1.BenchmarkTrial{
			{
				Name:                  "tg128",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 120,
				SamplesTps:            []float64{119, 120, 121, 120, 120},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 11 << 30, GpuPowerActiveAvgWatts: 240},
			},
		},
	}

	cmp := CompareRuns(sweep2, single1)
	if !cmp.GetComparable() || cmp.GetInconclusive() {
		t.Fatalf("expected comparable=true inconclusive=false, got comparable=%v inconclusive=%v", cmp.GetComparable(), cmp.GetInconclusive())
	}
	if cmp.GetMatchedTrialCount() != 1 || !slices.Equal(cmp.GetMatchedDimensions(), []string{"ubatch"}) {
		t.Fatalf("matched=%d dims=%v, want 1 / [ubatch]", cmp.GetMatchedTrialCount(), cmp.GetMatchedDimensions())
	}
	// Must compute 120/100 = 1.20x strictly from matched ubatch=512 (NOT 120/150 = 0.80x!).
	if !almostEqual(cmp.GetDecodeSpeedup(), 1.20, 1e-6) {
		t.Fatalf("decode_speedup = %v, want 1.20", cmp.GetDecodeSpeedup())
	}
	// VRAM delta must come from matched ubatch=512 (11 GiB - 10 GiB = +1 GiB), NOT polluted by 14 GiB ubatch=1024!
	if cmp.GetDeviceVramDeltaBytes() != (1 << 30) {
		t.Fatalf("device_vram_delta_bytes = %d, want %d", cmp.GetDeviceVramDeltaBytes(), int64(1<<30))
	}
	if !slices.Equal(cmp.GetUnmatchedBaselineTrials(), []string{"tg128/n_ubatch=1024"}) {
		t.Fatalf("unmatched_baseline_trials = %v", cmp.GetUnmatchedBaselineTrials())
	}
	if !cmp.GetTrials()[0].GetStatisticallySignificant() || cmp.GetTrials()[0].GetMatchedParams()["ubatch"] != "512" {
		t.Fatalf("unexpected trial diff: %+v", cmp.GetTrials()[0])
	}

	// 2. Single-value A/B run-wide parameter difference (load_mode=mmap vs none) matches cleanly without blocking.
	ab1 := &v1.BenchmarkRun{
		Id:     "ab1",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Params: map[string]string{"load_mode": "mmap", "flash_attn": "on"},
		Trials: []*v1.BenchmarkTrial{
			{Name: "pp512", PromptTokens: 512, PromptTokensPerSecond: 1000, SamplesTps: []float64{995, 1000, 1005}},
			{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 50, SamplesTps: []float64{49.8, 50.0, 50.2}},
		},
	}
	ab2 := &v1.BenchmarkRun{
		Id:     "ab2",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Params: map[string]string{"load_mode": "none", "flash_attn": "1"},
		Trials: []*v1.BenchmarkTrial{
			{Name: "pp512", PromptTokens: 512, PromptTokensPerSecond: 1100, SamplesTps: []float64{1095, 1100, 1105}},
			{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 60, SamplesTps: []float64{59.8, 60.0, 60.2}},
		},
	}
	abCmp := CompareRuns(ab1, ab2)
	if !abCmp.GetComparable() || abCmp.GetMatchedTrialCount() != 2 || !almostEqual(abCmp.GetDecodeSpeedup(), 1.2, 1e-6) || !almostEqual(abCmp.GetPromptSpeedup(), 1.1, 1e-6) {
		t.Fatalf("unexpected A/B comparison: %+v", abCmp)
	}

	// 3. Explicit match_dimensions=["load_mode"] refuses to match mmap against none!
	strictCmp := CompareRunsWithOptions(ab1, ab2, CompareOptions{MatchDimensions: []string{"load_mode"}})
	if strictCmp.GetComparable() || strictCmp.GetMatchedTrialCount() != 0 || strictCmp.GetDecodeSpeedup() != 0 {
		t.Fatalf("expected non-comparable under match_dimensions=[load_mode], got %+v", strictCmp)
	}

	// 4. BaselineFilter selects a single slice cleanly with zero unmatched baseline trials.
	filteredCmp := CompareRunsWithOptions(sweep2, single1, CompareOptions{
		BaselineFilter: map[string]string{"n_ubatch": "512"},
	})
	if !filteredCmp.GetComparable() || filteredCmp.GetMatchedTrialCount() != 1 || len(filteredCmp.GetUnmatchedBaselineTrials()) != 0 {
		t.Fatalf("filtered comparison unexpected: %+v", filteredCmp)
	}

	// 5. IgnoreParams ignores varying ubatch dimension.
	ignoredCmp := CompareRunsWithOptions(sweep2, single1, CompareOptions{
		IgnoreParams: []string{"n_ubatch"},
	})
	if !ignoredCmp.GetComparable() || len(ignoredCmp.GetMatchedDimensions()) != 0 || ignoredCmp.GetMatchedTrialCount() != 1 {
		t.Fatalf("ignored comparison unexpected: %+v", ignoredCmp)
	}

	// 6. Kind mismatch (ONLINE vs OFFLINE) -> comparable=false, zero fabricated speedups.
	onlineRun := &v1.BenchmarkRun{
		Id:     "on1",
		Kind:   v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
		Trials: []*v1.BenchmarkTrial{{Name: "tg128", DecodeTokensPerSecond: 80}},
	}
	mismatchCmp := CompareRuns(onlineRun, single1)
	if mismatchCmp.GetComparable() || !mismatchCmp.GetInconclusive() || mismatchCmp.GetDecodeSpeedup() != 0 || len(mismatchCmp.GetCompatibilityWarnings()) == 0 {
		t.Fatalf("expected incompatible kind comparison, got %+v", mismatchCmp)
	}
}

// NEB-26: Best-configuration ranking across objectives, constraints, grouping, and tie-breaking.
func TestWave6ConstrainedConfigRanking(t *testing.T) {
	run := &v1.BenchmarkRun{
		Id:   "sweep-rank",
		Name: "moe-grid",
		Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		Trials: []*v1.BenchmarkTrial{
			// Config A: ubatch=256 — high decode (90), moderate prefill (900), great headroom (6 GiB), low CV, reliable, affinity achieved, low energy.
			{
				Name:                  "pp512/n_ubatch=256",
				PromptTokens:          512,
				PromptTokensPerSecond: 900,
				TtftMs:                560,
				ContextCapacity:       8192,
				VramHeadroomBytes:     6 << 30,
				PointParams:           map[string]string{"n_ubatch": "256"},
				PromptStats:           computeSampleStats([]float64{895, 900, 905}),
				AffinityReport:        &v1.AffinityReport{Achieved: true},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 18 << 30},
			},
			{
				Name:                  "tg128/n_ubatch=256",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 90,
				EnergyJoulesPerToken:  2.0,
				ContextCapacity:       8192,
				VramHeadroomBytes:     6 << 30,
				PointParams:           map[string]string{"n_ubatch": "256"},
				DecodeStats:           computeSampleStats([]float64{89.5, 90.0, 90.5}),
				AffinityReport:        &v1.AffinityReport{Achieved: true},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 18 << 30},
			},
			// Config B: ubatch=512 — highest decode (100), highest prefill (1500), lowest TTFT (340), higher energy (3.0), smaller headroom (3 GiB).
			{
				Name:                  "pp512/n_ubatch=512",
				PromptTokens:          512,
				PromptTokensPerSecond: 1500,
				TtftMs:                340,
				ContextCapacity:       8192,
				VramHeadroomBytes:     3 << 30,
				PointParams:           map[string]string{"n_ubatch": "512"},
				PromptStats:           computeSampleStats([]float64{1490, 1500, 1510}),
				AffinityReport:        &v1.AffinityReport{Achieved: true},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 21 << 30},
			},
			{
				Name:                  "tg128/n_ubatch=512",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 100,
				EnergyJoulesPerToken:  3.0,
				ContextCapacity:       8192,
				VramHeadroomBytes:     3 << 30,
				PointParams:           map[string]string{"n_ubatch": "512"},
				DecodeStats:           computeSampleStats([]float64{99, 100, 101}),
				AffinityReport:        &v1.AffinityReport{Achieved: true},
				Hardware:              &v1.BenchmarkHardwareSummary{GpuVramPeakBytes: 21 << 30},
			},
			// Config C: ubatch=1024 — noisy (CV > 10%), affinity degraded, small context (2048), tiny headroom (512 MiB), high decode (120).
			{
				Name:                  "tg128/n_ubatch=1024",
				CompletionTokens:      128,
				DecodeTokensPerSecond: 120,
				PromptTokensPerSecond: 600,
				TtftMs:                800,
				EnergyJoulesPerToken:  4.0,
				ContextCapacity:       2048,
				VramHeadroomBytes:     512 << 20,
				PointParams:           map[string]string{"n_ubatch": "1024"},
				DecodeStats:           computeSampleStats([]float64{90, 120, 150}),
				SamplesTps:            []float64{90, 120, 150},
				AffinityReport:        &v1.AffinityReport{Achieved: false},
			},
		},
	}

	// 1. Constrained decode ranking rejects C on all violated constraints and ranks B #1, A #2.
	resp, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
		Objective: v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS,
		Constraints: &v1.BenchmarkRankConstraints{
			MinContextCapacity:      4096,
			MinVramHeadroomBytes:    2 << 30,
			MaxCv:                   0.05,
			MinPrefillTps:           800,
			MinDecodeTps:            80,
			MaxTtftMs:               600,
			RequireAffinityAchieved: true,
			ExcludeUnreliable:       true,
		},
		IncludeRejected: true,
	})
	if err != nil {
		t.Fatalf("RankRuns decode: %v", err)
	}
	if resp.GetTotalEvaluated() != 3 || len(resp.GetRanked()) != 2 || len(resp.GetRejected()) != 1 {
		t.Fatalf("evaluated=%d ranked=%d rejected=%d, want 3/2/1", resp.GetTotalEvaluated(), len(resp.GetRanked()), len(resp.GetRejected()))
	}
	if resp.GetRanked()[0].GetConfigKey() != "ubatch=512" || resp.GetRanked()[0].GetRank() != 1 || resp.GetRanked()[1].GetConfigKey() != "ubatch=256" || resp.GetRanked()[1].GetRank() != 2 {
		t.Fatalf("unexpected decode rank order: %+v", resp.GetRanked())
	}
	rej := resp.GetRejected()[0]
	if rej.GetConfigKey() != "ubatch=1024" || len(rej.GetViolations()) < 6 {
		t.Fatalf("expected rich violations on rejected ubatch=1024, got %+v", rej)
	}

	// 2. Energy-per-token objective ranks A (2.0 J/tok) above B (3.0 J/tok).
	engResp, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
		Objective:   v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN,
		Constraints: &v1.BenchmarkRankConstraints{ExcludeUnreliable: true},
	})
	if err != nil {
		t.Fatalf("RankRuns energy: %v", err)
	}
	if len(engResp.GetRanked()) != 2 || engResp.GetRanked()[0].GetConfigKey() != "ubatch=256" {
		t.Fatalf("energy ranking = %+v", engResp.GetRanked())
	}

	// 3. TTFT objective ranks B (340 ms) above A (560 ms).
	ttftResp, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
		Objective:   v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS,
		Constraints: &v1.BenchmarkRankConstraints{ExcludeUnreliable: true},
	})
	if err != nil || len(ttftResp.GetRanked()) != 2 || ttftResp.GetRanked()[0].GetConfigKey() != "ubatch=512" {
		t.Fatalf("ttft ranking = %+v err=%v", ttftResp, err)
	}

	// 4. Prefill objective ranks B (1500) above A (900) with limit=1.
	preResp, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
		Objective:   v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS,
		Constraints: &v1.BenchmarkRankConstraints{ExcludeUnreliable: true},
		Limit:       1,
	})
	if err != nil || len(preResp.GetRanked()) != 1 || preResp.GetRanked()[0].GetConfigKey() != "ubatch=512" {
		t.Fatalf("prefill ranking = %+v err=%v", preResp, err)
	}

	// 5. Weighted objective favoring energy heavily ranks A (#1) over B (#2), with normalized [0,1] scores.
	wResp, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
		Objective:   v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED,
		Constraints: &v1.BenchmarkRankConstraints{ExcludeUnreliable: true},
		Weights:     &v1.BenchmarkRankWeights{DecodeTps: 0.2, EnergyPerToken: 0.8},
	})
	if err != nil || len(wResp.GetRanked()) != 2 || wResp.GetRanked()[0].GetConfigKey() != "ubatch=256" {
		t.Fatalf("weighted ranking = %+v err=%v", wResp, err)
	}
	if !almostEqual(wResp.GetRanked()[0].GetScore(), 0.8, 1e-6) || !almostEqual(wResp.GetRanked()[1].GetScore(), 0.2, 1e-6) {
		t.Fatalf("weighted scores = %v, %v, want 0.8, 0.2", wResp.GetRanked()[0].GetScore(), wResp.GetRanked()[1].GetScore())
	}
}

// NEB-28: Reproducible benchmark bundle export in JSON and deterministic ZIP formats with secret redaction.
func TestWave6ExportBundleJSONAndZIP(t *testing.T) {
	ctx := context.Background()
	database := openTestDB(t)

	const (
		secretHF   = "hf_ExportBundleSecretToken12345"
		secretAuth = "sk-export-auth-secret-987654321"
	)

	now := time.Date(2026, 8, 1, 15, 0, 0, 0, time.UTC)
	baseRun := &v1.BenchmarkRun{
		Id:         "bench-export-base",
		Name:       "export-base",
		Kind:       v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:      v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Repo:       "org/model",
		Group:      "Q4_K_M",
		RuntimeId:  "llamacpp",
		InstallId:  "inst-1",
		Params:     map[string]string{"n_ubatch": "512", "env.HF_TOKEN": secretHF},
		Offline:    &v1.OfflineSweepSpec{ExtraArgs: "--api-key " + secretAuth},
		Summary:    &v1.BenchmarkSummary{DecodeTokensPerSecond: 100, TrialsTotal: 1, TrialsSucceeded: 1},
		Trials:     []*v1.BenchmarkTrial{{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 100, SamplesTps: []float64{99, 100, 101}}},
		Provenance: &v1.BenchmarkProvenance{ExecutablePath: "/usr/bin/llama-bench", Command: []string{"llama-bench", "--api-key", secretAuth}, EnvOverrides: map[string]string{"HF_TOKEN": secretHF}, GpuNames: []string{"RTX 5090"}, CpuModel: "EPYC"},
		Hardware: &v1.BenchmarkHardwareSummary{
			GpuSampled: true,
			PhaseSpans: []*v1.BenchmarkPhaseSpan{{Phase: v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, StartOffsetMs: 0, EndOffsetMs: 1000}},
		},
		RawProfileJson: `{"api_key":"` + secretAuth + `","ok":true}`,
		CreatedAt:      timestamppb.New(now),
		FinishedAt:     timestamppb.New(now.Add(2 * time.Second)),
	}
	candRun := &v1.BenchmarkRun{
		Id:        "bench-export-cand",
		Name:      "export-cand",
		Kind:      v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
		State:     v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
		Repo:      "org/model",
		Group:     "Q4_K_M",
		RuntimeId: "llamacpp",
		InstallId: "inst-2",
		Params:    map[string]string{"n_ubatch": "512", "env.HF_TOKEN": secretHF},
		Summary:   &v1.BenchmarkSummary{DecodeTokensPerSecond: 120, TrialsTotal: 1, TrialsSucceeded: 1},
		Trials:    []*v1.BenchmarkTrial{{Name: "tg128", CompletionTokens: 128, DecodeTokensPerSecond: 120, SamplesTps: []float64{119, 120, 121}}},
		CreatedAt: timestamppb.New(now.Add(time.Minute)),
	}
	if err := database.PutBenchmark(ctx, baseRun); err != nil {
		t.Fatal(err)
	}
	if err := database.PutBenchmark(ctx, candRun); err != nil {
		t.Fatal(err)
	}
	if err := database.PutBenchmarkTelemetry(ctx, baseRun.GetId(), []*v1.BenchmarkTelemetrySample{{
		TimestampMs: now.UnixMilli(),
		OffsetMs:    100,
		Phase:       v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE,
		TrialName:   "tg128",
		Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "GPU-0", GpuUtilPct: 92, VramUsedBytes: 12 << 30, PowerWatts: 280}},
		Cpu:         &v1.CpuTelemetrySample{UtilPct: 35, LocalMemoryRatio: 0.99},
	}}); err != nil {
		t.Fatal(err)
	}

	mgr := &Manager{DB: database, Log: discardLogger()}

	// 1. JSON bundle with telemetry + comparison.
	jsonResp, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{
		Id:            baseRun.GetId(),
		CompareWithId: candRun.GetId(),
		Format:        v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON,
	})
	if err != nil {
		t.Fatalf("Export JSON: %v", err)
	}
	if jsonResp.GetContentType() != "application/json" || !strings.HasSuffix(jsonResp.GetFilename(), ".json") {
		t.Fatalf("unexpected JSON metadata: %s / %s", jsonResp.GetFilename(), jsonResp.GetContentType())
	}
	wantSum := sha256.Sum256(jsonResp.GetData())
	if jsonResp.GetSha256() != hex.EncodeToString(wantSum[:]) || jsonResp.GetSizeBytes() != uint64(len(jsonResp.GetData())) {
		t.Fatalf("SHA-256/size mismatch: sha=%s size=%d", jsonResp.GetSha256(), jsonResp.GetSizeBytes())
	}
	bodyStr := string(jsonResp.GetData())
	for _, secret := range []string{secretHF, secretAuth} {
		if strings.Contains(bodyStr, secret) {
			t.Fatalf("JSON export leaked secret %q", secret)
		}
	}
	var parsed map[string]any
	if err := json.Unmarshal(jsonResp.GetData(), &parsed); err != nil {
		t.Fatalf("invalid JSON bundle: %v", err)
	}
	if parsed["schema_version"] != bundleSchemaVersion {
		t.Fatalf("schema_version = %v, want %s", parsed["schema_version"], bundleSchemaVersion)
	}
	for _, key := range []string{"benchmark", "hardware_inventory", "telemetry", "comparison"} {
		if _, ok := parsed[key]; !ok {
			t.Fatalf("JSON bundle missing %q", key)
		}
	}

	// 2. ZIP bundle with telemetry + comparison.
	zipResp, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{
		Id:            baseRun.GetId(),
		CompareWithId: candRun.GetId(),
		Format:        v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP,
	})
	if err != nil {
		t.Fatalf("Export ZIP: %v", err)
	}
	if zipResp.GetContentType() != "application/zip" || !strings.HasSuffix(zipResp.GetFilename(), ".zip") {
		t.Fatalf("unexpected ZIP metadata: %s / %s", zipResp.GetFilename(), zipResp.GetContentType())
	}
	wantZipSum := sha256.Sum256(zipResp.GetData())
	if zipResp.GetSha256() != hex.EncodeToString(wantZipSum[:]) {
		t.Fatalf("ZIP SHA-256 mismatch")
	}

	zr, err := zip.NewReader(bytes.NewReader(zipResp.GetData()), int64(len(zipResp.GetData())))
	if err != nil {
		t.Fatalf("open ZIP: %v", err)
	}
	var names []string
	contents := map[string][]byte{}
	for _, f := range zr.File {
		names = append(names, f.Name)
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		contents[f.Name] = raw
		for _, secret := range []string{secretHF, secretAuth} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Fatalf("ZIP entry %s leaked secret %q", f.Name, secret)
			}
		}
	}
	wantNames := []string{"manifest.json", "benchmark.json", "hardware_inventory.json", "telemetry.json", "telemetry.csv", "comparison.json"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("ZIP entries = %v, want %v", names, wantNames)
	}
	var manifest exportManifest
	if err := json.Unmarshal(contents["manifest.json"], &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if manifest.SchemaVersion != bundleSchemaVersion || len(manifest.Files) != 5 {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	for _, mf := range manifest.Files {
		sum := sha256.Sum256(contents[mf.Name])
		if mf.SHA256 != hex.EncodeToString(sum[:]) || mf.SizeBytes != uint64(len(contents[mf.Name])) {
			t.Fatalf("manifest entry %s mismatch: %+v", mf.Name, mf)
		}
	}
	if !strings.Contains(string(contents["telemetry.csv"]), "timestamp_ms") || !strings.Contains(string(contents["telemetry.csv"]), "GPU-0") {
		t.Fatalf("unexpected telemetry.csv:\n%s", string(contents["telemetry.csv"]))
	}

	// 3. ZIP bundle with include_telemetry=false omits telemetry files.
	zipNoTel, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{
		Id:               baseRun.GetId(),
		Format:           v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP,
		IncludeTelemetry: boolPtr(false),
	})
	if err != nil {
		t.Fatalf("Export ZIP no telemetry: %v", err)
	}
	zr2, err := zip.NewReader(bytes.NewReader(zipNoTel.GetData()), int64(len(zipNoTel.GetData())))
	if err != nil {
		t.Fatal(err)
	}
	var names2 []string
	for _, f := range zr2.File {
		names2 = append(names2, f.Name)
	}
	if !slices.Equal(names2, []string{"manifest.json", "benchmark.json", "hardware_inventory.json"}) {
		t.Fatalf("ZIP (no telemetry) entries = %v", names2)
	}
}

type panicRoundTripper struct{}

func (panicRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	panic("simulated transport panic")
}

// Regression tests for Wave 6 review findings (BLOCKER 1, MAJOR 2/3/6/9, MINOR 10/11/12/13/14).
func TestWave6ReviewRegressions(t *testing.T) {
	ctx := context.Background()
	newMgr := func(h *onlineHarness, srv *httptest.Server) *Manager {
		return &Manager{
			DB:         h.db,
			Slots:      h.slots,
			Instances:  h.instances,
			Installs:   h.installs,
			Store:      h.blobs,
			Host:       h.prober,
			Tasks:      h.tasks,
			Events:     h.events,
			Gateway:    &fakeGateway{srv: srv},
			HTTPClient: srv.Client(),
			Log:        discardLogger(),
		}
	}

	// Finding 1A: Failed initial m.save() aborts task before execFn/restoreSlot and releases sweep lock.
	t.Run("initial_save_failure_aborts_cleanly", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		h := newOnlineHarness(t, ctx, srv)
		mgr := newMgr(h, srv)
		origSlot, origInst, err := h.slots.Get(h.slot.GetId())
		if err != nil {
			t.Fatal(err)
		}
		origInstID := origInst.GetId()
		origParams := origSlot.GetParams()

		// Close DB so initial m.save() in Manager.Run fails deterministically.
		_ = h.db.Close()

		_, _, err = mgr.Run(ctx, &v1.RunBenchmarkRequest{
			Name: "save-fail-sweep",
			Online: &v1.OnlineBenchmarkSpec{
				Target: h.slot.GetName(),
				Direct: true,
				Cases:  []*v1.BenchmarkPromptCase{{Name: "short", Prompt: "hi", Repeats: 1}},
				Candidates: []*v1.OnlineSweepCandidate{
					{Name: "c1", Params: map[string]string{fake.ParamMaxSeqs: "4"}},
				},
			},
		})
		if err == nil {
			t.Fatal("expected Manager.Run to fail when DB is closed")
		}
		// Give the aborted task goroutine time to exit and confirm the slot was never mutated or restarted.
		time.Sleep(50 * time.Millisecond)
		afterSlot, afterInst, err := h.slots.Get(h.slot.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if afterInst.GetId() != origInstID {
			t.Fatalf("slot instance changed after failed initial save: %s -> %s", origInstID, afterInst.GetId())
		}
		if afterSlot.GetParams()[fake.ParamMaxSeqs] != origParams[fake.ParamMaxSeqs] {
			t.Fatalf("slot params mutated after failed initial save: %v", afterSlot.GetParams())
		}
		if err := mgr.acquireSlotSweep(h.slot.GetId(), "check-unlocked"); err != nil {
			t.Fatalf("slot sweep lock remained held after failed initial save: %v", err)
		}
		mgr.releaseSlotSweep(h.slot.GetId(), "check-unlocked")
	})

	// Finding 1B: Panic inside execFn restores slot, marks DB benchmark FAILED, and releases sweep lock.
	t.Run("panic_in_exec_restores_slot_and_marks_failed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		h := newOnlineHarness(t, ctx, srv)
		mgr := newMgr(h, srv)
		mgr.HTTPClient = &http.Client{Transport: panicRoundTripper{}}

		started, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
			Name: "panic-sweep",
			Online: &v1.OnlineBenchmarkSpec{
				Target: h.slot.GetName(),
				Direct: true,
				Cases:  []*v1.BenchmarkPromptCase{{Name: "short", Prompt: "hi", Repeats: 1}},
				Candidates: []*v1.OnlineSweepCandidate{
					{Name: "c1", Params: map[string]string{fake.ParamMaxSeqs: "8"}},
				},
			},
		})
		if err != nil {
			t.Fatalf("Run panic-sweep: %v", err)
		}
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		defer wcancel()
		if _, err := h.tasks.Wait(wctx, task.GetId()); err != nil {
			t.Fatalf("wait panic task: %v", err)
		}

		finalRun, err := mgr.Get(ctx, started.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if finalRun.GetState() != v1.BenchmarkState_BENCHMARK_STATE_FAILED {
			t.Fatalf("panicked run state = %v, want FAILED", finalRun.GetState())
		}
		if !strings.Contains(finalRun.GetError(), "benchmark panicked: simulated transport panic") {
			t.Fatalf("panicked run error = %q, want panic detail", finalRun.GetError())
		}
		// Original slot must be restored back to non-candidate params and unlocked.
		restoredSlot, restoredInst, err := h.slots.Get(h.slot.GetId())
		if err != nil {
			t.Fatal(err)
		}
		if restoredSlot.GetParams()[fake.ParamMaxSeqs] == "8" {
			t.Fatalf("slot still holds candidate param after panic: %v", restoredSlot.GetParams())
		}
		if restoredInst == nil || restoredInst.GetState() != v1.InstanceState_INSTANCE_STATE_READY {
			t.Fatalf("slot not restored to READY after panic: %+v", restoredInst)
		}
		if err := mgr.acquireSlotSweep(h.slot.GetId(), "after-panic"); err != nil {
			t.Fatalf("slot sweep lock remained held after panic: %v", err)
		}
		mgr.releaseSlotSweep(h.slot.GetId(), "after-panic")
	})

	// Finding 2: retryOnSlotBusy retries transient ErrSlot and exits immediately on ctx cancellation.
	t.Run("retry_on_slot_busy_and_cancel", func(t *testing.T) {
		var attempts atomic.Int32
		err := retryOnSlotBusy(ctx, time.Second, 5*time.Millisecond, 20*time.Millisecond, func() error {
			if attempts.Add(1) < 3 {
				return fmt.Errorf("%w: slot is swapping", slots.ErrSlot)
			}
			return nil
		})
		if err != nil || attempts.Load() != 3 {
			t.Fatalf("retryOnSlotBusy succeeded = %v attempts=%d, want nil/3", err, attempts.Load())
		}

		cctx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
		defer cancel()
		start := time.Now()
		err = retryOnSlotBusy(cctx, 5*time.Second, 5*time.Millisecond, 50*time.Millisecond, func() error {
			return fmt.Errorf("%w: still swapping", slots.ErrSlot)
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("retryOnSlotBusy cancel err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("retryOnSlotBusy did not exit promptly on cancel: %v", elapsed)
		}
	})

	// Finding 3: Online sweep compares cleanly against single online run and differently named sweep.
	t.Run("online_sweep_compare_single_and_renamed", func(t *testing.T) {
		sweepA := &v1.BenchmarkRun{
			Id:        "on-sweep-a",
			Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
			InstallId: "inst-1",
			Trials: []*v1.BenchmarkTrial{
				{
					Name:                  "cand-a/short",
					DecodeTokensPerSecond: 50,
					SamplesTps:            []float64{49.5, 50.0, 50.5},
					PointParams:           map[string]string{"candidate": "cand-a", "max_seqs": "1"},
				},
				{
					Name:                  "cand-b/short",
					DecodeTokensPerSecond: 80,
					SamplesTps:            []float64{79.5, 80.0, 80.5},
					PointParams:           map[string]string{"candidate": "cand-b", "max_seqs": "2"},
				},
			},
		}
		singleRun := &v1.BenchmarkRun{
			Id:        "on-single",
			Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
			InstallId: "inst-1",
			Params:    map[string]string{"max_seqs": "1"},
			Trials: []*v1.BenchmarkTrial{
				{
					Name:                  "short",
					DecodeTokensPerSecond: 60,
					SamplesTps:            []float64{59.5, 60.0, 60.5},
				},
			},
		}
		cmpSingle := CompareRuns(sweepA, singleRun)
		if !cmpSingle.GetComparable() || cmpSingle.GetMatchedTrialCount() != 1 ||
			!slices.Equal(cmpSingle.GetMatchedDimensions(), []string{"max_seqs"}) ||
			!almostEqual(cmpSingle.GetDecodeSpeedup(), 1.2, 1e-6) ||
			!slices.Equal(cmpSingle.GetUnmatchedBaselineTrials(), []string{"cand-b/short"}) {
			t.Fatalf("online sweep vs single unexpected: %+v", cmpSingle)
		}

		renamedSweep := &v1.BenchmarkRun{
			Id:        "on-sweep-renamed",
			Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
			InstallId: "inst-1",
			Trials: []*v1.BenchmarkTrial{
				{
					Name:                  "alpha/short",
					DecodeTokensPerSecond: 60,
					SamplesTps:            []float64{59.5, 60.0, 60.5},
					PointParams:           map[string]string{"candidate": "alpha", "max_seqs": "1"},
				},
				{
					Name:                  "beta/short",
					DecodeTokensPerSecond: 96,
					SamplesTps:            []float64{95.5, 96.0, 96.5},
					PointParams:           map[string]string{"candidate": "beta", "max_seqs": "2"},
				},
			},
		}
		cmpRenamed := CompareRuns(sweepA, renamedSweep)
		if !cmpRenamed.GetComparable() || cmpRenamed.GetMatchedTrialCount() != 2 ||
			!almostEqual(cmpRenamed.GetDecodeSpeedup(), 1.2, 1e-6) ||
			len(cmpRenamed.GetUnmatchedBaselineTrials()) != 0 {
			t.Fatalf("online sweep vs renamed sweep unexpected: %+v", cmpRenamed)
		}

		// Install-sweeping online sweep matches single run via run.InstallId.
		instSweep := &v1.BenchmarkRun{
			Id:        "on-inst-sweep",
			Kind:      v1.BenchmarkKind_BENCHMARK_KIND_ONLINE,
			InstallId: "inst-1",
			Trials: []*v1.BenchmarkTrial{
				{
					Name:                  "old/short",
					DecodeTokensPerSecond: 50,
					SamplesTps:            []float64{49.5, 50.0, 50.5},
					PointParams:           map[string]string{"candidate": "old", "install_id": "inst-1"},
				},
				{
					Name:                  "new/short",
					DecodeTokensPerSecond: 75,
					SamplesTps:            []float64{74.5, 75.0, 75.5},
					PointParams:           map[string]string{"candidate": "new", "install_id": "inst-2"},
				},
			},
		}
		cmpInst := CompareRuns(instSweep, singleRun)
		if !cmpInst.GetComparable() || cmpInst.GetMatchedTrialCount() != 1 ||
			!slices.Equal(cmpInst.GetMatchedDimensions(), []string{"install_id"}) {
			t.Fatalf("install sweep vs single unexpected: %+v", cmpInst)
		}
	})

	// Findings 6 & 13: Welch's t-test extreme scale / NaN guards + multi-metric online significance.
	t.Run("welch_extreme_scales_and_multimetric_significance", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			m1   float64
			s1   float64
			m2   float64
			s2   float64
		}{
			{"tiny_1e-100", 1e-98, 1e-100, 2e-98, 1e-100},
			{"tiny_1e-200", 1e-198, 1e-200, 2e-198, 1e-200},
			{"huge_1e100", 1e102, 1e100, 2e102, 1e100},
			{"huge_1e200", 1e202, 1e200, 2e202, 1e200},
		} {
			p := welchTwoSidedPValue(tc.m1, tc.s1, 5, tc.m2, tc.s2, 5)
			if math.IsNaN(p) || p <= 0 || p >= 0.01 {
				t.Fatalf("%s: p = %v, want finite in (0, 0.01)", tc.name, p)
			}
		}
		if p := welchTwoSidedPValue(math.NaN(), 1, 5, 2, 1, 5); p != 1.0 {
			t.Fatalf("NaN mean p = %v, want 1.0", p)
		}
		if p := welchTwoSidedPValue(1, -0.5, 5, 2, 0.5, 5); p != 1.0 {
			t.Fatalf("negative stddev p = %v, want 1.0", p)
		}
		if p := welchTwoSidedPValue(1, math.Inf(1), 5, 2, 1, 5); p != 1.0 {
			t.Fatalf("+Inf stddev p = %v, want 1.0", p)
		}

		// Online trial with identical decode but significantly faster prefill must report significant=true.
		bt := &v1.BenchmarkTrial{
			Name:                  "online-case",
			DecodeTokensPerSecond: 100,
			SamplesTps:            []float64{99.8, 100.0, 100.2, 99.9, 100.1},
			PromptTokensPerSecond: 500,
			PromptSamplesTps:      []float64{498, 500, 502, 499, 501},
		}
		ct := &v1.BenchmarkTrial{
			Name:                  "online-case",
			DecodeTokensPerSecond: 100,
			SamplesTps:            []float64{99.9, 100.1, 100.0, 99.8, 100.2},
			PromptTokensPerSecond: 1000,
			PromptSamplesTps:      []float64{996, 1000, 1004, 998, 1002},
		}
		sig, overlap, pVal, warns := evaluateDiffReliability(bt, ct)
		if !sig || overlap || pVal >= 0.01 {
			t.Fatalf("multi-metric online diff: sig=%v overlap=%v p=%v warns=%+v", sig, overlap, pVal, warns)
		}
		hasDecodeOverlapWarn := false
		for _, w := range warns {
			if w.GetCode() == reliabilityCodeOverlap && w.GetMetric() == "decode" {
				hasDecodeOverlapWarn = true
			}
		}
		if !hasDecodeOverlapWarn {
			t.Fatalf("expected decode overlap warning alongside significant prompt jump: %+v", warns)
		}
	})

	// Finding 9: max_cv rejects unmeasured 1-rep configs, computes raw sample fallback, and partial failures mark reliable=false.
	t.Run("rank_max_cv_unmeasured_and_partial_failure", func(t *testing.T) {
		run := &v1.BenchmarkRun{
			Id:   "rank-edge",
			Kind: v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			Trials: []*v1.BenchmarkTrial{
				// 1-rep config: no measurable CV -> must fail max_cv=0.05!
				{
					Name:                  "tg128/n_ubatch=128",
					DecodeTokensPerSecond: 110,
					PointParams:           map[string]string{"n_ubatch": "128"},
				},
				// Raw samples only (DecodeStats nil): low CV -> must pass max_cv=0.05!
				{
					Name:                  "tg128/n_ubatch=256",
					DecodeTokensPerSecond: 100,
					SamplesTps:            []float64{99.5, 100.0, 100.5},
					PointParams:           map[string]string{"n_ubatch": "256"},
				},
				// Partial failure: pp512 ok, tg128 failed -> reliable must be false and rejected when exclude_unreliable=true!
				{
					Name:                  "pp512/n_ubatch=512",
					PromptTokensPerSecond: 1200,
					PromptSamplesTps:      []float64{1195, 1200, 1205},
					PointParams:           map[string]string{"n_ubatch": "512"},
				},
				{
					Name:        "tg128/n_ubatch=512",
					Error:       "CUDA OOM",
					PointParams: map[string]string{"n_ubatch": "512"},
				},
			},
		}

		res, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
			Objective: v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS,
			Constraints: &v1.BenchmarkRankConstraints{
				MaxCv:             0.05,
				ExcludeUnreliable: true,
			},
			IncludeRejected: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		var sawUnmeasuredReject, sawPartialFailReject bool
		for _, r := range res.GetRejected() {
			joined := strings.Join(r.GetViolations(), "; ")
			if r.GetConfigKey() == "ubatch=128" && strings.Contains(joined, "variance (CV) unavailable") {
				sawUnmeasuredReject = true
			}
			if r.GetConfigKey() == "ubatch=512" && !r.GetReliable() && strings.Contains(joined, "1/2 trials failed") {
				sawPartialFailReject = true
			}
		}
		if !sawUnmeasuredReject || !sawPartialFailReject {
			t.Fatalf("unexpected rejected configs: %+v", res.GetRejected())
		}

		// Raw-samples fallback passes max_cv on DECODE_TPS even without DecodeStats.
		decRes, err := RankRuns([]*v1.BenchmarkRun{run}, &v1.RankBenchmarksRequest{
			Objective:   v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS,
			Constraints: &v1.BenchmarkRankConstraints{MaxCv: 0.05},
		})
		if err != nil || len(decRes.GetRanked()) != 1 || decRes.GetRanked()[0].GetConfigKey() != "ubatch=256" {
			t.Fatalf("raw sample CV fallback unexpected: %+v err=%v", decRes, err)
		}
	})

	// Findings 10 & 11: System prompt nonce placement & non-zero cached token ceiling warning.
	t.Run("uncached_system_nonce_and_cached_tokens_ceil", func(t *testing.T) {
		var mu sync.Mutex
		var sysMessages []string
		var reqNum atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/health" {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.URL.Path != "/v1/chat/completions" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body struct {
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Messages) > 0 {
				mu.Lock()
				sysMessages = append(sysMessages, body.Messages[0].Role+":"+body.Messages[0].Content)
				mu.Unlock()
			}
			cached := 0
			if reqNum.Add(1) == 1 {
				cached = 1 // 1 cached token out of 4 repeats -> avg 0.25 must ceil to 1!
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
			fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":32,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":%d}},\"timings\":{\"prompt_n\":32,\"prompt_per_second\":800.0,\"predicted_n\":8,\"predicted_per_second\":50.0}}\n\n", cached)
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer srv.Close()

		h := newOnlineHarness(t, ctx, srv)
		mgr := newMgr(h, srv)
		started, task, err := mgr.Run(ctx, &v1.RunBenchmarkRequest{
			Name: "uncached-sys-nonce",
			Online: &v1.OnlineBenchmarkSpec{
				Target:   h.slot.GetName(),
				Direct:   true,
				Uncached: true,
				Cases: []*v1.BenchmarkPromptCase{{
					Name:    "sys-case",
					System:  "You are a helpful assistant.",
					Prompt:  "Say ok.",
					Repeats: 4,
				}},
			},
		})
		if err != nil {
			t.Fatalf("Run uncached-sys-nonce: %v", err)
		}
		wctx, wcancel := context.WithTimeout(ctx, 15*time.Second)
		defer wcancel()
		if err := h.tasks.WaitOK(wctx, task.GetId()); err != nil {
			t.Fatalf("uncached-sys-nonce task failed: %v", err)
		}

		finalRun, err := mgr.Get(ctx, started.GetId())
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		gotSys := slices.Clone(sysMessages)
		mu.Unlock()
		if len(gotSys) != 4 {
			t.Fatalf("captured %d messages, want 4", len(gotSys))
		}
		seen := map[string]bool{}
		for _, m := range gotSys {
			if !strings.HasPrefix(m, "system:[bench-nonce:") {
				t.Fatalf("expected nonce on system message[0], got %q", m)
			}
			seen[m] = true
		}
		if len(seen) != 4 {
			t.Fatalf("expected 4 unique nonced system prompts, got %d", len(seen))
		}
		if len(finalRun.GetTrials()) != 1 || finalRun.GetTrials()[0].GetCachedTokens() < 1 {
			t.Fatalf("expected CachedTokens >= 1 via ceil, got %+v", finalRun.GetTrials())
		}
		foundWarn := false
		for _, w := range finalRun.GetWarnings() {
			if strings.Contains(w, "cached prompt tokens despite uncached mode") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("expected uncached cached_tokens warning, got %v", finalRun.GetWarnings())
		}
	})

	// Finding 12: Heterogeneous online case warmup & repeat counts in preview.
	t.Run("preview_online_heterogeneous_cases", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		h := newOnlineHarness(t, ctx, srv)
		mgr := newMgr(h, srv)
		prev, err := mgr.Preview(ctx, &v1.PreviewBenchmarkRequest{
			Online: &v1.OnlineBenchmarkSpec{
				Target: h.slot.GetName(),
				Cases: []*v1.BenchmarkPromptCase{
					{Name: "c1", Prompt: "a", Repeats: 2, Warmup: 0},
					{Name: "c2", Prompt: "b", Repeats: 4, Warmup: 2},
				},
			},
		})
		if err != nil {
			t.Fatalf("Preview heterogeneous: %v", err)
		}
		if prev.GetEffectiveWarmupStrategy() != warmupStrategyPreRun || prev.GetWarmupRepetitions() != 2 {
			t.Fatalf("warmup = %s (%d), want pre_run_loop (2)", prev.GetEffectiveWarmupStrategy(), prev.GetWarmupRepetitions())
		}
		if prev.GetTotalPoints() != 2 || prev.GetRepetitionsPerPoint() != 0 || prev.GetTotalRepetitions() != 6 {
			t.Fatalf("points/reps = %d/%d/%d, want 2/0/6", prev.GetTotalPoints(), prev.GetRepetitionsPerPoint(), prev.GetTotalRepetitions())
		}
	})

	// Finding 14: Re-exporting a completed run is byte-for-byte deterministic, and WriteTelemetryCSV sanitizes formulas & secrets.
	t.Run("export_deterministic_and_csv_hygiene", func(t *testing.T) {
		database := openTestDB(t)
		ts := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
		run := &v1.BenchmarkRun{
			Id:         "det-export-1",
			Name:       "det",
			Kind:       v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE,
			State:      v1.BenchmarkState_BENCHMARK_STATE_SUCCEEDED,
			Trials:     []*v1.BenchmarkTrial{{Name: "tg128", DecodeTokensPerSecond: 100}},
			CreatedAt:  timestamppb.New(ts),
			FinishedAt: timestamppb.New(ts.Add(5 * time.Second)),
		}
		if err := database.PutBenchmark(ctx, run); err != nil {
			t.Fatal(err)
		}
		mgr := &Manager{DB: database, Log: discardLogger()}

		j1, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{Id: run.GetId(), Format: v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON})
		if err != nil {
			t.Fatal(err)
		}
		z1, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{Id: run.GetId(), Format: v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(1100 * time.Millisecond) // Cross an RFC3339 second boundary to verify determinism!
		j2, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{Id: run.GetId(), Format: v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON})
		if err != nil {
			t.Fatal(err)
		}
		z2, err := mgr.Export(ctx, &v1.ExportBenchmarkRequest{Id: run.GetId(), Format: v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP})
		if err != nil {
			t.Fatal(err)
		}
		if j1.GetSha256() != j2.GetSha256() || !bytes.Equal(j1.GetData(), j2.GetData()) {
			t.Fatalf("JSON export not deterministic: sha1=%s sha2=%s", j1.GetSha256(), j2.GetSha256())
		}
		if z1.GetSha256() != z2.GetSha256() || !bytes.Equal(z1.GetData(), z2.GetData()) {
			t.Fatalf("ZIP export not deterministic: sha1=%s sha2=%s", z1.GetSha256(), z2.GetSha256())
		}

		var csvBuf bytes.Buffer
		err = WriteTelemetryCSV(&csvBuf, []*v1.BenchmarkTelemetrySample{{
			TimestampMs: 1000,
			TrialName:   "=CMD|hf_SecretCSVToken1234567890",
			Gpus:        []*v1.GpuTelemetrySample{{DeviceId: "+GPU0", Pstate: "@P0"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
		csvOut := csvBuf.String()
		if strings.Contains(csvOut, "hf_SecretCSVToken1234567890") {
			t.Fatalf("WriteTelemetryCSV leaked secret: %s", csvOut)
		}
		if !strings.Contains(csvOut, "'=CMD") || !strings.Contains(csvOut, "'+GPU0") || !strings.Contains(csvOut, "'@P0") {
			t.Fatalf("WriteTelemetryCSV did not neutralize formula prefixes: %s", csvOut)
		}
	})
}
