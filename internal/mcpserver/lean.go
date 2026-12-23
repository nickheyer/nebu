package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/bench"
	"github.com/lotekrelay/nebu/internal/formations"
	"github.com/lotekrelay/nebu/internal/installs"
	"github.com/lotekrelay/nebu/internal/instances"
	"github.com/lotekrelay/nebu/internal/settings"
	"github.com/lotekrelay/nebu/internal/slots"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/pkg/affinity"
	"github.com/lotekrelay/nebu/pkg/host"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/runtimes"
	"github.com/lotekrelay/nebu/pkg/sources"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	// Files a stored model lists before its directory and size stand for them
	leanFiles = 8
	// Characters a descriptor's metadata value keeps
	leanValue = 200
	// Characters a benchmark run's raw profiler JSON keeps in lean mode
	leanProfile = 512
	// Characters a benchmark failure diagnostic stdout/stderr keeps in lean mode
	leanBenchDiagOutput = 2048
	// Individual repetition samples a benchmark trial keeps in lean mode
	leanBenchSamples = 20
	// Characters a runtime diagnostic stdout/stderr stream keeps in lean mode
	leanDiagnosticOutput = 16000
	// Instances that have ended a list names before it counts the rest
	leanEnded = 5
	// Lines from the end of a log a tool answers with when a call names no count
	tailDefault = 200
)

// A text cut to its first n bytes with the rest counted, whole when no longer
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return fmt.Sprintf("%s… (%d more characters)", strings.ToValidUTF8(s[:n], ""), len(s)-n)
}

// A text cut to its last n bytes with earlier bytes counted, whole when no longer
func clipTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	omitted := len(s) - n
	tail := s[omitted:]
	for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
		tail = tail[1:]
		omitted++
	}
	return fmt.Sprintf("… (%d earlier characters)%s", omitted, strings.ToValidUTF8(tail, ""))
}

// What a tool that trims its answer takes to answer whole
type fullIn struct {
	Full bool `json:"full,omitempty" jsonschema:"answer every field, which is long"`
}

// Answers a service's message as a tool result, trimmed to what a reader acts on unless full, its error as the tool's
func (n *nebu) as(full bool) func(proto.Message, error) (*mcp.CallToolResult, any, error) {
	return func(msg proto.Message, err error) (*mcp.CallToolResult, any, error) {
		if err != nil {
			return nil, nil, unwrap(err)
		}
		msg = sanitizeMessage(msg)
		if !full {
			msg = n.lean(msg)
		}
		return text(msg), nil, nil
	}
}

// Returns a copy of msg with credentials and secrets sanitized before leaving MCP.
func sanitizeMessage(msg proto.Message) proto.Message {
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return msg
	}
	out := proto.Clone(msg)
	sanitizeReflect(out.ProtoReflect())
	return out
}

func sanitizeReflect(m protoreflect.Message) {
	switch v := m.Interface().(type) {
	case *v1.ToolServer:
		replaceProto(v, tools.SanitizeToolServer(v))
		return
	case *v1.ToolServerStatus:
		if v.Error != "" {
			v.Error = redact.String(v.Error)
		}
		if v.Server != nil {
			v.Server = tools.SanitizeToolServer(v.Server)
		}
		return
	case *v1.Settings:
		replaceProto(v, settings.Sanitize(v))
		return
	case *v1.Webhook:
		if v.Url != "" {
			v.UrlSet = true
			v.Url = redact.URL(v.Url)
		}
		return
	case *v1.Source:
		replaceProto(v, sources.SanitizeSource(v, nil))
		return
	case *v1.Instance:
		replaceProto(v, instances.Sanitize(v))
		return
	case *v1.Slot:
		replaceProto(v, slots.Sanitize(v))
		return
	case *v1.Build:
		replaceProto(v, installs.SanitizeBuild(v))
		return
	case *v1.PreviewBuildResponse:
		replaceProto(v, installs.SanitizePreviewBuild(v))
		return
	case *v1.PreviewRunResponse:
		if len(v.Command) > 0 {
			v.Command = redact.Args(v.Command)
		}
		if len(v.Params) > 0 {
			v.Params = redact.Params(v.Params)
		}
		if v.Plan != nil {
			replaceProto(v.Plan, instances.SanitizePlan(v.Plan))
		}
		return
	case *v1.Formation:
		replaceProto(v, formations.Sanitize(v))
		return
	case *v1.FormationPlan:
		replaceProto(v, formations.SanitizePlan(v))
		return
	case *v1.MemoryPlan:
		replaceProto(v, instances.SanitizePlan(v))
		return
	case *v1.BenchmarkRun:
		replaceProto(v, bench.Sanitize(v))
		return
	case *v1.BenchmarkComparison:
		replaceProto(v, bench.SanitizeComparison(v))
		return
	case *v1.PreviewBenchmarkResponse:
		replaceProto(v, bench.SanitizePreview(v))
		return
	case *v1.RankedBenchmarkConfig:
		if len(v.Params) > 0 {
			v.Params = redact.Params(v.Params)
		}
		return
	case *v1.RunRequest:
		replaceProto(v, instances.SanitizeRunRequest(v))
		return
	case *v1.LogsResponse:
		for i, line := range v.Lines {
			v.Lines[i] = redact.String(line)
		}
		return
	case *v1.GetTaskResponse:
		for i, line := range v.Logs {
			v.Logs[i] = redact.String(line)
		}
		return
	case *v1.InspectInstallResponse:
		if v.Stdout != "" {
			v.Stdout = redact.String(v.Stdout)
		}
		if v.Stderr != "" {
			v.Stderr = redact.String(v.Stderr)
		}
		if len(v.Command) > 0 {
			v.Command = redact.Args(v.Command)
		}
		if len(v.Facts) > 0 {
			v.Facts = redact.Params(v.Facts)
		}
		return
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				val.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
					sanitizeReflect(item.Message())
					return true
				})
			}
		case fd.Message() == nil:
		case fd.IsList():
			for i := range val.List().Len() {
				sanitizeReflect(val.List().Get(i).Message())
			}
		default:
			sanitizeReflect(val.Message())
		}
		return true
	})
}

func replaceProto(dst, src proto.Message) {
	if dst == nil || src == nil {
		return
	}
	proto.Reset(dst)
	proto.Merge(dst, src)
}

// A copy of a message without what its records repeat, derive, or hold for the UI: conditions, generations, the request a record was made from, a plan's untouched params, tensor tables, digests, and download addresses
func (n *nebu) lean(msg proto.Message) proto.Message {
	out := proto.Clone(msg)
	n.trim(out.ProtoReflect())
	return out
}

func (n *nebu) trim(m protoreflect.Message) {
	switch v := m.Interface().(type) {
	case *v1.Instance:
		n.trimInstance(v)
	case *v1.PreviewRunResponse:
		n.trimPlan(v.GetPlan(), n.runtimeForPlan(v.GetPlan()))
	case *v1.FitRow:
		n.trimPlan(v.GetPlan(), v.GetRuntimeId())
		n.trimPlan(v.GetFree(), v.GetRuntimeId())
	case *v1.ToolServerStatus:
		v.Catalog = nil
	case *v1.Slot:
		v.Conditions, v.Meta, v.ObservedGeneration = nil, nil, 0
	case *v1.StoredModel:
		trimStored(v)
	case *v1.Descriptor:
		v.Groups = nil
		for k, val := range v.GetMetadata() {
			v.Metadata[k] = clip(val, leanValue)
		}
	case *v1.Artifact:
		v.Url, v.Sha256 = "", ""
	case *v1.Install:
		v.Status, v.Generation = nil, 0
		delete(v.GetFacts(), runtimes.FactBenchCaps)
	case *v1.InspectInstallResponse:
		delete(v.GetFacts(), runtimes.FactBenchCaps)
		if v.GetStdout() != "" {
			v.Stdout = clip(v.GetStdout(), leanDiagnosticOutput)
		}
		if v.GetStderr() != "" {
			v.Stderr = clip(v.GetStderr(), leanDiagnosticOutput)
		}
	case *v1.Runtime:
		v.Params = nil
	case *v1.Device:
		delete(v.GetFacts(), "flags")
	case *v1.HostProfile:
		replaceProto(v, host.CompactProfile(v))
		return
	case *v1.AffinityReport:
		replaceProto(v, affinity.CompactReport(v))
		return
	case *v1.BenchmarkComparison:
		replaceProto(v, bench.CompactComparison(v))
		return
	case *v1.ListBenchmarksResponse:
		for i, run := range v.Benchmarks {
			v.Benchmarks[i] = bench.CompactRunHeader(run)
		}
		return
	case *v1.BenchmarkRun:
		if v.GetRawProfileJson() != "" {
			v.RawProfileJson = clip(v.GetRawProfileJson(), leanProfile)
		}
		if d := v.GetDiagnostics(); d != nil {
			if d.GetStdout() != "" {
				d.Stdout = clip(d.GetStdout(), leanBenchDiagOutput)
			}
			if d.GetStderr() != "" {
				d.Stderr = clipTail(d.GetStderr(), leanBenchDiagOutput)
			}
		}
		for _, tr := range v.GetTrials() {
			if len(tr.SamplesTps) > leanBenchSamples {
				tr.SamplesTps = tr.SamplesTps[:leanBenchSamples]
			}
			if len(tr.SamplesNs) > leanBenchSamples {
				tr.SamplesNs = tr.SamplesNs[:leanBenchSamples]
			}
			if len(tr.PromptSamplesTps) > leanBenchSamples {
				tr.PromptSamplesTps = tr.PromptSamplesTps[:leanBenchSamples]
			}
			if len(tr.TtftSamplesMs) > leanBenchSamples {
				tr.TtftSamplesMs = tr.TtftSamplesMs[:leanBenchSamples]
			}
		}
		for _, ms := range v.GetMeasurements() {
			if !strings.HasSuffix(ms.GetKey(), ".failed") {
				ms.Line = ""
			}
		}
		for _, snap := range v.GetCandidateSnapshots() {
			for _, ms := range snap.GetMeasurements() {
				if !strings.HasSuffix(ms.GetKey(), ".failed") {
					ms.Line = ""
				}
			}
		}
	}
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			if fd.MapValue().Message() != nil {
				val.Map().Range(func(_ protoreflect.MapKey, item protoreflect.Value) bool {
					n.trim(item.Message())
					return true
				})
			}
		case fd.Message() == nil:
		case fd.IsList():
			for i := range val.List().Len() {
				n.trim(val.List().Get(i).Message())
			}
		default:
			n.trim(val.Message())
		}
		return true
	})
}

// An instance as a reader acts on it: what runs, with what command and settings, in what state, what its plan placed, and what its log said
func (n *nebu) trimInstance(in *v1.Instance) {
	in.Conditions, in.Request, in.Template, in.LastHealthAt = nil, nil, nil, nil
	in.Generation, in.ObservedGeneration = 0, 0
	if len(in.GetRanks()) < 2 {
		in.Ranks = nil
	}
	n.trimPlan(in.GetPlan(), in.GetRuntimeId())
	for _, ms := range in.GetMeasurements() {
		if !strings.HasSuffix(ms.GetKey(), ".failed") {
			ms.Line = ""
		}
	}
}

// A plan with the params it moved off the runtime's defaults alone, keeping requested and recommended keys intact
func (n *nebu) trimPlan(p *v1.MemoryPlan, runtimeID string) {
	if p == nil {
		return
	}
	p.PlannedAt = nil
	defaults := n.defaultsOf(runtimeID)
	keep := func(name string) bool {
		if _, ok := p.GetRequestedParams()[name]; ok {
			return true
		}
		_, ok := p.GetRecommendedParams()[name]
		return ok
	}
	trimMap := func(m map[string]string) {
		for name, value := range m {
			if keep(name) {
				continue
			}
			standard := defaults[name]
			if value == "" || value == standard || standard == "" && value == "false" {
				delete(m, name)
			}
		}
	}
	trimMap(p.GetParams())
	trimMap(p.GetEffectiveParams())
}

// The default of every param of a runtime by name, built once since a runtime's params are fixed
func (n *nebu) defaultsOf(runtimeID string) map[string]string {
	if kept, ok := n.defaults.Load(runtimeID); ok {
		return kept.(map[string]string)
	}
	defaults := map[string]string{}
	if rt, err := n.d.Runtimes.Get(runtimeID); err == nil {
		for _, param := range rt.Params() {
			defaults[param.GetName()] = param.GetDefault()
		}
	}
	n.defaults.Store(runtimeID, defaults)
	return defaults
}

// previewRuntimeID resolves the runtime ID for a preview_run request so lean mode trims its untouched defaults.
func (n *nebu) previewRuntimeID(ctx context.Context, run *v1.RunRequest) string {
	if run == nil {
		return ""
	}
	if id := run.GetRuntimeId(); id != "" {
		return id
	}
	if id := run.GetInstallId(); id != "" && n.d.Installs != nil {
		if inst, err := n.d.Installs.Get(ctx, id); err == nil && inst.GetRuntimeId() != "" {
			return inst.GetRuntimeId()
		}
	}
	if id := run.GetSlotId(); id != "" && n.d.Slots != nil {
		if sl, _, err := n.d.Slots.Get(id); err == nil {
			if rtID := sl.GetRequest().GetRuntimeId(); rtID != "" {
				return rtID
			}
		}
	}
	return ""
}

// runtimeForPlan identifies the single registered runtime matching a plan's parameter keys, if unambiguous.
func (n *nebu) runtimeForPlan(p *v1.MemoryPlan) string {
	if p == nil || n.d.Runtimes == nil || len(p.GetParams()) == 0 {
		return ""
	}
	var match string
	for _, rt := range n.d.Runtimes.List() {
		defs := n.defaultsOf(rt.ID())
		if len(defs) == 0 {
			continue
		}
		allKnown := true
		matched := 0
		for name := range p.GetParams() {
			if strings.HasPrefix(name, "env.") {
				continue
			}
			if _, ok := defs[name]; !ok {
				allKnown = false
				break
			}
			matched++
		}
		if allKnown && matched > 0 {
			if match != "" {
				return ""
			}
			match = rt.ID()
		}
	}
	return match
}

// A stored model with its files by name, size, and place, or its directory and size alone past a handful of files
func trimStored(m *v1.StoredModel) {
	if len(m.GetArtifacts()) > leanFiles {
		m.Artifacts = nil
		return
	}
	for _, a := range m.GetArtifacts() {
		a.Digest = ""
		if art := a.GetArtifact(); art != nil {
			a.Artifact = &v1.Artifact{SizeBytes: art.GetSizeBytes(), Role: art.GetRole()}
		}
	}
}

// The instances a list answers with: every one still wanted in full, then the newest ended ones by what they ran and how they ended, the rest counted
func listed(all []*v1.Instance, every bool) ([]*v1.Instance, int) {
	var out, ended []*v1.Instance
	for _, in := range all {
		if every || !instances.Terminal(in.GetState()) {
			out = append(out, in)
			continue
		}
		ended = append(ended, in)
	}
	// The list is newest first, so its head holds the latest to end
	left := max(len(ended)-leanEnded, 0)
	for _, in := range ended[:len(ended)-left] {
		out = append(out, &v1.Instance{
			Id: in.GetId(), Name: in.GetName(), SourceId: in.GetSourceId(), Repo: in.GetRepo(), Group: in.GetGroup(), RuntimeId: in.GetRuntimeId(), InstallId: in.GetInstallId(),
			State: in.GetState(), Error: instances.Failure(in), SlotId: in.GetSlotId(), CreatedAt: in.GetCreatedAt(), StoppedAt: in.GetStoppedAt(),
		})
	}
	return out, left
}

// A tool answer of named parts, each a protobuf message, a string, a number, or a list of them
func parts(pairs ...any) *mcp.CallToolResult {
	var b bytes.Buffer
	b.WriteByte('{')
	wrote := false
	for i := 0; i+1 < len(pairs); i += 2 {
		var data []byte
		switch v := pairs[i+1].(type) {
		case nil:
			continue
		case proto.Message:
			if v == nil || !v.ProtoReflect().IsValid() {
				continue
			}
			data = protoJSON(v)
		default:
			var plain bytes.Buffer
			enc := json.NewEncoder(&plain)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(v); err != nil {
				continue
			}
			data = bytes.TrimSpace(plain.Bytes())
		}
		if wrote {
			b.WriteByte(',')
		}
		key, _ := json.Marshal(pairs[i].(string))
		b.Write(key)
		b.WriteByte(':')
		b.Write(data)
		wrote = true
	}
	b.WriteByte('}')
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: b.String()}}}
}
