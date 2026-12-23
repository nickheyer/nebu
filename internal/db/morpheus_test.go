package db

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func openMorpheusTestDB(t *testing.T) *DB {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "nebu.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestMorpheusSessionsCRUDAndPersistence(t *testing.T) {
	ctx := context.Background()
	store := openMorpheusTestDB(t)
	alice := ChatOwner{Provider: "local", Subject: "alice"}
	bob := ChatOwner{Provider: "local", Subject: "bob"}

	t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	think := true
	orig := &v1.MorpheusSession{
		Id:               "sess-1",
		Title:            "Debug llama.cpp launch",
		Model:            "qwen3-32b",
		AskBeforeChanges: true,
		Effort:           "high",
		Thinking:         &think,
		FollowingTaskIds: []string{"task-42"},
		PendingCalls: []*v1.MorpheusPendingCall{
			{Id: "call-1", Name: "run_model", Arguments: `{"repo":"org/model"}`, Server: "nebu", Destructive: false},
		},
		Turns: []*v1.ChatTurn{
			{Id: "t1", Role: "user", Text: "Run qwen3", StartedAt: timestamppb.New(t0)},
			{
				Id: "t2", Role: "assistant", Text: "Checking slots.",
				ToolCalls: []*v1.TraceToolCall{{Id: "call-1", Name: "run_model", Arguments: `{"repo":"org/model"}`, Server: "nebu"}},
				StartedAt: timestamppb.New(t0.Add(time.Second)),
			},
			{Id: "t3", Role: "user", Text: "Launch succeeded", TaskState: v1.TaskState_TASK_STATE_SUCCEEDED, StartedAt: timestamppb.New(t0.Add(2 * time.Second))},
		},
		Error:          "transient warning",
		CreatedAt:      timestamppb.New(t0),
		UpdatedAt:      timestamppb.New(t0.Add(2 * time.Second)),
		LastActivityAt: timestamppb.New(t0.Add(2 * time.Second)),
	}
	if err := store.PutMorpheusSession(ctx, alice, orig); err != nil {
		t.Fatalf("PutMorpheusSession: %v", err)
	}

	got, err := store.GetMorpheusSession(ctx, alice, "sess-1")
	if err != nil {
		t.Fatalf("GetMorpheusSession: %v", err)
	}
	if got.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED {
		t.Fatalf("state = %v, want CLOSED", got.GetState())
	}
	if got.GetTitle() != orig.Title || got.GetModel() != orig.Model || got.GetTurnCount() != 3 || len(got.GetTurns()) != 3 {
		t.Fatalf("unexpected header/turns: %+v", got)
	}
	if !got.GetAskBeforeChanges() || got.GetEffort() != "high" || got.Thinking == nil || !*got.Thinking {
		t.Fatalf("settings not preserved: ask=%v effort=%q thinking=%v", got.GetAskBeforeChanges(), got.GetEffort(), got.Thinking)
	}
	if len(got.GetFollowingTaskIds()) != 1 || got.GetFollowingTaskIds()[0] != "task-42" {
		t.Fatalf("following_task_ids = %v", got.GetFollowingTaskIds())
	}
	if len(got.GetPendingCalls()) != 1 || got.GetPendingCount() != 1 || got.GetPendingCalls()[0].GetId() != "call-1" {
		t.Fatalf("pending_calls = %v count=%d", got.GetPendingCalls(), got.GetPendingCount())
	}
	if got.GetTurns()[2].GetTaskState() != v1.TaskState_TASK_STATE_SUCCEEDED {
		t.Fatalf("task_state = %v", got.GetTurns()[2].GetTaskState())
	}

	// Owner isolation on get, put conflict, rename, and delete.
	if _, err := store.GetMorpheusSession(ctx, bob, "sess-1"); !IsNotFound(err) {
		t.Fatalf("bob GetMorpheusSession err = %v, want ErrNotFound", err)
	}
	if err := store.PutMorpheusSession(ctx, bob, orig); err == nil {
		t.Fatal("expected error overwriting alice's session as bob")
	}
	if _, err := store.RenameMorpheusSession(ctx, bob, "sess-1", "hijack"); !IsNotFound(err) {
		t.Fatalf("bob RenameMorpheusSession err = %v, want ErrNotFound", err)
	}
	if deleted, err := store.DeleteMorpheusSession(ctx, bob, "sess-1"); err != nil || deleted {
		t.Fatalf("bob DeleteMorpheusSession = (%v, %v), want (false, nil)", deleted, err)
	}

	// Update preserves created_at and updates turns/title.
	updated := &v1.MorpheusSession{
		Id:        "sess-1",
		Title:     "Updated title",
		Model:     "qwen3-32b",
		Turns:     orig.Turns[:2],
		CreatedAt: timestamppb.New(t0.Add(time.Hour)), // should be ignored on conflict
		UpdatedAt: timestamppb.New(t0.Add(5 * time.Second)),
	}
	if err := store.PutMorpheusSession(ctx, alice, updated); err != nil {
		t.Fatalf("PutMorpheusSession update: %v", err)
	}
	got, err = store.GetMorpheusSession(ctx, alice, "sess-1")
	if err != nil {
		t.Fatalf("GetMorpheusSession after update: %v", err)
	}
	if !got.GetCreatedAt().AsTime().Equal(t0) {
		t.Fatalf("created_at changed to %v, want %v", got.GetCreatedAt().AsTime(), t0)
	}
	if got.GetTitle() != "Updated title" || got.GetTurnCount() != 2 || len(got.GetTurns()) != 2 {
		t.Fatalf("update did not persist: %+v", got)
	}

	// Rename updates title and returns full session.
	renamed, err := store.RenameMorpheusSession(ctx, alice, "sess-1", "Renamed Session")
	if err != nil {
		t.Fatalf("RenameMorpheusSession: %v", err)
	}
	if renamed.GetTitle() != "Renamed Session" || len(renamed.GetTurns()) != 2 {
		t.Fatalf("renamed = %+v", renamed)
	}

	// Delete removes the session.
	deleted, err := store.DeleteMorpheusSession(ctx, alice, "sess-1")
	if err != nil || !deleted {
		t.Fatalf("DeleteMorpheusSession = (%v, %v), want (true, nil)", deleted, err)
	}
	if _, err := store.GetMorpheusSession(ctx, alice, "sess-1"); !IsNotFound(err) {
		t.Fatalf("GetMorpheusSession after delete err = %v, want ErrNotFound", err)
	}
}

func TestMorpheusSessionsListSearchPaginationAndIsolation(t *testing.T) {
	ctx := context.Background()
	store := openMorpheusTestDB(t)
	alice := ChatOwner{Provider: "local", Subject: "alice"}
	bob := ChatOwner{Provider: "local", Subject: "bob"}

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	seed := []struct {
		owner ChatOwner
		id    string
		title string
		model string
		at    time.Time
	}{
		{alice, "a1", "Install vLLM build", "claude-sonnet", base.Add(1 * time.Minute)},
		{alice, "a2", "Benchmark llama.cpp", "qwen3-32b", base.Add(3 * time.Minute)},
		{alice, "a3", "Tune vLLM KV cache", "qwen3-32b", base.Add(2 * time.Minute)},
		{bob, "b1", "Bob vLLM setup", "qwen3-32b", base.Add(4 * time.Minute)},
	}
	for _, s := range seed {
		err := store.PutMorpheusSession(ctx, s.owner, &v1.MorpheusSession{
			Id:        s.id,
			Title:     s.title,
			Model:     s.model,
			Turns:     []*v1.ChatTurn{{Id: "t1", Role: "user", Text: "hello"}},
			CreatedAt: timestamppb.New(s.at),
			UpdatedAt: timestamppb.New(s.at),
		})
		if err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}

	// Ordering: newest updated_at first, turns omitted, state CLOSED, isolated to alice.
	page1, next, err := store.ListMorpheusSessions(ctx, alice, "", "", 2)
	if err != nil {
		t.Fatalf("ListMorpheusSessions page1: %v", err)
	}
	if len(page1) != 2 || page1[0].GetId() != "a2" || page1[1].GetId() != "a3" || next != "2" {
		t.Fatalf("page1 = (%v, next=%q)", page1, next)
	}
	for _, s := range page1 {
		if len(s.GetTurns()) != 0 {
			t.Fatalf("expected turns omitted on list summary, got %d", len(s.GetTurns()))
		}
		if s.GetTurnCount() != 1 || s.GetState() != v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED {
			t.Fatalf("unexpected summary %+v", s)
		}
	}

	page2, next2, err := store.ListMorpheusSessions(ctx, alice, "", next, 2)
	if err != nil {
		t.Fatalf("ListMorpheusSessions page2: %v", err)
	}
	if len(page2) != 1 || page2[0].GetId() != "a1" || next2 != "" {
		t.Fatalf("page2 = (%v, next=%q)", page2, next2)
	}

	// Word matching across title and model (case-insensitive).
	matched, _, err := store.ListMorpheusSessions(ctx, alice, "vllm qwen3", "", 10)
	if err != nil {
		t.Fatalf("ListMorpheusSessions search: %v", err)
	}
	if len(matched) != 1 || matched[0].GetId() != "a3" {
		t.Fatalf("matched = %v, want [a3]", matched)
	}

	// Bob only sees his own session.
	bobList, _, err := store.ListMorpheusSessions(ctx, bob, "", "", 10)
	if err != nil {
		t.Fatalf("ListMorpheusSessions bob: %v", err)
	}
	if len(bobList) != 1 || bobList[0].GetId() != "b1" {
		t.Fatalf("bobList = %v, want [b1]", bobList)
	}

	// Invalid cursor returns ErrInvalidCursor.
	if _, _, err := store.ListMorpheusSessions(ctx, alice, "", "not-a-number", 10); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("invalid cursor err = %v, want ErrInvalidCursor", err)
	}
}
