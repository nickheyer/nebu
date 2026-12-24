package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/estimate"
)

func dbCommands() command {
	return command{
		name:    "db",
		summary: "inspect and compact the SQLite state database",
		run:     runDBStats,
		local:   true,
		sub: []command{
			{name: "stats", summary: "show SQLite file, WAL, freelist, backup, and per-table sizes", run: runDBStats, local: true},
			{name: "compact", summary: "prune old traces/logs, compress legacy traces, enable incremental auto_vacuum, and reclaim disk space", run: runDBCompact, local: true},
		},
	}
}

func runDBStats(ctx context.Context, e *env, args []string) error {
	fs := e.flags("db stats")
	file := fs.String("file", "", "SQLite database path (defaults to <data_dir>/nebu.db)")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("usage: nebu db stats [--file PATH]")
	}
	path := strings.TrimSpace(*file)
	if path == "" {
		path = filepath.Join(e.cfg.GetDataDir(), "nebu.db")
	}
	st, err := db.InspectFile(ctx, path)
	if err != nil {
		return err
	}
	if e.json {
		enc := json.NewEncoder(e.out)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	fmt.Fprintf(e.out, "database:    %s\n", st.Path)
	fmt.Fprintf(e.out, "file:        %s (WAL %s, SHM %s, total %s)\n",
		estimate.Human(st.FileBytes), estimate.Human(st.WALBytes), estimate.Human(st.SHMBytes), estimate.Human(st.TotalBytes))
	fmt.Fprintf(e.out, "pages:       %d live (%s), %d free (%s reclaimable), page size %d B\n",
		st.PageCount-st.FreelistCount, estimate.Human(st.LiveBytes), st.FreelistCount, estimate.Human(st.ReclaimableBytes), st.PageSize)
	fmt.Fprintf(e.out, "auto_vacuum: %s\n", st.AutoVacuum)
	fmt.Fprintf(e.out, "traces:      %d rows (%d with bodies, %s stored, %d legacy uncompressed)\n",
		st.TraceRows, st.TraceBodyRows, estimate.Human(st.TraceBytes), st.LegacyUncompressedTraceRows)
	fmt.Fprintf(e.out, "task_logs:   %d rows\n", st.TaskLogRows)
	if len(st.Backups) > 0 {
		fmt.Fprintf(e.out, "backups:     %d files holding %s\n", len(st.Backups), estimate.Human(st.BackupBytes))
		for _, b := range st.Backups {
			fmt.Fprintf(e.out, "  - %s (%s)\n", b.Path, estimate.Human(b.Bytes))
		}
	}
	if len(st.Tables) > 0 {
		fmt.Fprintln(e.out)
		rows := make([][]string, 0, len(st.Tables))
		for _, t := range st.Tables {
			sz := "-"
			if t.Bytes > 0 {
				sz = estimate.Human(t.Bytes)
			}
			pages := "-"
			if t.Pages > 0 {
				pages = strconv.FormatUint(t.Pages, 10)
			} else if t.Rows > 0 {
				pages = strconv.FormatInt(t.Rows, 10) + " rows"
			}
			rows = append(rows, []string{t.Name, sz, pages})
		}
		table(e.out, []string{"OBJECT", "SIZE", "PAGES"}, rows)
	}
	return nil
}

type dbCompactOutput struct {
	Path            string            `json:"path"`
	PrunedTraces    int64             `json:"pruned_traces"`
	StrippedBodies  int64             `json:"stripped_bodies"`
	BudgetStripped  int64             `json:"budget_stripped"`
	BudgetDeleted   int64             `json:"budget_deleted"`
	TrimmedTaskLogs int64             `json:"trimmed_task_logs"`
	Compact         *db.CompactResult `json:"compact"`
}

func runDBCompact(ctx context.Context, e *env, args []string) error {
	fs := e.flags("db compact")
	file := fs.String("file", "", "SQLite database path (defaults to <data_dir>/nebu.db)")
	full := fs.Bool("full", false, "force a full VACUUM even when incremental auto_vacuum is already enabled")
	compress := fs.Bool("compress", true, "gzip-compress legacy uncompressed trace payloads in place")
	pruneTraces := fs.String("prune-traces", "", "remove traces older than this duration (defaults to config gateway.trace_retention)")
	pruneBodies := fs.String("prune-bodies", "", "strip trace bodies older than this duration, or 0s to strip all bodies (defaults to config gateway.trace_body_retention)")
	maxTraceBytes := fs.Uint64("max-trace-bytes", 0, "override trace byte budget (0 uses config gateway.trace_max_bytes)")
	noPrune := fs.Bool("no-prune", false, "skip trace and task_log pruning; only compress and compact")
	pruneBackups := fs.Bool("prune-backups", false, "delete pre-migrate backup files beside the database")
	pos, err := splitFlags(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("usage: nebu db compact [flags]")
	}
	path := strings.TrimSpace(*file)
	if path == "" {
		path = filepath.Join(e.cfg.GetDataDir(), "nebu.db")
	}

	store, err := db.OpenRaw(path)
	if err != nil {
		return err
	}
	defer store.Close()

	out := dbCompactOutput{Path: path}
	now := time.Now()
	gw := e.cfg.GetGateway()

	if !*noPrune {
		retStr := strings.TrimSpace(*pruneTraces)
		if retStr == "" {
			retStr = strings.TrimSpace(gw.GetTraceRetention())
		}
		if retStr != "" {
			ret, err := time.ParseDuration(retStr)
			if err != nil || ret <= 0 {
				return fmt.Errorf("--prune-traces %q must be a positive duration", retStr)
			}
			if out.PrunedTraces, err = store.PruneTraces(ctx, now.Add(-ret)); err != nil {
				return fmt.Errorf("prune traces: %w", err)
			}
		}

		bodyStr := strings.TrimSpace(*pruneBodies)
		if bodyStr == "" {
			bodyStr = strings.TrimSpace(gw.GetTraceBodyRetention())
		}
		if bodyStr != "" {
			bodyRet, err := time.ParseDuration(bodyStr)
			if err != nil || bodyRet < 0 {
				return fmt.Errorf("--prune-bodies %q must be a non-negative duration (e.g. 24h or 0s)", bodyStr)
			}
			cutoff := now.Add(-bodyRet)
			if bodyRet == 0 {
				cutoff = now.Add(time.Hour)
			}
			if out.StrippedBodies, err = store.PruneTraceBodies(ctx, cutoff); err != nil {
				return fmt.Errorf("prune trace bodies: %w", err)
			}
		}

		budget := *maxTraceBytes
		if budget == 0 {
			budget = gw.GetTraceMaxBytes()
		}
		if budget > 0 {
			if out.BudgetStripped, out.BudgetDeleted, err = store.EnforceTraceBudget(ctx, budget); err != nil {
				return fmt.Errorf("enforce trace budget: %w", err)
			}
		}

		if out.TrimmedTaskLogs, err = store.PruneTaskLogs(ctx, 4000); err != nil {
			return fmt.Errorf("prune task logs: %w", err)
		}
	}

	res, err := store.Compact(ctx, db.CompactOptions{
		Full:              *full,
		EnableIncremental: true,
		CompressTraces:    *compress,
		PruneBackups:      *pruneBackups,
	})
	if err != nil {
		return err
	}
	out.Compact = res

	if e.json {
		enc := json.NewEncoder(e.out)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	fmt.Fprintf(e.out, "database: %s\n", out.Path)
	if out.PrunedTraces > 0 {
		fmt.Fprintf(e.out, "pruned expired traces: %d\n", out.PrunedTraces)
	}
	if out.StrippedBodies > 0 {
		fmt.Fprintf(e.out, "stripped aged trace bodies: %d\n", out.StrippedBodies)
	}
	if out.BudgetStripped > 0 || out.BudgetDeleted > 0 {
		fmt.Fprintf(e.out, "trace budget enforced: %d bodies stripped, %d traces deleted\n", out.BudgetStripped, out.BudgetDeleted)
	}
	if out.TrimmedTaskLogs > 0 {
		fmt.Fprintf(e.out, "trimmed task log lines: %d\n", out.TrimmedTaskLogs)
	}
	if res.CompressedRows > 0 {
		fmt.Fprintf(e.out, "compressed legacy traces: %d\n", res.CompressedRows)
	}
	if res.IncrementalEnabled {
		fmt.Fprintln(e.out, "enabled SQLite auto_vacuum = INCREMENTAL")
	}
	if res.SkippedVacuumReason != "" {
		fmt.Fprintf(e.out, "warning: skipped VACUUM (%s)\n", res.SkippedVacuumReason)
	}
	if res.RemovedBackups > 0 {
		fmt.Fprintf(e.out, "removed backups: %d (%s freed)\n", res.RemovedBackups, estimate.Human(res.FreedBackupBytes))
	}
	fmt.Fprintf(e.out, "size: %s -> %s (WAL %s -> %s, freed %s)\n",
		estimate.Human(res.BeforeBytes), estimate.Human(res.AfterBytes),
		estimate.Human(res.WALBeforeBytes), estimate.Human(res.WALAfterBytes),
		estimate.Human(res.FreedBytes))
	return nil
}
