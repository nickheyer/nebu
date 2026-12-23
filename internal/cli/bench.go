package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
)

func benchCommands() command {
	return command{
		name:    "bench",
		summary: "run, preview, sweep, inspect, compare, rank, and export benchmarks",
		run:     runBenchList,
		local:   true,
		sub: []command{
			{name: "run", summary: "run an online prompt suite or online parameter sweep against a slot, instance, or route", run: runBenchRun},
			{name: "sweep", summary: "run an offline llama-bench parameter sweep", run: runBenchSweep},
			{name: "preview", summary: "preview an online suite or offline sweep without executing", run: runBenchPreview, local: true},
			{name: "list", summary: "list benchmark runs", run: runBenchList, local: true},
			{name: "get", summary: "show one benchmark run with trials, hardware, and counters", run: runBenchGet, local: true},
			{name: "telemetry", summary: "show or export hardware telemetry timeseries for one benchmark run", run: runBenchTelemetry, local: true},
			{name: "compare", summary: "compare a baseline and candidate benchmark run", run: runBenchCompare, local: true},
			{name: "rank", summary: "rank benchmark configurations under an objective and constraints", run: runBenchRank, local: true},
			{name: "export", summary: "export a reproducible redacted benchmark bundle as JSON or ZIP", run: runBenchExport, local: true},
			{name: "delete", summary: "delete a finished benchmark run", run: runBenchDelete, local: true},
		},
	}
}

func runBenchRun(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench run")
	slot := fs.String("slot", "", "target slot ID or name")
	instance := fs.String("instance", "", "target instance ID or name")
	route := fs.String("route", "", "target gateway route name")
	direct := fs.Bool("direct", false, "send requests directly to the instance endpoint rather than through the gateway")
	name := fs.String("name", "", "display name for the benchmark run")
	var tags, padTokens multi
	fs.Var(&tags, "tag", "tag label for the benchmark run, repeatable")
	systemPrompt := fs.String("system", "", "optional system message for prompt cases")
	prompt := fs.String("prompt", "", "prompt text for custom case(s)")
	fs.Var(&padTokens, "pad-tokens", "filler token counts before prompt, comma separated or repeatable (for example 0,4096)")
	var maxTokens, repeats, warmup, concurrency u32
	fs.Var(&maxTokens, "max-tokens", "maximum completion tokens per trial")
	fs.Var(&repeats, "repeats", "measured trials per case, up to 100")
	fs.Var(&warmup, "warmup", "unmeasured warmup trials per case, up to 20")
	fs.Var(&concurrency, "concurrency", "concurrent requests per trial, up to 256")
	temperature := fs.Float64("temperature", 0, "sampling temperature (0 samples greedily)")
	var seed i32
	fs.Var(&seed, "seed", "sampling seed (negative requests random sampling)")
	profilePath := fs.String("profile-path", "", "relative HTTP path on the runtime server returning JSON profiler counters (for example /profile)")
	uncached := fs.Bool("uncached", false, "disable KV prefix caching via cache_prompt=false and unique per-request nonces")
	drainFirst := fs.Bool("drain-first", false, "drain and stop the active occupant before starting each online sweep candidate")
	verifyParity := fs.Bool("verify-parity", false, "verify greedy token-level output parity against the baseline at temperature 0 with a fixed seed")
	abbaInterleave := fs.Bool("abba-interleave", false, "interleave baseline and candidate evaluations in ABBA order to reduce thermal drift bias")
	promoteWinner := fs.Bool("promote-winner", false, "promote the verified winning candidate's parameters onto the target slot when parity and statistical significance pass")
	var candidates multi
	fs.Var(&candidates, "candidate", "online sweep candidate spec (JSON object or comma-separated name=...,install_id=...,args=...,param=value), repeatable")
	sampleGPU := fs.Bool("sample-gpu", false, "poll GPU utilization, peak VRAM, power, and PCIe throughput via nvidia-smi")
	samplePerf := fs.Bool("sample-perf", false, "collect CPU hardware counters via Linux perf stat when permitted")
	sampleInterval := fs.String("sample-interval", "", "hardware telemetry polling interval, such as 500ms")
	preview := fs.Bool("preview", false, "preview resolved configuration and prompt cases without executing")
	noWait := fs.Bool("no-wait", false, "return immediately after starting the benchmark task")

	positional, err := e.parse(fs, args, 0, 1, "bench run [target] [--slot S | --instance I | --route R] [flags]")
	if err != nil {
		return err
	}

	target, err := resolveOnlineTargetArg(positional, *slot, *instance, *route)
	if err != nil {
		return err
	}
	hw, err := buildHardwareOptions(*sampleGPU, *samplePerf, *sampleInterval)
	if err != nil {
		return err
	}

	set := given(fs)
	pads, err := parseUint32List(padTokens, "pad-tokens")
	if err != nil {
		return err
	}
	var cases []*v1.BenchmarkPromptCase
	hasCaseFlags := set["system"] || set["prompt"] || len(pads) > 0 || set["max-tokens"] || set["repeats"] || set["warmup"] || set["concurrency"] || set["temperature"] || set["seed"]
	if hasCaseFlags {
		if len(pads) == 0 {
			pads = []uint32{0}
		}
		for _, pad := range pads {
			caseName := "decode"
			if pad > 0 {
				caseName = fmt.Sprintf("pad-%d", pad)
			} else if maxTokens > 0 {
				caseName = fmt.Sprintf("decode-%d", maxTokens)
			}
			cases = append(cases, &v1.BenchmarkPromptCase{
				Name:        caseName,
				System:      *systemPrompt,
				Prompt:      *prompt,
				PadTokens:   pad,
				MaxTokens:   uint32(maxTokens),
				Repeats:     uint32(repeats),
				Warmup:      uint32(warmup),
				Seed:        int32(seed),
				Temperature: *temperature,
				Concurrency: uint32(concurrency),
			})
		}
	}

	parsedCandidates, err := parseOnlineCandidates(candidates)
	if err != nil {
		return err
	}

	spec := &v1.OnlineBenchmarkSpec{
		Target:         target,
		Direct:         *direct,
		Cases:          cases,
		ProfilePath:    *profilePath,
		Uncached:       *uncached,
		Candidates:     parsedCandidates,
		DrainFirst:     *drainFirst,
		VerifyParity:   *verifyParity,
		AbbaInterleave: *abbaInterleave,
		PromoteWinner:  *promoteWinner,
	}
	if *preview {
		return e.executePreviewBenchmark(ctx, &v1.PreviewBenchmarkRequest{
			Name:     *name,
			Tags:     tags,
			Online:   spec,
			Hardware: hw,
		})
	}
	req := &v1.RunBenchmarkRequest{
		Name:     *name,
		Tags:     tags,
		Online:   spec,
		Hardware: hw,
	}
	return e.executeBenchmark(ctx, req, *noWait)
}

func runBenchSweep(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench sweep")
	slot := fs.String("slot", "", "slot ID or name to inherit model, install, devices, and affinity from")
	source := fs.String("source", "", "model source ID")
	repo := fs.String("repo", "", "repository to sweep (or pass as positional argument)")
	group := fs.String("group", "", "weight group in the repository")
	runtimeID := fs.String("runtime", "", "runtime ID to benchmark (default: slot runtime or llamacpp)")
	installID := fs.String("install", "", "install ID providing llama-bench")
	name := fs.String("name", "", "display name for the sweep")
	var tags, devices multi
	fs.Var(&tags, "tag", "tag label for the benchmark run, repeatable")
	inheritSlot := fs.Bool("inherit-slot", true, "inherit compatible params, env vars, and args from --slot (use --inherit-slot=false to disable)")
	borrowSlot := fs.Bool("borrow-slot", false, "cleanly stop a running --slot before sweeping and relaunch it afterward")
	allowBusy := fs.Bool("allow-busy", false, "skip GPU occupancy preflight check and launch even when target GPUs are busy")
	fs.Var(&devices, "device", "target device ID, comma separated or repeatable")

	var promptTokens, genTokens, depths, ubatches, batches, threads, cpuMoE, gpuLayers, moeCache, loadModes, extraArgs multi
	fs.Var(&promptTokens, "prompt-tokens", "prompt token counts to sweep (-p), comma separated or repeatable")
	fs.Var(&genTokens, "gen-tokens", "generation token counts to sweep (-n), comma separated or repeatable")
	fs.Var(&depths, "depth", "context depth offsets to sweep (-d), comma separated or repeatable")
	fs.Var(&ubatches, "ubatch", "micro-batch sizes to sweep (-ub), comma separated or repeatable")
	fs.Var(&batches, "batch", "logical batch sizes to sweep (-b), comma separated or repeatable")
	fs.Var(&threads, "threads", "CPU thread counts to sweep (-t), comma separated or repeatable")
	fs.Var(&cpuMoE, "n-cpu-moe", "CPU MoE layer cutoffs to sweep (-ncmoe), comma separated or repeatable")
	fs.Var(&gpuLayers, "n-gpu-layers", "GPU offloaded layer counts to sweep (-ngl), comma separated or repeatable")
	fs.Var(&moeCache, "moe-cache-mib", "device MoE expert cache sizes in MiB (--moe-cache-mib), comma separated or repeatable")
	flashAttn := fs.Bool("flash-attn", false, "enable flash attention (-fa 1)")
	flashAttnMode := fs.String("flash-attn-mode", "", "flash attention tristate override: on or off")
	kvOffload := fs.String("kv-offload", "", "KV cache device offload override: on or off")
	opOffload := fs.String("op-offload", "", "host operation offload override: on or off")
	repack := fs.String("repack", "", "CPU weight repacking override: on or off")
	cacheTypeK := fs.String("cache-type-k", "", "KV cache K quantization type (-ctk)")
	cacheTypeV := fs.String("cache-type-v", "", "KV cache V quantization type (-ctv)")
	loadMode := fs.String("load-mode", "", "weight loading mode: auto, none, mmap, mlock, mmap+mlock, or dio (empty inherits from --slot)")
	fs.Var(&loadModes, "load-modes", "weight loading modes to sweep (auto, none, mmap, mlock, mmap+mlock, dio), comma separated or repeatable")
	var repeats, warmupReps u32
	fs.Var(&repeats, "repeats", "repetitions per sweep point (-r), up to 100")
	fs.Var(&warmupReps, "warmup", "unmeasured warmup repetitions to execute or discard, up to 20")
	warmupDur := fs.String("warmup-duration", "", "unmeasured warmup duration before sweep, such as 5s or 2000ms")
	fs.Var(&extraArgs, "extra-arg", "additional flag passed to llama-bench, repeatable")

	cpuPolicy := fs.String("cpu-policy", "", "process CPU affinity policy: none, gpu-local, or all")
	memPolicy := fs.String("memory-policy", "", "process NUMA memory policy: none, bind, preferred, or interleave")
	numaNode := fs.String("numa-node", "", "target NUMA node(s): auto, or node ID/list such as 0 or 0,1")
	cacheDomains := fs.String("cache-domains", "", "target L3/CCD cache domain(s) within NUMA node(s), such as 0 or 0-3")
	var physCores bool
	fs.BoolVar(&physCores, "physical-cores", false, "restrict CPU affinity to one logical CPU per physical core")
	fs.BoolVar(&physCores, "physical-cores-only", false, "alias for --physical-cores")
	affStrict := fs.Bool("affinity-strict", false, "fail launch if requested CPU affinity or NUMA memory policy cannot be applied")

	sampleGPU := fs.Bool("sample-gpu", false, "poll GPU utilization, peak VRAM, power, and PCIe throughput via nvidia-smi")
	samplePerf := fs.Bool("sample-perf", false, "collect CPU hardware counters via Linux perf stat when permitted")
	sampleInterval := fs.String("sample-interval", "", "hardware telemetry polling interval, such as 500ms")
	preview := fs.Bool("preview", false, "preview resolved commands, sweep matrix, parity, and warnings without executing")
	noWait := fs.Bool("no-wait", false, "return immediately after starting the benchmark task")

	positional, err := e.parse(fs, args, 0, 1, "bench sweep [repo] [--slot S] [flags]")
	if err != nil {
		return err
	}

	repoName := strings.TrimSpace(*repo)
	if len(positional) == 1 {
		if repoName != "" {
			return errors.New("pass repository either positionally or with --repo, not both")
		}
		repoName = positional[0]
	}

	aff := &v1.Affinity{
		PhysicalCoresOnly: physCores,
		NumaNode:          *numaNode,
		CacheDomains:      *cacheDomains,
		Strict:            *affStrict,
	}
	if aff.CpuPolicy, err = affinity.ParseCPUPolicy(*cpuPolicy); err != nil {
		return err
	}
	if aff.MemoryPolicy, err = affinity.ParseMemoryPolicy(*memPolicy); err != nil {
		return err
	}
	if err := affinity.Validate(aff); err != nil {
		return err
	}
	aff = affinity.Normalize(aff)

	hw, err := buildHardwareOptions(*sampleGPU, *samplePerf, *sampleInterval)
	if err != nil {
		return err
	}
	warmupDurMs, err := parseMillis(*warmupDur)
	if err != nil {
		return fmt.Errorf("warmup-duration: %w", err)
	}
	set := given(fs)

	spec := &v1.OfflineSweepSpec{
		SourceId:          *source,
		Repo:              repoName,
		Group:             *group,
		RuntimeId:         *runtimeID,
		InstallId:         *installID,
		SlotId:            *slot,
		BorrowSlot:        *borrowSlot,
		AllowBusy:         *allowBusy,
		DeviceIds:         parseCSVStrings(devices),
		Affinity:          aff,
		Repetitions:       uint32(repeats),
		WarmupRepetitions: uint32(warmupReps),
		WarmupDurationMs:  warmupDurMs,
		FlashAttn:         *flashAttn,
		FlashAttnMode:     strings.ToLower(strings.TrimSpace(*flashAttnMode)),
		KvOffload:         strings.ToLower(strings.TrimSpace(*kvOffload)),
		OpOffload:         strings.ToLower(strings.TrimSpace(*opOffload)),
		Repack:            strings.ToLower(strings.TrimSpace(*repack)),
		CacheTypeK:        *cacheTypeK,
		CacheTypeV:        *cacheTypeV,
		LoadMode:          *loadMode,
		LoadModes:         parseCSVStrings(loadModes),
		ExtraArgs:         strings.TrimSpace(strings.Join(extraArgs, " ")),
	}
	if set["inherit-slot"] {
		v := *inheritSlot
		spec.InheritSlot = &v
	}
	if spec.PromptTokens, err = parseUint32List(promptTokens, "prompt-tokens"); err != nil {
		return err
	}
	if spec.GenTokens, err = parseUint32List(genTokens, "gen-tokens"); err != nil {
		return err
	}
	if spec.DepthTokens, err = parseUint32List(depths, "depth"); err != nil {
		return err
	}
	if spec.Ubatches, err = parseUint32List(ubatches, "ubatch"); err != nil {
		return err
	}
	if spec.Batches, err = parseUint32List(batches, "batch"); err != nil {
		return err
	}
	if spec.Threads, err = parseUint32List(threads, "threads"); err != nil {
		return err
	}
	if spec.CpuMoeLayers, err = parseUint32List(cpuMoE, "n-cpu-moe"); err != nil {
		return err
	}
	if spec.GpuLayers, err = parseUint32List(gpuLayers, "n-gpu-layers"); err != nil {
		return err
	}
	if spec.MoeCacheMib, err = parseUint32List(moeCache, "moe-cache-mib"); err != nil {
		return err
	}

	if *preview {
		return e.executePreviewBenchmark(ctx, &v1.PreviewBenchmarkRequest{
			Name:     *name,
			Tags:     tags,
			Offline:  spec,
			Hardware: hw,
		})
	}
	req := &v1.RunBenchmarkRequest{
		Name:     *name,
		Tags:     tags,
		Offline:  spec,
		Hardware: hw,
	}
	return e.executeBenchmark(ctx, req, *noWait)
}

func runBenchPreview(ctx context.Context, e *env, args []string) error {
	// Dispatch to online or offline preview flags cleanly: "bench preview online ..." or "bench preview offline ...",
	// or auto-detect based on online-only flags vs offline sweep flags.
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "online":
			return runBenchRun(ctx, e, append([]string{"--preview"}, args[1:]...))
		case "offline":
			return runBenchSweep(ctx, e, append([]string{"--preview"}, args[1:]...))
		}
	}
	onlineHint := false
	for _, a := range args {
		switch {
		case a == "--instance", strings.HasPrefix(a, "--instance="),
			a == "--route", strings.HasPrefix(a, "--route="),
			a == "--direct", strings.HasPrefix(a, "--direct="),
			a == "--uncached", strings.HasPrefix(a, "--uncached="),
			a == "--candidate", strings.HasPrefix(a, "--candidate="),
			a == "--prompt", strings.HasPrefix(a, "--prompt="),
			a == "--pad-tokens", strings.HasPrefix(a, "--pad-tokens="),
			a == "--max-tokens", strings.HasPrefix(a, "--max-tokens="),
			a == "--concurrency", strings.HasPrefix(a, "--concurrency="),
			a == "--profile-path", strings.HasPrefix(a, "--profile-path="):
			onlineHint = true
		}
	}
	if onlineHint {
		return runBenchRun(ctx, e, append([]string{"--preview"}, args...))
	}
	return runBenchSweep(ctx, e, append([]string{"--preview"}, args...))
}

func (e *env) executePreviewBenchmark(ctx context.Context, req *v1.PreviewBenchmarkRequest) error {
	resp, err := e.cl.benchmarks.PreviewBenchmark(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		renderBenchmarkPreview(w, resp.Msg)
	})
}

func (e *env) executeBenchmark(ctx context.Context, req *v1.RunBenchmarkRequest, noWait bool) error {
	resp, err := e.cl.benchmarks.RunBenchmark(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	run := resp.Msg.GetBenchmark()
	task := resp.Msg.GetTask()
	if noWait {
		return e.print(resp.Msg, func(w io.Writer) {
			fmt.Fprintf(w, "benchmark %s task %s\n", run.GetId(), task.GetId())
		})
	}
	e.text("benchmark %s %s (%s)\n", run.GetId(), run.GetName(), text.Enum(run.GetKind()))
	if task != nil {
		if _, err := e.follow(ctx, task.GetId()); err != nil {
			return err
		}
	}
	final, err := e.cl.benchmarks.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: run.GetId()}))
	if err != nil {
		return err
	}
	return e.print(final.Msg, func(w io.Writer) {
		renderBenchmarkRun(w, final.Msg.GetBenchmark())
	})
}

func runBenchList(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench list")
	slot := fs.String("slot", "", "filter by slot ID")
	instance := fs.String("instance", "", "filter by instance ID")
	repo := fs.String("repo", "", "filter by model repository")
	group := fs.String("group", "", "filter by weight group")
	installID := fs.String("install", "", "filter by runtime install ID")
	kindName := fs.String("kind", "", "filter by kind: online or offline")
	query := fs.String("query", "", "match words in id, name, repo, group, runtime, install, or slot")
	cursor := fs.String("cursor", "", "pagination cursor from a previous page")
	var limit u32 = 50
	fs.Var(&limit, "limit", "maximum benchmark runs to return (0 for all)")
	if _, err := e.parse(fs, args, 0, 0, "bench list [--slot S] [--instance I] [--repo R] [--group G] [--install ID] [--kind online|offline] [--query Q] [--cursor C] [--limit N]"); err != nil {
		return err
	}
	kind, err := parseBenchKind(*kindName)
	if err != nil {
		return err
	}
	instFilter := strings.TrimSpace(*instance)
	repoFilter := strings.TrimSpace(*repo)
	groupFilter := strings.TrimSpace(*group)
	postFilter := instFilter != "" || repoFilter != "" || groupFilter != ""

	var qParts []string
	if q := strings.TrimSpace(*query); q != "" {
		qParts = append(qParts, q)
	}
	if repoFilter != "" {
		qParts = append(qParts, repoFilter)
	}
	if groupFilter != "" {
		qParts = append(qParts, groupFilter)
	}
	reqLimit := uint32(limit)
	if postFilter {
		reqLimit = 0
	}
	resp, err := e.cl.benchmarks.ListBenchmarks(ctx, connect.NewRequest(&v1.ListBenchmarksRequest{
		SlotId:    strings.TrimSpace(*slot),
		InstallId: strings.TrimSpace(*installID),
		Kind:      kind,
		Query:     strings.Join(qParts, " "),
		Cursor:    *cursor,
		Limit:     reqLimit,
	}))
	if err != nil {
		return err
	}
	out := resp.Msg
	if postFilter {
		var kept []*v1.BenchmarkRun
		for _, b := range resp.Msg.GetBenchmarks() {
			if instFilter != "" && b.GetInstanceId() != instFilter {
				continue
			}
			if repoFilter != "" && b.GetRepo() != repoFilter {
				continue
			}
			if groupFilter != "" && b.GetGroup() != groupFilter {
				continue
			}
			kept = append(kept, b)
		}
		if limit > 0 && len(kept) > int(limit) {
			kept = kept[:limit]
		}
		out = &v1.ListBenchmarksResponse{Benchmarks: kept}
	}
	return e.print(out, func(w io.Writer) {
		var rows [][]string
		for _, b := range out.GetBenchmarks() {
			sum := b.GetSummary()
			rows = append(rows, []string{
				b.GetId(),
				text.Enum(b.GetKind()),
				loud(b.GetState()),
				benchTarget(b),
				benchRate(sum.GetDecodeTokensPerSecond()),
				benchMillis(sum.GetMsPerToken()),
				benchRate(sum.GetPromptTokensPerSecond()),
				benchPeakVRAM(b),
				when(b.GetCreatedAt(), time.DateTime),
			})
		}
		table(w, []string{"ID", "KIND", "STATE", "TARGET", "DECODE T/S", "MS/TOK", "PROMPT T/S", "PEAK VRAM", "CREATED"}, rows)
		if out.GetNextCursor() != "" {
			fmt.Fprintf(w, "\nnext page: --cursor %q\n", out.GetNextCursor())
		}
	})
}

func runBenchGet(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("bench get"), args, 1, 1, "bench get <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.benchmarks.GetBenchmark(ctx, connect.NewRequest(&v1.GetBenchmarkRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		renderBenchmarkRun(w, resp.Msg.GetBenchmark())
	})
}

func runBenchCompare(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench compare")
	compactFlag := fs.Bool("compact", false, "return compact baseline/candidate run headers")
	var fields, matchDims, ignoreParams, baseFilters, candFilters multi
	fs.Var(&fields, "field", "select comparison sections, comma separated or repeatable (baseline, candidate, summary, param_diffs, trials, compatibility, reliability)")
	fs.Var(&matchDims, "match-dim", "normalized parameter dimension(s) to match trials by, comma separated or repeatable")
	fs.Var(&ignoreParams, "ignore-param", "normalized parameter dimension(s) to ignore when matching trials, comma separated or repeatable")
	fs.Var(&baseFilters, "baseline-filter", "filter baseline trials by key=value (normalized param, workload, or name), repeatable")
	fs.Var(&candFilters, "candidate-filter", "filter candidate trials by key=value (normalized param, workload, or name), repeatable")
	positional, err := e.parse(fs, args, 2, 2, "bench compare <baseline-id> <candidate-id> [--compact] [--field F]... [--match-dim D]... [--ignore-param P]... [--baseline-filter K=V]... [--candidate-filter K=V]...")
	if err != nil {
		return err
	}
	bFilter, err := parseKeyValueFlags(baseFilters, "baseline-filter")
	if err != nil {
		return err
	}
	cFilter, err := parseKeyValueFlags(candFilters, "candidate-filter")
	if err != nil {
		return err
	}
	resp, err := e.cl.benchmarks.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:      positional[0],
		CandidateId:     positional[1],
		Compact:         *compactFlag,
		Fields:          parseCSVStrings(fields),
		MatchDimensions: parseCSVStrings(matchDims),
		IgnoreParams:    parseCSVStrings(ignoreParams),
		BaselineFilter:  bFilter,
		CandidateFilter: cFilter,
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		renderBenchmarkComparison(w, resp.Msg.GetComparison())
	})
}

func runBenchRank(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench rank")
	objectiveName := fs.String("objective", "decode_tps", "ranking objective: decode_tps, prefill_tps, ttft_ms, energy_per_token, or weighted")
	var minContext, limit u32
	fs.Var(&minContext, "min-context", "minimum required allocated context capacity in tokens")
	minVramHeadroom := fs.String("min-vram-headroom", "", "minimum required VRAM headroom (for example 2GiB or bytes)")
	maxCV := fs.Float64("max-cv", 0, "maximum allowed coefficient of variation (for example 0.05)")
	minPrefill := fs.Float64("min-prefill", 0, "minimum required prefill tokens/sec")
	minDecode := fs.Float64("min-decode", 0, "minimum required decode tokens/sec")
	maxTTFT := fs.Float64("max-ttft", 0, "maximum allowed TTFT in milliseconds")
	requireAffinity := fs.Bool("require-affinity", false, "require verified CPU/NUMA affinity achievement")
	excludeUnreliable := fs.Bool("exclude-unreliable", false, "exclude configurations with warning or critical reliability warnings")
	weightDecode := fs.Float64("weight-decode", 0, "weight for decode_tps in weighted objective")
	weightPrefill := fs.Float64("weight-prefill", 0, "weight for prefill_tps in weighted objective")
	weightTTFT := fs.Float64("weight-ttft", 0, "weight for ttft_ms in weighted objective")
	weightEnergy := fs.Float64("weight-energy", 0, "weight for energy_per_token in weighted objective")
	fs.Var(&limit, "limit", "maximum ranked configurations to return")
	includeRejected := fs.Bool("include-rejected", false, "include constraint-rejected configurations and their violations")

	positional, err := e.parse(fs, args, 1, 64, "bench rank <id> [id2 ...] [--objective O] [constraints] [weights]")
	if err != nil {
		return err
	}
	obj, err := parseBenchRankObjective(*objectiveName)
	if err != nil {
		return err
	}
	var headroomBytes uint64
	if strings.TrimSpace(*minVramHeadroom) != "" {
		headroomBytes, err = parseMemory(*minVramHeadroom)
		if err != nil {
			return fmt.Errorf("min-vram-headroom: %w", err)
		}
	}
	var constraints *v1.BenchmarkRankConstraints
	if minContext > 0 || headroomBytes > 0 || *maxCV > 0 || *minPrefill > 0 || *minDecode > 0 || *maxTTFT > 0 || *requireAffinity || *excludeUnreliable {
		constraints = &v1.BenchmarkRankConstraints{
			MinContextCapacity:      uint32(minContext),
			MinVramHeadroomBytes:    headroomBytes,
			MaxCv:                   *maxCV,
			MinPrefillTps:           *minPrefill,
			MinDecodeTps:            *minDecode,
			MaxTtftMs:               *maxTTFT,
			RequireAffinityAchieved: *requireAffinity,
			ExcludeUnreliable:       *excludeUnreliable,
		}
	}
	var weights *v1.BenchmarkRankWeights
	if *weightDecode > 0 || *weightPrefill > 0 || *weightTTFT > 0 || *weightEnergy > 0 {
		weights = &v1.BenchmarkRankWeights{
			DecodeTps:      *weightDecode,
			PrefillTps:     *weightPrefill,
			TtftMs:         *weightTTFT,
			EnergyPerToken: *weightEnergy,
		}
	}
	resp, err := e.cl.benchmarks.RankBenchmarks(ctx, connect.NewRequest(&v1.RankBenchmarksRequest{
		BenchmarkIds:    positional,
		Objective:       obj,
		Constraints:     constraints,
		Weights:         weights,
		Limit:           uint32(limit),
		IncludeRejected: *includeRejected,
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		renderBenchmarkRank(w, resp.Msg)
	})
}

func runBenchExport(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench export")
	compareID := fs.String("compare", "", "optional candidate benchmark ID to include an A/B comparison")
	formatName := fs.String("format", "json", "bundle format: json or zip")
	noTelemetry := fs.Bool("no-telemetry", false, "omit persisted hardware telemetry samples from the bundle")
	var outPath string
	fs.StringVar(&outPath, "out", "", "write exported bundle to a file path")
	fs.StringVar(&outPath, "o", "", "alias for --out")

	positional, err := e.parse(fs, args, 1, 1, "bench export <id> [--compare <id>] [--format json|zip] [--no-telemetry] [-o FILE]")
	if err != nil {
		return err
	}
	format, err := parseBenchExportFormat(*formatName)
	if err != nil {
		return err
	}
	includeTel := !*noTelemetry
	resp, err := e.cl.benchmarks.ExportBenchmark(ctx, connect.NewRequest(&v1.ExportBenchmarkRequest{
		Id:               positional[0],
		CompareWithId:    strings.TrimSpace(*compareID),
		Format:           format,
		IncludeTelemetry: &includeTel,
	}))
	if err != nil {
		return err
	}
	msg := resp.Msg
	target := strings.TrimSpace(outPath)
	if target == "" && format == v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP {
		target = safeExportFilename(msg.GetFilename(), "benchmark-export.zip")
	}
	if target != "" {
		if err := os.WriteFile(target, msg.GetData(), 0o644); err != nil {
			return err
		}
		if e.json {
			meta := map[string]any{
				"path":         target,
				"filename":     msg.GetFilename(),
				"content_type": msg.GetContentType(),
				"size_bytes":   msg.GetSizeBytes(),
				"sha256":       msg.GetSha256(),
			}
			enc := json.NewEncoder(e.out)
			enc.SetIndent("", "  ")
			return enc.Encode(meta)
		}
		fmt.Fprintf(e.out, "exported %s (%s, sha256=%s)\n", target, estimate.Human(msg.GetSizeBytes()), msg.GetSha256())
		return nil
	}
	_, err = e.out.Write(msg.GetData())
	return err
}

func runBenchTelemetry(ctx context.Context, e *env, args []string) error {
	fs := e.flags("bench telemetry")
	phaseName := fs.String("phase", "", "filter by phase: loading, warmup, prefill, decode, idle, or mixed")
	deviceID := fs.String("device", "", "filter by GPU device ID or index")
	format := fs.String("format", "", "output format: text, json, or csv (default text, or json with --json)")
	var maxPoints u32
	fs.Var(&maxPoints, "max-points", "maximum samples to return (0 returns all samples)")
	outPath := fs.String("out", "", "write exported output to a file path instead of stdout")
	positional, err := e.parse(fs, args, 1, 1, "bench telemetry <id> [--phase P] [--device D] [--format text|json|csv] [--max-points N] [--out FILE]")
	if err != nil {
		return err
	}
	phase, err := parseBenchPhase(*phaseName)
	if err != nil {
		return err
	}
	fmtName := strings.ToLower(strings.TrimSpace(*format))
	if fmtName == "" {
		if e.json {
			fmtName = "json"
		} else {
			fmtName = "text"
		}
	}
	switch fmtName {
	case "text", "json", "csv":
	default:
		return fmt.Errorf("format %q: expected text, json, or csv", *format)
	}

	resp, err := e.cl.benchmarks.GetBenchmarkTelemetry(ctx, connect.NewRequest(&v1.GetBenchmarkTelemetryRequest{
		Id:        positional[0],
		Phase:     phase,
		DeviceId:  strings.TrimSpace(*deviceID),
		MaxPoints: uint32(maxPoints),
	}))
	if err != nil {
		return err
	}

	dst := e.out
	if p := strings.TrimSpace(*outPath); p != "" {
		f, err := os.Create(p)
		if err != nil {
			return err
		}
		defer f.Close()
		dst = f
	}

	switch fmtName {
	case "json":
		data, err := protojson.MarshalOptions{Multiline: true, Indent: "  ", UseProtoNames: true}.Marshal(resp.Msg)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(dst, string(data))
		return err
	case "csv":
		return bench.WriteTelemetryCSV(dst, resp.Msg.GetSamples())
	default:
		renderBenchmarkTelemetry(dst, resp.Msg)
		return nil
	}
}

func runBenchDelete(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("bench delete"), args, 1, 1, "bench delete <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.benchmarks.DeleteBenchmark(ctx, connect.NewRequest(&v1.DeleteBenchmarkRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "removed %s\n", resp.Msg.GetBenchmark().GetId())
	})
}

func resolveOnlineTargetArg(positional []string, slot, instance, route string) (string, error) {
	var picked []string
	if len(positional) == 1 && strings.TrimSpace(positional[0]) != "" {
		picked = append(picked, strings.TrimSpace(positional[0]))
	}
	for _, v := range []string{slot, instance, route} {
		if v = strings.TrimSpace(v); v != "" {
			picked = append(picked, v)
		}
	}
	switch len(picked) {
	case 0:
		return "", errors.New("target is required: pass <target>, --slot, --instance, or --route")
	case 1:
		return picked[0], nil
	default:
		return "", errors.New("specify only one of <target>, --slot, --instance, or --route")
	}
}

func buildHardwareOptions(sampleGPU, samplePerf bool, interval string) (*v1.BenchmarkHardwareOptions, error) {
	ms, err := parseMillis(interval)
	if err != nil {
		return nil, fmt.Errorf("sample-interval: %w", err)
	}
	if !sampleGPU && !samplePerf && ms == 0 {
		return nil, nil
	}
	return &v1.BenchmarkHardwareOptions{
		SampleGpu:        sampleGPU,
		SamplePerf:       samplePerf,
		SampleIntervalMs: ms,
	}, nil
}

func parseBenchKind(s string) (v1.BenchmarkKind, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED, nil
	case "online", "benchmark_kind_online":
		return v1.BenchmarkKind_BENCHMARK_KIND_ONLINE, nil
	case "offline", "benchmark_kind_offline":
		return v1.BenchmarkKind_BENCHMARK_KIND_OFFLINE, nil
	default:
		return 0, fmt.Errorf("kind %q: expected online or offline", s)
	}
}

func parseBenchPhase(s string) (v1.BenchmarkPhase, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, nil
	case "loading", "benchmark_phase_loading":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_LOADING, nil
	case "warmup", "benchmark_phase_warmup":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_WARMUP, nil
	case "prefill", "benchmark_phase_prefill":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_PREFILL, nil
	case "decode", "benchmark_phase_decode":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_DECODE, nil
	case "idle", "benchmark_phase_idle":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_IDLE, nil
	case "mixed", "benchmark_phase_mixed":
		return v1.BenchmarkPhase_BENCHMARK_PHASE_MIXED, nil
	default:
		return 0, fmt.Errorf("phase %q: expected loading, warmup, prefill, decode, idle, or mixed", s)
	}
}

func parseUint32List(items []string, what string) ([]uint32, error) {
	var out []uint32
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			v, err := strconv.ParseUint(part, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("%s %q: expected non-negative integer", what, part)
			}
			out = append(out, uint32(v))
		}
	}
	return out, nil
}

func parseCSVStrings(items []string) []string {
	var out []string
	for _, item := range items {
		for _, part := range strings.Split(item, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func benchTarget(b *v1.BenchmarkRun) string {
	if t := b.GetOnline().GetTarget(); t != "" {
		return t
	}
	if b.GetRepo() != "" {
		if b.GetGroup() != "" {
			return b.GetRepo() + ":" + b.GetGroup()
		}
		return b.GetRepo()
	}
	return cmp.Or(b.GetSlotId(), b.GetName(), "-")
}

func benchRate(v float64) string {
	if v <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

func benchMillis(v float64) string {
	if v <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f", v)
}

func benchPeakVRAM(b *v1.BenchmarkRun) string {
	if peak := b.GetHardware().GetGpuVramPeakBytes(); peak > 0 {
		return estimate.Human(peak)
	}
	for _, m := range b.GetMeasurements() {
		if m.GetKey() == estimate.DeviceUsedKey && m.GetBytes() > 0 {
			return estimate.Human(m.GetBytes())
		}
	}
	return "-"
}

func renderBenchmarkRun(w io.Writer, b *v1.BenchmarkRun) {
	fmt.Fprintf(w, "%s %s %s %s\n", b.GetId(), cmp.Or(b.GetName(), "-"), loud(b.GetKind()), loud(b.GetState()))
	rows := [][]string{}
	if t := b.GetOnline().GetTarget(); t != "" {
		target := t
		if b.GetOnline().GetDirect() {
			target += " (direct)"
		}
		rows = append(rows, []string{"target", target})
	}
	if b.GetSlotId() != "" {
		rows = append(rows, []string{"slot", b.GetSlotId()})
	}
	if b.GetInstanceId() != "" {
		rows = append(rows, []string{"instance", b.GetInstanceId()})
	}
	if b.GetRepo() != "" {
		model := b.GetRepo()
		if b.GetSourceId() != "" {
			model = b.GetSourceId() + "/" + model
		}
		if b.GetGroup() != "" {
			model += " " + b.GetGroup()
		}
		rows = append(rows, []string{"model", model})
	}
	if b.GetRuntimeId() != "" || b.GetInstallId() != "" {
		rt := strings.TrimSpace(b.GetRuntimeId() + " " + b.GetInstallId())
		rows = append(rows, []string{"runtime", rt})
	}
	if b.GetBuildCommit() != "" {
		rows = append(rows, []string{"commit", b.GetBuildCommit()})
	}
	if b.GetTaskId() != "" {
		rows = append(rows, []string{"task", b.GetTaskId()})
	}
	if len(b.GetTags()) > 0 {
		rows = append(rows, []string{"tags", strings.Join(b.GetTags(), ", ")})
	}
	if ws := b.GetEffectiveWarmupStrategy(); ws != "" && ws != "none" {
		parts := []string{ws}
		if b.GetWarmupRepetitionsExcluded() > 0 {
			parts = append(parts, fmt.Sprintf("%d reps excluded", b.GetWarmupRepetitionsExcluded()))
		}
		if b.GetWarmupDurationMsExecuted() > 0 {
			parts = append(parts, fmt.Sprintf("%d ms", b.GetWarmupDurationMsExecuted()))
		}
		rows = append(rows, []string{"warmup", strings.Join(parts, ", ")})
	}
	rows = append(rows,
		[]string{"created", when(b.GetCreatedAt(), time.RFC3339)},
		[]string{"started", when(b.GetStartedAt(), time.RFC3339)},
		[]string{"finished", when(b.GetFinishedAt(), time.RFC3339)},
	)
	if b.GetError() != "" {
		rows = append(rows, []string{"error", b.GetError()})
	}
	table(w, nil, rows)

	for _, warn := range b.GetWarnings() {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	renderReliabilityWarnings(w, b.GetReliabilityWarnings())

	if len(b.GetCandidateSnapshots()) > 0 {
		section(w, "online sweep candidates")
		var cRows [][]string
		for _, snap := range b.GetCandidateSnapshots() {
			startup := "-"
			if snap.GetStartupMs() > 0 {
				startup = fmt.Sprintf("%.2fs", float64(snap.GetStartupMs())/1000.0)
			}
			cRows = append(cRows, []string{
				snap.GetName(),
				orDash(snap.GetInstanceId()),
				orDash(snap.GetInstallId()),
				startup,
				orDash(joinPairs(snap.GetParams())),
				snap.GetError(),
			})
		}
		table(w, []string{"CANDIDATE", "INSTANCE", "INSTALL", "STARTUP", "PARAMS", "ERROR"}, cRows)
	}

	if prog := b.GetProgress(); prog != nil && b.GetState() == v1.BenchmarkState_BENCHMARK_STATE_RUNNING {
		section(w, "progress")
		pRows := [][]string{
			{"points", fmt.Sprintf("%d / %d", prog.GetCompletedPoints(), prog.GetTotalPoints())},
		}
		if prog.GetTotalRepetitions() > 0 {
			pRows = append(pRows, []string{"repetition", fmt.Sprintf("%d / %d", prog.GetCurrentRepetition(), prog.GetTotalRepetitions())})
		}
		if prog.GetCurrentPoint() != "" {
			pRows = append(pRows, []string{"current", prog.GetCurrentPoint()})
		}
		if len(prog.GetCurrentParams()) > 0 {
			pRows = append(pRows, []string{"params", joinPairs(prog.GetCurrentParams())})
		}
		pRows = append(pRows, []string{"elapsed", fmt.Sprintf("%.1fs", float64(prog.GetElapsedMs())/1000.0)})
		if prog.GetEstimatedRemainingMs() > 0 {
			pRows = append(pRows, []string{"eta", fmt.Sprintf("%.1fs remaining", float64(prog.GetEstimatedRemainingMs())/1000.0)})
		}
		table(w, nil, pRows)
	}

	if sum := b.GetSummary(); sum != nil {
		section(w, "summary")
		sRows := [][]string{
			{"decode", formatMetric(sum.GetDecodeTokensPerSecond(), "tok/s")},
			{"ms/token", formatMetric(sum.GetMsPerToken(), "ms")},
			{"prompt", formatMetric(sum.GetPromptTokensPerSecond(), "tok/s")},
			{"ttft", formatMetric(sum.GetTtftMs(), "ms")},
			{"trials", fmt.Sprintf("%d/%d succeeded", sum.GetTrialsSucceeded(), sum.GetTrialsTotal())},
		}
		if sum.GetDraftAcceptanceRate() > 0 {
			sRows = append(sRows, []string{"draft acceptance", fmt.Sprintf("%.1f%%", sum.GetDraftAcceptanceRate()*100)})
		}
		if sum.GetTokensPerVerifyCycle() > 0 {
			sRows = append(sRows, []string{"tokens/verify", fmt.Sprintf("%.2f", sum.GetTokensPerVerifyCycle())})
		}
		table(w, nil, sRows)
	}

	if rep := b.GetAffinityReport(); rep != nil {
		renderAffinityReport(w, rep)
	} else if aff := b.GetAffinity(); aff != nil {
		section(w, "affinity")
		table(w, nil, [][]string{{"requested", affinity.Summary(aff)}})
	}

	if len(b.GetParams()) > 0 {
		section(w, "params")
		table(w, nil, rowsOf(b.GetParams()))
	}

	if len(b.GetTrials()) > 0 {
		section(w, "trials")
		var tRows [][]string
		hasCtxKV := false
		for _, tr := range b.GetTrials() {
			if tr.GetContextCapacity() > 0 || tr.GetEffectiveKvBytes() > 0 {
				hasCtxKV = true
				break
			}
		}
		for _, tr := range b.GetTrials() {
			decode := benchRate(tr.GetDecodeTokensPerSecond())
			if tr.GetDecodeTpsStddev() > 0 && tr.GetDecodeTokensPerSecond() > 0 {
				decode = fmt.Sprintf("%.1f +/-%.1f", tr.GetDecodeTokensPerSecond(), tr.GetDecodeTpsStddev())
			}
			draft := "-"
			if tr.GetDraftOffered() > 0 {
				draft = fmt.Sprintf("%d/%d (%.0f%%)", tr.GetDraftAccepted(), tr.GetDraftOffered(), tr.GetDraftAcceptanceRate()*100)
			} else if tr.GetDraftAcceptanceRate() > 0 {
				draft = fmt.Sprintf("%.1f%%", tr.GetDraftAcceptanceRate()*100)
			}
			row := []string{
				tr.GetName(),
				strconv.FormatUint(uint64(tr.GetPromptTokens()), 10),
				strconv.FormatUint(uint64(tr.GetCompletionTokens()), 10),
				strconv.FormatUint(uint64(tr.GetDepthTokens()), 10),
			}
			if hasCtxKV {
				ctxStr := "-"
				if tr.GetContextCapacity() > 0 {
					ctxStr = strconv.FormatUint(uint64(tr.GetContextCapacity()), 10)
				}
				kvStr := "-"
				if tr.GetEffectiveKvBytes() > 0 {
					kvStr = estimate.Human(tr.GetEffectiveKvBytes())
				}
				row = append(row, ctxStr, kvStr)
			}
			row = append(row,
				benchMillis(tr.GetTtftMs()),
				benchRate(tr.GetPromptTokensPerSecond()),
				decode,
				benchMillis(tr.GetMsPerToken()),
				draft,
				orDash(joinPairs(tr.GetPointParams())),
				tr.GetError(),
			)
			tRows = append(tRows, row)
		}
		headers := []string{"TRIAL", "PROMPT", "GEN", "DEPTH"}
		if hasCtxKV {
			headers = append(headers, "CTX CAP", "KV EST")
		}
		headers = append(headers, "TTFT MS", "PROMPT T/S", "DECODE T/S", "MS/TOK", "DRAFT", "POINT PARAMS", "ERROR")
		table(w, headers, tRows)

		renderTrialDistributionsAndTelemetry(w, b.GetTrials())
	}

	if hw := b.GetHardware(); hw != nil {
		section(w, "hardware")
		var hRows [][]string
		if hw.GetGpuSampled() {
			utilStr := fmt.Sprintf("avg %.1f%% / peak %.1f%%", hw.GetGpuUtilAvgPct(), hw.GetGpuUtilPeakPct())
			if hw.GetGpuSamplesActive() > 0 && hw.GetGpuSamplesActive() < hw.GetGpuSamplesTotal() {
				utilStr = fmt.Sprintf("active %.1f%% / avg %.1f%% / peak %.1f%% (%d/%d active polls)",
					hw.GetGpuUtilActiveAvgPct(), hw.GetGpuUtilAvgPct(), hw.GetGpuUtilPeakPct(),
					hw.GetGpuSamplesActive(), hw.GetGpuSamplesTotal())
			}
			memStr := fmt.Sprintf("%.1f%%", hw.GetGpuMemUtilAvgPct())
			if hw.GetGpuSamplesActive() > 0 && hw.GetGpuSamplesActive() < hw.GetGpuSamplesTotal() {
				memStr = fmt.Sprintf("active %.1f%% / avg %.1f%%", hw.GetGpuMemUtilActiveAvgPct(), hw.GetGpuMemUtilAvgPct())
			}
			powerStr := fmt.Sprintf("%.1f W", hw.GetGpuPowerAvgWatts())
			if hw.GetGpuPowerActiveAvgWatts() > 0 && hw.GetGpuSamplesActive() < hw.GetGpuSamplesTotal() {
				powerStr = fmt.Sprintf("active %.1f W / avg %.1f W", hw.GetGpuPowerActiveAvgWatts(), hw.GetGpuPowerAvgWatts())
			}
			hRows = append(hRows,
				[]string{"gpu util", utilStr},
				[]string{"gpu mem util", memStr},
				[]string{"peak vram", estimate.Human(hw.GetGpuVramPeakBytes())},
				[]string{"gpu power", powerStr},
			)
			if hw.GetGpuTelemetrySource() != "" {
				hRows = append(hRows, []string{"gpu source", hw.GetGpuTelemetrySource()})
			}
			if hw.GetPciePeakGen() > 0 || hw.GetPciePeakWidth() > 0 {
				hRows = append(hRows, []string{"pcie peak link", formatPCIeLink(
					uint32Str(hw.GetPciePeakGen()),
					uint32Str(hw.GetPciePeakWidth()),
				)})
			}
			if hw.GetPcieSampled() || hw.GetPcieTxMbpsAvg() > 0 || hw.GetPcieRxMbpsAvg() > 0 || hw.GetPcieTxMbpsPeak() > 0 || hw.GetPcieRxMbpsPeak() > 0 {
				pcieStr := fmt.Sprintf("%.1f / %.1f MB/s", hw.GetPcieTxMbpsAvg(), hw.GetPcieRxMbpsAvg())
				if hw.GetPcieTxMbpsActiveAvg() > 0 || hw.GetPcieRxMbpsActiveAvg() > 0 {
					pcieStr = fmt.Sprintf("active %.1f / %.1f MB/s (avg %.1f / %.1f, peak %.1f / %.1f)",
						hw.GetPcieTxMbpsActiveAvg(), hw.GetPcieRxMbpsActiveAvg(),
						hw.GetPcieTxMbpsAvg(), hw.GetPcieRxMbpsAvg(),
						hw.GetPcieTxMbpsPeak(), hw.GetPcieRxMbpsPeak())
				} else if hw.GetPcieTxMbpsPeak() > 0 || hw.GetPcieRxMbpsPeak() > 0 {
					pcieStr = fmt.Sprintf("avg %.1f / %.1f MB/s (peak %.1f / %.1f)",
						hw.GetPcieTxMbpsAvg(), hw.GetPcieRxMbpsAvg(),
						hw.GetPcieTxMbpsPeak(), hw.GetPcieRxMbpsPeak())
				}
				if hw.GetPcieSource() != "" {
					pcieStr += " [" + hw.GetPcieSource() + "]"
				}
				hRows = append(hRows, []string{"pcie tx/rx", pcieStr})
			} else if reason := hw.GetPcieUnavailableReason(); reason != "" {
				hRows = append(hRows, []string{"pcie tx/rx", "unavailable: " + reason})
			}
		} else if reason := hw.GetPcieUnavailableReason(); reason != "" {
			hRows = append(hRows, []string{"pcie tx/rx", "unavailable: " + reason})
		}
		if hw.GetPerfSampled() {
			for _, k := range slices.Sorted(maps.Keys(hw.GetPerfCounters())) {
				hRows = append(hRows, []string{"perf " + k, formatCounterValue(hw.GetPerfCounters()[k])})
			}
		} else if reason := hw.GetPerfUnavailableReason(); reason != "" {
			hRows = append(hRows, []string{"perf", reason})
		}
		if n := hw.GetTelemetrySampleCount(); n > 0 {
			hRows = append(hRows, []string{"timeseries", fmt.Sprintf("%d samples (nebu bench telemetry %s)", n, b.GetId())})
		}
		if len(hRows) > 0 {
			table(w, nil, hRows)
		}
		if len(hw.GetPhases()) > 0 {
			section(w, "hardware phases")
			var pRows [][]string
			for _, ph := range hw.GetPhases() {
				dur := "-"
				if ph.GetDurationMs() > 0 {
					dur = fmt.Sprintf("%.2fs", float64(ph.GetDurationMs())/1000.0)
				}
				pcie := "-"
				if ph.GetPcieTxMbpsAvg() > 0 || ph.GetPcieRxMbpsAvg() > 0 {
					pcie = fmt.Sprintf("%.1f / %.1f MB/s", ph.GetPcieTxMbpsAvg(), ph.GetPcieRxMbpsAvg())
				}
				power := "-"
				if ph.GetGpuPowerAvgWatts() > 0 {
					power = fmt.Sprintf("%.1f W", ph.GetGpuPowerAvgWatts())
				}
				vram := "-"
				if ph.GetGpuVramPeakBytes() > 0 {
					vram = estimate.Human(ph.GetGpuVramPeakBytes())
				}
				pRows = append(pRows, []string{
					text.Enum(ph.GetPhase()),
					strconv.FormatUint(uint64(ph.GetSampleCount()), 10),
					dur,
					fmt.Sprintf("%.1f%%", ph.GetGpuUtilAvgPct()),
					fmt.Sprintf("%.1f%%", ph.GetGpuUtilPeakPct()),
					fmt.Sprintf("%.1f%%", ph.GetGpuMemUtilAvgPct()),
					vram,
					power,
					pcie,
				})
			}
			table(w, []string{"PHASE", "SAMPLES", "DURATION", "GPU UTIL", "PEAK UTIL", "MEM UTIL", "PEAK VRAM", "POWER", "PCIE TX/RX"}, pRows)
		}
		for _, warn := range hw.GetWarnings() {
			fmt.Fprintf(w, "warning: %s\n", warn)
		}
	}

	if len(b.GetMeasurements()) > 0 {
		section(w, "measurements")
		var mRows [][]string
		for _, m := range b.GetMeasurements() {
			mRows = append(mRows, []string{m.GetKey(), estimate.Human(m.GetBytes())})
		}
		table(w, []string{"KEY", "BYTES"}, mRows)
	}

	if len(b.GetProfileCounters()) > 0 {
		section(w, "profile counters")
		var cRows [][]string
		for _, c := range b.GetProfileCounters() {
			cRows = append(cRows, []string{
				orDash(c.GetCategory()),
				c.GetName(),
				formatCounterValue(c.GetValue()),
				orDash(c.GetUnit()),
				orDash(joinPairs(c.GetLabels())),
			})
		}
		table(w, []string{"CATEGORY", "NAME", "VALUE", "UNIT", "LABELS"}, cRows)
	}

	if pr := b.GetParity(); pr != nil {
		renderBenchmarkParity(w, pr)
	}

	if prov := b.GetProvenance(); prov != nil {
		renderBenchmarkProvenance(w, prov)
	}

	if diag := b.GetDiagnostics(); diag != nil {
		renderBenchmarkDiagnostics(w, diag)
	}
}

func renderTrialDistributionsAndTelemetry(w io.Writer, trials []*v1.BenchmarkTrial) {
	var statRows [][]string
	var hwRows [][]string
	for _, tr := range trials {
		st := tr.GetDecodeStats()
		metric := "decode"
		if st == nil {
			st = tr.GetPromptStats()
			metric = "prompt"
		}
		if st != nil && (st.GetMedian() > 0 || st.GetMin() > 0 || st.GetMax() > 0 || len(tr.GetSamplesTps()) > 0) {
			cvStr := "-"
			if st.GetCv() > 0 {
				cvStr = fmt.Sprintf("%.2f%%", st.GetCv()*100)
			}
			samplesStr := "-"
			if len(tr.GetSamplesTps()) > 0 {
				parts := make([]string, len(tr.GetSamplesTps()))
				for i, v := range tr.GetSamplesTps() {
					parts[i] = fmt.Sprintf("%.2f", v)
				}
				samplesStr = strings.Join(parts, ", ")
			}
			statRows = append(statRows, []string{
				tr.GetName(),
				metric,
				strconv.FormatUint(uint64(st.GetCount()), 10),
				benchRate(st.GetMedian()),
				benchRate(st.GetMin()),
				benchRate(st.GetMax()),
				benchMillis(st.GetStddev()),
				cvStr,
				samplesStr,
			})
		}

		hw := tr.GetHardware()
		aff := tr.GetAffinityReport()
		if hw != nil || aff != nil || tr.GetVramHeadroomBytes() > 0 || tr.GetEnergyJoulesPerToken() > 0 {
			utilStr, vramStr, headroomStr, pwrStr, energyStr, numaStr := "-", "-", "-", "-", "-", "-"
			if hw != nil && hw.GetGpuSampled() {
				util := hw.GetGpuUtilActiveAvgPct()
				if util <= 0 {
					util = hw.GetGpuUtilAvgPct()
				}
				utilStr = fmt.Sprintf("%.1f%%", util)
				if hw.GetGpuVramPeakBytes() > 0 {
					vramStr = estimate.Human(hw.GetGpuVramPeakBytes())
				}
				pwr := hw.GetGpuPowerActiveAvgWatts()
				if pwr <= 0 {
					pwr = hw.GetGpuPowerAvgWatts()
				}
				if pwr > 0 {
					pwrStr = fmt.Sprintf("%.1f W", pwr)
				}
			}
			if tr.GetVramHeadroomBytes() > 0 {
				headroomStr = estimate.Human(tr.GetVramHeadroomBytes())
			}
			if tr.GetEnergyJoulesPerToken() > 0 {
				energyStr = fmt.Sprintf("%.2f J/tok", tr.GetEnergyJoulesPerToken())
			}
			if aff != nil && aff.GetPeakRssBytes() > 0 {
				hasTargets := len(aff.GetTargetNodes()) > 0
				if hasTargets {
					numaStr = fmt.Sprintf("peak %s (%.1f%% local)", estimate.Human(aff.GetPeakRssBytes()), aff.GetPeakRssLocalRatio()*100)
					if aff.GetSteadyStateRssBytes() > 0 {
						numaStr += fmt.Sprintf(", steady %s (%.1f%%)", estimate.Human(aff.GetSteadyStateRssBytes()), aff.GetSteadyStateLocalRatio()*100)
					}
				} else {
					numaStr = fmt.Sprintf("peak %s", estimate.Human(aff.GetPeakRssBytes()))
					if aff.GetSteadyStateRssBytes() > 0 {
						numaStr += fmt.Sprintf(", steady %s", estimate.Human(aff.GetSteadyStateRssBytes()))
					}
				}
			}
			hwRows = append(hwRows, []string{tr.GetName(), utilStr, vramStr, headroomStr, pwrStr, energyStr, numaStr})
		}
	}
	if len(statRows) > 0 {
		section(w, "trial sample distributions")
		table(w, []string{"TRIAL", "METRIC", "N", "MEDIAN", "MIN", "MAX", "STDDEV", "CV", "SAMPLES"}, statRows)
	}
	if len(hwRows) > 0 {
		section(w, "trial hardware & residency")
		table(w, []string{"TRIAL", "GPU UTIL", "PEAK VRAM", "HEADROOM", "POWER", "ENERGY", "NUMA RESIDENCY"}, hwRows)
	}
}

func renderBenchmarkParity(w io.Writer, pr *v1.BenchmarkParityReport) {
	section(w, "slot parity")
	meta := [][]string{
		{"slot", cmp.Or(pr.GetSlotName(), pr.GetSlotId(), "-")},
		{"inherited", yes(pr.GetSlotInherited())},
	}
	table(w, nil, meta)
	var rows [][]string
	addGroup := func(status string, items []*v1.BenchmarkParitySetting) {
		for _, it := range items {
			rows = append(rows, []string{
				status,
				it.GetName(),
				orDash(it.GetValue()),
				orDash(it.GetSource()),
				orDash(it.GetBenchFlag()),
				orDash(it.GetReason()),
			})
		}
	}
	addGroup("inherited", pr.GetInherited())
	addGroup("overridden", pr.GetOverridden())
	addGroup("omitted", pr.GetOmitted())
	if len(rows) > 0 {
		table(w, []string{"STATUS", "SETTING", "VALUE", "SOURCE", "BENCH FLAG", "REASON"}, rows)
	}
}

func renderBenchmarkProvenance(w io.Writer, prov *v1.BenchmarkProvenance) {
	section(w, "provenance")
	var rows [][]string
	add := func(k, v string) {
		if v != "" {
			rows = append(rows, []string{k, v})
		}
	}
	add("slot name", prov.GetSlotName())
	add("executable", prov.GetExecutablePath())
	add("executable sha256", prov.GetExecutableSha256())
	add("runtime version", prov.GetRuntimeVersion())
	add("build id", prov.GetBuildId())
	add("build commit", prov.GetBuildCommit())
	add("build variant", prov.GetBuildVariant())
	if len(prov.GetBuildPatches()) > 0 {
		add("build patches", strings.Join(prov.GetBuildPatches(), ", "))
	}
	if len(prov.GetBuildVars()) > 0 {
		add("build vars", joinPairs(prov.GetBuildVars()))
	}
	add("model revision", prov.GetModelRevision())
	add("model commit", prov.GetModelCommit())
	add("model format", prov.GetModelFormat())
	if prov.GetModelBytes() > 0 {
		add("model size", estimate.Human(prov.GetModelBytes()))
	}
	add("weights sha256", prov.GetWeightsSha256())
	add("load mode", prov.GetEffectiveLoadMode())
	if len(prov.GetCommand()) > 0 {
		add("command", strings.Join(prov.GetCommand(), " "))
	}
	if len(prov.GetEnvOverrides()) > 0 {
		add("env overrides", joinPairs(prov.GetEnvOverrides()))
	}
	add("gpu driver", prov.GetGpuDriverVersion())
	if len(prov.GetGpuNames()) > 0 {
		add("gpus", strings.Join(prov.GetGpuNames(), ", "))
	}
	if prov.GetCpuModel() != "" || prov.GetCpuCores() > 0 || prov.GetCpuThreads() > 0 {
		cpuStr := prov.GetCpuModel()
		if prov.GetCpuCores() > 0 || prov.GetCpuThreads() > 0 {
			counts := fmt.Sprintf("%dc/%dt", prov.GetCpuCores(), prov.GetCpuThreads())
			if cpuStr != "" {
				cpuStr += " (" + counts + ")"
			} else {
				cpuStr = counts
			}
		}
		add("cpu", cpuStr)
	}
	add("numa", prov.GetNumaSummary())
	if len(prov.GetRuntimeDefaults()) > 0 {
		add("runtime defaults", joinPairs(prov.GetRuntimeDefaults()))
	}
	if len(rows) > 0 {
		table(w, nil, rows)
	}
}

func renderBenchmarkDiagnostics(w io.Writer, diag *v1.BenchmarkFailureDiagnostics) {
	section(w, "failure diagnostics")
	rows := [][]string{
		{"exit code", strconv.FormatInt(int64(diag.GetExitCode()), 10)},
	}
	if len(diag.GetCommand()) > 0 {
		rows = append(rows, []string{"command", strings.Join(diag.GetCommand(), " ")})
	}
	stdoutMeta := fmt.Sprintf("%d bytes", diag.GetStdoutBytes())
	if diag.GetStdoutTruncated() {
		stdoutMeta += " (truncated)"
	}
	stderrMeta := fmt.Sprintf("%d bytes", diag.GetStderrBytes())
	if diag.GetStderrTruncated() {
		stderrMeta += " (truncated)"
	}
	rows = append(rows, []string{"stdout size", stdoutMeta}, []string{"stderr size", stderrMeta})
	table(w, nil, rows)
	if diag.GetStdout() != "" {
		fmt.Fprintf(w, "\nstdout:\n%s\n", strings.TrimRight(diag.GetStdout(), "\n"))
	}
	if diag.GetStderr() != "" {
		fmt.Fprintf(w, "\nstderr:\n%s\n", strings.TrimRight(diag.GetStderr(), "\n"))
	}
}

func renderBenchmarkComparison(w io.Writer, c *v1.BenchmarkComparison) {
	base, cand := c.GetBaseline(), c.GetCandidate()
	table(w, nil, [][]string{
		{"baseline", benchIdentity(base)},
		{"candidate", benchIdentity(cand)},
		{"comparable", yes(c.GetComparable())},
		{"matched trials", strconv.FormatUint(uint64(c.GetMatchedTrialCount()), 10)},
		{"matched dims", orDash(strings.Join(c.GetMatchedDimensions(), ", "))},
		{"inconclusive", yes(c.GetInconclusive())},
	})

	for _, warn := range c.GetCompatibilityWarnings() {
		fmt.Fprintf(w, "compatibility warning: %s\n", warn)
	}
	if len(c.GetUnmatchedBaselineTrials()) > 0 {
		fmt.Fprintf(w, "unmatched baseline trials: %s\n", strings.Join(c.GetUnmatchedBaselineTrials(), ", "))
	}
	if len(c.GetUnmatchedCandidateTrials()) > 0 {
		fmt.Fprintf(w, "unmatched candidate trials: %s\n", strings.Join(c.GetUnmatchedCandidateTrials(), ", "))
	}
	renderReliabilityWarnings(w, c.GetReliabilityWarnings())

	section(w, "headline")
	baseDec, candDec, baseMs, candMs, basePrompt, candPrompt := matchedHeadlineMeans(c)
	vramDelta := formatSignedBytes(c.GetDeviceVramDeltaBytes())
	if !c.GetComparable() && c.GetDeviceVramDeltaBytes() == 0 {
		vramDelta = "-"
	}
	hRows := [][]string{
		{"decode speedup", formatSpeedup(c.GetDecodeSpeedup(), baseDec, candDec, "tok/s")},
		{"ms/token delta", formatSignedMillis(c.GetMsPerTokenDelta(), baseMs, candMs)},
		{"prompt speedup", formatSpeedup(c.GetPromptSpeedup(), basePrompt, candPrompt, "tok/s")},
		{"vram delta", vramDelta},
		{"install changed", yes(c.GetInstallChanged())},
		{"affinity changed", yes(c.GetAffinityChanged())},
	}
	if c.GetAffinityChanged() {
		hRows = append(hRows,
			[]string{"baseline affinity", affinity.Summary(base.GetAffinity())},
			[]string{"candidate affinity", affinity.Summary(cand.GetAffinity())},
		)
	}
	table(w, nil, hRows)

	if len(c.GetParamDiffs()) > 0 {
		section(w, "param diffs")
		var pRows [][]string
		for _, d := range c.GetParamDiffs() {
			pRows = append(pRows, []string{d.GetKey(), orDash(d.GetBaseline()), orDash(d.GetCandidate())})
		}
		table(w, []string{"PARAM", "BASELINE", "CANDIDATE"}, pRows)
	}

	if len(c.GetTrials()) > 0 {
		section(w, "trial diffs")
		var tRows [][]string
		for _, tr := range c.GetTrials() {
			acc := "-"
			if tr.GetBaselineAcceptance() > 0 || tr.GetCandidateAcceptance() > 0 {
				acc = fmt.Sprintf("%.1f%% -> %.1f%%", tr.GetBaselineAcceptance()*100, tr.GetCandidateAcceptance()*100)
			}
			sigStr := "-"
			switch {
			case tr.GetStatisticallySignificant():
				sigStr = fmt.Sprintf("yes (p=%.3f)", tr.GetPValue())
			case tr.GetOverlappingDistributions():
				sigStr = fmt.Sprintf("overlap (p=%.3f)", tr.GetPValue())
			case len(tr.GetReliabilityWarnings()) > 0:
				sigStr = "insufficient"
			}
			tRows = append(tRows, []string{
				tr.GetName(),
				benchRate(tr.GetBaselineDecodeTps()),
				benchRate(tr.GetCandidateDecodeTps()),
				formatShortSpeedup(tr.GetDecodeSpeedup()),
				formatSignedDelta(tr.GetMsPerTokenDelta(), tr.GetBaselineMsPerToken() > 0 && tr.GetCandidateMsPerToken() > 0),
				benchRate(tr.GetBaselinePromptTps()),
				benchRate(tr.GetCandidatePromptTps()),
				formatShortSpeedup(tr.GetPromptSpeedup()),
				sigStr,
				acc,
			})
		}
		table(w, []string{"TRIAL", "BASE DEC", "CAND DEC", "DEC SPEEDUP", "MS/TOK DELTA", "BASE PROMPT", "CAND PROMPT", "PROMPT SPEEDUP", "SIGNIFICANT", "DRAFT ACC"}, tRows)
	}
}

func renderReliabilityWarnings(w io.Writer, warnings []*v1.BenchmarkReliabilityWarning) {
	if len(warnings) == 0 {
		return
	}
	section(w, "reliability warnings")
	var rows [][]string
	for _, rw := range warnings {
		rows = append(rows, []string{
			strings.ToUpper(cmp.Or(rw.GetSeverity(), "info")),
			rw.GetCode(),
			orDash(rw.GetMetric()),
			rw.GetMessage(),
		})
	}
	table(w, []string{"SEVERITY", "CODE", "METRIC", "MESSAGE"}, rows)
}

func renderBenchmarkPreview(w io.Writer, p *v1.PreviewBenchmarkResponse) {
	fmt.Fprintf(w, "benchmark preview (%s)\n", loud(p.GetKind()))
	rows := [][]string{}
	if p.GetSlotName() != "" || p.GetSlotId() != "" {
		rows = append(rows, []string{"slot", cmp.Or(p.GetSlotName(), p.GetSlotId())})
	}
	if p.GetRuntimeId() != "" || p.GetInstallId() != "" {
		rows = append(rows, []string{"runtime", strings.TrimSpace(p.GetRuntimeId() + " " + p.GetInstallId())})
	}
	if p.GetBinary() != "" {
		rows = append(rows, []string{"binary", p.GetBinary()})
	}
	if len(p.GetDeviceIds()) > 0 {
		rows = append(rows, []string{"devices", strings.Join(p.GetDeviceIds(), ", ")})
	}
	if p.GetGpusBusy() {
		rows = append(rows, []string{"gpus busy", "yes"})
	}
	repText := fmt.Sprintf("%d total (varying/point)", p.GetTotalRepetitions())
	if p.GetRepetitionsPerPoint() > 0 && p.GetTotalPoints()*p.GetRepetitionsPerPoint() == p.GetTotalRepetitions() {
		repText = fmt.Sprintf("%d/point (%d total)", p.GetRepetitionsPerPoint(), p.GetTotalRepetitions())
	}
	rows = append(rows,
		[]string{"points", strconv.FormatUint(uint64(p.GetTotalPoints()), 10)},
		[]string{"repetitions", repText},
	)
	if p.GetEffectiveWarmupStrategy() != "" {
		rows = append(rows, []string{"warmup", p.GetEffectiveWarmupStrategy()})
	}
	if p.GetAffinity() != nil {
		rows = append(rows, []string{"affinity", affinity.Summary(p.GetAffinity())})
	}
	if rep := p.GetAffinityPreview(); rep != nil {
		if rep.GetTargetNodesRange() != "" {
			rows = append(rows, []string{"target nodes", rep.GetTargetNodesRange()})
		}
		if rep.GetTargetCpusRange() != "" {
			rows = append(rows, []string{"target cpus", rep.GetTargetCpusRange()})
		}
		if rep.GetTargetCacheDomainsRange() != "" {
			rows = append(rows, []string{"target ccds", rep.GetTargetCacheDomainsRange()})
		}
	}
	table(w, nil, rows)

	for _, warn := range p.GetWarnings() {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
	if len(p.GetCommands()) > 0 {
		section(w, "commands")
		for _, cmd := range p.GetCommands() {
			fmt.Fprintln(w, cmd)
		}
	} else if len(p.GetCommand()) > 0 {
		section(w, "command")
		fmt.Fprintln(w, strings.Join(p.GetCommand(), " "))
	}
	if len(p.GetEnvOverrides()) > 0 {
		section(w, "env overrides")
		table(w, nil, rowsOf(p.GetEnvOverrides()))
	}
	if len(p.GetEffectiveDefaults()) > 0 {
		section(w, "effective defaults")
		table(w, nil, rowsOf(p.GetEffectiveDefaults()))
	}
	if pr := p.GetParity(); pr != nil {
		renderBenchmarkParity(w, pr)
	}
	if len(p.GetPoints()) > 0 {
		section(w, "sweep points")
		var ptRows [][]string
		for _, pt := range p.GetPoints() {
			ctxStr := "-"
			if pt.GetContextCapacity() > 0 {
				ctxStr = strconv.FormatUint(uint64(pt.GetContextCapacity()), 10)
			}
			kvStr := "-"
			if pt.GetEffectiveKvBytes() > 0 {
				kvStr = estimate.Human(pt.GetEffectiveKvBytes())
			}
			ptRows = append(ptRows, []string{
				pt.GetName(),
				strconv.FormatUint(uint64(pt.GetRepetitions()), 10),
				ctxStr,
				kvStr,
				orDash(joinPairs(pt.GetParams())),
			})
		}
		table(w, []string{"POINT", "REPS", "CTX CAP", "KV EST", "PARAMS"}, ptRows)
	}
}

func renderBenchmarkRank(w io.Writer, r *v1.RankBenchmarksResponse) {
	fmt.Fprintf(w, "ranked benchmarks (objective=%s, evaluated=%d, passed=%d)\n",
		text.Enum(r.GetObjective()), r.GetTotalEvaluated(), len(r.GetRanked()))
	if len(r.GetRanked()) > 0 {
		section(w, "ranked configurations")
		var rows [][]string
		for _, cfg := range r.GetRanked() {
			ctxStr := "-"
			if cfg.GetContextCapacity() > 0 {
				ctxStr = strconv.FormatUint(uint64(cfg.GetContextCapacity()), 10)
			}
			hrStr := "-"
			if cfg.GetVramHeadroomBytes() > 0 {
				hrStr = estimate.Human(cfg.GetVramHeadroomBytes())
			}
			cvStr := "-"
			if cfg.GetMaxCv() > 0 {
				cvStr = fmt.Sprintf("%.2f%%", cfg.GetMaxCv()*100)
			}
			energyStr := "-"
			if cfg.GetEnergyJoulesPerToken() > 0 {
				energyStr = fmt.Sprintf("%.2f J/tok", cfg.GetEnergyJoulesPerToken())
			}
			rows = append(rows, []string{
				strconv.FormatUint(uint64(cfg.GetRank()), 10),
				cmp.Or(cfg.GetBenchmarkName(), cfg.GetBenchmarkId()),
				cfg.GetConfigKey(),
				fmt.Sprintf("%.3f", cfg.GetScore()),
				benchRate(cfg.GetDecodeTps()),
				benchRate(cfg.GetPrefillTps()),
				benchMillis(cfg.GetTtftMs()),
				energyStr,
				ctxStr,
				hrStr,
				cvStr,
				yes(cfg.GetReliable()),
			})
		}
		table(w, []string{"RANK", "BENCHMARK", "CONFIG", "SCORE", "DECODE T/S", "PROMPT T/S", "TTFT MS", "ENERGY", "CTX", "HEADROOM", "MAX CV", "RELIABLE"}, rows)
	}
	if len(r.GetRejected()) > 0 {
		section(w, "rejected configurations")
		var rows [][]string
		for _, cfg := range r.GetRejected() {
			rows = append(rows, []string{
				cmp.Or(cfg.GetBenchmarkName(), cfg.GetBenchmarkId()),
				cfg.GetConfigKey(),
				strings.Join(cfg.GetViolations(), "; "),
			})
		}
		table(w, []string{"BENCHMARK", "CONFIG", "VIOLATIONS"}, rows)
	}
}

func parseOnlineCandidates(items []string) ([]*v1.OnlineSweepCandidate, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := make([]*v1.OnlineSweepCandidate, 0, len(items))
	for i, raw := range items {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.HasPrefix(raw, "{") {
			var parsed struct {
				Name      string            `json:"name"`
				InstallID string            `json:"install_id"`
				Params    map[string]string `json:"params"`
				Args      string            `json:"args"`
			}
			if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
				return nil, fmt.Errorf("candidate[%d]: invalid JSON: %w", i, err)
			}
			out = append(out, &v1.OnlineSweepCandidate{
				Name:      parsed.Name,
				InstallId: parsed.InstallID,
				Params:    parsed.Params,
				Args:      parsed.Args,
			})
			continue
		}
		cand := &v1.OnlineSweepCandidate{Params: map[string]string{}}
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("candidate[%d]: expected key=value in %q", i, part)
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "name":
				cand.Name = v
			case "install", "install_id":
				cand.InstallId = v
			case "args":
				cand.Args = v
			default:
				cand.Params[k] = v
			}
		}
		if len(cand.Params) == 0 {
			cand.Params = nil
		}
		out = append(out, cand)
	}
	return out, nil
}

func parseKeyValueFlags(items []string, flagName string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, raw := range items {
		for _, part := range strings.Split(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			k, v, ok := strings.Cut(part, "=")
			if !ok || strings.TrimSpace(k) == "" {
				return nil, fmt.Errorf("%s %q: expected key=value", flagName, part)
			}
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func parseBenchRankObjective(s string) (v1.BenchmarkRankObjective, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "decode", "decode_tps", "benchmark_rank_objective_decode_tps":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_DECODE_TPS, nil
	case "prefill", "prefill_tps", "benchmark_rank_objective_prefill_tps":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_PREFILL_TPS, nil
	case "ttft", "ttft_ms", "benchmark_rank_objective_ttft_ms":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_TTFT_MS, nil
	case "energy", "energy_per_token", "benchmark_rank_objective_energy_per_token":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_ENERGY_PER_TOKEN, nil
	case "weighted", "benchmark_rank_objective_weighted":
		return v1.BenchmarkRankObjective_BENCHMARK_RANK_OBJECTIVE_WEIGHTED, nil
	default:
		return 0, fmt.Errorf("objective %q: expected decode_tps, prefill_tps, ttft_ms, energy_per_token, or weighted", s)
	}
}

func parseBenchExportFormat(s string) (v1.BenchmarkExportFormat, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "json", "benchmark_export_format_json":
		return v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON, nil
	case "zip", "benchmark_export_format_zip":
		return v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP, nil
	default:
		return 0, fmt.Errorf("format %q: expected json or zip", s)
	}
}

func benchIdentity(b *v1.BenchmarkRun) string {
	if b == nil {
		return "-"
	}
	parts := []string{b.GetId()}
	if b.GetName() != "" {
		parts = append(parts, b.GetName())
	}
	meta := []string{}
	if b.GetInstallId() != "" {
		meta = append(meta, "install="+b.GetInstallId())
	}
	if b.GetBuildCommit() != "" {
		meta = append(meta, "commit="+shortCommit(b.GetBuildCommit()))
	}
	if len(meta) > 0 {
		parts = append(parts, "("+strings.Join(meta, " ")+")")
	}
	return strings.Join(parts, " ")
}

func formatMetric(v float64, unit string) string {
	if v <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f %s", v, unit)
}

func formatCounterValue(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 3, 64)
}

func formatSpeedup(speedup, base, cand float64, unit string) string {
	if speedup <= 0 {
		return "-"
	}
	pct := (speedup - 1) * 100
	if base <= 0 && cand <= 0 {
		return fmt.Sprintf("%.2fx (%+.1f%%)", speedup, pct)
	}
	return fmt.Sprintf("%.2fx (%+.1f%%) [%.1f -> %.1f %s]", speedup, pct, base, cand, unit)
}

func formatShortSpeedup(speedup float64) string {
	if speedup <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2fx (%+.1f%%)", speedup, (speedup-1)*100)
}

func formatSignedMillis(delta, base, cand float64) string {
	if base <= 0 && cand <= 0 {
		if delta == 0 {
			return "-"
		}
		return fmt.Sprintf("%+.2f ms", delta)
	}
	if base <= 0 || cand <= 0 {
		return "-"
	}
	return fmt.Sprintf("%+.2f ms (%.2f -> %.2f)", delta, base, cand)
}

func formatSignedDelta(delta float64, valid bool) string {
	if !valid {
		return "-"
	}
	return fmt.Sprintf("%+.2f", delta)
}

func formatSignedBytes(delta int64) string {
	if delta == 0 {
		return "0 B"
	}
	if delta < 0 {
		return "-" + estimate.Human(uint64(-delta))
	}
	return "+" + estimate.Human(uint64(delta))
}

func uint32Str(v uint32) string {
	if v == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(v), 10)
}

func renderBenchmarkTelemetry(w io.Writer, resp *v1.GetBenchmarkTelemetryResponse) {
	ds := ""
	if resp.GetDownsampled() {
		ds = fmt.Sprintf(" (showing %d downsampled)", len(resp.GetSamples()))
	}
	fmt.Fprintf(w, "benchmark %s telemetry: %d samples%s\n", resp.GetBenchmarkId(), resp.GetTotalSamples(), ds)
	if len(resp.GetPhaseSpans()) > 0 {
		section(w, "phase spans")
		var spRows [][]string
		for _, sp := range resp.GetPhaseSpans() {
			spRows = append(spRows, []string{
				text.Enum(sp.GetPhase()),
				orDash(sp.GetTrialName()),
				fmt.Sprintf("%d ms", sp.GetStartOffsetMs()),
				fmt.Sprintf("%d ms", sp.GetEndOffsetMs()),
			})
		}
		table(w, []string{"PHASE", "TRIAL", "START", "END"}, spRows)
	}
	if len(resp.GetSamples()) == 0 {
		fmt.Fprintln(w, "no telemetry samples recorded")
		return
	}
	section(w, "samples")
	var rows [][]string
	for _, s := range resp.GetSamples() {
		phase := "-"
		if s.GetPhase() != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
			phase = text.Enum(s.GetPhase())
		}
		cpuStr := "-"
		if cpu := s.GetCpu(); cpu != nil && (cpu.GetUtilPct() > 0 || cpu.GetFreqMhz() > 0) {
			cpuStr = fmt.Sprintf("%.1f%%", cpu.GetUtilPct())
		}
		if len(s.GetGpus()) == 0 {
			rows = append(rows, []string{
				fmt.Sprintf("%.2fs", float64(s.GetOffsetMs())/1000.0),
				phase,
				"-", "-", "-", "-", "-", "-", "-", "-", cpuStr,
			})
			continue
		}
		for _, g := range s.GetGpus() {
			dev := cmp.Or(g.GetDeviceId(), strconv.FormatUint(uint64(g.GetDeviceIndex()), 10))
			pcieLink := orDash(formatPCIeLink(uint32Str(g.GetPcieGen()), uint32Str(g.GetPcieWidth())))
			pcieIO := "-"
			if g.GetPcieTxMbps() > 0 || g.GetPcieRxMbps() > 0 {
				pcieIO = fmt.Sprintf("%.1f/%.1f", g.GetPcieTxMbps(), g.GetPcieRxMbps())
			}
			rows = append(rows, []string{
				fmt.Sprintf("%.2fs", float64(s.GetOffsetMs())/1000.0),
				phase,
				dev,
				fmt.Sprintf("%.1f%%", g.GetGpuUtilPct()),
				estimate.Human(g.GetVramUsedBytes()),
				fmt.Sprintf("%.1fW", g.GetPowerWatts()),
				orDash(g.GetPstate()),
				fmt.Sprintf("%d/%d", g.GetSmClockMhz(), g.GetMemClockMhz()),
				pcieLink,
				pcieIO,
				cpuStr,
			})
		}
	}
	table(w, []string{"OFFSET", "PHASE", "GPU", "UTIL", "VRAM", "POWER", "PSTATE", "SM/MEM MHZ", "PCIE", "TX/RX MB/S", "CPU"}, rows)
}

func safeExportFilename(raw, fallback string) string {
	base := filepath.Base(strings.TrimSpace(raw))
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return fallback
	}
	return base
}

func matchedHeadlineMeans(c *v1.BenchmarkComparison) (baseDec, candDec, baseMs, candMs, basePrompt, candPrompt float64) {
	if c == nil || !c.GetComparable() {
		return 0, 0, 0, 0, 0, 0
	}
	if len(c.GetTrials()) == 0 {
		base, cand := c.GetBaseline(), c.GetCandidate()
		return base.GetSummary().GetDecodeTokensPerSecond(),
			cand.GetSummary().GetDecodeTokensPerSecond(),
			base.GetSummary().GetMsPerToken(),
			cand.GetSummary().GetMsPerToken(),
			base.GetSummary().GetPromptTokensPerSecond(),
			cand.GetSummary().GetPromptTokensPerSecond()
	}
	var decN, msN, promptN int
	for _, tr := range c.GetTrials() {
		if tr.GetBaselineDecodeTps() > 0 && tr.GetCandidateDecodeTps() > 0 {
			baseDec += tr.GetBaselineDecodeTps()
			candDec += tr.GetCandidateDecodeTps()
			decN++
		}
		if tr.GetBaselineMsPerToken() > 0 && tr.GetCandidateMsPerToken() > 0 {
			baseMs += tr.GetBaselineMsPerToken()
			candMs += tr.GetCandidateMsPerToken()
			msN++
		}
		if tr.GetBaselinePromptTps() > 0 && tr.GetCandidatePromptTps() > 0 {
			basePrompt += tr.GetBaselinePromptTps()
			candPrompt += tr.GetCandidatePromptTps()
			promptN++
		}
	}
	if decN > 0 {
		baseDec /= float64(decN)
		candDec /= float64(decN)
	}
	if msN > 0 {
		baseMs /= float64(msN)
		candMs /= float64(msN)
	}
	if promptN > 0 {
		basePrompt /= float64(promptN)
		candPrompt /= float64(promptN)
	}
	return baseDec, candDec, baseMs, candMs, basePrompt, candPrompt
}
