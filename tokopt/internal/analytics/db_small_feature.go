package analytics

// db_small_feature.go: the feature_health card. Mirrors
// skills/token-optimizer/scripts/_measure/feature_health.py (collect with
// RECENT_DAYS 30 and the clock of the build).

import (
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type dbFHFeature struct {
	key, label, table, column string
	names                     []string
	prefix                    bool
}

// dbFHFeatures is feature_health.FEATURES.
var dbFHFeatures = []dbFHFeature{
	{"structure_map", "Structure map", "savings_events", "event_type", []string{"structure_map"}, false},
	{"delta_read", "Delta re-reads", "savings_events", "event_type", []string{"delta_read"}, false},
	{"big_read_preview", "Big non-code read previews", "savings_events", "event_type", []string{"big_read_preview"}, false},
	{"crossturn_dedup", "Cross-turn dedup", "compression_events", "feature", []string{"crossturn_dedup"}, false},
	{"hint_followed", "Followed hints", "savings_events", "event_type", []string{"hint_followed"}, false},
	{"first_read_skeleton", "First-read skeleton", "compression_events", "feature", []string{"first_read_skeleton"}, false},
	{"tool_archive", "Tool output archive", "savings_events", "event_type", []string{"tool_archive"}, false},
	{"builtin_grep", "Built-in Grep compression", "savings_events", "event_type", []string{"builtin_grep"}, false},
	{"builtin_glob", "Built-in Glob compression", "savings_events", "event_type", []string{"builtin_glob"}, false},
	{"bash_compression", "Bash compression", "compression_events", "feature", []string{"bash_compress_", "bash_generic"}, true},
	{"build_output_compress", "Build output compression", "compression_events", "feature", []string{"build_output_compress"}, false},
	{"pipe_compress", "Bash pipelines", "compression_events", "feature", []string{"pipe_compress"}, false},
	{"bash_reread_unchanged", "Bash unchanged file re-reads", "compression_events", "feature", []string{"bash_reread_unchanged"}, false},
	{"large_output_policy", "Large Bash output policy", "compression_events", "feature", []string{"large_output_policy"}, false},
	{"checkpoint_restore", "Checkpoint restore", "savings_events", "event_type", []string{"checkpoint_restore"}, false},
	{"resume_lean", "Lean resume", "savings_events", "event_type", []string{"resume_lean"}, false},
}

// dbFHTwins is FALSE_POSITIVE_TWINS.
var dbFHTwins = map[string]struct {
	name    string
	seconds float64
}{"crossturn_dedup": {"bash_compress_pipeline", 3.0}}

var dbFHSavedExpr = map[string]string{
	"savings_events":     "COALESCE(tokens_saved, 0)",
	"compression_events": "COALESCE(original_tokens, 0) - COALESCE(compressed_tokens, 0)",
}

var dbFHMessages = map[string]string{
	"quiet":     "Used to fire on your sessions and has gone quiet. It may be broken or switched off.",
	"fading":    "Firing far less than your own earlier rate.",
	"no_effect": "Fires, but recorded no saving. The hook may report a replacement that never took effect.",
}

// dbFHAbort is an exception collect's blanket `except Exception` turns into
// the unavailable payload.
type dbFHAbort struct{}

func dbFHUnavailable() pyx.JsonObj {
	return pyx.JsonObj{{K: "available", V: false}, {K: "features", V: []any{}}, {K: "warnings", V: int64(0)}}
}

// dbSmallFeatureHealth is feature_health.collect(TRENDS_DB).
func dbSmallFeatureHealth(c *dbcore.DbCtx) (out pyx.JsonObj) {
	if _, aborted := platform.CatchAs[dbFHAbort](func() { out = dbSmallFeatureHealthRaw(c) }); aborted {
		return dbFHUnavailable()
	}
	return out
}

func dbSmallFeatureHealthRaw(c *dbcore.DbCtx) (out pyx.JsonObj) {
	if !platform.IsFileFollow(c.TrendsDB) {
		return dbFHUnavailable()
	}
	db, err := c.DB()
	if err != nil {
		return dbFHUnavailable()
	}
	if _, err := db.QueryRow("SELECT 1"); err != nil {
		return dbFHUnavailable()
	}
	tables := map[string]bool{}
	if rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='table'"); err == nil {
		for _, r := range rows {
			if s, ok := r[0].(string); ok {
				tables[s] = true
			}
		}
	}
	if !tables["savings_events"] && !tables["compression_events"] {
		return dbFHUnavailable()
	}
	now := DbSmallNaive(c)
	recentStart := dbSmallISO(now.AddDate(0, 0, -30))
	historyStart := dbSmallISO(now.AddDate(0, 0, -(30 + 180)))
	end := dbSmallISO(now.Add(24 * time.Hour))
	recentActive := int64(dbFHActiveDays(db, tables, recentStart, end))
	features := []any{}
	warnings := int64(0)
	for _, f := range dbFHFeatures {
		row := pyx.JsonObj{{K: "feature", V: f.key}, {K: "label", V: f.label}, {K: "events", V: nil}, {K: "earlier_events", V: nil},
			{K: "expected", V: nil}, {K: "last_event", V: nil}, {K: "status", V: "unknown"}, {K: "warning", V: false}}
		if !tables[f.table] {
			features = append(features, row)
			continue
		}
		where, params := dbFHWhere(f.column, f.names, f.prefix)
		saved := dbFHSavedExpr[f.table]
		q1, err1 := db.QueryRow("SELECT COUNT(*), COALESCE(SUM("+saved+" <= 0), 0), COALESCE(SUM("+saved+" > 0), 0) FROM "+
			f.table+" WHERE "+where+" AND timestamp >= ?", append(params, recentStart)...)
		var q2, q3 []any
		var err2, err3 error
		if err1 == nil {
			q2, err2 = db.QueryRow("SELECT COUNT(*), MIN(timestamp) FROM "+f.table+" WHERE "+where+
				" AND timestamp >= ? AND timestamp < ?", append(params, historyStart, recentStart)...)
		}
		if err1 == nil && err2 == nil {
			q3, err3 = db.QueryRow("SELECT MAX(timestamp) FROM "+f.table+" WHERE "+where, params...)
		}
		if err1 != nil || err2 != nil || err3 != nil {
			features = append(features, row)
			continue
		}
		recent, zeroRecent, credited := dbFHInt(q1[0]), dbFHInt(q1[1]), dbFHInt(q1[2])
		earlier, firstEarlier := dbFHInt(q2[0]), q2[1]
		last := q3[0]
		if twin, ok := dbFHTwins[f.key]; ok {
			if k, ok := dbFHWithoutTwins(db, f.table, f.column, f.names, twin.name, twin.seconds, historyStart, recentStart); ok {
				recent, zeroRecent, earlier, firstEarlier, last = k.recent, k.zeroRecent, k.earlier, k.firstEarlier, k.last
			}
		}
		var expected *float64
		if earlier != 0 && dbSmallSQLTruthy(firstEarlier) {
			earlierActive := dbFHActiveDays(db, tables, pyx.RuneHead(dbSmallSQLStr(firstEarlier), 10), recentStart)
			if earlierActive != 0 {
				e := pyx.RoundN(pyx.MulN(pyx.DivN(pyx.I(earlier), pyx.I(int64(earlierActive))), pyx.I(recentActive)), 1).F
				expected = &e
			}
		}
		zeroEvents, zeroZeroes := recent, zeroRecent
		if f.key == "checkpoint_restore" {
			zeroEvents, zeroZeroes = credited, 0
		}
		status := dbFHStatus(recent, expected, earlier, zeroZeroes, zeroEvents)
		var lastEvent any
		if dbSmallSQLTruthy(last) {
			lastEvent = pyx.RuneHead(dbSmallSQLStr(last), 10)
		}
		var exp any
		if expected != nil {
			exp = *expected
		}
		warning := status == "quiet" || status == "no_effect"
		row = pyx.JsonObj{{K: "feature", V: f.key}, {K: "label", V: f.label}, {K: "events", V: recent}, {K: "earlier_events", V: earlier},
			{K: "expected", V: exp}, {K: "last_event", V: lastEvent}, {K: "status", V: status}, {K: "warning", V: warning}}
		if msg, ok := dbFHMessages[status]; ok {
			row = append(row, pyx.JsonKV{K: "message", V: msg})
		}
		if warning {
			warnings++
		}
		features = append(features, row)
	}
	return pyx.JsonObj{{K: "available", V: true}, {K: "window_days", V: int64(30)}, {K: "active_days", V: recentActive},
		{K: "features", V: features}, {K: "warnings", V: warnings}}
}

// dbFHInt reads a COUNT / SUM result (always an int here).
func dbFHInt(v any) int64 {
	n, ok := v.(int64)
	if !ok {
		pyx.PtQFail("db_small_feature_count_not_int")
	}
	return n
}

// dbFHWhere is _where(column, names, prefix).
func dbFHWhere(column string, names []string, prefix bool) (string, []any) {
	var params []any
	if prefix {
		var parts []string
		for _, n := range names {
			if strings.HasSuffix(n, "_") {
				parts = append(parts, column+" LIKE ? ESCAPE '!'")
				params = append(params, strings.ReplaceAll(n, "_", "!_")+"%")
			} else {
				parts = append(parts, column+" = ?")
				params = append(params, n)
			}
		}
		return "(" + strings.Join(parts, " OR ") + ")", params
	}
	marks := make([]string, len(names))
	for i, n := range names {
		marks[i] = "?"
		params = append(params, n)
	}
	return column + " IN (" + strings.Join(marks, ",") + ")", params
}

// dbFHActiveDays is len(_active_days(conn, tables, start, end)).
func dbFHActiveDays(db *platform.SqlDB, tables map[string]bool, start, end string) int {
	var queries []string
	if tables["session_log"] {
		queries = append(queries, "SELECT DISTINCT substr(date, 1, 10) FROM session_log WHERE date >= ? AND date < ?")
	}
	for _, t := range []string{"savings_events", "compression_events"} {
		if tables[t] {
			queries = append(queries, "SELECT DISTINCT substr(timestamp, 1, 10) FROM "+t+" WHERE timestamp >= ? AND timestamp < ?")
		}
	}
	days := map[string]bool{}
	for _, q := range queries {
		rows, err := db.Query(q, start, end)
		if err != nil {
			continue
		}
		for _, r := range rows {
			if dbSmallSQLTruthy(r[0]) {
				if f, isF := r[0].(float64); isF && f == float64(int64(f)) {
					pyx.PtQFail("db_small_feature_float_day") // hashes like the int
				}
				days[dbFHDayKey(r[0])] = true
			}
		}
	}
	return len(days)
}

func dbFHDayKey(v any) string {
	if f, isF := v.(float64); isF {
		return "f" + pyx.FloatStr(f)
	}
	return dbSmallSQLKey(v)
}

// dbFHStatus is _status(recent, expected, earlier, zero_recent, zero_effect_events).
func dbFHStatus(recent int64, expected *float64, earlier, zeroRecent, zeroEvents int64) string {
	if zeroEvents >= 8 && float64(zeroRecent) >= 0.9*float64(zeroEvents) {
		return "no_effect"
	}
	if expected == nil {
		switch {
		case recent != 0:
			return "new"
		case earlier == 0:
			return "never"
		}
		return "idle"
	}
	e := *expected
	if e >= 6.0 && float64(recent) <= 0.15*e {
		return "quiet"
	}
	if e >= 12.0 && float64(recent) < 0.4*e {
		return "fading"
	}
	if recent == 0 {
		return "rare"
	}
	return "ok"
}

type dbFHKept struct {
	recent, zeroRecent, earlier int64
	firstEarlier, last          any
}

// dbFHWithoutTwins is _without_twins(...); ok=false is its None.
func dbFHWithoutTwins(db *platform.SqlDB, table, column string, names []string, twinName string, seconds float64,
	since, recentStart string) (dbFHKept, bool) {
	cols, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return dbFHKept{}, false
	}
	hasPattern := false
	for _, r := range cols {
		if r[1] == "command_pattern" {
			hasPattern = true
		}
	}
	if !hasPattern {
		return dbFHKept{}, false
	}
	where, params := dbFHWhere(column, names, false)
	events, err := db.Query("SELECT timestamp, "+dbFHSavedExpr[table]+", command_pattern FROM "+table+
		" WHERE "+where+" AND timestamp >= ?", append(params, since)...)
	if err != nil {
		return dbFHKept{}, false
	}
	twinRows, err := db.Query("SELECT timestamp, command_pattern FROM "+table+
		" WHERE "+column+" = ? AND command_pattern IS NOT NULL AND timestamp >= ?", twinName, since)
	if err != nil {
		return dbFHKept{}, false
	}
	twins := map[string][]float64{}
	for _, r := range twinRows {
		if t, ok := dbFHEpoch(r[0]); ok {
			k := dbFHCmdKey(r[1])
			twins[k] = append(twins[k], t)
		}
	}
	for _, times := range twins {
		sort.Float64s(times)
	}
	var k dbFHKept
	var last, first *string
	for _, r := range events {
		ts, isStr := r[0].(string)
		if !isStr {
			panic(dbFHAbort{}) // str comparison with a non-str: TypeError
		}
		t, tOK := dbFHEpoch(ts)
		if dbSmallSQLTruthy(r[2]) && tOK {
			if times := twins[dbFHCmdKey(r[2])]; len(times) > 0 {
				i := sort.SearchFloat64s(times, t-seconds)
				if i < len(times) && times[i] <= t+seconds {
					continue
				}
			}
		}
		if last == nil || ts > *last {
			last = &ts
		}
		if ts >= recentStart {
			k.recent++
			if dbFHSavedLE0(r[1]) {
				k.zeroRecent++
			}
		} else {
			k.earlier++
			if first == nil || ts < *first {
				first = &ts
			}
		}
	}
	if last != nil {
		k.last = *last
	}
	if first != nil {
		k.firstEarlier = *first
	}
	return k, true
}

// dbFHCmdKey keys twins by command_pattern (a dict key in Python).
func dbFHCmdKey(v any) string {
	if f, isF := v.(float64); isF {
		if f == float64(int64(f)) {
			pyx.PtQFail("db_small_feature_float_key")
		}
		return "f" + pyx.FloatStr(f)
	}
	return dbSmallSQLKey(v)
}

// dbFHSavedLE0 is `saved <= 0` for the saved expression's value.
func dbFHSavedLE0(v any) bool {
	switch x := v.(type) {
	case int64:
		return x <= 0
	case float64:
		return x <= 0
	}
	panic(dbFHAbort{}) // None / str / bytes <= 0: TypeError
}

// dbFHEpoch is _epoch(ts): seconds since 1970-01-01 of the naive wall clock
// datetime.fromisoformat(str(ts)[:26]) reads; ok=false where it raises.
// Only the shapes every supported Python reads alike are judged; any other
// string that could still be ISO 8601 is refused.
func dbFHEpoch(v any) (float64, bool) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case []byte:
		return 0, false // "b'...'" is never ISO
	default:
		s = dbSmallSQLStr(v)
	}
	s = pyx.RuneHead(s, 26)
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false // fromisoformat needs a leading year
	}
	dt, ok := dbFHParseNaive(s)
	if !ok {
		return 0, false
	}
	return float64(dt.UnixMicro()) / 1e6, true
}

// dbFHParseNaive reads YYYY-MM-DD, or YYYY-MM-DD[T ]HH:MM:SS[.fff|.ffffff]
// with an optional ±HH:MM offset (dropped, as replace(tzinfo=None) does).
// ok=false is a ValueError of every supported Python (a field out of range);
// a shape only some versions read hands off.
func dbFHParseNaive(s string) (time.Time, bool) {
	unsure := func() { pyx.PtQFail("db_small_feature_isoformat") }
	num := func(i, n int) int {
		v, ok := pyx.Digits(s, i, n)
		if !ok {
			unsure()
		}
		return v
	}
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		unsure()
	}
	y, mo, d := num(0, 4), num(5, 2), num(8, 2)
	var h, mi, sec, us int
	if len(s) > 10 {
		if (s[10] != 'T' && s[10] != ' ') || len(s) < 19 || s[13] != ':' || s[16] != ':' {
			unsure()
		}
		h, mi, sec = num(11, 2), num(14, 2), num(17, 2)
		rest := s[19:]
		if strings.HasPrefix(rest, ".") {
			n := 0
			for n+1 < len(rest) && rest[n+1] >= '0' && rest[n+1] <= '9' {
				n++
			}
			if n != 3 && n != 6 {
				unsure()
			}
			us, _ = pyx.Digits(rest, 1, n)
			if n == 3 {
				us *= 1000
			}
			rest = rest[1+n:]
		}
		switch {
		case rest == "":
		case len(rest) == 6 && (rest[0] == '+' || rest[0] == '-') && rest[3] == ':':
			oh, okOH := pyx.Digits(rest, 1, 2)
			om, okOM := pyx.Digits(rest, 4, 2)
			if !okOH || !okOM || oh > 23 || om > 59 {
				unsure()
			}
		default:
			unsure()
		}
		if h == 24 {
			unsure() // T24:00 is read by some versions only
		}
		if h > 23 || mi > 59 || sec > 59 {
			return time.Time{}, false
		}
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 {
		return time.Time{}, false
	}
	t := time.Date(y, time.Month(mo), d, h, mi, sec, us*1000, time.UTC)
	if t.Day() != d || t.Month() != time.Month(mo) {
		return time.Time{}, false // e.g. Feb 30
	}
	return t, true
}
