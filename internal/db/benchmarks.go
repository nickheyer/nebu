package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "github.com/nickheyer/nebu/pkg/proto/nebu/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// BenchmarkQuery filters listed benchmark runs.
type BenchmarkQuery struct {
	SlotID    string
	InstallID string
	Kind      v1.BenchmarkKind
	Query     string
	Limit     int
	Offset    int
}

// PutBenchmark inserts or replaces a persisted benchmark run.
func (d *DB) PutBenchmark(ctx context.Context, run *v1.BenchmarkRun) error {
	if run.GetId() == "" {
		return errors.New("benchmark has no id")
	}
	created := time.Now().UTC()
	if run.GetCreatedAt() != nil {
		if err := run.GetCreatedAt().CheckValid(); err != nil {
			return fmt.Errorf("benchmark %s created_at: %w", run.GetId(), err)
		}
		created = run.GetCreatedAt().AsTime().UTC()
	}
	var finished any
	if run.GetFinishedAt() != nil {
		if err := run.GetFinishedAt().CheckValid(); err != nil {
			return fmt.Errorf("benchmark %s finished_at: %w", run.GetId(), err)
		}
		finished = traceTime(run.GetFinishedAt().AsTime())
	}
	record, err := proto.Marshal(run)
	if err != nil {
		return err
	}
	_, err = d.sql.ExecContext(ctx, `INSERT OR REPLACE INTO benchmarks
		(id, name, kind, state, task_id, slot_id, instance_id, repo, weight_group, runtime_id, install_id, created_at, finished_at, record)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.GetId(), run.GetName(), int32(run.GetKind()), int32(run.GetState()),
		run.GetTaskId(), run.GetSlotId(), run.GetInstanceId(),
		run.GetRepo(), run.GetGroup(), run.GetRuntimeId(), run.GetInstallId(),
		traceTime(created), finished, record)
	return err
}

// GetBenchmark returns one benchmark run by ID, or ErrNotFound when absent.
func (d *DB) GetBenchmark(ctx context.Context, id string) (*v1.BenchmarkRun, error) {
	items, err := list(ctx, d, `SELECT id, record FROM benchmarks WHERE id = ?`, scanBenchmark, id)
	return one(items, err, "benchmark", id)
}

// ListBenchmarks returns matching benchmark runs newest first.
func (d *DB) ListBenchmarks(ctx context.Context, q BenchmarkQuery) ([]*v1.BenchmarkRun, error) {
	if q.Limit < 0 {
		return nil, fmt.Errorf("benchmark limit %d is negative", q.Limit)
	}
	var where []string
	var args []any
	if q.SlotID != "" {
		where, args = append(where, `slot_id = ?`), append(args, q.SlotID)
	}
	if q.InstallID != "" {
		where, args = append(where, `install_id = ?`), append(args, q.InstallID)
	}
	if q.Kind != v1.BenchmarkKind_BENCHMARK_KIND_UNSPECIFIED {
		where, args = append(where, `kind = ?`), append(args, int32(q.Kind))
	}
	for _, word := range strings.Fields(strings.ToLower(q.Query)) {
		like := "%" + word + "%"
		where = append(where, `(lower(id) LIKE ? OR lower(name) LIKE ? OR lower(repo) LIKE ? OR lower(weight_group) LIKE ? OR lower(runtime_id) LIKE ? OR lower(install_id) LIKE ? OR lower(slot_id) LIKE ?)`)
		args = append(args, like, like, like, like, like, like, like)
	}
	query := `SELECT id, record FROM benchmarks`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY created_at DESC, id DESC`
	switch {
	case q.Limit > 0:
		query, args = query+` LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset)
	case q.Offset > 0:
		query, args = query+` LIMIT -1 OFFSET ?`, append(args, q.Offset)
	}
	return list(ctx, d, query, scanBenchmark, args...)
}

// DeleteBenchmark removes one benchmark run and reports whether it existed.
func (d *DB) DeleteBenchmark(ctx context.Context, id string) (bool, error) {
	res, err := d.sql.ExecContext(ctx, `DELETE FROM benchmarks WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// FailUnfinishedBenchmarks marks benchmark runs left running by a previous daemon as failed.
func (d *DB) FailUnfinishedBenchmarks(ctx context.Context) (int64, error) {
	running, err := list(ctx, d, `SELECT id, record FROM benchmarks WHERE state = ?`, scanBenchmark, int32(v1.BenchmarkState_BENCHMARK_STATE_RUNNING))
	if err != nil {
		return 0, err
	}
	now := timestamppb.Now()
	var updated int64
	for _, run := range running {
		run.State = v1.BenchmarkState_BENCHMARK_STATE_FAILED
		if run.Error == "" {
			run.Error = "daemon restarted while benchmark was running"
		}
		run.FinishedAt = now
		if err := d.PutBenchmark(ctx, run); err != nil {
			return updated, err
		}
		updated++
	}
	return updated, nil
}

func scanBenchmark(rows *sql.Rows) (*v1.BenchmarkRun, error) {
	var id string
	var record []byte
	if err := rows.Scan(&id, &record); err != nil {
		return nil, err
	}
	run := &v1.BenchmarkRun{}
	if err := proto.Unmarshal(record, run); err != nil {
		return nil, fmt.Errorf("benchmark %s record: %w", id, err)
	}
	return run, nil
}
