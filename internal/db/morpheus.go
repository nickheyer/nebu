package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	v1 "github.com/lotekrelay/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Returned when a list cursor is not a valid offset produced by a previous page.
var ErrInvalidCursor = errors.New("invalid cursor")

const morpheusSessionColumns = `id, title, model, turn_count, created_at, updated_at`

// Inserts or replaces one of the owner's Morpheus sessions, keeping its creation time on update
// and preserving turns, pending calls, followed task IDs, and session settings in the JSON body.
func (d *DB) PutMorpheusSession(ctx context.Context, owner ChatOwner, s *v1.MorpheusSession) error {
	if s == nil {
		return errors.New("morpheus session is required")
	}
	body, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&v1.MorpheusSession{
		Turns:            s.GetTurns(),
		PendingCalls:     s.GetPendingCalls(),
		FollowingTaskIds: s.GetFollowingTaskIds(),
		AskBeforeChanges: s.GetAskBeforeChanges(),
		Effort:           s.GetEffort(),
		Thinking:         s.Thinking,
		Error:            s.GetError(),
		LastActivityAt:   s.GetLastActivityAt(),
	})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	createdAt := now
	if ts := s.GetCreatedAt(); ts != nil {
		createdAt = ts.AsTime()
	}
	updatedAt := now
	if ts := s.GetUpdatedAt(); ts != nil {
		updatedAt = ts.AsTime()
	}
	turnCount := len(s.GetTurns())
	if turnCount == 0 && s.GetTurnCount() > 0 {
		turnCount = int(s.GetTurnCount())
	}
	res, err := d.sql.ExecContext(ctx, `INSERT INTO morpheus_sessions (id, provider, subject, title, model, turn_count, body, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET title = excluded.title, model = excluded.model, turn_count = excluded.turn_count, body = excluded.body, updated_at = excluded.updated_at
		WHERE morpheus_sessions.provider = excluded.provider AND morpheus_sessions.subject = excluded.subject`,
		s.GetId(), owner.Provider, owner.Subject, s.GetTitle(), s.GetModel(), turnCount, string(body), stamp(createdAt), stamp(updatedAt))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("morpheus session %q belongs to another account", s.GetId())
	}
	return nil
}

// Lists the owner's Morpheus sessions without turns, most recently updated first, word-matching title and model
// and returning an offset cursor when more rows follow.
func (d *DB) ListMorpheusSessions(ctx context.Context, owner ChatOwner, query, cursor string, limit int) ([]*v1.MorpheusSession, string, error) {
	start, err := parseCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	rows, err := list(ctx, d, `SELECT `+morpheusSessionColumns+` FROM morpheus_sessions WHERE provider = ? AND subject = ? ORDER BY updated_at DESC, id`, scanMorpheusSession, owner.Provider, owner.Subject)
	if err != nil {
		return nil, "", err
	}
	filtered := filterMorpheusSessions(rows, query)
	if start >= len(filtered) {
		return []*v1.MorpheusSession{}, "", nil
	}
	end := len(filtered)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	next := ""
	if end < len(filtered) {
		next = strconv.Itoa(end)
	}
	return filtered[start:end], next, nil
}

func scanMorpheusSession(rows *sql.Rows) (*v1.MorpheusSession, error) {
	s := &v1.MorpheusSession{State: v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED}
	return s, rows.Scan(&s.Id, &s.Title, &s.Model, &s.TurnCount, at{&s.CreatedAt}, at{&s.UpdatedAt})
}

func filterMorpheusSessions(items []*v1.MorpheusSession, query string) []*v1.MorpheusSession {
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

func parseCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidCursor, cursor)
	}
	return n, nil
}

// Fetches one of the owner's Morpheus sessions with its turns, pending calls, followed task IDs, and settings.
// Returns ErrNotFound when missing or owned by another account.
func (d *DB) GetMorpheusSession(ctx context.Context, owner ChatOwner, id string) (*v1.MorpheusSession, error) {
	rows, err := list(ctx, d, `SELECT `+morpheusSessionColumns+`, body FROM morpheus_sessions WHERE id = ? AND provider = ? AND subject = ?`, func(rows *sql.Rows) (*v1.MorpheusSession, error) {
		s := &v1.MorpheusSession{State: v1.MorpheusSessionState_MORPHEUS_SESSION_STATE_CLOSED}
		var body string
		if err := rows.Scan(&s.Id, &s.Title, &s.Model, &s.TurnCount, at{&s.CreatedAt}, at{&s.UpdatedAt}, &body); err != nil {
			return nil, err
		}
		if strings.TrimSpace(body) != "" {
			saved := &v1.MorpheusSession{}
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(body), saved); err != nil {
				return nil, err
			}
			s.Turns = saved.GetTurns()
			if len(s.Turns) > 0 {
				s.TurnCount = uint32(len(s.Turns))
			}
			s.PendingCalls = saved.GetPendingCalls()
			s.PendingCount = uint32(len(s.PendingCalls))
			s.FollowingTaskIds = saved.GetFollowingTaskIds()
			s.AskBeforeChanges = saved.GetAskBeforeChanges()
			s.Effort = saved.GetEffort()
			s.Thinking = saved.Thinking
			s.Error = saved.GetError()
			s.LastActivityAt = saved.GetLastActivityAt()
		}
		return s, nil
	}, id, owner.Provider, owner.Subject)
	return one(rows, err, "morpheus session", id)
}

// Retitles one of the owner's Morpheus sessions and returns the updated record.
func (d *DB) RenameMorpheusSession(ctx context.Context, owner ChatOwner, id, title string) (*v1.MorpheusSession, error) {
	updated := stamp(time.Now().UTC())
	res, err := d.sql.ExecContext(ctx, `UPDATE morpheus_sessions SET title = ?, updated_at = ? WHERE id = ? AND provider = ? AND subject = ?`, title, updated, id, owner.Provider, owner.Subject)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, fmt.Errorf("%w: morpheus session %q", ErrNotFound, id)
	}
	s, err := d.GetMorpheusSession(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	if s.UpdatedAt == nil {
		s.UpdatedAt = timestamppb.Now()
	}
	return s, nil
}

// Removes one of the owner's Morpheus sessions, reporting whether a row was deleted.
func (d *DB) DeleteMorpheusSession(ctx context.Context, owner ChatOwner, id string) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM morpheus_sessions WHERE id = ? AND provider = ? AND subject = ?`, id, owner.Provider, owner.Subject)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
