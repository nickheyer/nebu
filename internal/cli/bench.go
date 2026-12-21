package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/nickheyer/nebu/pkg/affinity"
	"github.com/nickheyer/nebu/pkg/estimate"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/text"
)

func benchCommands() command {
	return command{
		name:    "bench",
		summary: "run, sweep, inspect, and compare benchmarks",
		run:     runBenchList,
		local:   true,
		sub: []command{
			{name: "run", summary: "run an online prompt suite against a slot, instance, or route", run: runBenchRun},
			{name: "sweep", summary: "run an offline llama-bench parameter sweep", run: runBenchSweep},
			{name: "list", summary: "list benchmark runs", run: runBenchList, local: true},
			{name: "get", summary: "show one benchmark run with trials, hardware, and counters", run: runBenchGet, local: true},
			{name: "compare", summary: "compare a baseline and candidate benchmark run", run: runBenchCompare, local: true},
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
	sampleGPU := fs.Bool("sample-gpu", false, "poll GPU utilization, peak VRAM, power, and PCIe throughput via nvidia-smi")
	samplePerf := fs.Bool("sample-perf", false, "collect CPU hardware counters via Linux perf stat when permitted")
	sampleInterval := fs.String("sample-interval", "", "hardware telemetry polling interval, such as 500ms")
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

	req := &v1.RunBenchmarkRequest{
		Name: *name,
		Tags: tags,
		Online: &v1.OnlineBenchmarkSpec{
			Target:      target,
			Direct:      *direct,
			Cases:       cases,
			ProfilePath: *profilePath,
		},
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
	borrowSlot := fs.Bool("borrow-slot", false, "cleanly stop a running --slot before sweeping and relaunch it afterward")
	allowBusy := fs.Bool("allow-busy", false, "skip GPU occupancy preflight check and launch even when target GPUs are busy")
	fs.Var(&devices, "device", "target device ID, comma separated or repeatable")

	var promptTokens, genTokens, depths, ubatches, batches, threads, cpuMoE, gpuLayers, moeCache, extraArgs multi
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
	cacheTypeK := fs.String("cache-type-k", "", "KV cache K quantization type (-ctk)")
	cacheTypeV := fs.String("cache-type-v", "", "KV cache V quantization type (-ctv)")
	loadMode := fs.String("load-mode", "", "weight loading mode: auto, none, mmap, mlock, mmap+mlock, or dio (empty inherits from --slot)")
	var repeats u32
	fs.Var(&repeats, "repeats", "repetitions per sweep point (-r), up to 100")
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

	spec := &v1.OfflineSweepSpec{
		SourceId:    *source,
		Repo:        repoName,
		Group:       *group,
		RuntimeId:   *runtimeID,
		InstallId:   *installID,
		SlotId:      *slot,
		BorrowSlot:  *borrowSlot,
		AllowBusy:   *allowBusy,
		DeviceIds:   parseCSVStrings(devices),
		Affinity:    aff,
		Repetitions: uint32(repeats),
		FlashAttn:   *flashAttn,
		CacheTypeK:  *cacheTypeK,
		CacheTypeV:  *cacheTypeV,
		LoadMode:    *loadMode,
		ExtraArgs:   strings.TrimSpace(strings.Join(extraArgs, " ")),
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

	req := &v1.RunBenchmarkRequest{
		Name:     *name,
		Tags:     tags,
		Offline:  spec,
		Hardware: hw,
	}
	return e.executeBenchmark(ctx, req, *noWait)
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
	positional, err := e.parse(e.flags("bench compare"), args, 2, 2, "bench compare <baseline-id> <candidate-id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.benchmarks.CompareBenchmarks(ctx, connect.NewRequest(&v1.CompareBenchmarksRequest{
		BaselineId:  positional[0],
		CandidateId: positional[1],
	}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		renderBenchmarkComparison(w, resp.Msg.GetComparison())
	})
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
	rows = append(rows,
		[]string{"created", when(b.GetCreatedAt(), time.RFC3339)},
		[]string{"started", when(b.GetStartedAt(), time.RFC3339)},
		[]string{"finished", when(b.GetFinishedAt(), time.RFC3339)},
	)
	if b.GetError() != "" {
		rows = append(rows, []string{"error", b.GetError()})
	}
	table(w, nil, rows)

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
			tRows = append(tRows, []string{
				tr.GetName(),
				strconv.FormatUint(uint64(tr.GetPromptTokens()), 10),
				strconv.FormatUint(uint64(tr.GetCompletionTokens()), 10),
				strconv.FormatUint(uint64(tr.GetDepthTokens()), 10),
				benchMillis(tr.GetTtftMs()),
				benchRate(tr.GetPromptTokensPerSecond()),
				decode,
				benchMillis(tr.GetMsPerToken()),
				draft,
				orDash(joinPairs(tr.GetPointParams())),
				tr.GetError(),
			})
		}
		table(w, []string{"TRIAL", "PROMPT", "GEN", "DEPTH", "TTFT MS", "PROMPT T/S", "DECODE T/S", "MS/TOK", "DRAFT", "POINT PARAMS", "ERROR"}, tRows)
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
			if hw.GetPcieTxMbpsAvg() > 0 || hw.GetPcieRxMbpsAvg() > 0 || hw.GetPcieTxMbpsPeak() > 0 || hw.GetPcieRxMbpsPeak() > 0 {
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
				hRows = append(hRows, []string{"pcie tx/rx", pcieStr})
			}
		}
		if hw.GetPerfSampled() {
			for _, k := range slices.Sorted(maps.Keys(hw.GetPerfCounters())) {
				hRows = append(hRows, []string{"perf " + k, formatCounterValue(hw.GetPerfCounters()[k])})
			}
		} else if reason := hw.GetPerfUnavailableReason(); reason != "" {
			hRows = append(hRows, []string{"perf", reason})
		}
		if len(hRows) > 0 {
			table(w, nil, hRows)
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
}

func renderBenchmarkComparison(w io.Writer, c *v1.BenchmarkComparison) {
	base, cand := c.GetBaseline(), c.GetCandidate()
	table(w, nil, [][]string{
		{"baseline", benchIdentity(base)},
		{"candidate", benchIdentity(cand)},
	})

	section(w, "headline")
	hRows := [][]string{
		{"decode speedup", formatSpeedup(c.GetDecodeSpeedup(), base.GetSummary().GetDecodeTokensPerSecond(), cand.GetSummary().GetDecodeTokensPerSecond(), "tok/s")},
		{"ms/token delta", formatSignedMillis(c.GetMsPerTokenDelta(), base.GetSummary().GetMsPerToken(), cand.GetSummary().GetMsPerToken())},
		{"prompt speedup", formatSpeedup(c.GetPromptSpeedup(), base.GetSummary().GetPromptTokensPerSecond(), cand.GetSummary().GetPromptTokensPerSecond(), "tok/s")},
		{"vram delta", formatSignedBytes(c.GetDeviceVramDeltaBytes())},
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
			tRows = append(tRows, []string{
				tr.GetName(),
				benchRate(tr.GetBaselineDecodeTps()),
				benchRate(tr.GetCandidateDecodeTps()),
				formatShortSpeedup(tr.GetDecodeSpeedup()),
				formatSignedDelta(tr.GetMsPerTokenDelta(), tr.GetBaselineMsPerToken() > 0 && tr.GetCandidateMsPerToken() > 0),
				benchRate(tr.GetBaselinePromptTps()),
				benchRate(tr.GetCandidatePromptTps()),
				formatShortSpeedup(tr.GetPromptSpeedup()),
				acc,
			})
		}
		table(w, []string{"TRIAL", "BASE DEC", "CAND DEC", "DEC SPEEDUP", "MS/TOK DELTA", "BASE PROMPT", "CAND PROMPT", "PROMPT SPEEDUP", "DRAFT ACC"}, tRows)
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
	return fmt.Sprintf("%.2fx (%+.1f%%) [%.1f -> %.1f %s]", speedup, pct, base, cand, unit)
}

func formatShortSpeedup(speedup float64) string {
	if speedup <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2fx (%+.1f%%)", speedup, (speedup-1)*100)
}

func formatSignedMillis(delta, base, cand float64) string {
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
