//go:build windows

package analytics

// db_sv_core_extra_windows.go: the opportunity and disclosure blocks of the merged view
// (output_waste, cache_drop, stale_reads_reclaimable, progressive_disclosure,
// resume_lean_verified) and the window rates (see db_sv_core_windows.go).

import (
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- _estimate_output_waste ----------------------------------------------------------------

// dbSvCoreOutputWaste mirrors savings._estimate_output_waste(days).
func dbSvCoreOutputWaste(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := func() pyx.JsonObj {
		return pyx.JsonObj{{K: "writes", V: int64(0)}, {K: "edits", V: int64(0)}, {K: "avoidable_writes", V: int64(0)},
			{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "evidence", V: "opportunity"}}
	}
	tools := dbSvCoreSumToolCalls(c, days)
	writes := dbcore.DbPricingPyInt(pyx.PtQGet(tools, "Write", int64(0)))
	edits := dbcore.DbPricingPyInt(pyx.PtQGet(tools, "Edit", int64(0)))
	if writes <= 0 {
		return quality.JsonObjSet(zero(), "edits", edits)
	}
	product := float64(float64(writes) * dbSvCoreFloatEnv(c, "TOKEN_OPTIMIZER_AVOIDABLE_WRITE_FRACTION", 0.3, "0.3"))
	if math.IsNaN(product) || math.IsInf(product, 0) {
		return zero() // int() raises: except Exception
	}
	avoidable := pyx.TruncInt(product)
	if avoidable <= 0 {
		return quality.JsonObjSet(quality.JsonObjSet(zero(), "writes", writes), "edits", edits)
	}
	per := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVOIDABLE_WRITE_TOKENS", 1500)
	tokens := pyx.MulN(pyx.I(avoidable), pyx.I(per))
	rate := dbcore.DbPricingModelOutputRatePerMtok(c, dbcore.DbPricingResolveSessionModel(c, ""))
	return pyx.JsonObj{
		{K: "writes", V: writes},
		{K: "edits", V: edits},
		{K: "avoidable_writes", V: avoidable},
		{K: "tokens_saved", V: tokens.I},
		{K: "cost_saved_usd", V: pyx.RoundN(pyx.DivN(pyx.MulN(tokens, pyx.Fl(rate)), pyx.I(1_000_000)), 4).F},
		{K: "evidence", V: "opportunity"},
	}
}

// dbSvCoreFloatEnv is quality_archive._float_env(key, default) (measure import time).
func dbSvCoreFloatEnv(c *dbcore.DbCtx, key string, def float64, defRepr string) float64 {
	raw := pyx.StripSpace(c.Getenv(key))
	if raw == "" {
		return def
	}
	f, valid, sure := pyx.ParseFloatStr(raw)
	if !sure {
		pyx.PtQFail("db_sv_core_float_env_unsure")
	}
	if !valid {
		c.Warn("[Token Optimizer] Warning: invalid " + key + "=" + pyx.ReprStr(raw) + ", using default " + defRepr)
		return def
	}
	return f
}

// dbSvCoreSumToolCalls mirrors savings._sum_tool_calls(days): {tool: calls} over
// session_activity.tool_calls_json since the cutoff date.
func dbSvCoreSumToolCalls(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	out := pyx.JsonObj{}
	if !settings.SsStructExists(c.TrendsDB) {
		return out
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var rows [][]any
	if dbSvCoreTry(func() {
		if store.ColEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		res, err := db.Query("SELECT tool_calls_json FROM session_activity "+
			"WHERE date >= ? AND tool_calls_json NOT IN ('', '{}') AND tool_calls_json IS NOT NULL", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		rows = res
	}) {
		return out
	}
	for _, r := range rows {
		for _, kv := range store.ColSafeJSONDict(r[0]) {
			n, ok := dbcore.DbPricingIntStrict(kv.V)
			if !ok {
				continue // TypeError / ValueError
			}
			cur, _ := pyx.JsonObjGet(out, kv.K)
			have, _ := cur.(int64)
			out = quality.JsonObjSet(out, kv.K, pyx.AddN(pyx.I(have), pyx.I(n)).I)
		}
	}
	return out
}

// ---- _estimate_cache_drop_savings + large_transcripts.count --------------------------------

// DbSvCoreCacheDropSavings mirrors savings._estimate_cache_drop_savings(days) on the cache
// unit's _cache_ttl_waste_cached(days) result (config_cache.cache_scan_skipped() is False in
// the dashboard build).
func DbSvCoreCacheDropSavings(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := pyx.JsonObj{{K: "drop_sessions", V: int64(0)}, {K: "est_drops", V: int64(0)}, {K: "prefix_tokens", V: int64(0)},
		{K: "rebuilt_tokens", V: int64(0)}, {K: "ttl_seconds", V: nil}, {K: "cost_saved_usd", V: 0.0}, {K: "evidence", V: "opportunity"}}
	health, ok := dbCacheDropCall(c, days)
	if !ok {
		return zero
	}
	rb := pyx.PtQGet(health, "rebuild", nil)
	if !pyx.PtQTruthy(rb) {
		rb = pyx.JsonObj{}
	}
	rebuild, isObj := rb.(pyx.JsonObj)
	if !isObj {
		return zero // .get on a non-dict: AttributeError
	}
	events, ok1 := dbcore.DbPricingIntOrSkip(pyx.PtQGet(rebuild, "events", int64(0)))
	tokens, ok2 := dbcore.DbPricingIntOrSkip(pyx.PtQGet(rebuild, "tokens", int64(0)))
	if !ok1 || !ok2 {
		return zero
	}
	if events <= 0 || tokens <= 0 {
		return zero
	}
	cl := pyx.PtQGet(rebuild, "tokens_by_class", nil)
	if !pyx.PtQTruthy(cl) {
		cl = pyx.JsonObj{}
	}
	classes, isObj := cl.(pyx.JsonObj)
	if !isObj {
		return zero
	}
	writeUSD, ok1 := dbSvCoreFloatOrSkip(pyx.PtQGet(rebuild, "write_usd", 0.0))
	readUSD, ok2 := dbSvCoreFloatOrSkip(pyx.PtQGet(rebuild, "read_instead_usd", 0.0))
	if !ok1 || !ok2 {
		return zero
	}
	byClass := pyx.JsonObj{}
	for _, name := range []string{"cache_write_1h", "cache_write_5m"} {
		n, ok := dbcore.DbPricingIntOrSkip(pyx.PtQGet(classes, name, int64(0)))
		if !ok {
			return zero
		}
		if n > 0 {
			usd := pyx.RoundN(pyx.DivN(pyx.MulN(pyx.Fl(writeUSD), pyx.I(n)), pyx.I(tokens)), 4).F
			byClass = append(byClass, pyx.JsonKV{K: name, V: pyx.JsonObj{{K: "tokens", V: n}, {K: "usd", V: usd}}})
		}
	}
	byClass = append(byClass, pyx.JsonKV{K: "cache_read_instead", V: pyx.JsonObj{{K: "tokens", V: tokens}, {K: "usd", V: pyx.RoundN(pyx.Fl(-readUSD), 4).F}}})
	sessions, ok1 := dbcore.DbPricingIntOrSkip(pyx.PtQGet(rebuild, "sessions", int64(0)))
	cost, ok2 := dbSvCoreFloatOrSkip(pyx.PtQGet(rebuild, "cost_usd", 0.0))
	if !ok1 || !ok2 {
		return zero
	}
	return pyx.JsonObj{
		{K: "drop_sessions", V: sessions},
		{K: "est_drops", V: events},
		{K: "prefix_tokens", V: pyx.Round0(pyx.DivN(pyx.I(tokens), pyx.I(events)))},
		{K: "rebuilt_tokens", V: tokens},
		{K: "ttl_seconds", V: pyx.PtQGet(rebuild, "ttl_seconds", nil)},
		{K: "cost_saved_usd", V: pyx.RoundN(pyx.Fl(cost), 4).F},
		{K: "by_class", V: byClass},
		{K: "rate_basis", V: "observed_turns"},
		{K: "price_basis", V: "api_rates"},
		{K: "unpriced_share", V: 0.0},
		{K: "evidence", V: "opportunity"},
	}
}

// dbSvCoreLargeTranscripts mirrors large_transcripts.count(CLAUDE_DIR, days): transcripts in
// projects/*/*.jsonl over LARGE_BYTES, changed in the window, whose resumable scan is
// unfinished.
func dbSvCoreLargeTranscripts(c *dbcore.DbCtx, days int64) int64 {
	d := days
	if d == 0 {
		d = 30
	}
	cutoff := float64(dbcore.DbEpoch(c.Now()) - float64(max(1, d)*86400))
	root := filepath.Join(c.ClaudeDir, "projects")
	dirs, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	var n int64
	for _, de := range dirs {
		sub := filepath.Join(root, de.Name())
		files, err := os.ReadDir(sub)
		if err != nil {
			continue // not a directory: the glob yields nothing below it
		}
		for _, f := range files {
			if !strings.HasSuffix(strings.ToLower(f.Name()), ".jsonl") { // Windows glob: case-insensitive
				continue
			}
			p := filepath.Join(sub, f.Name())
			st, err := os.Stat(p)
			if err != nil {
				continue
			}
			mtime := float64(st.ModTime().UnixNano()) / 1e9
			if mtime >= cutoff && st.Size() > transcript.LargeBytes && ledger.ColTSIncomplete(p) {
				n++
			}
		}
	}
	return n
}

// ---- _estimate_stale_reads_reclaimable -----------------------------------------------------

// dbSvCoreStaleReads mirrors savings._estimate_stale_reads_reclaimable(days).
func dbSvCoreStaleReads(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := pyx.JsonObj{{K: "tokens", V: int64(0)}, {K: "cost_usd", V: 0.0}, {K: "sessions", V: int64(0)}, {K: "evidence", V: "opportunity"}}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var row []any
	if dbSvCoreTry(func() {
		r, err := db.QueryRow("SELECT COALESCE(SUM(stale_waste_tokens),0), "+
			"COALESCE(SUM(CASE WHEN stale_waste_tokens > 0 THEN 1 ELSE 0 END),0) "+
			"FROM session_log WHERE date >= ?", cutoff)
		if err != nil || r == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		row = r
	}) {
		return zero
	}
	tokens := dbcore.DbPricingPyInt(row[0])
	sessions := dbcore.DbPricingPyInt(row[1])
	if tokens <= 0 {
		return zero
	}
	rate := dbSvCoreWindowInputRate(c, days)
	return pyx.JsonObj{
		{K: "tokens", V: tokens},
		{K: "cost_usd", V: pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(tokens), pyx.Fl(rate)), pyx.I(1_000_000)), 4).F},
		{K: "sessions", V: sessions},
		{K: "evidence", V: "opportunity"},
	}
}

// dbSvCoreWindowInputRate mirrors savings._window_input_rate_per_mtok(days): the fresh-input
// rate weighted by each priced model's share of the window's usage, else the session-model rate.
func dbSvCoreWindowInputRate(c *dbcore.DbCtx, days int64) float64 {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	models := dbcore.DbPricingTierData(c, "").Models
	shares, _ := pyx.PtQGet(dbcore.DbPricingModelMixShares(c, int(days), "", ""), "shares", nil).(pyx.JsonObj)
	weighted, priced := 0.0, 0.0
	for _, kv := range shares {
		key, ok := prices.ColClaudePriceKey(kv.K, models)
		if !ok || key == "" {
			continue
		}
		rate, has := models[key]["input"]
		if !has || !pyx.PtQTruthy(kv.V) {
			continue
		}
		share, st := pyx.FloatAny(kv.V)
		if st != pyx.FloatOK {
			return dbSvCoreCompressionCostPerMtok(c) // except Exception: the fallback
		}
		weighted = float64(weighted + float64(share*rate))
		priced = float64(priced + share)
	}
	if priced > 0 {
		return weighted / priced
	}
	return dbSvCoreCompressionCostPerMtok(c)
}

// dbSvCoreCompressionCostPerMtok mirrors savings._estimate_compression_cost_per_mtok(None): the
// session model's input rate, else Sonnet's, else 3.0.
func dbSvCoreCompressionCostPerMtok(c *dbcore.DbCtx) float64 {
	defer dbcore.DbGuard(dbcore.DbSvCoreGuard)
	models := dbcore.DbPricingTierData(c, "").Models
	card := models[dbcore.DbPricingResolveSessionModel(c, "")]
	if len(card) == 0 {
		card = models["sonnet"]
	}
	if v, ok := card["input"]; ok {
		return v
	}
	return 3.0
}

// ---- _progressive_disclosure_summary -------------------------------------------------------

// dbSvCoreProgressive mirrors savings._progressive_disclosure_summary(days).
func dbSvCoreProgressive(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	out := pyx.JsonObj{{K: "archived", V: int64(0)}, {K: "reexpanded", V: int64(0)}, {K: "net_collapsed_tokens", V: int64(0)},
		{K: "full_bash_fetches", V: int64(0)}, {K: "full_bash_tokens", V: int64(0)}}
	if !settings.SsStructExists(c.TrendsDB) {
		return out
	}
	cutoff := DbSvCoreCutoffISO(c, days)
	db := dbSvCoreDB(c)
	var rows, reRows [][]any
	var fullN, fullTok int64
	if dbSvCoreTry(func() {
		counted := store.ColCountedTable(db, "savings_events")
		var err error
		rows, err = db.Query("SELECT event_type, COUNT(*), COALESCE(SUM(tokens_saved),0) "+
			"FROM "+counted+" WHERE timestamp >= ? "+
			"AND event_type IN ('tool_archive','tool_archive_reexpand') GROUP BY event_type", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		reRows, err = db.Query("SELECT detail, tokens_saved, session_id, timestamp FROM "+counted+
			" WHERE timestamp >= ? AND event_type = 'tool_archive_reexpand'", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		fullN, fullTok = dbSvCoreFullBashFetchTotals(c, db, cutoff, reRows)
	}) {
		return out
	}
	var archN, archTok, reTok int64
	for _, r := range rows {
		et, _ := r[0].(string)
		n, tok := dbcore.DbPricingPyInt(r[1]), dbcore.DbPricingPyInt(r[2])
		switch et {
		case "tool_archive":
			archN, archTok = n, tok
		case "tool_archive_reexpand":
			reTok = tok
		}
	}
	firsts := map[string]bool{}
	for _, r := range reRows {
		d, ok := dbSvCoreDetail(r[0])
		if ok && pyx.StripSpace(d) != "" {
			firsts[strings.SplitN(d, " ", 2)[0]] = true
		}
	}
	out = quality.JsonObjSet(out, "archived", archN)
	out = quality.JsonObjSet(out, "reexpanded", int64(len(firsts)))
	out = quality.JsonObjSet(out, "full_bash_fetches", fullN)
	out = quality.JsonObjSet(out, "full_bash_tokens", fullTok)
	return quality.JsonObjSet(out, "net_collapsed_tokens", max(0, pyx.SubN(pyx.I(archTok), pyx.I(reTok)).I))
}

// dbSvCoreDetail is a truthy str detail (ok=false for a falsy one); a truthy non-str would
// raise AttributeError / TypeError outside every except clause.
func dbSvCoreDetail(v any) (string, bool) {
	if !dbcore.DbPricingSQLTruthy(v) {
		return "", false
	}
	s, isStr := v.(string)
	if !isStr {
		pyx.PtQFail("db_sv_core_reexpand_detail_type")
	}
	return s, true
}

// dbSvCoreFullBashFetchTotals mirrors savings_story.full_bash_fetch_totals(conn, cutoff,
// legacy_rows, _is_fixture_session_id, SNAPSHOT_DIR) -> (count, tokens).
func dbSvCoreFullBashFetchTotals(c *dbcore.DbCtx, db *platform.SqlDB, cutoff string, legacyRows [][]any) (int64, int64) {
	exists, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='archive_full_fetches'")
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	var fetched [][]any
	if exists != nil {
		all, err := db.Query("SELECT timestamp, session_id, tool_use_id, tokens FROM archive_full_fetches WHERE timestamp >= ?", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		for _, r := range all {
			sid, isStr := r[1].(string)
			if !isStr {
				pyx.PtQFail("db_sv_core_fetch_session_type")
			}
			if !collect.ColTBIsFixture(sid) {
				fetched = append(fetched, r)
			}
		}
	}
	first := map[[2]string]string{}
	var count, tokens int64
	for _, r := range fetched {
		ts, ok1 := r[0].(string)
		key, ok2 := r[2].(string)
		if !ok1 || !ok2 {
			pyx.PtQFail("db_sv_core_fetch_row_type")
		}
		pair := [2]string{r[1].(string), key}
		if cur, in := first[pair]; !in || ts < cur {
			first[pair] = ts
		}
		n, ok := dbcore.DbPricingIntStrict(r[3])
		if !ok {
			pyx.PtQFail("db_sv_core_fetch_tokens_type") // int(row[3]) raises outside the except clauses
		}
		count++
		tokens = pyx.AddN(pyx.I(tokens), pyx.I(n)).I
	}
	beforeNew := func(ts any, pair [2]string) bool {
		firstTS, in := first[pair]
		if !in {
			return true
		}
		s, isStr := ts.(string)
		if !isStr {
			return false // fromisoformat(non-str): TypeError
		}
		a, st := quality.IsoEpoch(c.Env, s, true)
		if st == quality.PtQISOUnsure {
			pyx.PtQFail("db_sv_core_fetch_timestamp_unsure")
		}
		if st != quality.PtQISOOK {
			return false
		}
		b, st := quality.IsoEpoch(c.Env, firstTS, true)
		if st == quality.PtQISOUnsure {
			pyx.PtQFail("db_sv_core_fetch_timestamp_unsure")
		}
		if st != quality.PtQISOOK {
			return false
		}
		return a+2 < b
	}
	for _, r := range legacyRows {
		detail, ok := dbSvCoreDetail(r[0])
		if !ok || !strings.Contains(detail, " (Bash)") || strings.Contains(detail, " chars ") {
			continue
		}
		key := strings.SplitN(detail, " ", 2)[0]
		session, ok := dbSvCoreVerifiedFull(c, r[2], key)
		if !ok || !beforeNew(r[3], [2]string{session, key}) {
			continue
		}
		n := dbcore.DbPricingPyInt(r[1]) // int(tokens or 0): a raise escapes every except clause
		count++
		tokens = pyx.AddN(pyx.I(tokens), pyx.I(n)).I
	}
	return count, tokens
}

// dbSvCoreVerifiedFull is full_bash_fetch_totals' verified_full(session, key): the archived
// result is a Bash output that was stored whole.
func dbSvCoreVerifiedFull(c *dbcore.DbCtx, session any, key string) (string, bool) {
	if c.SnapshotDir == "" || !dbcore.DbPricingSQLTruthy(session) {
		return "", false
	}
	s, isStr := session.(string)
	if !isStr {
		pyx.PtQFail("db_sv_core_reexpand_session_type") // Path(non-str): TypeError
	}
	if !dbSvCorePathNameIs(s) || !dbSvCorePathNameIs(key) {
		return s, false
	}
	f := platform.PtQReadJSON(filepath.Join(c.SnapshotDir, "tool-archive", s, key+".json"), false)
	if f.State != platform.JsonFileOK {
		return s, false // OSError / ValueError
	}
	item, isObj := f.V.(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("db_sv_core_tool_archive_not_a_dict") // .get: AttributeError, not caught
	}
	name, _ := pyx.JsonObjGet(item, "tool_name")
	trunc, has := pyx.JsonObjGet(item, "truncated")
	b, isBool := trunc.(bool)
	return s, name == "Bash" && has && isBool && !b
}

// dbSvCorePathNameIs is Path(s).name == s (a Windows path).
func dbSvCorePathNameIs(s string) bool {
	switch {
	case s == "":
		return true // Path("").name == ""
	case s == ".", strings.ContainsAny(s, `/\`), len(s) >= 2 && s[1] == ':':
		return false
	case strings.Contains(s, ":"):
		pyx.PtQFail("db_sv_core_archive_name_colon")
	}
	return true
}

// ---- lean_resume_carry.verified_summary ----------------------------------------------------

// dbSvCoreVerifiedLean mirrors lean_resume_carry.verified_summary(days, since)
// (db_gap_lean_windows.go); None when it raises.
func dbSvCoreVerifiedLean(c *dbcore.DbCtx, days int64, since string) any {
	return dbGapLeanVerified(c, days, since)
}
