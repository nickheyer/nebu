package formations

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
)

// The route spec a formation names carries its policy, profile, shape and the instance ids of launched seats in order
func TestRouteSpecCarriesShapeAndSeats(t *testing.T) {
	policy := &v1.Policy{MaxInFlight: 3}
	profile := &v1.Profile{ToolServers: []string{"search"}}
	tests := []struct {
		name      string
		f         *v1.Formation
		wantSeats []string
	}{
		{name: "no seats launched", f: &v1.Formation{Shape: v1.Shape_SHAPE_RELAY, Request: &v1.RunRequest{Policy: policy, RouteProfile: profile}, Seats: []*v1.Seat{{Role: "prefill"}, {Role: "decode"}}}},
		{name: "launched seats in order", f: &v1.Formation{Shape: v1.Shape_SHAPE_REPLICAS, Request: &v1.RunRequest{Policy: policy, RouteProfile: profile}, Seats: []*v1.Seat{{Role: "replica", Rank: 0, InstanceId: "b"}, {Role: "replica", Rank: 1}, {Role: "replica", Rank: 2, InstanceId: "a"}}}, wantSeats: []string{"b", "a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := routeSpec(tt.f)
			if spec.Shape != tt.f.GetShape() || !slices.Equal(spec.Seats, tt.wantSeats) || spec.Policy != policy || spec.Profile != profile {
				t.Fatalf("spec %+v, want shape %v seats %v", spec, tt.f.GetShape(), tt.wantSeats)
			}
		})
	}
}

func TestSanitizeFormationAndPlan(t *testing.T) {
	const (
		hfTok   = "hf_FormationSecretToken123456"
		apiKey  = "formation-api-secret"
		rankKey = "rank-cmd-secret"
		errTok  = "BSAFormationErrorSecret1234567"
	)
	raw := &v1.Formation{
		Id:    "f1",
		Error: "failed with " + errTok,
		Request: &v1.RunRequest{
			Params: map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"},
			Args:   "--api-key " + apiKey + " --jinja",
		},
		Seats: []*v1.Seat{{
			NodeId: "n1",
			Error:  "Authorization: Bearer " + errTok,
			Memory: &v1.MemoryPlan{Params: map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"}},
			Ranks:  []*v1.InstanceRank{{Rank: 0, Command: []string{"llama-server", "--api-key", rankKey}}},
		}},
		Plan: &v1.FormationPlan{
			Memory: &v1.MemoryPlan{Params: map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"}},
			Seats: []*v1.Seat{{
				NodeId: "n1",
				Error:  "plan error " + errTok,
				Memory: &v1.MemoryPlan{Params: map[string]string{"env.HF_TOKEN": hfTok, "n_ctx": "4096"}},
				Ranks:  []*v1.InstanceRank{{Rank: 0, Command: []string{"llama-server", "--token", rankKey}}},
			}},
		},
	}

	got := Sanitize(raw)
	if got.GetRequest().GetParams()["env.HF_TOKEN"] != redact.Placeholder || got.GetRequest().GetParams()["n_ctx"] != "4096" {
		t.Fatalf("Request.Params = %v", got.GetRequest().GetParams())
	}
	if strings.Contains(got.GetRequest().GetArgs(), apiKey) || !strings.Contains(got.GetRequest().GetArgs(), "--jinja") {
		t.Fatalf("Request.Args = %q", got.GetRequest().GetArgs())
	}
	if strings.Contains(got.GetError(), errTok) {
		t.Fatalf("Error leaked secret: %q", got.GetError())
	}
	for label, seats := range map[string][]*v1.Seat{"Seats": got.GetSeats(), "Plan.Seats": got.GetPlan().GetSeats()} {
		if seats[0].GetMemory().GetParams()["env.HF_TOKEN"] != redact.Placeholder {
			t.Fatalf("%s[0].Memory.Params leaked secret: %v", label, seats[0].GetMemory().GetParams())
		}
		if strings.Contains(seats[0].GetError(), errTok) {
			t.Fatalf("%s[0].Error leaked secret: %q", label, seats[0].GetError())
		}
		if strings.Contains(strings.Join(seats[0].GetRanks()[0].GetCommand(), " "), rankKey) {
			t.Fatalf("%s[0].Ranks[0].Command leaked secret: %v", label, seats[0].GetRanks()[0].GetCommand())
		}
	}
	if got.GetPlan().GetMemory().GetParams()["env.HF_TOKEN"] != redact.Placeholder {
		t.Fatalf("Plan.Memory.Params leaked secret: %v", got.GetPlan().GetMemory().GetParams())
	}
	// Ensure caller input was not mutated.
	if raw.GetPlan().GetSeats()[0].GetMemory().GetParams()["env.HF_TOKEN"] != hfTok {
		t.Fatal("Sanitize mutated input formation")
	}
}
