package estimate_test

import (
	"testing"

	"github.com/lotekrelay/nebu/pkg/estimate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
)

// Memory requests take while they run is planned with the overhead and kept apart from it: a correction learned
// from a launch that measured itself before it served moves the idle overhead alone, and the plan says how much of
// it a launch at rest will not hold
func TestServingBytesStandOverTheLearnedCorrection(t *testing.T) {
	device := v1.PoolKind_POOL_KIND_DEVICE
	policy := &estimate.Policy{
		Groups: []estimate.GroupRule{
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_EMBEDDING, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_LAYER, Pool: device},
			{Kind: v1.TensorGroupKind_TENSOR_GROUP_KIND_OUTPUT, Pool: device},
		},
		OverheadBytes: func(*estimate.Scope) uint64 { return 1 * gib },
		ServingBytes:  func(*estimate.Scope) uint64 { return 2 * gib },
	}
	d := descriptor(4, 100*mib, 0)
	weights := uint64(4*100+600) * mib
	plan, err := policy.Plan(input(d, host(12*gib, 64*gib), estimate.Params{}))
	if err != nil {
		t.Fatal(err)
	}
	if plan.GetVerdict() != v1.FitVerdict_FIT_VERDICT_FITS || plan.GetOverheadBytes() != 3*gib || plan.GetServingBytes() != 2*gib {
		t.Fatalf("overhead %d serving %d verdict %s", plan.GetOverheadBytes(), plan.GetServingBytes(), plan.GetVerdict())
	}
	if got := estimate.PlannedDevice(plan); got != weights+3*gib {
		t.Fatalf("planned %d, want %d", got, weights+3*gib)
	}
	if got := estimate.IdleDevice(plan); got != weights+1*gib {
		t.Fatalf("at rest the launch holds %d, want %d", got, weights+1*gib)
	}
	// A launch that held 256 MiB less at readiness than its idle plan teaches just that
	in := input(d, host(12*gib, 64*gib), estimate.Params{})
	in.OverheadDelta = -256 * mib
	learned, err := policy.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if learned.GetOverheadBytes() != 3*gib-256*mib || learned.GetServingBytes() != 2*gib {
		t.Fatalf("overhead %d serving %d", learned.GetOverheadBytes(), learned.GetServingBytes())
	}
	if got := estimate.IdleDevice(learned); got != weights+1*gib {
		t.Fatalf("the formulas' idle size is what the next measurement is held against, not the corrected one: %d", got)
	}
	// A correction larger than the idle overhead empties it and takes nothing from what requests need
	in.OverheadDelta = -5 * gib
	emptied, err := policy.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if emptied.GetOverheadBytes() != 2*gib || estimate.PlannedDevice(emptied) != weights+2*gib {
		t.Fatalf("overhead %d planned %d", emptied.GetOverheadBytes(), estimate.PlannedDevice(emptied))
	}
	// What requests take counts against the device like the rest: with it the model no longer fits
	tight, err := policy.Plan(input(d, host(weights+2*gib, 0), estimate.Params{}))
	if err != nil {
		t.Fatal(err)
	}
	if tight.GetVerdict() == v1.FitVerdict_FIT_VERDICT_FITS {
		t.Fatalf("a device with room for the idle server and none for its requests: %s", tight.GetVerdict())
	}
	// A policy that names none plans as it always did
	policy.ServingBytes = nil
	plain, err := policy.Plan(input(d, host(12*gib, 64*gib), estimate.Params{}))
	if err != nil {
		t.Fatal(err)
	}
	if plain.GetOverheadBytes() != 1*gib || plain.GetServingBytes() != 0 || estimate.IdleDevice(plain) != estimate.PlannedDevice(plain) {
		t.Fatalf("overhead %d serving %d", plain.GetOverheadBytes(), plain.GetServingBytes())
	}
}
