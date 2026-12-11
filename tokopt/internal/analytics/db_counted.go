package analytics

// db_counted.go: the counted-ledger cards of the dashboard's savings payload (unit
// "savings-counted", dashboard-contract.md 7.2): savings.counted_cumulative,
// savings.counted_period and savings.token_type_breakdown, exactly as
// savings._dashboard_savings_data(days=30) sets them.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/savings.py: _counted_cumulative_summary (1124-1249) and the three counted
//	  lines of _dashboard_savings_data (1289-1299)
//	_measure/counted_closes.py: selected_rows (16-29), awaiting_rescore (32-33)
//	_measure/counted_pricing_v5.py: orphaned_keys (246-267)
//
// The rollup, coverage notes and token classes are in db_counted_rollup.go. Reused:
// the collect port's _counted_stored_rows / _counted_candidate_events /
// _counted_pricing_detail / _counted_event_utc (col_counted*.go), _ensure_counted_views
// (col_schema_views.go), _init_trends_db (platform.Env.trendsReady) and the price table
// (db_pricing_core.go).
//
// What this path writes: only _init_trends_db (a no-op on a current database, the
// native create/migrate otherwise) and the per-connection TEMP views. The day closes
// that _dashboard_savings_data writes afterwards (poc_commands.on_savings_refresh ->
// counted_closes.refresh: counted_day_close, overall_day_close, *_corrections, meta) and
// the two headlines read back from them (savings.counted_headline,
// savings.overall_headline) are not ported here: they need since_install and
// action_savings (unit savings-story), so those keys stay unregistered.
//
// For later units: c.Result("savings-counted") gives the three paths above;
// DbCountedSummary(c, days, true) is _counted_cumulative_summary(days=days) for any
// other window (since_install, runway_all_in, the status bar).

import (
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "savings-counted",
		Keys:  []string{"savings.counted_cumulative", "savings.counted_period", "savings.token_type_breakdown"},
		Build: dbCountedBuild,
	})
}

const dbCountedMethod = "removals x deduped turns to next real compaction, " +
	"exact known per-turn cache-read rates; unpriced credits/debits " +
	"and unverifiable historical prices reported separately; " +
	"older unsized markers retain estimated magnitudes"

// dbCountedRowColumns are the counted_reread columns the summary indexes (row[...]): a
// missing one is a KeyError in Python.
var dbCountedRowColumns = []string{"event_key", "source", "session_uuid", "event_ts", "event_month", "tokens",
	"oneshot_usd", "reread_tokens", "reread_usd", "turns_counted", "transcript_mtime", "computed_at"}

func dbCountedBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	// Each call is wrapped in `except Exception: {"available": False}`; the summary
	// itself returns that for the exceptions it catches and hands off the rest.
	cumulative := DbCountedSummary(c, 0, false)
	period := DbCountedSummary(c, c.SavingsDays(), true)
	breakdown, ok := dbcore.DbGet(period, "token_type_breakdown")
	if !ok {
		breakdown = pyx.JsonObj{}
	}
	return pyx.JsonObj{
		{K: "savings.counted_cumulative", V: cumulative},
		{K: "savings.counted_period", V: period},
		{K: "savings.token_type_breakdown", V: dbcore.DbCopy(breakdown)},
	}, nil
}

// dbCountedGuard turns what the reused collect code raises into the summary's except
// branch (dbcore.ColCtdAbort: a sqlite3.Error, TypeError or ValueError) or a hand-off.
func dbCountedGuard(out *pyx.JsonObj) {
	switch r := recover().(type) {
	case nil:
	case dbcore.ColCtdAbort:
		*out = pyx.JsonObj{{K: "available", V: false}}
	case store.ColHandoff:
		pyx.PtQFail("db_counted_" + dbcore.ColReasonSlug(r.Why))
	case store.ColDBError:
		pyx.PtQFail("db_counted_db_error")
	case pyx.FallbackErr:
		pyx.PtQFail("db_counted_" + dbcore.ColReasonSlug(r.Reason))
	default:
		panic(r)
	}
}

// DbCountedSummary mirrors savings._counted_cumulative_summary(days, now=None): the
// lifetime removal cohort (hasDays false) or the removals made in the last max(1, days)
// days, with their later rereads. Reads stored rows only (never walks transcripts).
func DbCountedSummary(c *dbcore.DbCtx, days int64, hasDays bool) (out pyx.JsonObj) {
	if st, err := os.Stat(c.TrendsDB); err != nil {
		return pyx.JsonObj{{K: "available", V: false}} // not TRENDS_DB.exists()
	} else if !st.Mode().IsRegular() {
		pyx.PtQFail("db_counted_trends_db_not_a_file")
	}
	defer dbCountedGuard(&out)
	endUS := c.Now().UnixMicro()
	var startUS int64
	if hasDays {
		n := max(1, days)
		if n > 700_000 {
			pyx.PtQFail("db_counted_window_overflow") // timedelta / datetime range
		}
		startUS = endUS - n*86_400_000_000
	}
	DbCountedInitDB(c)
	db, err := c.DB()
	if err != nil {
		pyx.PtQFail("db_counted_trends_unreadable")
	}
	sel := dbCountedSelectedRows(db)

	var rows []ledger.ColCtdRow
	for _, row := range sel.rows {
		if hasDays {
			var us int64
			var ok bool
			if dbCountedIsStr(row["source"], "mk") {
				us, ok = dbCountedMarkerStamp(row["event_ts"])
			} else {
				us, ok = ledger.ColCtdEventUTC(row["event_ts"])
			}
			if !ok || us < startUS || us > endUS {
				continue
			}
		}
		rows = append(rows, row)
	}

	missing := &dbCountedMonths{}
	var allMissing []int64
	for _, e := range sel.candidates {
		// A media archive without a row has no measured size yet.
		if _, in := sel.stored[e.Key]; in || strings.HasPrefix(e.Key, "md:") {
			continue
		}
		us, ok := ledger.ColCtdEventUTC(e.Ts)
		if hasDays && (!ok || us < startUS || us > endUS) {
			continue
		}
		month := dbCountedMonthKey{none: true}
		if ok {
			month = dbCountedMonthKey{s: dbCountedMonthOf(us)}
		}
		n := dbcore.DbPricingPyInt(e.Tok)
		missing.add(month, n)
		allMissing = append(allMissing, n)
	}

	memo := dbCountedMixMemo{}
	totals := dbCountedRollup(c, db, rows, memo)
	totals.addMissing(allMissing)

	awaiting, sessions := 0, map[string]bool{}
	for _, row := range rows {
		if !dbcore.DbPricingSQLTruthy(row["session_uuid"]) || !dbCountedAwaitsRescore(row) {
			continue
		}
		uuid, isStr := row["session_uuid"].(string)
		if !isStr {
			pyx.PtQFail("db_counted_session_uuid_type")
		}
		awaiting++
		sessions[uuid] = true
	}

	var mediaRows, mediaPriced, mediaTokens int64
	for _, row := range rows {
		if !dbCountedIsStr(row["source"], "md") {
			continue
		}
		mediaRows++
		if n := dbcore.DbPricingPyInt(row["tokens"]); n > 0 {
			mediaPriced++
			mediaTokens = pyx.AddN(pyx.I(mediaTokens), pyx.I(n)).I
		}
	}
	mediaNote := ""
	if mediaRows > 0 {
		mediaNote = ledger.DbDetectComma(mediaPriced) + " of " + ledger.DbDetectComma(mediaRows) + " screenshot and image archives " +
			"removed their image from context; each is valued at the image's token cost " +
			"(width x height / 750) minus the text left in its place, with the initial " +
			"removal at the input rate. The other " +
			ledger.DbDetectComma(mediaRows-mediaPriced) + " left the image in context or stated " +
			"no image size, so they count $0."
	}

	byMonth := &dbCountedMonthRows{}
	for _, row := range rows {
		var key dbCountedMonthKey
		switch m := row["event_month"].(type) {
		case nil:
			key = dbCountedMonthKey{none: true}
		case string:
			key = dbCountedMonthKey{s: m}
		default:
			pyx.PtQFail("db_counted_event_month_type") // sorted() would compare mixed types
		}
		byMonth.add(key, row)
	}
	keys := dbCountedSortedMonths(byMonth.order, missing.order)
	months, monthly := pyx.JsonObj{}, pyx.JsonObj{}
	firstMonth, haveFirst := "", false
	for _, k := range keys {
		r := dbCountedRollup(c, db, byMonth.rows[k], memo)
		r.addMissing(missing.amounts[k])
		name := k.s
		if k.none {
			name = "null" // json.dumps writes the None key as "null"
		} else if k.s == "null" && byMonth.has(dbCountedMonthKey{none: true}, missing) {
			pyx.PtQFail("db_counted_month_key_collision")
		}
		months = append(months, pyx.JsonKV{K: name, V: pyx.RoundN(pyx.Fl(r.totalUSD), 2).F})
		monthly = append(monthly, pyx.JsonKV{K: name, V: r.obj()})
		if !k.none && k.s != "" && (!haveFirst || k.s < firstMonth) {
			firstMonth, haveFirst = k.s, true
		}
	}

	done := false
	row, err := db.QueryRow("SELECT value FROM token_optimizer_meta WHERE key = ?", ledger.ColCtdMetaMarkerDone)
	if err == nil && row != nil {
		done = row[0] == "1"
	} else if err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}

	var computedAt any
	for _, row := range rows {
		v := row["computed_at"]
		if !dbcore.DbPricingSQLTruthy(v) {
			continue
		}
		s, isStr := v.(string)
		if !isStr {
			pyx.PtQFail("db_counted_computed_at_type")
		}
		if cur, ok := computedAt.(string); !ok || s > cur {
			computedAt = s
		}
	}

	var periodStart, windowStart any
	if hasDays {
		periodStart = dbCountedISOUTC(startUS)
	}
	if haveFirst {
		windowStart = firstMonth + "-01"
	}
	out = totals.obj()
	out = append(out,
		pyx.JsonKV{K: "available", V: true},
		pyx.JsonKV{K: "attribution", V: "removal_time"},
		pyx.JsonKV{K: "token_type_breakdown", V: dbCountedTokenTypes(rows)},
		pyx.JsonKV{K: "period_start", V: periodStart},
		pyx.JsonKV{K: "period_end", V: dbCountedISOUTC(endUS)},
		pyx.JsonKV{K: "window_start", V: windowStart},
		pyx.JsonKV{K: "months", V: months},
		pyx.JsonKV{K: "monthly_coverage", V: monthly},
		pyx.JsonKV{K: "marker_backfill_done", V: done},
		pyx.JsonKV{K: "computed_at", V: computedAt},
		pyx.JsonKV{K: "remeasuring", V: len(sessions) > 0},
		pyx.JsonKV{K: "remeasuring_sessions", V: int64(len(sessions))},
		pyx.JsonKV{K: "remeasuring_events", V: int64(awaiting)},
		pyx.JsonKV{K: "media_archive_events", V: mediaRows},
		pyx.JsonKV{K: "media_priced_events", V: mediaPriced},
		pyx.JsonKV{K: "media_removed_tokens", V: mediaTokens},
		pyx.JsonKV{K: "media_note", V: mediaNote},
		pyx.JsonKV{K: "orphaned_rows_excluded", V: int64(sel.orphaned)},
		pyx.JsonKV{K: "method", V: dbCountedMethod},
	)
	return out
}

// DbCountedInitDB is the summary's `conn = _init_trends_db()`: nothing on a current
// database, the native create/migrate otherwise (once per build: afterwards it is current).
func DbCountedInitDB(c *dbcore.DbCtx) {
	ok := c.Memo("db_counted.init_trends_db", func() any {
		if c.Env == nil || c.Env.TrendsDB == nil {
			return false
		}
		path, ok := c.Env.TrendsDB()
		if !ok || !strings.EqualFold(path, c.TrendsDB) {
			return false
		}
		return store.TrendsReady(c.Env)
	}).(bool)
	if !ok {
		pyx.PtQFail("db_counted_init_trends_db")
	}
}

// ---- counted_closes.selected_rows ---------------------------------------------------------

type dbCountedSel struct {
	rows       []ledger.ColCtdRow          // the lifetime cohort, in table order
	stored     map[string]ledger.ColCtdRow // every stored row, by event_key
	candidates []ledger.ColCtdEvent
	orphaned   int
}

// dbCountedSelectedRows mirrors counted_closes.selected_rows(facade, conn).
func dbCountedSelectedRows(db *platform.SqlDB) dbCountedSel {
	if !store.ColEnsureCountedViews(db) {
		// Python's own connection creates the TEMP views; a failure here would only be
		// this read-only connection's and would silently switch to the raw tables.
		pyx.PtQFail("db_counted_views_unavailable")
	}
	excluded := map[string]bool{}
	for _, t := range [][2]string{{"se", "savings_events"}, {"ce", "compression_events"}} {
		rs, err := db.Query("SELECT '" + t[0] + ":'||id FROM main." + t[1] + " EXCEPT " +
			"SELECT '" + t[0] + ":'||id FROM counted_" + t[1])
		if err != nil {
			if store.ColDBErr(err) == nil {
				panic(err)
			}
			ledger.ColCtdRaise()
		}
		for _, r := range rs {
			s, isStr := r[0].(string)
			if !isStr {
				pyx.PtQFail("db_counted_excluded_key_type")
			}
			excluded[s] = true
		}
	}
	list, stored := ledger.ColCtdStoredRows(db)
	if len(list) > 0 {
		for _, col := range dbCountedRowColumns {
			if _, ok := list[0][col]; !ok {
				pyx.PtQFail("db_counted_row_without_" + col) // KeyError
			}
		}
	}
	candidates := ledger.ColCtdCandidates(db)
	candKeys := make(map[string]bool, len(candidates))
	for _, e := range candidates {
		candKeys[e.Key] = true
	}
	orphaned := dbCountedOrphanedKeys(db, list, candKeys)
	sel := dbCountedSel{stored: stored, candidates: candidates, orphaned: len(orphaned)}
	for _, row := range list {
		key := dbCountedKey(row)
		if !excluded[key] && !orphaned[key] {
			sel.rows = append(sel.rows, row)
		}
	}
	return sel
}

// dbCountedKey is a stored row's dict key (its first column, event_key: a str, or
// ledger.ColCtdStoredRows has handed off).
func dbCountedKey(row ledger.ColCtdRow) string {
	s, isStr := row["event_key"].(string)
	if !isStr {
		pyx.PtQFail("db_counted_event_key_type")
	}
	return s
}

// dbCountedOrphanedKeys mirrors counted_pricing_v5.orphaned_keys(stored, candidate_keys, conn).
func dbCountedOrphanedKeys(db *platform.SqlDB, list []ledger.ColCtdRow, candidates map[string]bool) map[string]bool {
	present := map[string]bool{}
	for _, t := range [][2]string{{"se", "savings_events"}, {"ce", "compression_events"}} {
		rs, err := db.Query("SELECT id FROM main." + t[1])
		if err != nil {
			if store.ColDBErr(err) == nil {
				panic(err)
			}
			return map[string]bool{} // except Exception: return set()
		}
		for _, r := range rs {
			id, isInt := r[0].(int64)
			if !isInt {
				pyx.PtQFail("db_counted_event_id_type")
			}
			present[t[0]+":"+strconv.FormatInt(id, 10)] = true
		}
	}
	out := map[string]bool{}
	for _, row := range list {
		if !dbCountedIsStr(row["source"], "se") && !dbCountedIsStr(row["source"], "ce") {
			continue
		}
		key := dbCountedKey(row)
		if present[key] && !candidates[key] {
			out[key] = true
		}
	}
	return out
}

// dbCountedAwaitsRescore mirrors savings._counted_row_awaits_rescore(row).
func dbCountedAwaitsRescore(row ledger.ColCtdRow) bool {
	d := ledger.ColCtdRowDetail(row)
	return !ledger.ColCtdJSONEqStr(ledger.ColCtdGet(d, "version"), ledger.ColCtdPricingVersion) &&
		!ledger.ColCtdJSONEqStr(ledger.ColCtdGet(d, "attempted_version"), ledger.ColCtdPricingVersion)
}

// ---- timestamps -------------------------------------------------------------------------------

// dbCountedMarkerStamp is the "mk" branch of the period filter:
// datetime.fromisoformat(str(ts).replace("Z", "+00:00")), a naive value read as UTC, as
// UTC microseconds; ok=false where Python skips the row (ValueError on None or a bad str).
func dbCountedMarkerStamp(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false // str(None) = "None"
	case string:
		s := strings.ReplaceAll(x, "Z", "+00:00")
		if len(s) >= 10 && !(len(s) > 11 && strings.ContainsAny(s[11:], "+-")) {
			if len(s) == 10 {
				s += "T00:00:00"
			}
			s += "+00:00" // naive: .replace(tzinfo=timezone.utc)
		}
		return ledger.ColCtdParseISO(s)
	}
	pyx.PtQFail("db_counted_marker_timestamp_type") // str() of a number may parse as a basic ISO date
	return 0, false
}

// dbCountedISOUTC is .isoformat() of an aware UTC datetime held as Unix microseconds.
func dbCountedISOUTC(us int64) string { return ledger.ColCtdISO(us) + "+00:00" }

// dbCountedMonthOf is value.strftime("%Y-%m") of a naive UTC datetime.
func dbCountedMonthOf(us int64) string {
	t := time.UnixMicro(us).UTC()
	if t.Year() < 1000 {
		pyx.PtQFail("db_counted_strftime_short_year")
	}
	m := strconv.Itoa(int(t.Month()))
	if len(m) == 1 {
		m = "0" + m
	}
	return strconv.Itoa(t.Year()) + "-" + m
}

func dbCountedIsStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// ---- month buckets ------------------------------------------------------------------------------

// dbCountedMonthKey is a month dict key: a str, or None.
type dbCountedMonthKey struct {
	s    string
	none bool
}

type dbCountedMonths struct {
	order   []dbCountedMonthKey
	amounts map[dbCountedMonthKey][]int64
}

func (m *dbCountedMonths) add(k dbCountedMonthKey, n int64) {
	if m.amounts == nil {
		m.amounts = map[dbCountedMonthKey][]int64{}
	}
	if _, ok := m.amounts[k]; !ok {
		m.order = append(m.order, k)
	}
	m.amounts[k] = append(m.amounts[k], n)
}

type dbCountedMonthRows struct {
	order []dbCountedMonthKey
	rows  map[dbCountedMonthKey][]ledger.ColCtdRow
}

func (m *dbCountedMonthRows) add(k dbCountedMonthKey, row ledger.ColCtdRow) {
	if m.rows == nil {
		m.rows = map[dbCountedMonthKey][]ledger.ColCtdRow{}
	}
	if _, ok := m.rows[k]; !ok {
		m.order = append(m.order, k)
	}
	m.rows[k] = append(m.rows[k], row)
}

// has reports k among the month keys of either bucket.
func (m *dbCountedMonthRows) has(k dbCountedMonthKey, missing *dbCountedMonths) bool {
	_, a := m.rows[k]
	_, b := missing.amounts[k]
	return a || b
}

// dbCountedSortedMonths is sorted(by_month.keys() | missing_by_month.keys(),
// key=lambda month: month or ""). None and "" tie: their order would follow set
// iteration, so that pair hands off.
func dbCountedSortedMonths(a, b []dbCountedMonthKey) []dbCountedMonthKey {
	seen := map[dbCountedMonthKey]bool{}
	var keys []dbCountedMonthKey
	for _, list := range [][]dbCountedMonthKey{a, b} {
		for _, k := range list {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	if seen[dbCountedMonthKey{none: true}] && seen[dbCountedMonthKey{s: ""}] {
		pyx.PtQFail("db_counted_month_none_and_empty")
	}
	sort.SliceStable(keys, func(i, j int) bool { return keys[i].s < keys[j].s })
	return keys
}
