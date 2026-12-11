//go:build windows

package analytics

// db_coach_windows.go: the Coach tab's data (unit "coach", key "coach").
//
// Mirrors skills/token-optimizer/scripts/_measure/audit.py generate_coach_data(
// components=components, trends=trends) as generate_standalone_dashboard calls it
// (`except Exception: coach = None`), for the Claude runtime (detect_runtime() is always
// "claude") with focus=None and include_deterministic=None: the dashboard never asks for the
// deterministic_candidates scan or _coach_compact_advice_block, so neither is ported here.
//
// Also mirrored (skills/token-optimizer/scripts/):
//
//	_measure/transcript_product.py: coach_patterns, unused_savings (from_facade, listing_message,
//	  connector_message: db_plan_audits_windows.go)
//	_measure/subscription_audits.py: append_coach_findings (the coach fields of
//	  audit_claude_effort, audit_monorepo_claude_md, audit_output_style)  db_coach_costs_windows.go
//	_measure/sessions.py: _analyze_subagent_costs, _extract_costly_prompts db_coach_costs_windows.go
//	_measure/runtime.py: _usage_buckets, _billed_usage_parts, _price_usage_parts
//	  (per_request=True, ttl_split=False)                                db_coach_costs_windows.go
//	_measure/cache_policy.py: _recs_ensure_fresh, _recs_block            db_coach_costs_windows.go
//	_measure/trends.py: _get_compression_coverage                       db_coach_history_windows.go
//	_measure/dashboard.py: _hint (for "python3 measure.py setup-hook")
//
// The detectors are db_detect_*.go (dbDetectRecentSessions, dbDetectTriage,
// dbDetectWebsearchRouting); pricing is db_pricing_core.go.
//
// Not reproduced, on purpose: _coach_refresh_native (a native-compute pre-warm: the Go
// parsers are in-process) and the coach_costly_prompts.json store of _coach_costly_prompts
// (its key is a digest of the Python source files; the Go build computes
// _extract_costly_prompts directly, which is what the store returns, and neither reads nor
// writes the file).
//
// Exceptions: anything that would escape generate_coach_data (and make the key None) hands
// off with pyx.PtQFail("db_coach_..."); the try blocks of the Python are kept where the Go code
// can tell the exception apart (the subscription audits, the trends re-collect).

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "coach", Keys: []string{"coach"}, Deps: []string{"snapshot", "trends"}, Build: dbCoachBuild})
}

func dbCoachBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	defer dbcore.DbGuard(dbcore.DbCoachGuard)
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	sp, _ := res.(pyx.JsonObj)
	snap := dmObj(sp, "snapshot")
	comps := dmObj(snap, "components")
	totals := dmObj(snap, "totals")
	cwRaw := pyx.PtQGet(snap, "context_window", nil)
	if comps == nil || totals == nil {
		pyx.PtQFail("db_coach_snapshot_shape")
	}
	tres, err := c.Result("trends")
	if err != nil {
		return nil, err
	}
	tp, _ := tres.(pyx.JsonObj)
	trends, _ := pyx.JsonObjGet(tp, "trends")
	if trends == nil {
		trends = DbCoachRecollectTrends(c)
	}
	return pyx.JsonObj{{K: "coach", V: DbCoachGenerate(c, comps, totals, cwRaw, trends)}}, nil
}

// DbCoachRecollectTrends is generate_coach_data's `if trends is None: try: trends =
// _collect_trends_data(days=30) except Exception: pass`.
func DbCoachRecollectTrends(c *dbcore.DbCtx) (trends any) {
	defer dbcore.DbGuard(dbcore.DbTrendsGuard)
	if dbTrendsTry(func() { trends = DbTrendsCollectData(c, 30) }) != "" {
		trends = nil
	}
	return trends
}

// ---- value helpers (a type Python would trip over hands off) ------------------------------

// DbCoachDict is o.get(key, {}) used as a dict.
func DbCoachDict(o pyx.JsonObj, key string) pyx.JsonObj {
	v, has := pyx.JsonObjGet(o, key)
	if !has {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("db_coach_not_dict_" + key)
	}
	return d
}

// DbCoachNum is a value Python does arithmetic on, compares or formats as a number.
func DbCoachNum(v any, what string) pyx.Num {
	if _, isBool := v.(bool); isBool {
		pyx.PtQFail("db_coach_bool_" + what) // str(True) / f"{True:,}" differ from a number's
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		pyx.PtQFail("db_coach_not_number_" + what)
	}
	return n
}

// DbCoachGetNum is o.get(key, 0) as a number.
func DbCoachGetNum(o pyx.JsonObj, key string) pyx.Num {
	return DbCoachNum(pyx.PtQGet(o, key, int64(0)), key)
}

// DbCoachMust is o[key] (KeyError hands off).
func DbCoachMust(o pyx.JsonObj, key string) any {
	v, has := pyx.JsonObjGet(o, key)
	if !has {
		pyx.PtQFail("db_coach_key_error_" + key)
	}
	return v
}

// DbCoachList is v used as a list.
func DbCoachList(v any, what string) []any {
	l, ok := v.([]any)
	if !ok {
		pyx.PtQFail("db_coach_not_list_" + what)
	}
	return l
}

// DbCoachComma is f"{n:,}" (an int; a float's grouping is not reproduced).
func DbCoachComma(n pyx.Num) string {
	if n.IsF {
		pyx.PtQFail("db_coach_comma_of_float")
	}
	return ledger.DbDetectComma(n.I)
}

// DbCoachFixed is f"{n:.<prec>f}".
func DbCoachFixed(n pyx.Num, prec int) string { return DbDetectFixed(n.Float(), prec) }

// dbCoachPct is `a / b * 100 if b else 0`.
func dbCoachPct(a, b pyx.Num) pyx.Num {
	if !b.Truthy() {
		return pyx.I(0)
	}
	return pyx.MulN(pyx.DivN(a, b), pyx.I(100))
}

// DbCoachAvg is sum(values) / len(values) for a non-empty list.
func DbCoachAvg(values []pyx.Num) pyx.Num {
	return pyx.DivN(pyx.SumN(values...), pyx.I(int64(len(values))))
}

// dbCoachTitle is str.title(). Letters newer than CPython's tables hand off.
func dbCoachTitle(s string) string {
	if pyx.UnicodeRisky(s) {
		pyx.PtQFail("db_coach_title_newer_unicode")
	}
	return pyx.Title(s)
}

// dbCoachDominant is `max(usage, key=usage.get) if usage else "unknown"`.
func dbCoachDominant(v any) string {
	if !pyx.PtQTruthy(v) {
		return "unknown"
	}
	mu, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("db_coach_model_usage_not_dict")
	}
	best := ""
	var bn pyx.Num
	for i, kv := range mu {
		n := DbCoachNum(kv.V, "model_usage")
		if i == 0 || pyx.GT(n, bn) {
			best, bn = kv.K, n
		}
	}
	return best
}

// ---- generate_coach_data ---------------------------------------------------------------

// dbCoachState is the pattern lists and the score generate_coach_data builds up.
type dbCoachState struct {
	good, bad []pyx.JsonObj
	questions []string
	score     int64
}

func (s *dbCoachState) addBad(name, severity, detail, fix, savings string) {
	s.bad = append(s.bad, pyx.JsonObj{{K: "name", V: name}, {K: "severity", V: severity}, {K: "detail", V: detail}, {K: "fix", V: fix}, {K: "savings", V: savings}})
}

func (s *dbCoachState) addGood(name, detail string, earned bool) {
	p := pyx.JsonObj{{K: "name", V: name}, {K: "detail", V: detail}}
	if earned {
		p = append(p, pyx.JsonKV{K: "earned", V: true})
	}
	s.good = append(s.good, p)
}

var dbCoachCompactionNames = map[string]bool{
	"Unused Skill Overhead": true, "Some Unused Skills": true, "Unused Skills": true,
	"CLAUDE.md Could Be Leaner": true, "Oversized MEMORY.md": true,
}

func DbCoachGenerate(c *dbcore.DbCtx, comps, totals pyx.JsonObj, cwRaw, trends any) pyx.JsonObj {
	cw := DbCoachNum(cwRaw, "context_window")
	s := &dbCoachState{score: 75}
	hasTrends := pyx.PtQTruthy(trends)
	var t pyx.JsonObj
	if hasTrends {
		d, ok := trends.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_coach_trends_not_dict")
		}
		t = d
	}

	// Skills.
	skills := DbCoachDict(comps, "skills")
	skillCount := DbCoachGetNum(skills, "count")
	skillTokens := DbCoachGetNum(skills, "tokens")
	skillPct := dbCoachPct(skillTokens, cw)
	var never []any
	if hasTrends {
		never = DbCoachList(pyx.PtQGet(DbCoachDict(t, "skills"), "never_used", []any{}), "never_used")
	}
	active := map[string]bool{}
	for _, n := range DbCoachList(pyx.PtQGet(skills, "names", []any{}), "skill_names") {
		switch x := n.(type) {
		case string:
			active[x] = true
		case []any, pyx.JsonObj:
			pyx.PtQFail("db_coach_skill_name_unhashable")
		}
	}
	unusedSet := map[string]bool{}
	var unused []string
	for _, n := range never {
		name, ok := n.(string)
		if !ok {
			pyx.PtQFail("db_coach_never_used_not_str")
		}
		if active[name] && !DbPlanIsOwnToolSkill(name) && !unusedSet[name] {
			unusedSet[name] = true
			unused = append(unused, name)
		}
	}
	unusedCount := int64(len(unused))
	product := DbPlanProductFromFacade(c)
	unusedSavings := DbPlanListingMessage(product) // unused_savings(..., check) with a check
	s.addBad("Skill listing budget", "info", DbPlanListingMessage(product),
		"Review listing evidence before changing skills.", "Not priced")
	s.addBad("Unused connectors", "info", DbPlanConnectorMessage(product),
		"Review whether observed unused connectors are still needed.", "Estimated prefix tokens only")
	unusedRatio := pyx.I(0)
	if pyx.GT(skillCount, pyx.I(0)) {
		unusedRatio = pyx.DivN(pyx.I(unusedCount), skillCount)
	}
	switch {
	case unusedCount > 20 && pyx.GT(skillPct, pyx.I(2)) && pyx.GT(unusedRatio, pyx.Fl(0.8)):
		s.addBad("Unused Skill Overhead", "high",
			DbPlanItoa(unusedCount)+" of "+skillCount.Str()+" skills unused in 30 days ("+DbCoachComma(skillTokens)+
				" tokens, "+DbCoachFixed(skillPct, 1)+"% of context)",
			"Review unused skills; use transcript evidence before estimating archive savings.", unusedSavings)
		s.score -= 7
	case unusedCount > 15 && pyx.GT(unusedRatio, pyx.Fl(0.6)):
		s.addBad("Many Unused Skills", "low",
			DbPlanItoa(unusedCount)+" of "+skillCount.Str()+" skills unused in 30 days. Some may be seasonal.",
			"Review for skills you've truly abandoned vs. ones you use occasionally", unusedSavings)
		s.score -= 3
	case pyx.GT(skillCount, pyx.I(0)):
		s.addGood("Installed Skill Set", skillCount.Str()+" skills ("+DbCoachComma(skillTokens)+" tokens, "+
			DbCoachFixed(skillPct, 1)+"% of context)", false)
	}

	// CLAUDE.md chain.
	claudeTokens, claudeLines := pyx.I(0), pyx.I(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.K, "claude_md") {
			continue
		}
		d, ok := kv.V.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_coach_claude_md_not_dict")
		}
		if pyx.PtQTruthy(pyx.PtQGet(d, "exists", nil)) {
			claudeTokens = pyx.AddN(claudeTokens, DbCoachGetNum(d, "tokens"))
			claudeLines = pyx.AddN(claudeLines, DbCoachGetNum(d, "lines"))
		}
	}
	claudePct := dbCoachPct(claudeTokens, cw)
	perLine := pyx.DivN(claudeTokens, pyx.MaxN(claudeLines, pyx.I(1)))
	target := pyx.TruncInt(pyx.MulN(pyx.I(200), perLine).Float())
	recoverable := pyx.MaxN(pyx.I(0), pyx.SubN(claudeTokens, pyx.I(target)))
	savingsValue := "Preventive"
	if pyx.GT(claudeLines, pyx.I(200)) {
		savingsValue = "~" + DbCoachComma(recoverable) + " tokens per message"
	}
	switch {
	case pyx.GT(claudePct, pyx.I(3)):
		s.addBad("CLAUDE.md Could Be Leaner", "medium",
			"CLAUDE.md chain totals "+DbCoachComma(claudeTokens)+" tokens ("+DbCoachFixed(claudePct, 1)+"% of context)",
			"Split long always-loaded guidance into narrower project files and keep the root instruction file as a lean index.",
			savingsValue)
		s.score -= 5
	case pyx.GT(claudePct, pyx.I(2)):
		s.addBad("CLAUDE.md Growing", "low",
			"CLAUDE.md at "+DbCoachComma(claudeTokens)+" tokens ("+DbCoachFixed(claudePct, 1)+"% of context)",
			"Move verbose guidance into narrower project files or on-demand skills.", savingsValue)
		s.score -= 5
	case pyx.GT(claudeTokens, pyx.I(0)):
		s.addGood("Lean CLAUDE.md", DbCoachComma(claudeTokens)+" tokens ("+DbCoachFixed(claudePct, 1)+"% of context)", true)
		s.score += 5
	}

	// MEMORY.md.
	mem := DbCoachDict(comps, "memory_md")
	memLines := DbCoachGetNum(mem, "lines")
	switch {
	case pyx.GT(memLines, pyx.I(200)):
		s.addBad("Oversized MEMORY.md", "medium", memLines.Str()+" lines (200-line auto-load cutoff)",
			"Move detailed notes to topic files and keep injected memory guidance short.",
			"~"+DbCoachComma(pyx.MulN(pyx.SubN(memLines, pyx.I(200)), pyx.I(15)))+" tokens")
		s.score -= 10
	case pyx.GT(memLines, pyx.I(150)):
		s.addBad("MEMORY.md Approaching Limit", "low",
			memLines.Str()+" lines ("+pyx.SubN(pyx.I(200), memLines).Str()+" lines of headroom)",
			"Proactively move detailed notes to topic files", "Preventive")
		s.score -= 3
	}

	// MCP servers.
	mcp := DbCoachDict(comps, "mcp_tools")
	mcpServers := DbCoachGetNum(mcp, "server_count")
	mcpTokens := DbCoachGetNum(mcp, "tokens")
	mcpPct := dbCoachPct(mcpTokens, cw)
	switch {
	case pyx.GT(mcpServers, pyx.I(20)) && pyx.GT(mcpPct, pyx.I(3)):
		s.addBad("MCP Sprawl", "medium",
			mcpServers.Str()+" MCP servers ("+DbCoachComma(mcpTokens)+" tokens, "+DbCoachFixed(mcpPct, 1)+"% of context)",
			"Disable unused servers in settings.json", "~50-100 tokens per disabled server")
		s.score -= 5
	case pyx.GT(mcpServers, pyx.I(0)):
		s.addGood("MCP Servers", mcpServers.Str()+" servers ("+DbCoachComma(mcpTokens)+" tokens, "+
			DbCoachFixed(mcpPct, 1)+"% of context)", false)
	}

	// File exclusion rules.
	if !pyx.PtQTruthy(pyx.PtQGet(DbCoachDict(comps, "file_exclusion"), "has_rules", nil)) {
		s.addBad("Missing file exclusion rules", "medium", "No permissions.deny rules found",
			"Add Read() deny patterns to .claude/settings.json", "500-2,000 tokens (excludes files from context)")
		s.score -= 8
	}

	// Rules.
	rules := DbCoachDict(comps, "rules")
	rulesCount := DbCoachGetNum(rules, "count")
	alwaysLoaded := DbCoachGetNum(rules, "always_loaded")
	if pyx.GT(alwaysLoaded, pyx.I(5)) {
		alwaysTokens := DbCoachNum(pyx.PtQGet(rules, "always_loaded_tokens", pyx.PtQGet(rules, "tokens", int64(0))), "always_loaded_tokens")
		s.addBad("Unscoped Rules", "medium", alwaysLoaded.Str()+" of "+rulesCount.Str()+" rules lack paths: scoping",
			"Add paths: frontmatter to scope rules to specific directories",
			"~"+DbCoachComma(alwaysTokens)+" tokens recoverable by scoping always-loaded rules")
		s.score -= 8
	}

	// @imports.
	imports := DbCoachDict(comps, "imports")
	importsCount := DbCoachGetNum(imports, "count")
	importsTokens := DbCoachGetNum(imports, "tokens")
	if pyx.GT(importsCount, pyx.I(0)) && pyx.GT(importsTokens, pyx.I(500)) {
		n := DbCoachNum(DbCoachMust(imports, "count"), "imports_count")
		tok := DbCoachNum(DbCoachMust(imports, "tokens"), "imports_tokens")
		s.addBad("Import Avalanche", "medium", n.Str()+" @imports totaling "+DbCoachComma(tok)+" tokens",
			"Move large imports to skills or reference files", "~"+DbCoachComma(tok)+" tokens per message")
		s.score -= 10
	}

	// Hooks.
	hooks := DbCoachDict(comps, "hooks")
	if pyx.PtQTruthy(pyx.PtQGet(hooks, "configured", nil)) && dbCoachContains(pyx.PtQGet(hooks, "names", []any{}), "SessionEnd") {
		s.addGood("SessionEnd Hook Installed", "Usage tracking active", true)
		s.score += 5
	} else {
		s.addBad("No SessionEnd Hook", "low", "Automatic dashboard refresh and continuity checkpoints are not active",
			"Run: "+DbCoachMeasureCLI(c)+" setup-hook", "Enables trends data for better coaching")
		s.score -= 3
	}

	// Model mix.
	opusFired := false
	defaultModel := pyx.PtQGet(DbCoachDict(comps, "settings_local"), "defaultModel", nil)
	if hasTrends {
		mixV := pyx.PtQGet(t, "model_mix", pyx.JsonObj{})
		var mix pyx.JsonObj
		total := pyx.I(0)
		if pyx.PtQTruthy(mixV) {
			d, ok := mixV.(pyx.JsonObj)
			if !ok {
				pyx.PtQFail("db_coach_model_mix_not_dict")
			}
			mix = d
			vals := make([]pyx.Num, len(mix))
			for i, kv := range mix {
				vals[i] = DbCoachNum(kv.V, "model_mix")
			}
			total = pyx.SumN(vals...)
		}
		if pyx.GT(total, pyx.I(0)) {
			opusPct := pyx.MulN(pyx.DivN(DbCoachGetNum(mix, "opus"), total), pyx.I(100))
			haikuPct := pyx.MulN(pyx.DivN(DbCoachGetNum(mix, "haiku"), total), pyx.I(100))
			if pyx.GT(opusPct, pyx.I(85)) {
				fix := "Route data-gathering agents to Haiku, analysis to Sonnet"
				if pyx.PtQTruthy(defaultModel) && settings.SsPyLowerContains(dbPlanStr(defaultModel), "opus") {
					fix += ". Root cause: settings.json has \"model\": \"" + dbPlanStr(defaultModel) + "\" which may override routing"
				}
				s.addBad("Opus Addiction", "medium",
					DbCoachFixed(opusPct, 0)+"% Opus, "+DbCoachFixed(haikuPct, 0)+"% Haiku", fix,
					"50-75% cost reduction (same context, less spend)")
				s.score -= 5
				opusFired = true
			}
		}
	}

	// Verbose skill descriptions.
	quality := DbCoachDict(comps, "skill_frontmatter_quality")
	var truncated, verboseOnly []pyx.JsonObj
	for _, it := range DbCoachList(pyx.PtQGet(quality, "verbose_skills", []any{}), "verbose_skills") {
		sk, ok := it.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_coach_verbose_skill_not_dict")
		}
		if DbPlanIsOwnToolSkill(pyx.PtQGet(sk, "name", nil)) || !pyx.GT(DbCoachGetNum(sk, "description_chars"), pyx.I(200)) {
			continue
		}
		if pyx.PtQTruthy(pyx.PtQGet(sk, "truncated", nil)) {
			truncated = append(truncated, sk)
		} else {
			verboseOnly = append(verboseOnly, sk)
		}
	}
	if len(truncated) > 0 {
		wasted := make([]pyx.Num, len(truncated))
		for i, sk := range truncated {
			over := pyx.DivN(pyx.SubN(DbCoachGetNum(sk, "description_chars"), pyx.I(1536)), pyx.Fl(4.0))
			wasted[i] = pyx.I(pyx.TruncInt(over.Float()))
		}
		s.addBad("Truncated Skill Descriptions", "high",
			DbPlanItoa(int64(len(truncated)))+" skills exceed 1,536-char limit (silently truncated by Claude Code)",
			"Move overflow content to the SKILL.md body", "~"+DbCoachComma(pyx.SumN(wasted...))+" tokens wasted")
		s.score -= 8
	}
	if len(verboseOnly) >= 3 {
		s.addBad("Verbose Skill Descriptions", "low",
			DbPlanItoa(int64(len(verboseOnly)))+" skills have descriptions over 200 chars",
			"Tighten descriptions to under 80 characters for efficiency", "Minor per-skill, adds up with many skills")
		s.score -= 3
	}

	// Subscription-limit advisory audits.
	dbCoachAppendAuditFindings(c, comps, trends, s)

	// claude.ai cloud MCP servers.
	// v.lower() != "false": a non-ASCII value never lowers to it (the only non-ASCII letter
	// whose lowercase is ASCII is the Kelvin sign, "k"), so only an ASCII one is case-mapped.
	if v, _ := qualitypkg.ResolveFeatureEnv(c.Env, "ENABLE_CLAUDEAI_MCP_SERVERS"); (!pyx.PtQASCII(v) || strings.ToLower(v) != "false") && pyx.GT(mcpServers, pyx.I(3)) {
		s.questions = append(s.questions, "Cloud-synced MCP servers from claude.ai may be adding overhead. "+
			"Have you reviewed which servers are cloud-synced vs local?")
	}

	// WebSearch routing.
	if hasTrends {
		for _, f := range dbDetectWebsearchRouting(trends) {
			conf := DbCoachNum(pyx.PtQGet(f, "confidence", int64(0)), "confidence")
			if !pyx.GE(conf, pyx.Fl(0.5)) {
				continue
			}
			sev := "low"
			if pyx.GE(DbCoachNum(DbCoachMust(f, "confidence"), "confidence"), pyx.Fl(0.7)) {
				sev = "medium"
			}
			s.bad = append(s.bad, pyx.JsonObj{{K: "name", V: "Web Search Overhead"}, {K: "severity", V: sev},
				{K: "detail", V: DbCoachMust(f, "evidence")}, {K: "fix", V: DbCoachMust(f, "suggestion")},
				{K: "savings", V: "~" + DbCoachComma(DbCoachNum(DbCoachMust(f, "savings_tokens"), "savings_tokens")) + " tokens across sessions"}})
			s.score -= 5
		}
	}

	// Session-level detectors.
	dbCoachDetectorPatterns(c, comps, opusFired, s)

	// Historical trend analysis.
	history := pyx.JsonObj{}
	if hasTrends && pyx.PtQTruthy(pyx.PtQGet(t, "daily", nil)) {
		history = dbCoachHistory(c, t, s)
	}

	s.score = max(0, min(100, s.score))
	for _, p := range append(append([]pyx.JsonObj{}, s.bad...), s.good...) {
		for i := range p {
			switch p[i].K {
			case "name", "detail", "fix", "savings":
				if str, ok := p[i].V.(string); ok {
					p[i].V = ledger.ColStripANSI(str)
				}
			}
		}
	}
	for i, q := range s.questions {
		s.questions[i] = ledger.ColStripANSI(q)
	}

	// The result's snapshot.
	est := DbCoachNum(DbCoachMust(totals, "estimated_total"), "estimated_total")
	overheadPct := dbCoachPct(est, cw)
	ceiling := pyx.SubN(cw, pyx.I(33000))
	if w := qualitypkg.ResolveCompactWindow(c.Env, nil); w.UserOverride && 0 < w.Tokens && pyx.LT(pyx.I(w.Tokens), ceiling) {
		ceiling = pyx.I(w.Tokens)
	}
	usable := pyx.SubN(ceiling, est)
	scope := pyx.PtQGet(mem, "scope", "file")
	scopeStr, scopeIsStr := scope.(string)
	snapshot := pyx.JsonObj{
		{K: "total_overhead", V: DbCoachMust(totals, "estimated_total")},
		{K: "controllable", V: DbCoachMust(totals, "controllable_tokens")},
		{K: "fixed", V: DbCoachMust(totals, "fixed_tokens")},
		{K: "context_window", V: cwRaw},
		{K: "overhead_pct", V: pyx.RoundN(overheadPct, 1).Value()},
		{K: "usable_tokens", V: pyx.MaxN(pyx.I(0), usable).Value()},
		{K: "skill_count", V: skillCount.Value()},
		{K: "skill_tokens", V: skillTokens.Value()},
		{K: "claude_md_tokens", V: claudeTokens.Value()},
		{K: "instruction_label", V: "CLAUDE.md"},
		{K: "memory_md_lines", V: memLines.Value()},
		{K: "memory_md_scope", V: scope},
		{K: "memory_md_lines_measured", V: !(scopeIsStr && scopeStr == "all_threads")},
		{K: "mcp_server_count", V: mcpServers.Value()},
		{K: "mcp_tokens", V: mcpTokens.Value()},
		{K: "rules_count", V: rulesCount.Value()},
		{K: "rules_always_loaded", V: alwaysLoaded.Value()},
		{K: "imports_count", V: importsCount.Value()},
		{K: "imports_tokens", V: importsTokens.Value()},
	}

	compaction := pyx.GT(claudeTokens, pyx.I(5000))
	for _, p := range s.bad {
		if n, ok := pyx.PtQGet(p, "name", nil).(string); ok && dbCoachCompactionNames[n] {
			compaction = true
		}
	}

	// Subagent cost breakdown and costly prompts (recent sessions).
	costs := dbCoachCosts(c, s)

	// Usage recommendations (the record only; a stale one starts the detached refresh).
	recs := dbCoachUsageRecommendations(c)

	result := pyx.JsonObj{
		{K: "snapshot", V: snapshot},
		{K: "patterns_good", V: dbCoachAnyList(s.good)},
		{K: "patterns_bad", V: dbCoachAnyList(s.bad)},
		{K: "questions", V: dbCoachStrList(s.questions)},
		{K: "health_score", V: s.score},
		{K: "focus_area", V: nil},
		{K: "history", V: history},
	}
	if compaction {
		result = append(result, pyx.JsonKV{K: "compaction_guide", V: pyx.JsonObj{
			{K: "compact_after", V: []any{"Research/exploration phase", "Debugging session", "Failed approach",
				"Completing a milestone (commit/merge)"}},
			{K: "avoid_during", V: []any{"Mid-implementation", "Mid-debugging", "Multi-step operations"}},
		}})
	}
	if costs.subagent != nil {
		result = append(result, pyx.JsonKV{K: "subagent_costs", V: costs.subagent})
	}
	if len(costs.prompts) > 0 {
		result = append(result, pyx.JsonKV{K: "costly_prompts", V: dbCoachAnyList(costs.prompts[:min(5, len(costs.prompts))])})
	}
	if recs != nil {
		result = append(result, pyx.JsonKV{K: "usage_recommendations", V: recs})
	}
	return result
}

// dbCoachContains is `needle in v` for a list, str or dict value.
func dbCoachContains(v any, needle string) bool {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && s == needle {
				return true
			}
		}
		return false
	case string:
		return strings.Contains(x, needle)
	case pyx.JsonObj:
		_, has := pyx.JsonObjGet(x, needle)
		return has
	}
	pyx.PtQFail("db_coach_in_unsupported_type")
	return false
}

// DbCoachMeasureCLI is _measure_cli() (what _hint puts in place of "python3 measure.py").
func DbCoachMeasureCLI(c *dbcore.DbCtx) string {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_coach_plugin_root_unknown") // _measure_cli resolves measure.__file__
	}
	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	return settings.SsMeasureCLI(sc)
}

func dbCoachAnyList(l []pyx.JsonObj) []any {
	out := make([]any, len(l))
	for i, p := range l {
		out[i] = p
	}
	return out
}

func dbCoachStrList(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}
	return out
}

// ---- session-level detectors (audit.py:4250-4344) ----------------------------------------

func dbCoachDetectorPatterns(c *dbcore.DbCtx, comps pyx.JsonObj, opusFired bool, s *dbCoachState) {
	res := dbDetectRecentSessions(c, comps)
	for _, f := range res.Triaged {
		always := pyx.PtQTruthy(pyx.PtQGet(f, "always_show", nil))
		if !always && pyx.GT(res.TotalMessages, pyx.I(50)) {
			occ := DbCoachNum(pyx.PtQGet(f, "occurrence_count", int64(1)), "occurrence_count")
			if pyx.LT(pyx.MulN(pyx.DivN(occ, res.TotalMessages), pyx.I(100)), pyx.I(5)) {
				continue
			}
		}
		nameV := DbCoachMust(f, "name")
		name, nameIsStr := nameV.(string)
		overpowered := nameIsStr && name == "overpowered"
		if overpowered && opusFired {
			continue
		}
		detail := ledger.ColStripANSI(dbDetectStr(DbCoachMust(f, "evidence")))
		if overpowered && len(res.RecentFiles) > 0 {
			latest := ledger.ColParseSession(dbDetectColEnv(c), res.RecentFiles[0])
			if pyx.PtQTruthy(latest) {
				sim := dbcore.DbPricingSimulateSwitch(c, latest, "sonnet")
				if usd := DbCoachNum(DbCoachMust(sim, "savings_usd"), "savings_usd"); pyx.GT(usd, pyx.I(0)) {
					detail += ". If Sonnet: ~$" + DbCoachFixed(usd, 2) + " saved (" +
						DbCoachFixed(DbCoachNum(DbCoachMust(sim, "savings_pct"), "savings_pct"), 0) + "%)"
				}
			}
		}
		sev := "low"
		if pyx.GE(DbCoachNum(pyx.PtQGet(f, "confidence", int64(0)), "confidence"), pyx.Fl(0.7)) {
			sev = "medium"
		}
		savings := "Config fix"
		if !always {
			savings = "~" + DbCoachComma(DbCoachNum(pyx.PtQGet(f, "savings_tokens", int64(0)), "savings_tokens")) + " tokens"
		}
		if !nameIsStr {
			pyx.PtQFail("db_coach_finding_name_not_str") // .replace on a non-str
		}
		s.addBad(ledger.ColStripANSI(dbCoachTitle(strings.ReplaceAll(name, "_", " "))), sev, detail,
			ledger.ColStripANSI(dbDetectStr(DbCoachMust(f, "suggestion"))), savings)
		s.score -= 3
	}
}
