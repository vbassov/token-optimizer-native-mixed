//go:build windows

package main

// av_quick_windows.go: `tokopt quick [--json]` (audit.quick_scan,
// _auto_snapshot, transcript_product.quick_win).

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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

func runQuick(args []string) int { return avRun(args, avQuick) }

func avQuick(x *avCtx, args []string) int {
	comps := x.components()
	totals := settings.SsStructTotals(comps)
	window, source := qualitypkg.DetectContextWindow(x.c.Env)
	window = max(window, 1)

	overhead := avInt(totals, "estimated_total")
	overheadPct := float64(overhead) / float64(window) * 100
	usable := max(0, window/2-overhead)
	compact := qualitypkg.ResolveCompactWindow(x.c.Env, nil)
	messages := max(0, compact.Tokens-overhead) / 5000
	fill := float64(overhead) / float64(window)
	quality, curve := qualitypkg.PtEstimateQualityWithCurve(pyx.Fl(fill))
	band := qualitypkg.PtDegradationBand(pyx.Fl(fill))

	var offenders []avOffender
	skills := dbCoachDict(comps, "skills")
	if n := avInt(skills, "count"); n > 0 {
		offenders = append(offenders, avOffender{"skills", n, avInt(skills, "tokens"),
			dbPlanItoa(n) + " skill metadata entries"})
	}
	mcp := dbCoachDict(comps, "mcp_tools")
	if n := avInt(mcp, "count"); n > 0 {
		detail := dbPlanItoa(n) + " MCP servers"
		if eager := avInt(mcp, "eager_tool_count"); eager > 0 {
			detail += " (" + dbPlanItoa(eager) + " with eager-loaded tools)"
		}
		offenders = append(offenders, avOffender{"mcp", n, avInt(mcp, "tokens"), detail})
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
		d := dbCoachDict(comps, k)
		path := k
		if p, ok := pyx.PtQGet(d, "path", "").(string); ok && p != "" {
			path = p
		}
		f := avOffender{"claude_md", avInt(d, "lines"), avInt(d, "tokens"), strings.ReplaceAll(path, x.db.Home, "~")}
		files = append(files, f)
		if f.tokens > 0 {
			f.detail += " (" + dbPlanItoa(f.count) + " lines)"
			offenders = append(offenders, f)
		}
	}
	mem := dbCoachDict(comps, "memory_md")
	memLines := avInt(mem, "lines")
	if t := avInt(mem, "tokens"); t > 0 {
		offenders = append(offenders, avOffender{"memory_md", memLines, t, "MEMORY.md (" + dbPlanItoa(memLines) + " lines)"})
	}
	sort.SliceStable(offenders, func(i, j int) bool { return offenders[i].tokens > offenders[j].tokens })
	top := offenders[:min(3, len(offenders))]

	product := dbPlanProductFromFacade(x.db)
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
					action:  "Slim " + big.detail + " from " + dbPlanItoa(big.count) + " lines to under 200 (per Anthropic guidance)",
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
			{K: "transcript_checks", V: product.obj},
			{K: "coaching", V: coaching},
			{K: "subagent_cache", V: subagentBlock(x)},
			{K: "usage_recommendations", V: ledger.McRecsBlock(x.sc)},
		}
		x.c.Print(qualitypkg.JsonDumpsIndent(result, true))
		// Written last, so that a hand-off above leaves no snapshot behind.
		avAutoSnapshot(x, comps, totals, window)
		return 0
	}

	x.c.Print("\nTOKEN OPTIMIZER: QUICK SCAN")
	x.c.Print(strings.Repeat("=", 40))
	x.c.Print("  Context window:      " + ledger.DbDetectComma(window) + " tokens (" + avFmtWindow(window) + ", " + source + ")")
	x.c.Print("  Startup overhead:    " + ledger.DbDetectComma(overhead) + " tokens (" + dbDetectFixed(overheadPct, 1) + "%)")
	x.c.Print("  Usable before degradation: ~" + ledger.DbDetectComma(usable) + " (50% fill = peak quality zone)")
	x.c.Print("  Messages before auto-compact: ~" + dbPlanItoa(messages) + " at typical message size")
	x.c.Print("  " + dbPlanListingMessage(product))
	x.c.Print("  " + dbPlanConnectorMessage(product))
	x.c.Print("\n  DEGRADATION RISK")
	x.c.Print("    Current startup fill:  " + dbDetectFixed(fill*100, 0) + "% (" + ledger.DbDetectComma(overhead) + ") -- " + band)
	x.c.Print("    Quality estimate:      " + grade + " (" + dbPlanItoa(quality) + "/100) (" + curve +
		" MRCR curve at this fill level; heuristic, not measured)")
	x.c.Print("    Next danger zone:      " + ledger.DbDetectComma(window/2) + " (50%, \"lost in the middle\" begins)")
	note := ""
	if compact.UserOverride {
		note = " (" + compact.Source + ")"
	}
	x.c.Print("    Auto-compact fires at: ~" + ledger.DbDetectComma(compact.Tokens) + note +
		" (context is rewritten to a summary; Token Optimizer restores what the summary drops)")
	if len(top) > 0 {
		x.c.Print("\n  TOP OFFENDERS")
		for i, o := range top {
			x.c.Print(fmt.Sprintf("    %d. %s: %s tokens", i+1, o.detail, ledger.DbDetectComma(o.tokens)))
		}
	}
	if win != nil {
		x.c.Print("\n  #1 QUICK WIN")
		x.c.Print("    " + win.action + " -> " + win.detail)
		x.c.Print("    " + win.extend)
	}
	if memLines > 200 {
		x.c.Print("\n  MEMORY.md: " + dbPlanItoa(memLines) + " lines (" + dbPlanItoa(memLines-200) + " over 200-line visible limit)")
		x.c.Print(keepwarm.McCmdText(x.c.Plan.Root, "    Run: python3 $MEASURE_PY memory-review  (structural breakdown + fix suggestions)"))
	}
	if coaching != nil {
		x.c.Print("\n  COACHING INSIGHT")
		x.c.Print("    " + avQuickCoaching)
	}
	lines, covered := recommendations(x)
	for _, line := range lines {
		x.c.Print("\n  " + line)
	}
	if !covered["subagent_cache"] {
		if line := subagentAdvice(x); line != "" {
			x.c.Print("\n  SUBAGENT CACHE: " + line)
		}
	}
	x.c.Print("\n  Full audit + fixes: /token-optimizer")
	x.c.Print(keepwarm.McCmdText(x.c.Plan.Root, "  Health check: python3 $MEASURE_PY doctor"))
	x.c.Print("")
	avAutoSnapshot(x, comps, totals, window)
	return 0
}

// avFmtWindow is _fmt_context_window(size).
func avFmtWindow(size int64) string {
	if size >= 1_000_000 {
		prec := 1
		if size%1_000_000 == 0 {
			prec = 0
		}
		return dbDetectFixed(float64(size)/1_000_000, prec) + "M"
	}
	return dbPlanItoa(size/1000) + "K"
}

// avUnusedSkillsWin is transcript_product.quick_win; every exception is None.
func avUnusedSkillsWin(x *avCtx, skills pyx.JsonObj, product dbPlanProductCheck) *avWin {
	trends, _ := dbCoachRecollectTrends(x.db).(pyx.JsonObj)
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
		if s, ok := v.(string); ok && names[s] && !dbPlanIsOwnToolSkill(s) {
			unused[s] = true
		}
	}
	if len(unused) < 3 {
		return nil
	}
	return &avWin{action: "Review skills not invoked in the window", detail: dbPlanListingMessage(product),
		extend: "Savings require an observed listing change."}
}

// avAutoSnapshot is _auto_snapshot: kept for drift detection, never fails.
func avAutoSnapshot(x *avCtx, comps, totals pyx.JsonObj, window int64) {
	dir := filepath.Join(x.c.Snap, "auto-snapshots")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	now := time.Now()
	stamp := now.Format("2006-01-02T15:04:05")
	if us := now.Nanosecond() / 1000; us != 0 {
		stamp += fmt.Sprintf(".%06d", us)
	}
	get := func(comp, key string, def any) any {
		d, _ := pyx.PtQGet(comps, comp, nil).(pyx.JsonObj)
		return pyx.PtQGet(d, key, def)
	}
	var claudeMD int64
	for _, kv := range comps {
		if d, _ := kv.V.(pyx.JsonObj); strings.HasPrefix(kv.K, "claude_md") && pyx.PtQTruthy(pyx.PtQGet(d, "exists", nil)) {
			claudeMD += avInt(d, "tokens")
		}
	}
	snap := pyx.JsonObj{
		{K: "timestamp", V: stamp},
		{K: "context_window", V: window},
		{K: "total_overhead", V: pyx.PtQGet(totals, "estimated_total", nil)},
		{K: "controllable_tokens", V: pyx.PtQGet(totals, "controllable_tokens", nil)},
		{K: "fixed_tokens", V: pyx.PtQGet(totals, "fixed_tokens", nil)},
		{K: "skill_count", V: get("skills", "count", int64(0))},
		{K: "skill_tokens", V: get("skills", "tokens", int64(0))},
		{K: "mcp_server_count", V: get("mcp_tools", "count", int64(0))},
		{K: "mcp_tokens", V: get("mcp_tools", "tokens", int64(0))},
		{K: "claude_md_tokens", V: claudeMD},
		{K: "memory_md_tokens", V: get("memory_md", "tokens", int64(0))},
		{K: "memory_md_lines", V: get("memory_md", "lines", int64(0))},
		{K: "memory_md_scope", V: get("memory_md", "scope", "file")},
		{K: "memory_md_truncated", V: pyx.PtQTruthy(get("memory_md", "truncated", nil))},
	}
	old := ssMiscGlob(dir, "snap_", ".json")
	sort.Slice(old, func(i, j int) bool { return strings.ToLower(old[i]) < strings.ToLower(old[j]) })
	if len(old) >= 30 {
		for _, p := range old[:len(old)-29] {
			if os.Remove(p) != nil {
				return
			}
		}
	}
	body := strings.ReplaceAll(qualitypkg.JsonDumpsIndent(snap, true), "\n", settings.SsStructFdopenNL)
	_ = os.WriteFile(filepath.Join(dir, "snap_"+now.Format("20060102_150405")+".json"), []byte(body), 0o600)
}
