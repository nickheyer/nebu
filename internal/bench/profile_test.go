package bench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

func TestValidateProfilePath(t *testing.T) {
	valid := []string{"", "/profile", "/api/v1/profile?reset=0", "/debug/moe_stats"}
	for _, p := range valid {
		if err := validateProfilePath(p); err != nil {
			t.Errorf("validateProfilePath(%q) unexpected error: %v", p, err)
		}
	}
	invalid := []string{
		"profile",
		"http://127.0.0.1/profile",
		"https://evil.example/profile",
		"//evil.example/profile",
		"/../etc/passwd",
		"/profile/../../secret",
		"/bad\\path",
		"/bad\npath",
	}
	for _, p := range invalid {
		if err := validateProfilePath(p); !errors.Is(err, ErrBenchmark) {
			t.Errorf("validateProfilePath(%q) = %v, want ErrBenchmark", p, err)
		}
	}
}

func TestScrapeAndDiffMetrics(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		if calls.Add(1) == 1 {
			fmt.Fprintln(w, `# TYPE llamacpp:prompt_tokens_total counter`)
			fmt.Fprintln(w, `llamacpp:prompt_tokens_total{slot="0"} 100`)
			fmt.Fprintln(w, `# TYPE llamacpp:tokens_predicted_total counter`)
			fmt.Fprintln(w, `llamacpp:tokens_predicted_total 50`)
			fmt.Fprintln(w, `# TYPE llamacpp:requests_processing gauge`)
			fmt.Fprintln(w, `llamacpp:requests_processing 1`)
			fmt.Fprintln(w, `# TYPE llamacpp:unchanged_total counter`)
			fmt.Fprintln(w, `llamacpp:unchanged_total 7`)
		} else {
			fmt.Fprintln(w, `# TYPE llamacpp:prompt_tokens_total counter`)
			fmt.Fprintln(w, `llamacpp:prompt_tokens_total{slot="0"} 1124`)
			fmt.Fprintln(w, `# TYPE llamacpp:tokens_predicted_total counter`)
			fmt.Fprintln(w, `llamacpp:tokens_predicted_total 178`)
			fmt.Fprintln(w, `# TYPE llamacpp:requests_processing gauge`)
			fmt.Fprintln(w, `llamacpp:requests_processing 4`)
			fmt.Fprintln(w, `# TYPE llamacpp:unchanged_total counter`)
			fmt.Fprintln(w, `llamacpp:unchanged_total 7`)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	before, err := scrapeMetrics(ctx, noRedirectHTTPClient, srv.URL)
	if err != nil {
		t.Fatalf("before scrape: %v", err)
	}
	after, err := scrapeMetrics(ctx, noRedirectHTTPClient, srv.URL)
	if err != nil {
		t.Fatalf("after scrape: %v", err)
	}
	deltas := diffMetrics(before, after)
	if len(deltas) != 2 {
		t.Fatalf("expected 2 positive counter deltas, got %+v", deltas)
	}
	byName := map[string]*v1.BenchmarkProfileCounter{}
	for _, c := range deltas {
		byName[c.GetName()] = c
		if c.GetCategory() != CategoryMetricsDelta {
			t.Errorf("counter %s category = %q, want %q", c.GetName(), c.GetCategory(), CategoryMetricsDelta)
		}
	}
	if got := byName["llamacpp:prompt_tokens_total"]; got == nil || got.GetValue() != 1024 || got.GetLabels()["slot"] != "0" {
		t.Fatalf("prompt_tokens_total delta = %+v", got)
	}
	if got := byName["llamacpp:tokens_predicted_total"]; got == nil || got.GetValue() != 128 {
		t.Fatalf("tokens_predicted_total delta = %+v", got)
	}
}

func TestFetchProfileRefusesRedirectsAndCapsSize(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/profile", http.StatusFound)
		case "/large":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"pad":%q,"sync":{"count":42,"time_ms":12.5}}`, strings.Repeat("a", maxRawProfileBytes+5000))
		case "/profile":
			w.Header().Set("Content-Type", "application/json")
			if calls.Add(1) == 1 {
				fmt.Fprint(w, `{"routing":{"hits":10,"hit_ratio":0.5},"layers":[1,2]}`)
			} else {
				fmt.Fprint(w, `{"routing":{"hits":35,"hit_ratio":0.9},"layers":[1,5],"note":"ignored"}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	if _, err := fetchProfile(ctx, noRedirectHTTPClient, srv.URL, "/redirect"); err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect refusal error, got %v", err)
	}

	large, err := fetchProfile(ctx, noRedirectHTTPClient, srv.URL, "/large")
	if err != nil {
		t.Fatalf("fetch large profile: %v", err)
	}
	if len(large.raw) > maxRawProfileBytes {
		t.Fatalf("raw_profile_json len %d exceeds cap %d", len(large.raw), maxRawProfileBytes)
	}
	if large.values["sync.count"] != 42 || large.values["sync.time_ms"] != 12.5 {
		t.Fatalf("flattened large values = %v", large.values)
	}

	before, err := fetchProfile(ctx, noRedirectHTTPClient, srv.URL, "/profile")
	if err != nil {
		t.Fatal(err)
	}
	after, err := fetchProfile(ctx, noRedirectHTTPClient, srv.URL, "/profile")
	if err != nil {
		t.Fatal(err)
	}
	counters, raw := diffProfileSnapshots(before, after)
	if raw == "" {
		t.Fatal("expected non-empty raw profile JSON")
	}
	byName := map[string]*v1.BenchmarkProfileCounter{}
	for _, c := range counters {
		byName[c.GetName()] = c
		if c.GetCategory() != CategoryProfile {
			t.Errorf("counter %s category = %q, want %q", c.GetName(), c.GetCategory(), CategoryProfile)
		}
	}
	// Cumulative counter emits delta (35 - 10 = 25), ratio emits after (0.9), unchanged array element emits 1, incremented element emits 3.
	if byName["routing.hits"].GetValue() != 25 {
		t.Fatalf("routing.hits = %v, want 25", byName["routing.hits"].GetValue())
	}
	if byName["routing.hit_ratio"].GetValue() != 0.9 || byName["routing.hit_ratio"].GetUnit() != "ratio" {
		t.Fatalf("routing.hit_ratio = %+v", byName["routing.hit_ratio"])
	}
	if byName["layers.0"].GetValue() != 1 || byName["layers.1"].GetValue() != 3 {
		t.Fatalf("layers = %+v %+v", byName["layers.0"], byName["layers.1"])
	}
}

func TestExtractExtraTimings(t *testing.T) {
	raw := json.RawMessage(`{
		"prompt_n": 128,
		"prompt_per_second": 2000.0,
		"predicted_n": 64,
		"predicted_per_second": 80.0,
		"draft_n": 40,
		"draft_n_accepted": 30,
		"moe_cache_hits": 123,
		"sync": {"wait_ms": 4.25},
		"label": "skip-me"
	}`)
	flat, extraJSON := extractExtraTimings(raw)
	if len(flat) != 2 {
		t.Fatalf("expected 2 extra timings fields, got %v", flat)
	}
	if flat["moe_cache_hits"] != 123 || flat["sync.wait_ms"] != 4.25 {
		t.Fatalf("extra timings = %v", flat)
	}
	if !strings.Contains(extraJSON, "moe_cache_hits") || strings.Contains(extraJSON, "prompt_per_second") {
		t.Fatalf("unexpected raw extra timings JSON: %s", extraJSON)
	}
}
