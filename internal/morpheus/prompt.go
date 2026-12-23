package morpheus

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/instances"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/redact"
	"github.com/lotekrelay/nebu/pkg/text"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// Maximum number of names of any one resource kind listed in Morpheus's context block.
	contextNameLimit = 20
	// Tail lines of an instance or task log included when reporting a followed task outcome.
	taskLogTail = 30
)

// Lead instructions placed before page and runtime context in Morpheus's system prompt.
const morpheusLead = "You are Morpheus, the assistant built into nebu's web UI. You act on behalf of the signed-in user through these tools. The lines below describe what they are looking at in their browser right now. Use the tools to look up anything else.\n" +
	"A call that changes something waits in the panel for the person to run or skip it whenever they have asked for that.\n" +
	"When a tool starts a task, you are told when it ends, with how the launch went, what it measured, and the end of its log, so don't poll it with get_task."

var thinkBlockRe = regexp.MustCompile(`(?is)<think>.*?</think>\s*`)

// historyText strips completed <think>...</think> blocks from prior assistant turns when answer text remains.
func historyText(s string) string {
	stripped := strings.TrimSpace(thinkBlockRe.ReplaceAllString(s, ""))
	if stripped != "" {
		return stripped
	}
	return s
}

func newID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%024x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func contextLine(label string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	if len(names) > contextNameLimit {
		names = names[:contextNameLimit]
	}
	return label + ": " + strings.Join(names, ", ")
}

func joinNonEmpty(sep string, parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// buildSystemPrompt assembles Morpheus's system prompt from MCP instructions, lead guidance,
// the caller's UI page context, and current daemon runtime state.
func (m *Manager) buildSystemPrompt(ctx context.Context, instructions string, id auth.Identity, pageContext string) string {
	var lines []string
	if pc := strings.TrimSpace(pageContext); pc != "" {
		lines = append(lines, pc)
	}
	displayName := cmp.Or(id.Name, id.Email, id.Subject)
	role := ""
	if id.Role != v1.Role_ROLE_UNSPECIFIED {
		role = auth.RoleName(id.Role)
	}
	if who := joinNonEmpty(", ", displayName, role); who != "" {
		lines = append(lines, "Signed in as "+who)
	}
	hostName := ""
	if m.d.Settings != nil {
		if s := m.d.Settings.Get(); s != nil {
			hostName = strings.TrimSpace(s.GetHostLabel())
		}
	}
	if hostName == "" && m.d.Host != nil {
		if prof, err := m.d.Host.Profile(ctx, false); err == nil && prof != nil {
			hostName = strings.TrimSpace(prof.GetHostname())
		}
	}
	if hostName != "" {
		hostLine := "Host: " + hostName
		if m.d.Mesh != nil && m.d.Mesh.Joined() {
			hostLine += ", mesh of " + plural(len(m.d.Mesh.Nodes()), "node")
		}
		lines = append(lines, hostLine)
	}
	if m.d.Instances != nil {
		var names []string
		for _, inst := range m.d.Instances.List(false) {
			if inst.GetState() == v1.InstanceState_INSTANCE_STATE_STOPPED {
				continue
			}
			names = append(names, inst.GetName()+" "+text.Enum(inst.GetState()))
		}
		if l := contextLine("Instances", names); l != "" {
			lines = append(lines, l)
		}
	}
	if m.d.Slots != nil {
		var names []string
		for _, sl := range m.d.Slots.List() {
			names = append(names, sl.GetName()+" "+text.Enum(sl.GetState()))
		}
		if l := contextLine("Slots", names); l != "" {
			lines = append(lines, l)
		}
	}
	if rl, ok := m.d.Gateway.(RouteLister); ok && rl != nil {
		var names []string
		for _, rt := range rl.Routes() {
			if rt.GetStatus().GetState() == v1.RouteState_ROUTE_STATE_READY {
				names = append(names, rt.GetName())
			}
		}
		if l := contextLine("Routes ready", names); l != "" {
			lines = append(lines, l)
		}
	}
	if m.d.Tasks != nil {
		var names []string
		for _, t := range m.d.Tasks.List(true) {
			names = append(names, t.GetTitle())
		}
		if l := contextLine("Tasks running", names); l != "" {
			lines = append(lines, l)
		}
	}
	ctxBlock := morpheusLead
	if len(lines) > 0 {
		ctxBlock += "\n\n" + strings.Join(lines, "\n")
	}
	return joinNonEmpty("\n\n", strings.TrimSpace(instructions), ctxBlock)
}

// taskOutcome builds the structured JSON summary appended to a followed-task completion turn
// (instance triage/measurements/plan/logs for launch tasks, or task log tail on failure).
func (m *Manager) taskOutcome(ctx context.Context, task *v1.Task) string {
	if task == nil {
		return ""
	}
	labels := task.GetLabels()
	instRef := labels["instance"]
	if instRef == "" && labels["slot"] != "" {
		instRef = labels["name"]
	}
	if instRef != "" && m.d.Instances != nil {
		rec, err := m.d.Instances.Get(instRef)
		if err == nil && rec != nil {
			rec = instances.Sanitize(rec)
			var logs []string
			_ = m.d.Instances.Logs(ctx, rec.GetId(), false, taskLogTail, func(got []string) error {
				logs = make([]string, len(got))
				for i, line := range got {
					logs[i] = redact.String(line)
				}
				return nil
			})
			out := map[string]any{
				"instance": rec.GetId(),
				"state":    rec.GetState().String(),
			}
			if rec.GetError() != "" {
				out["error"] = rec.GetError()
			}
			if len(rec.GetParams()) > 0 {
				out["params"] = rec.GetParams()
			}
			if len(rec.GetTriage()) > 0 {
				out["triage"] = protoSliceJSON(rec.GetTriage())
			}
			if len(rec.GetMeasurements()) > 0 {
				out["measurements"] = protoSliceJSON(rec.GetMeasurements())
			}
			if pools := rec.GetPlan().GetPools(); len(pools) > 0 {
				planned := make([]map[string]any, 0, len(pools))
				for _, p := range pools {
					planned = append(planned, map[string]any{
						"pool_id":        p.GetPoolId(),
						"used_bytes":     p.GetUsedBytes(),
						"capacity_bytes": p.GetCapacityBytes(),
					})
				}
				out["planned"] = planned
			}
			if len(logs) > 0 {
				out["log"] = logs
			}
			return marshalNoEscape(out)
		}
	}
	if task.GetState() != v1.TaskState_TASK_STATE_FAILED || m.d.Tasks == nil {
		return ""
	}
	_, logs, err := m.d.Tasks.Get(task.GetId())
	if err != nil || len(logs) == 0 {
		return ""
	}
	if len(logs) > taskLogTail {
		logs = logs[len(logs)-taskLogTail:]
	}
	clean := make([]string, len(logs))
	for i, line := range logs {
		clean[i] = redact.String(line)
	}
	return marshalNoEscape(map[string]any{"log": clean})
}

func protoSliceJSON[T proto.Message](items []T) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(items))
	mo := protojson.MarshalOptions{UseProtoNames: true}
	for _, it := range items {
		if raw, err := mo.Marshal(it); err == nil {
			out = append(out, json.RawMessage(raw))
		}
	}
	return out
}

func marshalNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}
