package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/nebu/internal/db"
	"github.com/lotekrelay/nebu/pkg/estimate"
)

const (
	dbMaintenanceEvery          = 6 * time.Hour
	autoVacuumUpgradeMinFile    = 256 << 20
	autoVacuumUpgradeMinReclaim = 64 << 20
)

// maintainDB runs startup and periodic SQLite hygiene: enforces trace storage policies,
// upgrades large legacy auto_vacuum=none databases to INCREMENTAL with a guarded one-time VACUUM,
// and incrementally reclaims freelist pages and WAL space over time.
func (d *Daemon) maintainDB(ctx context.Context) {
	if d.DB == nil {
		return
	}
	d.runStartupDBMaintenance(ctx)
	tick := time.NewTicker(dbMaintenanceEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if pages, err := d.DB.Reclaim(ctx, 0); err != nil && ctx.Err() == nil {
				d.Log.Warn("periodic database space reclaim failed", "err", err)
			} else if pages > 0 {
				d.Log.Info("reclaimed unused database pages", "pages", pages)
			}
		}
	}
}

func (d *Daemon) runStartupDBMaintenance(ctx context.Context) {
	gw := d.Config.GetGateway()
	now := time.Now()
	if ret, err := time.ParseDuration(gw.GetTraceRetention()); err == nil && ret > 0 {
		if n, err := d.DB.PruneTraces(ctx, now.Add(-ret)); err != nil && ctx.Err() == nil {
			d.Log.Warn("startup trace retention prune failed", "err", err)
		} else if n > 0 {
			d.Log.Info("pruned expired traces on startup", "count", n)
		}
		if rawBody := strings.TrimSpace(gw.GetTraceBodyRetention()); rawBody != "" {
			if bodyRet, err := time.ParseDuration(rawBody); err == nil && bodyRet > 0 && bodyRet < ret {
				if n, err := d.DB.PruneTraceBodies(ctx, now.Add(-bodyRet)); err != nil && ctx.Err() == nil {
					d.Log.Warn("startup trace body prune failed", "err", err)
				} else if n > 0 {
					d.Log.Info("stripped aged trace bodies on startup", "count", n)
				}
			}
		}
	}
	if maxBytes := gw.GetTraceMaxBytes(); maxBytes > 0 {
		if stripped, deleted, err := d.DB.EnforceTraceBudget(ctx, maxBytes); err != nil && ctx.Err() == nil {
			d.Log.Warn("startup trace budget enforcement failed", "err", err)
		} else if stripped > 0 || deleted > 0 {
			d.Log.Info("enforced trace storage budget on startup", "bodies_stripped", stripped, "traces_deleted", deleted, "max_bytes", estimate.Human(maxBytes))
		}
	}
	st, err := d.DB.Stats(ctx)
	if err != nil {
		if ctx.Err() == nil {
			d.Log.Warn("database storage stats failed", "err", err)
		}
		return
	}
	if st.AutoVacuum == "none" && (st.ReclaimableBytes >= autoVacuumUpgradeMinReclaim || st.FileBytes >= autoVacuumUpgradeMinFile) {
		d.Log.Info("compacting legacy database and enabling incremental auto_vacuum",
			"size", estimate.Human(st.FileBytes),
			"reclaimable", estimate.Human(st.ReclaimableBytes))
		res, err := d.DB.Compact(ctx, db.CompactOptions{
			EnableIncremental: true,
			CompressTraces:    st.LegacyUncompressedTraceRows > 0,
			MinReclaimBytes:   autoVacuumUpgradeMinReclaim,
		})
		if err != nil {
			if ctx.Err() == nil {
				d.Log.Warn("startup database compaction failed", "err", err)
			}
			return
		}
		if res.SkippedVacuumReason != "" {
			d.Log.Warn("skipped automatic VACUUM", "reason", res.SkippedVacuumReason)
			return
		}
		d.Log.Info("database compacted",
			"before", estimate.Human(res.BeforeBytes),
			"after", estimate.Human(res.AfterBytes),
			"freed", estimate.Human(res.FreedBytes),
			"compressed_traces", res.CompressedRows,
			"incremental_enabled", res.IncrementalEnabled)
		return
	}
	if pages, err := d.DB.Reclaim(ctx, 0); err != nil && ctx.Err() == nil {
		d.Log.Warn("startup database reclaim failed", "err", err)
	} else if pages > 0 {
		d.Log.Info("reclaimed unused database pages on startup", "pages", pages)
	}
}
