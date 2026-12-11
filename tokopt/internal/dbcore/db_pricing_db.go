package dbcore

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbPricingUndatedKey         = "undated"     // measure.UNDATED_USAGE_KEY
	DbPricingUsageParserVer     = 3             // measure._USAGE_PARSER_VERSION
	dbPricingRepriceSkipType    = "resume_lean" // measure._REPRICE_SKIP_EVENT_TYPES
	dbPricingRepriceRateDefault = "fresh_input" // _EVENT_RATE_CLASS.get(event_type, "fresh_input")
)

// measure._EVENT_RATE_CLASS
var dbPricingEventRateClass = map[string]string{
	"verbosity_steer_measured": "output", "verbosity_steer": "output", "keepwarm": "cache_create_1h",
}

// measure._ROUTING_BILLABLE_CLASSES
var DbPricingBillableClasses = []string{"fresh_input", "cache_create_5m", "cache_create_1h", "output", "unsplit"}

// dbPricingCutoff is `str(since)[:10] if since else (datetime.now() - timedelta(days=days)).strftime("%Y-%m-%d")`
// (since "" = None).
func dbPricingCutoff(c *DbCtx, days int, since string) string {
	if since != "" {
		return pyx.RuneHead(since, 10)
	}
	return DbDate(c.Now(), c.Loc).AddDate(0, 0, -days).Format("2006-01-02")
}

// DbPricingNullable is a "" = None string as a SQL parameter.
func DbPricingNullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// DbPricingColumns is {r[1] for r in conn.execute(f"PRAGMA table_info({table})")}.
func DbPricingColumns(db *platform.SqlDB, table string) (map[string]bool, error) {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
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

// DbPricingSQLText is a TEXT cell; anything else (a number or blob where Python would
// compare or slice a str) is handed off. ok=false for NULL.
func DbPricingSQLText(v any, what string) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		return x, true
	}
	pyx.PtQFail("db_pricing_" + what + "_not_text")
	return "", false
}

// ---- _session_mix_class_terms --------------------------------------------------------------------

// dbPricingMixTerm is one (share, usd_per_mtok) term.
type dbPricingMixTerm struct{ Share, Rate float64 }

// dbPricingSessionMixClassTerms mirrors pricing._session_mix_class_terms(rate_class,
// *model_usage_blobs) -> (terms, unpriced_share) | None (ok=false). blobs are SQL cells
// (model_usage_json, all_model_usage_json); the first that parses to a non-empty dict wins.
func dbPricingSessionMixClassTerms(c *DbCtx, rateClass string, blobs ...any) ([]dbPricingMixTerm, float64, bool) {
	var raw pyx.JsonObj
	for _, blob := range blobs {
		if !DbPricingSQLTruthy(blob) {
			continue
		}
		s, ok := blob.(string)
		if !ok {
			if _, isBlob := blob.([]byte); isBlob {
				pyx.PtQFail("db_pricing_model_usage_blob")
			}
			continue // json.loads(int / float): TypeError, caught
		}
		v, err := pyx.JsonLoads(s)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("db_pricing_model_usage_json_unsure")
		}
		if d, isDict := v.(pyx.JsonObj); err == nil && isDict && len(d) > 0 {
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
		val, st := pyx.FloatAny(kv.V)
		if st != pyx.FloatOK {
			continue
		}
		if val <= 0 || strings.HasPrefix(kv.K, "<") {
			continue
		}
		if _, seen := weights[kv.K]; !seen {
			keys = append(keys, kv.K)
		}
		weights[kv.K] = float64(weights[kv.K] + val)
		total = float64(total + val)
	}
	if total <= 0 {
		return nil, 0, false
	}
	var terms []dbPricingMixTerm
	priced := 0.0
	for _, k := range keys {
		rates := DbPricingClassRates(c, k)
		if r := rates[rateClass]; r != 0 {
			terms = append(terms, dbPricingMixTerm{float64(weights[k] / total), r})
			priced = float64(priced + weights[k])
		}
	}
	return terms, pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(1.0-float64(priced/total)))).F, true
}

// ---- _session_model_reprice -----------------------------------------------------------------------

// DbPricingRepriceDelta is one entry of the deltas dict: key event_type, or (day, event_type)
// with by_day.
type DbPricingRepriceDelta struct {
	Day, EventType string
	USD            float64
}

// DbPricingReprice is the (deltas, repriced_tokens, unmeasured_tokens) tuple of
// _session_model_reprice plus unpriced_out["tokens"] (HasUnpriced: the key was set).
type DbPricingReprice struct {
	Deltas      []DbPricingRepriceDelta // dict insertion order
	Repriced    int64
	Unmeasured  int64
	Unpriced    pyx.Num
	HasUnpriced bool
}

// DbPricingReexpandType mirrors counted_cap.reexpand_type(alias) -> SQL expression.
func DbPricingReexpandType(alias string) string {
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
	return "SELECT " + pick(byDay, "substr(e.timestamp, 1, 10)", "NULL") + ", " + DbPricingReexpandType("e") +
		", SUM(e.tokens_saved), SUM(e.cost_saved_usd), " + pick(hasMU, "s.model_usage_json", "NULL") + ", " +
		pick(hasAMU, "s.all_model_usage_json", "NULL") + ", " + pick(hasModel, "e.model", "NULL") + " " +
		"FROM " + table + " e " +
		"LEFT JOIN session_log s ON e.session_uuid = s.session_uuid " +
		"WHERE e.timestamp >= ? " + pick(scoped, "AND (e.session_uuid = ? OR (e.session_uuid IS NULL AND e.session_id = ?)) ", "") +
		"GROUP BY 1, 2, e.session_uuid, 7"
}

// DbPricingSessionModelReprice mirrors pricing._session_model_reprice(conn, cutoff,
// session_uuid=None, by_day=None, unpriced_out=None) on the caller's connection
// (sessionUUID nil = None; the unpriced_out dict is the result's Unpriced/HasUnpriced).
func DbPricingSessionModelReprice(c *DbCtx, db *platform.SqlDB, cutoff string, sessionUUID *string, byDay bool) DbPricingReprice {
	defer DbGuard(dbPricingGuard)
	out := DbPricingReprice{Unpriced: pyx.I(0)}
	seCols, err := DbPricingColumns(db, "savings_events")
	if err != nil {
		return out
	}
	slCols, err := DbPricingColumns(db, "session_log")
	if err != nil || !seCols["session_uuid"] || !slCols["session_uuid"] {
		return out
	}
	params := []any{cutoff}
	if sessionUUID != nil {
		params = append(params, *sessionUUID, *sessionUUID)
	}
	sql := dbPricingRepriceSQL(store.ColCountedTable(db, "savings_events"), slCols["model_usage_json"],
		slCols["all_model_usage_json"], byDay, sessionUUID != nil, seCols["model"])
	rows, err := db.Query(sql, params...)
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
		out.Deltas = append(out.Deltas, DbPricingRepriceDelta{day, eventType, float64(0.0 + v)})
	}
	addUnpriced := func(n pyx.Num) {
		out.Unpriced, out.HasUnpriced = pyx.AddN(out.Unpriced, n), true
	}
	for _, r := range rows {
		if r[1] == dbPricingRepriceSkipType {
			continue
		}
		tok, ok := DbPricingIntOrSkip(r[2])
		if !ok || tok <= 0 {
			continue
		}
		eventType, ok := DbPricingSQLText(r[1], "reprice_event_type")
		if !ok {
			pyx.PtQFail("db_pricing_reprice_event_type_null") // a None dict key: not reproduced
		}
		day := ""
		if byDay {
			if day, ok = DbPricingSQLText(r[0], "reprice_day"); !ok {
				pyx.PtQFail("db_pricing_reprice_day_null")
			}
		}
		cost := 0.0
		if DbPricingSQLTruthy(r[3]) {
			f, st := pyx.FloatAny(r[3])
			if st != pyx.FloatOK {
				pyx.PtQFail("db_pricing_reprice_cost")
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
			addUnpriced(pyx.I(tok))
			continue
		}
		if !has {
			out.Unmeasured = pyx.AddN(pyx.I(out.Unmeasured), pyx.I(tok)).I
			continue
		}
		products := make([]pyx.Num, len(terms))
		for i, t := range terms {
			products[i] = pyx.Fl(float64(t.Share * t.Rate))
		}
		newCost := pyx.DivN(pyx.MulN(pyx.SumN(products...), pyx.I(tok)), pyx.Fl(1_000_000.0)).F
		delta := float64(newCost - cost)
		if unpricedShare > 0 {
			addUnpriced(pyx.MulN(pyx.I(tok), pyx.Fl(unpricedShare)))
		}
		if delta != 0 {
			add(day, eventType, delta)
		}
		out.Repriced = pyx.AddN(pyx.I(out.Repriced), pyx.I(tok)).I
	}
	return out
}

// ---- model mix -----------------------------------------------------------------------------------

// DbPricingModelMixShares mirrors pricing._model_mix_shares(days=14, since=None, *, until=None) ->
// {"shares": {model: share}, "total_tokens": int, "days": days[, "activity_coverage": {...}]}
// (since / until "" = None).
func DbPricingModelMixShares(c *DbCtx, days int, since, until string) pyx.JsonObj {
	defer DbGuard(dbPricingGuard)
	out := pyx.JsonObj{{K: "shares", V: pyx.JsonObj{}}, {K: "total_tokens", V: int64(0)}, {K: "days", V: int64(days)}}
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return out
	}
	cov, err := SsStructActivityCoverage(db)
	if err != nil {
		return out
	}
	out = append(out, pyx.JsonKV{K: "activity_coverage", V: cov})
	rows, err := db.Query("SELECT model, COALESCE(SUM(total_tokens),0) FROM model_daily "+
		"WHERE date >= ? AND (? IS NULL OR date < ?) GROUP BY model", cutoff, DbPricingNullable(until), DbPricingNullable(until))
	if err != nil {
		return out
	}
	shares, total, ok := dbPricingShares(rows)
	if !ok {
		return out
	}
	DbPricingSetKey(&out, "shares", shares)
	DbPricingSetKey(&out, "total_tokens", total)
	return out
}

// dbPricingShares is the shared tail of _model_mix_shares / _earliest_model_mix over
// (model, SUM(total_tokens)) rows: ok=false when the total is not positive.
func dbPricingShares(rows [][]any) (pyx.JsonObj, int64, bool) {
	total := pyx.I(0)
	for _, r := range rows {
		total = pyx.AddN(total, pyx.I(DbPricingPyInt(r[1])))
	}
	if total.I <= 0 {
		return nil, 0, false
	}
	shares := pyx.JsonObj{}
	for _, r := range rows {
		if !DbPricingSQLTruthy(r[0]) {
			continue
		}
		m, _ := DbPricingSQLText(r[0], "model_daily_model")
		DbPricingSetKey(&shares, m, pyx.DivN(pyx.I(DbPricingPyInt(r[1])), total).F)
	}
	return shares, total.I, true
}

// DbPricingEarliestModelMix mirrors pricing._earliest_model_mix(lookback_days=14) ->
// {"shares": {...}, "first_date": str} | None (ok=false).
func DbPricingEarliestModelMix(c *DbCtx, lookbackDays int) (pyx.JsonObj, bool) {
	defer DbGuard(dbPricingGuard)
	db, err := c.DB()
	if err != nil {
		return nil, false
	}
	row, err := db.QueryRow("SELECT MIN(date) FROM model_daily")
	if err != nil || row == nil || !DbPricingSQLTruthy(row[0]) {
		return nil, false
	}
	first, _ := DbPricingSQLText(row[0], "model_daily_date")
	start, ok := dbPricingFromISODate(first)
	if !ok {
		return nil, false
	}
	end := start.AddDate(0, 0, lookbackDays)
	if end.Year() > 9999 {
		pyx.PtQFail("db_pricing_date_overflow")
	}
	rows, err := db.Query("SELECT model, COALESCE(SUM(total_tokens),0) FROM model_daily "+
		"WHERE date >= ? AND date <= ? GROUP BY model", first, end.Format("2006-01-02"))
	if err != nil {
		return nil, false
	}
	shares, _, ok := dbPricingShares(rows)
	if !ok {
		return nil, false
	}
	return pyx.JsonObj{{K: "shares", V: shares}, {K: "first_date", V: first}}, true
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
		pyx.PtQFail("db_pricing_model_daily_date_shape")
	}
	if !store.ColActivityDay(s) {
		return time.Time{}, false // month / day out of range: ValueError
	}
	t, err := time.Parse("2006-01-02", s)
	return t, err == nil
}

// DbPricingPretoolBaselineMix mirrors pricing._pretool_baseline_mix() -> {"opus": share,
// "sonnet": rest} | None (ok=false): pretool_baseline.json of the snapshot dir, then
// TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE.
func DbPricingPretoolBaselineMix(c *DbCtx) (pyx.JsonObj, bool) {
	share := 0.0
	// A directory, an unreadable file, bad UTF-8 or bad JSON: caught, 0.0.
	if f := platform.PtQReadJSON(filepath.Join(c.SnapshotDir, "pretool_baseline.json"), false); f.State == platform.JsonFileOK {
		d, isDict := f.V.(pyx.JsonObj)
		if !isDict {
			pyx.PtQFail("db_pricing_pretool_baseline_not_dict") // AttributeError escapes the except
		}
		if v := pyx.PtQGet(d, "opus_share", 0.0); pyx.PtQTruthy(v) {
			if x, st := pyx.FloatAny(v); st == pyx.FloatOK {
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
	return pyx.JsonObj{{K: "opus", V: share}, {K: "sonnet", V: pyx.RoundN(pyx.Fl(float64(1.0-share)), 4).F}}, true
}

// dbPricingBaselineOpusShare is measure._BASELINE_OPUS_SHARE =
// _float_env("TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE", 0.0) (its import-time stderr warning
// for an invalid value is not repeated).
func dbPricingBaselineOpusShare(c *DbCtx) float64 {
	raw := pyx.StripSpace(c.Getenv("TOKEN_OPTIMIZER_BASELINE_OPUS_SHARE"))
	if raw == "" {
		return 0.0
	}
	f, valid, sure := pyx.ParseFloatStr(raw)
	if !sure {
		pyx.PtQFail("db_pricing_baseline_share_unusual")
	}
	if !valid {
		return 0.0
	}
	return f
}

// ---- output fraction ---------------------------------------------------------------------------

// DbPricingSessionTokenVector mirrors savings._session_token_vector(row) -> (fresh_input,
// cache_write, cache_read, output) for (input_tokens, output_tokens, cache_create_5m,
// cache_create_1h, cache_hit_rate) cells.
func DbPricingSessionTokenVector(row []any) [4]float64 {
	num := func(v any) pyx.Num {
		if !DbPricingSQLTruthy(v) {
			return pyx.I(0)
		}
		n, ok := pyx.PtQNumOf(v)
		if !ok {
			pyx.PtQFail("db_pricing_token_vector_not_number")
		}
		return n
	}
	inp := num(row[0]).Float()
	out := num(row[1]).Float()
	cw := pyx.AddN(num(row[2]), num(row[3])).Float()
	cw = pyx.MaxN(pyx.Fl(0), pyx.Fl(cw)).F
	cw = pyx.MinN(pyx.Fl(cw), pyx.Fl(inp)).F
	hit := pyx.MinN(pyx.Fl(1.0), pyx.MaxN(pyx.Fl(0), pyx.Fl(num(row[4]).Float()))).F
	cr := pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(inp*hit))).F
	out = pyx.MaxN(pyx.Fl(0), pyx.Fl(out)).F
	freshRaw := float64(float64(inp*float64(1-hit)) - cw)
	fi := pyx.MaxN(pyx.Fl(0), pyx.Fl(freshRaw)).F
	if freshRaw < 0 {
		cr = pyx.MaxN(pyx.Fl(0), pyx.Fl(float64(cr+freshRaw))).F
	}
	return [4]float64{fi, cw, cr, out}
}

// ---- routing usage --------------------------------------------------------------------------------

// DbPricingBucketInt mirrors pricing._bucket_int(value) -> int: max(0, int(value or 0)), 0 on
// TypeError / ValueError.
func DbPricingBucketInt(v any) int64 {
	n, ok := DbPricingIntOrSkip(v)
	if !ok {
		return 0
	}
	return max(0, n)
}

// dbPricingAddInt is d[key] = d.get(key, 0) + n on an ordered dict of ints.
func dbPricingAddInt(d *pyx.JsonObj, key string, n int64) {
	cur := int64(0)
	if v, ok := pyx.JsonObjGet(*d, key); ok {
		cur = v.(int64)
	}
	DbPricingSetKey(d, key, pyx.AddN(pyx.I(cur), pyx.I(n)).I)
}

// DbPricingAddRoutingBuckets mirrors pricing._add_routing_buckets(dst, parts): one per-model
// usage bucket added into class totals (an unsplit cache write counts at the 5m rate).
func DbPricingAddRoutingBuckets(dst *pyx.JsonObj, parts pyx.JsonObj) {
	cc := DbPricingBucketInt(pyx.PtQGet(parts, "cache_create", nil))
	h1 := DbPricingBucketInt(pyx.PtQGet(parts, "cache_create_1h", nil))
	m5 := DbPricingBucketInt(pyx.PtQGet(parts, "cache_create_5m", nil))
	m5 = pyx.AddN(pyx.I(m5), pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(pyx.I(cc), pyx.I(h1)), pyx.I(m5)))).I
	dbPricingAddInt(dst, "fresh_input", DbPricingBucketInt(pyx.PtQGet(parts, "fresh_input", nil)))
	dbPricingAddInt(dst, "cache_read", DbPricingBucketInt(pyx.PtQGet(parts, "cache_read", nil)))
	dbPricingAddInt(dst, "output", DbPricingBucketInt(pyx.PtQGet(parts, "output", nil)))
	dbPricingAddInt(dst, "cache_create_1h", h1)
	dbPricingAddInt(dst, "cache_create_5m", m5)
}

// dbPricingNormalizes is bool(_normalize_model_name(model)).
func dbPricingNormalizes(model string) bool {
	n, ok := prices.ColNormalizeModelName(model)
	return ok && n != ""
}

// DbPricingRoutingUsageByModel mirrors pricing._routing_usage_by_model(days=30, since=None, *,
// until=None) -> {model_id: {class: tokens}} (since / until "" = None); {} on a database error.
func DbPricingRoutingUsageByModel(c *DbCtx, days int, since, until string) pyx.JsonObj {
	defer DbGuard(dbPricingGuard)
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return pyx.JsonObj{}
	}
	if store.ColEnsureActivityView(db) != nil {
		return pyx.JsonObj{}
	}
	cols, err := DbPricingColumns(db, "session_log")
	if err != nil {
		return pyx.JsonObj{}
	}
	first, last := "NULL", "NULL"
	if cols["first_activity_day"] {
		first = "first_activity_day"
	}
	if cols["last_activity_day"] {
		last = "last_activity_day"
	}
	rows, err := db.Query("SELECT date,daily_usage_json,model_usage_breakdown_json,all_model_usage_json,model_usage_json," +
		first + "," + last + " FROM session_log")
	if err != nil {
		return pyx.JsonObj{}
	}
	var order []string
	out := map[string]*pyx.JsonObj{}
	dst := func(model string) *pyx.JsonObj {
		if d, ok := out[model]; ok {
			return d
		}
		d := &pyx.JsonObj{}
		out[model] = d
		order = append(order, model)
		return d
	}
	for _, r := range rows {
		if du := DbPricingSafeJSONDict(r[1]); len(du) > 0 {
			for _, kv := range du {
				day := kv.K
				if day == dbPricingUndatedKey {
					day = ""
				}
				models, isDict := kv.V.(pyx.JsonObj)
				if !isDict || day < cutoff || (until != "" && day >= until) {
					continue
				}
				for _, m := range models {
					if parts, ok := m.V.(pyx.JsonObj); ok && dbPricingNormalizes(m.K) {
						DbPricingAddRoutingBuckets(dst(m.K), parts)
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
		totals := DbPricingSafeJSONDict(r[3])
		if len(totals) == 0 {
			totals = DbPricingSafeJSONDict(r[4])
		}
		mb := DbPricingSafeJSONDict(r[2])
		for _, m := range mb {
			parts, ok := m.V.(pyx.JsonObj)
			if !ok || !dbPricingNormalizes(m.K) {
				continue
			}
			d := dst(m.K)
			before := dbPricingBillable(*d)
			DbPricingAddRoutingBuckets(d, parts)
			split := pyx.SubN(pyx.I(dbPricingBillable(*d)), pyx.I(before)).I
			extra := pyx.SubN(pyx.I(DbPricingBucketInt(pyx.PtQGet(totals, m.K, nil))), pyx.I(split)).I
			if extra > 0 {
				dbPricingAddInt(d, "unsplit", extra)
			}
		}
		for _, t := range totals {
			if _, inMB := pyx.JsonObjGet(mb, t.K); !inMB && dbPricingNormalizes(t.K) {
				dbPricingAddInt(dst(t.K), "unsplit", DbPricingBucketInt(t.V))
			}
		}
	}
	res := make(pyx.JsonObj, 0, len(order))
	for _, m := range order {
		res = append(res, pyx.JsonKV{K: m, V: *out[m]})
	}
	return res
}

// dbPricingSQLComparable is a cell Python compares with a str: ok=false when falsy
// (`not first_day`); a non-str truthy value would raise TypeError there (handed off).
func dbPricingSQLComparable(v any) (string, bool) {
	if !DbPricingSQLTruthy(v) {
		return "", false
	}
	s, _ := DbPricingSQLText(v, "activity_day")
	return s, true
}

// dbPricingBillable is sum(dst.get(k, 0) for k in _ROUTING_BILLABLE_CLASSES).
func dbPricingBillable(d pyx.JsonObj) int64 {
	s := pyx.I(0)
	for _, k := range DbPricingBillableClasses {
		if v, ok := pyx.JsonObjGet(d, k); ok {
			s = pyx.AddN(s, pyx.I(v.(int64)))
		}
	}
	return s.I
}

// DbPricingSafeJSONDict mirrors sessions._safe_json_dict(raw) for a SQL cell.
func DbPricingSafeJSONDict(raw any) pyx.JsonObj {
	defer DbGuard(dbPricingGuard)
	return store.ColSafeJSONDict(raw)
}

// DbPricingRoutingPendingSessions mirrors pricing._routing_pending_sessions(days=30, since=None,
// *, until=None) -> int: window sessions whose transcript is on disk and whose usage collect
// has still to (re)read; 0 on error.
func DbPricingRoutingPendingSessions(c *DbCtx, days int, since, until string) int64 {
	defer DbGuard(dbPricingGuard)
	cutoff := dbPricingCutoff(c, days, since)
	db, err := c.DB()
	if err != nil {
		return 0
	}
	cols, err := DbPricingColumns(db, "session_log")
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
	rows, err := db.Query("SELECT jsonl_path, daily_usage_json, " + version + "," + lastActivity + first +
		" FROM session_log WHERE jsonl_path LIKE '%.jsonl'")
	if err != nil {
		return 0
	}
	projects := platform.PtNormcase(dbPricingAbspath(filepath.Join(c.ClaudeDir, "projects"))) + string(os.PathSeparator)
	pending := int64(0)
	for _, r := range rows {
		path, _ := DbPricingSQLText(r[0], "jsonl_path")
		if until != "" && DbPricingSQLTruthy(r[4]) {
			if fd := DbPricingSQLStr(r[4]); pyx.RuneHead(fd, 10) >= until {
				continue
			}
		}
		dailyMissing := r[1] == nil
		stale := false
		if hasVersion {
			old := r[2] == nil
			if !old {
				v, ok := DbPricingIntStrict(r[2])
				if !ok {
					return 0 // int(version) ValueError / TypeError: caught, 0
				}
				old = v < DbPricingUsageParserVer
			}
			stale = old && strings.HasPrefix(platform.PtNormcase(dbPricingAbspath(path)), projects)
		}
		if !dailyMissing && !stale {
			continue
		}
		lastDay := ""
		if DbPricingSQLTruthy(r[3]) {
			lastDay = pyx.RuneHead(DbPricingSQLStr(r[3]), 10)
		}
		if lastDay == "" && DbPricingSQLTruthy(r[1]) {
			if days := store.ColActivityDays(DbPricingSafeJSONDict(r[1])); len(days) > 0 {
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

// DbPricingSQLStr is str(v) for a SQL cell (a blob is handed off).
func DbPricingSQLStr(v any) string {
	if _, isBlob := v.([]byte); isBlob {
		pyx.PtQFail("db_pricing_str_of_blob")
	}
	return pyx.PtQStr(v)
}

// dbPricingAbspath is os.path.abspath(p) (a NUL raises ValueError there: handed off).
func dbPricingAbspath(p string) string {
	if strings.ContainsRune(p, 0) {
		pyx.PtQFail("db_pricing_abspath_nul")
	}
	a, err := filepath.Abs(p)
	if err != nil {
		pyx.PtQFail("db_pricing_abspath")
	}
	return a
}
