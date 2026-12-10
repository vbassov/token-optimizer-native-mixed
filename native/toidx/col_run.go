package main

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
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// Cross-package wiring that a step file leaves to the lead.
func init() { colSchemaParseSession = colParseSession }

// colSwallow runs f the way `try: f() except Exception: pass` does for a
// database error; hand-offs (colHandoff) and everything else propagate.
func colSwallow(f func()) (swallowed bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(colDBError); ok {
				swallowed = true
				return
			}
			panic(r)
		}
	}()
	f()
	return false
}

// colCollectSessions is collect_sessions(days, quiet, rebuild); it returns the
// number of newly collected sessions.
func colCollectSessions(e *colEnv) int {
	e.DB = colStepInit(e)
	db := e.DB
	closeDB := func() { db.close(); e.DB = nil }
	defer func() {
		if e.DB != nil { // a panic (hand-off, error) leaves the transaction to roll back
			e.DB.close()
			e.DB = nil
		}
	}()
	if err := db.commit(); err != nil {
		colDBFail(err)
	}
	// Hook rows queued while trends.db was locked go in first, so the counted
	// ledger and the aggregates below see them.
	trendsSpoolDrain(db, e.SnapDir, trendsSpoolDrainBudget)

	// Capture the user's comparison baseline before historical rows refresh.
	if !e.Rebuild {
		if _, err := os.Stat(filepath.Join(e.SnapDir, "workload_anchor.json")); err != nil {
			colStepWorkloadAnchor(e)
		}
	}

	out := colStepCore(e)
	if out.NoFiles {
		if !e.Quiet {
			e.print("No session logs found in the last " + strconv.Itoa(e.Days) + " days.")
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
	trendsSpoolDrain(db, e.SnapDir, trendsSpoolDrainBudget)

	// The counted tail owns its own try/except (it returns max(1, partial) on error).
	countedPending := colStepCountedTail(e)
	colCommitFile(db)

	if drain == "inline" || drain == "full" {
		colSwallow(func() { colStepStudy(e) })
	}

	// ATOMICITY INVARIANT: the aggregate rebuild commits only on the next line.
	// It is the one transaction kept whole: the DELETE-then-reINSERT of the
	// aggregate tables must never be seen half done.
	colStepAggregates(e)
	if err := db.commit(); err != nil {
		colDBFail(err)
	}
	colSwallow(func() {
		colStepDrainEnd(e, out.ParseTruncated, dailyTruncated, countedPending, rebuild)
	})
	if _, err := db.exec("PRAGMA user_version = 3"); err != nil {
		colDBFail(err)
	}
	if err := db.commit(); err != nil { // PRAGMA write must be committed explicitly
		colDBFail(err)
	}
	closeDB()

	if !e.Quiet {
		total := out.NewCount
		if _, err := os.Stat(e.TrendsPath); err == nil {
			total = colTotalSessions(e)
		}
		e.print("[Token Optimizer] Collected " + strconv.Itoa(out.NewCount) + " new sessions. Total in DB: " + strconv.Itoa(total))
	}
	return out.NewCount
}

// colTotalSessions is sessions.conn_total_sessions: COUNT(*) of session_log,
// 0 on any sqlite or OS error.
func colTotalSessions(e *colEnv) int {
	db, err := pyConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		return 0
	}
	defer db.close()
	for _, p := range []string{"PRAGMA busy_timeout=5000", // WAL: pyConnect
		"PRAGMA wal_autocheckpoint=1000", "PRAGMA journal_size_limit=67108864"} {
		if _, err := db.query(p); err != nil {
			return 0
		}
	}
	row, err := db.queryRow("SELECT COUNT(*) FROM session_log")
	if err != nil || row == nil {
		return 0
	}
	n, ok := pyColInt(row[0])
	if !ok {
		return 0
	}
	return int(n)
}

// colDispatchCollect is lifecycle._dispatch_collect: the spool drain, then
// collect_sessions. A locked/busy database ends quietly (Python logs it).
// Returns false when Python must run the command instead (hand-off).
func colDispatchCollect(e *colEnv, logf func(string)) (ok bool) {
	return colDispatchRun(logf, func() {
		if !e.Worker {
			colStepSpoolDrain(e)
		}
		colCollectSessions(e)
	})
}

// colDispatchRun runs f, turning a hand-off panic into ok=false (logged) and
// SQLite lock contention into ok=true, as `toidx collect` reports them.
func colDispatchRun(logf func(string), f func()) (ok bool) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		switch x := r.(type) {
		case colHandoff:
			logf("collect handoff: " + x.why)
			ok = false
		case ptQUnsure:
			logf("collect handoff: " + x.why)
			ok = false
		case colDBError:
			if isLockedOrBusy(x.err) {
				logf("collect deferred after SQLite contention")
				ok = true
				return
			}
			logf("collect handoff: db error: " + x.err.Error())
			ok = false
		default:
			var pe *pyDBError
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

// colUsageLine is for tests.
func colUsageLine(n, total int) string {
	return fmt.Sprintf("[Token Optimizer] Collected %d new sessions. Total in DB: %d", n, total)
}
