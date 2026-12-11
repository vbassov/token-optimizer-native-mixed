//go:build windows

package analytics

// db_coach_history_windows.go: the historical trend analysis of generate_coach_data
// (audit.py:4346-4563, "history" and its patterns) and trends._get_compression_coverage(days=30)
// for its compression step.

import (
	"sort"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbCoachHistory is the `if trends and trends.get("daily")` block: the history dict; it adds
// its patterns to s.
func dbCoachHistory(c *dbcore.Ctx, t pyx.Dict, s *dbCoachState) pyx.Dict {
	history := pyx.Dict{}
	daily := DbCoachList(DbCoachMust(t, "daily"), "daily")
	qt := DbCoachList(pyx.DictGetOr(t, "quality_trend", []any{}), "quality_trend")

	var recent, older []pyx.Dict
	for i, dv := range daily {
		d, ok := dv.(pyx.Dict)
		if !ok {
			pyx.Fail("db_coach_daily_not_dict")
		}
		for _, sv := range DbCoachList(pyx.DictGetOr(d, "session_details", []any{}), "session_details") {
			sd, ok := sv.(pyx.Dict)
			if !ok {
				pyx.Fail("db_coach_session_detail_not_dict")
			}
			if pyx.PtQTruthy(pyx.DictGetOr(sd, "continuation", nil)) {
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
	truthyVals := func(sessions []pyx.Dict, key string) []pyx.Num {
		var out []pyx.Num
		for _, sd := range sessions {
			if v := pyx.DictGetOr(sd, key, nil); pyx.PtQTruthy(v) {
				out = append(out, DbCoachNum(v, key))
			}
		}
		return out
	}

	// 1. Quality trend.
	if len(qt) >= 10 {
		avgQ := func(items []any) pyx.Num {
			vals := make([]pyx.Num, len(items))
			for i, it := range items {
				d, ok := it.(pyx.Dict)
				if !ok {
					pyx.Fail("db_coach_quality_trend_not_dict")
				}
				vals[i] = DbCoachNum(DbCoachMust(d, "avg_quality"), "avg_quality")
			}
			return DbCoachAvg(vals)
		}
		recentQ, priorQ := avgQ(qt[len(qt)-7:]), avgQ(qt[:len(qt)-7])
		history = append(history, pyx.DictItem{K: "quality_recent_avg", V: pyx.RoundN(recentQ, 1).Value()},
			pyx.DictItem{K: "quality_prior_avg", V: pyx.RoundN(priorQ, 1).Value()})
		delta := pyx.SubN(priorQ, recentQ)
		switch {
		case pyx.GT(delta, pyx.I(10)):
			s.addBad("Quality Declining", "high",
				"Average quality dropped from "+DbCoachFixed(priorQ, 0)+" to "+DbCoachFixed(recentQ, 0)+" over the last week",
				"Check for new MCP servers, growing CLAUDE.md, or longer sessions causing context fill",
				"Quality recovery prevents retry waste (typically 5,000-20,000 tokens per failed turn)")
			s.score -= 8
		case pyx.GT(delta, pyx.I(5)):
			s.addBad("Quality Drifting Down", "low",
				"Quality trending from "+DbCoachFixed(priorQ, 0)+" to "+DbCoachFixed(recentQ, 0),
				"Monitor for another week; consider proactive /compact in longer sessions", "Preventive")
			s.score -= 3
		}
	}

	// 2. Session duration creep.
	if len(recent) > 0 && len(older) > 0 {
		rd, od := truthyVals(recent, "duration_minutes"), truthyVals(older, "duration_minutes")
		if len(rd) > 0 && len(od) > 0 {
			rAvg, oAvg := DbCoachAvg(rd), DbCoachAvg(od)
			history = append(history, pyx.DictItem{K: "duration_recent_avg", V: pyx.RoundN(rAvg, 1).Value()},
				pyx.DictItem{K: "duration_prior_avg", V: pyx.RoundN(oAvg, 1).Value()})
			if pyx.GT(rAvg, pyx.MulN(oAvg, pyx.Fl(1.5))) && pyx.GT(rAvg, pyx.I(60)) {
				rt, ot := truthyVals(recent, "input_tokens"), truthyVals(older, "input_tokens")
				grew := len(rt) > 0 && len(ot) > 0 && pyx.GT(DbCoachAvg(rt), pyx.MulN(DbCoachAvg(ot), pyx.Fl(1.25)))
				if grew {
					up := pyx.MulN(pyx.SubN(pyx.DivN(DbCoachAvg(rt), DbCoachAvg(ot)), pyx.I(1)), pyx.I(100))
					s.addBad("Session Duration Creep", "medium",
						"Sessions averaging "+DbCoachFixed(rAvg, 0)+" min (was "+DbCoachFixed(oAvg, 0)+
							" min) with per-session input volume up "+DbCoachFixed(up, 0)+"% — real context growth, not idle time",
						"Use /compact proactively around the midpoint. Break large tasks into focused sessions",
						"Not estimated: duration is not a token measure; compacting earlier reduces context fill")
					s.score -= 5
				} else {
					s.addBad("Session Duration Creep", "low",
						"Elapsed sessions averaging "+DbCoachFixed(rAvg, 0)+" min (was "+DbCoachFixed(oAvg, 0)+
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
		if pyx.GT(DbCoachNum(pyx.DictGetOr(sd, "model_count", int64(1)), "model_count"), pyx.I(1)) {
			multi++
		}
	}
	multiPct := pyx.I(0)
	if len(recent) > 0 {
		multiPct = pyx.MulN(pyx.DivN(pyx.I(multi), pyx.I(int64(len(recent)))), pyx.I(100))
	}
	history = append(history, pyx.DictItem{K: "multi_model_session_pct", V: pyx.RoundN(multiPct, 1).Value()})
	if len(recent) > 0 && len(older) > 0 {
		// [s.get("cache_hit_rate", 0) for s in sessions if s.get("cache_hit_rate") is not None]
		hits := func(sessions []pyx.Dict) []pyx.Num {
			var out []pyx.Num
			for _, sd := range sessions {
				if v := pyx.DictGetOr(sd, "cache_hit_rate", nil); v != nil {
					out = append(out, DbCoachNum(v, "cache_hit_rate"))
				}
			}
			return out
		}
		rc, oc := hits(recent), hits(older)
		if len(rc) > 0 && len(oc) > 0 {
			rAvg, oAvg := DbCoachAvg(rc), DbCoachAvg(oc)
			history = append(history, pyx.DictItem{K: "cache_hit_recent_avg", V: pyx.RoundN(rAvg, 3).Value()},
				pyx.DictItem{K: "cache_hit_prior_avg", V: pyx.RoundN(oAvg, 3).Value()})
			if pyx.GT(pyx.SubN(oAvg, rAvg), pyx.Fl(0.10)) && pyx.GT(oAvg, pyx.Fl(0.4)) {
				if pyx.GT(multiPct, pyx.I(25)) {
					s.addBad("Cache Hit Rate Dropping (Model Switches)", "low",
						"Cache hit rate fell from "+dbDetectPct0(oAvg.Float())+" to "+dbDetectPct0(rAvg.Float())+", but "+
							DbCoachFixed(multiPct, 0)+"% of recent sessions switched models mid-session. "+
							"Model switches invalidate the prompt cache (expected behavior)",
						"Pick one model per session when possible. Use /model at session start, not mid-conversation. "+
							"Subagent model routing (Haiku/Sonnet) is fine, it runs in separate contexts",
						"Avoiding mid-session model switches can recover 10-20% cache hit rate")
					s.score -= 2
				} else {
					s.addBad("Cache Hit Rate Dropping", "medium",
						"Cache hit rate fell from "+dbDetectPct0(oAvg.Float())+" to "+dbDetectPct0(rAvg.Float())+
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
		if g := pyx.DictGetOr(sd, "quality_grade", nil); pyx.PtQTruthy(g) {
			grades = append(grades, g)
		}
	}
	if len(grades) >= 5 {
		var low int64
		dist := pyx.Dict{}
		for _, g := range grades {
			gs, ok := g.(string)
			if !ok {
				pyx.Fail("db_coach_grade_not_str") // a non-str dict key
			}
			if gs == "D" || gs == "F" {
				low++
			}
		}
		dPct := pyx.MulN(pyx.DivN(pyx.I(low), pyx.I(int64(len(grades)))), pyx.I(100))
		for _, g := range grades {
			dist = collect.CountKey(dist, g.(string))
		}
		history = append(history, pyx.DictItem{K: "grade_d_pct_recent", V: pyx.RoundN(dPct, 1).Value()}, pyx.DictItem{K: "grade_distribution", V: dist})
		detail := DbCoachFixed(dPct, 0) + "% of recent sessions scored D or below"
		switch {
		case pyx.GT(dPct, pyx.I(50)):
			s.addBad("Majority Low-Grade Sessions", "high", detail,
				"Run /token-optimizer for a full audit. Common causes: bloated tool outputs, stale reads, "+
					"long sessions without compaction",
				"Improving average grade from D to B typically saves 15-30% of session cost")
			s.score -= 8
		case pyx.GT(dPct, pyx.I(30)):
			s.addBad("Many Low-Grade Sessions", "medium", detail,
				"Focus on the longest sessions first. Quality degrades fastest after context passes 60%",
				"Each grade improvement saves ~5-10% per session")
			s.score -= 4
		}
	}

	// 5. Cost awareness.
	if tc := pyx.DictGetOr(t, "total_cost_usd", nil); pyx.PtQTruthy(tc) {
		total := DbCoachNum(tc, "total_cost_usd")
		period := pyx.DictGetOr(t, "period_days", int64(30))
		sessionsV := pyx.DictGetOr(t, "session_count", int64(1))
		perSession := pyx.DivN(total, pyx.MaxN(DbCoachNum(sessionsV, "session_count"), pyx.I(1)))
		history = append(history, pyx.DictItem{K: "total_cost_usd", V: pyx.RoundN(total, 2).Value()},
			pyx.DictItem{K: "cost_per_session_usd", V: pyx.RoundN(perSession, 4).Value()},
			pyx.DictItem{K: "sessions_in_period", V: sessionsV})
		if pyx.GT(perSession, pyx.Fl(2.0)) {
			s.addBad("High Cost Per Session", "medium",
				"Estimated API-equivalent cost: $"+DbCoachFixed(perSession, 2)+"/session ($"+DbCoachFixed(total, 2)+
					" across "+dbPlanStr(sessionsV)+" sessions in "+dbPlanStr(period)+" days); not a billing statement",
				"Route simple tasks to Sonnet/Haiku. Use /compact in long sessions. Review unused skills",
				"Not estimated: requires a measured model-routing or compression comparison")
			s.score -= 3
		}
	}

	// 6. Session length vs quality.
	type pair struct{ d, q pyx.Num }
	var pairs []pair
	for _, sd := range recent {
		dv, qv := pyx.DictGetOr(sd, "duration_minutes", nil), pyx.DictGetOr(sd, "quality_score", nil)
		if pyx.PtQTruthy(dv) && pyx.PtQTruthy(qv) {
			pairs = append(pairs, pair{DbCoachNum(dv, "duration_minutes"), DbCoachNum(qv, "quality_score")})
		}
	}
	if len(pairs) >= 10 {
		var short, long []pyx.Num
		for _, p := range pairs {
			if pyx.LT(p.d, pyx.I(60)) {
				short = append(short, p.q)
			}
			if pyx.GE(p.d, pyx.I(120)) {
				long = append(long, p.q)
			}
		}
		if len(short) > 0 && len(long) > 0 {
			sAvg, lAvg := DbCoachAvg(short), DbCoachAvg(long)
			history = append(history, pyx.DictItem{K: "quality_short_sessions", V: pyx.RoundN(sAvg, 1).Value()},
				pyx.DictItem{K: "quality_long_sessions", V: pyx.RoundN(lAvg, 1).Value()})
			if pyx.GT(pyx.SubN(sAvg, lAvg), pyx.I(15)) {
				history = append(history, pyx.DictItem{K: "optimal_session_hint",
					V: "Sessions under 60 min score significantly higher. Consider breaking long tasks into focused sessions"})
			}
		}
	}

	// 7. Compression effectiveness.
	if available, measured, opportunity := dbCoachCompressionCoverage(c); available {
		history = append(history, pyx.DictItem{K: "compression_measured_saved", V: measured.Value()},
			pyx.DictItem{K: "compression_opportunity_tokens", V: opportunity.Value()})
		if pyx.GT(opportunity, pyx.MulN(measured, pyx.I(2))) && pyx.GT(opportunity, pyx.I(100_000)) {
			s.addBad("Compression Opportunity Gap", "low",
				DbCoachComma(opportunity)+" tokens of shadow-only savings vs "+DbCoachComma(measured)+
					" measured. Active compression could save more",
				"First-read skeletons and broader bash coverage can close this gap as cohorts promote",
				"~"+DbCoachComma(opportunity)+" additional tokens recoverable")
			s.score -= 2
		}
	}

	// 8. Frequent model switching.
	if pyx.GT(multiPct, pyx.I(40)) && len(recent) >= 5 {
		s.addBad("Frequent Model Switching", "medium",
			DbCoachFixed(multiPct, 0)+"% of recent sessions used multiple models. Each switch invalidates the "+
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
var DbCoachNonSavingsFeatures = map[string]bool{
	"fresh_session_nudge": true, "cohort_demoted": true, "first_read_edit_followup": true,
	"cache_drop_warning": true, "agent_result_skeleton": true, "unknown": true, "loop_detection": true,
	"cold_guard": true, "delta_read_reread": true, "context_advisory_shadow": true,
	"context_size_advisory": true, "post_run_classify_shadow": true,
}

// dbCoachCompressionCoverage is what generate_coach_data reads of
// _get_compression_coverage(days=30): "available" and the tokens_saved sums of the measured and
// opportunity tiers (each tier sorted by events, descending, as the summed lists are).
func dbCoachCompressionCoverage(c *dbcore.Ctx) (available bool, measured, opportunity pyx.Num) {
	DbCountedInitDB(c) // conn = _init_trends_db()
	db, err := c.DB()
	if err != nil {
		pyx.Fail("db_coach_trends_db_unreadable")
	}
	if !store.ColEnsureCountedViews(db) {
		pyx.Fail("db_coach_counted_views_unavailable") // Python's own connection creates them
	}
	lt := c.Now().In(c.Loc)
	wall := time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(),
		lt.Nanosecond()/1000*1000, time.UTC).AddDate(0, 0, -30)
	cutoff := dbcore.ISOFormat(wall, time.UTC) // (datetime.now() - timedelta(days=30)).isoformat()
	rows, err := db.Query("SELECT feature, tier, COUNT(*) as cnt, "+
		"SUM(original_tokens) as orig, SUM(compressed_tokens) as comp, "+
		"AVG(compression_ratio) as avg_ratio, "+
		"SUM(CASE WHEN verified = 1 THEN 1 ELSE 0 END) as vcnt "+
		"FROM "+store.ColCountedSources["compression_events"][0]+" WHERE timestamp >= ? "+
		"GROUP BY feature, tier", cutoff)
	if err != nil {
		pyx.Fail("db_coach_compression_coverage_query") // Python's connection would report it as "error"
	}
	orZero := func(v any) pyx.Num {
		if v == nil {
			return pyx.I(0)
		}
		n, ok := pyx.NumOf(v)
		if !ok {
			pyx.Fail("db_coach_coverage_not_number")
		}
		return n
	}
	type entry struct{ events, saved pyx.Num }
	tiers := map[string][]entry{}
	for _, r := range rows {
		feature, _ := r[0].(string)
		if _, isStr := r[0].(string); isStr && DbCoachNonSavingsFeatures[feature] {
			continue
		}
		cnt, orig, comp := orZero(r[2]), orZero(r[3]), orZero(r[4])
		tier := "estimated"
		if ts, isStr := r[1].(string); feature != "quality_nudge" && isStr &&
			(ts == "measured" || ts == "estimated" || ts == "opportunity") {
			tier = ts
		}
		tiers[tier] = append(tiers[tier], entry{cnt, pyx.MaxN(pyx.SubN(orig, comp), pyx.I(0))})
		available = true
	}
	sum := func(l []entry) pyx.Num {
		sort.SliceStable(l, func(a, b int) bool { return pyx.GT(l[a].events, l[b].events) })
		vals := make([]pyx.Num, len(l))
		for i, e := range l {
			vals[i] = e.saved
		}
		return pyx.SumN(vals...)
	}
	return available, sum(tiers["measured"]), sum(tiers["opportunity"])
}
