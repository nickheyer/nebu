package instances

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/pkg/descriptor"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

type stubReservation struct {
	res *Reservation
}

func (s stubReservation) Reservation(context.Context, string) (*Reservation, error) {
	return s.res, nil
}
func (stubReservation) Settle(string, *v1.RunRequest) error { return nil }
func (stubReservation) Owns(string) bool                    { return false }
func (stubReservation) OnInstance(*v1.Instance)             {}

// Launching a model whose format a runtime does not read fails during planning, both directly and through a slot
func TestPrepareRefusesIncompatibleFormat(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	dir := filepath.Join(t.TempDir(), "safetensors")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "model.safetensors")
	if err := os.WriteFile(weights, []byte("weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := n.store.WriteManifest(&v1.StoredModel{
		SourceId: "src",
		Repo:     "org/st",
		Group:    "default",
		FormatId: "safetensors",
		Path:     dir,
		Descriptor_: &v1.Descriptor{
			FormatId:     "safetensors",
			Kind:         v1.ModelKind_MODEL_KIND_LANGUAGE,
			Architecture: "ergo",
			Metadata:     map[string]string{descriptor.RevisionKey: descriptor.Revision},
		},
		Artifacts: []*v1.StoredArtifact{
			{Digest: "sha256:st", Path: weights, Artifact: &v1.Artifact{Path: "model.safetensors", Role: v1.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, FormatId: "safetensors"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	m := n.manager(t, ctx, nil)
	m.Slots = stubReservation{res: &Reservation{SlotID: "slot-1", Name: "BIG_MODELS", RuntimeID: fake.RuntimeID}}

	if _, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/st", Group: "default", RuntimeId: fake.RuntimeID, Name: "direct"}); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "safetensors") {
		t.Fatalf("direct mismatched format: got %v", err)
	}
	if _, _, err := m.Run(ctx, &v1.RunRequest{SourceId: "src", Repo: "org/st", Group: "default", SlotId: "slot-1"}); !errors.Is(err, runtimes.ErrParam) || !strings.Contains(err.Error(), "safetensors") {
		t.Fatalf("slot-inherited mismatched format: got %v", err)
	}
}
