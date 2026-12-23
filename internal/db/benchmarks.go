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
	_, err = d.sql.ExecContext(ctx, `INSERT INTO benchmarks
		(id, name, kind, state, task_id, slot_id, instance_id, repo, weight_group, runtime_id, install_id, created_at, finished_at, record)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			kind = excluded.kind,
			state = excluded.state,
			task_id = excluded.task_id,
			slot_id = excluded.slot_id,
			instance_id = excluded.instance_id,
			repo = excluded.repo,
			weight_group = excluded.weight_group,
			runtime_id = excluded.runtime_id,
			install_id = excluded.install_id,
			created_at = excluded.created_at,
			finished_at = excluded.finished_at,
			record = excluded.record`,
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

// PutBenchmarkTelemetry replaces all persisted hardware telemetry samples for benchmarkID.
func (d *DB) PutBenchmarkTelemetry(ctx context.Context, benchmarkID string, samples []*v1.BenchmarkTelemetrySample) error {
	if benchmarkID == "" {
		return errors.New("benchmark telemetry has no benchmark id")
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM benchmark_telemetry WHERE benchmark_id = ?`, benchmarkID); err != nil {
		tx.Rollback()
		return err
	}
	if len(samples) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO benchmark_telemetry (benchmark_id, seq, timestamp_ms, phase, trial_name, payload) VALUES (?, ?, ?, ?, ?, ?)`)
		if err != nil {
			tx.Rollback()
			return err
		}
		for i, s := range samples {
			if s == nil {
				continue
			}
			payload, err := proto.Marshal(s)
			if err != nil {
				stmt.Close()
				tx.Rollback()
				return err
			}
			if _, err := stmt.ExecContext(ctx, benchmarkID, i, s.GetTimestampMs(), telemetryPhaseKey(s.GetPhase()), s.GetTrialName(), payload); err != nil {
				stmt.Close()
				tx.Rollback()
				return err
			}
		}
		if err := stmt.Close(); err != nil {
			tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// ListBenchmarkTelemetry returns persisted hardware telemetry samples for benchmarkID in sequence order.
// When phase is non-zero, only samples matching phase are returned. When deviceID is non-empty, each
// sample's GPU slice is filtered to matching devices.
func (d *DB) ListBenchmarkTelemetry(ctx context.Context, benchmarkID string, phase v1.BenchmarkPhase, deviceID string) ([]*v1.BenchmarkTelemetrySample, error) {
	if benchmarkID == "" {
		return nil, errors.New("benchmark telemetry query has no benchmark id")
	}
	query := `SELECT seq, payload FROM benchmark_telemetry WHERE benchmark_id = ?`
	args := []any{benchmarkID}
	if phase != v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
		query += ` AND phase = ?`
		args = append(args, telemetryPhaseKey(phase))
	}
	query += ` ORDER BY seq ASC`
	items, err := list(ctx, d, query, scanTelemetrySample, args...)
	if err != nil {
		return nil, err
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return items, nil
	}
	filtered := make([]*v1.BenchmarkTelemetrySample, 0, len(items))
	for _, s := range items {
		if len(s.GetGpus()) == 0 {
			if s.GetCpu() != nil {
				filtered = append(filtered, s)
			}
			continue
		}
		var kept []*v1.GpuTelemetrySample
		for _, g := range s.GetGpus() {
			idxStr := strconv.FormatUint(uint64(g.GetDeviceIndex()), 10)
			if g.GetDeviceId() == deviceID || idxStr == deviceID || "gpu"+idxStr == deviceID {
				kept = append(kept, g)
			}
		}
		if len(kept) == 0 && s.GetCpu() == nil {
			continue
		}
		s.Gpus = kept
		filtered = append(filtered, s)
	}
	return filtered, nil
}

func telemetryPhaseKey(p v1.BenchmarkPhase) string {
	if p == v1.BenchmarkPhase_BENCHMARK_PHASE_UNSPECIFIED {
		return ""
	}
	return enumCol(p)
}

func scanTelemetrySample(rows *sql.Rows) (*v1.BenchmarkTelemetrySample, error) {
	var seq int
	var payload []byte
	if err := rows.Scan(&seq, &payload); err != nil {
		return nil, err
	}
	sample := &v1.BenchmarkTelemetrySample{}
	if err := proto.Unmarshal(payload, sample); err != nil {
		return nil, fmt.Errorf("benchmark telemetry sample %d: %w", seq, err)
	}
	return sample, nil
}
