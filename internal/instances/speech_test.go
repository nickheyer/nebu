package instances

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/nebu/internal/instances/fake"
	"github.com/lotekrelay/nebu/pkg/chattemplate"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// The fake as a runtime whose launches speak and answer no chat
type speaker struct{ fake.Runtime }

func (speaker) Audio(map[string]string, *v1.RuntimeInventory) ([]string, bool) {
	return []string{runtimes.CapabilitySpeech}, false
}

// A launch that answers no chat has no chat template, though its repository carries one: a speech checkpoint
// built on a language model ships that model's template, and nothing the launch serves renders it
func TestALaunchThatAnswersNoChatReadsNoTemplate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	in, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	if chats := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY); chats.GetTemplate().GetTools() != v1.ToolSupport_TOOL_SUPPORT_NATIVE {
		t.Fatalf("a launch that chats reads the template beside its weights: %v", chats.GetTemplate())
	}
	if eps := n.registrar.Endpoints(ownerOf(in.GetId())); len(eps) != 1 || eps[0].Labels[chattemplate.LabelThinking] == "" {
		t.Fatalf("a launch that chats is published with what its template says of thinking: %+v", eps)
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	rts, err := runtimes.New([]runtimes.Runtime{speaker{}})
	if err != nil {
		t.Fatal(err)
	}
	m.Runtimes = rts
	run := soloRun(nil)
	run.Name = "voice"
	in, _, err = m.Run(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	if speaks := waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY); speaks.GetTemplate() != nil {
		t.Fatalf("a launch that only speaks was given a chat template: %v", speaks.GetTemplate())
	}
	if caps, chats := m.Audio(in.GetId()); len(caps) != 1 || chats {
		t.Fatalf("audio %v %v", caps, chats)
	}
	// Nor is it published as a model with a thinking switch or tools of its own
	eps := n.registrar.Endpoints(ownerOf(in.GetId()))
	if len(eps) != 1 {
		t.Fatalf("published %d endpoints", len(eps))
	}
	for label := range eps[0].Labels {
		if strings.Contains(label, "thinking") || strings.Contains(label, "tools") {
			t.Fatalf("a launch that only speaks is labelled %s=%s", label, eps[0].Labels[label])
		}
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
}
