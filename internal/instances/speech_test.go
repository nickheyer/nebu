package instances

import (
	"context"
	"strings"
	"testing"

	"github.com/nickheyer/nebu/internal/instances/fake"
	"github.com/nickheyer/nebu/pkg/chattemplate"
	"github.com/nickheyer/nebu/pkg/descriptor"
	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"github.com/nickheyer/nebu/pkg/runtimes"
	"github.com/nickheyer/nebu/pkg/speech"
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

// What an instance's speech endpoint takes is read from the descriptor of the model it serves: nothing for a model
// that does not speak or an instance this node does not run, and the runtime's answer for one that does
func TestSpeechReadsTheServedDescriptor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := newSeatNode(t, ctx)
	m := n.manager(t, ctx, nil)
	if m.Speech("nope") != nil || m.SpeechFamily("nope") != "" {
		t.Fatal("an instance this node does not run has no speech endpoint and no family")
	}
	in, _, err := m.Run(ctx, soloRun(nil))
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	if m.Speech(in.GetId()) != nil || m.SpeechFamily(in.GetId()) != "" {
		t.Fatal("a language model does not speak")
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
	// The same stored model, its descriptor now saying it speaks
	stored, err := n.store.ReadManifest("src", "org/model", "q4")
	if err != nil {
		t.Fatal(err)
	}
	stored.Descriptor_.Metadata = map[string]string{descriptor.RevisionKey: descriptor.Revision, speech.KeyFamily: "omnivoice", speech.KeySampleRate: "24000"}
	if err := n.store.WriteManifest(stored); err != nil {
		t.Fatal(err)
	}
	run := soloRun(nil)
	run.Name = "voice"
	in, _, err = m.Run(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, in.GetId(), v1.InstanceState_INSTANCE_STATE_READY)
	traits := m.Speech(in.GetId())
	if traits == nil || traits.Rate != 24000 || !traits.Encodes("pcm") {
		t.Fatalf("traits %+v", traits)
	}
	if byName := m.Speech("voice"); byName == nil || byName.Rate != 24000 {
		t.Fatalf("an instance is found by its name too: %+v", byName)
	}
	if got := m.SpeechFamily(in.GetId()); got != "omnivoice" {
		t.Fatalf("family %q", got)
	}
	if _, err := m.Stop(ctx, in.GetId()); err != nil {
		t.Fatal(err)
	}
}
