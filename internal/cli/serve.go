package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/lotekrelay/nebu/internal/gateway"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func runRun(ctx context.Context, e *env, args []string) error {
	fs := e.flags("run")
	source := fs.String("source", "", "source id (default: first configured)")
	group := fs.String("group", "", "weight group, required when several are stored")
	runtimeID := fs.String("runtime", "", "runtime id, the first that accepts the format when empty")
	installID := fs.String("install", "", "install id, newest for the runtime when empty")
	name := fs.String("name", "", "public model name for the gateway")
	slot := fs.String("slot", "", "slot to run in, its name becomes the public name")
	span := fs.String("span", "", "mesh nodes the run may use, comma separated, which makes it a formation")
	shape := fs.String("shape", "", "formation shape: auto, chain, lockstep, relay, replicas, draft, or stages")
	profile := fs.String("profile", "", "planning profile: chat, agent, batch or auto")
	var params multi
	fs.Var(&params, "param", "runtime parameter as name=value. Repeatable. Overrides and updates the saved slot setting.")
	snapshot := fs.Bool("snapshot", false, "snapshot the process with CRIU once ready, later launches restoring it instead of starting cold")
	preview := fs.Bool("preview", false, "preview the launch command, resolved parameters, and memory plan without starting the model")
	readRoute := runRouteFlags(fs)
	positional, err := e.parse(fs, args, 0, 1, "run [repo] [flags] [--preview] [--snapshot] [--max-in-flight N] [--rps R] [--burst N] [--timeout D] [--upstream-timeout D] [--tool-server REF]... [--mutating-tools] [--idle-unload D]")
	if err != nil {
		return err
	}
	repoArg := ""
	if len(positional) > 0 {
		repoArg = positional[0]
	}
	if repoArg == "" && *runtimeID == "" && *slot == "" {
		return fmt.Errorf("run requires <repo> or --runtime/--slot for a model-less custom runtime")
	}
	paramMap, err := pairs(params, "param")
	if err != nil {
		return err
	}
	own := &v1.RunRequest{}
	if err := readRoute(own); err != nil {
		return err
	}
	// Copies the limits, profile, and idle window of the instance's own route onto a run
	route := func(req *v1.RunRequest) *v1.RunRequest {
		req.Policy, req.RouteProfile, req.IdleUnloadSeconds = own.GetPolicy(), own.GetRouteProfile(), own.GetIdleUnloadSeconds()
		return req
	}
	shapeValue, err := parseShape(*shape)
	if err != nil {
		return err
	}
	profileValue, err := parseProfile(*profile)
	if err != nil {
		return err
	}
	if *span != "" || *shape != "" || *profile != "" {
		if repoArg == "" {
			return fmt.Errorf("formations require <repo>")
		}
		sourceID, groupName, err := e.meshModel(ctx, *source, repoArg, *group)
		if err != nil {
			return err
		}
		req := route(&v1.RunRequest{SourceId: sourceID, Repo: repoArg, Group: groupName, RuntimeId: *runtimeID, InstallId: *installID, Name: *name, Params: paramMap, SlotId: *slot, Span: parseSpan(*span), Shape: shapeValue, Profile: profileValue})
		if *preview {
			resp, err := e.cl.mesh.PlanFormation(ctx, connect.NewRequest(&v1.PlanFormationRequest{Run: req}))
			if err != nil {
				return err
			}
			return e.print(resp.Msg, func(w io.Writer) {
				plan := resp.Msg.GetPlan()
				section(w, "formation plan")
				if plan.GetDetail() != "" {
					fmt.Fprintln(w, plan.GetDetail())
				}
				if mem := plan.GetMemory(); mem != nil {
					renderPlanDetails(w, mem)
				}
				candidateTable(w, plan)
			})
		}
		return e.runFormation(ctx, req)
	}
	var sourceID, groupName string
	if repoArg != "" {
		sourceID, groupName, err = e.storedModel(ctx, *source, repoArg, *group)
		if err != nil {
			return err
		}
	}
	req := route(&v1.RunRequest{SourceId: sourceID, Repo: repoArg, Group: groupName, RuntimeId: *runtimeID, InstallId: *installID, Name: *name, Params: paramMap, SlotId: *slot, Snapshot: *snapshot})
	if *preview {
		prev, err := e.cl.instances.PreviewRun(ctx, connect.NewRequest(&v1.PreviewRunRequest{Run: req}))
		if err != nil {
			return err
		}
		return e.print(prev.Msg, func(w io.Writer) { renderPreviewRun(w, prev.Msg) })
	}
	resp, err := e.cl.instances.Run(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	in := resp.Msg.GetInstance()
	e.text("instance %s %s on %s\n", in.GetId(), in.GetName(), in.GetRuntimeId())
	if plan := in.GetPlan(); plan != nil {
		e.text("plan %s\n", planLine(plan))
	}
	if _, err := e.follow(ctx, resp.Msg.GetTask().GetId()); err != nil {
		return err
	}
	final, err := e.cl.instances.GetInstance(ctx, connect.NewRequest(&v1.GetInstanceRequest{Id: in.GetId()}))
	if err != nil {
		return err
	}
	if st := final.Msg.GetInstance(); st.GetState() != v1.InstanceState_INSTANCE_STATE_READY {
		return fmt.Errorf("%s is %s: %s", in.GetName(), text.Enum(st.GetState()), st.GetError())
	}
	return e.print(final.Msg, func(w io.Writer) { fmt.Fprintf(w, "gateway %s/v1 model %s\n", e.gatewayBase(ctx), in.GetName()) })
}

func runPs(ctx context.Context, e *env, args []string) error {
	fs := e.flags("ps")
	all := fs.Bool("all", false, "include stopped and failed instances")
	if _, err := e.parse(fs, args, 0, 0, "ps [--all]"); err != nil {
		return err
	}
	resp, err := e.cl.instances.ListInstances(ctx, connect.NewRequest(&v1.ListInstancesRequest{RunningOnly: !*all}))
	if err != nil {
		return err
	}
	profile, err := e.cl.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, in := range resp.Msg.GetInstances() {
			detail := in.GetError()
			if len(in.GetTriage()) > 0 {
				detail = in.GetTriage()[0].GetSummary()
			}
			rows = append(rows, []string{in.GetId(), in.GetName(), loud(in.GetState()), in.GetRuntimeId(), strconv.Itoa(int(in.GetPid())), endpointText(in), measured(in, profile.Msg.GetProfile()), detail})
		}
		table(w, []string{"ID", "NAME", "STATE", "RUNTIME", "PID", "ENDPOINT", "DEVICE", "DETAIL"}, rows)
	})
}

// Prints every data parallel rank with its endpoint, mesh port, pid and health
func rankTable(w io.Writer, ranks []*v1.InstanceRank) {
	var rows [][]string
	for _, r := range ranks {
		port := "-"
		if r.GetPort() > 0 {
			port = strconv.Itoa(int(r.GetPort()))
		}
		rows = append(rows, []string{strconv.Itoa(int(r.GetRank())), r.GetEndpoint(), port, strconv.Itoa(int(r.GetPid())), yes(r.GetHealthy())})
	}
	table(w, []string{"RANK", "ENDPOINT", "MESH PORT", "PID", "HEALTHY"}, rows)
}

// The instance endpoint, with the count of data parallel ranks when it runs several
func endpointText(in *v1.Instance) string {
	if n := len(in.GetRanks()); n > 0 {
		return fmt.Sprintf("%s +%d ranks", in.GetEndpoint(), n-1)
	}
	return in.GetEndpoint()
}

// Device memory the host holds for the instance now, else what it measured at ready, else a dash
func measured(in *v1.Instance, profile *v1.HostProfile) string {
	if n := host.InstanceBytes(profile, in.GetId()); n > 0 {
		return estimate.Human(n)
	}
	for _, m := range in.GetMeasurements() {
		if m.GetKey() == estimate.DeviceUsedKey {
			return estimate.Human(m.GetBytes())
		}
	}
	return "-"
}

func runStop(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("stop"), args, 1, 1, "stop <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.StopInstance(ctx, connect.NewRequest(&v1.StopInstanceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "%s %s\n", resp.Msg.GetInstance().GetName(), text.Enum(resp.Msg.GetInstance().GetState()))
	})
}

func runStart(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("start"), args, 1, 1, "start <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.StartInstance(ctx, connect.NewRequest(&v1.StartInstanceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	in := resp.Msg.GetInstance()
	e.text("instance %s %s on %s\n", in.GetId(), in.GetName(), in.GetRuntimeId())
	if _, err := e.follow(ctx, resp.Msg.GetTask().GetId()); err != nil {
		return err
	}
	final, err := e.cl.instances.GetInstance(ctx, connect.NewRequest(&v1.GetInstanceRequest{Id: in.GetId()}))
	if err != nil {
		return err
	}
	if st := final.Msg.GetInstance(); st.GetState() != v1.InstanceState_INSTANCE_STATE_READY {
		return fmt.Errorf("%s is %s: %s", in.GetName(), text.Enum(st.GetState()), st.GetError())
	}
	return e.print(final.Msg, func(w io.Writer) { fmt.Fprintf(w, "gateway %s/v1 model %s\n", e.gatewayBase(ctx), in.GetName()) })
}

func runLogs(ctx context.Context, e *env, args []string) error {
	fs := e.flags("logs")
	follow := fs.Bool("follow", false, "keep streaming until the instance exits")
	tail := fs.Uint("tail", 200, "lines to start from, 0 for everything retained")
	positional, err := e.parse(fs, args, 1, 1, "logs <name|id> [--follow] [--tail N]")
	if err != nil {
		return err
	}
	stream, err := e.cl.instances.Logs(ctx, connect.NewRequest(&v1.LogsRequest{Id: positional[0], Follow: *follow, Tail: uint32(*tail)}))
	if err != nil {
		return err
	}
	defer stream.Close()
	for stream.Receive() {
		for _, line := range stream.Msg().GetLines() {
			fmt.Fprintln(e.out, line)
		}
	}
	return stream.Err()
}

func runShow(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("show"), args, 1, 1, "show <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.GetInstance(ctx, connect.NewRequest(&v1.GetInstanceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	profile, err := e.cl.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { renderInstance(w, resp.Msg.GetInstance(), profile.Msg.GetProfile()) })
}

func renderInstance(w io.Writer, in *v1.Instance, profile *v1.HostProfile) {
	fmt.Fprintf(w, "%s %s %s\n", in.GetId(), in.GetName(), loud(in.GetState()))
	rows := [][]string{
		{"model", in.GetSourceId() + "/" + in.GetRepo() + " " + in.GetGroup()},
		{"runtime", in.GetRuntimeId() + " install " + in.GetInstallId()},
		{"endpoint", in.GetEndpoint()},
		{"pid", strconv.Itoa(int(in.GetPid()))},
		{"device", measured(in, profile)},
		{"created", when(in.GetCreatedAt(), time.RFC3339)},
		{"ready", when(in.GetReadyAt(), time.RFC3339)},
		{"stopped", when(in.GetStoppedAt(), time.RFC3339)},
		{"relaunch on daemon start", yes(in.GetDesiredRunning())},
		{"task", in.GetTaskId()},
		{"chat template", templateText(in.GetTemplate())},
	}
	if inv := in.GetInventory(); inv != nil {
		rows = append(rows, []string{"serves", inventoryText(inv)})
	}
	if in.GetError() != "" {
		rows = append(rows, []string{"error", in.GetError()})
	}
	table(w, nil, rows)
	if len(in.GetRanks()) > 0 {
		section(w, "ranks")
		rankTable(w, in.GetRanks())
	}
	if plan := in.GetPlan(); plan != nil {
		section(w, "plan")
		renderPlanDetails(w, plan)
	}
	if alloc := in.GetAllocation(); alloc != nil {
		renderAllocation(w, alloc)
	}
	section(w, "params")
	table(w, nil, rowsOf(in.GetParams()))
	if len(in.GetMeasurements()) > 0 {
		section(w, "measurements")
		rows = nil
		for _, m := range in.GetMeasurements() {
			rows = append(rows, []string{m.GetKey(), estimate.Human(m.GetBytes()), m.GetLine()})
		}
		table(w, []string{"KEY", "BYTES", "LINE"}, rows)
	}
	if aff := in.GetAffinity(); aff != nil {
		renderAffinityReport(w, aff)
	}
	if len(in.GetTriage()) > 0 {
		section(w, "triage")
		for _, hit := range in.GetTriage() {
			fmt.Fprintf(w, "%s: %s\n  hint: %s\n", hit.GetId(), hit.GetSummary(), hit.GetHint())
			fmt.Fprintf(w, "  line: %s\n", hit.GetLine())
		}
	}
	section(w, "command")
	fmt.Fprintln(w, strings.Join(in.GetCommand(), " "))
}

func renderPreviewRun(w io.Writer, prev *v1.PreviewRunResponse) {
	if plan := prev.GetPlan(); plan != nil {
		section(w, "plan")
		renderPlanDetails(w, plan)
	}
	if len(prev.GetParams()) > 0 {
		section(w, "params")
		table(w, nil, rowsOf(prev.GetParams()))
	}
	section(w, "command")
	fmt.Fprintln(w, strings.Join(prev.GetCommand(), " "))
}

func renderPlanDetails(w io.Writer, plan *v1.MemoryPlan) {
	fmt.Fprintln(w, planLine(plan))
	if len(plan.GetDeviceExpertLayers()) > 0 || len(plan.GetHostExpertLayers()) > 0 {
		var expertRows [][]string
		if dev := plan.GetDeviceExpertLayers(); len(dev) > 0 {
			expertRows = append(expertRows, []string{"device expert layers", fmt.Sprintf("%s (%d)", formatLayerRanges(dev), len(dev))})
		}
		if host := plan.GetHostExpertLayers(); len(host) > 0 {
			expertRows = append(expertRows, []string{"host expert layers", fmt.Sprintf("%s (%d)", formatLayerRanges(host), len(host))})
		}
		table(w, nil, expertRows)
	}
	paramRows := placementParamRows(plan)
	if len(paramRows) > 0 {
		table(w, []string{"PLACEMENT PARAM", "REQUESTED", "EFFECTIVE", "RECOMMENDED"}, paramRows)
	}
}

func placementParamRows(plan *v1.MemoryPlan) [][]string {
	req := plan.GetRequestedParams()
	rec := plan.GetRecommendedParams()
	eff := plan.GetEffectiveParams()
	if len(eff) == 0 {
		eff = plan.GetParams()
	}
	keys := map[string]bool{}
	for k := range rec {
		keys[k] = true
	}
	for k := range req {
		if _, isRec := rec[k]; isRec || k == "n_cpu_moe" || k == "n_gpu_layers" || k == "cpu_moe" || k == "n_ctx" || k == "kv_offload" || k == "moe_cache_mib" {
			keys[k] = true
		}
	}
	if len(keys) == 0 {
		return nil
	}
	var rows [][]string
	show := false
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		rq, ef, rc := req[k], eff[k], rec[k]
		if rq != "" || (rc != "" && ef != rc) {
			show = true
		}
		rows = append(rows, []string{k, orDash(rq), orDash(ef), orDash(rc)})
	}
	if !show {
		return nil
	}
	return rows
}

func renderAllocation(w io.Writer, alloc *v1.AllocationComparison) {
	section(w, "allocation")
	if alloc.GetSummary() != "" {
		fmt.Fprintln(w, alloc.GetSummary())
	}
	var rows [][]string
	add := func(label string, d *v1.AllocationDelta) {
		if d == nil {
			return
		}
		errText := "-"
		if d.GetEstimatedBytes() > 0 {
			errText = fmt.Sprintf("%+.1f%%", d.GetErrorPercent())
		}
		rows = append(rows, []string{label, estimate.Human(d.GetEstimatedBytes()), estimate.Human(d.GetMeasuredBytes()), formatSignedBytesDelta(d.GetDeltaBytes()), errText})
	}
	add("device total", alloc.GetDeviceTotal())
	add("host total", alloc.GetHostTotal())
	add("device weights", alloc.GetDeviceWeights())
	add("host weights", alloc.GetHostWeights())
	add("device cache", alloc.GetDeviceCache())
	add("host cache", alloc.GetHostCache())
	add("device compute", alloc.GetDeviceCompute())
	for _, d := range alloc.GetDetails() {
		add(d.GetKey(), d)
	}
	if len(rows) > 0 {
		table(w, []string{"CATEGORY", "ESTIMATED", "MEASURED", "DELTA", "ERROR"}, rows)
	}
	if alloc.GetWeightsMismatch() {
		fmt.Fprintln(w, "warning: measured weight allocation diverges from planned placement")
	}
}

func formatSignedBytesDelta(delta int64) string {
	if delta < 0 {
		return "-" + estimate.Human(uint64(-delta))
	}
	return "+" + estimate.Human(uint64(delta))
}

func formatLayerRanges(layers []int32) string {
	if len(layers) == 0 {
		return ""
	}
	sorted := slices.Clone(layers)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var parts []string
	start, prev := sorted[0], sorted[0]
	flush := func() {
		if start == prev {
			parts = append(parts, strconv.Itoa(int(start)))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
	}
	for _, cur := range sorted[1:] {
		if cur == prev+1 {
			prev = cur
			continue
		}
		flush()
		start, prev = cur, cur
	}
	flush()
	return strings.Join(parts, ",")
}

// renderAffinityReport prints process CPU, CCD, and NUMA placement details and warnings.
func renderAffinityReport(w io.Writer, aff *v1.AffinityReport) {
	section(w, "affinity")
	affRows := [][]string{
		{"requested", affinity.Summary(aff.GetRequested())},
		{"achieved", yes(aff.GetAchieved())},
		{"target nodes", orDash(affinity.FormatList(aff.GetTargetNodes()))},
	}
	if len(aff.GetTargetCacheDomains()) > 0 {
		affRows = append(affRows, []string{"target cache domains", affinity.FormatList(aff.GetTargetCacheDomains())})
	}
	affRows = append(affRows,
		[]string{"target cpus", orDash(affinity.FormatList(aff.GetTargetCpus()))},
		[]string{"cpu applied", yes(aff.GetCpuAffinityApplied())},
		[]string{"memory applied", yes(aff.GetMemoryPolicyApplied())},
		[]string{"observed cpus", orDash(aff.GetObservedCpus())},
		[]string{"observed policy", orDash(aff.GetObservedMemoryPolicy())},
	)
	hasTargets := len(aff.GetTargetNodes()) > 0
	if hasTargets && len(aff.GetMemoryNodes()) > 0 {
		affRows = append(affRows, []string{"local memory", fmt.Sprintf("%.1f%% (anon %.1f%%)", aff.GetLocalMemoryRatio()*100, aff.GetLocalAnonRatio()*100)})
	}
	if aff.GetPeakRssBytes() > 0 {
		var details []string
		if hasTargets {
			details = append(details, fmt.Sprintf("%.1f%% local", aff.GetPeakRssLocalRatio()*100))
			if aff.GetMinLocalRatioAfterWarmup() > 0 {
				details = append(details, fmt.Sprintf("min post-warmup %.1f%%", aff.GetMinLocalRatioAfterWarmup()*100))
			}
		}
		if aff.GetResidencySamples() > 0 {
			details = append(details, fmt.Sprintf("%d samples", aff.GetResidencySamples()))
		}
		peakStr := estimate.Human(aff.GetPeakRssBytes())
		if len(details) > 0 {
			peakStr += " (" + strings.Join(details, ", ") + ")"
		}
		affRows = append(affRows, []string{"peak rss", peakStr})
	}
	if aff.GetSteadyStateRssBytes() > 0 {
		steadyStr := estimate.Human(aff.GetSteadyStateRssBytes())
		if hasTargets {
			steadyStr = fmt.Sprintf("%s (%.1f%% local)", steadyStr, aff.GetSteadyStateLocalRatio()*100)
		}
		affRows = append(affRows, []string{"steady-state rss", steadyStr})
	}
	if aff.GetDetail() != "" {
		affRows = append(affRows, []string{"detail", aff.GetDetail()})
	}
	table(w, nil, affRows)
	if len(aff.GetMemoryNodes()) > 0 {
		steadyByNode := map[uint32]*v1.NumaMemory{}
		for _, nm := range aff.GetSteadyStateMemoryNodes() {
			steadyByNode[nm.GetNode()] = nm
		}
		var memRows [][]string
		for _, nm := range aff.GetMemoryNodes() {
			row := []string{strconv.FormatUint(uint64(nm.GetNode()), 10), estimate.Human(nm.GetBytes()), estimate.Human(nm.GetAnonBytes()), estimate.Human(nm.GetFileBytes())}
			if len(steadyByNode) > 0 {
				if sn := steadyByNode[nm.GetNode()]; sn != nil {
					row = append(row, estimate.Human(sn.GetBytes()))
				} else {
					row = append(row, "-")
				}
			}
			memRows = append(memRows, row)
		}
		headers := []string{"NUMA NODE", "TOTAL", "ANON", "FILE"}
		if len(steadyByNode) > 0 {
			headers = append(headers, "STEADY-STATE")
		}
		table(w, headers, memRows)
	}
	for _, warn := range aff.GetWarnings() {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

// One line of what a launch serves: context, quantization, accelerator, modalities and throughput class
func inventoryText(inv *v1.RuntimeInventory) string {
	parts := []string{}
	if inv.GetContextLength() > 0 {
		parts = append(parts, fmt.Sprintf("context %d", inv.GetContextLength()))
	}
	if inv.GetQuantization() != "" {
		parts = append(parts, inv.GetQuantization())
	}
	if inv.GetAccelerator() != "" {
		parts = append(parts, "on "+inv.GetAccelerator())
	}
	if len(inv.GetModalities()) > 0 {
		parts = append(parts, strings.Join(inv.GetModalities(), "+"))
	}
	if inv.GetThroughputClass() != "" {
		parts = append(parts, inv.GetThroughputClass())
	}
	return strings.Join(parts, ", ")
}

func runAdaptersList(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("adapters list"), args, 1, 1, "adapters list <instance>")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.ListAdapters(ctx, connect.NewRequest(&v1.ListAdaptersRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, a := range resp.Msg.GetAdapters() {
			rows = append(rows, []string{a.GetName(), a.GetPath()})
		}
		table(w, []string{"NAME", "PATH"}, rows)
	})
}

func runAdaptersLoad(ctx context.Context, e *env, args []string) error {
	fs := e.flags("adapters load")
	path := fs.String("path", "", "the adapter's file or directory on the daemon's host, empty for one loaded at launch")
	positional, err := e.parse(fs, args, 2, 2, "adapters load <instance> <name> [--path P]")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.LoadAdapter(ctx, connect.NewRequest(&v1.LoadAdapterRequest{Id: positional[0], Name: positional[1], Path: *path}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "%s loaded on %s\n", positional[1], resp.Msg.GetInstance().GetName())
	})
}

func runAdaptersUnload(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("adapters unload"), args, 2, 2, "adapters unload <instance> <name>")
	if err != nil {
		return err
	}
	resp, err := e.cl.instances.UnloadAdapter(ctx, connect.NewRequest(&v1.UnloadAdapterRequest{Id: positional[0], Name: positional[1]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "%s unloaded from %s\n", positional[1], resp.Msg.GetInstance().GetName())
	})
}

func runSwap(ctx context.Context, e *env, args []string) error {
	fs := e.flags("swap")
	source := fs.String("source", "", "source id (default: first configured)")
	group := fs.String("group", "", "weight group, required when several are stored")
	runtimeID := fs.String("runtime", "", "runtime id, the slot default or the first that accepts the format when empty")
	installID := fs.String("install", "", "install id, newest for the runtime when empty")
	drainFirst := fs.Bool("drain-first", false, "stop the old instance before starting the new one even when both fit")
	var canaryPercent, canarySeconds, canaryStep, canaryRegression u32
	fs.Var(&canaryPercent, "canary-percent", "initial canary traffic `percent`, from 1 to 99. Set 0 to disable the canary.")
	fs.Var(&canarySeconds, "canary-seconds", "canary step duration in `seconds` before increasing traffic, completing the swap or rolling back")
	fs.Var(&canaryStep, "canary-step-percent", "traffic `percent` added after each successful canary step. Set 0 for a single step.")
	fs.Var(&canaryRegression, "canary-max-regression-percent", "allowed regression in error rate and objective attainment, in percentage `points`, and in mean TTFT and TPOT, in percent (default 10)")
	var params multi
	fs.Var(&params, "param", "runtime parameter as name=value. Repeatable. Overrides and updates the saved slot setting.")
	positional, err := e.parse(fs, args, 2, 2, "swap <slot> <repo> [flags] [--canary-percent N --canary-seconds N [--canary-step-percent N] [--canary-max-regression-percent N]]")
	if err != nil {
		return err
	}
	paramMap, err := pairs(params, "param")
	if err != nil {
		return err
	}
	var bound *uint32
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "canary-max-regression-percent" {
			bound = proto.Uint32(uint32(canaryRegression))
		}
	})
	if canaryPercent == 0 && (canarySeconds > 0 || canaryStep > 0 || bound != nil) {
		return errors.New("--canary-seconds, --canary-step-percent and --canary-max-regression-percent require --canary-percent")
	}
	sourceID, groupName, err := e.storedModel(ctx, *source, positional[1], *group)
	if err != nil {
		return err
	}
	run := &v1.RunRequest{SourceId: sourceID, Repo: positional[1], Group: groupName, RuntimeId: *runtimeID, InstallId: *installID, Params: paramMap}
	resp, err := e.cl.slots.Swap(ctx, connect.NewRequest(&v1.SwapRequest{
		SlotId: positional[0], Run: run, DrainFirst: *drainFirst,
		CanaryPercent: uint32(canaryPercent), CanarySeconds: uint32(canarySeconds), CanaryStepPercent: uint32(canaryStep), CanaryMaxRegressionPercent: bound,
	}))
	if err != nil {
		return err
	}
	e.text("slot %s %s\n", resp.Msg.GetSlot().GetName(), text.Enum(resp.Msg.GetSlot().GetState()))
	if _, err := e.follow(ctx, resp.Msg.GetTask().GetId()); err != nil {
		return err
	}
	final, err := e.cl.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: resp.Msg.GetSlot().GetId()}))
	if err != nil {
		return err
	}
	s := final.Msg.GetSlot()
	if s.GetState() != v1.SlotState_SLOT_STATE_READY {
		return fmt.Errorf("slot %s is %s: %s", s.GetName(), text.Enum(s.GetState()), s.GetError())
	}
	return e.print(final.Msg, func(w io.Writer) {
		fmt.Fprintf(w, "gateway %s/v1 model %s serves %s\n", e.gatewayBase(ctx), s.GetName(), modelText(s.GetRequest()))
	})
}

func runSlotsList(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("slots list"), args, 0, 0, "slots list"); err != nil {
		return err
	}
	resp, err := e.cl.slots.ListSlots(ctx, connect.NewRequest(&v1.ListSlotsRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { slotsTable(w, resp.Msg.GetSlots(), slotNames(resp.Msg.GetSlots())) })
}

// Prints slots as a table, naming the slot each alias inherits from out of every slot the daemon holds
func (e *env) printSlots(ctx context.Context, msg proto.Message, list ...*v1.Slot) error {
	all, err := e.cl.slots.ListSlots(ctx, connect.NewRequest(&v1.ListSlotsRequest{}))
	if err != nil {
		return err
	}
	return e.print(msg, func(w io.Writer) { slotsTable(w, list, slotNames(all.Msg.GetSlots())) })
}

// Every slot's name by its id
func slotNames(list []*v1.Slot) map[string]string {
	out := make(map[string]string, len(list))
	for _, s := range list {
		out[s.GetId()] = s.GetName()
	}
	return out
}

func slotsTable(w io.Writer, list []*v1.Slot, names map[string]string) {
	var rows [][]string
	for _, s := range list {
		budget, devices := "-", "all"
		if s.GetMemoryBytes() > 0 {
			budget = estimate.Human(s.GetMemoryBytes())
		}
		if len(s.GetDeviceIds()) > 0 {
			devices = strings.Join(s.GetDeviceIds(), ",")
		}
		rows = append(rows, []string{s.GetId(), s.GetName(), aliasText(s, names), loud(s.GetState()), modelText(s.GetRequest()), s.GetInstanceId(), placementText(s.GetPlacement()), affinity.Summary(s.GetAffinity()), devices, budget, poolMemoryText(s.GetPoolBytes()), policyText(s.GetPolicy()), profileText(s.GetProfile()), s.GetError()})
	}
	table(w, []string{"ID", "NAME", "ALIASES", "STATE", "MODEL", "INSTANCE", "PLACEMENT", "AFFINITY", "DEVICES", "BUDGET", "POOL CAPS", "LIMITS", "PROFILE", "ERROR"}, rows)
}

// The slot's aliases, one inheriting as name=slot, the slot by name when the daemon holds it
func aliasText(s *v1.Slot, names map[string]string) string {
	if len(s.GetAliases()) == 0 {
		return "-"
	}
	out := make([]string, 0, len(s.GetAliases()))
	for _, a := range s.GetAliases() {
		from := a.GetInheritSlotId()
		if from == "" {
			out = append(out, a.GetName())
			continue
		}
		if name, ok := names[from]; ok {
			from = name
		}
		out = append(out, a.GetName()+"="+from)
	}
	return strings.Join(out, ",")
}

// Pool caps as pool=size in pool order, a dash for none
func poolMemoryText(caps map[string]uint64) string {
	if len(caps) == 0 {
		return "-"
	}
	out := make([]string, 0, len(caps))
	for _, pool := range slices.Sorted(maps.Keys(caps)) {
		out = append(out, pool+"="+estimate.Human(caps[pool]))
	}
	return strings.Join(out, ",")
}

// Reads pool=size caps, each flag value one or more comma separated, an empty value giving none
func parsePoolMemory(items []string) (map[string]uint64, error) {
	out := map[string]uint64{}
	for _, item := range items {
		for _, pair := range strings.Split(item, ",") {
			if strings.TrimSpace(pair) == "" {
				continue
			}
			pool, size, ok := strings.Cut(strings.TrimSpace(pair), "=")
			if !ok || pool == "" {
				return nil, fmt.Errorf("pool-memory %q: expected pool=size", pair)
			}
			if _, twice := out[pool]; twice {
				return nil, fmt.Errorf("pool-memory: pool %q is given twice", pool)
			}
			n, err := parseMemory(size)
			if err != nil {
				return nil, fmt.Errorf("pool-memory %s: %w", pool, err)
			}
			if n == 0 {
				return nil, fmt.Errorf("pool-memory %q: a cap is above zero, leave the pool out to lift its cap", pair)
			}
			out[pool] = n
		}
	}
	return out, nil
}

// Reads an alias flag value, name or name=slot, reporting whether it named the slot to inherit from
func parseAlias(v string) (*v1.SlotAlias, bool) {
	name, from, inherits := strings.Cut(v, "=")
	return &v1.SlotAlias{Name: strings.TrimSpace(name), InheritSlotId: strings.TrimSpace(from)}, inherits
}

func parsePlacement(s string) (v1.Placement, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return v1.Placement_PLACEMENT_UNSPECIFIED, nil
	case "device", "gpu":
		return v1.Placement_PLACEMENT_DEVICE, nil
	case "host", "ram", "cpu":
		return v1.Placement_PLACEMENT_HOST, nil
	}
	return v1.Placement_PLACEMENT_UNSPECIFIED, fmt.Errorf("placement %q: one of auto, device, host", s)
}

func placementText(p v1.Placement) string {
	switch p {
	case v1.Placement_PLACEMENT_DEVICE:
		return "device"
	case v1.Placement_PLACEMENT_HOST:
		return "host"
	}
	return "auto"
}

func modelText(req *v1.RunRequest) string {
	if req == nil {
		return "-"
	}
	return req.GetRepo() + ":" + req.GetGroup()
}

// Defines slot flags and returns a function to read parsed values
func slotFlags(fs *flag.FlagSet) (*v1.UpdateSlotRequest, func() error) {
	req := &v1.UpdateSlotRequest{}
	var devices, params, aliases, poolMemory multi
	var position uint
	fs.Var(&devices, "device", "device id from nebu host, or node/device for one on another member, repeatable, all devices here when none")
	fs.Var(&aliases, "alias", "extra name for the slot as name, or name=slot to take that slot's limits and tools, repeatable")
	memory := fs.String("memory", "", "the most memory a run takes per pool, such as 8GiB, whole pools when empty")
	fs.Var(&poolMemory, "pool-memory", "the most memory a run takes from one pool as pool=size, node/pool=size for one on another member, repeatable or comma separated")
	placement := fs.String("placement", "", "placement: device, host, or auto (device first, then host)")
	cpuPolicy := fs.String("cpu-policy", "", "process CPU affinity policy: none, gpu-local, or all")
	memPolicy := fs.String("memory-policy", "", "process NUMA memory policy: none, bind, preferred, or interleave")
	physCores := fs.Bool("physical-cores-only", false, "restrict CPU affinity to one logical CPU per physical core")
	numaNode := fs.String("numa-node", "", "target NUMA node(s): auto (from GPU PCIe locality), or node ID/list such as 0 or 0,1")
	cacheDomains := fs.String("cache-domains", "", "target L3/CCD cache domain(s) within NUMA node(s), such as 0 or 0-3")
	affStrict := fs.Bool("affinity-strict", false, "fail launch if requested CPU affinity or NUMA memory policy cannot be applied")
	fs.StringVar(&req.RuntimeId, "runtime", "", "runtime the slot launches models with")
	fs.StringVar(&req.InstallId, "install", "", "install of the runtime the slot launches, from nebu runtimes installs, the runtime's newest when empty")
	fs.UintVar(&position, "position", 0, "place in the slot list, one based, last when 0")
	fs.Var(&params, "param", "runtime param the slot launches with as name=value, repeatable")
	fs.StringVar(&req.Args, "args", "", "extra words for the server command, split like a shell, with templates such as {{.Name}}, {{.Port}}, {{.Model}}, {{.Params.n_ctx}}, {{env \"KEY\"}}")
	policy, limits := policyFlags(fs)
	req.Policy = policy
	profile, readProfile := profileFlags(fs)
	req.Profile = profile
	return req, func() error {
		if err := readProfile(); err != nil {
			return err
		}
		req.Position = uint32(position)
		var err error
		if req.Placement, err = parsePlacement(*placement); err != nil {
			return err
		}
		aff := &v1.Affinity{PhysicalCoresOnly: *physCores, NumaNode: *numaNode, CacheDomains: *cacheDomains, Strict: *affStrict}
		if aff.CpuPolicy, err = affinity.ParseCPUPolicy(*cpuPolicy); err != nil {
			return err
		}
		if aff.MemoryPolicy, err = affinity.ParseMemoryPolicy(*memPolicy); err != nil {
			return err
		}
		if err := affinity.Validate(aff); err != nil {
			return err
		}
		req.Affinity = affinity.Normalize(aff)
		if req.MemoryBytes, err = parseMemory(*memory); err != nil {
			return err
		}
		if req.PoolBytes, err = parsePoolMemory(poolMemory); err != nil {
			return err
		}
		if req.Params, err = pairs(params, "param"); err != nil {
			return err
		}
		for _, d := range devices {
			if d != "" {
				req.DeviceIds = append(req.DeviceIds, d)
			}
		}
		for _, a := range aliases {
			if alias, _ := parseAlias(a); alias.GetName() != "" {
				req.Aliases = append(req.Aliases, alias)
			}
		}
		return limits()
	}
}

func runSlotsCreate(ctx context.Context, e *env, args []string) error {
	fs := e.flags("slots create")
	settings, read := slotFlags(fs)
	positional, err := e.parse(fs, args, 1, 1, "slots create <name> [--alias NAME[=SLOT]] [--position N] [--placement device|host] [--cpu-policy none|gpu-local|all] [--memory-policy none|bind|preferred|interleave] [--physical-cores-only] [--numa-node auto|0] [--cache-domains 0-3] [--affinity-strict] [--device ID] [--memory 8GiB] [--pool-memory POOL=8GiB] [--runtime R] [--install ID] [--param k=v] [--args \"--flag {{.Name}}\"] [--max-in-flight N] [--rps R] [--burst N] [--timeout D] [--upstream-timeout D] [--tool-server REF] [--mutating-tools]")
	if err != nil {
		return err
	}
	if err := read(); err != nil {
		return err
	}
	resp, err := e.cl.slots.CreateSlot(ctx, connect.NewRequest(&v1.CreateSlotRequest{Name: positional[0], Aliases: settings.Aliases, Placement: settings.Placement, Affinity: settings.Affinity, DeviceIds: settings.DeviceIds, MemoryBytes: settings.MemoryBytes, PoolBytes: settings.PoolBytes, RuntimeId: settings.RuntimeId, InstallId: settings.InstallId, Params: settings.Params, Args: settings.Args, Policy: settings.Policy, Profile: settings.Profile, Position: settings.Position}))
	if err != nil {
		return err
	}
	return e.printSlots(ctx, resp.Msg, resp.Msg.GetSlot())
}

func runSlotsUpdate(ctx context.Context, e *env, args []string) error {
	fs := e.flags("slots update")
	settings, read := slotFlags(fs)
	rename := fs.String("name", "", "new public name. The route is renamed to match.")
	positional, err := e.parse(fs, args, 1, 1, "slots update <name|id> [--name NEW] [--alias NAME[=SLOT]] [--pool-memory POOL=8GiB] [--position N] [flags]")
	if err != nil {
		return err
	}
	if err := read(); err != nil {
		return err
	}
	current, err := e.cl.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	// Updates replace all fields. Merge flag changes into the current slot
	cur := current.Msg.GetSlot()
	req := &v1.UpdateSlotRequest{Id: cur.GetId(), Aliases: cur.GetAliases(), Placement: cur.GetPlacement(), Affinity: proto.Clone(cur.GetAffinity()).(*v1.Affinity), DeviceIds: cur.GetDeviceIds(), MemoryBytes: cur.GetMemoryBytes(), PoolBytes: cur.GetPoolBytes(), RuntimeId: cur.GetRuntimeId(), InstallId: cur.GetInstallId(), Params: cur.GetParams(), Args: cur.GetArgs(), Policy: cur.GetPolicy(), Profile: cur.GetProfile()}
	if req.Policy == nil {
		req.Policy = &v1.Policy{}
	}
	if req.Profile == nil {
		req.Profile = &v1.Profile{}
	}
	if req.Affinity == nil {
		req.Affinity = &v1.Affinity{}
	}
	set := given(fs)
	mergePolicy(set, req.Policy, settings.Policy)
	mergeProfile(set, req.Profile, settings.Profile)
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "device":
			req.DeviceIds = settings.DeviceIds
		case "alias":
			// A name given bare keeps the slot its current alias inherits from
			req.Aliases = nil
			for _, v := range *f.Value.(*multi) {
				alias, inherits := parseAlias(v)
				if alias.GetName() == "" {
					continue
				}
				for _, have := range cur.GetAliases() {
					if have.GetName() == alias.GetName() && !inherits {
						alias = have
					}
				}
				req.Aliases = append(req.Aliases, alias)
			}
		case "memory":
			req.MemoryBytes = settings.MemoryBytes
		case "pool-memory":
			req.PoolBytes = settings.PoolBytes
		case "placement":
			req.Placement = settings.Placement
		case "cpu-policy":
			req.Affinity.CpuPolicy = settings.GetAffinity().GetCpuPolicy()
		case "memory-policy":
			req.Affinity.MemoryPolicy = settings.GetAffinity().GetMemoryPolicy()
		case "physical-cores-only":
			req.Affinity.PhysicalCoresOnly = settings.GetAffinity().GetPhysicalCoresOnly()
		case "numa-node":
			req.Affinity.NumaNode = settings.GetAffinity().GetNumaNode()
		case "cache-domains":
			req.Affinity.CacheDomains = settings.GetAffinity().GetCacheDomains()
		case "affinity-strict":
			req.Affinity.Strict = settings.GetAffinity().GetStrict()
		case "runtime":
			// Another runtime drops the install pinned for the one before it unless the flags name one
			if req.RuntimeId != settings.RuntimeId && !set["install"] {
				req.InstallId = ""
			}
			req.RuntimeId = settings.RuntimeId
		case "install":
			req.InstallId = settings.InstallId
		case "param":
			req.Params = settings.Params
		case "args":
			req.Args = settings.Args
		case "position":
			req.Position = settings.Position
		case "name":
			req.Name = *rename
		}
	})
	req.Affinity = affinity.Normalize(req.Affinity)
	resp, err := e.cl.slots.UpdateSlot(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	return e.printSlots(ctx, resp.Msg, resp.Msg.GetSlot())
}

// Defines an instance's own route limit, profile, and idle unload flags and returns a function setting them on a run
func runRouteFlags(fs *flag.FlagSet) func(*v1.RunRequest) error {
	policy, readPolicy := policyFlags(fs)
	profile, readProfile := profileFlags(fs)
	idle := fs.String("idle-unload", "", "unload after this idle duration, such as 30m. Reload on the next request. Leave empty to keep the model loaded.")
	return func(req *v1.RunRequest) error {
		if err := readPolicy(); err != nil {
			return err
		}
		if err := readProfile(); err != nil {
			return err
		}
		if err := gateway.CheckProfile(profile); err != nil {
			return err
		}
		seconds, err := parseSeconds(*idle)
		if err != nil {
			return fmt.Errorf("idle-unload: %w", err)
		}
		req.Policy, req.RouteProfile, req.IdleUnloadSeconds = nil, nil, seconds
		if proto.Size(policy) > 0 {
			req.Policy = policy
		}
		if gateway.ProfileSet(profile) {
			req.RouteProfile = profile
		}
		return nil
	}
}

// Defines limit flags and returns a function to populate the policy
func policyFlags(fs *flag.FlagSet) (*v1.Policy, func() error) {
	p := &v1.Policy{}
	var inFlight, burst u32
	fs.Var(&inFlight, "max-in-flight", "`count` of requests in flight at once on the route, 0 inherits the gateway default")
	rps := fs.Float64("rps", 0, "sustained requests per second, 0 inherits")
	fs.Var(&burst, "burst", "`count` of requests a quiet route absorbs at once, the rate rounded up when 0")
	timeout := fs.String("timeout", "", "whole request timeout such as 60s or 5m, 0 inherits")
	upstream := fs.String("upstream-timeout", "", "how long the runtime may take to start answering, such as 10m")
	return p, func() error {
		p.MaxInFlight, p.RequestsPerSecond, p.Burst = uint32(inFlight), *rps, uint32(burst)
		var err error
		if p.RequestTimeoutMs, err = parseMillis(*timeout); err != nil {
			return fmt.Errorf("timeout: %w", err)
		}
		if p.UpstreamTimeoutMs, err = parseMillis(*upstream); err != nil {
			return fmt.Errorf("upstream-timeout: %w", err)
		}
		return nil
	}
}

// Defines profile flags and returns a function to populate the profile
func profileFlags(fs *flag.FlagSet) (*v1.Profile, func() error) {
	p := &v1.Profile{}
	var servers multi
	fs.Var(&servers, "tool-server", "tool server every request on the route gets, by name or node/name for a member's, repeatable")
	mutating := fs.Bool("mutating-tools", false, "include tools that make changes. By default, only read-only tools are available.")
	return p, func() error {
		p.ToolServers = nil
		for _, ref := range servers {
			if ref = strings.TrimSpace(ref); ref != "" {
				p.ToolServers = append(p.ToolServers, ref)
			}
		}
		p.MutatingTools = *mutating
		return nil
	}
}

// Summarizes a profile, or returns a dash when it inherits instance settings
func profileText(p *v1.Profile) string {
	var parts []string
	if len(p.GetToolServers()) > 0 {
		parts = append(parts, "tool-servers "+strings.Join(p.GetToolServers(), ","))
	}
	if p.GetMutatingTools() {
		parts = append(parts, "mutating-tools")
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, " ")
}

// Summarizes the chat template an instance read from its model's files
func templateText(tp *v1.ChatTemplate) string {
	switch {
	case tp == nil:
		return "not read"
	case tp.GetError() != "":
		return "not read: " + tp.GetError()
	case tp.GetTools() == v1.ToolSupport_TOOL_SUPPORT_NATIVE:
		return tp.GetSource() + ", renders tools"
	}
	return tp.GetSource() + ", renders no tools, so the gateway writes them into the prompt"
}

// Summarizes a policy, or returns a dash when all settings are inherited
func policyText(p *v1.Policy) string {
	var parts []string
	if p.GetMaxInFlight() > 0 {
		parts = append(parts, fmt.Sprintf("in-flight %d", p.GetMaxInFlight()))
	}
	if p.GetRequestsPerSecond() > 0 {
		s := fmt.Sprintf("%g/s", p.GetRequestsPerSecond())
		if p.GetBurst() > 0 {
			s += fmt.Sprintf(" burst %d", p.GetBurst())
		}
		parts = append(parts, s)
	}
	if p.GetRequestTimeoutMs() > 0 {
		parts = append(parts, "timeout "+(time.Duration(p.GetRequestTimeoutMs())*time.Millisecond).String())
	}
	if p.GetUpstreamTimeoutMs() > 0 {
		parts = append(parts, "upstream "+(time.Duration(p.GetUpstreamTimeoutMs())*time.Millisecond).String())
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func parseMemory(s string) (uint64, error) {
	if strings.TrimSpace(s) == "" {
		return 0, nil
	}
	n, err := text.Bytes(s, "")
	if err != nil {
		return 0, fmt.Errorf("memory %q: %w", s, err)
	}
	return n, nil
}

func runSlotsShow(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("slots show"), args, 1, 1, "slots show <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	profile, err := e.cl.host.GetProfile(ctx, connect.NewRequest(&v1.GetProfileRequest{}))
	if err != nil {
		return err
	}
	all, err := e.cl.slots.ListSlots(ctx, connect.NewRequest(&v1.ListSlotsRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		s := resp.Msg.GetSlot()
		fmt.Fprintf(w, "%s %s %s\n", s.GetId(), s.GetName(), loud(s.GetState()))
		rows := [][]string{
			{"aliases", aliasText(s, slotNames(all.Msg.GetSlots()))},
			{"placement", placementText(s.GetPlacement())},
			{"affinity", affinity.Summary(s.GetAffinity())},
			{"devices", strings.Join(s.GetDeviceIds(), ", ")},
			{"budget", estimate.Human(s.GetMemoryBytes())},
			{"pool caps", poolMemoryText(s.GetPoolBytes())},
			{"runtime", s.GetRuntimeId()},
			{"install", s.GetInstallId()},
			{"params", compact(s.GetParams())},
			{"args", s.GetArgs()},
			{"limits", policyText(s.GetPolicy())},
			{"profile", profileText(s.GetProfile())},
			{"model", modelText(s.GetRequest())},
			{"instance", s.GetInstanceId()},
			{"task", s.GetTaskId()},
			{"created", when(s.GetCreatedAt(), time.RFC3339)},
			{"updated", when(s.GetUpdatedAt(), time.RFC3339)},
		}
		if s.GetError() != "" {
			rows = append(rows, []string{"error", s.GetError()})
		}
		table(w, nil, rows)
		if in := resp.Msg.GetInstance(); in != nil {
			section(w, "occupant")
			renderInstance(w, in, profile.Msg.GetProfile())
		}
	})
}

func runSlotsEvict(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("slots evict"), args, 1, 1, "slots evict <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.EvictSlot(ctx, connect.NewRequest(&v1.EvictSlotRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.printSlots(ctx, resp.Msg, resp.Msg.GetSlot())
}

func runSlotsStop(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("slots stop"), args, 1, 1, "slots stop <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.StopSlot(ctx, connect.NewRequest(&v1.StopSlotRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.printSlots(ctx, resp.Msg, resp.Msg.GetSlot())
}

func runSlotsRelaunch(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("slots relaunch"), args, 1, 1, "slots relaunch <name|id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.RelaunchSlot(ctx, connect.NewRequest(&v1.RelaunchSlotRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.followSlot(ctx, resp.Msg.GetSlot(), resp.Msg.GetTask())
}

func runSlotsRestart(ctx context.Context, e *env, args []string) error {
	fs := e.flags("slots restart")
	drainFirst := fs.Bool("drain-first", false, "stop the running model before its replacement starts even when both fit")
	positional, err := e.parse(fs, args, 1, 1, "slots restart <name|id> [--drain-first]")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.RestartSlot(ctx, connect.NewRequest(&v1.RestartSlotRequest{Id: positional[0], DrainFirst: *drainFirst}))
	if err != nil {
		return err
	}
	return e.followSlot(ctx, resp.Msg.GetSlot(), resp.Msg.GetTask())
}

// Prints the slot's state, follows its task when it started one, and prints the slot as it ends up
func (e *env) followSlot(ctx context.Context, s *v1.Slot, task *v1.Task) error {
	e.text("slot %s %s\n", s.GetName(), text.Enum(s.GetState()))
	if task != nil {
		if _, err := e.follow(ctx, task.GetId()); err != nil {
			return err
		}
	}
	final, err := e.cl.slots.GetSlot(ctx, connect.NewRequest(&v1.GetSlotRequest{Id: s.GetId()}))
	if err != nil {
		return err
	}
	return e.printSlots(ctx, final.Msg, final.Msg.GetSlot())
}

func runSlotsRemove(ctx context.Context, e *env, args []string) error {
	fs := e.flags("slots remove")
	force := fs.Bool("force", false, "stop the occupant first")
	positional, err := e.parse(fs, args, 1, 1, "slots remove <name|id> [--force]")
	if err != nil {
		return err
	}
	resp, err := e.cl.slots.DeleteSlot(ctx, connect.NewRequest(&v1.DeleteSlotRequest{Id: positional[0], Force: *force}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) { fmt.Fprintf(w, "removed %s\n", resp.Msg.GetSlot().GetName()) })
}

func runGateway(ctx context.Context, e *env, args []string) error {
	if _, err := e.parse(e.flags("gateway"), args, 0, 0, "gateway"); err != nil {
		return err
	}
	resp, err := e.cl.gateway.GetGatewayStatus(ctx, connect.NewRequest(&v1.GetGatewayStatusRequest{}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		st := resp.Msg.GetStatus()
		scheme := "http"
		if st.GetTls() {
			scheme = "https"
		}
		for _, l := range st.GetListeners() {
			shared := ""
			if l.GetShared() {
				shared = " shared with the api"
			}
			fmt.Fprintf(w, "listening %s://%s/v1 and /api%s\n", scheme, l.GetAddr(), shared)
		}
		fmt.Fprintf(w, "auth %t tls %t requests %d default limits %s\n", st.GetAuth(), st.GetTls(), st.GetRequests(), policyText(st.GetPolicy()))
		fmt.Fprintf(w, "metrics %s\n", orDash(st.GetMetricsAddr()))
		section(w, "pools")
		poolsTable(w, st.GetPools())
		section(w, "routes")
		routesTable(w, st.GetRoutes(), st.GetPolicy())
	})
}

func runGatewayTraces(ctx context.Context, e *env, args []string) error {
	fs := e.flags("gateway traces")
	route := fs.String("route", "", "one public name, every route when empty")
	limit := fs.Uint("limit", 50, "newest traces to show, 0 for everything kept")
	if _, err := e.parse(fs, args, 0, 0, "gateway traces [--route NAME] [--limit N]"); err != nil {
		return err
	}
	resp, err := e.cl.gateway.ListTraces(ctx, connect.NewRequest(&v1.ListTracesRequest{Route: *route, Limit: uint32(*limit)}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		var rows [][]string
		for _, t := range resp.Msg.GetTraces() {
			rows = append(rows, []string{t.GetId(), when(t.GetStartedAt(), time.RFC3339), t.GetRoute(), orDash(t.GetPoolId()), orDash(t.GetEndpoint()), text.Enum(t.GetKind()), traceFormat(t), strconv.Itoa(int(t.GetStatus())), millisText(t.GetQueueWaitMs()), traceQueued(t), traceMillis(t.GetStartedAt(), t.GetFirstTokenAt()), traceMillis(t.GetStartedAt(), t.GetFinishedAt()), strconv.Itoa(int(t.GetPromptTokens())), strconv.Itoa(int(t.GetCompletionTokens())), traceTPS(t.GetPromptTokensPerSecond()), traceTPS(t.GetPredictTokensPerSecond()), traceDraft(t), t.GetStop(), t.GetError()})
		}
		table(w, []string{"ID", "STARTED", "ROUTE", "POOL", "ENDPOINT", "KIND", "FORMAT", "STATUS", "WAIT", "QUEUED", "FIRST TOKEN", "TOTAL", "IN", "OUT", "PROMPT T/S", "DECODE T/S", "DRAFT", "STOP", "ERROR"}, rows)
	})
}

// How many requests a trace waited behind for a sequence slot, a dash when a slot was free
func traceQueued(t *v1.Trace) string {
	if t.GetQueuedBehind() == 0 {
		return "-"
	}
	return "behind " + strconv.Itoa(int(t.GetQueuedBehind()))
}

// Formats trace protocols, combining identical client and runtime protocols
func traceFormat(t *v1.Trace) string {
	client := text.Enum(t.GetClientApi())
	if !t.GetTranslated() {
		return client
	}
	return client + ">" + text.Enum(t.GetUpstreamApi())
}

// Elapsed milliseconds, or a dash if either timestamp is missing
func traceMillis(from, to *timestamppb.Timestamp) string {
	if from == nil || to == nil {
		return "-"
	}
	return strconv.FormatInt(to.AsTime().Sub(from.AsTime()).Milliseconds(), 10) + "ms"
}

func runGatewayTrace(ctx context.Context, e *env, args []string) error {
	positional, err := e.parse(e.flags("gateway trace"), args, 1, 1, "gateway trace <id>")
	if err != nil {
		return err
	}
	resp, err := e.cl.gateway.GetTrace(ctx, connect.NewRequest(&v1.GetTraceRequest{Id: positional[0]}))
	if err != nil {
		return err
	}
	return e.print(resp.Msg, func(w io.Writer) {
		t := resp.Msg.GetTrace()
		rows := [][]string{
			{"id", t.GetId()},
			{"route", t.GetRoute()},
			{"instance", t.GetInstanceId()},
			{"slot", t.GetSlotId()},
			{"pool", orDash(t.GetPoolId())},
			{"endpoint", orDash(t.GetEndpoint())},
			{"profile", traceProfile(t)},
			{"fallbacks", orDash(traceFallbacks(t))},
			{"failed open", yes(t.GetFailedOpen())},
			{"queue wait", strconv.Itoa(int(t.GetQueueWaitMs())) + "ms"},
			{"priority", strconv.Itoa(int(t.GetPriority()))},
			{"objective", traceObjective(t)},
			{"fairness id", orDash(t.GetFairnessId())},
			{"request id", orDash(t.GetRequestId())},
			{"entry node", orDash(t.GetEntryNode())},
			{"kind", text.Enum(t.GetKind())},
			{"format", traceFormat(t)},
			{"path", t.GetPath()},
			{"stream", yes(t.GetStream())},
			{"remote", t.GetRemote()},
			{"started", when(t.GetStartedAt(), time.RFC3339Nano)},
			{"first byte", traceMillis(t.GetStartedAt(), t.GetFirstByteAt())},
			{"first token", traceMillis(t.GetStartedAt(), t.GetFirstTokenAt())},
			{"total", traceMillis(t.GetStartedAt(), t.GetFinishedAt())},
			{"status", strconv.Itoa(int(t.GetStatus()))},
			{"tokens", traceTokens(t)},
			{"stop", t.GetStop()},
			{"bytes", fmt.Sprintf("%d in, %d out", t.GetRequestBytes(), t.GetResponseBytes())},
		}
		if t.GetNodeId() != "" {
			rows = append(rows, []string{"node", t.GetNodeId()})
		}
		if t.GetForwarded() {
			rows = append(rows, []string{"forwarded", yes(true)})
		}
		if t.GetConductorTrace() != "" {
			rows = append(rows, []string{"conductor trace", t.GetConductorTrace()})
		}
		if t.GetRelay() != "" {
			rows = append(rows, []string{"relay", t.GetRelay()})
		}
		if len(t.GetSeats()) > 0 {
			rows = append(rows, []string{"seats", strings.Join(t.GetSeats(), ", ")})
		}
		if t.GetPromptEvalMs() > 0 || t.GetPromptTokensPerSecond() > 0 || t.GetPromptEvalTokens() > 0 {
			rows = append(rows, []string{"prompt eval", traceTimingDetail(t.GetPromptEvalMs(), t.GetPromptTokensPerSecond(), t.GetPromptEvalTokens())})
		}
		if t.GetPredictMs() > 0 || t.GetPredictTokensPerSecond() > 0 || t.GetPredictTokens() > 0 {
			rows = append(rows, []string{"predict", traceTimingDetail(t.GetPredictMs(), t.GetPredictTokensPerSecond(), t.GetPredictTokens())})
		}
		if t.GetDraftOffered() > 0 {
			pct := 100 * float64(t.GetDraftAccepted()) / float64(t.GetDraftOffered())
			rows = append(rows, []string{"draft", fmt.Sprintf("%d of %d accepted (%.1f%%)", t.GetDraftAccepted(), t.GetDraftOffered(), pct)})
		}
		if t.GetError() != "" {
			rows = append(rows, []string{"error", t.GetError()})
		}
		table(w, nil, rows)
		section(w, "request")
		fmt.Fprintln(w, t.GetRequest())
		if t.GetUpstreamRequest() != "" {
			section(w, "upstream request")
			fmt.Fprintln(w, t.GetUpstreamRequest())
		}
		for _, c := range t.GetToolCalls() {
			section(w, "tool call "+c.GetName())
			fmt.Fprintln(w, c.GetArguments())
		}
		section(w, "response")
		fmt.Fprintln(w, t.GetResponse())
	})
}

func runEvents(ctx context.Context, e *env, args []string) error {
	fs := e.flags("events")
	snapshot := fs.Bool("snapshot", false, "send the current state first")
	var kinds multi
	fs.Var(&kinds, "kind", "event kind such as instance, task, slot, route, repeatable")
	if _, err := e.parse(fs, args, 0, 0, "events [--snapshot] [--kind K]..."); err != nil {
		return err
	}
	req := &v1.WatchEventsRequest{Snapshot: *snapshot}
	for _, k := range kinds {
		n, ok := v1.EventKind_value["EVENT_KIND_"+strings.ToUpper(k)]
		if !ok {
			return fmt.Errorf("unknown event kind %q", k)
		}
		req.Kinds = append(req.Kinds, v1.EventKind(n))
	}
	stream, err := e.cl.events.WatchEvents(ctx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	defer stream.Close()
	marshal := protojson.MarshalOptions{UseProtoNames: true}
	for stream.Receive() {
		data, err := marshal.Marshal(stream.Msg().GetEvent())
		if err != nil {
			return err
		}
		fmt.Fprintln(e.out, string(data))
	}
	if err := stream.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// The scheduler profile whose pick served the request and the score it gave the endpoint
func traceProfile(t *v1.Trace) string {
	if t.GetProfile() == "" {
		return "-"
	}
	return fmt.Sprintf("%s, score %g", t.GetProfile(), t.GetScore())
}

// The objective the request carried and whether its targets were met
func traceObjective(t *v1.Trace) string {
	if t.GetObjective() == "" {
		return "-"
	}
	return fmt.Sprintf("%s, attained %s", t.GetObjective(), yes(t.GetObjectiveAttained()))
}

func traceTokens(t *v1.Trace) string {
	out := fmt.Sprintf("%d in, %d out", t.GetPromptTokens(), t.GetCompletionTokens())
	if t.GetCachedTokens() > 0 {
		out += fmt.Sprintf(", %d cached", t.GetCachedTokens())
	}
	return out
}

func traceTPS(v float64) string {
	if v <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", v)
}

func traceDraft(t *v1.Trace) string {
	if t.GetDraftOffered() == 0 {
		return "-"
	}
	pct := 100 * float64(t.GetDraftAccepted()) / float64(t.GetDraftOffered())
	return fmt.Sprintf("%d/%d (%.0f%%)", t.GetDraftAccepted(), t.GetDraftOffered(), pct)
}

func traceTimingDetail(ms, tps float64, tokens uint32) string {
	var parts []string
	if ms > 0 {
		parts = append(parts, fmt.Sprintf("%.1fms", ms))
	}
	if tps > 0 {
		parts = append(parts, fmt.Sprintf("%.1f tok/s", tps))
	}
	if tokens > 0 {
		parts = append(parts, fmt.Sprintf("%d tok", tokens))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

// Each endpoint a request left with why and whether its request had been written, comma separated
func traceFallbacks(t *v1.Trace) string {
	var parts []string
	for _, f := range t.GetFallbacks() {
		written := "before the request was written"
		if f.GetRequestWritten() {
			written = "after the request was written"
		}
		parts = append(parts, fmt.Sprintf("%s (%s, %s, %d bytes to client)", f.GetAddress(), f.GetReason(), written, f.GetBytesToClient()))
	}
	return strings.Join(parts, ", ")
}
