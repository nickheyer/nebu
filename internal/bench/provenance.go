package bench

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// fileSHA256 computes and caches the SHA-256 hex digest of a binary keyed by path, size, and mtime.
func (m *Manager) fileSHA256(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return ""
	}
	key := fmt.Sprintf("%s|%d|%d", filepath.Clean(path), info.Size(), info.ModTime().UnixNano())
	m.mu.Lock()
	if cached, ok := m.hashCache[key]; ok {
		m.mu.Unlock()
		return cached
	}
	m.mu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	sum := hex.EncodeToString(h.Sum(nil))

	m.mu.Lock()
	if m.hashCache == nil {
		m.hashCache = map[string]string{}
	}
	m.hashCache[key] = sum
	m.mu.Unlock()
	return sum
}

type provenanceInput struct {
	executablePath    string
	install           *v1.Install
	stored            *v1.StoredModel
	weightsPath       string
	effectiveLoadMode string
	command           []string
	envOverrides      map[string]string
	profile           *v1.HostProfile
	devices           []*v1.Device
	slot              *v1.Slot
	caps              *runtimes.BenchCapabilities
	runtimeDefaults   map[string]string
}

func (m *Manager) buildProvenance(ctx context.Context, in provenanceInput) *v1.BenchmarkProvenance {
	prov := &v1.BenchmarkProvenance{
		ExecutablePath:    in.executablePath,
		ExecutableSha256:  m.fileSHA256(in.executablePath),
		EffectiveLoadMode: in.effectiveLoadMode,
		Command:           redact.Args(in.command),
		EnvOverrides:      redact.Env(in.envOverrides),
	}

	if in.install != nil {
		prov.RuntimeVersion = strings.TrimSpace(in.install.GetVersion())
		prov.BuildId = strings.TrimSpace(in.install.GetBuildId())
		prov.BuildCommit = buildCommitOf(in.install)
		if prov.BuildId != "" && m.DB != nil {
			if b, err := m.DB.GetBuild(ctx, prov.BuildId); err == nil && b != nil {
				if prov.BuildCommit == "" {
					prov.BuildCommit = strings.TrimSpace(b.GetCommit())
				}
				prov.BuildVariant = strings.TrimSpace(b.GetVariant())
				if len(b.GetVars()) > 0 {
					prov.BuildVars = redact.Params(b.GetVars())
				}
				if len(b.GetPatches()) > 0 {
					prov.BuildPatches = slices.Clone(b.GetPatches())
				}
			}
		}
	}

	if in.stored != nil {
		prov.ModelRevision = strings.TrimSpace(in.stored.GetRevision())
		prov.ModelCommit = strings.TrimSpace(in.stored.GetCommit())
		prov.ModelFormat = strings.TrimSpace(in.stored.GetFormatId())
		prov.ModelBytes = in.stored.GetBytes()
		prov.WeightsSha256 = weightsDigestOf(in.stored, in.weightsPath)
	}
	if prov.ModelBytes == 0 && in.weightsPath != "" {
		if info, err := os.Stat(in.weightsPath); err == nil && !info.IsDir() {
			prov.ModelBytes = uint64(info.Size())
		}
	}

	if in.slot != nil {
		prov.SlotName = strings.TrimSpace(in.slot.GetName())
	}

	populateHostProvenance(prov, in.profile, in.devices)

	defaults := map[string]string{}
	if in.caps != nil {
		for _, flagName := range trackedBenchDefaultFlags {
			if f, ok := in.caps.Lookup(flagName); ok && strings.TrimSpace(f.Default) != "" {
				defaults[f.Canonical] = strings.TrimSpace(f.Default)
			}
		}
	}
	for k, v := range in.runtimeDefaults {
		if strings.TrimSpace(v) != "" {
			defaults[k] = strings.TrimSpace(v)
		}
	}
	if len(defaults) > 0 {
		prov.RuntimeDefaults = redact.Params(defaults)
	}

	return prov
}

var trackedBenchDefaultFlags = []string{
	"--load-mode",
	"--mmap",
	"--mlock",
	"--direct-io",
	"--flash-attn",
	"--batch-size",
	"--ubatch-size",
	"--threads",
	"--n-gpu-layers",
	"--n-cpu-moe",
	"--cache-type-k",
	"--cache-type-v",
	"--repetitions",
	"--split-mode",
}

func weightsDigestOf(stored *v1.StoredModel, weightsPath string) string {
	if stored == nil {
		return ""
	}
	cleanTarget := ""
	if weightsPath != "" {
		cleanTarget = filepath.Clean(weightsPath)
	}
	var fallback string
	for _, sa := range stored.GetArtifacts() {
		if sa.GetArtifact().GetRole() != v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			continue
		}
		dig := normalizeDigest(cmp.Or(sa.GetDigest(), sa.GetArtifact().GetSha256()))
		if dig == "" {
			continue
		}
		if cleanTarget != "" && sa.GetPath() != "" && filepath.Clean(sa.GetPath()) == cleanTarget {
			return dig
		}
		if fallback == "" {
			fallback = dig
		}
	}
	return fallback
}

func normalizeDigest(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(strings.ToLower(raw), "sha256:"); ok {
		return after
	}
	return raw
}

func populateHostProvenance(prov *v1.BenchmarkProvenance, prof *v1.HostProfile, targetDevices []*v1.Device) {
	if prov == nil {
		return
	}
	gpuSource := targetDevices
	if len(gpuSource) == 0 && prof != nil {
		gpuSource = prof.GetDevices()
	}
	var gpuNames []string
	for _, d := range gpuSource {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_GPU && d.GetKind() != v1.DeviceKind_DEVICE_KIND_ACCELERATOR {
			continue
		}
		if name := strings.TrimSpace(d.GetName()); name != "" {
			gpuNames = append(gpuNames, name)
		}
		if prov.GpuDriverVersion == "" {
			prov.GpuDriverVersion = cmp.Or(
				strings.TrimSpace(d.GetFacts()["driver_version"]),
				strings.TrimSpace(d.GetFacts()["driver"]),
			)
		}
	}
	if len(gpuNames) > 0 {
		prov.GpuNames = gpuNames
	}

	if prof == nil {
		return
	}
	for _, d := range prof.GetDevices() {
		if d.GetKind() != v1.DeviceKind_DEVICE_KIND_CPU {
			continue
		}
		if prov.CpuModel == "" {
			prov.CpuModel = strings.TrimSpace(d.GetName())
		}
		if prov.CpuCores == 0 {
			if n, err := strconv.ParseUint(strings.TrimSpace(d.GetFacts()["cores"]), 10, 32); err == nil {
				prov.CpuCores = uint32(n)
			}
		}
		if prov.CpuThreads == 0 {
			if n, err := strconv.ParseUint(strings.TrimSpace(d.GetFacts()["threads"]), 10, 32); err == nil {
				prov.CpuThreads = uint32(n)
			}
		}
	}
	if topo := prof.GetNuma(); topo != nil {
		if prov.CpuCores == 0 && topo.GetTotalPhysicalCpus() > 0 {
			prov.CpuCores = topo.GetTotalPhysicalCpus()
		}
		if prov.CpuThreads == 0 && topo.GetTotalCpus() > 0 {
			prov.CpuThreads = topo.GetTotalCpus()
		}
		prov.NumaSummary = formatNumaSummary(topo)
	}
}

func formatNumaSummary(topo *v1.NumaTopology) string {
	if topo == nil || len(topo.GetNodes()) == 0 {
		return ""
	}
	var parts []string
	for _, n := range topo.GetNodes() {
		cpuRange := n.GetCpusRange()
		if cpuRange == "" && len(n.GetCpus()) > 0 {
			cpuRange = affinity.FormatList(n.GetCpus())
		}
		entry := fmt.Sprintf("node%d", n.GetId())
		if cpuRange != "" {
			entry += "=" + cpuRange
		}
		if n.GetMemoryTotalBytes() > 0 {
			entry += fmt.Sprintf(" (%s)", estimate.Human(n.GetMemoryTotalBytes()))
		}
		parts = append(parts, entry)
	}
	noun := "nodes"
	if len(topo.GetNodes()) == 1 {
		noun = "node"
	}
	return fmt.Sprintf("%d %s: %s", len(topo.GetNodes()), noun, strings.Join(parts, "; "))
}

// mergeBenchRowProvenance enriches provenance.RuntimeDefaults with runtime metadata
// reported by llama-bench JSON rows (cpu_info, gpu_info, backends, load_mode, etc.).
func mergeBenchRowProvenance(prov *v1.BenchmarkProvenance, row llamaBenchRow) {
	if prov == nil {
		return
	}
	if prov.BuildCommit == "" && row.BuildCommit != "" {
		prov.BuildCommit = row.BuildCommit
	}
	if prov.RuntimeDefaults == nil {
		prov.RuntimeDefaults = map[string]string{}
	}
	setIfEmpty := func(k, v string) {
		v = strings.TrimSpace(v)
		if v != "" && prov.RuntimeDefaults[k] == "" {
			prov.RuntimeDefaults[k] = v
		}
	}
	setIfEmpty("cpu_info", row.CPUInfo)
	setIfEmpty("gpu_info", row.GPUInfo)
	setIfEmpty("backends", row.Backends)
	setIfEmpty("model_type", row.ModelType)
	if row.BuildNumber > 0 {
		setIfEmpty("build_number", strconv.Itoa(row.BuildNumber))
	}
	if row.ModelSize > 0 {
		setIfEmpty("model_size_bytes", strconv.FormatUint(row.ModelSize, 10))
	}
	if row.ModelNParams > 0 {
		setIfEmpty("model_n_params", strconv.FormatUint(row.ModelNParams, 10))
	}
	if row.NThreads != nil {
		setIfEmpty("n_threads", strconv.Itoa(*row.NThreads))
	}
	if lm := resolveRowLoadMode(row, ""); lm != "" {
		setIfEmpty("load_mode", lm)
		if prov.EffectiveLoadMode == "" || prov.EffectiveLoadMode == "auto" {
			prov.EffectiveLoadMode = lm
		}
	}
	if b, ok := parseJSONBool(row.UseMmap); ok {
		setIfEmpty("use_mmap", strconv.FormatBool(b))
	}
	if b, ok := parseJSONBool(row.UseMlock); ok {
		setIfEmpty("use_mlock", strconv.FormatBool(b))
	}
	if b, ok := parseJSONBool(row.UseDirectIO); ok {
		setIfEmpty("use_direct_io", strconv.FormatBool(b))
	}
}
