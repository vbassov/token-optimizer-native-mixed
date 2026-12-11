//go:build windows

package main

// av_coach_windows.go: `tokopt coach [--json] [--focus F]`
// (cache_policy._coach_cli, and what generate_coach_data adds for it beyond
// the dashboard's Coach tab: focus_area, deterministic_candidates and
// quality_archive._coach_compact_advice_block).

import (
	"path/filepath"
	"strings"
	"time"
)

const (
	avDetcCoachBudgetS     = 8.0 // _DETCAND_COACH_BUDGET_S
	avDetcCoachMaxSessions = 60  // _DETCAND_COACH_MAX_SESSIONS

	avAdviceCoachDays        = 30
	avAdviceCoachMaxSessions = 150
	avAdviceCoachBudget      = 4 * time.Second
	avAdviceCoachCacheTTL    = 6 * 3600.0
)

func runCoach(args []string) int { return avRun(args, avCoach) }

func avCoach(x *avCtx, args []string) int {
	var focus any
	for i, a := range args {
		if a == "--focus" && i+1 < len(args) {
			focus = args[i+1]
		}
	}
	data := avCoachData(x, focus)
	if containsStr(args, "--json") {
		data = jsonObjSet(data, "subagent_cache", x.subagentBlock())
		x.c.Print(jsonDumpsIndent(data, true))
		return 0
	}
	avCoachText(x, data)
	return 0
}

// avCoachData is generate_coach_data(focus, include_deterministic=True).
func avCoachData(x *avCtx, focus any) jsonObj {
	comps := x.components()
	window, _ := x.c.env.detectContextWindow()
	var base jsonObj
	func() {
		defer dbGuard(dbCoachGuard)
		base = dbCoachGenerate(x.db, comps, ssStructTotals(comps), window, dbCoachRecollectTrends(x.db))
	}()
	extra := []jsonKV{{"deterministic_candidates",
		avDetcData(x, 30, avDetcCoachBudgetS, avDetcCoachMaxSessions, true, nil)}}
	if advice := avCoachCompactAdvice(x); len(advice) > 0 {
		extra = append(extra, jsonKV{"compact_advice", advice})
	}
	out := jsonObj{}
	for _, kv := range base {
		switch kv.k {
		case "focus_area":
			kv.v = focus
		case "usage_recommendations": // Python adds it after the two above
			out, extra = append(out, extra...), nil
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// avCoachCompactAdvice is _coach_compact_advice_block(days=30).
func avCoachCompactAdvice(x *avCtx) jsonObj {
	path := filepath.Join(x.c.snap, "compact_advice_cache.json")
	if f := ptQReadJSON(path, false); f.state == jsonFileOK {
		cached, _ := f.v.(jsonObj)
		ts, status := pyFloatAny(ptQGet(cached, "_cached_ts", int64(0)))
		if cached != nil && ssPyEq(ptQGet(cached, "days", nil), int64(avAdviceCoachDays)) &&
			ssPyEq(ptQGet(cached, "_schema", nil), int64(2)) && status == pyFloatOK &&
			mcScNow()-ts < avAdviceCoachCacheTTL {
			out := jsonObj{}
			for _, kv := range cached {
				if !strings.HasPrefix(kv.k, "_") {
					out = append(out, kv)
				}
			}
			return out
		}
	}
	rep := mcCompactAdviceCapped(x.sc.e, avAdviceCoachDays, avAdviceCoachMaxSessions, time.Now().Add(avAdviceCoachBudget)).obj
	block := avAdviceCoachView(rep)
	record := append(append(jsonObj{}, block...), jsonKV{"_cached_ts", mcScNow()}, jsonKV{"_schema", int64(2)})
	ssMiscWriteJSONAtomic(path, record, ".compact_advice.")
	return block
}

// avAdviceCoachView is _advice_coach_view(rep).
func avAdviceCoachView(rep jsonObj) jsonObj {
	get := func(k string) any { return ptQGet(rep, k, nil) }
	window, _ := get("default_window").(jsonObj)
	tooThin := ptQTruthy(get("too_thin"))
	rows := []any{}
	if !tooThin {
		list, _ := get("windows").([]any)
		for _, v := range list {
			e, ok := v.(jsonObj)
			if !ok {
				ptQFail("compact advice window that is not a dict")
			}
			row := jsonObj{}
			for _, k := range []string{"label", "window", "is_default", "extra_compactions", "cache_read_tokens_avoided",
				"avoided_share_pct", "compaction_cost_tokens", "net_tokens", "net_usd"} {
				row = append(row, jsonKV{k, ptQGet(e, k, nil)})
			}
			rows = append(rows, row)
		}
	}
	measured, _ := get("measurements").(jsonObj)
	if measured == nil {
		measured = jsonObj{}
	}
	return jsonObj{
		{"estimate", true},
		{"days", get("days")},
		{"billing", get("billing")},
		{"dollars", "API-equivalent list-price estimates, not a bill"},
		{"resolved_window", jsonObj{{"tokens", ptQGet(window, "tokens", nil)}, {"source", ptQGet(window, "source", nil)},
			{"model", ptQGet(window, "model", nil)}}},
		{"sessions_replayed", get("sessions_replayed")},
		{"recorded_compactions", get("recorded_compactions")},
		{"truncated", ptQTruthy(get("truncated"))},
		{"too_thin", tooThin},
		{"rows", rows},
		{"smallest_positive_window", get("smallest_positive_window")},
		{"assumptions", measured},
	}
}

func avCoachText(x *avCtx, data jsonObj) {
	num := func(o jsonObj, k string) pyNum { return dbCoachNum(dbCoachMust(o, k), k) }
	comma := func(o jsonObj, k string) string { return dbCoachComma(num(o, k)) }
	text := func(o jsonObj, k string) string { return ptQStr(dbCoachMust(o, k)) }
	list := func(o jsonObj, k string) []jsonObj {
		var out []jsonObj
		l, _ := ptQGet(o, k, nil).([]any)
		for _, v := range l {
			d, ok := v.(jsonObj)
			if !ok {
				ptQFail("coach row that is not a dict: " + k)
			}
			out = append(out, d)
		}
		return out
	}
	p := x.c.Print
	snap := dbCoachDict(data, "snapshot")
	p("\n  Token Health Score: " + text(data, "health_score") + "/100")
	p("  Startup overhead: " + comma(snap, "total_overhead") + " tokens (" + text(snap, "overhead_pct") + "% of " +
		dbPlanItoa(avInt(snap, "context_window")/1000) + "K)")
	p("  Usable context: ~" + comma(snap, "usable_tokens") + " tokens (after overhead + autocompact buffer)")
	p("  Skills: " + text(snap, "skill_count") + " (" + comma(snap, "skill_tokens") + " tokens)")
	if basis := ptQGet(snap, "skills_basis", nil); ptQTruthy(basis) {
		p("          (" + ptQStr(basis) + ")")
	}
	p("  CLAUDE.md: " + comma(snap, "claude_md_tokens") + " tokens")
	p("  MCP: " + text(snap, "mcp_server_count") + " servers (" + comma(snap, "mcp_tokens") + " tokens)")
	p("")
	if bad := list(data, "patterns_bad"); len(bad) > 0 {
		p("  Issues detected:")
		for _, b := range bad {
			sev := map[string]string{"high": "!!!", "medium": "!!"}[text(b, "severity")]
			if sev == "" {
				sev = "!"
			}
			p("    [" + sev + "] " + text(b, "name") + ": " + text(b, "detail"))
		}
		p("")
	}
	if good := list(data, "patterns_good"); len(good) > 0 {
		p("  Good practices:")
		for _, g := range good {
			p("    [OK] " + text(g, "name") + ": " + text(g, "detail"))
		}
		p("")
	}
	if sc, _ := ptQGet(data, "subagent_costs", nil).(jsonObj); len(sc) > 0 {
		p("  Subagent spend: $" + dbCoachFixed(num(sc, "total_usd"), 2) + " (" + text(sc, "pct_of_spend") + "% of recent sessions)")
		top := list(sc, "top_subagents")
		for _, s := range top[:min(3, len(top))] {
			p("    " + colStripANSI(text(s, "name")) + ": $" + text(s, "cost_usd") + " (" + comma(s, "tokens") + " tokens, " +
				colStripANSI(text(s, "model")) + ")")
		}
		p("")
	}
	if prompts := list(data, "costly_prompts"); len(prompts) > 0 {
		p("  Most expensive prompts (last 7 days):")
		for i, c := range prompts[:min(5, len(prompts))] {
			preview := []rune(colStripANSI(text(c, "text")))
			preview = preview[:min(70, len(preview))]
			p("    " + dbPlanItoa(int64(i+1)) + ". $" + text(c, "cost_usd") + " (" + comma(c, "tokens_in") + " in) \"" +
				strings.ReplaceAll(string(preview), "\n", " ") + "...\"")
		}
		p("")
	}
	if det, _ := ptQGet(data, "deterministic_candidates", nil).(jsonObj); len(det) > 0 {
		p("  " + colStripANSI(avDetcSummary(det)))
		if ptQTruthy(ptQGet(det, "candidates", nil)) {
			p("    Details: " + dbCoachMeasureCLI(x.db) + " deterministic-candidates")
		}
		p("")
	}
	lines, covered := x.recommendations()
	for _, line := range lines {
		p("  " + line)
	}
	if len(lines) > 0 {
		p("")
	}
	if !covered["subagent_cache"] {
		if line := x.subagentAdvice(); line != "" {
			p("  Subagent cache: " + line)
			p("")
		}
	}
	if qs, _ := ptQGet(data, "questions", nil).([]any); len(qs) > 0 {
		p("  Coaching questions:")
		for _, q := range qs {
			p("    ? " + ptQStr(q))
		}
		p("")
	}
}
