//go:build windows

package main

// db_sv_core_extra_windows.go: the opportunity and disclosure blocks of the merged view
// (output_waste, cache_drop, stale_reads_reclaimable, progressive_disclosure,
// resume_lean_verified) and the window rates (see db_sv_core_windows.go).

import (
	"math"
	"os"
	"path/filepath"
	"strings"
)

// ---- _estimate_output_waste ----------------------------------------------------------------

// dbSvCoreOutputWaste mirrors savings._estimate_output_waste(days).
func dbSvCoreOutputWaste(c *dbCtx, days int64) pyObj {
	zero := func() pyObj {
		return pyObj{{"writes", int64(0)}, {"edits", int64(0)}, {"avoidable_writes", int64(0)},
			{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"evidence", "opportunity"}}
	}
	tools := dbSvCoreSumToolCalls(c, days)
	writes := dbPricingPyInt(ptQGet(tools, "Write", int64(0)))
	edits := dbPricingPyInt(ptQGet(tools, "Edit", int64(0)))
	if writes <= 0 {
		return pyObjSet(zero(), "edits", edits)
	}
	product := float64(float64(writes) * dbSvCoreFloatEnv(c, "TOKEN_OPTIMIZER_AVOIDABLE_WRITE_FRACTION", 0.3, "0.3"))
	if math.IsNaN(product) || math.IsInf(product, 0) {
		return zero() // int() raises: except Exception
	}
	avoidable := pyTruncInt(product)
	if avoidable <= 0 {
		return pyObjSet(pyObjSet(zero(), "writes", writes), "edits", edits)
	}
	per := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVOIDABLE_WRITE_TOKENS", 1500)
	tokens := pyMulN(pyI(avoidable), pyI(per))
	rate := dbPricingModelOutputRatePerMtok(c, dbPricingResolveSessionModel(c, ""))
	return pyObj{
		{"writes", writes},
		{"edits", edits},
		{"avoidable_writes", avoidable},
		{"tokens_saved", tokens.i},
		{"cost_saved_usd", pyRoundN(pyDivN(pyMulN(tokens, pyFl(rate)), pyI(1_000_000)), 4).f},
		{"evidence", "opportunity"},
	}
}

// dbSvCoreFloatEnv is quality_archive._float_env(key, default) (measure import time).
func dbSvCoreFloatEnv(c *dbCtx, key string, def float64, defRepr string) float64 {
	raw := pyStrip(c.Getenv(key))
	if raw == "" {
		return def
	}
	f, valid, sure := pyParseFloatStr(raw)
	if !sure {
		ptQFail("db_sv_core_float_env_unsure")
	}
	if !valid {
		c.Warn("[Token Optimizer] Warning: invalid " + key + "=" + pyReprStr(raw) + ", using default " + defRepr)
		return def
	}
	return f
}

// dbSvCoreSumToolCalls mirrors savings._sum_tool_calls(days): {tool: calls} over
// session_activity.tool_calls_json since the cutoff date.
func dbSvCoreSumToolCalls(c *dbCtx, days int64) pyObj {
	out := pyObj{}
	if !ssStructExists(c.TrendsDB) {
		return out
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var rows [][]any
	if dbSvCoreTry(func() {
		if colEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		res, err := db.query("SELECT tool_calls_json FROM session_activity "+
			"WHERE date >= ? AND tool_calls_json NOT IN ('', '{}') AND tool_calls_json IS NOT NULL", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		rows = res
	}) {
		return out
	}
	for _, r := range rows {
		for _, kv := range colSafeJSONDict(r[0]) {
			n, ok := dbPricingIntStrict(kv.v)
			if !ok {
				continue // TypeError / ValueError
			}
			cur, _ := pyObjGet(out, kv.k)
			have, _ := cur.(int64)
			out = pyObjSet(out, kv.k, pyAddN(pyI(have), pyI(n)).i)
		}
	}
	return out
}

// ---- _estimate_cache_drop_savings + large_transcripts.count --------------------------------

// dbSvCoreCacheDropSavings mirrors savings._estimate_cache_drop_savings(days) on the cache
// unit's _cache_ttl_waste_cached(days) result (config_cache.cache_scan_skipped() is False in
// the dashboard build).
func dbSvCoreCacheDropSavings(c *dbCtx, days int64) pyObj {
	zero := pyObj{{"drop_sessions", int64(0)}, {"est_drops", int64(0)}, {"prefix_tokens", int64(0)},
		{"rebuilt_tokens", int64(0)}, {"ttl_seconds", nil}, {"cost_saved_usd", 0.0}, {"evidence", "opportunity"}}
	health, ok := dbCacheDropCall(c, days)
	if !ok {
		return zero
	}
	rb := ptQGet(health, "rebuild", nil)
	if !ptQTruthy(rb) {
		rb = pyObj{}
	}
	rebuild, isObj := rb.(pyObj)
	if !isObj {
		return zero // .get on a non-dict: AttributeError
	}
	events, ok1 := dbPricingIntOrSkip(ptQGet(rebuild, "events", int64(0)))
	tokens, ok2 := dbPricingIntOrSkip(ptQGet(rebuild, "tokens", int64(0)))
	if !ok1 || !ok2 {
		return zero
	}
	if events <= 0 || tokens <= 0 {
		return zero
	}
	cl := ptQGet(rebuild, "tokens_by_class", nil)
	if !ptQTruthy(cl) {
		cl = pyObj{}
	}
	classes, isObj := cl.(pyObj)
	if !isObj {
		return zero
	}
	writeUSD, ok1 := dbSvCoreFloatOrSkip(ptQGet(rebuild, "write_usd", 0.0))
	readUSD, ok2 := dbSvCoreFloatOrSkip(ptQGet(rebuild, "read_instead_usd", 0.0))
	if !ok1 || !ok2 {
		return zero
	}
	byClass := pyObj{}
	for _, name := range []string{"cache_write_1h", "cache_write_5m"} {
		n, ok := dbPricingIntOrSkip(ptQGet(classes, name, int64(0)))
		if !ok {
			return zero
		}
		if n > 0 {
			usd := pyRoundN(pyDivN(pyMulN(pyFl(writeUSD), pyI(n)), pyI(tokens)), 4).f
			byClass = append(byClass, pyKV{name, pyObj{{"tokens", n}, {"usd", usd}}})
		}
	}
	byClass = append(byClass, pyKV{"cache_read_instead", pyObj{{"tokens", tokens}, {"usd", pyRoundN(pyFl(-readUSD), 4).f}}})
	sessions, ok1 := dbPricingIntOrSkip(ptQGet(rebuild, "sessions", int64(0)))
	cost, ok2 := dbSvCoreFloatOrSkip(ptQGet(rebuild, "cost_usd", 0.0))
	if !ok1 || !ok2 {
		return zero
	}
	return pyObj{
		{"drop_sessions", sessions},
		{"est_drops", events},
		{"prefix_tokens", pyRound0(pyDivN(pyI(tokens), pyI(events)))},
		{"rebuilt_tokens", tokens},
		{"ttl_seconds", ptQGet(rebuild, "ttl_seconds", nil)},
		{"cost_saved_usd", pyRoundN(pyFl(cost), 4).f},
		{"by_class", byClass},
		{"rate_basis", "observed_turns"},
		{"price_basis", "api_rates"},
		{"unpriced_share", 0.0},
		{"evidence", "opportunity"},
	}
}

// dbSvCoreLargeTranscripts mirrors large_transcripts.count(CLAUDE_DIR, days): transcripts in
// projects/*/*.jsonl over LARGE_BYTES, changed in the window, whose resumable scan is
// unfinished.
func dbSvCoreLargeTranscripts(c *dbCtx, days int64) int64 {
	d := days
	if d == 0 {
		d = 30
	}
	cutoff := float64(dbEpoch(c.Now()) - float64(max(1, d)*86400))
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
			if mtime >= cutoff && st.Size() > largeBytes && colTSIncomplete(p) {
				n++
			}
		}
	}
	return n
}

// ---- _estimate_stale_reads_reclaimable -----------------------------------------------------

// dbSvCoreStaleReads mirrors savings._estimate_stale_reads_reclaimable(days).
func dbSvCoreStaleReads(c *dbCtx, days int64) pyObj {
	zero := pyObj{{"tokens", int64(0)}, {"cost_usd", 0.0}, {"sessions", int64(0)}, {"evidence", "opportunity"}}
	if !ssStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var row []any
	if dbSvCoreTry(func() {
		r, err := db.queryRow("SELECT COALESCE(SUM(stale_waste_tokens),0), "+
			"COALESCE(SUM(CASE WHEN stale_waste_tokens > 0 THEN 1 ELSE 0 END),0) "+
			"FROM session_log WHERE date >= ?", cutoff)
		if err != nil || r == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		row = r
	}) {
		return zero
	}
	tokens := dbPricingPyInt(row[0])
	sessions := dbPricingPyInt(row[1])
	if tokens <= 0 {
		return zero
	}
	rate := dbSvCoreWindowInputRate(c, days)
	return pyObj{
		{"tokens", tokens},
		{"cost_usd", pyRoundN(pyDivN(pyMulN(pyI(tokens), pyFl(rate)), pyI(1_000_000)), 4).f},
		{"sessions", sessions},
		{"evidence", "opportunity"},
	}
}

// dbSvCoreWindowInputRate mirrors savings._window_input_rate_per_mtok(days): the fresh-input
// rate weighted by each priced model's share of the window's usage, else the session-model rate.
func dbSvCoreWindowInputRate(c *dbCtx, days int64) float64 {
	defer dbSvCoreGuard()
	models := dbPricingTierData(c, "").models
	shares, _ := ptQGet(dbPricingModelMixShares(c, int(days), "", ""), "shares", nil).(pyObj)
	weighted, priced := 0.0, 0.0
	for _, kv := range shares {
		key, ok := colClaudePriceKey(kv.k, models)
		if !ok || key == "" {
			continue
		}
		rate, has := models[key]["input"]
		if !has || !ptQTruthy(kv.v) {
			continue
		}
		share, st := pyFloatAny(kv.v)
		if st != pyFloatOK {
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
func dbSvCoreCompressionCostPerMtok(c *dbCtx) float64 {
	defer dbSvCoreGuard()
	models := dbPricingTierData(c, "").models
	card := models[dbPricingResolveSessionModel(c, "")]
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
func dbSvCoreProgressive(c *dbCtx, days int64) pyObj {
	out := pyObj{{"archived", int64(0)}, {"reexpanded", int64(0)}, {"net_collapsed_tokens", int64(0)},
		{"full_bash_fetches", int64(0)}, {"full_bash_tokens", int64(0)}}
	if !ssStructExists(c.TrendsDB) {
		return out
	}
	cutoff := dbSvCoreCutoffISO(c, days)
	db := dbSvCoreDB(c)
	var rows, reRows [][]any
	var fullN, fullTok int64
	if dbSvCoreTry(func() {
		counted := colCountedTable(db, "savings_events")
		var err error
		rows, err = db.query("SELECT event_type, COUNT(*), COALESCE(SUM(tokens_saved),0) "+
			"FROM "+counted+" WHERE timestamp >= ? "+
			"AND event_type IN ('tool_archive','tool_archive_reexpand') GROUP BY event_type", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		reRows, err = db.query("SELECT detail, tokens_saved, session_id, timestamp FROM "+counted+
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
		n, tok := dbPricingPyInt(r[1]), dbPricingPyInt(r[2])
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
		if ok && pyStrip(d) != "" {
			firsts[strings.SplitN(d, " ", 2)[0]] = true
		}
	}
	out = pyObjSet(out, "archived", archN)
	out = pyObjSet(out, "reexpanded", int64(len(firsts)))
	out = pyObjSet(out, "full_bash_fetches", fullN)
	out = pyObjSet(out, "full_bash_tokens", fullTok)
	return pyObjSet(out, "net_collapsed_tokens", max(0, pySubN(pyI(archTok), pyI(reTok)).i))
}

// dbSvCoreDetail is a truthy str detail (ok=false for a falsy one); a truthy non-str would
// raise AttributeError / TypeError outside every except clause.
func dbSvCoreDetail(v any) (string, bool) {
	if !dbPricingSQLTruthy(v) {
		return "", false
	}
	s, isStr := v.(string)
	if !isStr {
		ptQFail("db_sv_core_reexpand_detail_type")
	}
	return s, true
}

// dbSvCoreFullBashFetchTotals mirrors savings_story.full_bash_fetch_totals(conn, cutoff,
// legacy_rows, _is_fixture_session_id, SNAPSHOT_DIR) -> (count, tokens).
func dbSvCoreFullBashFetchTotals(c *dbCtx, db *pyDB, cutoff string, legacyRows [][]any) (int64, int64) {
	exists, err := db.queryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='archive_full_fetches'")
	if err != nil {
		dbSvCoreThrow("sqlite3.Error")
	}
	var fetched [][]any
	if exists != nil {
		all, err := db.query("SELECT timestamp, session_id, tool_use_id, tokens FROM archive_full_fetches WHERE timestamp >= ?", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		for _, r := range all {
			sid, isStr := r[1].(string)
			if !isStr {
				ptQFail("db_sv_core_fetch_session_type")
			}
			if !colTBIsFixture(sid) {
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
			ptQFail("db_sv_core_fetch_row_type")
		}
		pair := [2]string{r[1].(string), key}
		if cur, in := first[pair]; !in || ts < cur {
			first[pair] = ts
		}
		n, ok := dbPricingIntStrict(r[3])
		if !ok {
			ptQFail("db_sv_core_fetch_tokens_type") // int(row[3]) raises outside the except clauses
		}
		count++
		tokens = pyAddN(pyI(tokens), pyI(n)).i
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
		a, st := c.Env.isoEpoch(s, true)
		if st == ptQISOUnsure {
			ptQFail("db_sv_core_fetch_timestamp_unsure")
		}
		if st != ptQISOOK {
			return false
		}
		b, st := c.Env.isoEpoch(firstTS, true)
		if st == ptQISOUnsure {
			ptQFail("db_sv_core_fetch_timestamp_unsure")
		}
		if st != ptQISOOK {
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
		n := dbPricingPyInt(r[1]) // int(tokens or 0): a raise escapes every except clause
		count++
		tokens = pyAddN(pyI(tokens), pyI(n)).i
	}
	return count, tokens
}

// dbSvCoreVerifiedFull is full_bash_fetch_totals' verified_full(session, key): the archived
// result is a Bash output that was stored whole.
func dbSvCoreVerifiedFull(c *dbCtx, session any, key string) (string, bool) {
	if c.SnapshotDir == "" || !dbPricingSQLTruthy(session) {
		return "", false
	}
	s, isStr := session.(string)
	if !isStr {
		ptQFail("db_sv_core_reexpand_session_type") // Path(non-str): TypeError
	}
	if !dbSvCorePathNameIs(s) || !dbSvCorePathNameIs(key) {
		return s, false
	}
	f := ptQReadJSON(filepath.Join(c.SnapshotDir, "tool-archive", s, key+".json"), false)
	if f.state != ptQFileOK {
		return s, false // OSError / ValueError
	}
	item, isObj := f.v.(pyObj)
	if !isObj {
		ptQFail("db_sv_core_tool_archive_not_a_dict") // .get: AttributeError, not caught
	}
	name, _ := pyObjGet(item, "tool_name")
	trunc, has := pyObjGet(item, "truncated")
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
		ptQFail("db_sv_core_archive_name_colon")
	}
	return true
}

// ---- lean_resume_carry.verified_summary ----------------------------------------------------

// dbSvCoreVerifiedLean mirrors lean_resume_carry.verified_summary(days, since) when no
// resume_lean event is in the window (its scoring is not ported); None when the read raises.
func dbSvCoreVerifiedLean(c *dbCtx, days int64, since string) any {
	cutoff := since
	if cutoff == "" {
		d := days
		if d == 0 {
			d = 30
		}
		cutoff = dbSvCoreCutoffISO(c, d)
	}
	db := dbSvCoreDB(c)
	var n int64
	if dbSvCoreTry(func() {
		r, err := db.queryRow("SELECT COUNT(*) FROM savings_events WHERE event_type = ? AND timestamp >= ?",
			"resume_lean", cutoff)
		if err != nil || r == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		n, _ = r[0].(int64)
	}) {
		return nil
	}
	if n > 0 {
		ptQFail("db_sv_core_resume_lean_verified_events")
	}
	return pyObj{{"events", int64(0)}, {"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"evidence", "estimated"}}
}
