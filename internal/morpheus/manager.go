// Package morpheus runs daemon-managed Morpheus operator chat sessions with SQLite persistence,
// in-process MCP and tool execution, background task follow-up, live watcher streaming, and idle eviction.
package morpheus

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/lotekrelay/nebu/internal/auth"
	"github.com/lotekrelay/nebu/internal/chats"
	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/internal/tools"
	"github.com/lotekrelay/nebu/pkg/events"
	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// DefaultIdleTimeout is how long an idle or waiting-for-approval live session stays in daemon
	// memory before being evicted while remaining persisted in SQLite.
	DefaultIdleTimeout = 30 * time.Minute
	// Maximum tool-calling rounds per run to prevent unbounded loops.
	maxToolRounds = 32
	// Maximum ended tasks cached from event notifications for fast race-free follow-up.
	maxEndedTaskCache = 256
)

var (
	// Returned when a session does not exist or belongs to another account.
	ErrNotFound = errors.New("unknown morpheus session")
	// Returned when a request has invalid or missing fields.
	ErrInvalid = errors.New("invalid morpheus request")
	// Returned when a session is currently running and cannot accept a concurrent mutation.
	ErrBusy = errors.New("morpheus session is running")
)

// GatewayClient reaches the in-process inference gateway on behalf of an identified caller.
type GatewayClient interface {
	LocalBase() string
	ClientForIdentity(origin string, id auth.Identity) *http.Client
}

// RouteLister optionally supplies ready gateway routes for Morpheus's system prompt context.
// *gateway.Gateway implements both GatewayClient and RouteLister.
type RouteLister interface {
	Routes() []*v1.Route
}

// TaskReader reads task records and logs for followed task outcomes and runtime context.
type TaskReader interface {
	Get(id string) (*v1.Task, []string, error)
	List(activeOnly bool) []*v1.Task
}

// InstanceReader reads instance records and logs for followed task outcomes and runtime context.
type InstanceReader interface {
	Get(id string) (*v1.Instance, error)
	List(runningOnly bool) []*v1.Instance
	Logs(ctx context.Context, id string, follow bool, tail int, send func([]string) error) error
}

// HostReader reads the host profile for Morpheus's system prompt context.
type HostReader interface {
	Profile(ctx context.Context, refresh bool) (*v1.HostProfile, error)
}

// SlotReader optionally supplies slots for Morpheus's system prompt context.
type SlotReader interface {
	List() []*v1.Slot
}

// SettingsReader optionally supplies host settings (such as host label) for prompt context.
type SettingsReader interface {
	Get() *v1.Settings
}

// MeshReader optionally supplies mesh membership and nodes for prompt context.
type MeshReader interface {
	Joined() bool
	Nodes() []*v1.Node
}

// Deps supplies all collaborators for Manager.
type Deps struct {
	DB          *db.DB
	Events      *events.Bus
	Gateway     GatewayClient
	MCP         *mcp.Server
	Tools       *tools.Registry
	Tasks       TaskReader
	Instances   InstanceReader
	Host        HostReader
	Slots       SlotReader
	Settings    SettingsReader
	Mesh        MeshReader
	Log         *slog.Logger
	IdleTimeout time.Duration
	Clock       func() time.Time
}

// OwnerKey returns the canonical owner string stamped on MorpheusSession.Owner for global event
// filtering in auth.Guard.receives. It matches auth.Identity.Owner(), defaulting to
// auth.ProviderDaemon ("daemon") when auth is disabled.
func OwnerKey(id auth.Identity) string {
	return cmp.Or(id.Owner(), auth.ProviderDaemon)
}

type callerIdentityKey struct{}

// WithCallerIdentity attaches an auth.Identity to ctx for in-process tool execution (such as
// connecting to an in-memory *mcp.Server without live HTTP headers or cookies).
func WithCallerIdentity(ctx context.Context, id auth.Identity) context.Context {
	return context.WithValue(ctx, callerIdentityKey{}, id)
}

// CallerIdentity returns the auth.Identity attached via WithCallerIdentity, if any.
func CallerIdentity(ctx context.Context) (auth.Identity, bool) {
	id, ok := ctx.Value(callerIdentityKey{}).(auth.Identity)
	return id, ok
}

// Manager coordinates live Morpheus sessions, background streaming and tool loops, task follow-up,
// idle eviction, and SQLite persistence.
type Manager struct {
	d           Deps
	log         *slog.Logger
	idleTimeout time.Duration
	clock       func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu         sync.Mutex
	closed     bool
	live       map[string]*liveSession
	endedOrder []string
	endedTasks map[string]*v1.Task
}

// New constructs a Morpheus session manager. Call Run(ctx) to listen for followed task completions
// and Close() on daemon shutdown.
func New(d Deps) *Manager {
	idle := d.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	clock := d.Clock
	if clock == nil {
		clock = time.Now
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{
		d:           d,
		log:         log,
		idleTimeout: idle,
		clock:       clock,
		ctx:         ctx,
		cancel:      cancel,
		live:        map[string]*liveSession{},
		endedTasks:  map[string]*v1.Task{},
	}
}

func (m *Manager) now() time.Time { return m.clock().UTC() }

func (m *Manager) idleTimeoutSeconds() uint32 {
	secs := uint32(m.idleTimeout / time.Second)
	if secs == 0 && m.idleTimeout > 0 {
		return 1
	}
	return secs
}

// Run subscribes to daemon task events so live sessions following background tasks automatically
// ingest outcomes and continue their reasoning loop even when no browser watcher is attached.
func (m *Manager) Run(ctx context.Context) {
	if m.d.Events == nil {
		select {
		case <-ctx.Done():
		case <-m.ctx.Done():
		}
		return
	}
	sub := m.d.Events.Subscribe(ctx, []v1.EventKind{v1.EventKind_EVENT_KIND_TASK})
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.ctx.Done():
			return
		case ev := <-sub.Events():
			task := ev.GetTask()
			if task == nil || !taskEnded(task.GetState()) {
				continue
			}
			m.onTaskEnded(task)
		}
	}
}

// Close cancels all active Morpheus generations/tools, stops idle timers, closes watchers and MCP
// sessions, and waits for background goroutines to finish.
func (m *Manager) Close() {
	m.cancel()
	m.mu.Lock()
	m.closed = true
	sessions := make([]*liveSession, 0, len(m.live))
	for id, ls := range m.live {
		sessions = append(sessions, ls)
		delete(m.live, id)
	}
	m.mu.Unlock()

	for _, ls := range sessions {
		ls.mu.Lock()
		ls.closed = true
		ls.stopIdleLocked()
		cancel := ls.runCancel
		ls.closeWatchersLocked()
		mcpClose := ls.mcpClose
		ls.mcpClient, ls.mcpClose = nil, nil
		ls.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		if mcpClose != nil {
			_ = mcpClose()
		}
	}
	m.wg.Wait()
}

// Snapshot returns summary snapshots (without turns) of all currently live sessions across owners,
// stamped with Owner for per-account WatchEvents filtering.
func (m *Manager) Snapshot() []*v1.MorpheusSession {
	m.mu.Lock()
	sessions := make([]*liveSession, 0, len(m.live))
	for _, ls := range m.live {
		sessions = append(sessions, ls)
	}
	m.mu.Unlock()

	out := make([]*v1.MorpheusSession, 0, len(sessions))
	for _, ls := range sessions {
		ls.mu.Lock()
		if !ls.closed {
			out = append(out, ls.snapshotLocked(false))
		}
		ls.mu.Unlock()
	}
	sortSessionsNewest(out)
	return out
}

// List returns the caller's Morpheus sessions (summary only, no turns), overlaying live session
// state onto persisted SQLite history and applying query, live_only, cursor, and limit.
func (m *Manager) List(ctx context.Context, id auth.Identity, req *v1.ListMorpheusSessionsRequest) ([]*v1.MorpheusSession, string, error) {
	owner := chats.OwnerOf(id)
	ownerKey := OwnerKey(id)
	var query, cursor string
	var limit int
	var liveOnly bool
	if req != nil {
		query = req.GetQuery()
		cursor = req.GetCursor()
		limit = int(req.GetLimit())
		liveOnly = req.GetLiveOnly()
	}
	start, err := parseListCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	liveByID := map[string]*v1.MorpheusSession{}
	m.mu.Lock()
	var ownedLive []*liveSession
	for _, ls := range m.live {
		if ls.owner == owner {
			ownedLive = append(ownedLive, ls)
		}
	}
	m.mu.Unlock()
	for _, ls := range ownedLive {
		ls.mu.Lock()
		if !ls.closed {
			liveByID[ls.id] = ls.snapshotLocked(false)
		}
		ls.mu.Unlock()
	}

	var merged []*v1.MorpheusSession
	if liveOnly {
		merged = make([]*v1.MorpheusSession, 0, len(liveByID))
		for _, s := range liveByID {
			merged = append(merged, s)
		}
	} else {
		var stored []*v1.MorpheusSession
		if m.d.DB != nil {
			var derr error
			stored, _, derr = m.d.DB.ListMorpheusSessions(ctx, owner, "", "", 0)
			if derr != nil {
				return nil, "", derr
			}
		}
		seen := make(map[string]bool, len(stored)+len(liveByID))
		merged = make([]*v1.MorpheusSession, 0, len(stored)+len(liveByID))
		for _, s := range stored {
			seen[s.GetId()] = true
			if liveSnap, ok := liveByID[s.GetId()]; ok {
				merged = append(merged, liveSnap)
				continue
			}
			s.Owner = ownerKey
			s.IdleTimeoutSeconds = m.idleTimeoutSeconds()
			merged = append(merged, s)
		}
		for id, liveSnap := range liveByID {
			if !seen[id] {
				merged = append(merged, liveSnap)
			}
		}
	}

	merged = filterByQuery(merged, query)
	sortSessionsNewest(merged)
	if start >= len(merged) {
		return []*v1.MorpheusSession{}, "", nil
	}
	end := len(merged)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	next := ""
	if end < len(merged) {
		next = strconv.Itoa(end)
	}
	return merged[start:end], next, nil
}

// Get returns a single Morpheus session with full turns and live state if live, else persisted history.
func (m *Manager) Get(ctx context.Context, id auth.Identity, sessionID string) (*v1.MorpheusSession, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	m.mu.Unlock()
	if ls != nil {
		if ls.owner != owner {
			return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
		}
		ls.mu.Lock()
		closed := ls.closed
		var snap *v1.MorpheusSession
		if !closed {
			snap = ls.snapshotLocked(true)
		}
		ls.mu.Unlock()
		if !closed {
			return snap, nil
		}
	}
	if m.d.DB == nil {
		return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	s, err := m.d.DB.GetMorpheusSession(ctx, owner, sessionID)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, err
	}
	s.Owner = OwnerKey(id)
	s.IdleTimeoutSeconds = m.idleTimeoutSeconds()
	return s, nil
}

// Send creates a new Morpheus session or continues an existing live/persisted one, starting the
// streaming assistant & tool loop asynchronously under the daemon's base context.
func (m *Manager) Send(ctx context.Context, id auth.Identity, req *v1.SendMorpheusMessageRequest) (*v1.MorpheusSession, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: request is required", ErrInvalid)
	}
	prompt := strings.TrimSpace(req.GetPrompt())
	if prompt == "" {
		return nil, fmt.Errorf("%w: prompt is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	ls, created, err := m.openOrCreateSession(ctx, id, owner, strings.TrimSpace(req.GetSessionId()))
	if err != nil {
		return nil, err
	}

	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w %q", ErrNotFound, req.GetSessionId())
	}
	if ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: wait for the current response or stop it first", ErrBusy)
	}
	model := strings.TrimSpace(req.GetModel())
	if model == "" {
		model = ls.model
	}
	if model == "" {
		ls.mu.Unlock()
		if created {
			m.discardUnpersisted(ls)
		}
		return nil, fmt.Errorf("%w: model is required", ErrInvalid)
	}

	ls.identity = id
	ls.ownerKey = OwnerKey(id)
	ls.model = model
	ls.askBeforeChanges = req.GetAskBeforeChanges()
	ls.effort = req.GetEffort()
	ls.thinking = cloneBoolPtr(req.Thinking)
	if req.GetPageContext() != "" {
		ls.pageContext = req.GetPageContext()
	}
	ls.err = ""
	ls.pending = nil
	ls.draftText = ""
	ls.turns = append(ls.turns, &v1.ChatTurn{
		Id:        newID(),
		Role:      "user",
		Text:      prompt,
		StartedAt: timestamppb.New(now),
		Dialect:   "openai",
	})
	if strings.TrimSpace(ls.title) == "" {
		ls.title = chats.Title(ls.turns)
	}
	ls.updatedAt = now
	ls.lastActivityAt = now
	ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING
	ls.stopIdleLocked()
	runCtx, runCancel := context.WithCancel(m.ctx)
	runDone := make(chan struct{})
	ls.runCancel = runCancel
	ls.runDone = runDone
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	if err := m.persist(owner, snap); err != nil {
		m.log.Warn("morpheus session persist failed", "session", ls.id, "err", err)
	}
	action := v1.EventAction_EVENT_ACTION_UPDATED
	if created {
		action = v1.EventAction_EVENT_ACTION_CREATED
	}
	m.publish(action, summary)

	m.wg.Add(1)
	go m.runAnswerWorker(runCtx, runDone, ls)
	return snap, nil
}

// Watch streams the initial snapshot and live state/token delta updates for a session until ctx ends
// or the live session closes. For an already closed persisted session, sends its snapshot with Closed=true and returns.
func (m *Manager) Watch(ctx context.Context, id auth.Identity, sessionID string, send func(*v1.MorpheusEvent) error) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	m.mu.Unlock()

	if ls != nil {
		if ls.owner != owner {
			return fmt.Errorf("%w %q", ErrNotFound, sessionID)
		}
		w := &sessionWatcher{ch: make(chan *v1.MorpheusEvent, watcherBuffer)}
		ls.mu.Lock()
		if ls.closed {
			ls.mu.Unlock()
			ls = nil
		} else {
			initial := ls.snapshotLocked(true)
			ls.watchers[w] = struct{}{}
			ls.mu.Unlock()
			defer func() {
				ls.mu.Lock()
				delete(ls.watchers, w)
				ls.mu.Unlock()
			}()
			if err := send(&v1.MorpheusEvent{Session: initial}); err != nil {
				return err
			}
			for {
				select {
				case <-ctx.Done():
					return nil
				case ev, ok := <-w.ch:
					if !ok {
						return nil
					}
					if err := send(ev); err != nil {
						return err
					}
					if ev.GetClosed() {
						return nil
					}
				}
			}
		}
	}

	// Not live: return persisted session snapshot as closed.
	s, err := m.Get(ctx, id, sessionID)
	if err != nil {
		return err
	}
	return send(&v1.MorpheusEvent{Session: s, Closed: true})
}

// Approve runs or skips a pending tool call in a Morpheus session, continuing the assistant loop
// once all pending tool calls for the turn are settled.
func (m *Manager) Approve(ctx context.Context, id auth.Identity, req *v1.ApproveMorpheusToolCallRequest) (*v1.MorpheusSession, error) {
	if req == nil || strings.TrimSpace(req.GetSessionId()) == "" || strings.TrimSpace(req.GetToolCallId()) == "" {
		return nil, fmt.Errorf("%w: session_id and tool_call_id are required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	ls, created, err := m.openExistingSession(ctx, id, owner, strings.TrimSpace(req.GetSessionId()))
	if err != nil {
		return nil, err
	}

	callID := strings.TrimSpace(req.GetToolCallId())
	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w %q", ErrNotFound, req.GetSessionId())
	}
	if ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: session is currently running", ErrBusy)
	}
	idx := slices.IndexFunc(ls.pending, func(c *v1.MorpheusPendingCall) bool { return c.GetId() == callID })
	if idx < 0 {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: pending tool call %q not found", ErrInvalid, callID)
	}
	call := proto.Clone(ls.pending[idx]).(*v1.MorpheusPendingCall)
	ls.identity = id
	ls.ownerKey = OwnerKey(id)
	if req.GetPageContext() != "" {
		ls.pageContext = req.GetPageContext()
	}
	ls.err = ""
	ls.updatedAt = now
	ls.lastActivityAt = now

	if !req.GetRun() {
		// Skip settles immediately.
		ls.settleToolLocked(call.GetId(), "skipped", true, 0, now)
		if len(ls.pending) > 0 {
			ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL
			ls.startIdleLocked(m)
			snap := ls.snapshotLocked(true)
			summary := ls.snapshotLocked(false)
			ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
			ls.mu.Unlock()
			_ = m.persist(owner, snap)
			action := v1.EventAction_EVENT_ACTION_UPDATED
			if created {
				action = v1.EventAction_EVENT_ACTION_CREATED
			}
			m.publish(action, summary)
			return snap, nil
		}
		// All pending calls settled — continue LLM answer loop.
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING
		ls.stopIdleLocked()
		runCtx, runCancel := context.WithCancel(m.ctx)
		runDone := make(chan struct{})
		ls.runCancel = runCancel
		ls.runDone = runDone
		snap := ls.snapshotLocked(true)
		summary := ls.snapshotLocked(false)
		ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
		ls.mu.Unlock()
		_ = m.persist(owner, snap)
		action := v1.EventAction_EVENT_ACTION_UPDATED
		if created {
			action = v1.EventAction_EVENT_ACTION_CREATED
		}
		m.publish(action, summary)
		m.wg.Add(1)
		go m.runAnswerWorker(runCtx, runDone, ls)
		return snap, nil
	}

	// Approved to run: execute asynchronously under daemon context.
	ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING
	ls.stopIdleLocked()
	runCtx, runCancel := context.WithCancel(m.ctx)
	runDone := make(chan struct{})
	ls.runCancel = runCancel
	ls.runDone = runDone
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	_ = m.persist(owner, snap)
	action := v1.EventAction_EVENT_ACTION_UPDATED
	if created {
		action = v1.EventAction_EVENT_ACTION_CREATED
	}
	m.publish(action, summary)

	m.wg.Add(1)
	go m.runApprovedCallWorker(runCtx, runDone, ls, call)
	return snap, nil
}

// Stop cancels any in-flight model generation or tool execution without closing the session.
func (m *Manager) Stop(ctx context.Context, id auth.Identity, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	m.mu.Unlock()
	if ls == nil {
		// Verify existence in DB so unknown/other-owner sessions return ErrNotFound.
		_, err := m.Get(ctx, id, sessionID)
		return err
	}
	if ls.owner != owner {
		return fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	ls.mu.Lock()
	cancel := ls.runCancel
	done := ls.runDone
	ls.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// CloseLive evicts a live session from daemon memory while preserving its full history in SQLite.
func (m *Manager) CloseLive(ctx context.Context, id auth.Identity, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	if ls != nil && ls.owner != owner {
		m.mu.Unlock()
		return fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	if ls != nil {
		delete(m.live, sessionID)
	}
	m.mu.Unlock()

	if ls == nil {
		// Idempotent if the session exists in DB as already closed; ErrNotFound otherwise.
		_, err := m.Get(ctx, id, sessionID)
		return err
	}
	m.teardownLiveSession(ctx, ls, true)
	return nil
}

// Retry rewinds the last assistant response (and anything after it) and regenerates from the prior turns.
func (m *Manager) Retry(ctx context.Context, id auth.Identity, req *v1.RetryMorpheusTurnRequest) (*v1.MorpheusSession, error) {
	if req == nil || strings.TrimSpace(req.GetSessionId()) == "" {
		return nil, fmt.Errorf("%w: session_id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	ls, created, err := m.openExistingSession(ctx, id, owner, strings.TrimSpace(req.GetSessionId()))
	if err != nil {
		return nil, err
	}

	now := m.now()
	ls.mu.Lock()
	if ls.closed {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w %q", ErrNotFound, req.GetSessionId())
	}
	if ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: wait for the current response or stop it first", ErrBusy)
	}
	lastAssistant := -1
	for i := len(ls.turns) - 1; i >= 0; i-- {
		if ls.turns[i].GetRole() == "assistant" {
			lastAssistant = i
			break
		}
	}
	if lastAssistant >= 0 {
		ls.turns = ls.turns[:lastAssistant]
	}
	hasUser := false
	for _, t := range ls.turns {
		if t.GetRole() == "user" {
			hasUser = true
			break
		}
	}
	if !hasUser {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: no earlier user turn to retry from", ErrInvalid)
	}
	model := strings.TrimSpace(req.GetModel())
	if model == "" {
		model = ls.model
	}
	if model == "" {
		ls.mu.Unlock()
		return nil, fmt.Errorf("%w: model is required", ErrInvalid)
	}

	ls.identity = id
	ls.ownerKey = OwnerKey(id)
	ls.model = model
	ls.askBeforeChanges = req.GetAskBeforeChanges()
	ls.effort = req.GetEffort()
	ls.thinking = cloneBoolPtr(req.Thinking)
	if req.GetPageContext() != "" {
		ls.pageContext = req.GetPageContext()
	}
	ls.pending = nil
	ls.err = ""
	ls.draftText = ""
	ls.updatedAt = now
	ls.lastActivityAt = now
	ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING
	ls.stopIdleLocked()
	runCtx, runCancel := context.WithCancel(m.ctx)
	runDone := make(chan struct{})
	ls.runCancel = runCancel
	ls.runDone = runDone
	snap := ls.snapshotLocked(true)
	summary := ls.snapshotLocked(false)
	ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
	ls.mu.Unlock()

	_ = m.persist(owner, snap)
	action := v1.EventAction_EVENT_ACTION_UPDATED
	if created {
		action = v1.EventAction_EVENT_ACTION_CREATED
	}
	m.publish(action, summary)

	m.wg.Add(1)
	go m.runAnswerWorker(runCtx, runDone, ls)
	return snap, nil
}

// Rename updates the title of a live or persisted Morpheus session.
func (m *Manager) Rename(ctx context.Context, id auth.Identity, sessionID, title string) (*v1.MorpheusSession, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalid)
	}
	if utf8.RuneCountInString(title) > chats.MaxTitle {
		return nil, fmt.Errorf("%w: title is longer than %d characters", ErrInvalid, chats.MaxTitle)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	m.mu.Unlock()
	if ls != nil {
		if ls.owner != owner {
			return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
		}
		ls.mu.Lock()
		if !ls.closed {
			ls.title = title
			ls.updatedAt = m.now()
			snap := ls.snapshotLocked(true)
			summary := ls.snapshotLocked(false)
			ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
			ls.mu.Unlock()
			if err := m.persist(owner, snap); err != nil {
				return nil, err
			}
			m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
			return snap, nil
		}
		ls.mu.Unlock()
	}
	if m.d.DB == nil {
		return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	s, err := m.d.DB.RenameMorpheusSession(ctx, owner, sessionID, title)
	if db.IsNotFound(err) {
		return nil, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, err
	}
	s.Owner = OwnerKey(id)
	s.IdleTimeoutSeconds = m.idleTimeoutSeconds()
	return s, nil
}

// Delete stops and evicts a live session (if any) and permanently deletes it from SQLite history.
func (m *Manager) Delete(ctx context.Context, id auth.Identity, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: session id is required", ErrInvalid)
	}
	owner := chats.OwnerOf(id)
	m.mu.Lock()
	ls := m.live[sessionID]
	if ls != nil && ls.owner != owner {
		m.mu.Unlock()
		return fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	if ls != nil {
		delete(m.live, sessionID)
	}
	m.mu.Unlock()

	wasLive := ls != nil
	if wasLive {
		m.teardownLiveSession(ctx, ls, false)
	}
	var deleted bool
	if m.d.DB != nil {
		var err error
		deleted, err = m.d.DB.DeleteMorpheusSession(ctx, owner, sessionID)
		if err != nil {
			return err
		}
	}
	if !deleted && !wasLive {
		return fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	return nil
}

// openOrCreateSession returns an existing live/persisted session when sessionID is non-empty,
// or creates and registers a fresh live session when sessionID is empty.
func (m *Manager) openOrCreateSession(ctx context.Context, id auth.Identity, owner db.ChatOwner, sessionID string) (*liveSession, bool, error) {
	if sessionID != "" {
		return m.openExistingSession(ctx, id, owner, sessionID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false, context.Canceled
	}
	now := m.now()
	ls := newLiveSession(newID(), owner, OwnerKey(id), id, m.idleTimeoutSeconds(), now)
	m.live[ls.id] = ls
	return ls, true, nil
}

// openExistingSession returns a live session by ID, reopening it from SQLite if currently closed.
func (m *Manager) openExistingSession(ctx context.Context, id auth.Identity, owner db.ChatOwner, sessionID string) (*liveSession, bool, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false, context.Canceled
	}
	if ls := m.live[sessionID]; ls != nil {
		m.mu.Unlock()
		if ls.owner != owner {
			return nil, false, fmt.Errorf("%w %q", ErrNotFound, sessionID)
		}
		return ls, false, nil
	}
	m.mu.Unlock()

	if m.d.DB == nil {
		return nil, false, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	saved, err := m.d.DB.GetMorpheusSession(ctx, owner, sessionID)
	if db.IsNotFound(err) {
		return nil, false, fmt.Errorf("%w %q", ErrNotFound, sessionID)
	}
	if err != nil {
		return nil, false, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, false, context.Canceled
	}
	if ls := m.live[sessionID]; ls != nil {
		if ls.owner != owner {
			return nil, false, fmt.Errorf("%w %q", ErrNotFound, sessionID)
		}
		return ls, false, nil
	}
	ls := hydrateLiveSession(saved, owner, OwnerKey(id), id, m.idleTimeoutSeconds(), m.now())
	m.live[ls.id] = ls
	return ls, true, nil
}

func (m *Manager) discardUnpersisted(ls *liveSession) {
	m.mu.Lock()
	if cur := m.live[ls.id]; cur == ls {
		delete(m.live, ls.id)
	}
	m.mu.Unlock()
	ls.mu.Lock()
	ls.closed = true
	ls.stopIdleLocked()
	ls.closeWatchersLocked()
	ls.mu.Unlock()
}

func (m *Manager) teardownLiveSession(ctx context.Context, ls *liveSession, persistFinal bool) {
	ls.mu.Lock()
	ls.closed = true
	ls.stopIdleLocked()
	cancel := ls.runCancel
	done := ls.runDone
	ls.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}

	ls.mu.Lock()
	ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED
	ls.draftText = ""
	var persistSnap *v1.MorpheusSession
	if persistFinal {
		persistSnap = ls.snapshotLocked(true)
	}
	closedSummary := ls.snapshotLocked(false)
	ls.closeWatchersLocked()
	mcpClose := ls.mcpClose
	ls.mcpClient, ls.mcpClose = nil, nil
	ls.mu.Unlock()

	if mcpClose != nil {
		_ = mcpClose()
	}
	if persistSnap != nil {
		if err := m.persist(ls.owner, persistSnap); err != nil {
			m.log.Warn("morpheus session persist on close failed", "session", ls.id, "err", err)
		}
	}
	m.publish(v1.EventAction_EVENT_ACTION_DELETED, closedSummary)
}

func (m *Manager) onIdleExpire(sessionID string, gen uint64) {
	m.mu.Lock()
	ls := m.live[sessionID]
	if ls == nil {
		m.mu.Unlock()
		return
	}
	ls.mu.Lock()
	if ls.closed || ls.idleGen != gen || (ls.state != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_IDLE && ls.state != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_WAITING_APPROVAL) {
		ls.mu.Unlock()
		m.mu.Unlock()
		return
	}
	delete(m.live, sessionID)
	ls.closed = true
	ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED
	ls.stopIdleLocked()
	ls.draftText = ""
	persistSnap := ls.snapshotLocked(true)
	closedSummary := ls.snapshotLocked(false)
	ls.closeWatchersLocked()
	mcpClose := ls.mcpClose
	ls.mcpClient, ls.mcpClose = nil, nil
	ls.mu.Unlock()
	m.mu.Unlock()

	if mcpClose != nil {
		_ = mcpClose()
	}
	if err := m.persist(ls.owner, persistSnap); err != nil {
		m.log.Warn("morpheus session persist on idle eviction failed", "session", sessionID, "err", err)
	}
	m.publish(v1.EventAction_EVENT_ACTION_DELETED, closedSummary)
}

func (m *Manager) onTaskEnded(task *v1.Task) {
	clone := proto.Clone(task).(*v1.Task)
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	if _, exists := m.endedTasks[clone.GetId()]; !exists {
		m.endedOrder = append(m.endedOrder, clone.GetId())
		if len(m.endedOrder) > maxEndedTaskCache {
			evict := m.endedOrder[0]
			m.endedOrder = m.endedOrder[1:]
			delete(m.endedTasks, evict)
		}
	}
	m.endedTasks[clone.GetId()] = clone
	sessions := make([]*liveSession, 0, len(m.live))
	for _, ls := range m.live {
		sessions = append(sessions, ls)
	}
	m.mu.Unlock()

	for _, ls := range sessions {
		now := m.now()
		ls.mu.Lock()
		if ls.closed || ls.state == v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING || len(ls.pending) > 0 || !slices.Contains(ls.followingTaskIDs, clone.GetId()) {
			ls.mu.Unlock()
			continue
		}
		ls.followingTaskIDs = removeString(ls.followingTaskIDs, clone.GetId())
		ls.state = v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_RUNNING
		ls.stopIdleLocked()
		ls.err = ""
		ls.updatedAt = now
		ls.lastActivityAt = now
		runCtx, runCancel := context.WithCancel(m.ctx)
		runDone := make(chan struct{})
		ls.runCancel = runCancel
		ls.runDone = runDone
		snap := ls.snapshotLocked(true)
		summary := ls.snapshotLocked(false)
		ls.broadcastLocked(&v1.MorpheusEvent{Session: snap})
		ls.mu.Unlock()

		m.publish(v1.EventAction_EVENT_ACTION_UPDATED, summary)
		m.wg.Add(1)
		go m.runTaskFollowUpWorker(runCtx, runDone, ls, proto.Clone(clone).(*v1.Task))
	}
}

func (m *Manager) lookupEndedTask(id string) *v1.Task {
	if m.d.Tasks != nil {
		if t, _, err := m.d.Tasks.Get(id); err == nil && t != nil && taskEnded(t.GetState()) {
			return t
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.endedTasks[id]; ok && taskEnded(t.GetState()) {
		return proto.Clone(t).(*v1.Task)
	}
	return nil
}

func (m *Manager) persist(owner db.ChatOwner, snap *v1.MorpheusSession) error {
	if m.d.DB == nil || snap == nil {
		return nil
	}
	return m.d.DB.PutMorpheusSession(context.Background(), owner, snap)
}

func (m *Manager) publish(action v1.EventAction, summary *v1.MorpheusSession) {
	if m.d.Events == nil || summary == nil {
		return
	}
	m.d.Events.Publish(v1.EventKind_EVENT_KIND_MORPHEUS_SESSION, action, summary.GetId(), summary)
}

func taskEnded(state v1.TaskState) bool {
	switch state {
	case v1.TaskState_TASK_STATE_SUCCEEDED, v1.TaskState_TASK_STATE_FAILED, v1.TaskState_TASK_STATE_CANCELED:
		return true
	}
	return false
}

func parseListCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: invalid cursor %q", ErrInvalid, cursor)
	}
	return n, nil
}

func filterByQuery(items []*v1.MorpheusSession, query string) []*v1.MorpheusSession {
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return items
	}
	out := make([]*v1.MorpheusSession, 0, len(items))
	for _, s := range items {
		hay := strings.ToLower(s.GetTitle() + "\n" + s.GetModel())
		matched := true
		for _, w := range words {
			if !strings.Contains(hay, w) {
				matched = false
				break
			}
		}
		if matched {
			out = append(out, s)
		}
	}
	return out
}

func sortSessionsNewest(items []*v1.MorpheusSession) {
	sort.SliceStable(items, func(i, j int) bool {
		ti, tj := items[i].GetUpdatedAt().AsTime(), items[j].GetUpdatedAt().AsTime()
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return items[i].GetId() < items[j].GetId()
	})
}

func removeString(list []string, target string) []string {
	out := list[:0]
	for _, s := range list {
		if s != target {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return append([]string(nil), out...)
}

func cloneBoolPtr(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
