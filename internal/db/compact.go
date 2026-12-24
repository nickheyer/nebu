package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// Default minimum reclaimable freelist bytes before automatic full VACUUM runs on a NONE-mode DB.
	defaultMinReclaimBytes uint64 = 64 << 20
	// Minimum free filesystem headroom required above 2x live DB size before running a full VACUUM.
	vacuumHeadroomBytes uint64 = 256 << 20
	// Pages reclaimed per PRAGMA incremental_vacuum step so concurrent writes are never starved.
	incrementalVacuumChunk = 2048
	// WAL size above which Reclaim runs a truncating checkpoint even when no freelist pages moved.
	walCheckpointThreshold uint64 = 8 << 20
)

// TableStat summarizes disk usage and row count for one SQLite table or index.
type TableStat struct {
	Name  string `json:"name"`
	Bytes uint64 `json:"bytes"`
	Pages uint64 `json:"pages"`
	Rows  int64  `json:"rows,omitempty"`
}

// BackupFile describes one pre-migration backup copy stored beside the database.
type BackupFile struct {
	Path  string `json:"path"`
	Bytes uint64 `json:"bytes"`
}

// StorageStats reports SQLite file, WAL, freelist, table, and backup storage usage.
type StorageStats struct {
	Path                        string       `json:"path"`
	FileBytes                   uint64       `json:"file_bytes"`
	WALBytes                    uint64       `json:"wal_bytes"`
	SHMBytes                    uint64       `json:"shm_bytes"`
	TotalBytes                  uint64       `json:"total_bytes"`
	PageSize                    uint64       `json:"page_size"`
	PageCount                   uint64       `json:"page_count"`
	FreelistCount               uint64       `json:"freelist_count"`
	LiveBytes                   uint64       `json:"live_bytes"`
	ReclaimableBytes            uint64       `json:"reclaimable_bytes"`
	AutoVacuum                  string       `json:"auto_vacuum"`
	TraceRows                   int64        `json:"trace_rows"`
	TraceBodyRows               int64        `json:"trace_body_rows"`
	TraceBytes                  uint64       `json:"trace_bytes"`
	LegacyUncompressedTraceRows int64        `json:"legacy_uncompressed_trace_rows"`
	TaskLogRows                 int64        `json:"task_log_rows"`
	Backups                     []BackupFile `json:"backups,omitempty"`
	BackupBytes                 uint64       `json:"backup_bytes"`
	Tables                      []TableStat  `json:"tables,omitempty"`
}

// CompactOptions configures how Compact reclaims space and optimizes the SQLite file.
type CompactOptions struct {
	// Full forces a full VACUUM and switches auto_vacuum to INCREMENTAL.
	Full bool
	// EnableIncremental converts an auto_vacuum=none database to INCREMENTAL via a one-time VACUUM.
	EnableIncremental bool
	// CompressTraces gzip-compresses legacy uncompressed trace payloads in place before compacting.
	CompressTraces bool
	// PruneBackups deletes pre-migration backup files beside the database.
	PruneBackups bool
	// MinReclaimBytes sets the freelist threshold for automatic VACUUM on auto_vacuum=none databases.
	MinReclaimBytes uint64
}

// CompactResult summarizes space reclaimed and work performed by Compact.
type CompactResult struct {
	BeforeBytes         uint64 `json:"before_bytes"`
	AfterBytes          uint64 `json:"after_bytes"`
	WALBeforeBytes      uint64 `json:"wal_before_bytes"`
	WALAfterBytes       uint64 `json:"wal_after_bytes"`
	FreedBytes          uint64 `json:"freed_bytes"`
	CompressedRows      int64  `json:"compressed_rows"`
	ReclaimedPages      uint64 `json:"reclaimed_pages"`
	Vacuumed            bool   `json:"vacuumed"`
	IncrementalEnabled  bool   `json:"incremental_enabled"`
	RemovedBackups      int    `json:"removed_backups"`
	FreedBackupBytes    uint64 `json:"freed_backup_bytes"`
	SkippedVacuumReason string `json:"skipped_vacuum_reason,omitempty"`
}

// InspectFile opens a SQLite file read-only without running migrations and returns its StorageStats.
func InspectFile(ctx context.Context, path string) (*StorageStats, error) {
	if path == "" {
		return nil, errors.New("database path is required")
	}
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
	sqldb, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	defer sqldb.Close()
	sqldb.SetMaxOpenConns(1)
	d := &DB{sql: sqldb, reads: sqldb, path: path}
	return d.Stats(ctx)
}

// Stats returns storage, freelist, auto-vacuum, backup, and per-table size statistics.
func (d *DB) Stats(ctx context.Context) (*StorageStats, error) {
	st := &StorageStats{Path: d.path}
	if d.path != "" && d.path != ":memory:" {
		st.FileBytes = fileSize(d.path)
		st.WALBytes = fileSize(d.path + "-wal")
		st.SHMBytes = fileSize(d.path + "-shm")
		st.TotalBytes = st.FileBytes + st.WALBytes + st.SHMBytes
		st.Backups, st.BackupBytes = findBackups(d.path)
	}
	var pageSize, pageCount, freelistCount, autoVac int64
	if err := d.reads.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return nil, fmt.Errorf("pragma page_size: %w", err)
	}
	if err := d.reads.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount); err != nil {
		return nil, fmt.Errorf("pragma page_count: %w", err)
	}
	if err := d.reads.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelistCount); err != nil {
		return nil, fmt.Errorf("pragma freelist_count: %w", err)
	}
	if err := d.reads.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&autoVac); err != nil {
		return nil, fmt.Errorf("pragma auto_vacuum: %w", err)
	}
	st.PageSize = uint64(max(pageSize, 0))
	st.PageCount = uint64(max(pageCount, 0))
	st.FreelistCount = uint64(max(freelistCount, 0))
	st.ReclaimableBytes = st.FreelistCount * st.PageSize
	if st.PageCount >= st.FreelistCount {
		st.LiveBytes = (st.PageCount - st.FreelistCount) * st.PageSize
	}
	st.AutoVacuum = autoVacuumName(autoVac)

	// Trace and task_logs diagnostics (tolerate older schemas lacking either table).
	var traceBytes int64
	_ = d.reads.QueryRowContext(ctx, `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN length(request) > 0 OR length(upstream_request) > 0 OR length(response) > 0 OR length(reasoning) > 0 THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(length(record) + length(request) + length(upstream_request) + length(response) + length(reasoning)), 0),
		COALESCE(SUM(CASE WHEN (typeof(request) = 'text' AND length(request) >= 512)
			OR (typeof(upstream_request) = 'text' AND length(upstream_request) >= 512)
			OR (typeof(response) = 'text' AND length(response) >= 512)
			OR (typeof(reasoning) = 'text' AND length(reasoning) >= 512) THEN 1 ELSE 0 END), 0)
		FROM traces`).Scan(&st.TraceRows, &st.TraceBodyRows, &traceBytes, &st.LegacyUncompressedTraceRows)
	st.TraceBytes = uint64(max(traceBytes, 0))
	_ = d.reads.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_logs`).Scan(&st.TaskLogRows)

	st.Tables = d.tableStats(ctx)
	return st, nil
}

// Reclaim incrementally returns freelist pages to the OS when auto_vacuum is INCREMENTAL
// and truncates the WAL file when needed. When maxPages <= 0, all freelist pages are reclaimed.
func (d *DB) Reclaim(ctx context.Context, maxPages int) (uint64, error) {
	var autoVac, freelist int64
	if err := d.sql.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&autoVac); err != nil {
		return 0, fmt.Errorf("pragma auto_vacuum: %w", err)
	}
	if err := d.sql.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelist); err != nil {
		return 0, fmt.Errorf("pragma freelist_count: %w", err)
	}
	var reclaimed uint64
	if autoVac == 2 && freelist > 0 {
		remaining := int(freelist)
		if maxPages > 0 && maxPages < remaining {
			remaining = maxPages
		}
		for remaining > 0 {
			if err := ctx.Err(); err != nil {
				return reclaimed, err
			}
			chunk := min(remaining, incrementalVacuumChunk)
			var beforeFree, afterFree int64
			_ = d.sql.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&beforeFree)
			if _, err := d.sql.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, chunk)); err != nil {
				return reclaimed, fmt.Errorf("incremental_vacuum: %w", err)
			}
			_ = d.sql.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&afterFree)
			moved := beforeFree - afterFree
			if moved <= 0 {
				break
			}
			reclaimed += uint64(moved)
			remaining -= int(moved)
			if remaining > 0 {
				select {
				case <-ctx.Done():
					return reclaimed, ctx.Err()
				case <-time.After(5 * time.Millisecond):
				}
			}
		}
	}
	if reclaimed > 0 || (d.path != "" && d.path != ":memory:" && fileSize(d.path+"-wal") >= walCheckpointThreshold) {
		if err := d.CheckpointTruncate(ctx); err != nil {
			return reclaimed, err
		}
	}
	return reclaimed, nil
}

// CheckpointTruncate flushes committed WAL frames into the main database file and truncates the WAL.
func (d *DB) CheckpointTruncate(ctx context.Context) error {
	var busy, logFrames, checkpointed int
	if err := d.sql.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("wal_checkpoint: %w", err)
	}
	return nil
}

// Compact reclaims unused SQLite space, optionally compresses legacy trace rows, enables
// incremental auto-vacuum via a guarded one-time VACUUM when needed, and truncates the WAL.
func (d *DB) Compact(ctx context.Context, opts CompactOptions) (*CompactResult, error) {
	before, err := d.Stats(ctx)
	if err != nil {
		return nil, err
	}
	res := &CompactResult{
		BeforeBytes:    before.FileBytes,
		WALBeforeBytes: before.WALBytes,
	}
	if opts.CompressTraces {
		n, err := d.CompressLegacyTraces(ctx, 200)
		if err != nil {
			return nil, fmt.Errorf("compress legacy traces: %w", err)
		}
		res.CompressedRows = n
	}
	if opts.PruneBackups && d.path != "" && d.path != ":memory:" {
		backups, _ := findBackups(d.path)
		for _, b := range backups {
			if err := os.Remove(b.Path); err == nil {
				res.RemovedBackups++
				res.FreedBackupBytes += b.Bytes
			}
		}
	}
	_ = d.CheckpointTruncate(ctx)

	mid, err := d.Stats(ctx)
	if err != nil {
		return nil, err
	}
	minReclaim := opts.MinReclaimBytes
	if minReclaim == 0 {
		minReclaim = defaultMinReclaimBytes
	}
	needVacuum := opts.Full ||
		(opts.EnableIncremental && mid.AutoVacuum != "incremental") ||
		(mid.AutoVacuum == "none" && mid.ReclaimableBytes >= minReclaim)

	if needVacuum {
		if reason := d.checkVacuumDiskSpace(mid.LiveBytes); reason != "" {
			if opts.Full {
				return nil, errors.New(reason)
			}
			res.SkippedVacuumReason = reason
			needVacuum = false
		}
	}

	if needVacuum {
		switched := mid.AutoVacuum != "incremental"
		if err := d.vacuumIncremental(ctx, switched); err != nil {
			return nil, err
		}
		res.Vacuumed = true
		res.IncrementalEnabled = switched
		_ = d.CheckpointTruncate(ctx)
	} else {
		pages, err := d.Reclaim(ctx, 0)
		if err != nil {
			return nil, err
		}
		res.ReclaimedPages = pages
		_ = d.CheckpointTruncate(ctx)
	}

	after, err := d.Stats(ctx)
	if err != nil {
		return nil, err
	}
	res.AfterBytes = after.FileBytes
	res.WALAfterBytes = after.WALBytes
	beforeTotal := res.BeforeBytes + res.WALBeforeBytes
	afterTotal := res.AfterBytes + res.WALAfterBytes
	if beforeTotal > afterTotal {
		res.FreedBytes = beforeTotal - afterTotal
	}
	return res, nil
}

func (d *DB) vacuumIncremental(ctx context.Context, enableIncremental bool) error {
	conn, err := d.sql.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if enableIncremental {
		if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
			return fmt.Errorf("enable incremental auto_vacuum: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	return nil
}

func (d *DB) checkVacuumDiskSpace(liveBytes uint64) string {
	if d.path == "" || d.path == ":memory:" {
		return ""
	}
	avail, err := freeDiskBytes(filepath.Dir(d.path))
	if err != nil || avail == 0 {
		return ""
	}
	need := liveBytes*2 + vacuumHeadroomBytes
	if avail < need {
		return fmt.Sprintf("insufficient free disk space for VACUUM (%d MiB free, need at least %d MiB)", avail>>20, need>>20)
	}
	return ""
}

func (d *DB) tableStats(ctx context.Context) []TableStat {
	rows, err := d.reads.QueryContext(ctx, `SELECT name, SUM(pgsize) AS bytes, COUNT(*) AS pages FROM dbstat GROUP BY name ORDER BY bytes DESC LIMIT 20`)
	if err == nil {
		defer rows.Close()
		var out []TableStat
		for rows.Next() {
			var t TableStat
			var b, p int64
			if err := rows.Scan(&t.Name, &b, &p); err == nil {
				t.Bytes = uint64(max(b, 0))
				t.Pages = uint64(max(p, 0))
				out = append(out, t)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	// Fallback when dbstat virtual table is unavailable: report row counts for user tables.
	trows, err := d.reads.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil
	}
	defer trows.Close()
	var names []string
	for trows.Next() {
		var name string
		if err := trows.Scan(&name); err == nil {
			names = append(names, name)
		}
	}
	var out []TableStat
	for _, name := range names {
		var count int64
		quoted := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		if err := d.reads.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoted).Scan(&count); err == nil && count > 0 {
			out = append(out, TableStat{Name: name, Rows: count})
		}
	}
	slices.SortFunc(out, func(a, b TableStat) int {
		if a.Rows != b.Rows {
			if a.Rows > b.Rows {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func autoVacuumName(v int64) string {
	switch v {
	case 1:
		return "full"
	case 2:
		return "incremental"
	default:
		return "none"
	}
}

func fileSize(path string) uint64 {
	info, err := os.Stat(path)
	if err != nil || errors.Is(err, fs.ErrNotExist) {
		return 0
	}
	if info.Size() < 0 {
		return 0
	}
	return uint64(info.Size())
}

func findBackups(path string) ([]BackupFile, uint64) {
	if path == "" || path == ":memory:" {
		return nil, 0
	}
	matches, _ := filepath.Glob(path + ".pre-*")
	slices.Sort(matches)
	var out []BackupFile
	var total uint64
	for _, p := range matches {
		sz := fileSize(p)
		out = append(out, BackupFile{Path: p, Bytes: sz})
		total += sz
	}
	return out, total
}
