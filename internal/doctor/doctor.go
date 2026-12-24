// Package doctor probes the host and checks every dependency as a task.
package doctor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/tasks"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"github.com/lotekrelay/nebu/pkg/store"
)

// The task kind a check runs under
const Kind = "probe"

// Severity of one check
type status int

const (
	ok status = iota
	warn
	fail
)

func (s status) String() string {
	switch s {
	case warn:
		return "warn"
	case fail:
		return "fail"
	}
	return "ok"
}

// Checks host probes, devices, storage, runtimes, recipes, and sources.
type Doctor struct {
	Host     *host.Prober
	Runtimes *runtimes.Registry
	Sources  *sources.Registry
	Store    *store.Store
	DB       *db.DB
	Installs *installs.Manager
	Tasks    *tasks.Manager
	MinFree  atomic.Uint64

	mu      sync.Mutex
	running *v1.Task
	// Whether a check task is running, cleared as its run returns
	busy bool
	// Whether a probe was forced while one ran, so another starts once it ends
	again bool
}

// Starts a check task or returns the active one. Logs each result and fails
// if any check fails.
func (d *Doctor) Start(ctx context.Context) (*v1.Task, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy {
		t, _, err := d.Tasks.Get(d.running.GetId())
		return t, err
	}
	return d.startLocked(), nil
}

// Starts a check task that probes the host after this call, queued behind one already running
func (d *Doctor) Force() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.busy {
		d.again = true
		return
	}
	d.startLocked()
}

// Starts a check task, busy until its run returns
func (d *Doctor) startLocked() *v1.Task {
	d.busy = true
	d.running = d.Tasks.Start(Kind, "Probe host", nil, func(ctx context.Context, h *tasks.Handle) error {
		defer d.finished()
		return d.run(ctx, h)
	})
	return d.running
}

// Ends a check task, starting the one forced while it ran unless the daemon is shutting down
func (d *Doctor) finished() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.busy = false
	if d.again && !d.Tasks.Closed() {
		d.again = false
		d.startLocked()
	}
}

// Check result and suggested action.
type check struct {
	id      string
	status  status
	summary string
	hint    string
}

func (d *Doctor) run(ctx context.Context, h *tasks.Handle) error {
	h.Progress(0, 0, "probing")
	profile, err := d.Host.Profile(ctx, true)
	if err != nil {
		return err
	}
	var checks []check
	add := func(id string, st status, summary, hint string) {
		checks = append(checks, check{id: id, status: st, summary: summary, hint: hint})
	}
	for _, p := range profile.GetProbes() {
		switch p.GetStatus() {
		case v1.ProbeStatus_PROBE_STATUS_FAILED:
			add("probe."+p.GetProbeId(), warn, p.GetDetail(), "fix the tool the probe runs")
		case v1.ProbeStatus_PROBE_STATUS_SKIPPED:
			add("probe."+p.GetProbeId(), ok, "skipped, "+p.GetDetail(), "")
		default:
			add("probe."+p.GetProbeId(), ok, p.GetDetail(), "")
		}
	}
	var gpus []string
	for _, dev := range profile.GetDevices() {
		if dev.GetKind() == v1.DeviceKind_DEVICE_KIND_GPU {
			gpus = append(gpus, fmt.Sprintf("%s %s", dev.GetName(), estimate.Human(dev.GetMemoryTotalBytes())))
		}
	}
	if len(gpus) == 0 {
		add("devices.gpu", warn, "no GPU probed", "install the vendor management tool so a probe can see the device")
	} else {
		add("devices.gpu", ok, strings.Join(gpus, ", "), "")
	}
	hostPool := false
	for _, pl := range profile.GetPools() {
		if pl.GetKind() == v1.PoolKind_POOL_KIND_HOST || pl.GetKind() == v1.PoolKind_POOL_KIND_UNIFIED {
			hostPool = true
			add("pools."+pl.GetId(), ok, estimate.Human(pl.GetTotalBytes())+" total", "")
		}
	}
	if !hostPool {
		add("pools.host", warn, "no host memory pool probed", "host offload cannot be planned without a memory probe")
	}
	if numa := profile.GetNuma(); numa != nil && len(numa.GetNodes()) > 0 {
		var cpus, physical int
		for _, n := range numa.GetNodes() {
			cpus += len(n.GetCpus())
			physical += len(n.GetPhysicalCpus())
		}
		summary := fmt.Sprintf("%d node(s), %d CPUs (%d physical)", len(numa.GetNodes()), cpus, physical)
		if allowed := affinity.FormatList(numa.GetAllowedNodes()); allowed != "" {
			summary += ", allowed nodes " + allowed
		}
		add("numa.topology", ok, summary, "")
		if numa.GetCpuAffinityPermitted() {
			add("numa.cpu_affinity", ok, "sched_setaffinity permitted (CPUs "+affinity.FormatList(numa.GetAllowedCpus())+")", "")
		} else {
			add("numa.cpu_affinity", warn, numa.GetCpuAffinityError(), "check container cpuset or seccomp settings")
		}
		if numa.GetMemoryPolicyPermitted() {
			add("numa.memory_policy", ok, "set_mempolicy permitted (nodes "+affinity.FormatList(numa.GetAllowedNodes())+")", "")
		} else {
			add("numa.memory_policy", warn, numa.GetMemoryPolicyError(), "add cap_add: [SYS_NICE] or allow set_mempolicy in container seccomp for NUMA memory binding")
		}
	}
	if mem := profile.GetMemory(); mem != nil && mem.GetPopulatedDimms() > 0 {
		parts := []string{fmt.Sprintf("%d/%d DIMMs", mem.GetPopulatedDimms(), mem.GetTotalSlots())}
		if mem.GetMemoryType() != "" {
			if mem.GetConfiguredSpeedMts() > 0 {
				parts = append(parts, fmt.Sprintf("%s-%d", mem.GetMemoryType(), mem.GetConfiguredSpeedMts()))
			} else {
				parts = append(parts, mem.GetMemoryType())
			}
		}
		if mem.GetChannelsPerSocket() > 0 {
			parts = append(parts, fmt.Sprintf("%d ch/socket", mem.GetChannelsPerSocket()))
		}
		if mem.GetTheoreticalBandwidthGbps() > 0 {
			parts = append(parts, fmt.Sprintf("%.1f GB/s theoretical", mem.GetTheoreticalBandwidthGbps()))
		}
		add("memory.subsystem", ok, strings.Join(parts, ", "), "")
	}
	if tel := profile.GetTelemetry(); tel != nil {
		if tel.GetPerfAvailable() {
			scope := "user-space (:u)"
			if tel.GetPerfKernelCounters() {
				scope = "kernel+user"
			}
			summary := fmt.Sprintf("%s (%s)", cmp.Or(tel.GetPerfBackend(), "perf"), scope)
			if tel.GetPerfBinary() != "" {
				summary += ", binary " + tel.GetPerfBinary()
			}
			add("telemetry.perf", ok, summary, "")
		} else {
			summary := cmp.Or(tel.GetPerfUnavailableReason(), "Linux perf PMU counters unavailable")
			hint := cmp.Or(tel.GetPerfHint(), "grant CAP_PERFMON, allow perf_event_open in container seccomp, set kernel.perf_event_paranoid<=2, or configure NEBU_BENCHMARKS_PERF_BIN")
			add("telemetry.perf", warn, summary, hint)
		}
		hasNvidia := false
		for _, dev := range profile.GetDevices() {
			if dev.GetVendor() == "nvidia" {
				hasNvidia = true
				break
			}
		}
		if tel.GetPcieThroughputAvailable() {
			add("telemetry.pcie", ok, "NVML PCIe RX/TX throughput supported", "")
		} else if hasNvidia || tel.GetNvmlAvailable() {
			summary := cmp.Or(tel.GetPcieUnavailableReason(), "NVML PCIe RX/TX throughput unavailable")
			add("telemetry.pcie", warn, summary, "benchmark GPU telemetry continues with core metrics or nvidia-smi dmon fallback")
		}
	}
	for _, st := range profile.GetStorage() {
		summary := fmt.Sprintf("%s free of %s for %s", estimate.Human(st.GetFreeBytes()), estimate.Human(st.GetTotalBytes()), strings.Join(st.GetUses(), ", "))
		if floor := d.MinFree.Load(); st.GetFreeBytes() < floor {
			add("storage."+st.GetPath(), warn, summary, fmt.Sprintf("below %s, models will not fit", estimate.Human(floor)))
		} else {
			add("storage."+st.GetPath(), ok, summary, "")
		}
	}
	if d.DB != nil {
		if st, err := d.DB.Stats(ctx); err != nil {
			add("database", warn, err.Error(), "check permissions on nebu.db")
		} else {
			summary := fmt.Sprintf("%s (WAL %s, %s reclaimable, auto_vacuum %s)",
				estimate.Human(st.FileBytes), estimate.Human(st.WALBytes), estimate.Human(st.ReclaimableBytes), st.AutoVacuum)
			if st.BackupBytes > 0 {
				summary += fmt.Sprintf(", %d backups holding %s", len(st.Backups), estimate.Human(st.BackupBytes))
			}
			switch {
			case st.ReclaimableBytes >= 256<<20 || (st.AutoVacuum == "none" && st.FileBytes >= 256<<20):
				add("database", warn, summary, "run nebu db compact")
			case st.BackupBytes >= 1<<30:
				add("database", warn, summary, "run nebu db compact --prune-backups")
			default:
				add("database", ok, summary, "")
			}
		}
	}
	if st, err := d.Store.Status(); err != nil {
		add("store", fail, err.Error(), "check permissions on the store directory")
	} else {
		summary := fmt.Sprintf("%d models, %d blobs, %s", st.GetModels(), st.GetBlobs(), estimate.Human(st.GetBlobBytes()))
		if st.GetPartials() > 0 {
			add("store", warn, fmt.Sprintf("%s, %d partial downloads holding %s", summary, st.GetPartials(), estimate.Human(st.GetPartialBytes())), "pull again to resume or run nebu store gc --partials")
		} else {
			add("store", ok, summary, "")
		}
	}
	for _, rt := range d.Runtimes.List() {
		id := "runtime." + rt.ID()
		compatible, unmet := runtimes.Compatible(rt, profile)
		if !compatible {
			add(id, warn, "needs "+strings.Join(unmet, ", "), "")
			continue
		}
		list, err := d.Installs.List(ctx, rt.ID())
		switch {
		case err != nil:
			add(id, fail, err.Error(), "check permissions on the data directory")
		case len(list) == 0:
			add(id, warn, "compatible, not installed", "nebu runtimes install "+rt.ID())
		default:
			add(id, ok, fmt.Sprintf("%d installs, newest %s %s", len(list), list[0].GetVersion(), list[0].GetPath()), "")
		}
	}
	recipes, err := d.Installs.ListRecipes(ctx, "")
	if err != nil {
		add("recipes", fail, err.Error(), "check the host profile")
	}
	for _, rs := range recipes {
		id := "recipe." + rs.GetRecipe().GetId()
		where := "variant " + rs.GetVariant()
		if rs.GetVariant() == "" {
			where = "no variant selected"
		}
		if len(rs.GetUnmet()) > 0 {
			add(id, warn, where+", "+strings.Join(rs.GetUnmet(), ", "), "install the tools or build in a container with nebu build --sandbox oci --image IMAGE")
			continue
		}
		detail := where + " on the host"
		if rs.GetSandbox() == v1.SandboxKind_SANDBOX_KIND_OCI {
			detail = where + " through " + rs.GetSandboxCli()
		}
		add(id, ok, detail, "")
	}
	h.Progress(0, 0, "asking every source")
	// Check sources concurrently.
	cfgs := d.Sources.List()
	errs := make([]error, len(cfgs))
	var wg sync.WaitGroup
	for i, cfg := range cfgs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			src, err := d.Sources.Get(cfg.GetId())
			if err == nil {
				_, err = src.Search(ctx, &v1.SearchRequest{Limit: 1})
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	for i, cfg := range cfgs {
		// A provider nobody has added a credential for yet is enabled: its models are listed to each caller under their own
		if errors.Is(errs[i], sources.ErrNoCredential) {
			add("source."+cfg.GetId(), ok, "enabled", "")
		} else if errs[i] != nil {
			add("source."+cfg.GetId(), fail, errs[i].Error(), "check network, endpoint, and token")
		} else {
			add("source."+cfg.GetId(), ok, "reachable", "")
		}
	}
	counts := map[status]int{}
	for _, c := range checks {
		counts[c.status]++
		line := fmt.Sprintf("%-4s %s  %s", c.status, c.id, c.summary)
		if c.hint != "" {
			line += "  (" + c.hint + ")"
		}
		h.Logf("%s", line)
	}
	summary := fmt.Sprintf("%d ok", counts[ok])
	if counts[warn] > 0 {
		summary += fmt.Sprintf(", %d warnings", counts[warn])
	}
	if counts[fail] > 0 {
		summary += fmt.Sprintf(", %d failed", counts[fail])
	}
	h.Progress(uint64(len(checks)), uint64(len(checks)), summary)
	if counts[fail] > 0 {
		return errors.New(summary)
	}
	return nil
}
