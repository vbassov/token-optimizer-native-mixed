package collect

// col_run.go: sessions.collect_sessions (sessions.py:2223-2703) without the
// per-file loop (P3's colStepCore) and `_dispatch_collect` (lifecycle.py:547).
//
// Quirks kept on purpose:
//   - the step order, and which steps swallow a database error: Python wraps
//     _backfill_session_metrics, _backfill_daily_usage, _pretool_anchor_step,
//     the counted tail, the output-reread study and the drain bookkeeping in
//     `except Exception`, so a failure there never stops the aggregate rebuild.
//   - `_rebuild_aggregate_tables` is NOT followed by a commit before the
//     closing `conn.commit()` (atomicity invariant, sessions.py:2681).
//   - `PRAGMA user_version = 3` is written again at the very end.
//   - the final "Total in DB" count uses a fresh connection.

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Cross-package wiring that a step file leaves to the lead.
func init() { store.ColSchemaParseSession = ledger.ColParseSession }

// colSwallow runs f the way `try: f() except Exception: pass` does for a
// database error; hand-offs (store.ColHandoff) and everything else propagate.
func colSwallow(f func()) (swallowed bool) {
	_, swallowed = platform.CatchAs[store.ColDBError](f)
	return swallowed
}

// colCollectSessions is collect_sessions(days, quiet, rebuild); it returns the
// number of newly collected sessions.
func colCollectSessions(e *store.ColEnv) int {
	e.DB = store.ColStepInit(e)
	db := e.DB
	closeDB := func() { db.Close(); e.DB = nil }
	defer func() {
		if e.DB != nil { // a panic (hand-off, error) leaves the transaction to roll back
			e.DB.Close()
			e.DB = nil
		}
	}()
	if err := db.Commit(); err != nil {
		store.ColDBFail(err)
	}
	// Hook rows queued while trends.db was locked go in first, so the counted
	// ledger and the aggregates below see them.
	store.TrendsSpoolDrain(db, e.SnapDir, store.TrendsSpoolDrainBudget)

	// Capture the user's comparison baseline before historical rows refresh.
	if !e.Rebuild {
		if _, err := os.Stat(filepath.Join(e.SnapDir, "workload_anchor.json")); err != nil {
			colStepWorkloadAnchor(e)
		}
	}

	out := colStepCore(e)
	if out.NoFiles {
		if !e.Quiet {
			ledger.ColEnvPrint(e, "No session logs found in the last "+strconv.Itoa(e.Days)+" days.")
		}
		closeDB()
		return 0
	}
	rebuild := e.Rebuild || out.Rebuild
	drain := e.Drain

	// Each step commits what it wrote before the next one starts, so the write
	// lock is not held across their transcript reads (D1); every step's writes
	// are idempotent and the next collect redoes what a killed one left.
	colSwallow(func() { colStepBackfillMetrics(e) })
	colCommitFile(db)

	dailyTruncated := false
	if colSwallow(func() { dailyTruncated = colStepBackfillDaily(e) }) {
		dailyTruncated = true
	}
	colCommitFile(db)
	colSwallow(func() { colStepPretoolAnchor(e) })
	colCommitFile(db)

	// Hook rows queued while the steps above held the lock go in before the
	// transcript backfill looks for their markers (it skips a session whose
	// row is still queued, so the next collect counts it once).
	store.TrendsSpoolDrain(db, e.SnapDir, store.TrendsSpoolDrainBudget)

	// The counted tail owns its own try/except (it returns max(1, partial) on error).
	countedPending := colStepCountedTail(e)
	colCommitFile(db)

	if drain == "inline" || drain == "full" {
		colSwallow(func() { colStepStudy(e) })
	}

	// ATOMICITY INVARIANT: the aggregate rebuild commits only on the next line.
	// It is the one transaction kept whole: the DELETE-then-reINSERT of the
	// aggregate tables must never be seen half done.
	store.ColStepAggregates(e)
	if err := db.Commit(); err != nil {
		store.ColDBFail(err)
	}
	colSwallow(func() {
		colStepDrainEnd(e, out.ParseTruncated, dailyTruncated, countedPending, rebuild)
	})
	if _, err := db.Exec("PRAGMA user_version = 3"); err != nil {
		store.ColDBFail(err)
	}
	if err := db.Commit(); err != nil { // PRAGMA write must be committed explicitly
		store.ColDBFail(err)
	}
	closeDB()

	if !e.Quiet {
		total := out.NewCount
		if _, err := os.Stat(e.TrendsPath); err == nil {
			total = colTotalSessions(e)
		}
		ledger.ColEnvPrint(e, "[Token Optimizer] Collected "+strconv.Itoa(out.NewCount)+" new sessions. Total in DB: "+strconv.Itoa(total))
	}
	return out.NewCount
}

// colTotalSessions is sessions.conn_total_sessions: COUNT(*) of session_log,
// 0 on any sqlite or OS error.
func colTotalSessions(e *store.ColEnv) int {
	db, err := platform.SqlConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		return 0
	}
	defer db.Close()
	for _, p := range []string{"PRAGMA busy_timeout=5000", // WAL: platform.SqlConnect
		"PRAGMA wal_autocheckpoint=1000", "PRAGMA journal_size_limit=67108864"} {
		if _, err := db.Query(p); err != nil {
			return 0
		}
	}
	row, err := db.QueryRow("SELECT COUNT(*) FROM session_log")
	if err != nil || row == nil {
		return 0
	}
	n, ok := platform.SqlColInt(row[0])
	if !ok {
		return 0
	}
	return int(n)
}

// colDispatchCollect is lifecycle._dispatch_collect: the spool drain, then
// collect_sessions. A locked/busy database ends quietly (Python logs it).
// Returns false when Python must run the command instead (hand-off).
func colDispatchCollect(e *store.ColEnv, logf func(string)) (ok bool) {
	return colDispatchRun(logf, func() {
		if !e.Worker {
			colStepSpoolDrain(e)
		}
		colCollectSessions(e)
	})
}

// colDispatchRun runs f, turning a hand-off panic into ok=false (logged) and
// SQLite lock contention into ok=true, as `tokopt collect` reports them.
func colDispatchRun(logf func(string), f func()) (ok bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch x := r.(type) {
		case store.ColHandoff:
			logf("collect handoff: " + x.Why)
			ok = false
		case pyx.PtQUnsure:
			logf("collect handoff: " + x.Why)
			ok = false
		case store.ColDBError:
			if platform.IsLockedOrBusy(x.Err) {
				logf("collect deferred after SQLite contention")
				ok = true
				return
			}
			logf("collect handoff: db error: " + x.Err.Error())
			ok = false
		default:
			var pe *platform.SqlError
			if err, isErr := r.(error); isErr && errors.As(err, &pe) {
				logf("collect handoff: " + pe.Error())
				ok = false
				return
			}
			panic(r)
		}
	}()
	f()
	return true
}
