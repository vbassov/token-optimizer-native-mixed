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
// EXACTLY calls colFail("short_snake_case_reason"); the reason is logged and
// the Python `measure.py collect` runs instead. List every reason in the
// FALLBACK ledger of collect-spec.md.

import (
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colHandoff is the panic value of colFail.
type colHandoff struct{ why string }

// colFail abandons the native run; Python's `measure.py collect` takes over.
func colFail(why string) {
	pyx.AvWhy = why
	panic(colHandoff{why})
}

// colDBError is raised by steps for a database error Python would let
// propagate (an uncaught sqlite3.Error). A locked/busy one ends the run
// quietly like _dispatch_collect; any other hands off, so Python raises it.
type colDBError struct{ err error }

func colDBFail(err error) { panic(colDBError{err}) }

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

// colEnv is everything collect reads besides the transcripts and the DB.
type colEnv struct {
	*platform.Env // lookup (os.environ), claudeDir (measure.CLAUDE_DIR), now

	Home       string // measure.HOME (the user's home directory)
	SnapDir    string // measure.SNAPSHOT_DIR
	TrendsPath string // measure.TRENDS_DB
	CacheRoot  string // native_index._cache_root(): projections and compute caches

	Days    int    // --days (default 90)
	Quiet   bool   // --quiet / -q
	Rebuild bool   // --rebuild
	Drain   string // "" hook path, "inline", "full" (_collect_drain_mode)
	Worker  bool   // --worker: the session-end flush worker calls collect_sessions directly (no spool drain, no 20 s deadline)

	Out  io.Writer       // stdout (nothing is written when Quiet)
	Warn func(string)    // stderr diagnostics
	DB   *platform.SqlDB // the open trends.db connection once colStepInit has run
	t0   time.Time       // monotonic origin for time.monotonic()

	// Test hooks: unit tests replace what would spawn or touch the real machine.
	Spawn func(argv []string, env []string) bool

	// colCtdSessionPath's glob fallback, memoized for the run: the project
	// folders holding each lower-cased file name, and per session name the
	// transcript found ("" = none).
	ctdProjIndex map[string][]string
	ctdGlobMemo  map[string]string
}

// monotonic is time.monotonic() in seconds.
func monotonic(e *colEnv) float64 { return time.Since(e.t0).Seconds() }

// getenv is os.environ.get(key).
func (e *colEnv) getenv(key string) (string, bool) {
	if e.Lookup == nil {
		return "", false
	}
	return e.Lookup(key)
}

// printf is print() to stdout, unless quiet is the caller's concern.
func colEnvPrint(e *colEnv, s string) {
	if e.Out != nil {
		io.WriteString(e.Out, s+"\n")
	}
}

func (e *colEnv) warn(s string) {
	if e.Warn != nil {
		e.Warn(s)
	}
}

// budgets is _COLLECT_DRAIN_BUDGETS.get(drain, the None entry).
func budgets(e *colEnv) colBudgets {
	if b, ok := colDrainBudgets[e.Drain]; ok {
		return b
	}
	return colDrainBudgets[""]
}

// newColEnvLive is the environment of this process (a local Claude host).
func newColEnvLive(now time.Time) (*colEnv, bool) {
	q, ok := ptQualityEnvLive(now)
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
	e := &colEnv{
		Env:        q,
		Home:       home,
		SnapDir:    snap,
		TrendsPath: filepath.Join(snap, "trends.db"),
		Days:       90,
		Out:        os.Stdout,
		Warn:       func(s string) { os.Stderr.WriteString(s) },
		t0:         time.Now(),
	}
	e.CacheRoot = colCacheRoot(e)
	return e, true
}

// colCacheRoot is the cache folder of the snapshot dir (cache_root_windows.go).
func colCacheRoot(e *colEnv) string { return cacheRoot(e.SnapDir) }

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
	// P1: _init_trends_db() -> the connection (WAL, schema, every migration done).
	colStepInit = func(e *colEnv) *platform.SqlDB { colFail("unported_init_trends_db"); return nil }

	// P5b: the weight-pool snapshot taken before anything refreshes (sessions.py:2238-2240):
	// `if not rebuild and not (SNAPSHOT_DIR/"workload_anchor.json").exists(): _session_weight_pool_savings(cutoff)`.
	colStepWorkloadAnchor = func(e *colEnv) { colFail("unported_weight_pool_savings") }

	// P3: sessions.py:2243-2621 -- the model_daily / streaming-dedup migrations, the
	// rebuild wipe, _find_all_jsonl_files(None), _dedupe_session_rows and the per-file loop.
	colStepCore = func(e *colEnv) colLoopOut { colFail("unported_collect_core"); return colLoopOut{} }

	// P4: _backfill_session_metrics(conn, days=days, limit=50). Raises -> swallowed by the caller.
	colStepBackfillMetrics = func(e *colEnv) { colFail("unported_backfill_session_metrics") }

	// P4: _backfill_daily_usage(conn, days=..., budget_seconds=...). Returns daily_truncated.
	colStepBackfillDaily = func(e *colEnv) (truncated bool) { colFail("unported_backfill_daily_usage"); return }

	// P5b: _pretool_anchor_step(budget_seconds=3600.0 if drain == "full" else 5.0).
	colStepPretoolAnchor = func(e *colEnv) { colFail("unported_pretool_anchor") }

	// P5a+P5b: sessions.py:2649-2670, returns counted_pending (transcript_backfill.collect_pass,
	// then the counted ledger update / marker backfill / backfill_all by drain mode).
	colStepCountedTail = func(e *colEnv) (counted int) { colFail("unported_counted_tail"); return }

	// P5b: output_reread.refresh_study when drain in (inline, full); never called on the hook path.
	colStepStudy = func(e *colEnv) { colFail("unported_output_reread_study") }

	// P3: _rebuild_aggregate_tables(conn) (no commit inside).
	colStepAggregates = func(e *colEnv) { colFail("unported_rebuild_aggregate_tables") }

	// P4: _upgrade_drain_mark_done / _upgrade_drain_after_pass (sessions.py:2688-2694).
	colStepDrainEnd = func(e *colEnv, parseTruncated, dailyTruncated bool, counted int, rebuild bool) {
		colFail("unported_upgrade_drain")
	}

	// P5b: session_store_spool.drain_collect(SNAPSHOT_DIR) (cli _dispatch_collect, before collect_sessions).
	colStepSpoolDrain = func(e *colEnv) { colFail("unported_spool_drain") }
)
