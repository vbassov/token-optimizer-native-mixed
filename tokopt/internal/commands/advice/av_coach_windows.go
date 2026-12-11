//go:build windows

package advice

// av_coach_windows.go: `tokopt coach [--json] [--focus F]`
// (cache_policy._coach_cli, and what generate_coach_data adds for it beyond
// the dashboard's Coach tab: focus_area, deterministic_candidates and
// quality_archive._coach_compact_advice_block).

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	avDetcCoachBudgetS     = 8.0 // _DETCAND_COACH_BUDGET_S
	avDetcCoachMaxSessions = 60  // _DETCAND_COACH_MAX_SESSIONS

	avAdviceCoachDays        = 30
	avAdviceCoachMaxSessions = 150
	avAdviceCoachBudget      = 4 * time.Second
	avAdviceCoachCacheTTL    = 6 * 3600.0
)

func RunCoach(args []string) int { return cmdmisc.AvRun(args, avCoach) }

func avCoach(x *analytics.AvCtx, args []string) int {
	var focus any
	for i, a := range args {
		if a == "--focus" && i+1 < len(args) {
			focus = args[i+1]
		}
	}
	data := avCoachData(x, focus)
	if settings.ContainsStr(args, "--json") {
		data = quality.JsonObjSet(data, "subagent_cache", cmdmisc.SubagentBlock(x))
		x.C.Print(quality.JsonDumpsIndent(data, true))
		return 0
	}
	avCoachText(x, data)
	return 0
}

// avCoachData is generate_coach_data(focus, include_deterministic=True).
func avCoachData(x *analytics.AvCtx, focus any) pyx.JsonObj {
	comps := x.Components()
	window, _ := quality.DetectContextWindow(x.C.Env)
	var base pyx.JsonObj
	func() {
		defer dbcore.DbGuard(dbcore.DbCoachGuard)
		base = analytics.DbCoachGenerate(x.Db, comps, settings.SsStructTotals(comps), window, analytics.DbCoachRecollectTrends(x.Db))
	}()
	extra := []pyx.JsonKV{{K: "deterministic_candidates",
		V: avDetcData(x, 30, avDetcCoachBudgetS, avDetcCoachMaxSessions, true, nil)}}
	if advice := avCoachCompactAdvice(x); len(advice) > 0 {
		extra = append(extra, pyx.JsonKV{K: "compact_advice", V: advice})
	}
	out := pyx.JsonObj{}
	for _, kv := range base {
		switch kv.K {
		case "focus_area":
			kv.V = focus
		case "usage_recommendations": // Python adds it after the two above
			out, extra = append(out, extra...), nil
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

// avCoachCompactAdvice is _coach_compact_advice_block(days=30).
func avCoachCompactAdvice(x *analytics.AvCtx) pyx.JsonObj {
	path := filepath.Join(x.C.Snap, "compact_advice_cache.json")
	if f := platform.PtQReadJSON(path, false); f.State == platform.JsonFileOK {
		cached, _ := f.V.(pyx.JsonObj)
		ts, status := pyx.FloatAny(pyx.PtQGet(cached, "_cached_ts", int64(0)))
		if cached != nil && ledger.SsPyEq(pyx.PtQGet(cached, "days", nil), int64(avAdviceCoachDays)) &&
			ledger.SsPyEq(pyx.PtQGet(cached, "_schema", nil), int64(2)) && status == pyx.FloatOK &&
			ledger.McScNow()-ts < avAdviceCoachCacheTTL {
			out := pyx.JsonObj{}
			for _, kv := range cached {
				if !strings.HasPrefix(kv.K, "_") {
					out = append(out, kv)
				}
			}
			return out
		}
	}
	rep := cmdmisc.McCompactAdviceCapped(x.Sc.E, avAdviceCoachDays, avAdviceCoachMaxSessions, time.Now().Add(avAdviceCoachBudget)).Obj
	block := avAdviceCoachView(rep)
	record := append(append(pyx.JsonObj{}, block...), pyx.JsonKV{K: "_cached_ts", V: ledger.McScNow()}, pyx.JsonKV{K: "_schema", V: int64(2)})
	ledger.SsMiscWriteJSONAtomic(path, record, ".compact_advice.")
	return block
}

// avAdviceCoachView is _advice_coach_view(rep).
func avAdviceCoachView(rep pyx.JsonObj) pyx.JsonObj {
	get := func(k string) any { return pyx.PtQGet(rep, k, nil) }
	window, _ := get("default_window").(pyx.JsonObj)
	tooThin := pyx.PtQTruthy(get("too_thin"))
	rows := []any{}
	if !tooThin {
		list, _ := get("windows").([]any)
		for _, v := range list {
			e, ok := v.(pyx.JsonObj)
			if !ok {
				pyx.PtQFail("compact advice window that is not a dict")
			}
			row := pyx.JsonObj{}
			for _, k := range []string{"label", "window", "is_default", "extra_compactions", "cache_read_tokens_avoided",
				"avoided_share_pct", "compaction_cost_tokens", "net_tokens", "net_usd"} {
				row = append(row, pyx.JsonKV{K: k, V: pyx.PtQGet(e, k, nil)})
			}
			rows = append(rows, row)
		}
	}
	measured, _ := get("measurements").(pyx.JsonObj)
	if measured == nil {
		measured = pyx.JsonObj{}
	}
	return pyx.JsonObj{
		{K: "estimate", V: true},
		{K: "days", V: get("days")},
		{K: "billing", V: get("billing")},
		{K: "dollars", V: "API-equivalent list-price estimates, not a bill"},
		{K: "resolved_window", V: pyx.JsonObj{{K: "tokens", V: pyx.PtQGet(window, "tokens", nil)}, {K: "source", V: pyx.PtQGet(window, "source", nil)},
			{K: "model", V: pyx.PtQGet(window, "model", nil)}}},
		{K: "sessions_replayed", V: get("sessions_replayed")},
		{K: "recorded_compactions", V: get("recorded_compactions")},
		{K: "truncated", V: pyx.PtQTruthy(get("truncated"))},
		{K: "too_thin", V: tooThin},
		{K: "rows", V: rows},
		{K: "smallest_positive_window", V: get("smallest_positive_window")},
		{K: "assumptions", V: measured},
	}
}

func avCoachText(x *analytics.AvCtx, data pyx.JsonObj) {
	num := func(o pyx.JsonObj, k string) pyx.Num { return analytics.DbCoachNum(analytics.DbCoachMust(o, k), k) }
	comma := func(o pyx.JsonObj, k string) string { return analytics.DbCoachComma(num(o, k)) }
	text := func(o pyx.JsonObj, k string) string { return pyx.PtQStr(analytics.DbCoachMust(o, k)) }
	list := func(o pyx.JsonObj, k string) []pyx.JsonObj {
		var out []pyx.JsonObj
		l, _ := pyx.PtQGet(o, k, nil).([]any)
		for _, v := range l {
			d, ok := v.(pyx.JsonObj)
			if !ok {
				pyx.PtQFail("coach row that is not a dict: " + k)
			}
			out = append(out, d)
		}
		return out
	}
	p := x.C.Print
	snap := analytics.DbCoachDict(data, "snapshot")
	p("\n  Token Health Score: " + text(data, "health_score") + "/100")
	p("  Startup overhead: " + comma(snap, "total_overhead") + " tokens (" + text(snap, "overhead_pct") + "% of " +
		analytics.DbPlanItoa(cmdmisc.AvInt(snap, "context_window")/1000) + "K)")
	p("  Usable context: ~" + comma(snap, "usable_tokens") + " tokens (after overhead + autocompact buffer)")
	p("  Skills: " + text(snap, "skill_count") + " (" + comma(snap, "skill_tokens") + " tokens)")
	if basis := pyx.PtQGet(snap, "skills_basis", nil); pyx.PtQTruthy(basis) {
		p("          (" + pyx.PtQStr(basis) + ")")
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
	if sc, _ := pyx.PtQGet(data, "subagent_costs", nil).(pyx.JsonObj); len(sc) > 0 {
		p("  Subagent spend: $" + analytics.DbCoachFixed(num(sc, "total_usd"), 2) + " (" + text(sc, "pct_of_spend") + "% of recent sessions)")
		top := list(sc, "top_subagents")
		for _, s := range top[:min(3, len(top))] {
			p("    " + ledger.ColStripANSI(text(s, "name")) + ": $" + text(s, "cost_usd") + " (" + comma(s, "tokens") + " tokens, " +
				ledger.ColStripANSI(text(s, "model")) + ")")
		}
		p("")
	}
	if prompts := list(data, "costly_prompts"); len(prompts) > 0 {
		p("  Most expensive prompts (last 7 days):")
		for i, c := range prompts[:min(5, len(prompts))] {
			preview := []rune(ledger.ColStripANSI(text(c, "text")))
			preview = preview[:min(70, len(preview))]
			p("    " + analytics.DbPlanItoa(int64(i+1)) + ". $" + text(c, "cost_usd") + " (" + comma(c, "tokens_in") + " in) \"" +
				strings.ReplaceAll(string(preview), "\n", " ") + "...\"")
		}
		p("")
	}
	if det, _ := pyx.PtQGet(data, "deterministic_candidates", nil).(pyx.JsonObj); len(det) > 0 {
		p("  " + ledger.ColStripANSI(avDetcSummary(det)))
		if pyx.PtQTruthy(pyx.PtQGet(det, "candidates", nil)) {
			p("    Details: " + analytics.DbCoachMeasureCLI(x.Db) + " deterministic-candidates")
		}
		p("")
	}
	lines, covered := recommendations(x)
	for _, line := range lines {
		p("  " + line)
	}
	if len(lines) > 0 {
		p("")
	}
	if !covered["subagent_cache"] {
		if line := subagentAdvice(x); line != "" {
			p("  Subagent cache: " + line)
			p("")
		}
	}
	if qs, _ := pyx.PtQGet(data, "questions", nil).([]any); len(qs) > 0 {
		p("  Coaching questions:")
		for _, q := range qs {
			p("    ? " + pyx.PtQStr(q))
		}
		p("")
	}
}
