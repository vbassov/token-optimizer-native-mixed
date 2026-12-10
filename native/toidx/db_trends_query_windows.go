package main

// db_trends_query_windows.go: the trends dict itself.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	dashboard._query_trends_db                      dbTrendsQuery
//	dashboard._activity_window_predicate            dbTrendsWindowPredicate
//	dashboard._query_dashboard_population_metrics   dbTrendsPopulation
//	savings._dashboard_spent_token_basis            dbTrendsSpentBasis (with _spent_daily_usage)
//	sessions._price_session_row / _session_price_buckets   dbTrendsPriceRow / dbTrendsPriceBuckets
//	sessions._load_overhead_snapshots               dbTrendsSnapshots
//	audit.score_to_band                             dbTrendsBand
//
// Every database error raises "sqlite3.Error" (the caller returns None for it).

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
)

const (
	dbTrendsBasisTopLevel = "deduplicated fresh_input + output by activity day (top-level)"
	dbTrendsBasisCombined = "deduplicated fresh_input + output by activity day (parent+delegated combined; top-level provenance incomplete)"
	dbTrendsSkillTokens   = 100 // measure.TOKENS_PER_SKILL_APPROX
)

// dbTrendsQ is conn.execute(sql, args).fetchall(); a database error raises sqlite3.Error.
func dbTrendsQ(db *sqlDB, sql string, args ...any) [][]any {
	rows, err := db.query(sql, args...)
	if err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
	return rows
}

func dbTrendsCutoff(c *dbCtx, days int) string {
	return dbSmallNaive(c).AddDate(0, 0, -days).Format("2006-01-02")
}

// dbTrendsColumns is {r[1] for r in PRAGMA table_info(session_log)}.
func dbTrendsColumns(db *sqlDB) map[string]bool {
	cols := map[string]bool{}
	for _, r := range dbTrendsQ(db, "PRAGMA table_info(session_log)") {
		if s, ok := r[1].(string); ok {
			cols[s] = true
		}
	}
	return cols
}

// dbTrendsWindowPredicate is _activity_window_predicate(conn, cutoff).
func dbTrendsWindowPredicate(db *sqlDB, cutoff string) (string, []any) {
	if !dbTrendsColumns(db)["last_activity_day"] {
		return "", nil
	}
	return " AND (last_activity_day IS NULL OR last_activity_day >= ?)", []any{cutoff}
}

// dbTrendsEnsureView is ensure_activity_view(conn).
func dbTrendsEnsureView(db *sqlDB) {
	if err := colEnsureActivityView(db); err != nil {
		dbTrendsThrow("sqlite3.Error")
	}
}

// dbTrendsNumKV is one (key, number) of a dict the query sorts by value.
type dbTrendsNumKV struct {
	k string
	v pyNum
}

// dbTrendsSortedDesc is dict(sorted(d.items(), key=lambda x: -x[1])).
func dbTrendsSortedDesc(items []dbTrendsNumKV) jsonObj {
	sort.SliceStable(items, func(i, j int) bool { return pyGT(items[i].v, items[j].v) })
	out := make(jsonObj, 0, len(items))
	for _, it := range items {
		out = append(out, jsonKV{it.k, it.v.value()})
	}
	return out
}

// dbTrendsKeyedRows is {r[0]: r[1] for r in rows} for a text key column.
func dbTrendsKeyedRows(rows [][]any) jsonObj {
	out := jsonObj{}
	for _, r := range rows {
		k, ok := r[0].(string)
		if !ok {
			ptQFail("db_trends_non_text_key") // None / number keys: their JSON key text is not reproduced
		}
		out = jsonObjSet(out, k, dbTrendsRaw(r[1]))
	}
	return out
}

// dbTrendsQuery is _query_trends_db(conn, days): the dict, or nil (None) when the window has no
// session and every row is dated.
func dbTrendsQuery(c *dbCtx, db *sqlDB, days int) jsonObj {
	cutoff := dbTrendsCutoff(c, days)
	dbTrendsEnsureView(db)
	windowPred, windowParams := dbTrendsWindowPredicate(db, cutoff)
	population := dbTrendsPopulation(c, db, days)
	spent := dbTrendsSpentBasis(c, db, days)
	coverage, err := ssStructActivityCoverage(db)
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
	var fresh []pyNum
	for _, r := range dbTrendsQ(db, `SELECT input_tokens * (1.0 - COALESCE(cache_hit_rate, 0)) as bp_c,
                  COALESCE(cache_create_1h_tokens, 0) + COALESCE(cache_create_5m_tokens, 0) as cc
           FROM session_activity WHERE date >= ?`, cutoff) {
		fresh = append(fresh, pyMaxN(pyI(0), pySubN(dbTrendsN(dbTrendsOr0(r[0])), dbTrendsN(dbTrendsOr0(r[1])))))
	}
	totalFreshClamped := pySumN(fresh...)

	sessionCount := dbTrendsN(row[0])
	complete, _ := jsonObjGet(coverage, "complete")
	if sessionCount.i == 0 && !sessionCount.isF && complete == true {
		return nil
	}
	totalDuration := dbTrendsN(row[1])
	totalInput := dbTrendsN(row[2])
	totalOutput := dbTrendsN(row[3])
	totalMessages := dbTrendsN(row[4])
	totalFresh := dbTrendsIntOf(totalFreshClamped)
	totalCacheCreate := dbTrendsIntOf(dbTrendsN(row[5]))
	totalCacheRead := pyMaxN(pyI(0), pySubN(pySubN(pyI(dbTrendsIntOf(totalInput)), pyI(totalFresh)), pyI(totalCacheCreate)))
	totalBillable := pyAddN(pyAddN(pyI(totalFresh), pyI(totalCacheCreate)), totalOutput)

	// Skill usage, model mix, subagents.
	skillRows := dbTrendsQ(db, `SELECT skill, SUM(session_count) as sess, SUM(invocations) as inv
           FROM skill_daily WHERE date >= ? GROUP BY skill ORDER BY sess DESC`, cutoff)
	skillSessions := dbTrendsKeyedRows(skillRows)
	billableModelMix := dbTrendsKeyedRows(dbTrendsQ(db, `SELECT model, SUM(total_tokens) as tot
           FROM model_daily WHERE date >= ? GROUP BY model ORDER BY tot DESC`, cutoff))
	reported := jsonObj{}
	var reportedCombined int64
	for _, r := range dbTrendsQ(db, "SELECT parent_daily_usage_json,daily_usage_json FROM session_log "+
		"WHERE COALESCE(is_sidechain,0)=0"+windowPred, windowParams...) {
		raw, provenance := dbTrendsSpentDailyUsage(r[0], r[1])
		usage := dbPricingSafeJSONDict(raw)
		inWindow := false
		for _, day := range colActivityDays(usage) {
			if day < cutoff {
				continue
			}
			inWindow = true
			models, _ := jsonObjGet(usage, day)
			for _, kv := range models.(jsonObj) {
				norm, ok := colNormalizeModelName(kv.k)
				bucket, isDict := kv.v.(jsonObj)
				if !ok || norm == "" || !isDict {
					continue
				}
				cur, _ := jsonObjGet(reported, norm)
				n, _ := cur.(int64)
				n = pyAddN(pyAddN(pyI(n), pyI(dbPricingBucketInt(ptQGet(bucket, "fresh_input", nil)))),
					pyI(dbPricingBucketInt(ptQGet(bucket, "output", nil)))).i
				reported = jsonObjSet(reported, norm, n)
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
			v, err := jsonLoads(x)
			if err == errPyJSONUnsure {
				ptQFail("db_trends_tool_calls_unsure")
			}
			if err != nil {
				continue // JSONDecodeError
			}
			calls = v
		case []byte:
			ptQFail("db_trends_tool_calls_blob")
		default:
			continue // TypeError
		}
		for _, kv := range dbTrendsDict(calls) {
			n, ok := ptQNumOf(kv.v)
			if !ok {
				break // TypeError: the rest of this row is skipped
			}
			if i, seen := toolIdx[kv.k]; seen {
				tools[i].v = pyAddN(tools[i].v, n)
			} else {
				toolIdx[kv.k] = len(tools)
				tools = append(tools, dbTrendsNumKV{kv.k, pyAddN(pyI(0), n)})
			}
		}
	}
	totalTools := dbTrendsSortedDesc(tools)

	// Installed skills vs used.
	snap := dbTrendsSnapshot(c)
	components, _ := jsonObjGet(snap, "components")
	installed, nameToDir := dbTrendsSkillNames(components)
	used := map[string]bool{}
	for _, kv := range skillSessions {
		s := kv.k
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
	totals, _ := jsonObjGet(snap, "totals")
	currentTotal := any(int64(0))
	if t, ok := totals.(jsonObj); ok {
		if v, has := jsonObjGet(t, "estimated_total"); has {
			currentTotal = v
		}
	} else {
		dbTrendsThrow("AttributeError")
	}

	// Daily breakdown.
	tier := dbSmallPricingTier(c)
	type dayEntry struct {
		date     string
		sessions int64
		in, out  int64
		skills   []dbTrendsNumKV
		skillIdx map[string]int
		details  []jsonObj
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
		inpTotal := dbTrendsOr0(sr[3])
		outTotal := dbTrendsOr0(sr[4])
		chrVal := dbTrendsN(dbTrendsOr0(sr[7]))
		cc1h := dbTrendsOr0(sr[8])
		cc5m := dbTrendsOr0(sr[9])
		priced := dbTrendsPriceRow(c, sr, tier)
		var slices []dbTrendsSlice
		primary := ""
		for _, sl := range priced.slices {
			if sl.date >= cutoff {
				slices = append(slices, sl)
				if sl.date > primary {
					primary = sl.date
				}
			}
		}
		var windowUnpriced int64
		jsonlPath := dbTrendsRaw(sr[1])
		for _, sl := range slices {
			d := dayOf(sl.date)
			d.sessions++
			d.in = pyAddN(pyI(d.in), pyI(sl.in)).i
			d.out = pyAddN(pyI(d.out), pyI(sl.out)).i
			if sl.date == primary {
				for _, kv := range dbTrendsDict(skills) {
					n, ok := ptQNumOf(kv.v)
					if !ok {
						dbTrendsThrow("TypeError")
					}
					if i, seen := d.skillIdx[kv.k]; seen {
						d.skills[i].v = pyAddN(d.skills[i].v, n)
					} else {
						d.skillIdx[kv.k] = len(d.skills)
						d.skills = append(d.skills, dbTrendsNumKV{kv.k, pyAddN(pyI(0), n)})
					}
				}
			}
			totalCost = float64(totalCost + sl.cost)
			pricedTokens = pyAddN(pyI(pricedTokens), pyI(sl.priced)).i
			unpricedTokens = pyAddN(pyI(unpricedTokens), pyI(sl.unpriced)).i
			windowUnpriced += sl.unpriced

			model := priced.dom
			if norm, ok := colNormalizeModelName(priced.dom); ok && norm != "" {
				model = norm
			}
			modelCount := int64(1)
			if len(priced.mu) > 0 {
				modelCount = int64(len(priced.mu))
			}
			sd := jsonObj{
				{"metadata_basis", "lifetime session metadata; day_input/output and cost describe activity"},
				{"duration_minutes", pyRoundN(dbTrendsN(dbTrendsOr0(sr[2])), 1).value()},
				{"input_tokens", inpTotal},
				{"output_tokens", outTotal},
				{"message_count", dbTrendsOr0(sr[5])},
				{"api_calls", dbTrendsOr0(sr[6])},
				{"skills", dbTrendsKeys(dbTrendsDict(skills))},
				{"subagents", dbTrendsKeys(dbTrendsDict(subMeta))},
				{"cache_hit_rate", pyRoundN(chrVal, 3).value()},
				{"cache_create_1h_tokens", cc1h},
				{"cache_create_5m_tokens", cc5m},
				{"avg_call_gap_seconds", dbTrendsRaw(sr[10])},
				{"max_call_gap_seconds", dbTrendsRaw(sr[11])},
				{"p95_call_gap_seconds", dbTrendsRaw(sr[12])},
				{"slug", dbTrendsRaw(sr[16])},
				{"session_key", dbTrendsSessionKey(jsonlPath)},
				{"jsonl_path", jsonlPath},
				{"topic", dbTrendsRaw(sr[17])},
				{"project", dbTrendsProject(sr[18])},
				{"cost_usd", pyRoundN(pyFl(sl.cost), 4).value()},
				{"session_cost_usd", pyRoundN(priced.total, 4).value()},
				{"day_input_tokens", sl.in},
				{"day_output_tokens", sl.out},
				{"spans_days", len(priced.du) > 1},
				{"continuation", sl.date != primary},
				{"cost_priced_tokens", sl.priced},
				{"cost_unpriced_tokens", sl.unpriced},
				{"model", model},
				{"model_count", modelCount},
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
		skillsUsed := make(jsonObj, 0, len(d.skills))
		for _, kv := range d.skills {
			skillsUsed = append(skillsUsed, jsonKV{kv.k, kv.v.value()})
		}
		details := make([]any, len(d.details))
		var costs []pyNum
		var dp, du int64
		var scores []pyNum
		var worst any
		worstRank := 0
		haveWorst := false
		for i, sd := range d.details {
			details[i] = sd
			cost := ssStructObjVal(sd, "cost_usd")
			cn, _ := ptQNumOf(cost)
			if !cn.truthy() {
				cn = pyFl(0)
			}
			costs = append(costs, pyFl(cn.float()))
			dp = pyAddN(pyI(dp), pyI(dbTrendsInt(ssStructObjVal(sd, "cost_priced_tokens")))).i
			du = pyAddN(pyI(du), pyI(dbTrendsInt(ssStructObjVal(sd, "cost_unpriced_tokens")))).i
			measured := ptQTruthy(ssStructObjVal(sd, "quality_measured"))
			if score := ssStructObjVal(sd, "quality_score"); measured && score != nil {
				f, st := pyFloatAny(score)
				switch st {
				case pyFloatOK:
				case pyFloatValueError:
					dbTrendsThrow("ValueError")
				default:
					dbTrendsThrow("TypeError")
				}
				scores = append(scores, pyFl(f))
			}
			if grade := ssStructObjVal(sd, "quality_grade"); measured && ptQTruthy(grade) {
				rank := 999
				switch g := grade.(type) {
				case string:
					if r, ok := gradeRank[g]; ok {
						rank = r
					}
				case []any, jsonObj:
					dbTrendsThrow("TypeError") // unhashable
				}
				if !haveWorst || rank < worstRank {
					worst, worstRank, haveWorst = grade, rank, true
				}
			}
		}
		day := jsonObj{
			{"date", d.date},
			{"sessions", d.sessions},
			{"total_input", d.in},
			{"total_output", d.out},
			{"skills_used", skillsUsed},
			{"session_details", details},
			{"total_cost_usd", pyRoundN(pySumN(costs...), 4).value()},
			{"cost_priced_tokens", dp},
			{"cost_unpriced_tokens", du},
		}
		if len(scores) > 0 {
			day = append(day, jsonKV{"avg_quality_score", pyRoundN(pyDivN(pySumN(scores...), pyI(int64(len(scores)))), 1).value()})
		}
		if haveWorst {
			day = append(day, jsonKV{"worst_grade", worst})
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
		qualityTrend = append(qualityTrend, jsonObj{
			{"date", dbTrendsRaw(r[0])},
			{"avg_quality", pyRoundN(dbTrendsN(r[1]), 1).value()},
			{"min_quality", pyRoundN(dbTrendsN(r[2]), 1).value()},
			{"max_quality", pyRoundN(dbTrendsN(r[3]), 1).value()},
			{"sessions", dbTrendsRaw(r[4])},
		})
	}
	if qualityTrend == nil {
		qualityTrend = []any{}
	}

	// Sort the skill usage last, where Python's dict(sorted(...)) in the return statement runs.
	var skillItems []dbTrendsNumKV
	for _, kv := range skillSessions {
		n, ok := ptQNumOf(kv.v)
		if !ok {
			dbTrendsThrow("TypeError") // -None
		}
		skillItems = append(skillItems, dbTrendsNumKV{kv.k, n})
	}

	avgDur, avgIn, avgOut := any(int64(0)), any(int64(0)), any(int64(0))
	if sessionCount.truthy() {
		avgDur = pyRoundN(pyDivN(totalDuration, sessionCount), 1).value()
		avgIn = pyRound0(pyDivN(totalInput, sessionCount))
		avgOut = pyRound0(pyDivN(totalOutput, sessionCount))
	}
	var costNote any
	if unpricedTokens != 0 {
		costNote = "Costs exclude sessions whose logs do not expose a recognized model id."
	}
	tokens, _ := jsonObjGet(spent, "tokens")
	coveragePct := pyRoundN(pyDivN(pyMulN(pyI(100), pyI(pricedTokens)),
		pyMaxN(pyAddN(pyI(pricedTokens), pyI(unpricedTokens)), pyI(1))), 1).value()
	return jsonObj{
		{"period_days", int64(days)},
		{"session_count", sessionCount.value()},
		{"total_input_tokens", totalInput.value()},
		{"total_output_tokens", totalOutput.value()},
		{"total_fresh_input", totalFresh},
		{"total_cache_read", totalCacheRead.value()},
		{"total_cache_create", totalCacheCreate},
		{"total_tokens", tokens},
		{"total_billable_tokens", totalBillable.value()},
		{"spent_token_basis", spent},
		{"activity_coverage", coverage},
		{"total_tokens_raw", pyAddN(totalInput, totalOutput).value()},
		{"total_messages", totalMessages.value()},
		{"avg_duration_minutes", avgDur},
		{"avg_input_tokens", avgIn},
		{"avg_output_tokens", avgOut},
		{"skills", jsonObj{
			{"used", dbTrendsSortedDesc(skillItems)},
			{"installed_count", int64(len(installed))},
			{"never_used", neverUsedList},
			{"never_used_overhead", int64(len(neverUsed)) * dbTrendsSkillTokens},
		}},
		{"subagents", subagents},
		{"model_mix", modelMix},
		{"billable_model_mix", billableModelMix},
		{"model_mix_combined_fallback_rows", reportedCombined},
		{"tool_calls", totalTools},
		{"trajectory", jsonObj{{"snapshots", snapshots}, {"current_total", currentTotal}}},
		{"daily", dailySorted},
		{"total_cost_usd", pyRoundN(pyFl(totalCost), 4).value()},
		{"cost_priced_tokens", pricedTokens},
		{"cost_unpriced_tokens", unpricedTokens},
		{"cost_unpriced_sessions", unpricedSessions},
		{"cost_coverage_pct", coveragePct},
		{"cost_note", costNote},
		{"quality_trend", qualityTrend},
		{"pricing_tier", tier},
		{"pricing_tier_label", dbSmallPricingTierLabel(tier)},
		{"source", "sqlite"},
		{"population_metrics", population},
	}
}

// dbTrendsIntOf is int(n) for a number.
func dbTrendsIntOf(n pyNum) int64 {
	if !n.isF {
		return n.i
	}
	if n.f != n.f {
		dbTrendsThrow("ValueError")
	}
	if n.f-n.f != 0 {
		dbTrendsThrow("OverflowError")
	}
	return pyTruncInt(n.f)
}

// dbTrendsKeys is list(d.keys()).
func dbTrendsKeys(d jsonObj) []any {
	out := make([]any, len(d))
	for i, kv := range d {
		out[i] = kv.k
	}
	return out
}

func dbTrendsHas(d jsonObj, k string) bool { _, ok := jsonObjGet(d, k); return ok }

// dbTrendsUseDir is used_skills.add(name_to_dir[s]).
func dbTrendsUseDir(used map[string]bool, nameToDir jsonObj, s string) {
	switch v := ssStructObjVal(nameToDir, s).(type) {
	case string:
		used[v] = true
	case []any, jsonObj:
		dbTrendsThrow("TypeError") // unhashable
	} // other scalars never equal an installed (str) name
}

// dbTrendsSnapshot is the snapshot unit's dict (components, totals, ...).
func dbTrendsSnapshot(c *dbCtx) jsonObj {
	r, err := c.Result("snapshot")
	if err != nil {
		ptQFail("db_trends_snapshot_unavailable")
	}
	v, _ := dbGet(r, "snapshot")
	snap, ok := v.(jsonObj)
	if !ok {
		ptQFail("db_trends_snapshot_not_dict")
	}
	return snap
}

// dbTrendsSkillNames is set(components.get("skills", {}).get("names", [])) and the skills'
// name_to_dir map.
func dbTrendsSkillNames(components any) (map[string]bool, jsonObj) {
	comp, ok := components.(jsonObj)
	if !ok {
		ptQFail("db_trends_components_not_dict")
	}
	skills, has := jsonObjGet(comp, "skills")
	if !has {
		skills = jsonObj{}
	}
	sd, ok := skills.(jsonObj)
	if !ok {
		dbTrendsThrow("AttributeError")
	}
	installed := map[string]bool{}
	names, has := jsonObjGet(sd, "names")
	if has {
		list, ok := names.([]any)
		if !ok {
			ptQFail("db_trends_skill_names_not_list")
		}
		for _, n := range list {
			s, ok := n.(string)
			if !ok {
				ptQFail("db_trends_skill_name_not_str")
			}
			installed[s] = true
		}
	}
	nameToDir := jsonObj{}
	if v, has := jsonObjGet(sd, "name_to_dir"); has {
		d, ok := v.(jsonObj)
		if !ok {
			ptQFail("db_trends_name_to_dir_not_dict")
		}
		nameToDir = d
	}
	return installed, nameToDir
}

// dbTrendsProject is _clean_project_name(sr["project"]).
func dbTrendsProject(v any) string {
	v = dbTrendsRaw(v)
	if !ptQTruthy(v) {
		return "unknown"
	}
	s, ok := v.(string)
	if !ok {
		dbTrendsThrow("TypeError") // re.sub on a number
	}
	return colCleanProjectName(s)
}

// dbTrendsQualityFields are the four quality keys of a session detail (the per-session quality
// cache of the current score version, else unmeasured).
func dbTrendsQualityFields(c *dbCtx, jsonlPath any) jsonObj {
	qc := jsonObj{}
	name := ""
	switch p := jsonlPath.(type) {
	case nil:
	case string:
		if p == "" {
			ptQFail("db_trends_empty_jsonl_path")
		}
		path := filepath.Join(c.Env.cacheDir, "quality-cache-"+ptQStemOf(p)+".json")
		f := ptQReadJSON(path, false)
		if f.state == jsonFileOK {
			if d, ok := f.v.(jsonObj); ok {
				qc = d
			} else if ptQTruthy(f.v) {
				dbTrendsThrow("AttributeError") // qc.get
			}
		}
		name = filepath.Base(dbTrendsPathStr(p))
	default:
		ptQFail("db_trends_jsonl_path_not_str")
	}
	sv, _ := jsonObjGet(qc, "score_version")
	if sv != nil && ssPyEqual(sv, json.Number("3")) {
		if sf, _ := jsonObjGet(qc, "session_file"); sf != nil && ssPyEqual(sf, name) {
			score, _ := jsonObjGet(qc, "score")
			grade, has := jsonObjGet(qc, "grade")
			if !has {
				grade = "?"
			}
			measured, has := jsonObjGet(qc, "measured")
			if !has {
				measured = false
			}
			band := any("Unmeasured")
			if ptQTruthy(measured) {
				s, has := jsonObjGet(qc, "score")
				if !has {
					dbTrendsThrow("KeyError")
				}
				band = dbTrendsBand(s)
			}
			return jsonObj{{"quality_score", score}, {"quality_grade", grade}, {"quality_measured", measured}, {"quality_band", band}}
		}
	}
	return jsonObj{{"quality_score", nil}, {"quality_grade", "?"}, {"quality_measured", false}, {"quality_band", "Unmeasured"}}
}

// dbTrendsBand is audit.score_to_band(score).
func dbTrendsBand(score any) string {
	n, ok := ptQNumOf(score)
	if !ok {
		dbTrendsThrow("TypeError")
	}
	switch {
	case pyGE(n, pyI(80)):
		return "Good"
	case pyGE(n, pyI(60)):
		return "Fair"
	case pyGE(n, pyI(40)):
		return "Needs Work"
	}
	return "Poor"
}

// ---- _query_dashboard_population_metrics / _dashboard_spent_token_basis --------------------------

// dbTrendsPopulation is _query_dashboard_population_metrics(conn, days).
func dbTrendsPopulation(c *dbCtx, db *sqlDB, days int) jsonObj {
	dbTrendsEnsureView(db)
	row := dbTrendsQ(db, `SELECT COUNT(*) AS all_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=0 THEN 1 ELSE 0 END) AS main_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=1 THEN 1 ELSE 0 END) AS delegated_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=0 AND COALESCE(message_count,0)>=20 THEN 1 ELSE 0 END) AS eligible_n,
                  SUM(CASE WHEN COALESCE(is_sidechain,0)=1 OR COALESCE(message_count,0)<20 THEN 1 ELSE 0 END) AS ineligible_n,
                  AVG(CASE WHEN COALESCE(is_sidechain,0)=0 AND COALESCE(message_count,0)>=20 THEN cache_hit_rate END) AS eligible_hit,
                  AVG(CASE WHEN COALESCE(is_sidechain,0)=1 OR COALESCE(message_count,0)<20 THEN cache_hit_rate END) AS ineligible_hit
           FROM session_log WHERE rowid IN (SELECT id FROM session_activity WHERE date >= ?)`, dbTrendsCutoff(c, days))[0]
	i := func(v any) int64 { return dbTrendsIntOf(dbTrendsN(dbTrendsOr0(v))) }
	f := func(v any) any { return pyRoundN(pyFl(dbTrendsN(dbTrendsOr0(v)).float()), 4).value() }
	return jsonObj{
		{"all_sessions", i(row[0])},
		{"main_work_sessions", i(row[1])},
		{"delegated_sessions", i(row[2])},
		{"cache_eligible_main_sessions", i(row[3])},
		{"cache_ineligible_sessions", i(row[4])},
		{"cache_eligible_main_hit_rate", f(row[5])},
		{"cache_ineligible_hit_rate", f(row[6])},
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
func dbTrendsSpentBasis(c *dbCtx, db *sqlDB, days int) jsonObj {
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
	var total pyNum = pyI(0)
	var incomplete, combinedRows int64
	for _, r := range dbTrendsQ(db, "SELECT "+parent+", "+daily+" FROM session_log WHERE "+side+"=0") {
		raw, provenance := dbTrendsSpentDailyUsage(r[0], r[1])
		var usage any
		switch x := raw.(type) {
		case string:
			v, err := jsonLoads(x)
			if err == errPyJSONUnsure {
				ptQFail("db_trends_daily_usage_unsure")
			}
			if err == nil {
				usage = v
			}
		case []byte:
			ptQFail("db_trends_daily_usage_blob")
		}
		u, valid := usage.(jsonObj)
		if !valid {
			u = jsonObj{}
		}
		dated := colActivityDays(u)
		isDated := map[string]bool{}
		for _, d := range dated {
			isDated[d] = true
		}
		undated := false
		for _, kv := range u {
			if !isDated[kv.k] {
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
			models, _ := jsonObjGet(u, day)
			for _, kv := range models.(jsonObj) {
				if bucket, ok := kv.v.(jsonObj); ok {
					total = pyAddN(total, pyAddN(pyI(dbPricingBucketInt(ptQGet(bucket, "fresh_input", nil))),
						pyI(dbPricingBucketInt(ptQGet(bucket, "output", nil)))))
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
	return jsonObj{
		{"tokens", total.i},
		{"basis", basis},
		{"complete", incomplete == 0 && combinedRows == 0},
		{"fallback_rows", incomplete},
		{"combined_fallback_rows", combinedRows},
	}
}

// ---- _price_session_row ------------------------------------------------------------------------

// dbTrendsSlice is one [date, cost, priced, unpriced, input, output] of _price_session_row.
type dbTrendsSlice struct {
	date                      string
	cost                      float64
	priced, unpriced, in, out int64
}

type dbTrendsPriced struct {
	total  pyNum // total_cost (an int 0 when no day holds a dict)
	slices []dbTrendsSlice
	dom    string
	mu, du jsonObj
}

// dbTrendsPriceBuckets is sessions._session_price_buckets(mb, pricing_tier).
func dbTrendsPriceBuckets(c *dbCtx, mb jsonObj, tier string) (priced, unpriced int64) {
	for _, kv := range mb {
		parts, ok := kv.v.(jsonObj)
		if !ok {
			continue
		}
		n := pyI(0)
		for _, k := range []string{"fresh_input", "cache_read", "cache_create", "output"} {
			n = pyAddN(n, pyI(dbTrendsInt(ptQGet(parts, k, nil))))
		}
		if dbPricingIsPriced(c, kv.k, tier) {
			priced = pyAddN(pyI(priced), n).i
		} else {
			unpriced = pyAddN(pyI(unpriced), n).i
		}
	}
	return priced, unpriced
}

// dbTrendsPriceRow is sessions._price_session_row(sr, pricing_tier) for a session_rows row of
// dbTrendsQuery (the parts the dashboard reads).
func dbTrendsPriceRow(c *dbCtx, sr []any, tier string) dbTrendsPriced {
	inp := dbTrendsN(dbTrendsOr0(sr[3]))
	out := dbTrendsN(dbTrendsOr0(sr[4]))
	chr := dbTrendsN(dbTrendsOr0(sr[7]))
	cacheReadEst := pyI(ptQSafeInt(pyMulN(inp, chr).value()))
	cc1h := dbTrendsN(dbTrendsOr0(sr[8]))
	cc5m := dbTrendsN(dbTrendsOr0(sr[9]))
	ccTotal := pyAddN(cc1h, cc5m)
	uncached := pyMaxN(pyI(0), pySubN(pySubN(inp, cacheReadEst), ccTotal))

	mu := dbPricingSafeJSONDict(sr[15])
	dom := "unknown"
	if len(mu) > 0 {
		var best pyNum
		dom = mu[0].k
		for i, kv := range mu {
			if len(mu) == 1 {
				break // max() of one key compares nothing
			}
			n, ok := ptQNumOf(kv.v)
			if !ok {
				ptQFail("db_trends_model_usage_not_number")
			}
			if i == 0 || pyGT(n, best) {
				dom, best = kv.k, n
			}
		}
	}
	mb := dbPricingSafeJSONDict(sr[19])
	du := dbPricingSafeJSONDict(sr[20])
	if len(du) == 0 {
		du = dbPricingSafeJSONDict(sr[21])
	}
	if len(mb) > 0 {
		dbTrendsPriceBuckets(c, mb, tier) // raises where Python's does
	}
	split := cc1h.truthy() || cc5m.truthy()
	var a1, a5 any
	if split {
		a1, a5 = cc1h.value(), cc5m.value()
	}
	sessionCost := dbPricingCostFromBreakdown(c, mb, tier, a1, a5)
	if sessionCost == 0.0 {
		if split {
			sessionCost = dbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, &cc1h, &cc5m, false)
		} else {
			sessionCost = dbPricingModelCostN(c, dom, uncached, out, cacheReadEst, ccTotal, tier, nil, nil, false)
		}
	}

	res := dbTrendsPriced{dom: dom, mu: mu, du: du}
	if len(du) == 0 {
		res.total = pyFl(sessionCost)
		return res
	}
	valid := map[string]bool{}
	for _, d := range colActivityDays(du) {
		valid[d] = true
	}
	byDay := map[string]jsonObj{}
	var days []string
	for _, kv := range du {
		dayMB, ok := kv.v.(jsonObj)
		if !ok || !valid[kv.k] {
			continue
		}
		merged := jsonObj{}
		for _, m := range dayMB {
			parts, ok := m.v.(jsonObj)
			if !ok {
				continue
			}
			dst, _ := jsonObjGet(merged, m.k)
			dd, _ := dst.(jsonObj)
			if dd == nil {
				dd = jsonObj{}
			}
			for _, p := range parts {
				cur, _ := jsonObjGet(dd, p.k)
				dd = jsonObjSet(dd, p.k, pyAddN(pyI(dbTrendsInt(cur)), pyI(dbTrendsInt(p.v))).i)
			}
			merged = jsonObjSet(merged, m.k, dd)
		}
		if _, seen := byDay[kv.k]; !seen {
			days = append(days, kv.k)
		}
		byDay[kv.k] = merged
	}
	sort.Strings(days)
	for _, day := range days {
		dayMB := byDay[day]
		sl := dbTrendsSlice{date: day, cost: dbPricingCostFromBreakdown(c, dayMB, tier, nil, nil)}
		sl.priced, sl.unpriced = dbTrendsPriceBuckets(c, dayMB, tier)
		for _, kv := range dayMB {
			p, ok := kv.v.(jsonObj)
			if !ok {
				continue
			}
			for _, k := range []string{"fresh_input", "cache_read", "cache_create"} {
				sl.in = pyAddN(pyI(sl.in), pyI(dbTrendsInt(ptQGet(p, k, nil)))).i
			}
			sl.out = pyAddN(pyI(sl.out), pyI(dbTrendsInt(ptQGet(p, "output", nil)))).i
		}
		res.slices = append(res.slices, sl)
	}
	var costs []pyNum
	for _, kv := range du {
		if models, ok := kv.v.(jsonObj); ok {
			costs = append(costs, pyFl(dbPricingCostFromBreakdown(c, models, tier, nil, nil)))
		}
	}
	res.total = pySumN(costs...)
	return res
}

// ---- _load_overhead_snapshots ----------------------------------------------------------------

// dbTrendsSnapshots is sessions._load_overhead_snapshots(): SNAPSHOT_DIR/snapshot_*.json, sorted by
// timestamp.
func dbTrendsSnapshots(c *dbCtx) []any {
	out := []any{}
	if !ssStructExists(c.SnapshotDir) {
		return out
	}
	names, _ := ssStructListDir(c.SnapshotDir)
	var matched []string
	for _, n := range names {
		low := strings.ToLower(n)
		if strings.HasPrefix(low, "snapshot_") && strings.HasSuffix(low, ".json") && len(low) >= len("snapshot_.json") {
			matched = append(matched, n)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool { return strings.ToLower(matched[i]) < strings.ToLower(matched[j]) })
	type snap struct {
		obj jsonObj
		ts  any
	}
	var snaps []snap
	for _, n := range matched {
		f := ptQReadJSON(filepath.Join(c.SnapshotDir, n), false)
		switch f.state {
		case jsonFileOK:
		case jsonFileBadUTF8:
			dbTrendsThrow("UnicodeDecodeError")
		default:
			continue // OSError / JSONDecodeError
		}
		data, ok := f.v.(jsonObj)
		if !ok {
			dbTrendsThrow("AttributeError")
		}
		label, has := jsonObjGet(data, "label")
		if !has {
			label = pathStem(n)
		}
		ts, has := jsonObjGet(data, "timestamp")
		if !has {
			ts = ""
		}
		totals, has := jsonObjGet(data, "totals")
		if !has {
			totals = jsonObj{}
		}
		td, ok := totals.(jsonObj)
		if !ok {
			dbTrendsThrow("AttributeError")
		}
		total, has := jsonObjGet(td, "estimated_total")
		if !has {
			total = int64(0)
		}
		snaps = append(snaps, snap{jsonObj{{"label", label}, {"timestamp", ts}, {"total", total}}, ts})
	}
	if len(snaps) > 1 {
		for _, s := range snaps {
			if _, ok := s.ts.(string); !ok {
				ptQFail("db_trends_snapshot_timestamp_not_str")
			}
		}
	}
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].ts.(string) < snaps[j].ts.(string) })
	for _, s := range snaps {
		out = append(out, s.obj)
	}
	return out
}
