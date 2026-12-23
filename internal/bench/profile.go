package bench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

const (
	// CategoryMetricsDelta tags positive Prometheus counter deltas scraped before and after a run.
	CategoryMetricsDelta = "metrics_delta"
	// CategoryProfile tags flattened numeric leaves fetched from an instrumented profile endpoint.
	CategoryProfile = "profile"
	// CategoryRuntimeTimings tags non-standard numeric fields parsed from runtime response timings.
	CategoryRuntimeTimings = "runtime_timings"

	maxRawProfileBytes  = 64 << 10
	maxProfileBodyBytes = 1 << 20
	maxMetricsBodyBytes = 8 << 20
	probeHTTPTimeout    = 10 * time.Second
)

// noRedirectHTTPClient refuses redirects so direct runtime endpoints cannot redirect probes to other hosts.
var noRedirectHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// standardTimingsKeys names llama.cpp's standard timings fields that map directly onto BenchmarkTrial.
var standardTimingsKeys = map[string]bool{
	"cache_n":                true,
	"prompt_n":               true,
	"prompt_ms":              true,
	"prompt_per_token_ms":    true,
	"prompt_per_second":      true,
	"predicted_n":            true,
	"predicted_ms":           true,
	"predicted_per_token_ms": true,
	"predicted_per_second":   true,
	"draft_n":                true,
	"draft_n_accepted":       true,
}

type metricSeries struct {
	name   string
	labels map[string]string
	value  float64
}

// validateProfilePath checks that p is a relative HTTP path starting with / with no scheme, host, or traversal.
func validateProfilePath(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return fmt.Errorf("%w: profile_path %q must be a relative path starting with /", ErrBenchmark, p)
	}
	if strings.Contains(p, "://") || strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: profile_path %q must not contain a scheme or backslash", ErrBenchmark, p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: profile_path %q contains control characters", ErrBenchmark, p)
		}
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || !strings.HasPrefix(u.Path, "/") {
		return fmt.Errorf("%w: profile_path %q must be a relative path starting with /", ErrBenchmark, p)
	}
	for _, seg := range strings.Split(u.Path, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: profile_path %q must not contain path traversal", ErrBenchmark, p)
		}
	}
	return nil
}

// scrapeMetrics fetches Prometheus exposition text from endpoint/metrics and returns counter series keyed by name and labels.
func scrapeMetrics(ctx context.Context, client *http.Client, endpoint string) (map[string]metricSeries, error) {
	if endpoint == "" {
		return nil, nil
	}
	rctx, cancel := context.WithTimeout(ctx, probeHTTPTimeout)
	defer cancel()
	target := strings.TrimRight(endpoint, "/") + "/metrics"
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/plain;version=0.0.4;q=1,*/*;q=0.1")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("GET %s returned %s", target, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetricsBodyBytes))
	if err != nil {
		return nil, err
	}
	return parsePrometheusCounters(bytes.NewReader(body), expfmt.ResponseFormat(resp.Header))
}

func parsePrometheusCounters(r io.Reader, format expfmt.Format) (map[string]metricSeries, error) {
	if format == expfmt.NewFormat(expfmt.TypeUnknown) {
		format = expfmt.NewFormat(expfmt.TypeTextPlain)
	}
	dec := expfmt.NewDecoder(r, format)
	out := map[string]metricSeries{}
	for {
		mf := &dto.MetricFamily{}
		if err := dec.Decode(mf); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, err
		}
		name := mf.GetName()
		typ := mf.GetType()
		for _, m := range mf.GetMetric() {
			labels := metricLabels(m)
			switch typ {
			case dto.MetricType_COUNTER:
				recordSeries(out, name, labels, m.GetCounter().GetValue())
			case dto.MetricType_UNTYPED:
				recordSeries(out, name, labels, m.GetUntyped().GetValue())
			case dto.MetricType_HISTOGRAM:
				h := m.GetHistogram()
				recordSeries(out, name+"_count", labels, float64(h.GetSampleCount()))
				recordSeries(out, name+"_sum", labels, h.GetSampleSum())
			case dto.MetricType_SUMMARY:
				s := m.GetSummary()
				recordSeries(out, name+"_count", labels, float64(s.GetSampleCount()))
				recordSeries(out, name+"_sum", labels, s.GetSampleSum())
			}
		}
	}
}

func metricLabels(m *dto.Metric) map[string]string {
	pairs := m.GetLabel()
	if len(pairs) == 0 {
		return nil
	}
	out := make(map[string]string, len(pairs))
	for _, lp := range pairs {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

func seriesKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	b.WriteByte('}')
	return b.String()
}

func recordSeries(out map[string]metricSeries, name string, labels map[string]string, value float64) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return
	}
	out[seriesKey(name, labels)] = metricSeries{
		name:   name,
		labels: labels,
		value:  value,
	}
}

// diffMetrics returns positive counter deltas between before and after scrapes.
func diffMetrics(before, after map[string]metricSeries) []*v1.BenchmarkProfileCounter {
	if len(after) == 0 {
		return nil
	}
	keys := make([]string, 0, len(after))
	for k := range after {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var counters []*v1.BenchmarkProfileCounter
	for _, k := range keys {
		a := after[k]
		bVal := 0.0
		if b, ok := before[k]; ok {
			bVal = b.value
		}
		delta := a.value - bVal
		if delta <= 0 || math.IsNaN(delta) || math.IsInf(delta, 0) {
			continue
		}
		counters = append(counters, &v1.BenchmarkProfileCounter{
			Name:     a.name,
			Category: CategoryMetricsDelta,
			Value:    delta,
			Unit:     inferCounterUnit(a.name),
			Labels:   maps.Clone(a.labels),
		})
	}
	return counters
}

type profileSnapshot struct {
	raw    string
	values map[string]float64
}

// fetchProfile fetches JSON from endpoint + profilePath using a redirect-refusing client,
// capping raw output at 64 KiB and flattening numeric leaves.
func fetchProfile(ctx context.Context, client *http.Client, endpoint, profilePath string) (*profileSnapshot, error) {
	if endpoint == "" || profilePath == "" {
		return nil, nil
	}
	if err := validateProfilePath(profilePath); err != nil {
		return nil, err
	}
	rctx, cancel := context.WithTimeout(ctx, probeHTTPTimeout)
	defer cancel()
	target := strings.TrimRight(endpoint, "/") + profilePath
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 3 {
		return nil, fmt.Errorf("GET %s attempted redirect (%s), refused", target, resp.Status)
	}
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("GET %s returned %s", target, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProfileBodyBytes))
	if err != nil {
		return nil, err
	}
	var doc any
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("GET %s: invalid JSON: %w", target, err)
	}
	flat := map[string]float64{}
	flattenJSON("", doc, flat)
	return &profileSnapshot{
		raw:    capUTF8(bytes.TrimSpace(body), maxRawProfileBytes),
		values: flat,
	}, nil
}

// diffProfileSnapshots converts before and after profile JSON snapshots into sorted profile counters.
// Cumulative counters emit after-before deltas when after exceeds before; gauges, ratios, and static snapshots emit after directly.
func diffProfileSnapshots(before, after *profileSnapshot) ([]*v1.BenchmarkProfileCounter, string) {
	if after == nil {
		return nil, ""
	}
	keys := make([]string, 0, len(after.values))
	for k := range after.values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	counters := make([]*v1.BenchmarkProfileCounter, 0, len(keys))
	for _, k := range keys {
		val := after.values[k]
		if before != nil && !isGaugeKey(k) {
			if bVal, ok := before.values[k]; ok && val > bVal {
				val = val - bVal
			}
		}
		if math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		counters = append(counters, &v1.BenchmarkProfileCounter{
			Name:     k,
			Category: CategoryProfile,
			Value:    val,
			Unit:     inferCounterUnit(k),
		})
	}
	return counters, after.raw
}

// extractExtraTimings parses non-standard numeric leaves out of a runtime timings JSON payload.
func extractExtraTimings(raw json.RawMessage) (map[string]float64, string) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, ""
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return nil, ""
	}
	extra := map[string]any{}
	for k, v := range obj {
		if standardTimingsKeys[k] {
			continue
		}
		extra[k] = v
	}
	if len(extra) == 0 {
		return nil, ""
	}
	flat := map[string]float64{}
	flattenJSON("", extra, flat)
	if len(flat) == 0 {
		return nil, ""
	}
	encoded, err := json.Marshal(extra)
	if err != nil {
		return flat, ""
	}
	return flat, capUTF8(encoded, maxRawProfileBytes)
}

func flattenJSON(prefix string, v any, out map[string]float64) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			next := k
			if prefix != "" {
				next = prefix + "." + k
			}
			flattenJSON(next, x[k], out)
		}
	case []any:
		for i, item := range x {
			idx := strconv.Itoa(i)
			next := idx
			if prefix != "" {
				next = prefix + "." + idx
			}
			flattenJSON(next, item, out)
		}
	case float64:
		if prefix != "" && !math.IsNaN(x) && !math.IsInf(x, 0) {
			out[prefix] = x
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && prefix != "" && !math.IsNaN(f) && !math.IsInf(f, 0) {
			out[prefix] = f
		}
	}
}

func isGaugeKey(name string) bool {
	lower := strings.ToLower(name)
	for _, tok := range []string{"ratio", "rate", "pct", "percent", "avg", "mean", "min", "max", "stddev", "utilization", "usage", "p50", "p90", "p95", "p99"} {
		if strings.HasSuffix(lower, tok) || strings.Contains(lower, "_"+tok) || strings.Contains(lower, "."+tok) {
			return true
		}
	}
	return false
}

func inferCounterUnit(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, "_ns"), strings.HasSuffix(lower, ".ns"), strings.HasSuffix(lower, "_nanos"):
		return "ns"
	case strings.HasSuffix(lower, "_us"), strings.HasSuffix(lower, ".us"), strings.HasSuffix(lower, "_micros"):
		return "us"
	case strings.HasSuffix(lower, "_ms"), strings.HasSuffix(lower, ".ms"), strings.HasSuffix(lower, "_millis"):
		return "ms"
	case strings.HasSuffix(lower, "_seconds_total"), strings.HasSuffix(lower, "_seconds"), strings.HasSuffix(lower, "_sec"):
		return "s"
	case strings.HasSuffix(lower, "_bytes_total"), strings.HasSuffix(lower, "_bytes"), strings.HasSuffix(lower, ".bytes"):
		return "bytes"
	case strings.HasSuffix(lower, "_mib"), strings.HasSuffix(lower, ".mib"):
		return "MiB"
	case strings.HasSuffix(lower, "_mbps"), strings.HasSuffix(lower, ".mbps"):
		return "MB/s"
	case strings.HasSuffix(lower, "_ratio"), strings.HasSuffix(lower, ".ratio"), strings.HasSuffix(lower, "_rate"), strings.HasSuffix(lower, ".rate"):
		return "ratio"
	case strings.HasSuffix(lower, "_pct"), strings.HasSuffix(lower, "_percent"):
		return "pct"
	default:
		return "count"
	}
}

func capUTF8(data []byte, limit int) string {
	if len(data) <= limit {
		return string(data)
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(data[cut]) {
		cut--
	}
	return string(data[:cut])
}
