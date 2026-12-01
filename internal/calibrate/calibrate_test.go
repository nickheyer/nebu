package calibrate

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nickheyer/nebu/internal/db"
)

func TestRecordAndReload(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tbl, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Delta("rt", "arch") != 0 {
		t.Fatal("unknown should be zero")
	}
	if err := tbl.Record(ctx, "rt", "arch", 1000, 800); err != nil {
		t.Fatal(err)
	}
	if d := tbl.Delta("rt", "arch"); d != 200 {
		t.Fatalf("first sample delta %v", d)
	}
	if err := tbl.Record(ctx, "rt", "arch", 1000, 1000); err != nil {
		t.Fatal(err)
	}
	if d := tbl.Delta("rt", "arch"); d != 140 {
		t.Fatalf("smoothed delta %v", d)
	}
	again, err := Open(ctx, store)
	rows, _ := store.ListCalibrations(ctx)
	if err != nil || again.Delta("rt", "arch") != 140 || len(rows) != 1 || rows[0].Calibration.GetSamples() != 2 {
		t.Fatalf("reload %v %v", rows, err)
	}
}

// The cache factor starts at measured over planned, smooths after, reloads, and leaves the overhead delta alone
func TestCacheRatioLearnsFromMeasuredCaches(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tbl, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	var none *Table
	if tbl.Ratio("rt", "arch") != 1 || none.Ratio("rt", "arch") != 1 {
		t.Fatal("unknown is one")
	}
	if err := tbl.RecordCache(ctx, "rt", "arch", 0, 100); err == nil {
		t.Fatal("an unmeasured cache teaches nothing")
	}
	if err := tbl.RecordCache(ctx, "rt", "arch", 950, 1000); err != nil {
		t.Fatal(err)
	}
	if r := tbl.Ratio("rt", "arch"); r != 0.95 {
		t.Fatalf("first sample ratio %v", r)
	}
	if err := tbl.RecordCache(ctx, "rt", "arch", 1050, 1000); err != nil {
		t.Fatal(err)
	}
	if r := tbl.Ratio("rt", "arch"); r < 0.979 || r > 0.981 {
		t.Fatalf("smoothed ratio %v", r)
	}
	if err := tbl.Record(ctx, "rt", "arch", 1000, 800); err != nil {
		t.Fatal(err)
	}
	again, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListCalibrations(ctx)
	if r := again.Ratio("rt", "arch"); r < 0.979 || r > 0.981 || again.Delta("rt", "arch") != 200 || len(rows) != 1 || rows[0].Calibration.GetCacheSamples() != 2 || rows[0].Calibration.GetSamples() != 1 {
		t.Fatalf("reload %v %v", rows, r)
	}
}

// A run far from its plan has a layout the family does not know: its ratio is recorded and never
// scales a plan, and the first run that agrees with its plan replaces it whole
func TestCacheRatioFarFromThePlanScalesNothing(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	tbl, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if !Trusted(1) || !Trusted(0.92) || !Trusted(1.08) || Trusted(0.34) || Trusted(1.5) {
		t.Fatal("a factor corrects a tenth either way")
	}
	// The cache of Inkling 2 Mini at a million tokens against a plan of a full cache on every layer
	if err := tbl.RecordCache(ctx, "rt", "arch", 35_114_713_088, 103_079_215_104); err != nil {
		t.Fatal(err)
	}
	rows, _ := store.ListCalibrations(ctx)
	if r := tbl.Ratio("rt", "arch"); r != 1 || len(rows) != 1 || rows[0].Calibration.GetCacheRatio() > 0.35 {
		t.Fatalf("a far ratio is kept and not applied: %v %v", r, rows)
	}
	if err := tbl.RecordCache(ctx, "rt", "arch", 1010, 1000); err != nil {
		t.Fatal(err)
	}
	if r := tbl.Ratio("rt", "arch"); r != 1.01 {
		t.Fatalf("the run that agrees replaces the far one: %v", r)
	}
	if err := tbl.RecordCache(ctx, "rt", "arch", 2000, 1000); err != nil {
		t.Fatal(err)
	}
	if r := tbl.Ratio("rt", "arch"); r != 1 {
		t.Fatalf("a far run is never smoothed into the factor: %v", r)
	}
}
