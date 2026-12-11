//go:build windows

package advice

// av_quick_windows.go: `tokopt quick [--json]` (audit.quick_scan,
// _auto_snapshot, transcript_product.quick_win).

import (
	"fmt"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// No model names or scores here: they go stale with every release.
const avQuickCoaching = "At 1M, long-context recall still varies by model and by task. Benchmark your own\n" +
	"  workload before relying on the far end of the window."

type avOffender struct {
	name          string
	count, tokens int64
	detail        string
}

type avWin struct {
	action         string
	savings        int64
	detail, extend string
}

func RunQuick(args []string) int { return cmdmisc.AvRun(args, avQuick) }

func avQuick(x *analytics.AvCtx, args []string) int {
	comps := x.Components()
	totals := settings.SsStructTotals(comps)
	window, source := qualitypkg.DetectContextWindow(x.C.Env)
	window = max(window, 1)

	overhead := cmdmisc.AvInt(totals, "estimated_total")
	overheadPct := float64(overhead) / float64(window) * 100
	usable := max(0, window/2-overhead)
	compact := qualitypkg.ResolveCompactWindow(x.C.Env, nil)
	messages := max(0, compact.Tokens-overhead) / 5000
	fill := float64(overhead) / float64(window)
	quality, curve := qualitypkg.PtEstimateQualityWithCurve(pyx.Fl(fill))
	band := qualitypkg.PtDegradationBand(pyx.Fl(fill))

	var offenders []avOffender
	skills := analytics.DbCoachDict(comps, "skills")
	if n := cmdmisc.AvInt(skills, "count"); n > 0 {
		offenders = append(offenders, avOffender{"skills", n, cmdmisc.AvInt(skills, "tokens"),
			analytics.DbPlanItoa(n) + " skill metadata entries"})
	}
	mcp := analytics.DbCoachDict(comps, "mcp_tools")
	if n := cmdmisc.AvInt(mcp, "count"); n > 0 {
		detail := analytics.DbPlanItoa(n) + " MCP servers"
		if eager := cmdmisc.AvInt(mcp, "eager_tool_count"); eager > 0 {
			detail += " (" + analytics.DbPlanItoa(eager) + " with eager-loaded tools)"
		}
		offenders = append(offenders, avOffender{"mcp", n, cmdmisc.AvInt(mcp, "tokens"), detail})
	}
	// Each CLAUDE.md on its own, in key order.
	var keys []string
	for _, kv := range comps {
		if strings.HasPrefix(kv.K, "claude_md") {
			if d, _ := kv.V.(pyx.JsonObj); pyx.PtQTruthy(pyx.PtQGet(d, "exists", nil)) {
				keys = append(keys, kv.K)
			}
		}
	}
	sort.Strings(keys)
	var files []avOffender // count = lines, detail = display path
	for _, k := range keys {
		d := analytics.DbCoachDict(comps, k)
		path := k
		if p, ok := pyx.PtQGet(d, "path", "").(string); ok && p != "" {
			path = p
		}
		f := avOffender{"claude_md", cmdmisc.AvInt(d, "lines"), cmdmisc.AvInt(d, "tokens"), strings.ReplaceAll(path, x.Db.Home, "~")}
		files = append(files, f)
		if f.tokens > 0 {
			f.detail += " (" + analytics.DbPlanItoa(f.count) + " lines)"
			offenders = append(offenders, f)
		}
	}
	mem := analytics.DbCoachDict(comps, "memory_md")
	memLines := cmdmisc.AvInt(mem, "lines")
	if t := cmdmisc.AvInt(mem, "tokens"); t > 0 {
		offenders = append(offenders, avOffender{"memory_md", memLines, t, "MEMORY.md (" + analytics.DbPlanItoa(memLines) + " lines)"})
	}
	sort.SliceStable(offenders, func(i, j int) bool { return offenders[i].tokens > offenders[j].tokens })
	top := offenders[:min(3, len(offenders))]

	product := analytics.DbPlanProductFromFacade(x.Db)
	win := avUnusedSkillsWin(x, skills, product)
	if win == nil {
		// The largest file that is both over 5000 tokens and over 200 lines.
		var big *avOffender
		for i := range files {
			if f := &files[i]; f.tokens > 5000 && f.count > 200 && (big == nil || f.tokens > big.tokens) {
				big = f
			}
		}
		if big != nil {
			perLine := float64(big.tokens) / float64(max(big.count, 1))
			if saved := max(0, big.tokens-pyx.TruncInt(200*perLine)); saved > 0 {
				win = &avWin{
					action:  "Slim " + big.detail + " from " + analytics.DbPlanItoa(big.count) + " lines to under 200 (per Anthropic guidance)",
					savings: saved,
					detail:  "save ~" + ledger.DbDetectComma(saved) + " tokens/session",
					extend:  "Extends peak quality zone by ~" + ledger.DbDetectComma(saved) + " tokens",
				}
			}
		}
	}

	var coaching any
	if window >= 500_000 {
		coaching = avQuickCoaching
	}
	grade := qualitypkg.PtScoreToGrade(quality)

	if settings.ContainsStr(args, "--json") {
		list := make([]any, len(top))
		for i, o := range top {
			list[i] = pyx.JsonObj{{K: "name", V: o.name}, {K: "count", V: o.count}, {K: "tokens", V: o.tokens}, {K: "detail", V: o.detail}}
		}
		var quickWin any
		if win != nil {
			quickWin = pyx.JsonObj{{K: "action", V: win.action}, {K: "savings", V: win.savings}, {K: "detail", V: win.detail}, {K: "extend", V: win.extend}}
		}
		result := pyx.JsonObj{
			{K: "context_window", V: window},
			{K: "context_source", V: source},
			{K: "overhead_tokens", V: overhead},
			{K: "overhead_pct", V: pyx.RoundN(pyx.Fl(overheadPct), 1).Value()},
			{K: "usable_before_degradation", V: usable},
			{K: "messages_before_compact", V: messages},
			{K: "fill_pct", V: pyx.RoundN(pyx.Fl(fill*100), 1).Value()},
			{K: "quality_estimate", V: quality},
			{K: "quality_curve", V: curve},
			{K: "quality_basis", V: "heuristic: " + curve + " MRCR curve at current startup fill; not a measured per-session score"},
			{K: "grade", V: grade},
			{K: "degradation_band", V: band},
			{K: "top_offenders", V: list},
			{K: "quick_win", V: quickWin},
			{K: "transcript_checks", V: product.Obj},
			{K: "coaching", V: coaching},
			{K: "subagent_cache", V: cmdmisc.SubagentBlock(x)},
			{K: "usage_recommendations", V: ledger.McRecsBlock(x.Sc)},
		}
		x.C.Print(qualitypkg.JsonDumpsIndent(result, true))
		// Written last, so that a hand-off above leaves no snapshot behind.
		cmdmisc.AvAutoSnapshot(x, comps, totals, window)
		return 0
	}

	x.C.Print("\nTOKEN OPTIMIZER: QUICK SCAN")
	x.C.Print(strings.Repeat("=", 40))
	x.C.Print("  Context window:      " + ledger.DbDetectComma(window) + " tokens (" + cmdmisc.AvFmtWindow(window) + ", " + source + ")")
	x.C.Print("  Startup overhead:    " + ledger.DbDetectComma(overhead) + " tokens (" + analytics.DbDetectFixed(overheadPct, 1) + "%)")
	x.C.Print("  Usable before degradation: ~" + ledger.DbDetectComma(usable) + " (50% fill = peak quality zone)")
	x.C.Print("  Messages before auto-compact: ~" + analytics.DbPlanItoa(messages) + " at typical message size")
	x.C.Print("  " + analytics.DbPlanListingMessage(product))
	x.C.Print("  " + analytics.DbPlanConnectorMessage(product))
	x.C.Print("\n  DEGRADATION RISK")
	x.C.Print("    Current startup fill:  " + analytics.DbDetectFixed(fill*100, 0) + "% (" + ledger.DbDetectComma(overhead) + ") -- " + band)
	x.C.Print("    Quality estimate:      " + grade + " (" + analytics.DbPlanItoa(quality) + "/100) (" + curve +
		" MRCR curve at this fill level; heuristic, not measured)")
	x.C.Print("    Next danger zone:      " + ledger.DbDetectComma(window/2) + " (50%, \"lost in the middle\" begins)")
	note := ""
	if compact.UserOverride {
		note = " (" + compact.Source + ")"
	}
	x.C.Print("    Auto-compact fires at: ~" + ledger.DbDetectComma(compact.Tokens) + note +
		" (context is rewritten to a summary; Token Optimizer restores what the summary drops)")
	if len(top) > 0 {
		x.C.Print("\n  TOP OFFENDERS")
		for i, o := range top {
			x.C.Print(fmt.Sprintf("    %d. %s: %s tokens", i+1, o.detail, ledger.DbDetectComma(o.tokens)))
		}
	}
	if win != nil {
		x.C.Print("\n  #1 QUICK WIN")
		x.C.Print("    " + win.action + " -> " + win.detail)
		x.C.Print("    " + win.extend)
	}
	if memLines > 200 {
		x.C.Print("\n  MEMORY.md: " + analytics.DbPlanItoa(memLines) + " lines (" + analytics.DbPlanItoa(memLines-200) + " over 200-line visible limit)")
		x.C.Print(keepwarm.McCmdText(x.C.Plan.Root, "    Run: python3 $MEASURE_PY memory-review  (structural breakdown + fix suggestions)"))
	}
	if coaching != nil {
		x.C.Print("\n  COACHING INSIGHT")
		x.C.Print("    " + avQuickCoaching)
	}
	lines, covered := recommendations(x)
	for _, line := range lines {
		x.C.Print("\n  " + line)
	}
	if !covered["subagent_cache"] {
		if line := subagentAdvice(x); line != "" {
			x.C.Print("\n  SUBAGENT CACHE: " + line)
		}
	}
	x.C.Print("\n  Full audit + fixes: /token-optimizer")
	x.C.Print(keepwarm.McCmdText(x.C.Plan.Root, "  Health check: python3 $MEASURE_PY doctor"))
	x.C.Print("")
	cmdmisc.AvAutoSnapshot(x, comps, totals, window)
	return 0
}

// avUnusedSkillsWin is transcript_product.quick_win; every exception is None.
func avUnusedSkillsWin(x *analytics.AvCtx, skills pyx.JsonObj, product analytics.DbPlanProductCheck) *avWin {
	trends, _ := analytics.DbCoachRecollectTrends(x.Db).(pyx.JsonObj)
	ts, _ := pyx.PtQGet(trends, "skills", nil).(pyx.JsonObj)
	never, _ := pyx.PtQGet(ts, "never_used", nil).([]any)
	names := map[string]bool{}
	list, _ := pyx.PtQGet(skills, "names", nil).([]any)
	for _, v := range list {
		if s, ok := v.(string); ok {
			names[s] = true
		}
	}
	unused := map[string]bool{}
	for _, v := range never {
		if s, ok := v.(string); ok && names[s] && !analytics.DbPlanIsOwnToolSkill(s) {
			unused[s] = true
		}
	}
	if len(unused) < 3 {
		return nil
	}
	return &avWin{action: "Review skills not invoked in the window", detail: analytics.DbPlanListingMessage(product),
		extend: "Savings require an observed listing change."}
}
