package main

// db_pricing_db.go: the trends.db readers of the shared pricing layer (see
// db_pricing_core.go). Python opens its own connection through _init_trends_db (which
// would migrate an old schema); these read the build's read-only connection (c.DB())
// with the connection-local session_activity / counted views, and degrade exactly where
// Python's except clauses do.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/pricing.py: _session_mix_class_terms, _session_model_reprice, _model_mix_shares,
//	  _session_output_fraction, _bucket_int, _add_routing_buckets, _routing_pending_sessions,
//	  _routing_usage_by_model, _earliest_model_mix, _pretool_baseline_mix
//	_measure/savings.py: _session_token_vector
//	_measure/counted_cap.py: reexpand_type
//	measure.py: _REPRICE_SKIP_EVENT_TYPES, _EVENT_RATE_CLASS, _REPRICE_SQL, UNDATED_USAGE_KEY,
//	  _USAGE_PARSER_VERSION, _ROUTING_BILLABLE_CLASSES, _BASELINE_OPUS_SHARE

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	dbPricingUndatedKey         = "undated"     // measure.UNDATED_USAGE_KEY
	dbPricingUsageParserVer     = 3             // measure._USAGE_PARSER_VERSION
	dbPricingRepriceSkipType    = "resume_lean" // measure._REPRICE_SKIP_EVENT_TYPES
	dbPricingRepriceRateDefault = "fresh_input" // _EVENT_RATE_CLASS.get(event_type, "fresh_input")
)

// measure._EVENT_RATE_CLASS
var dbPricingEventRateClass = map[string]string{
	"verbosity_steer_measured": "output", "verbosity_steer": "output", "keepwarm": "cache_create_1h",
}

// measure._ROUTING_BILLABLE_CLASSES
var dbPricingBillableClasses = []string{"fresh_input", "cache_create_5m", "cache_create_1h", "output", "unsplit"}

// dbPricingCutoff is `str(since)[:10] if since else (datetime.now() - timedelta(days=days)).strftime("%Y-%m-%d")`
// (since "" = None).
func dbPricingCutoff(c *dbCtx, days int, since string) string {
	if since != "" {
		return pyHead(since, 10)
	}
	return dbDate(c.Now(), c.Loc).AddDate(0, 0, -days).Format("2006-01-02")
}

// dbPricingNullable is a "" = None string as a SQL parameter.
func dbPricingNullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// dbPricingColumns is {r[1] for r in conn.execute(f"PRAGMA table_info({table})")}.
func dbPricingColumns(db *pyDB, table string) (map[string]bool, error) {
	rows, err := db.query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for _, r := range rows {
		if n, ok := r[1].(string); ok {
			cols[n] = true
		}
	}
	return cols, nil
}

// dbPricingSQLText is a TEXT cell; anything else (a number or blob where Python would
// compare or slice a str) is handed off. ok=false for NULL.
func dbPricingSQLText(v any, what string) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		return x, true
	}
	ptQFail("db_pricing_" + what + "_not_text")
	return "", false
}

// ---- _session_mix_class_terms --------------------------------------------------------------------

// dbPricingMixTerm is one (share, usd_per_mtok) term.
type dbPricingMixTerm struct{ Share, Rate float64 }

// dbPricingSessionMixClassTerms mirrors pricing._session_mix_class_terms(rate_class,
// *model_usage_blobs) -> (terms, unpriced_share) | None (ok=false). blobs are SQL cells
// (model_usage_json, all_model_usage_json); the first that parses to a non-empty dict wins.
func dbPricingSessionMixClassTerms(c *dbCtx, rateClass string, blobs ...any) ([]dbPricingMixTerm, float64, bool) {
	var raw pyObj
	for _, blob := range blobs {
		if !dbPricingSQLTruthy(blob) {
			continue
		}
		s, ok := blob.(string)
		if !ok {
			if _, isBlob := blob.([]byte); isBlob {
				ptQFail("db_pricing_model_usage_blob")
			}
			continue // json.loads(int / float): TypeError, caught
		}
		v, err := pyJSONLoads(s)
		if err == errPyJSONUnsure {
			ptQFail("db_pricing_model_usage_json_unsure")
		}
		if d, isDict := v.(pyObj); err == nil && isDict && len(d) > 0 {
			raw = d
			break
		}
	}
	if raw == nil {
		return nil, 0, false
	}
	total := 0.0
	var keys []string
	weights := map[string]float64{}
	for _, kv := range raw {
		val, st := pyFloatAny(kv.v)
		if st != pyFloatOK {
			continue
		}
		if val <= 0 || strings.HasPrefix(kv.k, "<") {
			continue
		}
		if _, seen := weights[kv.k]; !seen {
			keys = append(keys, kv.k)
		}
		weights[kv.k] = float64(weights[kv.k] + val)
		total = float64(total + val)
	}
	if total <= 0 {
		return nil, 0, false
	}
	var terms []dbPricingMixTerm
	priced := 0.0
	for _, k := range keys {
		rates := dbPricingClassRates(c, k)
		if r := rates[rateClass]; r != 0 {
			terms = append(terms, dbPricingMixTerm{float64(weights[k] / total), r})
			priced = float64(priced + weights[k])
		}
	}
	return terms, pyMaxN(pyFl(0), pyFl(float64(1.0-float64(priced/total)))).f, true
}

// ---- _session_model_reprice -----------------------------------------------------------------------

// dbPricingRepriceDelta is one entry of the deltas dict: key event_type, or (day, event_type)
// with by_day.
type dbPricingRepriceDelta struct {
	Day, EventType string
	USD            float64
}

// dbPricingReprice is the (deltas, repriced_tokens, unmeasured_tokens) tuple of
// _session_model_reprice plus unpriced_out["tokens"] (HasUnpriced: the key was set).
type dbPricingReprice struct {
	Deltas      []dbPricingRepriceDelta // dict insertion order
	Repriced    int64
	Unmeasured  int64
	Unpriced    pyNum
	HasUnpriced bool
}

// dbPricingReexpandType mirrors counted_cap.reexpand_type(alias) -> SQL expression.
func dbPricingReexpandType(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	detail, kind := prefix+"detail", prefix+"event_type"
	return "CASE WHEN " + kind + "='tool_archive_reexpand' AND " +
		"(instr(coalesce(" + detail + ",''), ' (Bash)') > 0 OR " +
		"(length(substr(coalesce(" + detail + ",''),1,16))=16 AND " +
		"substr(" + detail + ",1,16) NOT GLOB '*[^0-9a-f]*' AND " +
		"(length(" + detail + ")=16 OR (substr(" + detail + ",17,1)=' ' AND instr(" + detail + ", ' (')=0)))) " +
		"THEN 'bash_archive_reexpand' ELSE " + kind + " END"
}

// dbPricingRepriceSQL is measure._REPRICE_SQL[(table, has_mu, has_amu, by_day, scoped, has_model)].
func dbPricingRepriceSQL(table string, hasMU, hasAMU, byDay, scoped, hasModel bool) string {
	pick := func(b bool, yes, no string) string {
		if b {
			return yes
		}
		return no
	}
	return "SELECT " + pick(byDay, "substr(e.timestamp, 1, 10)", "NULL") + ", " + dbPricingReexpandType("e") +
		", SUM(e.tokens_saved), SUM(e.cost_saved_usd), " + pick(hasMU, "s.model_usage_json", "NULL") + ", " +
		pick(hasAMU, "s.all_model_usage_json", "NULL") + ", " + pick(hasModel, "e.model", "NULL") + " " +
		"FROM " + table + " e " +
		"LEFT JOIN session_log s ON e.session_uuid = s.session_uuid " +
		"WHERE e.timestamp >= ? " + pick(scoped, "AND (e.session_uuid = ? OR (e.session_uuid IS NULL AND e.session_id = ?)) ", "") +
		"GROUP BY 1, 2, e.session_uuid, 7"
}

// dbPricingSessionModelReprice mirrors pricing._session_model_reprice(conn, cutoff,
// session_uuid=None, by_day=None, unpriced_out=None) on the caller's connection
// (sessionUUID nil = None; the unpriced_out dict is the result's Unpriced/HasUnpriced).
func dbPricingSessionModelReprice(c *dbCtx, db *pyDB, cutoff string, sessionUUID *string, byDay bool) dbPricingReprice {
	defer dbPricingGuard()
	out := dbPricingReprice{Unpriced: pyI(0)}
	seCols, err := dbPricingColumns(db, "savings_events")
	if err != nil {
		return out
	}
	slCols, err := dbPricingColumns(db, "session_log")
	if err != nil || !seCols["session_uuid"] || !slCols["session_uuid"] {
		return out
	}
	params := []any{cutoff}
	if sessionUUID != nil {
		params = append(params, *sessionUUID, *sessionUUID)
	}
	sql := dbPricingRepriceSQL(colCountedTable(db, "savings_events"), slCols["model_usage_json"],
		slCols["all_model_usage_json"], byDay, sessionUUID != nil, seCols["model"])
	rows, err := db.query(sql, params...)
	if err != nil {
		return out
	}
	index := map[[2]string]int{}
	add := func(day, eventType string, v float64) {
		k := [2]string{day, eventType}
		if i, ok := index[k]; ok {
			out.Deltas[i].USD = float64(out.Deltas[i].USD + v)
			return
		}
		index[k] = len(out.Deltas)
		out.Deltas = append(out.Deltas, dbPricingRepriceDelta{day, eventType, float64(0.0 + v)})
	}
	addUnpriced := func(n pyNum) {
		out.Unpriced, out.HasUnpriced = pyAddN(out.Unpriced, n), true
	}
	for _, r := range rows {
		if r[1] == dbPricingRepriceSkipType {
			continue
		}
		tok, ok := dbPricingIntOrSkip(r[2])
		if !ok || tok <= 0 {
			continue
		}
		eventType, ok := dbPricingSQLText(r[1], "reprice_event_type")
		if !ok {
			ptQFail("db_pricing_reprice_event_type_null") // a None dict key: not reproduced
		}
		day := ""
		if byDay {
			if day, ok = dbPricingSQLText(r[0], "reprice_day"); !ok {
				ptQFail("db_pricing_reprice_day_null")
			}
		}
		cost := 0.0
		if dbPricingSQLTruthy(r[3]) {
			f, st := pyFloatAny(r[3])
			if st != pyFloatOK {
				ptQFail("db_pricing_reprice_cost")
			}
			cost = f
		}
		rateClass, known := dbPricingEventRateClass[eventType]
		if !known {
			rateClass = dbPricingRepriceRateDefault
		}
		terms, unpricedShare, has := dbPricingSessionMixClassTerms(c, rateClass, r[4], r[5])
		if !has && dbPricingStoredModelIsUnpriced(c, r[6]) {
			if cost != 0 {
				add(day, eventType, -cost)
			}
			addUnpriced(pyI(tok))
			continue
		}
		if !has {
			out.Unmeasured = pyAddN(pyI(out.Unmeasured), pyI(tok)).i
			continue
		}
		products := make([]pyNum, len(terms))
		for i, t := range terms {
			products[i] = pyFl(float64(t.Share * t.Rate))
		}
		newCost := pyDivN(pyMulN(pySumN(products...), pyI(tok)), pyFl(1_000_000.0)).f
		delta := float64(newCost - cost)
		if unpricedShare > 0 {
			addUnpriced(pyMulN(pyI(tok), pyFl(unpricedShare)))
		}
		if delta != 0 {
			add(day, eventType, delta)
		}
		out.Repriced = pyAddN(pyI(out.Repriced), pyI(tok)).i
	}
	return out
}

// ---- model mix -----------------------------------------------------------------------------------

// dbPricingModelMixShares mirrors pricing._model_mix_shares(days=14, since=None, *, until=None) ->
// {"shares": {model: share}, "total_tokens": int, "days": days[, "activity_coverage": {...}]}
// (since / until "" = None).
func dbPricingModelMixShares(c *dbCtx, days int, since, until string) pyObj {
	defer dbPricingGuard()
	out := pyObj{{"shares", pyObj{}}, {"total_tokens", int64(0)}, {"days", int64(days)}}
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return out
	}
	cov, err := ssStructActivityCoverage(db)
	if err != nil {
		return out
	}
	out = append(out, pyKV{"activity_coverage", cov})
	rows, err := db.query("SELECT model, COALESCE(SUM(total_tokens),0) FROM model_daily "+
		"WHERE date >= ? AND (? IS NULL OR date < ?) GROUP BY model", cutoff, dbPricingNullable(until), dbPricingNullable(until))
	if err != nil {
		return out
	}
	shares, total, ok := dbPricingShares(rows)
	if !ok {
		return out
	}
	dbPricingSetKey(&out, "shares", shares)
	dbPricingSetKey(&out, "total_tokens", total)
	return out
}

// dbPricingShares is the shared tail of _model_mix_shares / _earliest_model_mix over
// (model, SUM(total_tokens)) rows: ok=false when the total is not positive.
func dbPricingShares(rows [][]any) (pyObj, int64, bool) {
	total := pyI(0)
	for _, r := range rows {
		total = pyAddN(total, pyI(dbPricingPyInt(r[1])))
	}
	if total.i <= 0 {
		return nil, 0, false
	}
	shares := pyObj{}
	for _, r := range rows {
		if !dbPricingSQLTruthy(r[0]) {
			continue
		}
		m, _ := dbPricingSQLText(r[0], "model_daily_model")
		dbPricingSetKey(&shares, m, pyDivN(pyI(dbPricingPyInt(r[1])), total).f)
	}
	return shares, total.i, true
}

// dbPricingEarliestModelMix mirrors pricing._earliest_model_mix(lookback_days=14) ->
// {"shares": {...}, "first_date": str} | None (ok=false).
func dbPricingEarliestModelMix(c *dbCtx, lookbackDays int) (pyObj, bool) {
	defer dbPricingGuard()
	db, err := c.DB()
	if err != nil {
		return nil, false
	}
	row, err := db.queryRow("SELECT MIN(date) FROM model_daily")
	if err != nil || row == nil || !dbPricingSQLTruthy(row[0]) {
		return nil, false
	}
	first, _ := dbPricingSQLText(row[0], "model_daily_date")
	start, ok := dbPricingFromISODate(first)
	if !ok {
		return nil, false
	}
	end := start.AddDate(0, 0, lookbackDays)
	if end.Year() > 9999 {
		ptQFail("db_pricing_date_overflow")
	}
	rows, err := db.query("SELECT model, COALESCE(SUM(total_tokens),0) FROM model_daily "+
		"WHERE date >= ? AND date <= ? GROUP BY model", first, end.Format("2006-01-02"))
	if err != nil {
		return nil, false
	}
	shares, _, ok := dbPricingShares(rows)
	if !ok {
		return nil, false
	}
	return pyObj{{"shares", shares}, {"first_date", first}}, true
}

// dbPricingFromISODate is datetime.fromisoformat(s) for a model_daily date: ok=false for a
// ValueError; a datetime with a time part is handed off (only its date is used, but
// fromisoformat's other accepted shapes are not reproduced).
func dbPricingFromISODate(s string) (time.Time, bool) {
	shaped := len(s) == 10 && s[4] == '-' && s[7] == '-'
	for i := 0; shaped && i < 10; i++ {
		shaped = i == 4 || i == 7 || (s[i] >= '0' && s[i] <= '9')
	}
	if !shaped {
		ptQFail("db_pricing_model_daily_date_shape")
	}
	if !colActivityDay(s) {
		return time.Time{}, false // month / day out of range: ValueError
	}
	t, err := time.Parse("2006-01-02", s)
	return t, err == nil
}

// dbPricingPretoolBaselineMix mirrors pricing._pretool_baseline_mix() -> {"opus": share,
// "sonnet": rest} | None (ok=false): pretool_baseline.json of the snapshot dir, then
// TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE.
func dbPricingPretoolBaselineMix(c *dbCtx) (pyObj, bool) {
	share := 0.0
	// A directory, an unreadable file, bad UTF-8 or bad JSON: caught, 0.0.
	if f := ptQReadJSON(filepath.Join(c.SnapshotDir, "pretool_baseline.json"), false); f.state == ptQFileOK {
		d, isDict := f.v.(pyObj)
		if !isDict {
			ptQFail("db_pricing_pretool_baseline_not_dict") // AttributeError escapes the except
		}
		if v := ptQGet(d, "opus_share", 0.0); ptQTruthy(v) {
			if x, st := pyFloatAny(v); st == pyFloatOK {
				share = x
			}
		}
	}
	if share <= 0 {
		share = dbPricingBaselineOpusShare(c)
	}
	if !(share > 0 && share <= 1) {
		return nil, false
	}
	return pyObj{{"opus", share}, {"sonnet", pyRoundN(pyFl(float64(1.0-share)), 4).f}}, true
}

// dbPricingBaselineOpusShare is measure._BASELINE_OPUS_SHARE =
// _float_env("TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE", 0.0) (its import-time stderr warning
// for an invalid value is not repeated).
func dbPricingBaselineOpusShare(c *dbCtx) float64 {
	raw := pyStrip(c.Getenv("TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE"))
	if raw == "" {
		return 0.0
	}
	f, valid, sure := pyParseFloatStr(raw)
	if !sure {
		ptQFail("db_pricing_baseline_share_unusual")
	}
	if !valid {
		return 0.0
	}
	return f
}

// ---- output fraction ---------------------------------------------------------------------------

// dbPricingSessionTokenVector mirrors savings._session_token_vector(row) -> (fresh_input,
// cache_write, cache_read, output) for (input_tokens, output_tokens, cache_create_5m,
// cache_create_1h, cache_hit_rate) cells.
func dbPricingSessionTokenVector(row []any) [4]float64 {
	num := func(v any) pyNum {
		if !dbPricingSQLTruthy(v) {
			return pyI(0)
		}
		n, ok := ptQNumOf(v)
		if !ok {
			ptQFail("db_pricing_token_vector_not_number")
		}
		return n
	}
	inp := num(row[0]).float()
	out := num(row[1]).float()
	cw := pyAddN(num(row[2]), num(row[3])).float()
	cw = pyMaxN(pyFl(0), pyFl(cw)).f
	cw = pyMinN(pyFl(cw), pyFl(inp)).f
	hit := pyMinN(pyFl(1.0), pyMaxN(pyFl(0), pyFl(num(row[4]).float()))).f
	cr := pyMaxN(pyFl(0), pyFl(float64(inp*hit))).f
	out = pyMaxN(pyFl(0), pyFl(out)).f
	freshRaw := float64(float64(inp*float64(1-hit)) - cw)
	fi := pyMaxN(pyFl(0), pyFl(freshRaw)).f
	if freshRaw < 0 {
		cr = pyMaxN(pyFl(0), pyFl(float64(cr+freshRaw))).f
	}
	return [4]float64{fi, cw, cr, out}
}

// dbPricingSessionOutputFraction mirrors pricing._session_output_fraction(days=30) -> float:
// SUM(output) / SUM(fresh_input + output) of the window's non-sidechain sessions, in [0, 1].
func dbPricingSessionOutputFraction(c *dbCtx, days int) float64 {
	defer dbPricingGuard()
	cutoff := dbPricingCutoff(c, days, "")
	db, err := c.DB()
	if err != nil {
		return 0.0
	}
	if colEnsureActivityView(db) != nil {
		return 0.0
	}
	rows, err := db.query("SELECT input_tokens, output_tokens, cache_create_5m_tokens, "+
		"cache_create_1h_tokens, cache_hit_rate FROM session_activity "+
		"WHERE input_tokens IS NOT NULL AND date >= ? "+
		"AND COALESCE(is_sidechain, 0) = 0", cutoff)
	if err != nil {
		return 0.0
	}
	fresh, outT := 0.0, 0.0
	for _, r := range rows {
		v := dbPricingSessionTokenVector(r)
		fresh = float64(fresh + v[0])
		outT = float64(outT + v[3])
	}
	denom := float64(fresh + outT)
	if denom <= 0 {
		return 0.0
	}
	return pyMaxN(pyFl(0), pyMinN(pyFl(1.0), pyFl(float64(outT/denom)))).f
}

// ---- routing usage --------------------------------------------------------------------------------

// dbPricingBucketInt mirrors pricing._bucket_int(value) -> int: max(0, int(value or 0)), 0 on
// TypeError / ValueError.
func dbPricingBucketInt(v any) int64 {
	n, ok := dbPricingIntOrSkip(v)
	if !ok {
		return 0
	}
	return max(0, n)
}

// dbPricingAddInt is d[key] = d.get(key, 0) + n on an ordered dict of ints.
func dbPricingAddInt(d *pyObj, key string, n int64) {
	cur := int64(0)
	if v, ok := pyObjGet(*d, key); ok {
		cur = v.(int64)
	}
	dbPricingSetKey(d, key, pyAddN(pyI(cur), pyI(n)).i)
}

// dbPricingAddRoutingBuckets mirrors pricing._add_routing_buckets(dst, parts): one per-model
// usage bucket added into class totals (an unsplit cache write counts at the 5m rate).
func dbPricingAddRoutingBuckets(dst *pyObj, parts pyObj) {
	cc := dbPricingBucketInt(ptQGet(parts, "cache_create", nil))
	h1 := dbPricingBucketInt(ptQGet(parts, "cache_create_1h", nil))
	m5 := dbPricingBucketInt(ptQGet(parts, "cache_create_5m", nil))
	m5 = pyAddN(pyI(m5), pyMaxN(pyI(0), pySubN(pySubN(pyI(cc), pyI(h1)), pyI(m5)))).i
	dbPricingAddInt(dst, "fresh_input", dbPricingBucketInt(ptQGet(parts, "fresh_input", nil)))
	dbPricingAddInt(dst, "cache_read", dbPricingBucketInt(ptQGet(parts, "cache_read", nil)))
	dbPricingAddInt(dst, "output", dbPricingBucketInt(ptQGet(parts, "output", nil)))
	dbPricingAddInt(dst, "cache_create_1h", h1)
	dbPricingAddInt(dst, "cache_create_5m", m5)
}

// dbPricingNormalizes is bool(_normalize_model_name(model)).
func dbPricingNormalizes(model string) bool {
	n, ok := colNormalizeModelName(model)
	return ok && n != ""
}

// dbPricingRoutingUsageByModel mirrors pricing._routing_usage_by_model(days=30, since=None, *,
// until=None) -> {model_id: {class: tokens}} (since / until "" = None); {} on a database error.
func dbPricingRoutingUsageByModel(c *dbCtx, days int, since, until string) pyObj {
	defer dbPricingGuard()
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return pyObj{}
	}
	if colEnsureActivityView(db) != nil {
		return pyObj{}
	}
	cols, err := dbPricingColumns(db, "session_log")
	if err != nil {
		return pyObj{}
	}
	first, last := "NULL", "NULL"
	if cols["first_activity_day"] {
		first = "first_activity_day"
	}
	if cols["last_activity_day"] {
		last = "last_activity_day"
	}
	rows, err := db.query("SELECT date,daily_usage_json,model_usage_breakdown_json,all_model_usage_json,model_usage_json," +
		first + "," + last + " FROM session_log")
	if err != nil {
		return pyObj{}
	}
	var order []string
	out := map[string]*pyObj{}
	dst := func(model string) *pyObj {
		if d, ok := out[model]; ok {
			return d
		}
		d := &pyObj{}
		out[model] = d
		order = append(order, model)
		return d
	}
	for _, r := range rows {
		if du := dbPricingSafeJSONDict(r[1]); len(du) > 0 {
			for _, kv := range du {
				day := kv.k
				if day == dbPricingUndatedKey {
					day = ""
				}
				models, isDict := kv.v.(pyObj)
				if !isDict || day < cutoff || (until != "" && day >= until) {
					continue
				}
				for _, m := range models {
					if parts, ok := m.v.(pyObj); ok && dbPricingNormalizes(m.k) {
						dbPricingAddRoutingBuckets(dst(m.k), parts)
					}
				}
			}
			continue
		}
		firstDay, hasFirst := dbPricingSQLComparable(r[5])
		if !hasFirst {
			continue
		}
		lastDay, hasLast := dbPricingSQLComparable(r[6])
		if !hasLast || firstDay != lastDay || firstDay < cutoff || (until != "" && firstDay >= until) {
			continue
		}
		totals := dbPricingSafeJSONDict(r[3])
		if len(totals) == 0 {
			totals = dbPricingSafeJSONDict(r[4])
		}
		mb := dbPricingSafeJSONDict(r[2])
		for _, m := range mb {
			parts, ok := m.v.(pyObj)
			if !ok || !dbPricingNormalizes(m.k) {
				continue
			}
			d := dst(m.k)
			before := dbPricingBillable(*d)
			dbPricingAddRoutingBuckets(d, parts)
			split := pySubN(pyI(dbPricingBillable(*d)), pyI(before)).i
			extra := pySubN(pyI(dbPricingBucketInt(ptQGet(totals, m.k, nil))), pyI(split)).i
			if extra > 0 {
				dbPricingAddInt(d, "unsplit", extra)
			}
		}
		for _, t := range totals {
			if _, inMB := pyObjGet(mb, t.k); !inMB && dbPricingNormalizes(t.k) {
				dbPricingAddInt(dst(t.k), "unsplit", dbPricingBucketInt(t.v))
			}
		}
	}
	res := make(pyObj, 0, len(order))
	for _, m := range order {
		res = append(res, pyKV{m, *out[m]})
	}
	return res
}

// dbPricingSQLComparable is a cell Python compares with a str: ok=false when falsy
// (`not first_day`); a non-str truthy value would raise TypeError there (handed off).
func dbPricingSQLComparable(v any) (string, bool) {
	if !dbPricingSQLTruthy(v) {
		return "", false
	}
	s, _ := dbPricingSQLText(v, "activity_day")
	return s, true
}

// dbPricingBillable is sum(dst.get(k, 0) for k in _ROUTING_BILLABLE_CLASSES).
func dbPricingBillable(d pyObj) int64 {
	s := pyI(0)
	for _, k := range dbPricingBillableClasses {
		if v, ok := pyObjGet(d, k); ok {
			s = pyAddN(s, pyI(v.(int64)))
		}
	}
	return s.i
}

// dbPricingSafeJSONDict mirrors sessions._safe_json_dict(raw) for a SQL cell.
func dbPricingSafeJSONDict(raw any) pyObj {
	defer dbPricingGuard()
	return colSafeJSONDict(raw)
}

// dbPricingRoutingPendingSessions mirrors pricing._routing_pending_sessions(days=30, since=None,
// *, until=None) -> int: window sessions whose transcript is on disk and whose usage collect
// has still to (re)read; 0 on error.
func dbPricingRoutingPendingSessions(c *dbCtx, days int, since, until string) int64 {
	defer dbPricingGuard()
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return 0
	}
	cols, err := dbPricingColumns(db, "session_log")
	if err != nil {
		return 0
	}
	hasVersion := cols["usage_parser_version"]
	version, lastActivity, first := "NULL", "NULLIF(date, '')", ",NULL"
	if hasVersion {
		version = "usage_parser_version"
	}
	if cols["last_activity_day"] {
		lastActivity = "COALESCE(NULLIF(last_activity_day, ''), NULLIF(date, ''))"
	}
	if cols["first_activity_day"] {
		first = ",first_activity_day"
	}
	rows, err := db.query("SELECT jsonl_path, daily_usage_json, " + version + "," + lastActivity + first +
		" FROM session_log WHERE jsonl_path LIKE '%.jsonl'")
	if err != nil {
		return 0
	}
	projects := ptNormcase(dbPricingAbspath(filepath.Join(c.ClaudeDir, "projects"))) + string(os.PathSeparator)
	pending := int64(0)
	for _, r := range rows {
		path, _ := dbPricingSQLText(r[0], "jsonl_path")
		if until != "" && dbPricingSQLTruthy(r[4]) {
			if fd := dbPricingSQLStr(r[4]); pyHead(fd, 10) >= until {
				continue
			}
		}
		dailyMissing := r[1] == nil
		stale := false
		if hasVersion {
			old := r[2] == nil
			if !old {
				v, ok := dbPricingIntStrict(r[2])
				if !ok {
					return 0 // int(version) ValueError / TypeError: caught, 0
				}
				old = v < dbPricingUsageParserVer
			}
			stale = old && strings.HasPrefix(ptNormcase(dbPricingAbspath(path)), projects)
		}
		if !dailyMissing && !stale {
			continue
		}
		lastDay := ""
		if dbPricingSQLTruthy(r[3]) {
			lastDay = pyHead(dbPricingSQLStr(r[3]), 10)
		}
		if lastDay == "" && dbPricingSQLTruthy(r[1]) {
			if days := colActivityDays(dbPricingSafeJSONDict(r[1])); len(days) > 0 {
				lastDay = days[len(days)-1]
			}
		}
		if lastDay != "" && lastDay < cutoff {
			continue
		}
		if _, err := os.Stat(path); err == nil {
			pending++
		}
	}
	return pending
}

// dbPricingSQLStr is str(v) for a SQL cell (a blob is handed off).
func dbPricingSQLStr(v any) string {
	if _, isBlob := v.([]byte); isBlob {
		ptQFail("db_pricing_str_of_blob")
	}
	return ptQStr(v)
}

// dbPricingAbspath is os.path.abspath(p) (a NUL raises ValueError there: handed off).
func dbPricingAbspath(p string) string {
	if strings.ContainsRune(p, 0) {
		ptQFail("db_pricing_abspath_nul")
	}
	a, err := filepath.Abs(p)
	if err != nil {
		ptQFail("db_pricing_abspath")
	}
	return a
}
