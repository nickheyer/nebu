package instances

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/pkg/chattemplate"
	"github.com/lotekrelay/nebu/pkg/formats/relay"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/runtimes"
)

// How the instance's chat template offers tools, unspecified for an instance this node does not run
func (m *Manager) ToolSupport(id string) v1.ToolSupport {
	in, err := m.find(id)
	if err != nil {
		return v1.ToolSupport_TOOL_SUPPORT_UNSPECIFIED
	}
	return in.snapshot().GetTemplate().GetTools()
}

// Whether the instance's launch leaves Claude Code's billing header out of prompts, true for an instance this node does not run
func (m *Manager) StripsBillingHeader(id string) bool {
	in, err := m.find(id)
	if err != nil {
		return true
	}
	return in.snapshot().GetParams()[runtimes.ParamStripBillingHeader] != "false"
}

// The generation modes a diffusion instance reported at ready, none for any other or an unknown one
func (m *Manager) Modes(id string) []string {
	in, err := m.find(id)
	if err != nil {
		return nil
	}
	return runtimes.MediaModesOf(in.snapshot().GetInventory())
}

// What a request may give a diffusion instance's model to work from in a mode, by the server's own names such as
// init_image, ref_images and ref_videos, nil for a server that said nothing of it and for an instance this node does not run
func (m *Manager) Inputs(id, mode string) map[string]bool {
	in, err := m.find(id)
	if err != nil {
		return nil
	}
	return runtimes.MediaInputsOf(in.snapshot().GetInventory(), mode)
}

// What a diffusion instance makes of a request in a mode that leaves a setting out, by the server's own names: width,
// height, batch_count, video_frames, fps and sample_steps. Nil for a server that listed none and for an instance this
// node does not run
func (m *Manager) MediaDefaults(id, mode string) map[string]int {
	in, err := m.find(id)
	if err != nil {
		return nil
	}
	return runtimes.MediaDefaultsOf(in.snapshot().GetInventory(), mode)
}

// What the instance's launch set a param to, empty for one left unset and for an instance this node does not run
func (m *Manager) Param(id, name string) string {
	in, err := m.find(id)
	if err != nil {
		return ""
	}
	return in.snapshot().GetParams()[name]
}

func (m *Manager) Audio(id string) ([]string, bool) {
	in, err := m.find(id)
	if err != nil {
		return nil, true
	}
	rec := in.snapshot()
	if ac := rec.GetInventory().GetAudio(); ac != nil {
		return slices.Clone(ac.GetCapabilities()), ac.GetChats()
	}
	a, ok := in.rt.(runtimes.AudioServer)
	if !ok {
		return nil, true
	}
	return a.Audio(rec.GetParams(), rec.GetInventory())
}

// The descriptor of the model an instance serves: the one its launch resolved, else its stored manifest's, nil
// for an instance whose model is not in this node's store
func (m *Manager) servedDescriptor(in *instance) *v1.Descriptor {
	in.mu.Lock()
	p := in.prepared
	in.mu.Unlock()
	if p != nil && p.descriptor != nil {
		return p.descriptor
	}
	if m.Store == nil {
		return nil
	}
	rec := in.snapshot()
	stored, err := m.Store.ReadManifest(rec.GetSourceId(), rec.GetRepo(), rec.GetGroup())
	if err != nil {
		return nil
	}
	return stored.GetDescriptor_()
}

// What the instance's speech endpoint takes, nil for an instance this node does not run or one that does not speak.
// Reads from the persisted RuntimeInventory.Audio.Speech captured at ready time to avoid disk reads on every query.
func (m *Manager) Speech(id string) *runtimes.SpeechTraits {
	in, err := m.find(id)
	if err != nil {
		return nil
	}
	rec := in.snapshot()
	if ac := rec.GetInventory().GetAudio(); ac != nil {
		traits := runtimes.SpeechTraitsFromProto(ac.GetSpeech())
		if traits != nil {
			traits.Queries = runtimes.SpeechQueriesOf(in.rt)
		}
		return traits
	}
	s, ok := in.rt.(runtimes.SpeechServer)
	if !ok {
		return nil
	}
	d := m.servedDescriptor(in)
	if d == nil {
		return nil
	}
	traits := s.Speech(rec.GetParams(), d)
	if by, ok := in.rt.(runtimes.InstallSpeech); ok && traits != nil && m.Installs != nil {
		if install, err := m.Installs.Get(context.Background(), rec.GetInstallId()); err == nil {
			by.InstallSpeech(install, traits)
		}
	}
	return traits
}

// What the instance's transcription endpoint does, nil for an instance this node does not run or one with none.
func (m *Manager) Transcription(id string) *runtimes.TranscriptionTraits {
	in, err := m.find(id)
	if err != nil {
		return nil
	}
	rec := in.snapshot()
	if ac := rec.GetInventory().GetAudio(); ac != nil {
		return runtimes.TranscriptionTraitsFromProto(ac.GetTranscription())
	}
	s, ok := in.rt.(runtimes.TranscriptionServer)
	if !ok {
		return nil
	}
	return s.Transcription(rec.GetParams(), m.servedDescriptor(in))
}

// Reasoning effort levels and whether thinking can be toggled on and off
func (m *Manager) Efforts(id string) (levels []string, about map[string]string, standard string, toggle bool) {
	in, err := m.find(id)
	if err != nil {
		return nil, nil, "", false
	}
	rec := in.snapshot()
	tpl := rec.GetTemplate()
	tplSwitched := tpl.GetThinking() == v1.Thinking_THINKING_SWITCHED
	if rc := rec.GetInventory().GetReasoning(); rc != nil {
		toggle = rc.GetToggle() || tplSwitched
		if rc.GetReadsEffort() {
			levels = slices.Clone(rc.GetEfforts())
			about = maps.Clone(rc.GetEffortDescriptions())
			standard = rc.GetDefaultEffort()
		}
		if tplSwitched && len(levels) > 0 && !slices.Contains(levels, "none") {
			levels = append([]string{"none"}, levels...)
		}
		if len(levels) > 0 || toggle {
			return levels, about, standard, toggle
		}
		return nil, nil, "", false
	}
	if tpl != nil {
		levels, toggle = chattemplate.ReasoningOptions(tpl)
		return levels, nil, "", toggle
	}
	if m.Store == nil {
		return nil, nil, "", false
	}
	stored, err := m.Store.ReadManifest(rec.GetSourceId(), rec.GetRepo(), rec.GetGroup())
	if err != nil {
		return nil, nil, "", false
	}
	meta := stored.GetDescriptor_().GetMetadata()
	listed, standard := relay.Efforts(meta)
	toggle = relay.Toggle(meta)
	about = map[string]string{}
	for _, l := range listed {
		levels = append(levels, l.Level)
		if l.Description != "" {
			about[l.Level] = l.Description
		}
	}
	return levels, about, standard, toggle
}

// The chat template the instance's launch runs
func (m *Manager) Template(id string) (*chattemplate.Template, error) {
	in, err := m.find(id)
	if err != nil {
		return nil, err
	}
	return m.launchTemplate(in.snapshot())
}

// The chat template a launch runs, the one its recorded params name or else the one its stored model carries
func (m *Manager) launchTemplate(rec *v1.Instance) (*chattemplate.Template, error) {
	if rt, err := m.Runtimes.Get(rec.GetRuntimeId()); err == nil {
		if o, overrides := rt.(runtimes.TemplateOverrider); overrides {
			if text, file := o.TemplateOverride(rec.GetParams()); text != "" || file != "" {
				return chattemplate.Override(text, file)
			}
		}
	}
	if m.Store == nil {
		return nil, fmt.Errorf("no store holds the model files of %s", rec.GetName())
	}
	stored, err := m.Store.ReadManifest(rec.GetSourceId(), rec.GetRepo(), rec.GetGroup())
	if err != nil {
		return nil, fmt.Errorf("manifest of %s: %w", rec.GetName(), err)
	}
	return chattemplate.Read(stored)
}

// The path of the tokenizer.json among the instance's stored model files
func (m *Manager) TokenizerFile(id string) (string, error) {
	in, err := m.find(id)
	if err != nil {
		return "", err
	}
	if m.Store == nil {
		return "", fmt.Errorf("no store holds the model files of %s", id)
	}
	rec := in.snapshot()
	stored, err := m.Store.ReadManifest(rec.GetSourceId(), rec.GetRepo(), rec.GetGroup())
	if err != nil {
		return "", fmt.Errorf("manifest of %s: %w", rec.GetName(), err)
	}
	return installs.TokenizerFile(stored)
}
