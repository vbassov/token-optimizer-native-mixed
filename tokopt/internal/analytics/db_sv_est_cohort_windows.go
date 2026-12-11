//go:build windows

package analytics

// db_sv_est_cohort_windows.go: the estimated pools _merged_savings_uncached computes from
// trends.db (uncaptured runtime, loop prevention, and the three cohort comparisons), see
// db_sv_est_windows.go. Each is `try: ... except Exception: return zero` in Python.

import (
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbSvEstCohortMin is measure._CONTAMINATION_COHORT_MIN.
func dbSvEstCohortMin(c *dbcore.DbCtx) int64 {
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
	return pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(tokens), pyx.Fl(rate)), pyx.I(1_000_000)), 4).F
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
	return quality.PtQStemOf(s), true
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
		n, ok := dbcore.DbPricingIntOrSkip(r[1])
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
			if dbcore.DbPricingSQLTruthy(r[i]) {
				out[dbSvEstKey(r[i])] = true
			}
		}
	}
	return out
}

// dbSvEstKey is a hash key of a sqlite3 value (str keys are "s"+text, as a stem's).
func dbSvEstKey(v any) string {
	if f, isF := v.(float64); isF && f != f {
		pyx.PtQFail("db_sv_est_nan_session_id")
	}
	return keepwarm.DbCacheHashKey(v)
}

// ---- _estimate_uncaptured_runtime ------------------------------------------------------------

// dbSvEstUncaptured mirrors savings._estimate_uncaptured_runtime(days, compression, savings).
func dbSvEstUncaptured(c *dbcore.DbCtx, days int64, compression, savings pyx.JsonObj) pyx.JsonObj {
	zero := pyx.JsonObj{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "subagent_dispatches", V: int64(0)},
		{K: "evidence", V: "estimated"}}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var count int64
	var rows [][]any
	if dbSvCoreTry(func() {
		if store.ColEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		r, err := db.QueryRow("SELECT COUNT(DISTINCT id) FROM session_activity WHERE date >= ? "+
			"AND input_tokens IS NOT NULL AND COALESCE(is_sidechain, 0) = 0", cutoff)
		if err != nil || r == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		count, _ = r[0].(int64)
		rows, err = db.Query("SELECT subagents_json FROM session_activity "+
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
		var sd any = pyx.JsonObj{}
		switch x := r[0].(type) {
		case string:
			if x != "" {
				v, err := pyx.JsonLoads(x)
				if err == pyx.ErrPyJSONUnsure {
					pyx.PtQFail("db_sv_est_subagents_json_unsure")
				}
				if err != nil {
					continue // JSONDecodeError
				}
				sd = v
			}
		case []byte:
			pyx.PtQFail("db_sv_est_subagents_json_blob") // json.loads(bytes) decodes it
		case nil:
		default:
			continue // json.loads(int / float): TypeError
		}
		d, isObj := sd.(pyx.JsonObj)
		if !isObj {
			continue
		}
		for _, kv := range d {
			n, ok := dbcore.DbPricingIntStrict(kv.V)
			if !ok {
				continue
			}
			dispatches = pyx.AddN(pyx.I(dispatches), pyx.I(n)).I
		}
	}
	if count <= 0 || dispatches <= 0 {
		return zero
	}
	measured := pyx.AddN(pyx.I(dbcore.DbPricingPyInt(pyx.PtQGet(compression, "total_tokens", int64(0)))),
		pyx.I(dbcore.DbPricingPyInt(pyx.PtQGet(savings, "total_tokens", int64(0)))))
	perSession := pyx.DivN(measured, pyx.I(count))
	est := pyx.MulN(pyx.MulN(pyx.I(dispatches), perSession), pyx.Fl(0.5))
	if est.F != est.F || est.F-est.F != 0 {
		return zero // int() of NaN / inf raises: except Exception
	}
	tokens := pyx.TruncInt(est.F)
	if tokens <= 0 {
		return zero
	}
	return pyx.JsonObj{
		{K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{K: "subagent_dispatches", V: dispatches},
		{K: "evidence", V: "estimated"},
	}
}

// ---- _estimate_behavioral_savings ------------------------------------------------------------

// re.search(r"count=(\d+)", ...): str patterns' \d is the Unicode Nd category.
var dbSvEstCountRe = pyx.LazyRe(`count=(\p{Nd}+)`)

// dbSvEstBehavioral mirrors savings._estimate_behavioral_savings(days).
func dbSvEstBehavioral(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := pyx.JsonObj{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "loop_events", V: int64(0)},
		{K: "prevented_iterations", V: 0.0}, {K: "evidence", V: "estimated"}}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero
	}
	cutoff := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var row []any
	var details [][]any
	if dbSvCoreTry(func() {
		source := store.ColCountedTable(db, "compression_events")
		var err error
		row, err = db.QueryRow("SELECT COUNT(*), COALESCE(SUM(original_tokens - compressed_tokens), 0) "+
			"FROM "+source+" WHERE feature = 'loop_detection' AND timestamp >= ?", cutoff)
		if err != nil || row == nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		details, err = db.Query("SELECT detail FROM "+source+
			" WHERE feature = 'loop_detection' AND timestamp >= ? AND detail IS NOT NULL", cutoff)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
	}) {
		return zero
	}
	events, ok1 := dbcore.DbPricingIntOrSkip(row[0])
	saved, ok2 := dbcore.DbPricingIntOrSkip(row[1])
	if !ok1 || !ok2 {
		return zero
	}
	if events <= 0 || saved <= 0 {
		return zero
	}
	var counts []pyx.Num
	for _, r := range details {
		text := ""
		if dbcore.DbPricingSQLTruthy(r[0]) {
			if _, isBlob := r[0].([]byte); isBlob {
				pyx.PtQFail("db_sv_est_loop_detail_blob") // str(bytes) is its repr
			}
			text = pyx.PtQStr(r[0])
		}
		m := dbSvEstCountRe().FindStringSubmatch(text)
		if m == nil {
			continue
		}
		if !pyx.PtQASCII(m[1]) {
			pyx.PtQFail("db_sv_est_loop_count_unicode_digits") // int() of non-ASCII digits
		}
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			pyx.PtQFail("db_sv_est_loop_count_overflow")
		}
		counts = append(counts, pyx.I(n))
	}
	avg := pyx.Fl(0.0)
	if len(counts) > 0 {
		avg = pyx.DivN(pyx.SumN(counts...), pyx.I(int64(len(counts))))
	}
	factor := dbSvCoreFloatEnv(c, "TOKEN_OPTIMIZER_LOOP_CONTINUATION_FACTOR", 1.0, "1.0")
	est := float64(float64(saved) * factor)
	if est != est || est-est != 0 {
		return zero
	}
	tokens := pyx.TruncInt(est)
	return pyx.JsonObj{
		{K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{K: "loop_events", V: events},
		{K: "prevented_iterations", V: pyx.RoundN(avg, 1).F},
		{K: "evidence", V: "estimated"},
	}
}

// ---- _estimate_contamination_exit_savings ---------------------------------------------------

// dbSvEstContamination mirrors savings._estimate_contamination_exit_savings(days).
func dbSvEstContamination(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := func() pyx.JsonObj {
		return pyx.JsonObj{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "heeded_sessions", V: int64(0)},
			{K: "ignored_sessions", V: int64(0)}, {K: "delta_tokens_per_session", V: int64(0)},
			{K: "confidence", V: "insufficient"}, {K: "evidence", V: "estimated"}}
	}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := DbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var fired, heeded, sl [][]any
	if dbSvCoreTry(func() {
		source := store.ColCountedTable(db, "compression_events")
		var err error
		fired, err = db.Query("SELECT DISTINCT session_id FROM "+source+
			" WHERE feature='quality_nudge' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		heeded, err = db.Query("SELECT DISTINCT session_id FROM "+source+
			" WHERE feature='quality_nudge' AND verified=1 AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.Query("SELECT jsonl_path, COALESCE(stale_waste_tokens,0) FROM session_log WHERE date >= ?", cutoffDate)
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
	avg := func(heed bool) (pyx.Num, int64) {
		var vals []pyx.Num
		for k := range firedIDs {
			if heededIDs[k] != heed || !strings.HasPrefix(k, "s") {
				continue
			}
			if w, ok := waste[k[1:]]; ok {
				vals = append(vals, pyx.I(w))
			}
		}
		if len(vals) == 0 {
			return pyx.Fl(0.0), 0
		}
		return pyx.DivN(pyx.SumN(vals...), pyx.I(int64(len(vals)))), int64(len(vals))
	}
	avgHeeded, nHeeded := avg(true)
	avgIgnored, nIgnored := avg(false)
	min := dbSvEstCohortMin(c)
	if nHeeded < min || nIgnored < min {
		z := zero()
		z = quality.JsonObjSet(z, "heeded_sessions", nHeeded)
		return quality.JsonObjSet(z, "ignored_sessions", nIgnored)
	}
	delta := pyx.MaxN(pyx.Fl(0.0), pyx.SubN(avgIgnored, avgHeeded))
	tokens := pyx.TruncInt(pyx.MulN(delta, pyx.I(nHeeded)).F)
	return pyx.JsonObj{
		{K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{K: "heeded_sessions", V: nHeeded},
		{K: "ignored_sessions", V: nIgnored},
		{K: "delta_tokens_per_session", V: pyx.TruncInt(delta.F)},
		{K: "confidence", V: dbSvEstConfidence(min64(nHeeded, nIgnored))},
		{K: "evidence", V: "estimated"},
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
func dbSvEstHandover(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := func() pyx.JsonObj {
		return pyx.JsonObj{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "restored_sessions", V: int64(0)},
			{K: "baseline_sessions", V: int64(0)}, {K: "delta_tokens_per_session", V: int64(0)},
			{K: "confidence", V: "insufficient"}, {K: "evidence", V: "estimated"}}
	}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := DbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var restored, sl [][]any
	if dbSvCoreTry(func() {
		var err error
		restored, err = db.Query("SELECT DISTINCT session_id FROM "+store.ColCountedTable(db, "savings_events")+
			" WHERE event_type='checkpoint_restore' AND timestamp >= ? AND session_id IS NOT NULL", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.Query("SELECT jsonl_path, COALESCE(stale_waste_tokens,0), date FROM session_log WHERE date >= ?", cutoffDate)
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
		z = quality.JsonObjSet(z, "restored_sessions", all)
		return quality.JsonObjSet(z, "baseline_sessions", int64(len(sessions))-all)
	}
	tokens := int64(max(0, total))
	return pyx.JsonObj{
		{K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{K: "restored_sessions", V: nR},
		{K: "baseline_sessions", V: nB},
		{K: "delta_tokens_per_session", V: tokens / nR},
		{K: "confidence", V: dbSvEstConfidence(min64(nR, nB))},
		{K: "evidence", V: "estimated"},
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
		n, ok := dbcore.DbPricingIntOrSkip(r[1])
		if !ok {
			continue
		}
		s := dbSvEstSession{stem: stem, month: pyx.RuneHead(pyx.PtQStr(r[2]), 7), waste: n}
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
func dbSvEstRetrieval(c *dbcore.DbCtx, days int64) pyx.JsonObj {
	zero := func() pyx.JsonObj {
		return pyx.JsonObj{{K: "tokens_saved", V: int64(0)}, {K: "cost_saved_usd", V: 0.0}, {K: "served_sessions", V: int64(0)},
			{K: "baseline_sessions", V: int64(0)}, {K: "avoided_reads_per_session", V: int64(0)},
			{K: "confidence", V: "insufficient"}, {K: "evidence", V: "estimated"}}
	}
	if !settings.SsStructExists(c.TrendsDB) {
		return zero()
	}
	cutoffISO := DbSvCoreCutoffISO(c, days)
	cutoffDate := dbSvCoreCutoffDate(c, days)
	db := dbSvCoreDB(c)
	var served, sl [][]any
	if dbSvCoreTry(func() {
		if store.ColEnsureActivityView(db) != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		var err error
		served, err = db.Query("SELECT DISTINCT session_uuid, session_id FROM "+store.ColCountedTable(db, "savings_events")+
			" WHERE event_type IN ('checkpoint_restore','tool_archive') AND timestamp >= ?", cutoffISO)
		if err != nil {
			dbSvCoreThrow("sqlite3.Error")
		}
		sl, err = db.Query("SELECT jsonl_path, tool_calls_json FROM session_activity "+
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
			v, err := pyx.JsonLoads(x)
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("db_sv_est_tool_calls_json_unsure")
			}
			if err != nil {
				continue // JSONDecodeError
			}
			calls = v
		case []byte:
			pyx.PtQFail("db_sv_est_tool_calls_json_blob")
		default:
			continue // json.loads(int / float): TypeError
		}
		d, isObj := calls.(pyx.JsonObj)
		if !isObj {
			return zero() // .get on a list / number: AttributeError, the outer except
		}
		n, ok := dbcore.DbPricingIntOrSkip(pyx.PtQGet(d, "Read", int64(0))) // int(inf) hands off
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
	var sVals, bVals []pyx.Num
	for _, stem := range order {
		if servedIDs["s"+stem] {
			sVals = append(sVals, pyx.I(reads[stem]))
		} else {
			bVals = append(bVals, pyx.I(reads[stem]))
		}
	}
	nS, nB := int64(len(sVals)), int64(len(bVals))
	min := dbSvEstCohortMin(c)
	if nS < min || nB < min {
		z := zero()
		z = quality.JsonObjSet(z, "served_sessions", nS)
		return quality.JsonObjSet(z, "baseline_sessions", nB)
	}
	avgS := pyx.DivN(pyx.SumN(sVals...), pyx.I(nS))
	avgB := pyx.DivN(pyx.SumN(bVals...), pyx.I(nB))
	capReads := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVOIDED_READS_CAP", 8)
	avoided := pyx.MinN(pyx.MaxN(pyx.Fl(0.0), pyx.SubN(avgB, avgS)), pyx.Fl(float64(capReads)))
	perRead := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_AVG_READ_TOKENS", 2500)
	tokens := pyx.TruncInt(pyx.MulN(pyx.MulN(avoided, pyx.I(nS)), pyx.I(perRead)).F)
	return pyx.JsonObj{
		{K: "tokens_saved", V: tokens},
		{K: "cost_saved_usd", V: dbSvEstUSD(tokens, dbSvCoreWindowInputRate(c, days))},
		{K: "served_sessions", V: nS},
		{K: "baseline_sessions", V: nB},
		{K: "avoided_reads_per_session", V: pyx.RoundN(avoided, 2).F},
		{K: "confidence", V: dbSvEstConfidence(min64(nS, nB))},
		{K: "evidence", V: "estimated"},
	}
}
