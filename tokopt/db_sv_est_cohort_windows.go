//go:build windows

package main

// db_sv_est_cohort_windows.go: the estimated pools _merged_savings_uncached computes from
// trends.db (uncaptured runtime, loop prevention, and the three cohort comparisons), see
// db_sv_est_windows.go. Each is `try: ... except Exception: return zero` in Python.

import (
	"strconv"
	"strings"
)

// dbSvEstCohortMin is measure._CONTAMINATION_COHORT_MIN.
func dbSvEstCohortMin(c *dbCtx) int64 {
	return dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_COHORT_MIN", 3)
}

// dbSvEstConfidence is the cohort confidence label of the three comparisons.
func dbSvEstConfidence(smaller int64) string {
	switch {
	case smaller >= 15:
		return "high"
	case smaller >= 5:
		return "medium"
	}
	return "low"
}

// dbSvEstUSD is round(est_tokens * cost_per_mtok / 1_000_000, 4).
func dbSvEstUSD(tokens int64, rate float64) float64 {
	return pyRoundN(pyDivN(pyMulN(pyI(tokens), pyFl(rate)), pyI(1_000_000)), 4).f
}

// dbSvEstStem is Path(path).stem for a session_log.jsonl_path value; ok=false where Path()
// raises TypeError (None, a number, bytes).
func dbSvEstStem(v any) (string, bool) {
	s, isStr := v.(string)
	if !isStr {
		return "", false
	}
	if s == "" {
		return "", true
	}
	return ptQStemOf(s), true
}

// dbSvEstWasteBySID is {Path(path).stem: int(waste or 0)} over session_log rows.
func dbSvEstWasteBySID(rows [][]any) (map[string]int64, []string) {
	waste := map[string]int64{}
	var order []string
	for _, r := range rows {
		stem, ok := dbSvEstStem(r[0])
		if !ok {
			continue
		}
		n, ok := dbPricingIntOrSkip(r[1])
		if !ok {
			continue
		}
		if _, seen := waste[stem]; !seen {
			order = append(order, stem)
		}
		waste[stem] = n
	}
	return waste, order
}

// dbSvEstIDs is {r[0] for r in rows if r[0]} as hash keys.
func dbSvEstIDs(rows [][]any, cols ...int) map[string]bool {
	out := map[string]bool{}
	for _, r := range rows {
		for _, i := range cols {
			if dbPricingSQLTruthy(r[i]) {
				out[dbSvEstKey(r[i])] = true
			}
		}
	}
	return out
}

// dbSvEstKey is a hash key of a sqlite3 value (str keys are "s"+text, as a stem's).
func dbSvEstKey(v any) string {
	if f, isF := v.(float64); isF && f != f {
		ptQFail("db_sv_est_nan_session_id")
	}
	return dbCacheHashKey(v)
}

// ---- _estimate_uncaptured_runtime ------------------------------------------------------------

// dbSvEstUncaptured mirrors savings._estimate_uncaptured_runtime(days, compression, savings).
func dbSvEstUncaptured(c *dbCtx, days int64, compression, savings jsonObj) jsonObj {
	zero := jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"subagent_dispatches", int64(0)},
		{"evidence", "estimated"}}
	if !ssStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var count int64
	var rows [][]any
	if dbSvCoreTry(func() {
		if colEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		r, err := db.queryRow("SELECT COUNT(DISTINCT id) FROM session_activity WHERE date >= ? "+
			"AND input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0", cutoff)
		if err != nil || r == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		count, _ = r[0].(int64)
		rows, err = db.query("SELECT subagents_json FROM session_activity "+
			"WHERE date >= ? AND subagents_json IS NOT NULL AND subagents_json != '' "+
			"AND COALESCE(is_sidechain, 0) = 0", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero
	}
	var dispatches int64
	for _, r := range rows {
		var sd any = jsonObj{}
		switch x := r[0].(type) {
		case string:
			if x != "" {
				v, err := jsonLoads(x)
				if err == errPyJSONUnsure {
					ptQFail("db_sv_est_subagents_json_unsure")
				}
				if err != nil {
					continue // JSONDecodeError
				}
				sd = v
			}
		case []byte:
			ptQFail("db_sv_est_subagents_json_blob") // json.loads(bytes) decodes it
		case nil:
		default:
			continue // json.loads(int / float): TypeError
		}
		d, isObj := sd.(jsonObj)
		if !isObj {
			continue
		}
		for _, kv := range d {
			n, ok := dbPricingIntStrict(kv.v)
			if !ok {
				continue
			}
			dispatches = pyAddN(pyI(dispatches), pyI(n)).i
		}
	}
	if count <= 0 || dispatches <= 0 {
		return zero
	}
	measured := pyAddN(pyI(dbPricingPyInt(ptQGet(compression, "total_tokens", int64(0)))),
		pyI(dbPricingPyInt(ptQGet(savings, "total_tokens", int64(0)))))
	perSession := pyDivN(measured, pyI(count))
	est := pyMulN(pyMulN(pyI(dispatches), perSession), pyFl(0.5))
	if est.f != est.f || est.f-est.f != 0 {
		return zero // int() of NaN / inf raises: except Exception
	}
	tokens := pyTruncInt(est.f)
	if tokens <= 0 {
		return zero
	}
	return jsonObj{
		{"tokens_saved", tokens},
		{"cost_saved_usd", dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{"subagent_dispatches", dispatches},
		{"evidence", "estimated"},
	}
}

// ---- _estimate_behavioral_savings ------------------------------------------------------------

// re.search(r"count=(\d+)", ...): str patterns' \d is the Unicode Nd category.
var dbSvEstCountRe = lazyRe(`count=(\p{Nd}+)`)

// dbSvEstBehavioral mirrors savings._estimate_behavioral_savings(days).
func dbSvEstBehavioral(c *dbCtx, days int64) jsonObj {
	zero := jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"loop_events", int64(0)},
		{"prevented_iterations", 0.0}, {"evidence", "estimated"}}
	if !ssStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var row []any
	var details [][]any
	if dbSvCoreTry(func() {
		source := colCountedTable(db, "compression_events")
		var err error
		row, err = db.queryRow("SELECT COUNT(*), COALESCE(SUM(original_tokens - compressed_tokens), 0) "+
			"FROM "+source+" WHERE feature = 'loop_detection' AND timestamp >= ?", cutoff)
		if err != nil || row == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		details, err = db.query("SELECT detail FROM "+source+
			" WHERE feature = 'loop_detection' AND timestamp >= ? AND detail IS NOT NULL", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero
	}
	events, ok1 := dbPricingIntOrSkip(row[0])
	saved, ok2 := dbPricingIntOrSkip(row[1])
	if !ok1 || !ok2 {
		return zero
	}
	if events <= 0 || saved <= 0 {
		return zero
	}
	var counts []pyNum
	for _, r := range details {
		text := ""
		if dbPricingSQLTruthy(r[0]) {
			if _, isBlob := r[0].([]byte); isBlob {
				ptQFail("db_sv_est_loop_detail_blob") // str(bytes) is its repr
			}
			text = ptQStr(r[0])
		}
		m := dbSvEstCountRe().FindStringSubmatch(text)
		if m == nil {
			continue
		}
		if !ptQASCII(m[1]) {
			ptQFail("db_sv_est_loop_count_unicode_digits") // int() of non-ASCII digits
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			ptQFail("db_sv_est_loop_count_overflow")
		}
		counts = append(counts, pyI(n))
	}
	avg := pyFl(0.0)
	if len(counts) > 0 {
		avg = pyDivN(pySumN(counts...), pyI(int64(len(counts))))
	}
	factor := dbSvCoreFloatEnv(c, "TOKEN_OPTIMIZER_LOOP_CONTINUATION_FACTOR", 1.0, "1.0")
	est := float64(float64(saved) * factor)
	if est != est || est-est != 0 {
		return zero
	}
	tokens := pyTruncInt(est)
	return jsonObj{
		{"tokens_saved", tokens},
		{"cost_saved_usd", dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{"loop_events", events},
		{"prevented_iterations", pyRoundN(avg, 1).f},
		{"evidence", "estimated"},
	}
}

// ---- _estimate_contamination_exit_savings ---------------------------------------------------

// dbSvEstContamination mirrors savings._estimate_contamination_exit_savings(days).
func dbSvEstContamination(c *dbCtx, days int64) jsonObj {
	zero := func() jsonObj {
		return jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"heeded_sessions", int64(0)},
			{"ignored_sessions", int64(0)}, {"delta_tokens_per_session", int64(0)},
			{"confidence", "insufficient"}, {"evidence", "estimated"}}
	}
	if !ssStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := dbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var fired, heeded, sl [][]any
	if dbSvCoreTry(func() {
		source := colCountedTable(db, "compression_events")
		var err error
		fired, err = db.query("SELECT DISTINCT session_id FROM "+source+
			" WHERE feature='quality_nudge' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		heeded, err = db.query("SELECT DISTINCT session_id FROM "+source+
			" WHERE feature='quality_nudge' AND verified=1 AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.query("SELECT jsonl_path, COALESCE(stale_waste_tokens,0) FROM session_log WHERE date >= ?", cutoffDate)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero()
	}
	firedIDs := dbSvEstIDs(fired, 0)
	if len(firedIDs) == 0 {
		return zero()
	}
	heededIDs := map[string]bool{}
	for k := range dbSvEstIDs(heeded, 0) {
		if firedIDs[k] {
			heededIDs[k] = true
		}
	}
	waste, _ := dbSvEstWasteBySID(sl)
	avg := func(heed bool) (pyNum, int64) {
		var vals []pyNum
		for k := range firedIDs {
			if heededIDs[k] != heed || !strings.HasPrefix(k, "s") {
				continue
			}
			if w, ok := waste[k[1:]]; ok {
				vals = append(vals, pyI(w))
			}
		}
		if len(vals) == 0 {
			return pyFl(0.0), 0
		}
		return pyDivN(pySumN(vals...), pyI(int64(len(vals)))), int64(len(vals))
	}
	avgHeeded, nHeeded := avg(true)
	avgIgnored, nIgnored := avg(false)
	min := dbSvEstCohortMin(c)
	if nHeeded < min || nIgnored < min {
		z := zero()
		z = jsonObjSet(z, "heeded_sessions", nHeeded)
		return jsonObjSet(z, "ignored_sessions", nIgnored)
	}
	delta := pyMaxN(pyFl(0.0), pySubN(avgIgnored, avgHeeded))
	tokens := pyTruncInt(pyMulN(delta, pyI(nHeeded)).f)
	return jsonObj{
		{"tokens_saved", tokens},
		{"cost_saved_usd", dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{"heeded_sessions", nHeeded},
		{"ignored_sessions", nIgnored},
		{"delta_tokens_per_session", pyTruncInt(delta.f)},
		{"confidence", dbSvEstConfidence(min64(nHeeded, nIgnored))},
		{"evidence", "estimated"},
	}
}

func min64(a, b int64) int64 {
	if b < a {
		return b
	}
	return a
}

// ---- _estimate_handover_rerun_savings -------------------------------------------------------

// dbSvEstHandover mirrors savings._estimate_handover_rerun_savings(days).
func dbSvEstHandover(c *dbCtx, days int64) jsonObj {
	zero := func() jsonObj {
		return jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"restored_sessions", int64(0)},
			{"baseline_sessions", int64(0)}, {"delta_tokens_per_session", int64(0)},
			{"confidence", "insufficient"}, {"evidence", "estimated"}}
	}
	if !ssStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := dbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var restored, sl [][]any
	if dbSvCoreTry(func() {
		var err error
		restored, err = db.query("SELECT DISTINCT session_id FROM "+colCountedTable(db, "savings_events")+
			" WHERE event_type='checkpoint_restore' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.query("SELECT jsonl_path, COALESCE(stale_waste_tokens,0), date FROM session_log WHERE date >= ?", cutoffDate)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero()
	}
	restoredIDs := dbSvEstIDs(restored, 0)
	sessions := dbSvEstMonthWaste(sl)
	if len(sessions) == 0 {
		return zero()
	}
	total, nR, nB := dbSvEstSameEra(sessions, func(stem string) bool { return restoredIDs["s"+stem] }, dbSvEstCohortMin(c))
	if nR == 0 {
		var all int64
		for _, s := range sessions {
			if restoredIDs["s"+s.stem] {
				all++
			}
		}
		z := zero()
		z = jsonObjSet(z, "restored_sessions", all)
		return jsonObjSet(z, "baseline_sessions", int64(len(sessions))-all)
	}
	tokens := int64(max(0, total))
	return jsonObj{
		{"tokens_saved", tokens},
		{"cost_saved_usd", dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{"restored_sessions", nR},
		{"baseline_sessions", nB},
		{"delta_tokens_per_session", tokens / nR},
		{"confidence", dbSvEstConfidence(min64(nR, nB))},
		{"evidence", "estimated"},
	}
}

// dbSvEstSession is one session_log row of the handover comparison.
type dbSvEstSession struct {
	stem, month string
	waste       int64
}

// dbSvEstMonthWaste is {Path(path).stem: (str(date)[:7], int(waste or 0))} over
// session_log rows (jsonl_path, waste, date), in first-seen order; a later row
// of the same stem replaces the earlier one in place.
func dbSvEstMonthWaste(rows [][]any) []dbSvEstSession {
	var out []dbSvEstSession
	at := map[string]int{}
	for _, r := range rows {
		stem, ok := dbSvEstStem(r[0])
		if !ok {
			continue
		}
		n, ok := dbPricingIntOrSkip(r[1])
		if !ok {
			continue
		}
		s := dbSvEstSession{stem: stem, month: runeHead(ptQStr(r[2]), 7), waste: n}
		if i, seen := at[stem]; seen {
			out[i] = s
			continue
		}
		at[stem] = len(out)
		out = append(out, s)
	}
	return out
}

// dbSvEstSameEra compares treated and baseline sessions inside each month,
// then pools the months (upstream _measure/same_era.pooled). A pooled
// before/after comparison credits an era: if treated sessions cluster in
// months when everyone did better, the gap is the calendar's. Each month's gap
// (baseline mean minus treated mean) keeps its sign and is weighted by its
// treated sessions; only months where both groups have at least minimum
// sessions count. It returns the signed total and the sessions of the months
// that counted; the caller floors only the total.
func dbSvEstSameEra(sessions []dbSvEstSession, treated func(stem string) bool, minimum int64) (float64, int64, int64) {
	type arms struct{ t, b []int64 }
	var months []string
	byMonth := map[string]*arms{}
	for _, s := range sessions {
		a := byMonth[s.month]
		if a == nil {
			a = &arms{}
			byMonth[s.month] = a
			months = append(months, s.month)
		}
		if treated(s.stem) {
			a.t = append(a.t, s.waste)
		} else {
			a.b = append(a.b, s.waste)
		}
	}
	mean := func(v []int64) float64 {
		var sum float64
		for _, x := range v {
			sum += float64(x)
		}
		return sum / float64(len(v))
	}
	var total float64
	var nT, nB int64
	for _, m := range months {
		a := byMonth[m]
		if int64(len(a.t)) < minimum || int64(len(a.b)) < minimum || len(a.t) == 0 || len(a.b) == 0 {
			continue
		}
		total += (mean(a.b) - mean(a.t)) * float64(len(a.t))
		nT += int64(len(a.t))
		nB += int64(len(a.b))
	}
	return total, nT, nB
}

// ---- _estimate_retrieval_serve_savings ------------------------------------------------------

// dbSvEstRetrieval mirrors savings._estimate_retrieval_serve_savings(days).
func dbSvEstRetrieval(c *dbCtx, days int64) jsonObj {
	zero := func() jsonObj {
		return jsonObj{{"tokens_saved", int64(0)}, {"cost_saved_usd", 0.0}, {"served_sessions", int64(0)},
			{"baseline_sessions", int64(0)}, {"avoided_reads_per_session", int64(0)},
			{"confidence", "insufficient"}, {"evidence", "estimated"}}
	}
	if !ssStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := dbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var served, sl [][]any
	if dbSvCoreTry(func() {
		if colEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		var err error
		served, err = db.query("SELECT DISTINCT session_uuid, session_id FROM "+colCountedTable(db, "savings_events")+
			" WHERE event_type IN ('checkpoint_restore','tool_archive') AND timestamp >= ?", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.query("SELECT jsonl_path, tool_calls_json FROM session_activity "+
			"WHERE date >= ? AND tool_calls_json IS NOT NULL", cutoffDate)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero()
	}
	servedIDs := dbSvEstIDs(served, 0, 1)
	reads := map[string]int64{}
	var order []string
	for _, r := range sl {
		stem, ok := dbSvEstStem(r[0])
		if !ok {
			continue // TypeError
		}
		var calls any
		switch x := r[1].(type) {
		case string:
			v, err := jsonLoads(x)
			if err == errPyJSONUnsure {
				ptQFail("db_sv_est_tool_calls_json_unsure")
			}
			if err != nil {
				continue // JSONDecodeError
			}
			calls = v
		case []byte:
			ptQFail("db_sv_est_tool_calls_json_blob")
		default:
			continue // json.loads(int / float): TypeError
		}
		d, isObj := calls.(jsonObj)
		if !isObj {
			return zero() // .get on a list / number: AttributeError, the outer except
		}
		n, ok := dbPricingIntOrSkip(ptQGet(d, "Read", int64(0))) // int(inf) hands off
		if !ok {
			continue
		}
		if _, seen := reads[stem]; !seen {
			order = append(order, stem)
		}
		reads[stem] = n
	}
	if len(reads) == 0 {
		return zero()
	}
	var sVals, bVals []pyNum
	for _, stem := range order {
		if servedIDs["s"+stem] {
			sVals = append(sVals, pyI(reads[stem]))
		} else {
			bVals = append(bVals, pyI(reads[stem]))
		}
	}
	nS, nB := int64(len(sVals)), int64(len(bVals))
	min := dbSvEstCohortMin(c)
	if nS < min || nB < min {
		z := zero()
		z = jsonObjSet(z, "served_sessions", nS)
		return jsonObjSet(z, "baseline_sessions", nB)
	}
	avgS := pyDivN(pySumN(sVals...), pyI(nS))
	avgB := pyDivN(pySumN(bVals...), pyI(nB))
	capReads := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVOIDED_READS_CAP", 8)
	avoided := pyMinN(pyMaxN(pyFl(0.0), pySubN(avgB, avgS)), pyFl(float64(capReads)))
	perRead := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVG_READ_TOKENS", 2500)
	tokens := pyTruncInt(pyMulN(pyMulN(avoided, pyI(nS)), pyI(perRead)).f)
	return jsonObj{
		{"tokens_saved", tokens},
		{"cost_saved_usd", dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{"served_sessions", nS},
		{"baseline_sessions", nB},
		{"avoided_reads_per_session", pyRoundN(avoided, 2).f},
		{"confidence", dbSvEstConfidence(min64(nS, nB))},
		{"evidence", "estimated"},
	}
}
