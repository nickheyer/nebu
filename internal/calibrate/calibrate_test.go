package calibrate

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/nebu/internal/db"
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

// A run far from its plan teaches the factor anyway, so architectures with novel cache layouts
// calibrate from real allocations instead of keeping the generic formula forever
func TestCacheRatioLearnsFarArchitectures(t *testing.T) {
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
	// DeepSeek 4.1 at 1M context: 3.2 GiB allocated against 80 GiB generic formula (~0.04x)
	if err := tbl.RecordCache(ctx, "rt", "deepseek41", 3_386_900_480, 85_899_345_920); err != nil {
		t.Fatal(err)
	}
	r := tbl.Ratio("rt", "deepseek41")
	if r < 0.039 || r > 0.040 {
		t.Fatalf("far ratio should be learned and applied, got %v", r)
	}
	// Reload preserves the learned factor
	again, err := Open(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	if r2 := again.Ratio("rt", "deepseek41"); r2 != r {
		t.Fatalf("reload ratio %v, want %v", r2, r)
	}
	// Subsequent runs smooth into the learned factor
	if err := tbl.RecordCache(ctx, "rt", "deepseek41", 6_773_800_960, 85_899_345_920); err != nil {
		t.Fatal(err)
	}
	want := (1-smoothing)*r + smoothing*(6_773_800_960.0/85_899_345_920.0)
	if got := tbl.Ratio("rt", "deepseek41"); got < want-1e-6 || got > want+1e-6 {
		t.Fatalf("smoothed ratio %v, want %v", got, want)
	}
}
