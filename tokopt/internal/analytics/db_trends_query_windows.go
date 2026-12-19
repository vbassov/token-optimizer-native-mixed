package analytics

// db_trends_query_windows.go: the trends dict itself.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	dashboard._query_trends_db                      dbTrendsQuery
//	dashboard._activity_window_predicate            dbTrendsWindowPredicate
//	dashboard._query_dashboard_population_metrics   dbTrendsPopulation
//	savings._dashboard_spent_token_basis            dbTrendsSpentBasis (with _spent_daily_usage)
//	sessions._price_session_row / _session_price_buckets   dbTrendsPriceRow / DbTrendsPriceBuckets
//	sessions._load_overhead_snapshots               dbTrendsSnapshots
//	audit.score_to_band                             dbTrendsBand
//
// Every database error raises "sqlite3.Error" (the caller returns None for it).

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbTrendsBasisTopLevel = "deduplicated fresh_input + output by activity day (top-level)"
	dbTrendsBasisCombined = "deduplicated fresh_input + output by activity day (parent+delegated combined; top-level provenance incomplete)"
	dbTrendsSkillTokens   = 100 // measure.TOKENS_PER_SKILL_APPROX
)

// dbTrendsQ is conn.execute(sql, args).fetchall(); a database error raises sqlite3.Error.
func dbTrendsQ(db *platform.SQLDB, sql string, args ...any) [][]any {
	rows, err := db.Query(sql, args...)
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	return rows
}

func dbTrendsCutoff(c *dbcore.Ctx, days int) string {
	return DbSmallNaive(c).AddDate(0, 0, -days).Format("2006-01-02")
}

// dbTrendsColumns is {r[1] for r in PRAGMA table_info(session_log)}.
func dbTrendsColumns(db *platform.SQLDB) map[string]bool {
	cols := map[string]bool{}
	for _, r := range dbTrendsQ(db, "PRAGMA table_info(session_log)") {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	return cols
}

// dbTrendsWindowPredicate is _activity_window_predicate(conn, cutoff).
func dbTrendsWindowPredicate(db *platform.SQLDB, cutoff string) (string, []any) {
	if !dbTrendsColumns(db)["last_activity_day"] {
		return "", nil
	}
	return " AND (last_activity_day IS NULL OR last_activity_day >= ?)", []any{cutoff}
}

// dbTrendsEnsureView is ensure_activity_view(conn).
func dbTrendsEnsureView(db *platform.SQLDB) {
	if err := store.ColEnsureActivityView(db); err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
}

// dbTrendsNumKV is one (key, number) of a dict the query sorts by value.
type dbTrendsNumKV struct {
	k string
	v pyx.Num
}

// dbTrendsSortedDesc is dict(sorted(d.items(), key=lambda x: -x[1])).
func dbTrendsSortedDesc(items []dbTrendsNumKV) pyx.Dict {
	sort.SliceStable(items, func(i, j int) bool { return pyx.GT(items[i].v, items[j].v) })
	out := make(pyx.Dict, 0, len(items))
	for _, it := range items {
		out = append(out, pyx.DictItem{K: it.k, V: it.v.Value()})
	}
	return out
}

// dbTrendsKeyedRows is {r[0]: r[1] for r in rows} for a text key column.
func dbTrendsKeyedRows(rows [][]any) pyx.Dict {
	out := pyx.Dict{}
	for _, r := range rows {
		k, ok := r[0].(string)
		if !ok {
			pyx.Fail("db_trends_non_text_key") // None / number keys: their JSON key text is not reproduced
		}
		out = quality.JsonObjSet(out, k, dbTrendsRaw(r[1]))
	}
	return out
}

// dbTrendsQuery is _query_trends_db(conn, days): the dict, or nil (None) when the window has no
// session and every row is dated.
func dbTrendsQuery(c *dbcore.Ctx, db *platform.SQLDB, days int) pyx.Dict {
	cutoff := dbTrendsCutoff(c, days)
	dbTrendsEnsureView(db)
	windowPred, windowParams := dbTrendsWindowPredicate(db, cutoff)
	population := dbTrendsPopulation(c, db, days)
	spent := dbTrendsSpentBasis(c, db, days)
	coverage, err := dbcore.SsStructActivityCoverage(db)
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}

	row := dbTrendsQ(db, `SELECT COUNT(DISTINCT id) as cnt,
                  COALESCE(SUM(duration_minutes), 0) as total_dur,
                  COALESCE(SUM(input_tokens), 0) as total_in,
                  COALESCE(SUM(output_tokens), 0) as total_out,
                  COALESCE(SUM(message_count), 0) as total_msgs,
                  COALESCE(SUM(
                    COALESCE(cache_create_1h_tokens, 0)
                    + COALESCE(cache_create_5m_tokens, 0)
                  ), 0) as total_cache_create
           FROM session_activity WHERE date >= ?`, cutoff)[0]
	var fresh []pyx.Num
	for _, r := range dbTrendsQ(db, `SELECT input_tokens * (1.0 - COALESCE(cache_hit_rate, 0)) as bp_c,
                  COALESCE(cache_create_1h_tokens, 0) + COALESCE(cache_create_5m_tokens, 0) as cc
           FROM session_activity WHERE date >= ?`, cutoff) {
		fresh = append(fresh, pyx.MaxN(pyx.I(0), pyx.SubN(DbTrendsN(DbTrendsOr0(r[0])), DbTrendsN(DbTrendsOr0(r[1])))))
	}
	totalFreshClamped := pyx.SumN(fresh...)

	sessionCount := DbTrendsN(row[0])
	complete, _ := pyx.DictGet(coverage, "complete")
	if sessionCount.I == 0 && !sessionCount.IsF && complete == true {
		return nil
	}
	totalDuration := DbTrendsN(row[1])
	totalInput := DbTrendsN(row[2])
	totalOutput := DbTrendsN(row[3])
	totalMessages := DbTrendsN(row[4])
	totalFresh := dbTrendsIntOf(totalFreshClamped)
	totalCacheCreate := dbTrendsIntOf(DbTrendsN(row[5]))
	totalCacheRead := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(pyx.I(dbTrendsIntOf(totalInput)), pyx.I(totalFresh)), pyx.I(totalCacheCreate)))
	totalBillable := pyx.AddN(pyx.AddN(pyx.I(totalFresh), pyx.I(totalCacheCreate)), totalOutput)

	// Skill usage, model mix, subagents.
	skillRows := dbTrendsQ(db, `SELECT skill, SUM(session_count) as sess, SUM(invocations) as inv
           FROM skill_daily WHERE date >= ? GROUP BY skill ORDER BY sess DESC`, cutoff)
	skillSessions := dbTrendsKeyedRows(skillRows)
	billableModelMix := dbTrendsKeyedRows(dbTrendsQ(db, `SELECT model, SUM(total_tokens) as tot
           FROM model_daily WHERE date >= ? GROUP BY model ORDER BY tot DESC`, cutoff))
	reported := pyx.Dict{}
	var reportedCombined int64
	for _, r := range dbTrendsQ(db, "SELECT parent_daily_usage_json,daily_usage_json FROM session_log "+
		"WHERE COALESCE(is_sidechain,0)=0"+windowPred, windowParams...) {
		raw, provenance := dbTrendsSpentDailyUsage(r[0], r[1])
		usage := dbcore.PricingSafeJSONDict(raw)
		inWindow := false
		for _, day := range store.ColActivityDays(usage) {
			if day < cutoff {
				continue
			}
			inWindow = true
			models, _ := pyx.DictGet(usage, day)
			for _, kv := range models.(pyx.Dict) {
				norm, ok := prices.ColNormalizeModelName(kv.K)
				bucket, isDict := kv.V.(pyx.Dict)
				if !ok || norm == "" || !isDict {
					continue
				}
				cur, _ := pyx.DictGet(reported, norm)
				n, _ := cur.(int64)
				n = pyx.AddN(pyx.AddN(pyx.I(n), pyx.I(dbcore.PricingBucketInt(pyx.DictGetOr(bucket, "fresh_input", nil)))),
					pyx.I(dbcore.PricingBucketInt(pyx.DictGetOr(bucket, "output", nil)))).I
				reported = quality.JsonObjSet(reported, norm, n)
			}
		}
		if provenance == "combined" && inWindow {
			reportedCombined++
		}
	}
	modelMix := reported
	if len(reported) == 0 {
		modelMix = billableModelMix
	}
	subagents := dbTrendsKeyedRows(dbTrendsQ(db, `SELECT agent_type, SUM(spawn_count) as tot
           FROM subagent_daily WHERE date >= ? GROUP BY agent_type ORDER BY tot DESC`, cutoff))

	// Tool calls.
	var tools []dbTrendsNumKV
	toolIdx := map[string]int{}
	for _, tr := range dbTrendsQ(db, "SELECT tool_calls_json FROM session_activity WHERE date >= ? AND tool_calls_json IS NOT NULL", cutoff) {
		var calls any
		switch x := tr[0].(type) {
		case string:
			v, err := pyx.Loads(x)
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("db_trends_tool_calls_unsure")
			}
			if err != nil {
				continue // JSONDecodeError
			}
			calls = v
		case []byte:
			pyx.Fail("db_trends_tool_calls_blob")
		default:
			continue // TypeError
		}
		for _, kv := range dbTrendsDict(calls) {
			n, ok := pyx.NumOf(kv.V)
			if !ok {
				break // TypeError: the rest of this row is skipped
			}
			if i, seen := toolIdx[kv.K]; seen {
				tools[i].v = pyx.AddN(tools[i].v, n)
			} else {
				toolIdx[kv.K] = len(tools)
				tools = append(tools, dbTrendsNumKV{kv.K, pyx.AddN(pyx.I(0), n)})
			}
		}
	}
	totalTools := dbTrendsSortedDesc(tools)

	// Installed skills vs used.
	snap := dbTrendsSnapshot(c)
	components, _ := pyx.DictGet(snap, "components")
	installed, nameToDir := dbTrendsSkillNames(components)
	used := map[string]bool{}
	for _, kv := range skillSessions {
		s := kv.K
		switch {
		case installed[s]:
			used[s] = true
		case dbTrendsHas(nameToDir, s):
			dbTrendsUseDir(used, nameToDir, s)
		case strings.Contains(s, ":"):
			parent, _, _ := strings.Cut(s, ":")
			switch {
			case installed[parent]:
				used[parent] = true
			case dbTrendsHas(nameToDir, parent):
				dbTrendsUseDir(used, nameToDir, parent)
			default:
				used[s] = true
			}
		default:
			used[s] = true
		}
	}
	var neverUsed []string
	for s := range installed {
		if !used[s] {
			neverUsed = append(neverUsed, s)
		}
	}
	sort.Strings(neverUsed)
	neverUsedList := make([]any, len(neverUsed))
	for i, s := range neverUsed {
		neverUsedList[i] = s
	}

	// Trajectory.
	snapshots := dbTrendsSnapshots(c)
	totals, _ := pyx.DictGet(snap, "totals")
	currentTotal := any(int64(0))
	if t, ok := totals.(pyx.Dict); ok {
		if v, has := pyx.DictGet(t, "estimated_total"); has {
			currentTotal = v
		}
	} else {
		dbTrendsThrow("AttributeError")
	}

	// Daily breakdown.
	tier := DbSmallPricingTier(c)
	type dayEntry struct {
		date     string
		sessions int64
		in, out  int64
		skills   []dbTrendsNumKV
		skillIdx map[string]int
		details  []pyx.Dict
	}
	daily := map[string]*dayEntry{}
	var dayOrder []*dayEntry
	dayOf := func(date string) *dayEntry {
		if d, ok := daily[date]; ok {
			return d
		}
		d := &dayEntry{date: date, skillIdx: map[string]int{}}
		daily[date] = d
		dayOrder = append(dayOrder, d)
		return d
	}
	totalCost := 0.0
	var pricedTokens, unpricedTokens, unpricedSessions int64
	sessionRows := dbTrendsQ(db, `SELECT date, jsonl_path, duration_minutes, input_tokens, output_tokens,
                  message_count, api_calls, cache_hit_rate,
                  cache_create_1h_tokens, cache_create_5m_tokens,
                  avg_call_gap_seconds, max_call_gap_seconds, p95_call_gap_seconds, skills_json,
                  subagents_json, model_usage_json, slug, topic, project,
                  model_usage_breakdown_json, daily_usage_json, parent_daily_usage_json,
                  quality_score, quality_grade
           FROM session_log WHERE 1=1`+windowPred+` ORDER BY date DESC`, windowParams...)
	for _, sr := range sessionRows {
		skills := dbTrendsLoadsOrEmpty(sr[13])
		subMeta := dbTrendsLoadsOrEmpty(sr[14])
		inpTotal := DbTrendsOr0(sr[3])
		outTotal := DbTrendsOr0(sr[4])
		chrVal := DbTrendsN(DbTrendsOr0(sr[7]))
		cc1h := DbTrendsOr0(sr[8])
		cc5m := DbTrendsOr0(sr[9])
		priced := dbTrendsPriceRow(c, sr, tier)
		var slices []DbTrendsSlice
		primary := ""
		for _, sl := range priced.slices {
			if sl.Date >= cutoff {
				slices = append(slices, sl)
				if sl.Date > primary {
					primary = sl.Date
				}
			}
		}
		var windowUnpriced int64
		jsonlPath := dbTrendsRaw(sr[1])
		for _, sl := range slices {
			d := dayOf(sl.Date)
			d.sessions++
			d.in = pyx.AddN(pyx.I(d.in), pyx.I(sl.in)).I
			d.out = pyx.AddN(pyx.I(d.out), pyx.I(sl.out)).I
			if sl.Date == primary {
				for _, kv := range dbTrendsDict(skills) {
					n, ok := pyx.NumOf(kv.V)
					if !ok {
						dbTrendsThrow("TypeError")
					}
					if i, seen := d.skillIdx[kv.K]; seen {
						d.skills[i].v = pyx.AddN(d.skills[i].v, n)
					} else {
						d.skillIdx[kv.K] = len(d.skills)
						d.skills = append(d.skills, dbTrendsNumKV{kv.K, pyx.AddN(pyx.I(0), n)})
					}
				}
			}
			totalCost = float64(totalCost + sl.Cost)
			pricedTokens = pyx.AddN(pyx.I(pricedTokens), pyx.I(sl.Priced)).I
			unpricedTokens = pyx.AddN(pyx.I(unpricedTokens), pyx.I(sl.Unpriced)).I
			windowUnpriced += sl.Unpriced

			model := priced.dom
			if norm, ok := prices.ColNormalizeModelName(priced.dom); ok && norm != "" {
				model = norm
			}
			modelCount := int64(1)
			if len(priced.mu) > 0 {
				modelCount = int64(len(priced.mu))
			}
			sd := pyx.Dict{
				{K: "metadata_basis", V: "lifetime session metadata; day_input/output and cost describe activity"},
				{K: "duration_minutes", V: pyx.RoundN(DbTrendsN(DbTrendsOr0(sr[2])), 1).Value()},
				{K: "input_tokens", V: inpTotal},
				{K: "output_tokens", V: outTotal},
				{K: "message_count", V: DbTrendsOr0(sr[5])},
				{K: "api_calls", V: DbTrendsOr0(sr[6])},
				{K: "skills", V: dbTrendsKeys(dbTrendsDict(skills))},
				{K: "subagents", V: dbTrendsKeys(dbTrendsDict(subMeta))},
				{K: "cache_hit_rate", V: pyx.RoundN(chrVal, 3).Value()},
				{K: "cache_create_1h_tokens", V: cc1h},
				{K: "cache_create_5m_tokens", V: cc5m},
				{K: "avg_call_gap_seconds", V: dbTrendsRaw(sr[10])},
				{K: "max_call_gap_seconds", V: dbTrendsRaw(sr[11])},
				{K: "p95_call_gap_seconds", V: dbTrendsRaw(sr[12])},
				{K: "slug", V: dbTrendsRaw(sr[16])},
				{K: "session_key", V: dbTrendsSessionKey(jsonlPath)},
				{K: "jsonl_path", V: jsonlPath},
				{K: "topic", V: dbTrendsRaw(sr[17])},
				{K: "project", V: dbTrendsProject(sr[18])},
				{K: "model_costs", V: sl.byModel},
				{K: "cost_usd", V: pyx.RoundN(pyx.Fl(sl.Cost), 4).Value()},
				{K: "session_cost_usd", V: pyx.RoundN(priced.total, 4).Value()},
				{K: "day_input_tokens", V: sl.in},
				{K: "day_output_tokens", V: sl.out},
				{K: "spans_days", V: len(priced.du) > 1},
				{K: "continuation", V: sl.Date != primary},
				{K: "cost_priced_tokens", V: sl.Priced},
				{K: "cost_unpriced_tokens", V: sl.Unpriced},
				{K: "model", V: model},
				{K: "model_count", V: modelCount},
			}
			sd = append(sd, dbTrendsQualityFields(c, jsonlPath)...)
			d.details = append(d.details, sd)
		}
		if windowUnpriced > 0 {
			unpricedSessions++
		}
	}

	sort.SliceStable(dayOrder, func(i, j int) bool { return dayOrder[i].date > dayOrder[j].date })
	gradeRank := map[string]int{"F": 0, "D": 1, "C": 2, "B": 3, "A": 4, "S": 5}
	dailySorted := make([]any, 0, len(dayOrder))
	for _, d := range dayOrder {
		skillsUsed := make(pyx.Dict, 0, len(d.skills))
		for _, kv := range d.skills {
			skillsUsed = append(skillsUsed, pyx.DictItem{K: kv.k, V: kv.v.Value()})
		}
		details := make([]any, len(d.details))
		var costs []pyx.Num
		var dp, du int64
		var scores []pyx.Num
		var worst any
		worstRank := 0
		haveWorst := false
		for i, sd := range d.details {
			details[i] = sd
			cost := settings.SsStructObjVal(sd, "cost_usd")
			cn, _ := pyx.NumOf(cost)
			if !cn.Truthy() {
				cn = pyx.Fl(0)
			}
			costs = append(costs, pyx.Fl(cn.Float()))
			dp = pyx.AddN(pyx.I(dp), pyx.I(dbTrendsInt(settings.SsStructObjVal(sd, "cost_priced_tokens")))).I
			du = pyx.AddN(pyx.I(du), pyx.I(dbTrendsInt(settings.SsStructObjVal(sd, "cost_unpriced_tokens")))).I
			measured := pyx.PtQTruthy(settings.SsStructObjVal(sd, "quality_measured"))
			if score := settings.SsStructObjVal(sd, "quality_score"); measured && score != nil {
				f, st := pyx.FloatAny(score)
				switch st {
				case pyx.FloatOK:
				case pyx.FloatValueError:
					dbTrendsThrow("ValueError")
				default:
					dbTrendsThrow("TypeError")
				}
				scores = append(scores, pyx.Fl(f))
			}
			if grade := settings.SsStructObjVal(sd, "quality_grade"); measured && pyx.PtQTruthy(grade) {
				rank := 999
				switch g := grade.(type) {
				case string:
					if r, ok := gradeRank[g]; ok {
						rank = r
					}
				case []any, pyx.Dict:
					dbTrendsThrow("TypeError") // unhashable
				}
				if !haveWorst || rank < worstRank {
					worst, worstRank, haveWorst = grade, rank, true
				}
			}
		}
		day := pyx.Dict{
			{K: "date", V: d.date},
			{K: "sessions", V: d.sessions},
			{K: "total_input", V: d.in},
			{K: "total_output", V: d.out},
			{K: "skills_used", V: skillsUsed},
			{K: "session_details", V: details},
			{K: "total_cost_usd", V: pyx.RoundN(pyx.SumN(costs...), 4).Value()},
			{K: "cost_priced_tokens", V: dp},
			{K: "cost_unpriced_tokens", V: du},
		}
		if len(scores) > 0 {
			day = append(day, pyx.DictItem{K: "avg_quality_score", V: pyx.RoundN(pyx.DivN(pyx.SumN(scores...), pyx.I(int64(len(scores)))), 1).Value()})
		}
		if haveWorst {
			day = append(day, pyx.DictItem{K: "worst_grade", V: worst})
		}
		dailySorted = append(dailySorted, day)
	}

	var qualityTrend []any
	for _, r := range dbTrendsQ(db, `SELECT date,
                  AVG(quality_score) as avg_q,
                  MIN(quality_score) as min_q,
                  MAX(quality_score) as max_q,
                  COUNT(*) as n
           FROM session_log
           WHERE date >= ? AND quality_score IS NOT NULL AND quality_grade != '?'
           GROUP BY date ORDER BY date`, cutoff) {
		qualityTrend = append(qualityTrend, pyx.Dict{
			{K: "date", V: dbTrendsRaw(r[0])},
			{K: "avg_quality", V: pyx.RoundN(DbTrendsN(r[1]), 1).Value()},
			{K: "min_quality", V: pyx.RoundN(DbTrendsN(r[2]), 1).Value()},
			{K: "max_quality", V: pyx.RoundN(DbTrendsN(r[3]), 1).Value()},
			{K: "sessions", V: dbTrendsRaw(r[4])},
		})
	}
	if qualityTrend == nil {
		qualityTrend = []any{}
	}

	// Sort the skill usage last, where Python's dict(sorted(...)) in the return statement runs.
	var skillItems []dbTrendsNumKV
	for _, kv := range skillSessions {
		n, ok := pyx.NumOf(kv.V)
		if !ok {
			dbTrendsThrow("TypeError") // -None
		}
		skillItems = append(skillItems, dbTrendsNumKV{kv.K, n})
	}

	avgDur, avgIn, avgOut := any(int64(0)), any(int64(0)), any(int64(0))
	if sessionCount.Truthy() {
		avgDur = pyx.RoundN(pyx.DivN(totalDuration, sessionCount), 1).Value()
		avgIn = pyx.Round0(pyx.DivN(totalInput, sessionCount))
		avgOut = pyx.Round0(pyx.DivN(totalOutput, sessionCount))
	}
	var costNote any
	if unpricedTokens != 0 {
		costNote = "Costs exclude sessions whose logs do not expose a recognized model id."
	}
	tokens, _ := pyx.DictGet(spent, "tokens")
	coveragePct := pyx.RoundN(pyx.DivN(pyx.MulN(pyx.I(100), pyx.I(pricedTokens)),
		pyx.MaxN(pyx.AddN(pyx.I(pricedTokens), pyx.I(unpricedTokens)), pyx.I(1))), 1).Value()
	return pyx.Dict{
		{K: "period_days", V: int64(days)},
		{K: "session_count", V: sessionCount.Value()},
		{K: "total_input_tokens", V: totalInput.Value()},
		{K: "total_output_tokens", V: totalOutput.Value()},
		{K: "total_fresh_input", V: totalFresh},
		{K: "total_cache_read", V: totalCacheRead.Value()},
		{K: "total_cache_create", V: totalCacheCreate},
		{K: "total_tokens", V: tokens},
		{K: "total_billable_tokens", V: totalBillable.Value()},
		{K: "spent_token_basis", V: spent},
		{K: "activity_coverage", V: coverage},
		{K: "total_tokens_raw", V: pyx.AddN(totalInput, totalOutput).Value()},
		{K: "total_messages", V: totalMessages.Value()},
		{K: "avg_duration_minutes", V: avgDur},
		{K: "avg_input_tokens", V: avgIn},
		{K: "avg_output_tokens", V: avgOut},
		{K: "skills", V: pyx.Dict{
			{K: "used", V: dbTrendsSortedDesc(skillItems)},
			{K: "installed_count", V: int64(len(installed))},
			{K: "never_used", V: neverUsedList},
			{K: "never_used_overhead", V: int64(len(neverUsed)) * dbTrendsSkillTokens},
		}},
		{K: "subagents", V: subagents},
		{K: "model_mix", V: modelMix},
		{K: "billable_model_mix", V: billableModelMix},
		{K: "model_mix_combined_fallback_rows", V: reportedCombined},
		{K: "tool_calls", V: totalTools},
		{K: "trajectory", V: pyx.Dict{{K: "snapshots", V: snapshots}, {K: "current_total", V: currentTotal}}},
		{K: "daily", V: dailySorted},
		{K: "total_cost_usd", V: pyx.RoundN(pyx.Fl(totalCost), 4).Value()},
		{K: "cost_priced_tokens", V: pricedTokens},
		{K: "cost_unpriced_tokens", V: unpricedTokens},
		{K: "cost_unpriced_sessions", V: unpricedSessions},
		{K: "cost_coverage_pct", V: coveragePct},
		{K: "cost_note", V: costNote},
		{K: "quality_trend", V: qualityTrend},
		{K: "pricing_tier", V: tier},
		{K: "pricing_tier_label", V: DbSmallPricingTierLabel(tier)},
		{K: "source", V: "sqlite"},
		{K: "population_metrics", V: population},
		{K: "lifetime", V: dbTrendsLifetime(c, db, tier)},
	}
}

// dbTrendsIntOf is int(n) for a number.
func dbTrendsIntOf(n pyx.Num) int64 {
	if !n.IsF {
		return n.I
	}
	if n.F != n.F {
		dbTrendsThrow("ValueError")
	}
	if n.F-n.F != 0 {
		dbTrendsThrow("OverflowError")
	}
	return pyx.TruncInt(n.F)
}

// dbTrendsKeys is list(d.keys()).
func dbTrendsKeys(d pyx.Dict) []any {
	out := make([]any, len(d))
	for i, kv := range d {
		out[i] = kv.K
	}
	return out
}

func dbTrendsHas(d pyx.Dict, k string) bool { _, ok := pyx.DictGet(d, k); return ok }

// dbTrendsUseDir is used_skills.add(name_to_dir[s]).
func dbTrendsUseDir(used map[string]bool, nameToDir pyx.Dict, s string) {
	switch v := settings.SsStructObjVal(nameToDir, s).(type) {
	case string:
		used[v] = true
	case []any, pyx.Dict:
		dbTrendsThrow("TypeError") // unhashable
	} // other scalars never equal an installed (str) name
}

// dbTrendsSnapshot is the snapshot unit's dict (components, totals, ...).
func dbTrendsSnapshot(c *dbcore.Ctx) pyx.Dict {
	r, err := c.Result("snapshot")
	if err != nil {
		pyx.Fail("db_trends_snapshot_unavailable")
	}
	v, _ := dbcore.DbGet(r, "snapshot")
	snap, ok := v.(pyx.Dict)
	if !ok {
		pyx.Fail("db_trends_snapshot_not_dict")
	}
	return snap
}

// dbTrendsSkillNames is set(components.get("skills", {}).get("names", [])) and the skills'
// name_to_dir map.
func dbTrendsSkillNames(components any) (map[string]bool, pyx.Dict) {
	comp, ok := components.(pyx.Dict)
	if !ok {
		pyx.Fail("db_trends_components_not_dict")
	}
	skills, has := pyx.DictGet(comp, "skills")
	if !has {
		skills = pyx.Dict{}
	}
	sd, ok := skills.(pyx.Dict)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	installed := map[string]bool{}
	names, has := pyx.DictGet(sd, "names")
	if has {
		list, ok := names.([]any)
		if !ok {
			pyx.Fail("db_trends_skill_names_not_list")
		}
		for _, n := range list {
			s, ok := n.(string)
			if !ok {
				pyx.Fail("db_trends_skill_name_not_str")
			}
			installed[s] = true
		}
	}
	nameToDir := pyx.Dict{}
	if v, has := pyx.DictGet(sd, "name_to_dir"); has {
		d, ok := v.(pyx.Dict)
		if !ok {
			pyx.Fail("db_trends_name_to_dir_not_dict")
		}
		nameToDir = d
	}
	return installed, nameToDir
}

// dbTrendsProject is _clean_project_name(sr["project"]).
func dbTrendsProject(v any) string {
	v = dbTrendsRaw(v)
	if !pyx.PtQTruthy(v) {
		return "unknown"
	}
	s, ok := v.(string)
	if !ok {
		dbTrendsThrow("TypeError") // re.sub on a number
	}
	return collect.CleanProjectName(s)
}

// dbTrendsQualityFields are the four quality keys of a session detail (the per-session quality
// cache of the current score version, else unmeasured). A session has a detail per day and the
// trends query runs three times per build: each cache file is read once per build (the build
// itself never writes one), and only the four keys are kept.
func dbTrendsQualityFields(c *dbcore.Ctx, jsonlPath any) pyx.Dict {
	if p, ok := jsonlPath.(string); ok && p != "" {
		return c.Memo("db_trends.quality_fields:"+p, func() any { return dbTrendsQualityFieldsRead(c, jsonlPath) }).(pyx.Dict)
	}
	return dbTrendsQualityFieldsRead(c, jsonlPath)
}

func dbTrendsQualityFieldsRead(c *dbcore.Ctx, jsonlPath any) pyx.Dict {
	qc := pyx.Dict{}
	name := ""
	switch p := jsonlPath.(type) {
	case nil:
	case string:
		if p == "" {
			pyx.Fail("db_trends_empty_jsonl_path")
		}
		path := filepath.Join(c.Env.CacheDir, "quality-cache-"+quality.PtQStemOf(p)+".json")
		f := platform.ReadJSONOrSkip(path, false)
		if f.State == platform.JsonFileOK {
			if d, ok := f.V.(pyx.Dict); ok {
				qc = d
			} else if pyx.PtQTruthy(f.V) {
				dbTrendsThrow("AttributeError") // qc.get
			}
		}
		name = filepath.Base(dbTrendsPathStr(p))
	default:
		pyx.Fail("db_trends_jsonl_path_not_str")
	}
	sv, _ := pyx.DictGet(qc, "score_version")
	if sv != nil && settings.SsPyEqual(sv, json.Number("3")) {
		if sf, _ := pyx.DictGet(qc, "session_file"); sf != nil && settings.SsPyEqual(sf, name) {
			score, _ := pyx.DictGet(qc, "score")
			grade, has := pyx.DictGet(qc, "grade")
			if !has {
				grade = "?"
			}
			measured, has := pyx.DictGet(qc, "measured")
			if !has {
				measured = false
			}
			band := any("Unmeasured")
			if pyx.PtQTruthy(measured) {
				s, has := pyx.DictGet(qc, "score")
				if !has {
					dbTrendsThrow("KeyError")
				}
				band = dbTrendsBand(s)
			}
			return pyx.Dict{{K: "quality_score", V: score}, {K: "quality_grade", V: grade}, {K: "quality_measured", V: measured}, {K: "quality_band", V: band}}
		}
	}
	return pyx.Dict{{K: "quality_score", V: nil}, {K: "quality_grade", V: "?"}, {K: "quality_measured", V: false}, {K: "quality_band", V: "Unmeasured"}}
}

// dbTrendsBand is audit.score_to_band(score).
func dbTrendsBand(score any) string {
	n, ok := pyx.NumOf(score)
	if !ok {
		dbTrendsThrow("TypeError")
	}
	switch {
	case pyx.GE(n, pyx.I(80)):
		return "Good"
	case pyx.GE(n, pyx.I(60)):
		return "Fair"
	case pyx.GE(n, pyx.I(40)):
		return "Needs Work"
	}
	return "Poor"
}

// ---- _query_dashboard_population_metrics / _dashboard_spent_token_basis --------------------------

// dbTrendsPopulation is _query_dashboard_population_metrics(conn, days).
func dbTrendsPopulation(c *dbcore.Ctx, db *platform.SQLDB, days int) pyx.Dict {
	dbTrendsEnsureView(db)
	row := dbTrendsQ(db, `SELECT COUNT(*) AS all_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=0 THEN 1 ELSE 0 END) AS main_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=1 THEN 1 ELSE 0 END) AS delegated_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=0 AND COALESCE(message_count,0)>=20 THEN 1 ELSE 0 END) AS eligible_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=1 OR COALESCE(message_count,0)<20 THEN 1 ELSE 0 END) AS ineligible_n,
                  AVG(CASE WHEN COALESCE(is_sidechain,0)=0 AND COALESCE(message_count,0)>=20 THEN cache_hit_rate END) AS eligible_hit,
                  AVG(CASE WHEN COALESCE(is_sidechain,0)=1 OR COALESCE(message_count,0)<20 THEN cache_hit_rate END) AS ineligible_hit
           FROM session_log WHERE rowid IN (SELECT id FROM session_activity WHERE date >= ?)`, dbTrendsCutoff(c, days))[0]
	i := func(v any) int64 { return dbTrendsIntOf(DbTrendsN(DbTrendsOr0(v))) }
	f := func(v any) any { return pyx.RoundN(pyx.Fl(DbTrendsN(DbTrendsOr0(v)).Float()), 4).Value() }
	return pyx.Dict{
		{K: "all_sessions", V: i(row[0])},
		{K: "main_work_sessions", V: i(row[1])},
		{K: "delegated_sessions", V: i(row[2])},
		{K: "cache_eligible_main_sessions", V: i(row[3])},
		{K: "cache_ineligible_sessions", V: i(row[4])},
		{K: "cache_eligible_main_hit_rate", V: f(row[5])},
		{K: "cache_ineligible_hit_rate", V: f(row[6])},
	}
}

// dbTrendsSpentDailyUsage is savings._spent_daily_usage(parent_raw, combined_raw).
func dbTrendsSpentDailyUsage(parent, combined any) (any, string) {
	if parent != nil {
		return parent, "parent"
	}
	if combined != nil {
		return combined, "combined"
	}
	return nil, "none"
}

// dbTrendsSpentBasis is savings._dashboard_spent_token_basis(conn, days).
func dbTrendsSpentBasis(c *dbcore.Ctx, db *platform.SQLDB, days int) pyx.Dict {
	cutoff := dbTrendsCutoff(c, days)
	cols := dbTrendsColumns(db)
	parent, daily, side := "NULL", "NULL", "0"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	if cols["daily_usage_json"] {
		daily = "daily_usage_json"
	}
	if cols["is_sidechain"] {
		side = "COALESCE(is_sidechain,0)"
	}
	var total pyx.Num = pyx.I(0)
	var incomplete, combinedRows int64
	for _, r := range dbTrendsQ(db, "SELECT "+parent+", "+daily+" FROM session_log WHERE "+side+"=0") {
		raw, provenance := dbTrendsSpentDailyUsage(r[0], r[1])
		var usage any
		switch x := raw.(type) {
		case string:
			v, err := pyx.Loads(x)
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("db_trends_daily_usage_unsure")
			}
			if err == nil {
				usage = v
			}
		case []byte:
			pyx.Fail("db_trends_daily_usage_blob")
		}
		u, valid := usage.(pyx.Dict)
		if !valid {
			u = pyx.Dict{}
		}
		dated := store.ColActivityDays(u)
		isDated := map[string]bool{}
		for _, d := range dated {
			isDated[d] = true
		}
		undated := false
		for _, kv := range u {
			if !isDated[kv.K] {
				undated = true
				break
			}
		}
		if !valid || (len(u) == 0 && provenance != "parent") || undated {
			incomplete++
		}
		inWindow := false
		for _, day := range dated {
			if day < cutoff {
				continue
			}
			inWindow = true
			models, _ := pyx.DictGet(u, day)
			for _, kv := range models.(pyx.Dict) {
				if bucket, ok := kv.V.(pyx.Dict); ok {
					total = pyx.AddN(total, pyx.AddN(pyx.I(dbcore.PricingBucketInt(pyx.DictGetOr(bucket, "fresh_input", nil))),
						pyx.I(dbcore.PricingBucketInt(pyx.DictGetOr(bucket, "output", nil)))))
				}
			}
		}
		if provenance == "combined" && inWindow {
			combinedRows++
		}
	}
	basis := dbTrendsBasisTopLevel
	if combinedRows != 0 {
		basis = dbTrendsBasisCombined
	}
	return pyx.Dict{
		{K: "tokens", V: total.I},
		{K: "basis", V: basis},
		{K: "complete", V: incomplete == 0 && combinedRows == 0},
		{K: "fallback_rows", V: incomplete},
		{K: "combined_fallback_rows", V: combinedRows},
	}
}

// ---- _price_session_row ------------------------------------------------------------------------

// DbTrendsSlice is one [date, cost, priced, unpriced, input, output] of _price_session_row.
type DbTrendsSlice struct {
	byModel                   pyx.Dict
	Date                      string
	Cost                      float64
	Priced, Unpriced, in, out int64
}

type dbTrendsPriced struct {
	total  pyx.Num // total_cost (an int 0 when no day holds a dict)
	slices []DbTrendsSlice
	dom    string
	mu, du pyx.Dict
}

// DbTrendsPriceBuckets is sessions._session_price_buckets(mb, pricing_tier).
func DbTrendsPriceBuckets(c *dbcore.Ctx, mb pyx.Dict, tier string) (priced, unpriced int64) {
	for _, kv := range mb {
		parts, ok := kv.V.(pyx.Dict)
		if !ok {
			continue
		}
		n := pyx.I(0)
		for _, k := range []string{"fresh_input", "cache_read", "cache_create", "output"} {
			n = pyx.AddN(n, pyx.I(dbTrendsInt(pyx.DictGetOr(parts, k, nil))))
		}
		if dbcore.PricingIsPriced(c, kv.K, tier) {
			priced = pyx.AddN(pyx.I(priced), n).I
		} else {
			unpriced = pyx.AddN(pyx.I(unpriced), n).I
		}
	}
	return priced, unpriced
}

// dbTrendsPriceRow is sessions._price_session_row(sr, pricing_tier) for a session_rows row of
// dbTrendsQuery (the parts the dashboard reads).
func dbTrendsPriceRow(c *dbcore.Ctx, sr []any, tier string) dbTrendsPriced {
	inp := DbTrendsN(DbTrendsOr0(sr[3]))
	out := DbTrendsN(DbTrendsOr0(sr[4]))
	chr := DbTrendsN(DbTrendsOr0(sr[7]))
	cacheReadEst := pyx.I(pyx.PtQSafeInt(pyx.MulN(inp, chr).Value()))
	cc1h := DbTrendsN(DbTrendsOr0(sr[8]))
	cc5m := DbTrendsN(DbTrendsOr0(sr[9]))
	ccTotal := pyx.AddN(cc1h, cc5m)
	uncached := pyx.MaxN(pyx.I(0), pyx.SubN(pyx.SubN(inp, cacheReadEst), ccTotal))

	mu := dbcore.PricingSafeJSONDict(sr[15])
	dom := "unknown"
	if len(mu) > 0 {
		var best pyx.Num
		dom = mu[0].K
		for i, kv := range mu {
			if len(mu) == 1 {
				break // max() of one key compares nothing
			}
			n, ok := pyx.NumOf(kv.V)
			if !ok {
				pyx.Fail("db_trends_model_usage_not_number")
			}
			if i == 0 || pyx.GT(n, best) {
				dom, best = kv.K, n
			}
		}
	}
	mb := dbcore.PricingSafeJSONDict(sr[19])
	du := dbcore.PricingSafeJSONDict(sr[20])
	if len(du) == 0 {
		du = dbcore.PricingSafeJSONDict(sr[21])
	}
	if len(mb) > 0 {
		DbTrendsPriceBuckets(c, mb, tier) // raises where Python's does
	}
	split := cc1h.Truthy() || cc5m.Truthy()
	var a1, a5 any
	if split {
		a1, a5 = cc1h.Value(), cc5m.Value()
	}
	sessionCost := dbcore.PricingCostFromBreakdown(c, mb, tier, a1, a5)
	if sessionCost == 0.0 {
		if split {
			sessionCost = dbcore.PricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, &cc1h, &cc5m, false)
		} else {
			sessionCost = dbcore.PricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, nil, nil, false)
		}
	}

	res := dbTrendsPriced{dom: dom, mu: mu, du: du}
	if len(du) == 0 {
		res.total = pyx.Fl(sessionCost)
		return res
	}
	valid := map[string]bool{}
	for _, d := range store.ColActivityDays(du) {
		valid[d] = true
	}
	byDay := map[string]pyx.Dict{}
	var days []string
	for _, kv := range du {
		dayMB, ok := kv.V.(pyx.Dict)
		if !ok || !valid[kv.K] {
			continue
		}
		merged := pyx.Dict{}
		for _, m := range dayMB {
			parts, ok := m.V.(pyx.Dict)
			if !ok {
				continue
			}
			dst, _ := pyx.DictGet(merged, m.K)
			dd, _ := dst.(pyx.Dict)
			if dd == nil {
				dd = pyx.Dict{}
			}
			for _, p := range parts {
				cur, _ := pyx.DictGet(dd, p.K)
				dd = quality.JsonObjSet(dd, p.K, pyx.AddN(pyx.I(dbTrendsInt(cur)), pyx.I(dbTrendsInt(p.V))).I)
			}
			merged = quality.JsonObjSet(merged, m.K, dd)
		}
		if _, seen := byDay[kv.K]; !seen {
			days = append(days, kv.K)
		}
		byDay[kv.K] = merged
	}
	sort.Strings(days)
	for _, day := range days {
		dayMB := byDay[day]
		sl := DbTrendsSlice{Date: day, Cost: dbcore.PricingCostFromBreakdown(c, dayMB, tier, nil, nil)}
		sl.Priced, sl.Unpriced = DbTrendsPriceBuckets(c, dayMB, tier)
		for _, kv := range dayMB {
			cost := sl.Cost
			if len(dayMB) > 1 {
				cost = dbcore.PricingCostFromBreakdown(c, pyx.Dict{kv}, tier, nil, nil)
			}
			sl.byModel = append(sl.byModel, pyx.DictItem{K: kv.K, V: cost})
			p, ok := kv.V.(pyx.Dict)
			if !ok {
				continue
			}
			for _, k := range []string{"fresh_input", "cache_read", "cache_create"} {
				sl.in = pyx.AddN(pyx.I(sl.in), pyx.I(dbTrendsInt(pyx.DictGetOr(p, k, nil)))).I
			}
			sl.out = pyx.AddN(pyx.I(sl.out), pyx.I(dbTrendsInt(pyx.DictGetOr(p, "output", nil)))).I
		}
		res.slices = append(res.slices, sl)
	}
	var costs []pyx.Num
	for _, kv := range du {
		if models, ok := kv.V.(pyx.Dict); ok {
			costs = append(costs, pyx.Fl(dbcore.PricingCostFromBreakdown(c, models, tier, nil, nil)))
		}
	}
	res.total = pyx.SumN(costs...)
	return res
}

// ---- _load_overhead_snapshots ----------------------------------------------------------------

// dbTrendsSnapshots is sessions._load_overhead_snapshots(): SNAPSHOT_DIR/snapshot_*.json, sorted by
// timestamp.
func dbTrendsSnapshots(c *dbcore.Ctx) []any {
	out := []any{}
	if !settings.SsStructExists(c.SnapshotDir) {
		return out
	}
	names, _ := settings.SsStructListDir(c.SnapshotDir)
	var matched []string
	for _, n := range names {
		low := strings.ToLower(n)
		if strings.HasPrefix(low, "snapshot_") && strings.HasSuffix(low, ".json") && len(low) >= len("snapshot_.json") {
			matched = append(matched, n)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return strings.ToLower(matched[i]) < strings.ToLower(matched[j]) })
	type snap struct {
		obj pyx.Dict
		ts  any
	}
	var snaps []snap
	for _, n := range matched {
		f := platform.ReadJSONOrSkip(filepath.Join(c.SnapshotDir, n), false)
		switch f.State {
		case platform.JsonFileOK:
		case platform.JsonFileBadUTF8:
			dbTrendsThrow("UnicodeDecodeError")
		default:
			continue // OSError / JSONDecodeError
		}
		data, ok := f.V.(pyx.Dict)
		if !ok {
			dbTrendsThrow("AttributeError")
		}
		label, has := pyx.DictGet(data, "label")
		if !has {
			label = platform.PathStem(n)
		}
		ts, has := pyx.DictGet(data, "timestamp")
		if !has {
			ts = ""
		}
		totals, has := pyx.DictGet(data, "totals")
		if !has {
			totals = pyx.Dict{}
		}
		td, ok := totals.(pyx.Dict)
		if !ok {
			dbTrendsThrow("AttributeError")
		}
		total, has := pyx.DictGet(td, "estimated_total")
		if !has {
			total = int64(0)
		}
		snaps = append(snaps, snap{pyx.Dict{{K: "label", V: label}, {K: "timestamp", V: ts}, {K: "total", V: total}}, ts})
	}
	if len(snaps) > 1 {
		for _, s := range snaps {
			if _, ok := s.ts.(string); !ok {
				pyx.Fail("db_trends_snapshot_timestamp_not_str")
			}
		}
	}
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].ts.(string) < snaps[j].ts.(string) })
	for _, s := range snaps {
		out = append(out, s.obj)
	}
	return out
}
