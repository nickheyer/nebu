package bench

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/text"
)

const bundleSchemaVersion = "nebu.benchmark.bundle/v1"

type exportHardwareInventory struct {
	GPUDriverVersion string          `json:"gpu_driver_version,omitempty"`
	GPUNames         []string        `json:"gpu_names,omitempty"`
	CPUModel         string          `json:"cpu_model,omitempty"`
	CPUCores         uint32          `json:"cpu_cores,omitempty"`
	CPUThreads       uint32          `json:"cpu_threads,omitempty"`
	NUMASummary      string          `json:"numa_summary,omitempty"`
	HostProfile      json.RawMessage `json:"host_profile,omitempty"`
}

type exportTelemetrySection struct {
	SampleCount uint32            `json:"sample_count"`
	PhaseSpans  []json.RawMessage `json:"phase_spans,omitempty"`
	Samples     []json.RawMessage `json:"samples,omitempty"`
}

type exportBundleJSON struct {
	SchemaVersion     string                  `json:"schema_version"`
	ExportedAt        string                  `json:"exported_at"`
	Benchmark         json.RawMessage         `json:"benchmark"`
	HardwareInventory exportHardwareInventory `json:"hardware_inventory"`
	Telemetry         *exportTelemetrySection `json:"telemetry,omitempty"`
	Comparison        json.RawMessage         `json:"comparison,omitempty"`
}

type exportManifestFile struct {
	Name      string `json:"name"`
	SizeBytes uint64 `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type exportManifest struct {
	SchemaVersion    string               `json:"schema_version"`
	ExportedAt       string               `json:"exported_at"`
	BenchmarkID      string               `json:"benchmark_id"`
	BenchmarkName    string               `json:"benchmark_name,omitempty"`
	CompareWithID    string               `json:"compare_with_id,omitempty"`
	IncludeTelemetry bool                 `json:"include_telemetry"`
	Files            []exportManifestFile `json:"files"`
}

// Export builds a reproducible, redacted benchmark bundle containing configuration, resolved
// command, hardware inventory, per-repetition samples, affinity reports, runtime provenance,
// optional telemetry timeseries, and optional A/B comparison in JSON or ZIP format.
func (m *Manager) Export(ctx context.Context, req *v1.ExportBenchmarkRequest) (*v1.ExportBenchmarkResponse, error) {
	if req == nil || strings.TrimSpace(req.GetId()) == "" {
		return nil, fmt.Errorf("%w: benchmark id is required", ErrBenchmark)
	}
	format := req.GetFormat()
	if format == v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_UNSPECIFIED {
		format = v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON
	}
	switch format {
	case v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON,
		v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_ZIP:
	default:
		return nil, fmt.Errorf("%w: unsupported export format %v", ErrBenchmark, format)
	}

	includeTelemetry := true
	if req.IncludeTelemetry != nil {
		includeTelemetry = req.GetIncludeTelemetry()
	}

	run, err := m.Get(ctx, strings.TrimSpace(req.GetId()))
	if err != nil {
		return nil, err
	}
	run = Sanitize(run)

	var comparison *v1.BenchmarkComparison
	compareWithID := strings.TrimSpace(req.GetCompareWithId())
	if compareWithID != "" {
		comparison, err = m.Compare(ctx, run.GetId(), compareWithID)
		if err != nil {
			return nil, err
		}
		comparison = SanitizeComparison(comparison)
	}

	var telSamples []*v1.BenchmarkTelemetrySample
	if includeTelemetry && m.DB != nil {
		telSamples, err = m.DB.ListBenchmarkTelemetry(ctx, run.GetId(), v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED, "")
		if err != nil {
			return nil, err
		}
	}

	hwInv := m.buildExportHardwareInventory(ctx, run)
	exportedAt := deterministicExportTime(run)
	exportedAtStr := exportedAt.Format(time.RFC3339)

	benchJSON, err := marshalRedactedProto(run)
	if err != nil {
		return nil, fmt.Errorf("marshal benchmark run: %w", err)
	}

	var cmpJSON json.RawMessage
	if comparison != nil {
		cmpJSON, err = marshalRedactedProto(comparison)
		if err != nil {
			return nil, fmt.Errorf("marshal benchmark comparison: %w", err)
		}
	}

	var telSection *exportTelemetrySection
	if includeTelemetry {
		telSection, err = buildExportTelemetrySection(run.GetHardware().GetPhaseSpans(), telSamples)
		if err != nil {
			return nil, fmt.Errorf("marshal benchmark telemetry: %w", err)
		}
	}

	shortID := sanitizeExportFileID(run.GetId())

	if format == v1.BenchmarkExportFormat_BENCHMARK_EXPORT_FORMAT_JSON {
		bundle := exportBundleJSON{
			SchemaVersion:     bundleSchemaVersion,
			ExportedAt:        exportedAtStr,
			Benchmark:         benchJSON,
			HardwareInventory: hwInv,
			Telemetry:         telSection,
			Comparison:        cmpJSON,
		}
		data, err := marshalRedactedJSON(bundle)
		if err != nil {
			return nil, fmt.Errorf("marshal benchmark bundle: %w", err)
		}
		sum := sha256Hex(data)
		return &v1.ExportBenchmarkResponse{
			Filename:    fmt.Sprintf("benchmark-%s.json", shortID),
			ContentType: "application/json",
			Data:        data,
			Sha256:      sum,
			SizeBytes:   uint64(len(data)),
		}, nil
	}

	// Deterministic ZIP bundle with manifest + structured artifacts.
	type zipEntry struct {
		name string
		data []byte
	}
	var payloadEntries []zipEntry

	prettyBench, err := indentRedactedJSON(benchJSON)
	if err != nil {
		return nil, err
	}
	payloadEntries = append(payloadEntries, zipEntry{name: "benchmark.json", data: prettyBench})

	hwJSON, err := marshalRedactedJSON(hwInv)
	if err != nil {
		return nil, err
	}
	payloadEntries = append(payloadEntries, zipEntry{name: "hardware_inventory.json", data: hwJSON})

	if includeTelemetry && telSection != nil {
		telJSON, err := marshalRedactedJSON(telSection)
		if err != nil {
			return nil, err
		}
		payloadEntries = append(payloadEntries, zipEntry{name: "telemetry.json", data: telJSON})

		telCSV, err := buildExportTelemetryCSV(telSamples)
		if err != nil {
			return nil, err
		}
		payloadEntries = append(payloadEntries, zipEntry{name: "telemetry.csv", data: telCSV})
	}

	if len(cmpJSON) > 0 {
		prettyCmp, err := indentRedactedJSON(cmpJSON)
		if err != nil {
			return nil, err
		}
		payloadEntries = append(payloadEntries, zipEntry{name: "comparison.json", data: prettyCmp})
	}

	manifest := exportManifest{
		SchemaVersion:    bundleSchemaVersion,
		ExportedAt:       exportedAtStr,
		BenchmarkID:      run.GetId(),
		BenchmarkName:    redact.String(run.GetName()),
		CompareWithID:    compareWithID,
		IncludeTelemetry: includeTelemetry,
		Files:            make([]exportManifestFile, 0, len(payloadEntries)),
	}
	for _, e := range payloadEntries {
		manifest.Files = append(manifest.Files, exportManifestFile{
			Name:      e.name,
			SizeBytes: uint64(len(e.data)),
			SHA256:    sha256Hex(e.data),
		})
	}
	manifestBytes, err := marshalRedactedJSON(manifest)
	if err != nil {
		return nil, err
	}

	allEntries := make([]zipEntry, 0, 1+len(payloadEntries))
	allEntries = append(allEntries, zipEntry{name: "manifest.json", data: manifestBytes})
	allEntries = append(allEntries, payloadEntries...)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	modTime := exportedAt

	for _, e := range allEntries {
		hdr := &zip.FileHeader{
			Name:     e.name,
			Method:   zip.Deflate,
			Modified: modTime,
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("create zip entry %s: %w", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write zip entry %s: %w", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("finalize zip bundle: %w", err)
	}

	zipBytes := buf.Bytes()
	return &v1.ExportBenchmarkResponse{
		Filename:    fmt.Sprintf("benchmark-%s.zip", shortID),
		ContentType: "application/zip",
		Data:        zipBytes,
		Sha256:      sha256Hex(zipBytes),
		SizeBytes:   uint64(len(zipBytes)),
	}, nil
}

func (m *Manager) buildExportHardwareInventory(ctx context.Context, run *v1.BenchmarkRun) exportHardwareInventory {
	inv := exportHardwareInventory{}
	if p := run.GetProvenance(); p != nil {
		inv.GPUDriverVersion = p.GetGpuDriverVersion()
		inv.GPUNames = append([]string(nil), p.GetGpuNames()...)
		inv.CPUModel = p.GetCpuModel()
		inv.CPUCores = p.GetCpuCores()
		inv.CPUThreads = p.GetCpuThreads()
		inv.NUMASummary = p.GetNumaSummary()
	}
	if m.Host != nil {
		if prof, err := m.Host.Profile(ctx, false); err == nil && prof != nil {
			compact := host.CompactProfile(prof)
			if raw, err := marshalRedactedProto(compact); err == nil {
				inv.HostProfile = raw
			}
		}
	}
	return inv
}

func buildExportTelemetrySection(spans []*v1.BenchmarkPhaseSpan, samples []*v1.BenchmarkTelemetrySample) (*exportTelemetrySection, error) {
	sec := &exportTelemetrySection{
		SampleCount: uint32(len(samples)),
	}
	for _, sp := range spans {
		raw, err := marshalRedactedProto(sp)
		if err != nil {
			return nil, err
		}
		sec.PhaseSpans = append(sec.PhaseSpans, raw)
	}
	for _, s := range samples {
		raw, err := marshalRedactedProto(s)
		if err != nil {
			return nil, err
		}
		sec.Samples = append(sec.Samples, raw)
	}
	return sec, nil
}

func deterministicExportTime(run *v1.BenchmarkRun) time.Time {
	if run.GetFinishedAt() != nil {
		return run.GetFinishedAt().AsTime().UTC()
	}
	if run.GetCreatedAt() != nil {
		return run.GetCreatedAt().AsTime().UTC()
	}
	return time.Now().UTC()
}

// WriteTelemetryCSV writes redacted hardware telemetry samples to w as CSV with spreadsheet
// formula prefixes neutralized.
func WriteTelemetryCSV(w io.Writer, samples []*v1.BenchmarkTelemetrySample) error {
	cw := csv.NewWriter(w)
	header := []string{
		"timestamp_ms", "offset_ms", "phase", "trial_name",
		"device_id", "device_index", "gpu_util_pct", "mem_util_pct",
		"vram_used_bytes", "power_watts", "sm_clock_mhz", "mem_clock_mhz",
		"pstate", "temp_c", "pcie_gen", "pcie_width", "pcie_tx_mbps", "pcie_rx_mbps",
		"cpu_util_pct", "cpu_freq_mhz", "cpu_rss_bytes", "local_memory_ratio",
	}
	if err := cw.Write(header); err != nil {
		return err
	}
	for _, s := range samples {
		phase := ""
		if s.GetPhase() != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
			phase = text.Enum(s.GetPhase())
		}
		cpu := s.GetCpu()
		cpuUtil, cpuFreq, cpuRSS, localRatio := "", "", "", ""
		if cpu != nil {
			cpuUtil = strconv.FormatFloat(cpu.GetUtilPct(), 'f', 2, 64)
			cpuFreq = strconv.FormatFloat(cpu.GetFreqMhz(), 'f', 1, 64)
			cpuRSS = strconv.FormatUint(cpu.GetRssBytes(), 10)
			localRatio = strconv.FormatFloat(cpu.GetLocalMemoryRatio(), 'f', 4, 64)
		}
		trialName := exportCSVSafe(redact.String(s.GetTrialName()))
		if len(s.GetGpus()) == 0 {
			row := []string{
				strconv.FormatInt(s.GetTimestampMs(), 10),
				strconv.FormatUint(s.GetOffsetMs(), 10),
				phase,
				trialName,
				"", "", "", "", "", "", "", "", "", "", "", "", "", "",
				cpuUtil, cpuFreq, cpuRSS, localRatio,
			}
			if err := cw.Write(row); err != nil {
				return err
			}
			continue
		}
		for _, g := range s.GetGpus() {
			row := []string{
				strconv.FormatInt(s.GetTimestampMs(), 10),
				strconv.FormatUint(s.GetOffsetMs(), 10),
				phase,
				trialName,
				exportCSVSafe(redact.String(g.GetDeviceId())),
				strconv.FormatUint(uint64(g.GetDeviceIndex()), 10),
				strconv.FormatFloat(g.GetGpuUtilPct(), 'f', 2, 64),
				strconv.FormatFloat(g.GetMemUtilPct(), 'f', 2, 64),
				strconv.FormatUint(g.GetVramUsedBytes(), 10),
				strconv.FormatFloat(g.GetPowerWatts(), 'f', 2, 64),
				strconv.FormatUint(uint64(g.GetSmClockMhz()), 10),
				strconv.FormatUint(uint64(g.GetMemClockMhz()), 10),
				exportCSVSafe(redact.String(g.GetPstate())),
				strconv.FormatFloat(g.GetTempC(), 'f', 1, 64),
				strconv.FormatUint(uint64(g.GetPcieGen()), 10),
				strconv.FormatUint(uint64(g.GetPcieWidth()), 10),
				strconv.FormatFloat(g.GetPcieTxMbps(), 'f', 2, 64),
				strconv.FormatFloat(g.GetPcieRxMbps(), 'f', 2, 64),
				cpuUtil, cpuFreq, cpuRSS, localRatio,
			}
			if err := cw.Write(row); err != nil {
				return err
			}
		}
	}
	cw.Flush()
	return cw.Error()
}

func buildExportTelemetryCSV(samples []*v1.BenchmarkTelemetrySample) ([]byte, error) {
	var buf bytes.Buffer
	if err := WriteTelemetryCSV(&buf, samples); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func exportCSVSafe(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

func marshalRedactedProto(msg proto.Message) (json.RawMessage, error) {
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(redact.JSON(string(raw))), nil
}

func marshalRedactedJSON(v any) ([]byte, error) {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	redacted := redact.JSON(string(raw))
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(redacted), "", "  "); err != nil {
		return []byte(redacted + "\n"), nil
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

func indentRedactedJSON(raw json.RawMessage) ([]byte, error) {
	redacted := redact.JSON(string(raw))
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(redacted), "", "  "); err != nil {
		return []byte(redacted + "\n"), nil
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sanitizeExportFileID(id string) string {
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
			if b.Len() >= 12 {
				break
			}
		}
	}
	return cmp.Or(b.String(), "bundle")
}
