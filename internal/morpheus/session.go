package morpheus

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chat"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/gateway"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"github.com/lotekrelay/nebu/pkg/text"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// Own MCP tool server label, matching morpheus.svelte.ts.
	nebuServerName = "nebu"
	// Per-watcher buffered event queue size.
	watcherBuffer = 128
	// Gateway header instructing the gateway to pass tool calls back to Morpheus so approval rules apply.
	approveToolsHeader = "X-Nebu-Approve-Tools"
)

type sessionWatcher struct {
	ch chan *v1.MorpheusEvent
}

// toolDef describes one tool offered to the model in a Morpheus completion request.
type toolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Server      string
	NodeID      string
	ReadOnly    bool
	Destructive bool
	// "mcp" for nebu's own MCP server, "tools" for search/fetch servers from tools.Registry.
	Source string
}

// liveSession holds the in-memory runtime state of an active Morpheus session.
type liveSession struct {
	id    string
	owner db.ChatOwner

	mu                 sync.Mutex
	ownerKey           string
	identity           auth.Identity
	title              string
	model              string
	state              v1.MorpheusSessionState
	turns              []*v1.ChatTurn
	pending            []*v1.MorpheusPendingCall
	followingTaskIDs   []string
	askBeforeChanges   bool
	effort             string
	thinking           *bool
	draftText          string
	err                string
	pageContext        string
	createdAt          time.Time
	updatedAt          time.Time
	lastActivityAt     time.Time
	idleTimeoutSeconds uint32

	idleTimer     *time.Timer
	idleGen       uint64
	idleExpiresAt time.Time

	runCancel context.CancelFunc
	runDone   chan struct{}

	watchers map[*sessionWatcher]struct{}
	closed   bool

	// Lazily opened in-memory MCP client session bound to mcpIdentity.
	mcpClient   *mcp.ClientSession
	mcpClose    func() error
	mcpIdentity auth.Identity
}

func newLiveSession(id string, owner db.ChatOwner, ownerKey string, identity auth.Identity, idleSecs uint32, now time.Time) *liveSession {
	return &liveSession{
		id:                 id,
		owner:              owner,
		ownerKey:           ownerKey,
		identity:           identity,
		state:              v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE,
		createdAt:          now,
		updatedAt:          now,
		lastActivityAt:     now,
		idleTimeoutSeconds: idleSecs,
		watchers:           map[*sessionWatcher]struct{}{},
	}
}

func hydrateLiveSession(saved *v1.MorpheusSession, owner db.ChatOwner, ownerKey string, identity auth.Identity, idleSecs uint32, now time.Time) *liveSession {
	ls := newLiveSession(saved.GetId(), owner, ownerKey, identity, idleSecs, now)
	ls.title = saved.GetTitle()
	ls.model = saved.GetModel()
	ls.askBeforeChanges = saved.GetAskBeforeChanges()
	ls.effort = saved.GetEffort()
	ls.thinking = cloneBoolPtr(saved.Thinking)
	ls.err = saved.GetError()
	if saved.GetCreatedAt() != nil {
		ls.createdAt = saved.GetCreatedAt().AsTime()
	}
	if saved.GetUpdatedAt() != nil {
		ls.updatedAt = saved.GetUpdatedAt().AsTime()
	}
	if saved.GetLastActivityAt() != nil {
		ls.lastActivityAt = saved.GetLastActivityAt().AsTime()
	} else {
		ls.lastActivityAt = ls.updatedAt
	}
	for _, t := range saved.GetTurns() {
		ls.turns = append(ls.turns, proto.Clone(t).(*v1.ChatTurn))
	}
	for _, p := range saved.GetPendingCalls() {
		ls.pending = append(ls.pending, proto.Clone(p).(*v1.MorpheusPendingCall))
	}
	if len(saved.GetFollowingTaskIds()) > 0 {
		ls.followingTaskIDs = append([]string(nil), saved.GetFollowingTaskIds()...)
	}
	switch {
	case len(ls.pending) > 0:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL
	case len(ls.followingTaskIDs) > 0:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_TASK
	default:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE
	}
	return ls
}

func (ls *liveSession) snapshotLocked(includeTurns bool) *v1.MorpheusSession {
	s := &v1.MorpheusSession{
		Id:                 ls.id,
		Title:              ls.title,
		Model:              ls.model,
		State:              ls.state,
		TurnCount:          uint32(len(ls.turns)),
		PendingCount:       uint32(len(ls.pending)),
		AskBeforeChanges:   ls.askBeforeChanges,
		Effort:             ls.effort,
		Thinking:           cloneBoolPtr(ls.thinking),
		Error:              ls.err,
		CreatedAt:          timestamppb.New(ls.createdAt),
		UpdatedAt:          timestamppb.New(ls.updatedAt),
		LastActivityAt:     timestamppb.New(ls.lastActivityAt),
		IdleTimeoutSeconds: ls.idleTimeoutSeconds,
		Owner:              ls.ownerKey,
	}
	if len(ls.pending) > 0 {
		s.PendingCalls = make([]*v1.MorpheusPendingCall, len(ls.pending))
		for i, p := range ls.pending {
			s.PendingCalls[i] = proto.Clone(p).(*v1.MorpheusPendingCall)
		}
	}
	if len(ls.followingTaskIDs) > 0 {
		s.FollowingTaskIds = append([]string(nil), ls.followingTaskIDs...)
	}
	if !ls.idleExpiresAt.IsZero() && (ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE || ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL) {
		s.IdleExpiresAt = timestamppb.New(ls.idleExpiresAt)
	}
	if includeTurns {
		s.DraftText = ls.draftText
		if len(ls.turns) > 0 {
			s.Turns = make([]*v1.ChatTurn, len(ls.turns))
			for i, t := range ls.turns {
				s.Turns[i] = proto.Clone(t).(*v1.ChatTurn)
			}
		}
	}
	return s
}

func (ls *liveSession) startIdleLocked(m *Manager) {
	ls.idleGen++
	gen := ls.idleGen
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
	}
	ls.idleExpiresAt = m.now().Add(m.idleTimeout)
	ls.idleTimer = time.AfterFunc(m.idleTimeout, func() {
		m.onIdleExpire(ls.id, gen)
	})
}

func (ls *liveSession) stopIdleLocked() {
	ls.idleGen++
	if ls.idleTimer != nil {
		ls.idleTimer.Stop()
		ls.idleTimer = nil
	}
	ls.idleExpiresAt = time.Time{}
}

func (ls *liveSession) broadcastLocked(ev *v1.MorpheusEvent) {
	if len(ls.watchers) == 0 {
		return
	}
	important := ev.GetSession() != nil || ev.GetClosed()
	for w := range ls.watchers {
		select {
		case w.ch <- ev:
		default:
			if !important {
				continue
			}
			// Drop oldest buffered event(s) so watchers never miss an authoritative snapshot or close.
		drain:
			for {
				select {
				case <-w.ch:
				default:
					break drain
				}
			}
			select {
			case w.ch <- ev:
			default:
			}
		}
	}
}

func (ls *liveSession) closeWatchersLocked() {
	if len(ls.watchers) == 0 {
		return
	}
	ls.broadcastLocked(&v1.MorpheusEvent{Closed: true})
	for w := range ls.watchers {
		close(w.ch)
		delete(ls.watchers, w)
	}
}

func (ls *liveSession) settleToolLocked(callID, result string, failed bool, tookMs uint32, now time.Time) {
	// Update matching TraceToolCall on the last assistant turn.
	for i := len(ls.turns) - 1; i >= 0; i-- {
		if ls.turns[i].GetRole() != "assistant" {
			continue
		}
		for _, tc := range ls.turns[i].GetToolCalls() {
			if tc.GetId() == callID {
				tc.Result = result
				tc.Failed = failed
				tc.TookMs = tookMs
				break
			}
		}
		break
	}
	ls.turns = append(ls.turns, &v1.ChatTurn{
		Id:         newID(),
		Role:       "tool",
		Text:       result,
		ToolCallId: callID,
		StartedAt:  timestamppb.New(now),
		FinishedAt: timestamppb.New(now),
	})
	kept := ls.pending[:0]
	for _, p := range ls.pending {
		if p.GetId() != callID {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		ls.pending = nil
	} else {
		ls.pending = append([]*v1.MorpheusPendingCall(nil), kept...)
	}
	ls.updatedAt = now
	ls.lastActivityAt = now
}

func (ls *liveSession) followTaskLocked(answer string) {
	var doc struct {
		Task *struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"task"`
	}
	if json.Unmarshal([]byte(answer), &doc) != nil || doc.Task == nil || doc.Task.ID == "" {
		return
	}
	if doc.Task.State != "TASK_STATE_PENDING" && doc.Task.State != "TASK_STATE_RUNNING" {
		return
	}
	if !slices.Contains(ls.followingTaskIDs, doc.Task.ID) {
		ls.followingTaskIDs = append(ls.followingTaskIDs, doc.Task.ID)
	}
}

func sameIdentity(a, b auth.Identity) bool {
	return a.Subject == b.Subject && a.Provider == b.Provider && a.Role == b.Role && a.TokenPrefix == b.TokenPrefix && slices.Equal(a.Scopes, b.Scopes)
}

func (m *Manager) ensureMCP(ls *liveSession) (*mcp.ClientSession, error) {
	if m.d.MCP == nil {
		return nil, nil
	}
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return nil, context.Canceled
	}
	if ls.mcpClient != nil && sameIdentity(ls.mcpIdentity, ls.identity) {
		cs := ls.mcpClient
		ls.mu.Unlock()
		return cs, nil
	}
	oldClose := ls.mcpClose
	ls.mcpClient, ls.mcpClose = nil, nil
	id := ls.identity
	ls.mu.Unlock()

	if oldClose != nil {
		_ = oldClose()
	}
	st, ct := mcp.NewInMemoryTransports()
	ss, err := m.d.MCP.Connect(WithCallerIdentity(m.ctx, id), st, nil)
	if err != nil {
		return nil, err
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "nebu-morpheus", Version: "1"}, nil).Connect(m.ctx, ct, nil)
	if err != nil {
		_ = ss.Close()
		return nil, err
	}
	closeFn := func() error {
		return errors.Join(cs.Close(), ss.Close())
	}
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		_ = closeFn()
		return nil, context.Canceled
	}
	ls.mcpClient = cs
	ls.mcpClose = closeFn
	ls.mcpIdentity = id
	ls.mu.Unlock()
	return cs, nil
}

// collectTools lists nebu's own MCP tools (with readOnly / destructive annotations) and any ready
// search/fetch tool servers from Tools.Registry, plus the MCP instructions text.
func (m *Manager) collectTools(ctx context.Context, ls *liveSession) (string, []toolDef, map[string]toolDef) {
	instructions := ""
	var list []toolDef
	byName := map[string]toolDef{}

	if cs, err := m.ensureMCP(ls); err == nil && cs != nil {
		if init := cs.InitializeResult(); init != nil && init.Instructions != "" {
			instructions = init.Instructions
		}
		var cursor string
		for {
			res, lerr := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
			if lerr != nil {
				m.log.Warn("morpheus mcp list tools failed", "session", ls.id, "err", lerr)
				break
			}
			for _, t := range res.Tools {
				schema := json.RawMessage(`{"type":"object","properties":{}}`)
				if t.InputSchema != nil {
					if raw, merr := json.Marshal(t.InputSchema); merr == nil && len(raw) > 0 && string(raw) != "null" {
						schema = raw
					}
				}
				ro := t.Annotations != nil && t.Annotations.ReadOnlyHint
				dest := t.Annotations != nil && t.Annotations.DestructiveHint != nil && *t.Annotations.DestructiveHint
				td := toolDef{
					Name:        t.Name,
					Description: t.Description,
					Schema:      schema,
					Server:      nebuServerName,
					ReadOnly:    ro,
					Destructive: dest,
					Source:      "mcp",
				}
				list = append(list, td)
				byName[td.Name] = td
			}
			if res.NextCursor == "" {
				break
			}
			cursor = res.NextCursor
		}
	} else if err != nil && !errors.Is(err, context.Canceled) {
		m.log.Warn("morpheus mcp connect failed", "session", ls.id, "err", err)
	}

	if m.d.Tools != nil {
		for _, st := range m.d.Tools.Status() {
			if st.GetState() != v1.ToolServerState_TOOL_SERVER_STATE_READY {
				continue
			}
			kind := st.GetServer().GetKind()
			if kind != v1.ToolServerKind_TOOL_SERVER_KIND_SEARCH && kind != v1.ToolServerKind_TOOL_SERVER_KIND_FETCH {
				continue
			}
			serverRef := cmp.Or(st.GetRef(), st.GetServer().GetName())
			for _, ti := range st.GetTools() {
				if _, exists := byName[ti.GetName()]; exists {
					continue
				}
				schema := json.RawMessage(`{"type":"object","properties":{}}`)
				if raw := strings.TrimSpace(ti.GetSchema()); raw != "" && json.Valid([]byte(raw)) {
					schema = json.RawMessage(raw)
				}
				td := toolDef{
					Name:        ti.GetName(),
					Description: ti.GetDescription(),
					Schema:      schema,
					Server:      serverRef,
					NodeID:      st.GetNodeId(),
					ReadOnly:    ti.GetReadOnly(),
					Source:      "tools",
				}
				list = append(list, td)
				byName[td.Name] = td
			}
		}
	}
	return instructions, list, byName
}

func autoApprove(td toolDef, known, askBeforeChanges bool) bool {
	if !known {
		return false
	}
	if td.Source == "mcp" {
		return td.ReadOnly || (!askBeforeChanges && !td.Destructive)
	}
	return td.ReadOnly || !askBeforeChanges
}

func (m *Manager) executeTool(ctx context.Context, ls *liveSession, call *v1.MorpheusPendingCall, byName map[string]toolDef) (string, bool, uint32, bool) {
	started := m.now()
	td, known := byName[call.GetName()]
	argsStr := strings.TrimSpace(call.GetArguments())
	if argsStr == "" {
		argsStr = "{}"
	}

	if !known || td.Source == "mcp" {
		cs, err := m.ensureMCP(ls)
		if err != nil {
			if ctx.Err() != nil {
				return "", false, 0, true
			}
			return err.Error(), true, uint32(m.now().Sub(started).Milliseconds()), false
		}
		if cs == nil {
			return fmt.Sprintf("unknown tool %q", call.GetName()), true, uint32(m.now().Sub(started).Milliseconds()), false
		}
		var argsObj any = map[string]any{}
		if err := json.Unmarshal([]byte(argsStr), &argsObj); err != nil {
			return fmt.Sprintf("invalid tool arguments: %v", err), true, uint32(m.now().Sub(started).Milliseconds()), false
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: call.GetName(), Arguments: argsObj})
		if err != nil {
			if ctx.Err() != nil {
				return "", false, 0, true
			}
			return err.Error(), true, uint32(m.now().Sub(started).Milliseconds()), false
		}
		var parts []string
		for _, c := range res.Content {
			switch c := c.(type) {
			case *mcp.TextContent:
				parts = append(parts, c.Text)
			case *mcp.ImageContent:
				parts = append(parts, fmt.Sprintf("[image %s]", c.MIMEType))
			case *mcp.AudioContent:
				parts = append(parts, fmt.Sprintf("[audio %s]", c.MIMEType))
			default:
				if raw, merr := json.Marshal(c); merr == nil {
					parts = append(parts, string(raw))
				}
			}
		}
		return strings.Join(parts, "\n"), res.IsError, uint32(m.now().Sub(started).Milliseconds()), false
	}

	if m.d.Tools == nil {
		return fmt.Sprintf("tool server %q is unavailable", td.Server), true, uint32(m.now().Sub(started).Milliseconds()), false
	}
	res, err := m.d.Tools.Call(ctx, td.NodeID, call.GetName(), json.RawMessage(argsStr))
	if err != nil {
		if ctx.Err() != nil {
			return "", false, 0, true
		}
		return err.Error(), true, uint32(m.now().Sub(started).Milliseconds()), false
	}
	var parts []string
	for _, p := range res.Parts {
		if p.Type == "image" {
			parts = append(parts, fmt.Sprintf("[image %s]", p.MediaType))
		} else {
			parts = append(parts, p.Text)
		}
	}
	return strings.Join(parts, "\n"), res.Failed, uint32(m.now().Sub(started).Milliseconds()), false
}

func (m *Manager) runAnswerWorker(runCtx context.Context, runDone chan struct{}, ls *liveSession) {
	defer m.wg.Done()
	defer close(runDone)
	m.answerLoop(runCtx, ls)
	m.finishWorker(runCtx, ls)
}

func (m *Manager) runApprovedCallWorker(runCtx context.Context, runDone chan struct{}, ls *liveSession, call *v1.MorpheusPendingCall) {
	defer m.wg.Done()
	defer close(runDone)

	_, _, byName := m.collectTools(runCtx, ls)
	resText, failed, tookMs, canceled := m.executeTool(runCtx, ls, call, byName)
	if canceled {
		m.finishWorker(runCtx, ls)
		return
	}

	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return
	}
	if !failed {
		ls.followTaskLocked(resText)
	}
	ls.settleToolLocked(call.GetId(), resText, failed, tookMs, now)
	remaining := len(ls.pending)
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	_ = m.persist(ls.owner, snap)
	m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)

	if remaining == 0 && runCtx.Err() == nil {
		m.answerLoop(runCtx, ls)
	}
	m.finishWorker(runCtx, ls)
}

func (m *Manager) runTaskFollowUpWorker(runCtx context.Context, runDone chan struct{}, ls *liveSession, task *v1.Task) {
	defer m.wg.Done()
	defer close(runDone)
	m.tellAndAnswer(runCtx, ls, task)
	m.finishWorker(runCtx, ls)
}

func (m *Manager) tellAndAnswer(runCtx context.Context, ls *liveSession, task *v1.Task) {
	said := task.GetTitle() + " " + text.Enum(task.GetState())
	if task.GetError() != "" {
		said += ": " + task.GetError()
	}
	left := m.taskOutcome(runCtx, task)
	if runCtx.Err() != nil {
		return
	}
	turnText := said
	if left != "" {
		turnText = said + "\n" + left
	}
	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return
	}
	ls.turns = append(ls.turns, &v1.ChatTurn{
		Id:        newID(),
		Role:      "user",
		Text:      turnText,
		StartedAt: timestamppb.New(now),
		TaskState: task.GetState(),
	})
	ls.updatedAt = now
	ls.lastActivityAt = now
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	_ = m.persist(ls.owner, snap)
	m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)

	m.answerLoop(runCtx, ls)
}

// finishWorker checks if another followed task already completed while the worker ran,
// otherwise transitions the live session into WAITING_APPROVAL, WAITING_TASK, or IDLE.
func (m *Manager) finishWorker(runCtx context.Context, ls *liveSession) {
	for runCtx.Err() == nil {
		ls.mu.Lock()
		if ls.closed {
			ls.runCancel = nil
			ls.runDone = nil
			ls.mu.Unlock()
			return
		}
		if len(ls.pending) > 0 || len(ls.followingTaskIDs) == 0 {
			ls.mu.Unlock()
			break
		}
		followed := append([]string(nil), ls.followingTaskIDs...)
		ls.mu.Unlock()

		var nextEnded *v1.Task
		for _, tid := range followed {
			if t := m.lookupEndedTask(tid); t != nil {
				nextEnded = t
				break
			}
		}
		if nextEnded == nil {
			break
		}
		ls.mu.Lock()
		if ls.closed || !slices.Contains(ls.followingTaskIDs, nextEnded.GetId()) {
			ls.mu.Unlock()
			break
		}
		ls.followingTaskIDs = removeString(ls.followingTaskIDs, nextEnded.GetId())
		ls.mu.Unlock()

		m.tellAndAnswer(runCtx, ls, nextEnded)
	}

	now := m.now()
	ls.mu.Lock()
	ls.runCancel = nil
	ls.runDone = nil
	if ls.closed {
		ls.mu.Unlock()
		return
	}
	ls.draftText = ""
	ls.updatedAt = now
	ls.lastActivityAt = now
	switch {
	case len(ls.pending) > 0:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL
		ls.startIdleLocked(m)
	case len(ls.followingTaskIDs) > 0:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_TASK
		ls.stopIdleLocked()
	default:
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE
		ls.startIdleLocked(m)
	}
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	_ = m.persist(ls.owner, snap)
	m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
}

func (m *Manager) answerLoop(runCtx context.Context, ls *liveSession) {
	for round := 0; round < maxToolRounds; round++ {
		if runCtx.Err() != nil {
			return
		}
		instructions, toolList, byName := m.collectTools(runCtx, ls)
		if runCtx.Err() != nil {
			return
		}
		ls.mu.Lock()
		if ls.closed {
			ls.mu.Unlock()
			return
		}
		id := ls.identity
		model := ls.model
		effort := ls.effort
		thinking := cloneBoolPtr(ls.thinking)
		pageContext := ls.pageContext
		askBefore := ls.askBeforeChanges
		turnsCopy := make([]*v1.ChatTurn, len(ls.turns))
		for i, t := range ls.turns {
			turnsCopy[i] = proto.Clone(t).(*v1.ChatTurn)
		}
		ls.draftText = ""
		ls.mu.Unlock()

		sysPrompt := m.buildSystemPrompt(runCtx, instructions, id, pageContext)
		payload, err := buildCompletionBody(model, sysPrompt, turnsCopy, toolList, effort, thinking)
		if err != nil {
			m.recordTurnError(ls, err.Error())
			return
		}

		assistant, calls, streamErr := m.streamRound(runCtx, ls, id, payload, byName)
		if streamErr != nil {
			ls.mu.Lock()
			if ls.closed {
				ls.mu.Unlock()
				return
			}
			now := m.now()
			assistant.FinishedAt = timestamppb.New(now)
			if runCtx.Err() != nil {
				assistant.Stop = "cancelled"
				if assistant.GetText() != "" || len(assistant.GetToolCalls()) > 0 {
					ls.turns = append(ls.turns, assistant)
				}
			} else {
				assistant.Error = streamErr.Error()
				ls.err = streamErr.Error()
				ls.turns = append(ls.turns, assistant)
			}
			ls.draftText = ""
			ls.updatedAt = now
			ls.lastActivityAt = now
			snap := ls.snapshotLocked(true)
			summary := ls.snapshotLocked(false)
			ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
			ls.mu.Unlock()

			_ = m.persist(ls.owner, snap)
			m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
			return
		}

		now := m.now()
		ls.mu.Lock()
		if ls.closed {
			ls.mu.Unlock()
			return
		}
		assistant.FinishedAt = timestamppb.New(now)
		ls.turns = append(ls.turns, assistant)
		ls.draftText = ""
		ls.pending = nil
		for _, c := range calls {
			ls.pending = append(ls.pending, proto.Clone(c).(*v1.MorpheusPendingCall))
		}
		ls.updatedAt = now
		ls.lastActivityAt = now
		snap := ls.snapshotLocked(true)
		summary := ls.snapshotLocked(false)
		ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
		ls.mu.Unlock()

		_ = m.persist(ls.owner, snap)
		m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)

		if len(calls) == 0 {
			return
		}

		// Run any auto-approved calls immediately; leave non-auto calls in pending.
		for _, c := range calls {
			if runCtx.Err() != nil {
				return
			}
			td, known := byName[c.GetName()]
			if !autoApprove(td, known, askBefore) {
				continue
			}
			resText, failed, tookMs, canceled := m.executeTool(runCtx, ls, c, byName)
			if canceled {
				return
			}
			now := m.now()
			ls.mu.Lock()
			if ls.closed {
				ls.mu.Unlock()
				return
			}
			if !failed {
				ls.followTaskLocked(resText)
			}
			ls.settleToolLocked(c.GetId(), resText, failed, tookMs, now)
			snap := ls.snapshotLocked(true)
			summary := ls.snapshotLocked(false)
			ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
			ls.mu.Unlock()

			_ = m.persist(ls.owner, snap)
			m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
		}

		// If any tool calls remain unapproved, pause and wait for operator approval.
		ls.mu.Lock()
		remaining := len(ls.pending)
		ls.mu.Unlock()
		if remaining > 0 {
			return
		}
	}
}

func (m *Manager) recordTurnError(ls *liveSession, msg string) {
	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return
	}
	ls.err = msg
	ls.draftText = ""
	ls.turns = append(ls.turns, &v1.ChatTurn{
		Id:         newID(),
		Role:       "assistant",
		Error:      msg,
		StartedAt:  timestamppb.New(now),
		FinishedAt: timestamppb.New(now),
		Dialect:    "openai",
	})
	ls.updatedAt = now
	ls.lastActivityAt = now
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()
	_ = m.persist(ls.owner, snap)
	m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
}

func (m *Manager) streamRound(ctx context.Context, ls *liveSession, id auth.Identity, payload []byte, byName map[string]toolDef) (*v1.ChatTurn, []*v1.MorpheusPendingCall, error) {
	assistant := &v1.ChatTurn{
		Id:        newID(),
		Role:      "assistant",
		StartedAt: timestamppb.New(m.now()),
		Dialect:   "openai",
	}
	if m.d.Gateway == nil {
		return assistant, nil, errors.New("gateway is unavailable")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.d.Gateway.LocalBase()+chat.OpenAIChat, bytes.NewReader(payload))
	if err != nil {
		return assistant, nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(approveToolsHeader, "all")
	httpReq.Header.Set("X-Request-Id", newID())

	resp, err := m.d.Gateway.ClientForIdentity("morpheus", id).Do(httpReq)
	if err != nil {
		return assistant, nil, err
	}
	defer resp.Body.Close()

	if traceID := resp.Header.Get(gateway.TraceHeader); traceID != "" {
		assistant.TraceId = traceID
	}
	if resp.StatusCode >= http.StatusMultipleChoices {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		msg := chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ErrorMessage(raw)
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		if msg == "" {
			msg = resp.Status
		}
		return assistant, nil, errors.New(msg)
	}

	var draft strings.Builder
	var inThinking bool
	var finalCalls []*v1.MorpheusPendingCall
	closeThinking := func(sep string) {
		if !inThinking {
			return
		}
		draft.WriteString(sep)
		inThinking = false
	}

	err = chat.RuntimeOf(v1.ApiFlavor_API_FLAVOR_OPENAI).ParseStream(resp.Body, func(ev chat.Event) error {
		if ev.Choice != 0 {
			return nil
		}
		switch ev.Kind {
		case chat.Thought:
			if ev.Text == "" {
				return nil
			}
			if assistant.FirstTokenAt == nil {
				assistant.FirstTokenAt = timestamppb.New(m.now())
			}
			if !inThinking {
				draft.WriteString("<think>\n")
				inThinking = true
			}
			draft.WriteString(ev.Text)
			ls.mu.Lock()
			ls.draftText = draft.String()
			ls.broadcastLocked(&v1.MorpheusEvent{ReasoningDelta: ev.Text})
			ls.mu.Unlock()
		case chat.Said:
			if ev.Text == "" {
				return nil
			}
			if assistant.FirstTokenAt == nil {
				assistant.FirstTokenAt = timestamppb.New(m.now())
			}
			closeThinking("\n</think>\n\n")
			draft.WriteString(ev.Text)
			ls.mu.Lock()
			ls.draftText = draft.String()
			ls.broadcastLocked(&v1.MorpheusEvent{DraftDelta: ev.Text})
			ls.mu.Unlock()
		case chat.Called:
			if assistant.FirstTokenAt == nil {
				assistant.FirstTokenAt = timestamppb.New(m.now())
			}
			if inThinking {
				closeThinking("\n</think>")
				ls.mu.Lock()
				ls.draftText = draft.String()
				ls.mu.Unlock()
			}
		case chat.Stopped:
			closeThinking("\n</think>")
			if ev.Res != nil {
				if ev.Res.Usage.In > 0 {
					assistant.PromptTokens = uint32(ev.Res.Usage.In)
				}
				if ev.Res.Usage.Out > 0 {
					assistant.CompletionTokens = uint32(ev.Res.Usage.Out)
				}
				assistant.Stop = ev.Res.Stop
				for i, tc := range ev.Res.ToolCalls {
					callID := tc.ID
					if callID == "" {
						callID = fmt.Sprintf("call_%d", i)
					}
					args := tc.Args
					if args == "" {
						args = "{}"
					}
					td := byName[tc.Name]
					finalCalls = append(finalCalls, &v1.MorpheusPendingCall{
						Id:          callID,
						Name:        tc.Name,
						Arguments:   args,
						Server:      td.Server,
						Destructive: td.Destructive,
					})
					assistant.ToolCalls = append(assistant.ToolCalls, &v1.TraceToolCall{
						Id:        callID,
						Name:      tc.Name,
						Arguments: args,
						Server:    td.Server,
					})
				}
			}
		case chat.Failed:
			if ev.Failure != nil && ev.Failure.Message != "" {
				return errors.New(ev.Failure.Message)
			}
			return errors.New("stream failed")
		}
		return nil
	})
	closeThinking("\n</think>")
	assistant.Text = draft.String()
	if err != nil {
		return assistant, nil, err
	}
	if assistant.Stop == "" {
		assistant.Stop = chat.StopOf("", len(finalCalls))
	}
	return assistant, finalCalls, nil
}

func buildCompletionBody(model, systemPrompt string, turns []*v1.ChatTurn, toolList []toolDef, effort string, thinking *bool) ([]byte, error) {
	answered := map[string]bool{}
	for _, t := range turns {
		if t.GetRole() == "tool" && t.GetToolCallId() != "" {
			answered[t.GetToolCallId()] = true
		}
	}

	messages := make([]map[string]any, 0, len(turns)+1)
	if systemPrompt != "" {
		messages = append(messages, map[string]any{"role": "system", "content": systemPrompt})
	}
	for _, t := range turns {
		switch t.GetRole() {
		case "tool":
			messages = append(messages, map[string]any{
				"role":         "tool",
				"tool_call_id": t.GetToolCallId(),
				"content":      t.GetText(),
			})
		case "assistant":
			var calls []map[string]any
			for _, c := range t.GetToolCalls() {
				if !answered[c.GetId()] {
					continue
				}
				calls = append(calls, map[string]any{
					"id":   c.GetId(),
					"type": "function",
					"function": map[string]any{
						"name":      c.GetName(),
						"arguments": c.GetArguments(),
					},
				})
			}
			textContent := historyText(t.GetText())
			if len(calls) > 0 {
				var content any
				if textContent != "" {
					content = textContent
				}
				messages = append(messages, map[string]any{
					"role":       "assistant",
					"content":    content,
					"tool_calls": calls,
				})
			} else {
				messages = append(messages, map[string]any{
					"role":    "assistant",
					"content": textContent,
				})
			}
		default:
			messages = append(messages, map[string]any{
				"role":    t.GetRole(),
				"content": t.GetText(),
			})
		}
	}

	body := map[string]any{
		"model":          model,
		"messages":       messages,
		"stream":         true,
		"stream_options": map[string]bool{"include_usage": true},
	}
	if effort != "" {
		body["reasoning_effort"] = effort
	}
	if thinking != nil {
		body["reasoning"] = map[string]bool{"enabled": *thinking}
	}
	if len(toolList) > 0 {
		wireTools := make([]map[string]any, 0, len(toolList))
		for _, td := range toolList {
			wireTools = append(wireTools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        td.Name,
					"description": td.Description,
					"parameters":  td.Schema,
				},
			})
		}
		body["tools"] = wireTools
	}
	return json.Marshal(body)
}
