package instances

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/chattemplate"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	"github.com/lotekrelay/nebu/pkg/launch"
	"github.com/lotekrelay/nebu/pkg/proc"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultPrepareTimeout = time.Hour
	// Preparation log capacity, matching the launcher ring
	logCapacity = 5000
	// Launches on fresh reservations one attempt makes when another process took a port first
	maxPortTries = 5
	// Gap between reads of a diffusion runtime's capabilities while they are not listed yet
	modesPoll = time.Second
)

// Resolves the inputs for the record's generation unless the given ones match, then launches the process to ready
func (m *Manager) launchOnce(ctx context.Context, h *tasks.Handle, in *instance, p *prepared) error {
	rec := in.snapshot()
	gen := rec.GetGeneration()
	if p == nil || p.generation != gen {
		h.Message("planning")
		var err error
		if p, err = m.prepare(ctx, rec.GetRequest(), rec.GetId()); err != nil {
			in.update(func(r *v1.Instance) {
				r.Conditions = SetCondition(r.Conditions, CondScheduled, false, ReasonPlanFailed, err.Error(), gen)
			})
			return err
		}
		p.generation = gen
		p.inherit()
		in.update(func(r *v1.Instance) {
			r.Plan, r.InstallId = p.plan, p.install.GetId()
			r.Request = proto.Clone(p.req).(*v1.RunRequest)
			r.Conditions = SetCondition(r.Conditions, CondScheduled, true, ReasonPlanned, planDetail(p), gen)
		})
	}
	in.mu.Lock()
	in.prepared = p
	if in.next == p {
		in.next = nil
	}
	in.mu.Unlock()
	if p.warning != "" {
		h.Logf("plan: %s", p.warning)
	}
	in.update(func(r *v1.Instance) {
		r.State = v1.InstanceState_INSTANCE_STATE_STARTING
		r.Measurements, r.Allocation = nil, nil
		r.Conditions = SetCondition(r.Conditions, CondLaunched, false, ReasonLaunching, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondReady, false, ReasonStarting, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondDraining, false, ReasonStarting, "", gen)
	})
	if p.seat != nil {
		return m.launchSeat(ctx, h, in, p)
	}
	return m.launchSolo(ctx, h, in, p)
}

// Params as the runtime records them, each value spelled as text, for the port span and protocol before rendering
func stringParams(p estimate.Params) map[string]string {
	out := make(map[string]string, len(p))
	for k, v := range p {
		switch x := v.(type) {
		case nil:
		case string:
			out[k] = x
		case bool:
			out[k] = strconv.FormatBool(x)
		default:
			out[k] = fmt.Sprint(x)
		}
	}
	return out
}

// Renders the command a run would launch with as a launch renders it, the port zero until a launch takes one,
// together with the resolved launch parameters and memory plan.
func (m *Manager) Preview(ctx context.Context, req *v1.RunRequest) ([]string, map[string]string, *v1.MemoryPlan, error) {
	p, err := m.prepare(ctx, req, "")
	if err != nil {
		return nil, nil, nil, err
	}
	if p.seat != nil {
		return nil, nil, nil, fmt.Errorf("%w: a seat's command is rendered by its conductor at launch", runtimes.ErrParam)
	}
	input := p.input()
	input.Artifacts, input.Host = m.artifacts(p.stored, p.rt), bindHost
	if runtimes.IsOpaque(p.rt) {
		if o, ok := p.rt.(runtimes.OpaqueRuntime); ok {
			input.BundleDir = o.BundleDir()
		}
		stateDir := m.stateDirFor(p.req.GetSlotId(), p.name, "preview")
		input.StateDir = stateDir
		input.CacheDir = m.cacheDirFor(stateDir, "preview")
		input.TmpDir = m.tmpDirFor("preview")
		if spec := runtimes.EffectiveCustomSpec(p.rt, p.layered); spec != nil && len(spec.GetPorts()) > 0 {
			input.Ports = make(map[string]int, len(spec.GetPorts()))
			next := 18080
			for _, cp := range spec.GetPorts() {
				pn := int(cp.GetPort())
				if pn == 0 {
					pn = next
					next++
				}
				input.Ports[cmp.Or(strings.TrimSpace(cp.GetName()), "main")] = pn
			}
			input.Port = input.Ports[firstPortName(spec)]
		}
	}
	if p.stored != nil && !runtimes.IsOpaque(p.rt) && p.rt.Prepares(p.stored.GetFormatId()) && input.Artifacts["prepared_dir"] != "" {
		launchArtifacts := maps.Clone(input.Artifacts)
		launchArtifacts["weights_dir"] = input.Artifacts["prepared_dir"]
		input.Artifacts = launchArtifacts
	}
	cmds, err := renderRanks(input, p.rt.Ranks(stringParams(p.params)), p.rt.Launch, func(in runtimes.Launch, cmd *runtimes.Command) error {
		return runtimes.Extend(in, cmd, p.args())
	})
	if err != nil {
		return nil, nil, nil, err
	}
	rendered := cmds[0]
	return append([]string{rendered.Command}, rendered.Args...), rendered.Params, p.plan, nil
}

// Renders a solo run, launches it on an ephemeral or reserved port, waits for health, and relaunches on fresh ports when one was taken
func (m *Manager) launchSolo(ctx context.Context, h *tasks.Handle, in *instance, p *prepared) error {
	if runtimes.IsOpaque(p.rt) {
		return m.launchCustom(ctx, h, in, p)
	}
	stored, rt, install := p.stored, p.rt, p.install
	key := store.Key(stored.GetSourceId(), stored.GetRepo(), stored.GetGroup())
	unlock := m.Store.Lock(key)
	touched, err := m.Store.Touch(stored.GetSourceId(), stored.GetRepo(), stored.GetGroup())
	unlock()
	if err != nil {
		return fmt.Errorf("%s %s is no longer stored, pull it again: %w", stored.GetRepo(), stored.GetGroup(), err)
	}
	m.Events.Publish(v1.EventKind_EVENT_KIND_MODEL, v1.EventAction_EVENT_ACTION_UPDATED, key, touched)
	artifacts := m.artifacts(stored, rt)
	input := p.input()
	input.Artifacts, input.Host = artifacts, bindHost
	if rt.Prepares(stored.GetFormatId()) {
		if artifacts["prepared_dir"] == "" {
			return fmt.Errorf("%s needs a prepared tree for %s and the store has none", rt.ID(), stored.GetGroup())
		}
		prep, err := rt.Prepare(input)
		if err != nil {
			return err
		}
		if err := m.runPrepare(ctx, h, in, prep, install.GetDir(), artifacts["prepared_dir"], rt.PrepareTimeout()); err != nil {
			return err
		}
		launchArtifacts := maps.Clone(artifacts)
		launchArtifacts["weights_dir"] = artifacts["prepared_dir"]
		input.Artifacts = launchArtifacts
	}
	in.setHealth(runtimes.RoleHealth{Kind: runtimes.HealthHTTP, Path: rt.Health().Path, Interval: rt.Health().Interval, SlowAfter: rt.Health().SlowAfter})
	ranks := rt.Ranks(stringParams(p.params))
	span := rt.PortSpan(input)
	// One process binding one port asks the kernel for it and nebu reads the port back, so no reservation can be
	// raced. A server that cannot bind port zero is given a reserved one
	named, _ := rt.(runtimes.PortNamer)
	ephemeral := ranks == 1 && span == 1 && (named == nil || !named.NamesPort())
	image := m.snapshotKey(p)
	if p.snapshot != nil {
		handle, restored, err := m.restoreSnapshot(ctx, h, in, p, image)
		if err != nil {
			return err
		}
		if restored {
			return m.becomeReady(ctx, h, in, p, handle, image, true)
		}
	}
	var handle launch.Handle
	for try := 1; ; try++ {
		port := 0
		if !ephemeral {
			if port, err = m.reserve(in, bindHost, span); err != nil {
				return err
			}
		}
		input.Port = port
		cmds, err := renderRanks(input, ranks, rt.Launch, func(in runtimes.Launch, cmd *runtimes.Command) error {
			return runtimes.Extend(in, cmd, p.args())
		})
		if err != nil {
			m.release(in)
			return err
		}
		rendered := cmds[0]
		inventory, err := rt.Inventory(input, rendered.Params)
		if err != nil {
			m.release(in)
			return err
		}
		in.update(func(r *v1.Instance) {
			r.Params = rendered.Params
			r.Command = append([]string{rendered.Command}, rendered.Args...)
			r.Endpoint = fmt.Sprintf("http://%s", hostPort(bindHost, rendered.Port))
			r.Ranks = rankRecords(cmds, bindHost, nil)
			r.InstallId = install.GetId()
			r.Inventory = inventory
		})
		m.yield(in)
		if handle, err = m.startRanks(ctx, h, in, p, cmds, install.GetDir()); err != nil {
			m.release(in)
			return err
		}
		if ephemeral {
			err = m.waitEphemeral(ctx, h, in, handle)
		} else {
			err = m.waitReady(ctx, h, in, handle)
		}
		if err == nil {
			break
		}
		if cancelled(ctx, err) {
			return errStopped
		}
		if !ephemeral && exitedNow(handle) && runtimes.PortTaken(rt, span, port, linesOf(handle)) {
			m.release(in)
			if try < maxPortTries {
				h.Logf("a port from %d was taken before %s bound it, launching again on another reservation, try %d of %d", port, rt.ID(), try+1, maxPortTries)
				continue
			}
			return fmt.Errorf("%s on %d reservations in a row: %w", rt.PortRule().Summary, maxPortTries, err)
		}
		m.release(in)
		err = m.launchError(in, err)
		logHits(h, in)
		return err
	}
	m.confirm(in)
	return m.becomeReady(ctx, h, in, p, handle, image, false)
}

// The ports a process tree listens on, through the reader a test installs or the kernel's socket table
func (m *Manager) listening(pid int) ([]int, error) {
	if m.Listening != nil {
		return m.Listening(pid)
	}
	return proc.ListeningPorts(pid)
}

// Waits for the process to bind a port and answer health on it, recording the port it chose as the endpoint
func (m *Manager) waitEphemeral(ctx context.Context, h *tasks.Handle, in *instance, handle launch.Handle) error {
	health := in.healthOf()
	rec := in.snapshot()
	client := &http.Client{Timeout: health.Interval * 2}
	slowAfter := health.SlowAfter
	if slowAfter <= 0 {
		slowAfter = 10 * time.Minute
	}
	h.Message("waiting for " + rec.GetName() + " to bind a port and answer " + health.Path)
	start := time.Now()
	warn := time.NewTicker(slowAfter)
	defer warn.Stop()
	tick := time.NewTicker(health.Interval)
	defer tick.Stop()
	for {
		ports, err := m.listening(handle.Pid())
		if err != nil && !exitedNow(handle) {
			return fmt.Errorf("reading the ports of pid %d: %w", handle.Pid(), err)
		}
		for _, port := range ports {
			endpoint := fmt.Sprintf("http://%s", hostPort(bindHost, port))
			if launch.Healthy(client, endpoint+health.Path) {
				in.update(func(r *v1.Instance) { r.Endpoint = endpoint })
				h.Logf("%s bound port %d", rec.GetName(), port)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			h.Logf("stop requested before the runtime was ready")
			in.stopProcess(handle, watchExit(handle), ReasonStopRequested)
			return errStopped
		case <-handle.Done():
			return fmt.Errorf("process exited before answering health on a port it bound: %v", exitDetail(handle.Err()))
		case <-warn.C:
			waited := time.Since(start).Round(time.Second)
			h.Logf("%s answers no health on %v after %s, waiting for as long as the process lives", rec.GetName(), ports, waited)
			m.Log.Warn("instance slow to become healthy", "name", rec.GetName(), "waited", waited, "ports", ports)
		case <-tick.C:
		}
	}
}

// An exit error as text, status 0 for none
func exitDetail(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// Whether the process has exited
func exitedNow(h launch.Handle) bool {
	select {
	case <-h.Done():
		return true
	default:
		return false
	}
}

// Measures, records the runtime's own picks, reads the template or modes, snapshots, publishes, and marks the instance ready
func (m *Manager) becomeReady(ctx context.Context, h *tasks.Handle, in *instance, p *prepared, handle launch.Handle, image string, restored bool) error {
	rec := in.snapshot()
	handle.Sync()
	lines := handle.Log().Tail(0)
	measurements := in.rt.Measure(lines)
	picked := m.chosen(h.Logf, in, lines)
	if len(picked) > 0 {
		m.replan(ctx, h.Logf, in, p, picked)
		if err := m.reinventory(in, p); err != nil {
			m.Log.Warn("inventory at the runtime's chosen values failed", "name", rec.GetName(), "err", err)
			h.Logf("inventory at the chosen values failed: %v", err)
		}
	}
	// The runtime's allocated cache teaches the architecture's cache factor, then an unprojected plan is drawn again with it
	if m.learnCache(ctx, h.Logf, in, p.descriptor, measurements) {
		m.replan(ctx, h.Logf, in, p, picked)
	}
	if after, perr := m.Host.Profile(ctx, true); perr == nil {
		byPool := host.InstancePoolBytes(after, rec.GetId())
		for _, poolID := range slices.Sorted(maps.Keys(byPool)) {
			measurements = append(measurements, &v1.Measurement{
				Key:   estimate.DeviceUsedKey + "." + poolID,
				Bytes: byPool[poolID],
			})
		}
		used := host.InstanceBytes(after, rec.GetId())
		if used == 0 {
			used = uint64(max(deviceFree(p.profile)-deviceFree(after), 0))
		}
		if used > 0 {
			measurements = append(measurements, &v1.Measurement{Key: estimate.DeviceUsedKey, Bytes: used})
			// Record device overhead only when both cache and weight placement match the plan,
			// so cache or MoE placement discrepancies never corrupt overhead calibration.
			if plan := in.snapshot().GetPlan(); plan != nil && m.Calibration != nil && !cacheMissized(plan, measurements) && !estimate.WeightsMissized(plan, measurements) {
				if cerr := m.Calibration.Record(ctx, in.rt.ID(), p.descriptor.GetArchitecture(), used, estimate.IdleDevice(plan)); cerr != nil {
					m.Log.Warn("calibration write failed", "err", cerr)
				}
			}
		}
	}
	if hostUsed := m.hostRSS(rec, handle); hostUsed > 0 {
		measurements = append(measurements, &v1.Measurement{Key: estimate.HostUsedKey, Bytes: hostUsed})
	}
	tpl, err := m.readTemplate(ctx, h.Logf, in)
	if err != nil {
		return m.abandon(h, in, handle, err)
	}
	if p.snapshot != nil && !restored {
		if err := m.takeSnapshot(ctx, h, in, p, handle, image); cancelled(ctx, err) {
			h.Logf("stop requested while snapshotting")
			in.stopProcess(handle, watchExit(handle), ReasonStopRequested)
			return errStopped
		}
	}
	if err := m.publish(ctx, in); err != nil {
		return m.abandon(h, in, handle, err)
	}
	m.ready(h, in, p.generation, measurements, tpl)
	return nil
}

// Stops a process that answered health but could not be made ready, returning why
func (m *Manager) abandon(h *tasks.Handle, in *instance, handle launch.Handle, err error) error {
	h.Logf("not ready: %v", err)
	in.stopProcess(handle, watchExit(handle), ReasonLaunchFailed)
	in.recordDrainCrash()
	return err
}

// Marks the instance ready at a generation and records measurements and the chat template
func (m *Manager) ready(h *tasks.Handle, in *instance, gen uint64, measurements []*v1.Measurement, tpl *v1.ChatTemplate) {
	now := time.Now()
	in.mu.Lock()
	in.failures, in.failedAs, in.readyAt, in.healthWritten = 0, "", now, now
	in.healthFails = make([]int, len(rankRefs(in.rec)))
	in.mu.Unlock()
	instAff, rankAffs, affMeasurements := m.evaluateAffinity(h, in)
	if len(affMeasurements) > 0 {
		measurements = append(measurements, affMeasurements...)
	}
	var rec *v1.Instance
	in.update(func(r *v1.Instance) {
		r.State = v1.InstanceState_INSTANCE_STATE_READY
		r.ReadyAt, r.LastHealthAt = timestamppb.New(now), timestamppb.New(now)
		r.Healthy, r.ObservedGeneration = true, gen
		for i, rr := range r.GetRanks() {
			rr.Healthy = true
			if i < len(rankAffs) {
				rr.Affinity = rankAffs[i]
			}
		}
		r.Affinity = instAff
		r.Error, r.Triage, r.StoppedAt = "", nil, nil
		r.Measurements = mergeMeasurements(r.Measurements, measurements)
		r.Allocation = estimate.CompareAllocation(r.Plan, r.Measurements)
		r.Template = tpl
		r.Conditions = SetCondition(r.Conditions, CondLaunched, true, ReasonRunning, pidsText(r), gen)
		r.Conditions = SetCondition(r.Conditions, CondReady, true, ReasonPublished, endpointsText(r), gen)
		r.Conditions = SetCondition(r.Conditions, CondHealthy, true, ReasonProbeOK, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondDraining, false, ReasonServing, "", gen)
		if instAff != nil {
			reason := ReasonLocalityAchieved
			if !instAff.GetAchieved() {
				reason = ReasonLocalityDegraded
			}
			r.Conditions = SetCondition(r.Conditions, CondLocality, instAff.GetAchieved(), reason, instAff.GetDetail(), gen)
		}
		rec = proto.Clone(r).(*v1.Instance)
	})
	for _, ms := range measurements {
		h.Logf("%s %s", ms.GetKey(), estimate.Human(ms.GetBytes()))
	}
	if summary := rec.GetAllocation().GetSummary(); summary != "" {
		h.Logf("allocation: %s", summary)
	}
	h.Progress(1, 1, "ready at "+endpointsText(rec))
	h.Logf("ready %s at %s", rec.GetName(), endpointsText(rec))
}

func (m *Manager) hostRSS(rec *v1.Instance, handle launch.Handle) uint64 {
	measure := m.MeasureHostRSS
	if measure == nil {
		measure = proc.TreeRSS
	}
	seen := map[int]bool{}
	var pids []int
	for _, ref := range rankRefs(rec) {
		pid := int(ref.pid)
		if pid > 0 && !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}
	if len(pids) == 0 && handle != nil && handle.Pid() > 0 {
		pids = append(pids, handle.Pid())
	}
	var total uint64
	for _, pid := range pids {
		total += measure(pid)
	}
	return total
}

type prepareOptions struct {
	once     bool
	marker   string
	cleanDir string
	timeout  time.Duration
}

// Runs the runtime's preparation command, its output becoming the instance log until the runtime starts
func (m *Manager) runPrepare(ctx context.Context, h *tasks.Handle, in *instance, prep *runtimes.Command, dir, prepDir string, timeout time.Duration) error {
	return m.runPrepareStep(ctx, h, in, prep, dir, prepareOptions{
		once:     true,
		marker:   filepath.Join(prepDir, ".prepared"),
		cleanDir: prepDir,
		timeout:  timeout,
	})
}

func (m *Manager) runPrepareStep(ctx context.Context, h *tasks.Handle, in *instance, prep *runtimes.Command, dir string, opts prepareOptions) error {
	gen := in.snapshot().GetGeneration()
	if opts.once && opts.marker != "" {
		if _, err := os.Stat(opts.marker); err == nil {
			h.Logf("prepare: already completed (%s)", opts.marker)
			in.update(func(r *v1.Instance) {
				r.Conditions = SetCondition(r.Conditions, CondPrepared, true, ReasonPrepared, "cached", gen)
			})
			return nil
		}
	}
	if opts.cleanDir != "" {
		if err := os.RemoveAll(opts.cleanDir); err != nil {
			return err
		}
		if err := os.MkdirAll(opts.cleanDir, 0o755); err != nil {
			return err
		}
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = defaultPrepareTimeout
	}
	in.update(func(r *v1.Instance) {
		r.State = v1.InstanceState_INSTANCE_STATE_PREPARING
		r.Conditions = SetCondition(r.Conditions, CondPrepared, false, ReasonPreparing, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondLaunched, false, ReasonPreparing, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondReady, false, ReasonPreparing, "", gen)
	})
	h.Progress(0, 0, "preparing")
	if len(prep.Args) > 0 {
		h.Logf("prepare: %s %s", prep.Command, strings.Join(redact.Args(prep.Args), " "))
	} else {
		h.Logf("prepare: %s", prep.Command)
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(pctx, prep.Command, prep.Args...)
	cmd.Dir = dir
	cmd.Env = mergeEnv(proc.Environ(), prep.Env)
	if err := os.MkdirAll(filepath.Dir(m.logPath(in.id())), 0o755); err != nil {
		return err
	}
	logPath := m.logPath(in.id())
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = os.Chmod(logPath, 0o600)
	defer logFile.Close()
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	log := launch.NewLog(logCapacity)
	in.mu.Lock()
	in.keepLogLocked()
	in.log = log
	in.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- launch.Lines(pr, func(line string) {
			fmt.Fprintln(logFile, line)
			log.Write(line)
			h.Logf("%s", line)
		})
		// A read error leaves the converter blocked on a full pipe, so drain whatever it still writes
		io.Copy(io.Discard, pr)
	}()
	// Cancelling takes the whole converter tree, workers included
	err = proc.Run(cmd)
	pw.Close()
	if rerr := <-done; rerr != nil && err == nil {
		err = fmt.Errorf("reading the prepare output: %w", rerr)
	}
	log.Close()
	if err != nil {
		if opts.cleanDir != "" {
			os.RemoveAll(opts.cleanDir)
		}
		if ctx.Err() != nil {
			h.Logf("stop requested during prepare")
			return errStopped
		}
		if pctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("timed out after %s: %w", timeout, err)
		}
		in.update(func(r *v1.Instance) {
			r.Conditions = SetCondition(r.Conditions, CondPrepared, false, ReasonPrepareFailed, err.Error(), gen)
		})
		err = m.launchError(in, fmt.Errorf("prepare: %w", err))
		logHits(h, in)
		return err
	}
	if opts.once && opts.marker != "" {
		if _, statErr := os.Stat(opts.marker); errors.Is(statErr, os.ErrNotExist) {
			if mkErr := os.MkdirAll(filepath.Dir(opts.marker), 0o755); mkErr != nil {
				return fmt.Errorf("create prepare marker dir: %w", mkErr)
			}
			if wErr := os.WriteFile(opts.marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644); wErr != nil {
				return fmt.Errorf("write prepare marker: %w", wErr)
			}
		}
	}
	elapsed := time.Since(start).Round(time.Millisecond)
	h.Logf("prepare completed in %s", elapsed)
	in.mu.Lock()
	in.ended = fmt.Sprintf("prepare completed (%s)", elapsed)
	in.mu.Unlock()
	in.update(func(r *v1.Instance) {
		r.State = v1.InstanceState_INSTANCE_STATE_STARTING
		r.Conditions = SetCondition(r.Conditions, CondPrepared, true, ReasonPrepared, fmt.Sprintf("completed in %s", elapsed), gen)
		r.Conditions = SetCondition(r.Conditions, CondLaunched, false, ReasonLaunching, "", gen)
		r.Conditions = SetCondition(r.Conditions, CondReady, false, ReasonStarting, "", gen)
	})
	return nil
}

func mergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if name, _, ok := strings.Cut(kv, "="); ok {
			if _, replaced := overrides[name]; replaced {
				continue
			}
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

// Polls every rank's health while the processes live, warning when slow, and stops them when the attempt is cancelled
func (m *Manager) waitReady(ctx context.Context, h *tasks.Handle, in *instance, handle launch.Handle) error {
	health := in.rt.Health()
	rec := in.snapshot()
	var err error
	for _, ref := range rankRefs(rec) {
		url := ref.endpoint + health.Path
		h.Message("waiting for " + url)
		err = launch.WaitHealthy(ctx, handle, url, health.Interval, health.SlowAfter, func(waited time.Duration) {
			h.Logf("%s is not healthy at %s after %s, waiting for as long as the process lives", rec.GetName(), url, waited)
			m.Log.Warn("instance slow to become healthy", "name", rec.GetName(), "waited", waited, "url", url)
		})
		if err != nil {
			break
		}
	}
	if err != nil && ctx.Err() != nil {
		h.Logf("stop requested before the runtime was ready")
		in.stopProcess(handle, watchExit(handle), ReasonStopRequested)
		return errStopped
	}
	return err
}

// Records the cache the runtime reports against the plan's unfactored cache so future
// non-projected plans learn from real allocations. Returns true when an unprojected plan
// should be drawn again with the updated factor.
func (m *Manager) learnCache(ctx context.Context, logf func(string, ...any), in *instance, d *v1.Descriptor, measurements []*v1.Measurement) bool {
	plan := in.snapshot().GetPlan()
	measured := cacheMeasured(measurements)
	if m.Calibration == nil || plan == nil || plan.GetCacheBytes() == 0 || measured == 0 {
		return false
	}
	planned := float64(plan.GetCacheBytes())
	// A projected plan whose formula had no cache (ratio zero) holds only the tool's own size
	if plan.GetProjected() && plan.GetCacheRatio() <= 0 {
		logf("cache %s allocated against %s sized by %s", estimate.Human(measured), estimate.Human(uint64(planned)), in.rt.ID())
		return false
	}
	base := planned
	if r := plan.GetCacheRatio(); r > 0 {
		base /= r
	}
	if err := m.Calibration.RecordCache(ctx, in.rt.ID(), d.GetArchitecture(), measured, uint64(base)); err != nil {
		m.Log.Warn("cache calibration write failed", "err", err)
		return false
	}
	if plan.GetProjected() {
		logf("cache %s allocated against %s sized by %s", estimate.Human(measured), estimate.Human(uint64(planned)), in.rt.ID())
		return false
	}
	logf("cache %s allocated against %s planned, %s plans now scale their cache by %.2f", estimate.Human(measured), estimate.Human(uint64(base)), d.GetArchitecture(), m.Calibration.Ratio(in.rt.ID(), d.GetArchitecture()))
	return true
}

// Whether the runtime's allocated cache differs enough from the plan's cache that device total
// measurements would skew overhead calibration
func cacheMissized(plan *v1.MemoryPlan, measurements []*v1.Measurement) bool {
	measured := cacheMeasured(measurements)
	if measured == 0 || plan.GetCacheBytes() == 0 {
		return false
	}
	return math.Abs(float64(measured)/float64(plan.GetCacheBytes())-1) > 0.1
}

// The cache bytes a runtime's log reported on every side
func cacheMeasured(measurements []*v1.Measurement) uint64 {
	var total uint64
	for _, ms := range measurements {
		if strings.HasSuffix(ms.GetKey(), ".cache") {
			total += ms.GetBytes()
		}
	}
	return total
}

// Records what the runtime picked for the params the launch left unset, read from its log, as the instance's params
func (m *Manager) chosen(logf func(string, ...any), in *instance, lines []string) map[string]string {
	policy := in.rt.Policy()
	if policy == nil {
		return nil
	}
	rec := in.snapshot()
	picked := map[string]string{}
	read := func(readers map[string]func([]string) (string, bool), always bool) {
		for name, value := range readers {
			if _, set := rec.GetParams()[name]; set {
				continue
			}
			v, ok := value(lines)
			if ok {
				picked[name] = v
				logf("%s %s, chosen by %s", name, v, rec.GetRuntimeId())
			} else if always {
				logf("%s left %s to the runtime and its log names no value for it", rec.GetName(), name)
			}
		}
	}
	read(policy.Deferred, true)
	read(policy.Stated, false)
	if len(picked) == 0 {
		return nil
	}
	in.update(func(r *v1.Instance) {
		if r.Params == nil {
			r.Params = map[string]string{}
		}
		maps.Copy(r.Params, picked)
	})
	return picked
}

// Reports the inventory again at the params and plan the record holds after the runtime chose its own values
func (m *Manager) reinventory(in *instance, p *prepared) error {
	rec := in.snapshot()
	input := p.input()
	input.Plan = rec.GetPlan()
	inventory, err := in.rt.Inventory(input, rec.GetParams())
	if err != nil {
		return fmt.Errorf("inventory at the values %s chose: %w", rec.GetRuntimeId(), err)
	}
	in.update(func(r *v1.Instance) { r.Inventory = inventory })
	return nil
}

// Plans the run again at the values the runtime chose, so the record holds the context it runs
func (m *Manager) replan(ctx context.Context, logf func(string, ...any), in *instance, p *prepared, picked map[string]string) {
	if p.plan == nil || p.rt.Remote() || p.rt.Policy() == nil {
		return
	}
	plan, warning, err := m.Inspector.PlanOn(ctx, p.rt, p.install.GetId(), p.descriptor, p.planned, runtimes.Merge(p.layered, picked), true, p.res.placement(), p.stored.GetRepo(), p.stored, p.companions)
	if err != nil {
		logf("plan at the chosen values failed: %v", err)
		return
	}
	if warning != "" {
		logf("plan: %s", warning)
	}
	// Keep the original user-requested overrides distinct from runtime-picked values.
	if len(picked) > 0 {
		if req := p.plan.GetRequestedParams(); len(req) > 0 {
			plan.RequestedParams = maps.Clone(req)
		} else {
			plan.RequestedParams = nil
		}
	}
	in.update(func(r *v1.Instance) { r.Plan = plan })
}

// Whether a runtime loads nothing of the model onto this host, as the relay of a provider's model
func (m *Manager) remote(runtimeID string) bool {
	rt, err := m.Runtimes.Get(runtimeID)
	return err == nil && rt.Remote()
}

// Whether a launch answers no chat, so that no template renders a prompt for it whatever its repository carries
// beside the weights (e.g. diffusion servers or audio-only speech/transcription models built on an LLM backbone).
func chatless(rt runtimes.Runtime, rec *v1.Instance) bool {
	if runtimes.IsOpaque(rt) {
		return true
	}
	if rt.Kind() == v1.ModelKind_MODEL_KIND_DIFFUSION {
		return true
	}
	if ac := rec.GetInventory().GetAudio(); ac != nil {
		return !ac.GetChats()
	}
	if a, ok := rt.(runtimes.AudioServer); ok {
		_, chats := a.Audio(rec.GetParams(), rec.GetInventory())
		return !chats
	}
	return false
}

// Probes dynamic capabilities (media modes/defaults, speech/transcription traits, live voice/schema listings)
// into the instance's persisted RuntimeInventory and reads its chat template when applicable.
func (m *Manager) readTemplate(ctx context.Context, logf func(string, ...any), in *instance) (*v1.ChatTemplate, error) {
	rec := in.snapshot()
	var inv *v1.RuntimeInventory
	if rec.GetInventory() != nil {
		inv = proto.Clone(rec.GetInventory()).(*v1.RuntimeInventory)
	} else {
		inv = &v1.RuntimeInventory{}
	}
	var install *v1.Install
	if m.Installs != nil && rec.GetInstallId() != "" {
		install, _ = m.Installs.Get(ctx, rec.GetInstallId())
	}
	queries := runtimes.PopulateAudioInventory(in.rt, rec.GetParams(), m.servedDescriptor(in), install, inv)
	if prober, ok := in.rt.(runtimes.CapabilityProber); ok {
		if err := m.probeCapabilities(ctx, logf, rec, prober, inv); err != nil {
			return nil, err
		}
	}
	if len(queries) > 0 && rec.GetEndpoint() != "" {
		runtimes.ProbeSpeechQueries(ctx, rec.GetEndpoint(), queries, inv)
	}
	var tpl *v1.ChatTemplate
	// A provider renders the prompts of its own model; chatless runtimes (diffusion, audio-only) use no chat template.
	if !in.rt.Remote() && !chatless(in.rt, &v1.Instance{Params: rec.GetParams(), Inventory: inv}) {
		tpl = chattemplate.Describe(m.launchTemplate(rec))
		switch {
		case tpl.GetError() != "":
			logf("chat template: %s. Tool definitions pass through as the client sends them", tpl.GetError())
		case tpl.GetTools() == v1.ToolSupport_TOOL_SUPPORT_NATIVE:
			logf("chat template %s renders tools", tpl.GetSource())
		default:
			logf("chat template %s renders no tools. The gateway writes them into the prompt and parses the calls", tpl.GetSource())
		}
		if levels, toggle := chattemplate.ReasoningOptions(tpl); len(levels) > 0 || toggle {
			inv.Reasoning = &v1.ReasoningCapabilities{ReadsEffort: tpl.GetReadsEffort(), Efforts: levels, Toggle: toggle}
		}
	}
	in.update(func(r *v1.Instance) {
		r.Inventory = inv
	})
	return tpl, nil
}

// Polls a runtime's CapabilityProber until it succeeds or modesTimeout elapses.
func (m *Manager) probeCapabilities(ctx context.Context, logf func(string, ...any), rec *v1.Instance, prober runtimes.CapabilityProber, inv *v1.RuntimeInventory) error {
	pctx, cancel := context.WithTimeout(ctx, modesTimeout)
	defer cancel()
	for {
		err := prober.ProbeCapabilities(pctx, rec.GetEndpoint(), inv)
		if err == nil {
			if modes := runtimes.MediaModesOf(inv); len(modes) > 0 {
				logf("generates %s", strings.Join(modes, ", "))
			}
			return nil
		}
		select {
		case <-pctx.Done():
			return fmt.Errorf("capabilities of %s: %w", rec.GetName(), err)
		case <-time.After(modesPoll):
		}
	}
}

// Merges measurements by key, preserving old-only keys
func mergeMeasurements(old, fresh []*v1.Measurement) []*v1.Measurement {
	if len(fresh) == 0 {
		return old
	}
	seen := map[string]bool{}
	for _, m := range fresh {
		seen[m.GetKey()] = true
	}
	out := append([]*v1.Measurement(nil), fresh...)
	for _, m := range old {
		if !seen[m.GetKey()] {
			out = append(out, m)
		}
	}
	return out
}

// Whether every rank of a record runs its recorded command, and the pids of the ranks that do
func liveRanks(rec *v1.Instance) (bool, []int) {
	refs := rankRefs(rec)
	var live []int
	for _, ref := range refs {
		if proc.Running(int(ref.pid), ref.command) {
			live = append(live, int(ref.pid))
		}
	}
	return len(live) == len(refs), live
}

// Stops every process at once, waiting for all of them
func terminateAll(ctx context.Context, pids []int, grace time.Duration) {
	var wg sync.WaitGroup
	for _, pid := range pids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			proc.Terminate(ctx, pid, grace)
		}()
	}
	wg.Wait()
}

// Follows every rank of a live launch a previous daemon started, ranks past one supervised as one group
func (m *Manager) adoptRanks(rec *v1.Instance, grace time.Duration) (launch.Handle, error) {
	refs := rankRefs(rec)
	handles := make([]launch.Handle, 0, len(refs))
	stdinFIFO := ""
	if rec.GetInventory().GetCustom().GetStdin() && m.Dir != "" {
		stdinFIFO = m.stdinPath(rec.GetId())
	}
	for _, ref := range refs {
		var (
			h   launch.Handle
			err error
		)
		if ref.rank == 0 && stdinFIFO != "" {
			h, err = launch.AdoptWithStdin(int(ref.pid), m.rankLogPath(rec.GetId(), ref.rank), stdinFIFO)
		} else {
			h, err = launch.Adopt(int(ref.pid), m.rankLogPath(rec.GetId(), ref.rank))
		}
		if err != nil {
			if len(refs) > 1 {
				return nil, fmt.Errorf("rank %d pid %d: %w", ref.rank, ref.pid, err)
			}
			return nil, err
		}
		handles = append(handles, h)
	}
	if len(handles) == 1 {
		return handles[0], nil
	}
	return launch.NewGroup(handles, grace), nil
}

// Whether every rank of a record answers its health path now
func everyRankHealthy(rec *v1.Instance, path string) bool {
	client := &http.Client{Timeout: probeTimeout}
	for _, ref := range rankRefs(rec) {
		if !launch.Healthy(client, ref.endpoint+path) {
			return false
		}
	}
	return true
}

// Whether a record left by a previous daemon is launched again in place
func relaunches(rec *v1.Instance) bool {
	return rec.GetDesiredRunning() && rec.GetState() != v1.InstanceState_INSTANCE_STATE_FAILED && rec.GetSeat() == nil && rec.GetRequest() != nil
}

// Loads records, adopts live runtimes, finishes stops a previous daemon began, and relaunches wanted instances in place
func (m *Manager) Recover(ctx context.Context) error {
	loaded, err := m.load(ctx)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.list = loaded
	m.pruneLocked()
	m.mu.Unlock()
	var relaunch []*instance
	// The newest record of a name and slot relaunches, older ones of it lose their intent
	newest := map[string]*instance{}
	for _, in := range loaded {
		rec := in.snapshot()
		every, live := liveRanks(rec)
		alive := !Terminal(rec.GetState()) && every
		if !Terminal(rec.GetState()) && !every && len(live) > 0 {
			m.Log.Warn("stopping the ranks left of an instance that lost a rank", "name", rec.GetName(), "pids", live)
			terminateAll(ctx, live, in.grace())
		}
		switch {
		case in.rt == nil:
			if alive {
				m.Log.Warn("stopping instance whose runtime manifest is gone", "name", rec.GetName(), "runtime", rec.GetRuntimeId(), "pids", live)
				terminateAll(ctx, live, runtimes.DefaultStopGrace)
			}
			if !Terminal(rec.GetState()) || relaunches(rec) {
				in.update(func(r *v1.Instance) {
					r.State, r.StoppedAt = v1.InstanceState_INSTANCE_STATE_FAILED, timestamppb.Now()
					r.Error = fmt.Sprintf("runtime %s is no longer registered", rec.GetRuntimeId())
				})
			}
		case alive && rec.GetDesiredRunning() && rec.GetState() != v1.InstanceState_INSTANCE_STATE_STOPPING:
			m.adopt(ctx, in)
		case alive:
			m.Log.Info("finishing the stop a previous daemon began", "name", rec.GetName(), "pids", live)
			terminateAll(ctx, live, in.grace())
			in.update(func(r *v1.Instance) {
				r.State, r.Error, r.StoppedAt = v1.InstanceState_INSTANCE_STATE_STOPPED, db.RestartNote, timestamppb.Now()
			})
		case rec.GetState() == v1.InstanceState_INSTANCE_STATE_IDLE && rec.GetDesiredRunning():
			if err := m.register(ctx, in, nil); err != nil {
				m.Log.Warn("idle instance route not named", "name", rec.GetName(), "err", err)
			}
			in.startLoop(nil, false)
		case relaunches(rec):
			key := rec.GetName() + "\x00" + rec.GetSlotId()
			if older := newest[key]; older != nil {
				older.update(func(r *v1.Instance) { r.DesiredRunning = false })
			}
			newest[key] = in
		case !Terminal(rec.GetState()):
			in.update(func(r *v1.Instance) {
				r.State, r.Error, r.StoppedAt = v1.InstanceState_INSTANCE_STATE_STOPPED, db.RestartNote, timestamppb.Now()
			})
		}
	}
	for _, in := range newest {
		if in.snapshot().GetDesiredRunning() {
			relaunch = append(relaunch, in)
		}
	}
	sort.Slice(relaunch, func(i, j int) bool {
		return relaunch[i].snapshot().GetCreatedAt().AsTime().Before(relaunch[j].snapshot().GetCreatedAt().AsTime())
	})
	var wanted []*instance
	for _, in := range relaunch {
		rec := in.snapshot()
		if m.conflict(rec.GetName(), rec.GetSlotId(), rec.GetId()) {
			m.Log.Warn("not relaunched, another live instance took the name", "name", rec.GetName())
			continue
		}
		in.revive()
		if err := m.register(ctx, in, nil); err != nil {
			m.Log.Warn("relaunch route not named", "name", rec.GetName(), "err", err)
		}
		wanted = append(wanted, in)
	}
	if len(wanted) > 0 {
		go m.relaunchAll(ctx, wanted)
	}
	return nil
}

// Relaunches revived records one after another so each plan accounts for the launches before it
func (m *Manager) relaunchAll(ctx context.Context, list []*instance) {
	for _, in := range list {
		if ctx.Err() != nil {
			return
		}
		rec := in.snapshot()
		if Terminal(rec.GetState()) || in.stopWanted() {
			continue
		}
		m.Log.Info("relaunching", "name", rec.GetName())
		first := in.launchAttempt("relaunch "+rec.GetName(), nil)
		in.startLoop(first, false)
		select {
		case <-first.finished:
		case <-ctx.Done():
			return
		}
	}
}

// Opens a final record again for a relaunch in place
func (in *instance) revive() {
	in.mu.Lock()
	in.exited, in.exitOnce = make(chan struct{}), &sync.Once{}
	in.mu.Unlock()
	in.update(func(r *v1.Instance) { reopen(r, db.RestartNote) })
}

// Marks a reopened record starting with its last run's error, what triage read of it, times, measurements, allocation and health cleared, the note saying why it starts again
func reopen(r *v1.Instance, note string) {
	gen := r.GetGeneration()
	r.State, r.Error, r.Triage, r.StoppedAt, r.ReadyAt, r.Affinity, r.Measurements, r.Allocation = v1.InstanceState_INSTANCE_STATE_STARTING, "", nil, nil, nil, nil, nil, nil
	unhealthy(r)
	r.Conditions = SetCondition(r.Conditions, CondLaunched, false, ReasonLaunching, note, gen)
	r.Conditions = SetCondition(r.Conditions, CondReady, false, ReasonStarting, note, gen)
}

// Adopts every rank of a live runtime, restoring a missing inventory, serving at once when healthy, else verifying in a task
func (m *Manager) adopt(ctx context.Context, in *instance) {
	rec := in.snapshot()
	handle, err := m.adoptRanks(rec, in.grace())
	if err == nil && rec.GetInventory() == nil {
		var inventory *v1.RuntimeInventory
		if inventory, err = m.recordedInventory(ctx, rec); err == nil {
			in.update(func(r *v1.Instance) { r.Inventory = inventory })
			rec = in.snapshot()
		}
	}
	if err != nil {
		_, live := liveRanks(rec)
		m.Log.Warn("adoption failed, stopping the process to launch it again", "name", rec.GetName(), "pids", live, "err", err)
		terminateAll(ctx, live, in.grace())
		in.update(func(r *v1.Instance) {
			r.State, r.Error, r.StoppedAt = v1.InstanceState_INSTANCE_STATE_STOPPED, "adoption failed: "+err.Error(), timestamppb.Now()
		})
		if relaunches(in.snapshot()) {
			in.revive()
			go m.relaunchAll(ctx, []*instance{in})
		}
		return
	}
	in.attach(handle)
	if err := m.register(ctx, in, nil); err != nil {
		m.Log.Warn("adopted instance route not named", "name", rec.GetName(), "err", err)
	}
	if rec.GetSeat() != nil {
		m.adoptSeat(in, handle)
		return
	}
	if runtimes.IsOpaque(in.rt) {
		spec := customRuntimeSpec(in.rt, rec)
		ports := map[string]int{}
		hosts := map[string]string{}
		for _, pb := range rec.GetInventory().GetCustom().GetPorts() {
			ports[pb.GetName()] = int(pb.GetPort())
			h := bindHost
			if hostPart, _, splitErr := net.SplitHostPort(pb.GetAddress()); splitErr == nil && hostPart != "" {
				h = hostPart
			}
			hosts[pb.GetName()] = h
		}
		workDir := rec.GetInventory().GetCustom().GetStateDir()
		in.setCustomRuntime(spec, ports, hosts, workDir, nil)
		in.setHealth(customRoleHealth(spec))
		if rec.GetState() == v1.InstanceState_INSTANCE_STATE_READY && in.customProbeOnce() {
			if err := m.publish(ctx, in); err == nil {
				now := time.Now()
				in.mu.Lock()
				in.readyAt, in.healthWritten = now, now
				in.mu.Unlock()
				gen := rec.GetGeneration()
				in.update(func(r *v1.Instance) {
					r.Healthy, r.LastHealthAt, r.ObservedGeneration = true, timestamppb.New(now), gen
					r.Conditions = SetCondition(r.Conditions, CondReady, true, ReasonPublished, "adopted after a daemon restart", gen)
					r.Conditions = SetCondition(r.Conditions, CondHealthy, true, ReasonProbeOK, "", gen)
				})
				m.Log.Info("adopted running custom instance", "name", rec.GetName(), "pids", pidsText(rec))
				in.startLoop(nil, true)
				return
			}
		}
		in.update(func(r *v1.Instance) {
			r.State, r.ReadyAt = v1.InstanceState_INSTANCE_STATE_STARTING, nil
		})
		m.Log.Info("adopted custom instance still starting", "name", rec.GetName(), "pid", rec.GetPid())
		bundleDir := rec.GetInventory().GetCustom().GetBundleDir()
		adoptInput := runtimes.Launch{
			Name:       rec.GetName(),
			InstanceID: rec.GetId(),
			SlotID:     rec.GetSlotId(),
			BundleDir:  bundleDir,
			StateDir:   workDir,
			Ports:      maps.Clone(ports),
		}
		ephemeralPort := ""
		for _, cp := range spec.GetPorts() {
			if cp.GetBind() == v1.CustomBindMode_CUSTOM_BIND_MODE_EPHEMERAL && ports[cp.GetName()] == 0 {
				ephemeralPort = cp.GetName()
				break
			}
		}
		first := in.startAttempt("adopt "+rec.GetName(), func(ctx context.Context, h *tasks.Handle) error {
			h.Logf("adopted pid %d left running by the previous daemon", rec.GetPid())
			if err := m.waitCustomReady(ctx, h, in, handle, spec, ports, hosts, ephemeralPort, adoptInput, workDir, nil); err != nil {
				if !errors.Is(err, errStopped) {
					err = m.launchError(in, err)
					logHits(h, in)
				}
				return err
			}
			handle.Sync()
			tpl, err := m.readTemplate(ctx, h.Logf, in)
			if err != nil {
				return m.abandon(h, in, handle, err)
			}
			if err := m.publish(ctx, in); err != nil {
				return m.abandon(h, in, handle, err)
			}
			m.ready(h, in, rec.GetGeneration(), in.rt.Measure(handle.Log().Tail(0)), tpl)
			return nil
		})
		in.startLoop(first, false)
		return
	}
	in.setHealth(runtimes.RoleHealth{Kind: runtimes.HealthHTTP, Path: in.rt.Health().Path, Interval: in.rt.Health().Interval, SlowAfter: in.rt.Health().SlowAfter})
	if rec.GetState() == v1.InstanceState_INSTANCE_STATE_READY && everyRankHealthy(rec, in.rt.Health().Path) {
		handle.Sync()
		measurements := in.rt.Measure(handle.Log().Tail(0))
		tpl, tplErr := m.readTemplate(ctx, func(format string, args ...any) {
			m.Log.Debug(fmt.Sprintf(format, args...), "name", rec.GetName())
		}, in)
		if tplErr != nil {
			m.Log.Warn("adopted instance capabilities not read, verifying it again", "name", rec.GetName(), "err", tplErr)
		} else if err := m.publish(ctx, in); err != nil {
			m.Log.Warn("adopted instance not published, verifying it again", "name", rec.GetName(), "err", err)
		} else {
			now := time.Now()
			in.mu.Lock()
			in.readyAt, in.healthWritten = now, now
			in.mu.Unlock()
			gen := rec.GetGeneration()
			in.update(func(r *v1.Instance) {
				r.Measurements = mergeMeasurements(r.Measurements, measurements)
				if tpl != nil {
					r.Template = tpl
				}
				r.Healthy, r.LastHealthAt, r.ObservedGeneration = true, timestamppb.New(now), gen
				for _, rr := range r.GetRanks() {
					rr.Healthy = true
				}
				r.Conditions = SetCondition(r.Conditions, CondReady, true, ReasonPublished, "adopted after a daemon restart", gen)
				r.Conditions = SetCondition(r.Conditions, CondHealthy, true, ReasonProbeOK, "", gen)
			})
			m.Log.Info("adopted running instance", "name", rec.GetName(), "pids", pidsText(rec), "endpoints", endpointsText(rec))
			in.startLoop(nil, true)
			return
		}
	}
	in.update(func(r *v1.Instance) {
		r.State, r.ReadyAt = v1.InstanceState_INSTANCE_STATE_STARTING, nil
	})
	m.Log.Info("adopted instance still starting", "name", rec.GetName(), "pid", rec.GetPid())
	first := in.startAttempt("adopt "+rec.GetName(), func(ctx context.Context, h *tasks.Handle) error {
		h.Logf("adopted pid %d left running by the previous daemon", rec.GetPid())
		if err := m.waitReady(ctx, h, in, handle); err != nil {
			if !errors.Is(err, errStopped) {
				err = m.launchError(in, err)
				logHits(h, in)
			}
			return err
		}
		handle.Sync()
		tpl, err := m.readTemplate(ctx, h.Logf, in)
		if err != nil {
			return m.abandon(h, in, handle, err)
		}
		if err := m.publish(ctx, in); err != nil {
			return m.abandon(h, in, handle, err)
		}
		m.ready(h, in, rec.GetGeneration(), in.rt.Measure(handle.Log().Tail(0)), tpl)
		return nil
	})
	in.startLoop(first, false)
}
