package analytics

// db_small.go: the small dashboard cards (dashboard-contract.md, unit
// "small"): archive_replacement_check, feature_health, coverage_funnel,
// holdout, pricing_tier, pricing_tier_label. memory_review is the unit
// "small-memory" (db_small_memory.go): it reads the snapshot's components.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/archive_health.replacement_check + archive_verify.health   DbSmallArchiveCheck
//	_measure/coverage_report.collect / summarize / unavailable            dbSmallCoverage
//	coverage_funnel.GATES / GATE_LABELS                                   dbSmallGates
//	_measure/pricing._load_pricing_tier / _pricing_tier_label             DbSmallPricingTier
//	_measure/feature_health.py                                            db_small_feature.go
//	_measure/holdout_report.py                                            db_small_holdout.go
//
// ttl_period_summary is not here: dashboard._build_ttl_period_summary runs
// _collect_trends_from_db(7) and (30) (the trends unit's query, priced
// session slices included), so it belongs with the trends port.

import (
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.Register(dbcore.Unit{
		ID: "small",
		Keys: []string{"archive_replacement_check", "feature_health", "coverage_funnel", "holdout",
			"pricing_tier", "pricing_tier_label"},
		Build: dbSmallBuild,
	})
}

func dbSmallBuild(c *dbcore.Ctx) (pyx.Dict, error) {
	var coverage, holdout any
	if !c.PageOnly {
		coverage, holdout = dbSmallCoverage(c), dbSmallHoldout(c)
	}
	tier := DbSmallPricingTier(c)
	return pyx.Dict{
		{K: "archive_replacement_check", V: DbSmallArchiveCheck(c)},
		{K: "feature_health", V: dbSmallFeatureHealth(c)},
		{K: "coverage_funnel", V: coverage},
		{K: "holdout", V: holdout},
		{K: "pricing_tier", V: tier},
		{K: "pricing_tier_label", V: DbSmallPricingTierLabel(tier)},
	}, nil
}

// ---- shared helpers ------------------------------------------------------------------

// DbSmallNaive is datetime.now(): the local wall clock, naive. It is kept as a
// UTC time.Time so that Add/AddDate are timedelta arithmetic on the wall clock.
func DbSmallNaive(c *dbcore.Ctx) time.Time {
	t := c.Now().In(c.Loc)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(),
		t.Nanosecond()/1000*1000, time.UTC)
}

// dbSmallISO is naive.isoformat().
func dbSmallISO(t time.Time) string { return dbcore.ISOFormat(t, time.UTC) }

// dbSmallSQLTruthy is bool(v) for a value sqlite3 returned.
func dbSmallSQLTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case int64:
		return x != 0
	case float64:
		return x != 0
	case string:
		return x != ""
	case []byte:
		return len(x) > 0
	}
	return true
}

// dbSmallSQLStr is str(v) for a value sqlite3 returned (a blob's repr is refused).
func dbSmallSQLStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyx.FloatStr(x)
	case string:
		return x
	}
	pyx.Fail("db_small_blob_value")
	return ""
}

// dbSmallSQLJSON is a value sqlite3 returned, as json.dumps(default=str) would write it.
func dbSmallSQLJSON(v any) any {
	if _, isBlob := v.([]byte); isBlob {
		pyx.Fail("db_small_blob_value")
	}
	return v
}

// dbSmallSQLKey is a hashable stand-in for a sqlite3 value (set / dict key):
// values of different types never collide, as 1 and "1" do not in Python.
// Floats equal to an int hash like it there, so they are refused.
func dbSmallSQLKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "n"
	case int64:
		return "i" + strconv.FormatInt(x, 10)
	case string:
		return "s" + x
	case []byte:
		return "b" + string(x)
	}
	pyx.Fail("db_small_float_key")
	return ""
}

// dbSmallSQLInt is int(v or 0) for a counter column; ok=false where int()
// raises ValueError (a non-numeric str, a NaN).
func dbSmallSQLInt(v any) (int64, bool) {
	if !dbSmallSQLTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		if x != x {
			return 0, false
		}
		return pyx.TruncInt(x), true
	case string:
		if !pyx.PtQASCII(x) {
			pyx.Fail("db_small_int_of_non_ascii")
		}
		return platform.PyParseIntStr(x)
	}
	pyx.Fail("db_small_int_of_blob")
	return 0, false
}

// ---- archive_replacement_check -------------------------------------------------------

// DbSmallArchiveCheck is archive_health.replacement_check(facade).
func DbSmallArchiveCheck(c *dbcore.Ctx) pyx.Dict {
	unknown := pyx.Dict{{K: "status", V: "unknown"}, {K: "verified", V: int64(0)}, {K: "full", V: int64(0)}, {K: "full_streak", V: int64(0)}}
	db, err := c.DB()
	if err != nil {
		return unknown
	}
	row, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", "archive_verifications")
	if err != nil || row == nil {
		return unknown
	}
	rows, err := db.Query("SELECT verdict, checked_at FROM archive_verifications WHERE verdict IS NOT NULL " +
		"ORDER BY checked_at DESC, rowid DESC LIMIT 200")
	if err != nil {
		return unknown
	}
	streak := int64(0)
	for _, r := range rows {
		if r[0] != "full" {
			break
		}
		streak++
	}
	full := int64(0)
	for _, r := range rows {
		if r[0] == "full" {
			full++
		}
	}
	status := "ok"
	switch {
	case len(rows) == 0:
		status = "unknown"
	case streak >= 3:
		status = "warning"
	}
	var last any
	if len(rows) > 0 {
		last = dbSmallSQLJSON(rows[0][1])
	}
	out := pyx.Dict{{K: "status", V: status}, {K: "verified", V: int64(len(rows))}, {K: "full", V: full}, {K: "full_streak", V: streak},
		{K: "last_checked", V: last}}
	if status == "warning" {
		out = append(out, pyx.DictItem{K: "message", V: "The last " + strconv.FormatInt(streak, 10) +
			" archived tool results stayed in full in the transcript: the host is not " +
			"applying archive replacements, and those savings are not counted."})
	}
	return out
}

// ---- coverage_funnel -----------------------------------------------------------------

// dbSmallGates is coverage_funnel.GATES with GATE_LABELS.
var dbSmallGates = [][2]string{
	{"not_read_only", "Command shape not eligible"},
	{"under_10pct", "Compressor found under 10% to remove"},
	{"already_compressed", "Already compressed"},
	{"compressed", "Compressed"},
	{"error_or_short", "Error words, failed command, under 100 chars, or stored by Claude Code"},
}

func dbSmallUnavailable(why string) pyx.Dict {
	return pyx.Dict{{K: "available", V: false}, {K: "why", V: why}}
}

// dbSmallCoverage is coverage_report.collect(TRENDS_DB) (days 30).
func dbSmallCoverage(c *dbcore.Ctx) pyx.Dict {
	if !platform.IsFileFollow(c.TrendsDB) {
		return dbSmallUnavailable("no ledger")
	}
	cutoff := dbSmallISO(DbSmallNaive(c).AddDate(0, 0, -30))
	db, err := c.DB()
	if err != nil {
		return dbSmallUnavailable("ledger unreadable")
	}
	have, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='bash_coverage'")
	if err != nil {
		return dbSmallUnavailable("ledger unreadable")
	}
	if have == nil {
		return dbSmallUnavailable("no counter table yet")
	}
	rows, err := db.Query("SELECT gate, reason, pattern, tokens, removed_tokens FROM bash_coverage WHERE timestamp >= ?", cutoff)
	if err != nil {
		return dbSmallUnavailable("ledger unreadable")
	}
	return dbSmallSummarize(rows, 30)
}

// dbSmallCounter is collections.Counter with str keys (insertion ordered).
type dbSmallCounter struct {
	keys []string
	n    map[string]int64
}

func (k *dbSmallCounter) add(key string, v int64) {
	if k.n == nil {
		k.n = map[string]int64{}
	}
	if _, seen := k.n[key]; !seen {
		k.keys = append(k.keys, key)
	}
	k.n[key] = dbSmallAddInt(k.n[key], v)
}

// mostCommon is Counter.most_common(n) (n < 0: all): count descending, ties
// in insertion order.
func (k *dbSmallCounter) mostCommon(n int) []string {
	out := append([]string{}, k.keys...)
	for i := 1; i < len(out); i++ { // stable insertion sort, descending
		for j := i; j > 0 && k.n[out[j]] > k.n[out[j-1]]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	if n >= 0 && len(out) > n {
		out = out[:n]
	}
	return out
}

func dbSmallAddInt(a, b int64) int64 { return pyx.AddN(pyx.I(a), pyx.I(b)).I }

// dbSmallCountKey is `x or fallback` for a reason / pattern column used as a
// Counter key; only str (or a falsy value) is reproduced.
func dbSmallCountKey(v any, fallback string) string {
	if !dbSmallSQLTruthy(v) {
		return fallback
	}
	s, ok := v.(string)
	if !ok {
		pyx.Fail("db_small_coverage_key_not_str")
	}
	return s
}

// dbSmallShare is (t / total) if total else 0.0.
func dbSmallShare(t, total int64) float64 {
	if total == 0 {
		return 0.0
	}
	return pyx.DivN(pyx.I(t), pyx.I(total)).F
}

// dbSmallSummarize is coverage_report.summarize(rows, window_days).
func dbSmallSummarize(rows [][]any, windowDays int64) pyx.Dict {
	type acc struct{ results, tokens, removed int64 }
	accs := map[string]*acc{}
	for _, g := range dbSmallGates {
		accs[g[0]] = &acc{}
	}
	var rejects, patterns, shorts dbSmallCounter
	for _, r := range rows {
		gate, isStr := r[0].(string)
		a := accs[gate]
		if !isStr || a == nil {
			continue
		}
		tokens, ok1 := dbSmallSQLInt(r[3])
		removed, ok2 := dbSmallSQLInt(r[4])
		if !ok1 || !ok2 {
			pyx.Fail("db_small_coverage_int_raises") // ValueError escapes collect: the build crashes
		}
		a.results++
		a.tokens = dbSmallAddInt(a.tokens, tokens)
		a.removed = dbSmallAddInt(a.removed, removed)
		switch gate {
		case "not_read_only":
			rejects.add(dbSmallCountKey(r[1], "unknown"), tokens)
		case "compressed":
			patterns.add(dbSmallCountKey(r[2], "unlabelled"), removed)
		case "error_or_short":
			shorts.add(dbSmallCountKey(r[1], "unknown"), tokens)
		}
	}
	var total, results int64
	for _, g := range dbSmallGates {
		total = dbSmallAddInt(total, accs[g[0]].tokens)
		results += accs[g[0]].results
	}
	gates := []any{}
	for _, g := range dbSmallGates {
		a := accs[g[0]]
		gates = append(gates, pyx.Dict{{K: "gate", V: g[0]}, {K: "label", V: g[1]}, {K: "results", V: a.results},
			{K: "tokens", V: a.tokens}, {K: "removed_tokens", V: a.removed}, {K: "share", V: dbSmallShare(a.tokens, total)}})
	}
	var topReject any
	if top := rejects.mostCommon(1); len(top) > 0 && total != 0 {
		t := rejects.n[top[0]]
		topReject = pyx.Dict{{K: "reason", V: top[0]}, {K: "tokens", V: t}, {K: "share", V: pyx.DivN(pyx.I(t), pyx.I(total)).F}}
	}
	rejectList := []any{}
	for _, r := range rejects.mostCommon(8) {
		rejectList = append(rejectList, pyx.Dict{{K: "reason", V: r}, {K: "tokens", V: rejects.n[r]},
			{K: "share", V: dbSmallShare(rejects.n[r], total)}})
	}
	shortList := []any{}
	for _, r := range shorts.mostCommon(-1) {
		shortList = append(shortList, pyx.Dict{{K: "reason", V: r}, {K: "tokens", V: shorts.n[r]}})
	}
	patternList := []any{}
	for _, p := range patterns.mostCommon(8) {
		patternList = append(patternList, pyx.Dict{{K: "pattern", V: p}, {K: "removed_tokens", V: patterns.n[p]}})
	}
	return pyx.Dict{
		{K: "available", V: true}, {K: "empty", V: results == 0}, {K: "window_days", V: windowDays},
		{K: "results", V: results}, {K: "tokens", V: total},
		{K: "gates", V: gates},
		{K: "acted_share", V: dbSmallShare(accs["compressed"].tokens, total)},
		{K: "removed_tokens", V: accs["compressed"].removed},
		{K: "not_eligible_share", V: dbSmallShare(accs["not_read_only"].tokens, total)},
		{K: "top_reject", V: topReject},
		{K: "rejects", V: rejectList},
		{K: "short_reasons", V: shortList},
		{K: "patterns", V: patternList},
	}
}

// ---- pricing tier --------------------------------------------------------------------

// DbSmallPricingTier is pricing._load_pricing_tier() outside a status-bar
// refresh (config_cache.current_tier() is None).
func DbSmallPricingTier(c *dbcore.Ctx) string { return quality.PricingTier(c.Env) }

// DbSmallPricingTierLabel is pricing._pricing_tier_label(tier).
func DbSmallPricingTierLabel(tier string) string {
	if v, ok := dbcore.DbGet(dbcore.PricingTierLabels(), tier); ok {
		return v.(string)
	}
	return "Anthropic API"
}
