//go:build windows

package main

// db_coach_history_windows.go: the historical trend analysis of generate_coach_data
// (audit.py:4346-4563, "history" and its patterns) and trends._get_compression_coverage(days=30)
// for its compression step.

import (
	"sort"
	"time"
)

// dbCoachHistory is the `if trends and trends.get("daily")` block: the history dict; it adds
// its patterns to s.
func dbCoachHistory(c *dbCtx, t jsonObj, s *dbCoachState) jsonObj {
	history := jsonObj{}
	daily := dbCoachList(dbCoachMust(t, "daily"), "daily")
	qt := dbCoachList(ptQGet(t, "quality_trend", []any{}), "quality_trend")

	var recent, older []jsonObj
	for i, dv := range daily {
		d, ok := dv.(jsonObj)
		if !ok {
			ptQFail("db_coach_daily_not_dict")
		}
		for _, sv := range dbCoachList(ptQGet(d, "session_details", []any{}), "session_details") {
			sd, ok := sv.(jsonObj)
			if !ok {
				ptQFail("db_coach_session_detail_not_dict")
			}
			if ptQTruthy(ptQGet(sd, "continuation", nil)) {
				continue
			}
			if i < 7 {
				recent = append(recent, sd)
			} else {
				older = append(older, sd)
			}
		}
	}
	// [s.get(key, 0) for s in sessions if s.get(key)]
	truthyVals := func(sessions []jsonObj, key string) []pyNum {
		var out []pyNum
		for _, sd := range sessions {
			if v := ptQGet(sd, key, nil); ptQTruthy(v) {
				out = append(out, dbCoachNum(v, key))
			}
		}
		return out
	}

	// 1. Quality trend.
	if len(qt) >= 10 {
		avgQ := func(items []any) pyNum {
			vals := make([]pyNum, len(items))
			for i, it := range items {
				d, ok := it.(jsonObj)
				if !ok {
					ptQFail("db_coach_quality_trend_not_dict")
				}
				vals[i] = dbCoachNum(dbCoachMust(d, "avg_quality"), "avg_quality")
			}
			return dbCoachAvg(vals)
		}
		recentQ, priorQ := avgQ(qt[len(qt)-7:]), avgQ(qt[:len(qt)-7])
		history = append(history, jsonKV{"quality_recent_avg", pyRoundN(recentQ, 1).value()},
			jsonKV{"quality_prior_avg", pyRoundN(priorQ, 1).value()})
		delta := pySubN(priorQ, recentQ)
		switch {
		case pyGT(delta, pyI(10)):
			s.addBad("Quality Declining", "high",
				"Average quality dropped from "+dbCoachFixed(priorQ, 0)+" to "+dbCoachFixed(recentQ, 0)+" over the last week",
				"Check for new MCP servers, growing CLAUDE.md, or longer sessions causing context fill",
				"Quality recovery prevents retry waste (typically 5,000-20,000 tokens per failed turn)")
			s.score -= 8
		case pyGT(delta, pyI(5)):
			s.addBad("Quality Drifting Down", "low",
				"Quality trending from "+dbCoachFixed(priorQ, 0)+" to "+dbCoachFixed(recentQ, 0),
				"Monitor for another week; consider proactive /compact in longer sessions", "Preventive")
			s.score -= 3
		}
	}

	// 2. Session duration creep.
	if len(recent) > 0 && len(older) > 0 {
		rd, od := truthyVals(recent, "duration_minutes"), truthyVals(older, "duration_minutes")
		if len(rd) > 0 && len(od) > 0 {
			rAvg, oAvg := dbCoachAvg(rd), dbCoachAvg(od)
			history = append(history, jsonKV{"duration_recent_avg", pyRoundN(rAvg, 1).value()},
				jsonKV{"duration_prior_avg", pyRoundN(oAvg, 1).value()})
			if pyGT(rAvg, pyMulN(oAvg, pyFl(1.5))) && pyGT(rAvg, pyI(60)) {
				rt, ot := truthyVals(recent, "input_tokens"), truthyVals(older, "input_tokens")
				grew := len(rt) > 0 && len(ot) > 0 && pyGT(dbCoachAvg(rt), pyMulN(dbCoachAvg(ot), pyFl(1.25)))
				if grew {
					up := pyMulN(pySubN(pyDivN(dbCoachAvg(rt), dbCoachAvg(ot)), pyI(1)), pyI(100))
					s.addBad("Session Duration Creep", "medium",
						"Sessions averaging "+dbCoachFixed(rAvg, 0)+" min (was "+dbCoachFixed(oAvg, 0)+
							" min) with per-session input volume up "+dbCoachFixed(up, 0)+"% — real context growth, not idle time",
						"Use /compact proactively around the midpoint. Break large tasks into focused sessions",
						"Not estimated: duration is not a token measure; compacting earlier reduces context fill")
					s.score -= 5
				} else {
					s.addBad("Session Duration Creep", "low",
						"Elapsed sessions averaging "+dbCoachFixed(rAvg, 0)+" min (was "+dbCoachFixed(oAvg, 0)+
							" min); may include idle time and does not by itself indicate token waste",
						"If sessions are genuinely busier (not just idle), compact proactively around the midpoint",
						"Not estimated: elapsed session duration includes idle time and does not measure token waste")
				}
			}
		}
	}

	// 3. Cache hit rate (model-switch aware).
	var multi int64
	for _, sd := range recent {
		if pyGT(dbCoachNum(ptQGet(sd, "model_count", int64(1)), "model_count"), pyI(1)) {
			multi++
		}
	}
	multiPct := pyI(0)
	if len(recent) > 0 {
		multiPct = pyMulN(pyDivN(pyI(multi), pyI(int64(len(recent)))), pyI(100))
	}
	history = append(history, jsonKV{"multi_model_session_pct", pyRoundN(multiPct, 1).value()})
	if len(recent) > 0 && len(older) > 0 {
		// [s.get("cache_hit_rate", 0) for s in sessions if s.get("cache_hit_rate") is not None]
		hits := func(sessions []jsonObj) []pyNum {
			var out []pyNum
			for _, sd := range sessions {
				if v := ptQGet(sd, "cache_hit_rate", nil); v != nil {
					out = append(out, dbCoachNum(v, "cache_hit_rate"))
				}
			}
			return out
		}
		rc, oc := hits(recent), hits(older)
		if len(rc) > 0 && len(oc) > 0 {
			rAvg, oAvg := dbCoachAvg(rc), dbCoachAvg(oc)
			history = append(history, jsonKV{"cache_hit_recent_avg", pyRoundN(rAvg, 3).value()},
				jsonKV{"cache_hit_prior_avg", pyRoundN(oAvg, 3).value()})
			if pyGT(pySubN(oAvg, rAvg), pyFl(0.10)) && pyGT(oAvg, pyFl(0.4)) {
				if pyGT(multiPct, pyI(25)) {
					s.addBad("Cache Hit Rate Dropping (Model Switches)", "low",
						"Cache hit rate fell from "+dbDetectPct0(oAvg.float())+" to "+dbDetectPct0(rAvg.float())+", but "+
							dbCoachFixed(multiPct, 0)+"% of recent sessions switched models mid-session. "+
							"Model switches invalidate the prompt cache (expected behavior)",
						"Pick one model per session when possible. Use /model at session start, not mid-conversation. "+
							"Subagent model routing (Haiku/Sonnet) is fine, it runs in separate contexts",
						"Avoiding mid-session model switches can recover 10-20% cache hit rate")
					s.score -= 2
				} else {
					s.addBad("Cache Hit Rate Dropping", "medium",
						"Cache hit rate fell from "+dbDetectPct0(oAvg.float())+" to "+dbDetectPct0(rAvg.float())+
							". Lower cache = higher cost per turn",
						"Check for new MCP servers or CLAUDE.md changes that shift the stable prefix. "+
							"Avoid tools that rewrite existing context",
						"Cost impact depends on the session model and uncached input volume")
					s.score -= 5
				}
			}
		}
	}

	// 4. Grade distribution.
	var grades []any
	for _, sd := range recent {
		if g := ptQGet(sd, "quality_grade", nil); ptQTruthy(g) {
			grades = append(grades, g)
		}
	}
	if len(grades) >= 5 {
		var low int64
		dist := jsonObj{}
		for _, g := range grades {
			gs, ok := g.(string)
			if !ok {
				ptQFail("db_coach_grade_not_str") // a non-str dict key
			}
			if gs == "D" || gs == "F" {
				low++
			}
		}
		dPct := pyMulN(pyDivN(pyI(low), pyI(int64(len(grades)))), pyI(100))
		for _, g := range grades {
			dist = colCountKey(dist, g.(string))
		}
		history = append(history, jsonKV{"grade_d_pct_recent", pyRoundN(dPct, 1).value()}, jsonKV{"grade_distribution", dist})
		detail := dbCoachFixed(dPct, 0) + "% of recent sessions scored D or below"
		switch {
		case pyGT(dPct, pyI(50)):
			s.addBad("Majority Low-Grade Sessions", "high", detail,
				"Run /token-optimizer for a full audit. Common causes: bloated tool outputs, stale reads, "+
					"long sessions without compaction",
				"Improving average grade from D to B typically saves 15-30% of session cost")
			s.score -= 8
		case pyGT(dPct, pyI(30)):
			s.addBad("Many Low-Grade Sessions", "medium", detail,
				"Focus on the longest sessions first. Quality degrades fastest after context passes 60%",
				"Each grade improvement saves ~5-10% per session")
			s.score -= 4
		}
	}

	// 5. Cost awareness.
	if tc := ptQGet(t, "total_cost_usd", nil); ptQTruthy(tc) {
		total := dbCoachNum(tc, "total_cost_usd")
		period := ptQGet(t, "period_days", int64(30))
		sessionsV := ptQGet(t, "session_count", int64(1))
		perSession := pyDivN(total, pyMaxN(dbCoachNum(sessionsV, "session_count"), pyI(1)))
		history = append(history, jsonKV{"total_cost_usd", pyRoundN(total, 2).value()},
			jsonKV{"cost_per_session_usd", pyRoundN(perSession, 4).value()},
			jsonKV{"sessions_in_period", sessionsV})
		if pyGT(perSession, pyFl(2.0)) {
			s.addBad("High Cost Per Session", "medium",
				"Estimated API-equivalent cost: $"+dbCoachFixed(perSession, 2)+"/session ($"+dbCoachFixed(total, 2)+
					" across "+dbPlanStr(sessionsV)+" sessions in "+dbPlanStr(period)+" days); not a billing statement",
				"Route simple tasks to Sonnet/Haiku. Use /compact in long sessions. Review unused skills",
				"Not estimated: requires a measured model-routing or compression comparison")
			s.score -= 3
		}
	}

	// 6. Session length vs quality.
	type pair struct{ d, q pyNum }
	var pairs []pair
	for _, sd := range recent {
		dv, qv := ptQGet(sd, "duration_minutes", nil), ptQGet(sd, "quality_score", nil)
		if ptQTruthy(dv) && ptQTruthy(qv) {
			pairs = append(pairs, pair{dbCoachNum(dv, "duration_minutes"), dbCoachNum(qv, "quality_score")})
		}
	}
	if len(pairs) >= 10 {
		var short, long []pyNum
		for _, p := range pairs {
			if pyLT(p.d, pyI(60)) {
				short = append(short, p.q)
			}
			if pyGE(p.d, pyI(120)) {
				long = append(long, p.q)
			}
		}
		if len(short) > 0 && len(long) > 0 {
			sAvg, lAvg := dbCoachAvg(short), dbCoachAvg(long)
			history = append(history, jsonKV{"quality_short_sessions", pyRoundN(sAvg, 1).value()},
				jsonKV{"quality_long_sessions", pyRoundN(lAvg, 1).value()})
			if pyGT(pySubN(sAvg, lAvg), pyI(15)) {
				history = append(history, jsonKV{"optimal_session_hint",
					"Sessions under 60 min score significantly higher. Consider breaking long tasks into focused sessions"})
			}
		}
	}

	// 7. Compression effectiveness.
	if available, measured, opportunity := dbCoachCompressionCoverage(c); available {
		history = append(history, jsonKV{"compression_measured_saved", measured.value()},
			jsonKV{"compression_opportunity_tokens", opportunity.value()})
		if pyGT(opportunity, pyMulN(measured, pyI(2))) && pyGT(opportunity, pyI(100_000)) {
			s.addBad("Compression Opportunity Gap", "low",
				dbCoachComma(opportunity)+" tokens of shadow-only savings vs "+dbCoachComma(measured)+
					" measured. Active compression could save more",
				"First-read skeletons and broader bash coverage can close this gap as cohorts promote",
				"~"+dbCoachComma(opportunity)+" additional tokens recoverable")
			s.score -= 2
		}
	}

	// 8. Frequent model switching.
	if pyGT(multiPct, pyI(40)) && len(recent) >= 5 {
		s.addBad("Frequent Model Switching", "medium",
			dbCoachFixed(multiPct, 0)+"% of recent sessions used multiple models. Each switch invalidates the "+
				"prompt cache and can cause context quality drops",
			"Set your preferred model at session start with /model. Route subagents to cheaper models via "+
				"agent() opts instead of switching the main session model",
			"Consistent model usage improves cache hit rate by 10-20% and avoids quality grade drops")
		s.score -= 4
	}
	return history
}

// ---- trends._get_compression_coverage --------------------------------------------------------

// measure._NON_SAVINGS_COMPRESSION_FEATURES
var dbCoachNonSavingsFeatures = map[string]bool{
	"fresh_session_nudge": true, "cohort_demoted": true, "first_read_edit_followup": true,
	"cache_drop_warning": true, "agent_result_skeleton": true, "unknown": true, "loop_detection": true,
	"cold_guard": true, "delta_read_reread": true, "context_advisory_shadow": true,
	"context_size_advisory": true, "post_run_classify_shadow": true,
}

// dbCoachCompressionCoverage is what generate_coach_data reads of
// _get_compression_coverage(days=30): "available" and the tokens_saved sums of the measured and
// opportunity tiers (each tier sorted by events, descending, as the summed lists are).
func dbCoachCompressionCoverage(c *dbCtx) (available bool, measured, opportunity pyNum) {
	dbCountedInitDB(c) // conn = _init_trends_db()
	db, err := c.DB()
	if err != nil {
		ptQFail("db_coach_trends_db_unreadable")
	}
	if !colEnsureCountedViews(db) {
		ptQFail("db_coach_counted_views_unavailable") // Python's own connection creates them
	}
	lt := c.Now().In(c.Loc)
	wall := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(),
		lt.Nanosecond()/1000*1000, time.UTC).AddDate(0, 0, -30)
	cutoff := dbISOFormat(wall, time.UTC) // (datetime.now() - timedelta(days=30)).isoformat()
	rows, err := db.query("SELECT feature, tier, COUNT(*) as cnt, "+
		"SUM(original_tokens) as orig, SUM(compressed_tokens) as comp, "+
		"AVG(compression_ratio) as avg_ratio, "+
		"SUM(CASE WHEN verified = 1 THEN 1 ELSE 0 END) as vcnt "+
		"FROM "+colCountedSources["compression_events"][0]+" WHERE timestamp >= ? "+
		"GROUP BY feature, tier", cutoff)
	if err != nil {
		ptQFail("db_coach_compression_coverage_query") // Python's connection would report it as "error"
	}
	orZero := func(v any) pyNum {
		if v == nil {
			return pyI(0)
		}
		n, ok := ptQNumOf(v)
		if !ok {
			ptQFail("db_coach_coverage_not_number")
		}
		return n
	}
	type entry struct{ events, saved pyNum }
	tiers := map[string][]entry{}
	for _, r := range rows {
		feature, _ := r[0].(string)
		if _, isStr := r[0].(string); isStr && dbCoachNonSavingsFeatures[feature] {
			continue
		}
		cnt, orig, comp := orZero(r[2]), orZero(r[3]), orZero(r[4])
		tier := "estimated"
		if ts, isStr := r[1].(string); feature != "quality_nudge" && isStr &&
			(ts == "measured" || ts == "estimated" || ts == "opportunity") {
			tier = ts
		}
		tiers[tier] = append(tiers[tier], entry{cnt, pyMaxN(pySubN(orig, comp), pyI(0))})
		available = true
	}
	sum := func(l []entry) pyNum {
		sort.SliceStable(l, func(a, b int) bool { return pyGT(l[a].events, l[b].events) })
		vals := make([]pyNum, len(l))
		for i, e := range l {
			vals[i] = e.saved
		}
		return pySumN(vals...)
	}
	return available, sum(tiers["measured"]), sum(tiers["opportunity"])
}
