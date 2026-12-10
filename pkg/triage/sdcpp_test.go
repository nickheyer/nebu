package triage

import "testing"

func TestSDCppNeedsNotFalsePositiveOOM(t *testing.T) {
	benign := []string{
		"[INFO] model needs warmup before first inference",
		"[WARN] this model needs a text encoder to run",
	}
	for _, h := range Scan([]Set{SDCpp{}}, benign) {
		if h.GetId() == "device-oom" {
			t.Fatalf("benign line falsely triggered device-oom: %q", h.GetLine())
		}
	}
	oom := []string{"[ERROR] buffer needs 12000 MiB, only 8000 MiB is available under current VRAM limits"}
	hits := Scan([]Set{SDCpp{}}, oom)
	if len(hits) == 0 || hits[0].GetId() != "device-oom" {
		t.Fatalf("expected device-oom hit, got %+v", hits)
	}
}
