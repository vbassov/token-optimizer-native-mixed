package collect

// col_bf.go: P4 backfills of collect_sessions.
//
//   - Port of trends._backfill_session_metrics (trends.py:1245-1332).
//   - Port of trends._backfill_daily_usage (trends.py:1335-1387) with
//     upgrade_drain_control.DailyUpdates (upgrade_drain_control.py:230-255).
//   - Port of trends._retry_db_operation (trends.py:1224-1242; measure.py binds
//     max_retries=3, initial_backoff=0.1).
//   - The call sites, sessions.py:2628-2639 (installed as colStepBackfillMetrics
//     and colStepBackfillDaily).

import (
	"os"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	colStepBackfillMetrics = func(e *store.ColEnv) { BackfillSessionMetrics(e, e.Days, 50) }
	colStepBackfillDaily = func(e *store.ColEnv) bool {
		days := e.Days
		if e.Drain != "full" {
			days = min(days, 90)
		}
		budget := budgets(e).DailySeconds
		started := ledger.Monotonic(e)
		BackfillDailyUsage(e, days, budget)
		return ledger.Monotonic(e)-started >= budget
	}
}

// Seams for the unit tests; they point at P2/P3's functions.
var (
	colBfParse         = func(e *store.ColEnv, path string) pyx.Dict { return Parse(e, path) }
	colBfScore         = func(e *store.ColEnv, parsed pyx.Dict) (score, grade any) { return ScoreSessionQuality(e, parsed) }
	colBfLiveOwners    = colLiveUsageOwners
	colBfCanonicalUUID = colCanonicalSessionUUID
	colBfEvidence      = func(e *store.ColEnv, path string, db *platform.SQLDB, live map[int64]bool) *colEvidence {
		return colSessionActivityEvidence(e, path, nil, nil, false, db, live)
	}
	colBfSleep = time.Sleep
	BfWallNow  = time.Now // datetime.now()
)

// colBfRetry is _retry_db_operation(conn, op): a "database is locked" /
// "unable to open database" OperationalError is retried after 0.1 s and
// 0.2 s; ok=false is Python's None (still locked after 3 attempts). Any
// other error propagates (store.ColDBFail).
func colBfRetry(op func() error) bool {
	for attempt := 0; attempt < 3; attempt++ {
		err := op()
		if err == nil {
			return true
		}
		pe := store.ColDBErr(err)
		if pe == nil || pe.Class != "OperationalError" ||
			!(strings.Contains(pe.Msg, "database is locked") || strings.Contains(pe.Msg, "unable to open database")) {
			store.ColDBFail(err)
		}
		if attempt < 2 {
			colBfSleep(100 * time.Millisecond << attempt)
		}
	}
	return false
}

const colBfMetricsSelect = `SELECT jsonl_path
               FROM session_log
               WHERE date >= ?
                 AND (
                       IFNULL(cache_ttl_scanned, 0) = 0
                    OR avg_call_gap_seconds IS NULL
                    OR max_call_gap_seconds IS NULL
                    OR p95_call_gap_seconds IS NULL
                    OR (quality_score IS NULL AND IFNULL(quality_grade, '') != '?')
                 )
               ORDER BY date DESC, collected_at DESC
               LIMIT ?`

const colBfMetricsUpdate = `UPDATE session_log
               SET cache_create_1h_tokens = ?,
                   cache_create_5m_tokens = ?,
                   cache_ttl_scanned = 1,
                   avg_call_gap_seconds = ?,
                   max_call_gap_seconds = ?,
                   p95_call_gap_seconds = ?,
                   quality_score = COALESCE(quality_score, ?),
                   quality_grade = COALESCE(quality_grade, ?)
               WHERE jsonl_path = ?`

// BackfillSessionMetrics is _backfill_session_metrics(conn, days, limit):
// the number of rows updated.
func BackfillSessionMetrics(e *store.ColEnv, days, limit int) int {
	db := e.DB
	cutoff := BfWallNow().AddDate(0, 0, -days).Format("2006-01-02")
	var rows [][]any
	if !colBfRetry(func() (err error) { rows, err = db.Query(colBfMetricsSelect, cutoff, limit); return }) {
		return 0
	}
	var updates [][]any
	for _, row := range rows {
		if !store.ColTruthy(row[0]) {
			continue
		}
		path, ok := row[0].(string)
		if !ok {
			store.ColFail("backfill_metrics_path_not_str") // os.path.exists(int) is an fd test
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		parsed := colBfParse(e, path)
		if len(parsed) == 0 {
			continue
		}
		ttl1h := PyInt(ledger.ColOr(GetDef(parsed, "total_cache_create_1h", int64(0)), int64(0)))
		ttl5m := PyInt(ledger.ColOr(GetDef(parsed, "total_cache_create_5m", int64(0)), int64(0)))
		score, grade := colBfScore(e, parsed)
		updates = append(updates, []any{ttl1h, ttl5m,
			ledger.ColBind(ColGet(parsed, "avg_call_gap_seconds")),
			ledger.ColBind(ColGet(parsed, "max_call_gap_seconds")),
			ledger.ColBind(ColGet(parsed, "p95_call_gap_seconds")),
			ledger.ColBind(score), ledger.ColBind(grade), path})
	}
	if len(updates) == 0 {
		return 0
	}
	// No explicit BEGIN: the caller's pending inserts share this transaction.
	if !colBfRetry(func() error {
		if _, err := store.ColExecMany(db, colBfMetricsUpdate, updates); err != nil {
			return err
		}
		return db.Commit()
	}) {
		return 0
	}
	return len(updates)
}

const colBfDailyUpdate = "UPDATE session_log SET daily_usage_json=?, session_uuid=COALESCE(session_uuid, ?), " +
	"first_activity_day=?, last_activity_day=?, date=?, parent_daily_usage_json=?, " +
	"daily_calls_json=?, daily_metrics_json=? WHERE jsonl_path=? AND daily_usage_json IS NULL"

// colBfDailyUpdates is upgrade_drain_control.DailyUpdates: one commit per
// session in the full drain, one batch on the other passes.
type colBfDailyUpdates struct {
	db        *platform.SQLDB
	pending   [][]any
	count     int
	immediate bool
}

func (u *colBfDailyUpdates) append(row []any) {
	u.pending = append(u.pending, row)
	if u.immediate && !colBfRetry(u.flush) {
		store.ColDBFail(&platform.SQLError{Class: "OperationalError", Msg: "daily backfill remained locked"})
	}
}

func (u *colBfDailyUpdates) flush() error {
	n := len(u.pending)
	_, ok, err := store.ColSessionWriteErr(u.db, colBfDailyUpdate, nil, u.pending, store.ColSessionWriteBudget)
	if err != nil {
		return err
	}
	if !ok {
		return &platform.SQLError{Class: "OperationalError", Msg: "database is locked"}
	}
	if err := u.db.Commit(); err != nil {
		return err
	}
	u.pending = nil
	u.count += n
	return nil
}

// colBfSafeEvidence is `try: _session_activity_evidence(...) except Exception: None`
// (a sqlite error inside counts as None; a hand-off still hands off).
func colBfSafeEvidence(e *store.ColEnv, path string, db *platform.SQLDB, live map[int64]bool) *colEvidence {
	var ev *colEvidence
	if _, caught := store.CatchSQL(func() { ev = colBfEvidence(e, path, db, live) }); caught {
		return nil
	}
	return ev
}

// BackfillDailyUsage is _backfill_daily_usage(conn, days, budget_seconds):
// the number of rows settled. `days` is unused, as in Python.
func BackfillDailyUsage(e *store.ColEnv, days int, budgetSeconds float64) int {
	_ = days
	db := e.DB
	var rows [][]any
	colBfRetry(func() (err error) {
		rows, err = db.Query(`SELECT jsonl_path, date FROM session_log
           WHERE daily_usage_json IS NULL
           ORDER BY collected_at DESC`)
		return
	})
	if len(rows) == 0 {
		return 0
	}
	deadline := ledger.Monotonic(e) + budgetSeconds
	u := &colBfDailyUpdates{db: db, immediate: e.Drain == "full"}
	live := colBfLiveOwners(db)
	for _, r := range rows {
		if ledger.Monotonic(e) > deadline {
			break
		}
		path, isStr := r[0].(string)
		if !isStr || !strings.HasSuffix(path, ".jsonl") {
			// A hook-rollup adapter row: settled so it is never rescanned.
			u.append([]any{"{}", nil, nil, nil, "", nil, nil, nil, ledger.ColBind(r[0])})
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue // missing for now: stays NULL until the file returns
		}
		ev := colBfSafeEvidence(e, path, db, live)
		var uuid any
		if s := colBfCanonicalUUID(path); s != "" {
			uuid = s
		}
		if ev == nil && !colReadable(path) {
			continue // like a missing one: stays NULL until it can be read
		}
		if ev == nil {
			u.append([]any{"{}", uuid, nil, nil, "", nil, nil, nil, path})
			continue
		}
		var first, last any
		lastS := ""
		if n := len(ev.Bounds); n > 0 {
			first, last, lastS = ev.Bounds[0], ev.Bounds[n-1], ev.Bounds[n-1]
		}
		u.append([]any{colBfDumpObj(ev.DailyUsage), uuid, first, last, lastS,
			colBfDumpObj(ev.ParentUsage), colBfDumpObj(ev.Calls), colBfDumpObj(ev.Metrics), path})
	}
	if len(u.pending) > 0 && !colBfRetry(u.flush) {
		store.ColDBFail(&platform.SQLError{Class: "OperationalError", Msg: "database is locked"})
	}
	return u.count
}

// colBfDumpObj is json.dumps(d) of a dict (a nil one is {}).
func colBfDumpObj(o pyx.Dict) string {
	if o == nil {
		o = pyx.Dict{}
	}
	return ledger.ColDumps(o)
}
