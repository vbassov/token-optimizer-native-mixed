package main

// col_api.go: shared contract of the native `collect` (package C1 of
// PYTHON-REMOVAL-INVENTORY.md). `tokopt collect` is a port of
// sessions.collect_sessions (skills/token-optimizer/scripts/_measure/sessions.py:2223)
// with everything it calls, and of cli `_dispatch_collect` (lifecycle.py:547).
// Both port documents named here are in git history:
// `git show dc0a5264:docs/archive/native/<file>`.
//
// Layout (each file belongs to one work package; see
// collect-spec.md for the full contract and the fallback ledger):
//
//	col_api.go, col_run.go, col_main.go   orchestrator (collect_sessions glue), CLI, env
//	col_schema*.go                         P1 _init_trends_db: _SCHEMA, migrations, activity schema
//	col_parse*.go, col_ctx*.go, col_files*.go   P2 transcript discovery + parse (pricing, skills, topic)
//	col_loop*.go, col_claims*.go, col_agg*.go   P3 per-file ingest, claims, dedupe, aggregates
//	col_bf*.go                             P4 _backfill_session_metrics / _backfill_daily_usage / drain meta
//	col_counted*.go                        P5a counted ledger (savings.py _update_counted_cumulative...)
//	col_tail*.go                           P5b transcript_backfill, pretool anchor, weight pool, study, spool
//
// Steps are plugged in through the colStep* variables below. A step that is
// not (yet) ported keeps its default, which hands the whole collect to Python
// (exit 75, nothing printed). Every Python write is idempotent, so a hand-off
// after native writes is safe: Python's collect then skips what is stored.
//
// Hand-off rule (same as pyx.PtQFail elsewhere): whatever a port cannot reproduce
// EXACTLY calls store.ColFail("short_snake_case_reason"); the reason is logged and
// the Python `measure.py collect` runs instead. List every reason in the
// FALLBACK ledger of collect-spec.md.

import (
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// colFile is one (jsonl path, mtime, project dir name) of _find_all_jsonl_files.
type colFile struct {
	Path    string
	Mtime   float64 // st_mtime
	Project string
	size    int64 // st_size: breaks mtime ties in the newest-first order
}

// colBudgets is one entry of measure._COLLECT_DRAIN_BUDGETS (its commit_batch
// is gone: the per-file loop commits after every transcript).
type colBudgets struct {
	CountCapped     bool
	ParseSeconds    float64 // 0: no wall-clock limit (Python None)
	DailySeconds    float64
	CountedSessions int
	CountedSeconds  float64 // 0: no deadline (Python None)
}

const (
	colCountedMaxSessionsPerPass = 8   // measure._COUNTED_MAX_SESSIONS_PER_PASS
	colCountedPassDeadline       = 6.0 // measure._COUNTED_PASS_DEADLINE_SECONDS
)

// colDrainBudgets: measure._COLLECT_DRAIN_BUDGETS. Key "" is Python's None
// (the hook path), "inline" a user-run collect, "full" the upgrade drain.
var colDrainBudgets = map[string]colBudgets{
	"":       {true, 0, 10.0, colCountedMaxSessionsPerPass, colCountedPassDeadline},
	"inline": {false, 15.0, 15.0, 1_000_000_000, 30.0},
	"full":   {false, 0, 3600.0, 1_000_000_000, 0},
}

// Constants of measure.py (env-tunable there).
const (
	colUsageParserVersion  = 3 // measure._USAGE_PARSER_VERSION
	colCollectMaxPerRun    = 150
	colInitialBackfillDays = 365
	colInitialBackfillMax  = 5
)

// monotonic is time.monotonic() in seconds.
func monotonic(e *store.ColEnv) float64 { return time.Since(e.T0).Seconds() }

// printf is print() to stdout, unless quiet is the caller's concern.
func colEnvPrint(e *store.ColEnv, s string) {
	if e.Out != nil {
		io.WriteString(e.Out, s+"\n")
	}
}

// budgets is _COLLECT_DRAIN_BUDGETS.get(drain, the None entry).
func budgets(e *store.ColEnv) colBudgets {
	if b, ok := colDrainBudgets[e.Drain]; ok {
		return b
	}
	return colDrainBudgets[""]
}

// newColEnvLive is the environment of this process (a local Claude host).
func newColEnvLive(now time.Time) (*store.ColEnv, bool) {
	q, ok := quality.PtQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	home, ok := platform.UserHome()
	if !ok {
		return nil, false
	}
	e := &store.ColEnv{
		Env:        q,
		Home:       home,
		SnapDir:    snap,
		TrendsPath: filepath.Join(snap, "trends.db"),
		Days:       90,
		Out:        os.Stdout,
		Warn:       func(s string) { os.Stderr.WriteString(s) },
		T0:         time.Now(),
	}
	e.CacheRoot = store.ColCacheRoot(e)
	return e, true
}

// ---- steps ---------------------------------------------------------------------

// colLoopOut is what the per-file loop of collect_sessions leaves behind.
type colLoopOut struct {
	NewCount       int
	ParseTruncated bool
	Rebuild        bool // the streaming-dedup migration turns it on
	NoFiles        bool // _find_all_jsonl_files(None) was empty: collect_sessions returned 0
}

// The steps. Each is installed from an init() of its package's files. The
// default hands the whole collect to Python.
var (

	// P5b: the weight-pool snapshot taken before anything refreshes (sessions.py:2238-2240):
	// `if not rebuild and not (SNAPSHOT_DIR/"workload_anchor.json").exists(): _session_weight_pool_savings(cutoff)`.
	colStepWorkloadAnchor = func(e *store.ColEnv) { store.ColFail("unported_weight_pool_savings") }

	// P3: sessions.py:2243-2621 -- the model_daily / streaming-dedup migrations, the
	// rebuild wipe, _find_all_jsonl_files(None), _dedupe_session_rows and the per-file loop.
	colStepCore = func(e *store.ColEnv) colLoopOut { store.ColFail("unported_collect_core"); return colLoopOut{} }

	// P4: _backfill_session_metrics(conn, days=days, limit=50). Raises -> swallowed by the caller.
	colStepBackfillMetrics = func(e *store.ColEnv) { store.ColFail("unported_backfill_session_metrics") }

	// P4: _backfill_daily_usage(conn, days=..., budget_seconds=...). Returns daily_truncated.
	colStepBackfillDaily = func(e *store.ColEnv) (truncated bool) { store.ColFail("unported_backfill_daily_usage"); return }

	// P5b: _pretool_anchor_step(budget_seconds=3600.0 if drain == "full" else 5.0).
	colStepPretoolAnchor = func(e *store.ColEnv) { store.ColFail("unported_pretool_anchor") }

	// P5a+P5b: sessions.py:2649-2670, returns counted_pending (transcript_backfill.collect_pass,
	// then the counted ledger update / marker backfill / backfill_all by drain mode).
	colStepCountedTail = func(e *store.ColEnv) (counted int) { store.ColFail("unported_counted_tail"); return }

	// P5b: output_reread.refresh_study when drain in (inline, full); never called on the hook path.
	colStepStudy = func(e *store.ColEnv) { store.ColFail("unported_output_reread_study") }

	// P4: _upgrade_drain_mark_done / _upgrade_drain_after_pass (sessions.py:2688-2694).
	colStepDrainEnd = func(e *store.ColEnv, parseTruncated, dailyTruncated bool, counted int, rebuild bool) {
		store.ColFail("unported_upgrade_drain")
	}

	// P5b: session_store_spool.drain_collect(SNAPSHOT_DIR) (cli _dispatch_collect, before collect_sessions).
	colStepSpoolDrain = func(e *store.ColEnv) { store.ColFail("unported_spool_drain") }
)
