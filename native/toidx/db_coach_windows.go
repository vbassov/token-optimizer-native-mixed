//go:build windows

package main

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
// off with ptQFail("db_coach_..."); the try blocks of the Python are kept where the Go code
// can tell the exception apart (the subscription audits, the trends re-collect).

import (
	"strings"
)

func init() {
	dbRegister(dbUnit{ID: "coach", Keys: []string{"coach"}, Deps: []string{"snapshot", "trends"}, Build: dbCoachBuild})
}

func dbCoachBuild(c *dbCtx) (pyObj, error) {
	defer dbCoachGuard()
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	sp, _ := res.(pyObj)
	snap := dmObj(sp, "snapshot")
	comps := dmObj(snap, "components")
	totals := dmObj(snap, "totals")
	cwRaw := ptQGet(snap, "context_window", nil)
	if comps == nil || totals == nil {
		ptQFail("db_coach_snapshot_shape")
	}
	tres, err := c.Result("trends")
	if err != nil {
		return nil, err
	}
	tp, _ := tres.(pyObj)
	trends, _ := pyObjGet(tp, "trends")
	if trends == nil {
		trends = dbCoachRecollectTrends(c)
	}
	return pyObj{{"coach", dbCoachGenerate(c, comps, totals, cwRaw, trends)}}, nil
}

// dbCoachGuard turns a hand-off of the reused collect / compute code into ptQFail.
func dbCoachGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_coach_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_coach_db_error")
	case fallbackErr:
		ptQFail("db_coach_" + colReasonSlug(r.reason))
	case ssMiscAbort:
		ptQFail("db_coach_uncaught_exception") // e.g. _extract_agent_type's UnicodeDecodeError
	case dbPlanRaise, ssStructRaise:
		ptQFail("db_coach_uncaught_exception")
	default:
		panic(r)
	}
}

// dbCoachRecollectTrends is generate_coach_data's `if trends is None: try: trends =
// _collect_trends_data(days=30) except Exception: pass`.
func dbCoachRecollectTrends(c *dbCtx) (trends any) {
	defer dbTrendsGuard()
	if dbTrendsTry(func() { trends = dbTrendsCollectData(c, 30) }) != "" {
		trends = nil
	}
	return trends
}

// ---- value helpers (a type Python would trip over hands off) ------------------------------

// dbCoachDict is o.get(key, {}) used as a dict.
func dbCoachDict(o pyObj, key string) pyObj {
	v, has := pyObjGet(o, key)
	if !has {
		return pyObj{}
	}
	d, ok := v.(pyObj)
	if !ok {
		ptQFail("db_coach_not_dict_" + key)
	}
	return d
}

// dbCoachNum is a value Python does arithmetic on, compares or formats as a number.
func dbCoachNum(v any, what string) pyNum {
	if _, isBool := v.(bool); isBool {
		ptQFail("db_coach_bool_" + what) // str(True) / f"{True:,}" differ from a number's
	}
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_coach_not_number_" + what)
	}
	return n
}

// dbCoachGetNum is o.get(key, 0) as a number.
func dbCoachGetNum(o pyObj, key string) pyNum { return dbCoachNum(ptQGet(o, key, int64(0)), key) }

// dbCoachMust is o[key] (KeyError hands off).
func dbCoachMust(o pyObj, key string) any {
	v, has := pyObjGet(o, key)
	if !has {
		ptQFail("db_coach_key_error_" + key)
	}
	return v
}

// dbCoachList is v used as a list.
func dbCoachList(v any, what string) []any {
	l, ok := v.([]any)
	if !ok {
		ptQFail("db_coach_not_list_" + what)
	}
	return l
}

// dbCoachComma is f"{n:,}" (an int; a float's grouping is not reproduced).
func dbCoachComma(n pyNum) string {
	if n.isF {
		ptQFail("db_coach_comma_of_float")
	}
	return dbDetectComma(n.i)
}

// dbCoachFixed is f"{n:.<prec>f}".
func dbCoachFixed(n pyNum, prec int) string { return dbDetectFixed(n.float(), prec) }

// dbCoachPct is `a / b * 100 if b else 0`.
func dbCoachPct(a, b pyNum) pyNum {
	if !b.truthy() {
		return pyI(0)
	}
	return pyMulN(pyDivN(a, b), pyI(100))
}

// dbCoachAvg is sum(values) / len(values) for a non-empty list.
func dbCoachAvg(values []pyNum) pyNum { return pyDivN(pySumN(values...), pyI(int64(len(values)))) }

// dbCoachTitle is str.title() for an ASCII string.
func dbCoachTitle(s string) string {
	if !ptQASCII(s) {
		ptQFail("db_coach_title_non_ascii")
	}
	b := []byte(s)
	prev := false
	for i, ch := range b {
		upper, lower := ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z'
		if !upper && !lower {
			prev = false
			continue
		}
		switch {
		case prev && upper:
			b[i] = ch + 32
		case !prev && lower:
			b[i] = ch - 32
		}
		prev = true
	}
	return string(b)
}

// dbCoachDominant is `max(usage, key=usage.get) if usage else "unknown"`.
func dbCoachDominant(v any) string {
	if !ptQTruthy(v) {
		return "unknown"
	}
	mu, ok := v.(pyObj)
	if !ok {
		ptQFail("db_coach_model_usage_not_dict")
	}
	best := ""
	var bn pyNum
	for i, kv := range mu {
		n := dbCoachNum(kv.v, "model_usage")
		if i == 0 || pyGT(n, bn) {
			best, bn = kv.k, n
		}
	}
	return best
}

// ---- generate_coach_data ---------------------------------------------------------------

// dbCoachState is the pattern lists and the score generate_coach_data builds up.
type dbCoachState struct {
	good, bad []pyObj
	questions []string
	score     int64
}

func (s *dbCoachState) addBad(name, severity, detail, fix, savings string) {
	s.bad = append(s.bad, pyObj{{"name", name}, {"severity", severity}, {"detail", detail}, {"fix", fix}, {"savings", savings}})
}

func (s *dbCoachState) addGood(name, detail string, earned bool) {
	p := pyObj{{"name", name}, {"detail", detail}}
	if earned {
		p = append(p, pyKV{"earned", true})
	}
	s.good = append(s.good, p)
}

var dbCoachCompactionNames = map[string]bool{
	"Unused Skill Overhead": true, "Some Unused Skills": true, "Unused Skills": true,
	"CLAUDE.md Could Be Leaner": true, "Oversized MEMORY.md": true,
}

func dbCoachGenerate(c *dbCtx, comps, totals pyObj, cwRaw, trends any) pyObj {
	cw := dbCoachNum(cwRaw, "context_window")
	s := &dbCoachState{score: 75}
	hasTrends := ptQTruthy(trends)
	var t pyObj
	if hasTrends {
		d, ok := trends.(pyObj)
		if !ok {
			ptQFail("db_coach_trends_not_dict")
		}
		t = d
	}

	// Skills.
	skills := dbCoachDict(comps, "skills")
	skillCount := dbCoachGetNum(skills, "count")
	skillTokens := dbCoachGetNum(skills, "tokens")
	skillPct := dbCoachPct(skillTokens, cw)
	var never []any
	if hasTrends {
		never = dbCoachList(ptQGet(dbCoachDict(t, "skills"), "never_used", []any{}), "never_used")
	}
	active := map[string]bool{}
	for _, n := range dbCoachList(ptQGet(skills, "names", []any{}), "skill_names") {
		switch x := n.(type) {
		case string:
			active[x] = true
		case []any, pyObj:
			ptQFail("db_coach_skill_name_unhashable")
		}
	}
	unusedSet := map[string]bool{}
	var unused []string
	for _, n := range never {
		name, ok := n.(string)
		if !ok {
			ptQFail("db_coach_never_used_not_str")
		}
		if active[name] && !dbPlanIsOwnToolSkill(name) && !unusedSet[name] {
			unusedSet[name] = true
			unused = append(unused, name)
		}
	}
	unusedCount := int64(len(unused))
	product := dbPlanProductFromFacade(c)
	unusedSavings := dbPlanListingMessage(product) // unused_savings(..., check) with a check
	s.addBad("Skill listing budget", "info", dbPlanListingMessage(product),
		"Review listing evidence before changing skills.", "Not priced")
	s.addBad("Unused connectors", "info", dbPlanConnectorMessage(product),
		"Review whether observed unused connectors are still needed.", "Estimated prefix tokens only")
	unusedRatio := pyI(0)
	if pyGT(skillCount, pyI(0)) {
		unusedRatio = pyDivN(pyI(unusedCount), skillCount)
	}
	switch {
	case unusedCount > 20 && pyGT(skillPct, pyI(2)) && pyGT(unusedRatio, pyFl(0.8)):
		s.addBad("Unused Skill Overhead", "high",
			dbPlanItoa(unusedCount)+" of "+skillCount.str()+" skills unused in 30 days ("+dbCoachComma(skillTokens)+
				" tokens, "+dbCoachFixed(skillPct, 1)+"% of context)",
			"Review unused skills; use transcript evidence before estimating archive savings.", unusedSavings)
		s.score -= 7
	case unusedCount > 15 && pyGT(unusedRatio, pyFl(0.6)):
		s.addBad("Many Unused Skills", "low",
			dbPlanItoa(unusedCount)+" of "+skillCount.str()+" skills unused in 30 days. Some may be seasonal.",
			"Review for skills you've truly abandoned vs. ones you use occasionally", unusedSavings)
		s.score -= 3
	case pyGT(skillCount, pyI(0)):
		s.addGood("Installed Skill Set", skillCount.str()+" skills ("+dbCoachComma(skillTokens)+" tokens, "+
			dbCoachFixed(skillPct, 1)+"% of context)", false)
	}

	// CLAUDE.md chain.
	claudeTokens, claudeLines := pyI(0), pyI(0)
	for _, kv := range comps {
		if !strings.HasPrefix(kv.k, "claude_md") {
			continue
		}
		d, ok := kv.v.(pyObj)
		if !ok {
			ptQFail("db_coach_claude_md_not_dict")
		}
		if ptQTruthy(ptQGet(d, "exists", nil)) {
			claudeTokens = pyAddN(claudeTokens, dbCoachGetNum(d, "tokens"))
			claudeLines = pyAddN(claudeLines, dbCoachGetNum(d, "lines"))
		}
	}
	claudePct := dbCoachPct(claudeTokens, cw)
	perLine := pyDivN(claudeTokens, pyMaxN(claudeLines, pyI(1)))
	target := pyTruncInt(pyMulN(pyI(200), perLine).float())
	recoverable := pyMaxN(pyI(0), pySubN(claudeTokens, pyI(target)))
	savingsValue := "Preventive"
	if pyGT(claudeLines, pyI(200)) {
		savingsValue = "~" + dbCoachComma(recoverable) + " tokens per message"
	}
	switch {
	case pyGT(claudePct, pyI(3)):
		s.addBad("CLAUDE.md Could Be Leaner", "medium",
			"CLAUDE.md chain totals "+dbCoachComma(claudeTokens)+" tokens ("+dbCoachFixed(claudePct, 1)+"% of context)",
			"Split long always-loaded guidance into narrower project files and keep the root instruction file as a lean index.",
			savingsValue)
		s.score -= 5
	case pyGT(claudePct, pyI(2)):
		s.addBad("CLAUDE.md Growing", "low",
			"CLAUDE.md at "+dbCoachComma(claudeTokens)+" tokens ("+dbCoachFixed(claudePct, 1)+"% of context)",
			"Move verbose guidance into narrower project files or on-demand skills.", savingsValue)
		s.score -= 5
	case pyGT(claudeTokens, pyI(0)):
		s.addGood("Lean CLAUDE.md", dbCoachComma(claudeTokens)+" tokens ("+dbCoachFixed(claudePct, 1)+"% of context)", true)
		s.score += 5
	}

	// MEMORY.md.
	mem := dbCoachDict(comps, "memory_md")
	memLines := dbCoachGetNum(mem, "lines")
	switch {
	case pyGT(memLines, pyI(200)):
		s.addBad("Oversized MEMORY.md", "medium", memLines.str()+" lines (200-line auto-load cutoff)",
			"Move detailed notes to topic files and keep injected memory guidance short.",
			"~"+dbCoachComma(pyMulN(pySubN(memLines, pyI(200)), pyI(15)))+" tokens")
		s.score -= 10
	case pyGT(memLines, pyI(150)):
		s.addBad("MEMORY.md Approaching Limit", "low",
			memLines.str()+" lines ("+pySubN(pyI(200), memLines).str()+" lines of headroom)",
			"Proactively move detailed notes to topic files", "Preventive")
		s.score -= 3
	}

	// MCP servers.
	mcp := dbCoachDict(comps, "mcp_tools")
	mcpServers := dbCoachGetNum(mcp, "server_count")
	mcpTokens := dbCoachGetNum(mcp, "tokens")
	mcpPct := dbCoachPct(mcpTokens, cw)
	switch {
	case pyGT(mcpServers, pyI(20)) && pyGT(mcpPct, pyI(3)):
		s.addBad("MCP Sprawl", "medium",
			mcpServers.str()+" MCP servers ("+dbCoachComma(mcpTokens)+" tokens, "+dbCoachFixed(mcpPct, 1)+"% of context)",
			"Disable unused servers in settings.json", "~50-100 tokens per disabled server")
		s.score -= 5
	case pyGT(mcpServers, pyI(0)):
		s.addGood("MCP Servers", mcpServers.str()+" servers ("+dbCoachComma(mcpTokens)+" tokens, "+
			dbCoachFixed(mcpPct, 1)+"% of context)", false)
	}

	// File exclusion rules.
	if !ptQTruthy(ptQGet(dbCoachDict(comps, "file_exclusion"), "has_rules", nil)) {
		s.addBad("Missing file exclusion rules", "medium", "No permissions.deny rules found",
			"Add Read() deny patterns to .claude/settings.json", "500-2,000 tokens (excludes files from context)")
		s.score -= 8
	}

	// Rules.
	rules := dbCoachDict(comps, "rules")
	rulesCount := dbCoachGetNum(rules, "count")
	alwaysLoaded := dbCoachGetNum(rules, "always_loaded")
	if pyGT(alwaysLoaded, pyI(5)) {
		alwaysTokens := dbCoachNum(ptQGet(rules, "always_loaded_tokens", ptQGet(rules, "tokens", int64(0))), "always_loaded_tokens")
		s.addBad("Unscoped Rules", "medium", alwaysLoaded.str()+" of "+rulesCount.str()+" rules lack paths: scoping",
			"Add paths: frontmatter to scope rules to specific directories",
			"~"+dbCoachComma(alwaysTokens)+" tokens recoverable by scoping always-loaded rules")
		s.score -= 8
	}

	// @imports.
	imports := dbCoachDict(comps, "imports")
	importsCount := dbCoachGetNum(imports, "count")
	importsTokens := dbCoachGetNum(imports, "tokens")
	if pyGT(importsCount, pyI(0)) && pyGT(importsTokens, pyI(500)) {
		n := dbCoachNum(dbCoachMust(imports, "count"), "imports_count")
		tok := dbCoachNum(dbCoachMust(imports, "tokens"), "imports_tokens")
		s.addBad("Import Avalanche", "medium", n.str()+" @imports totaling "+dbCoachComma(tok)+" tokens",
			"Move large imports to skills or reference files", "~"+dbCoachComma(tok)+" tokens per message")
		s.score -= 10
	}

	// Hooks.
	hooks := dbCoachDict(comps, "hooks")
	if ptQTruthy(ptQGet(hooks, "configured", nil)) && dbCoachContains(ptQGet(hooks, "names", []any{}), "SessionEnd") {
		s.addGood("SessionEnd Hook Installed", "Usage tracking active", true)
		s.score += 5
	} else {
		s.addBad("No SessionEnd Hook", "low", "Automatic dashboard refresh and continuity checkpoints are not active",
			"Run: "+dbCoachMeasureCLI(c)+" setup-hook", "Enables trends data for better coaching")
		s.score -= 3
	}

	// Model mix.
	opusFired := false
	defaultModel := ptQGet(dbCoachDict(comps, "settings_local"), "defaultModel", nil)
	if hasTrends {
		mixV := ptQGet(t, "model_mix", pyObj{})
		var mix pyObj
		total := pyI(0)
		if ptQTruthy(mixV) {
			d, ok := mixV.(pyObj)
			if !ok {
				ptQFail("db_coach_model_mix_not_dict")
			}
			mix = d
			vals := make([]pyNum, len(mix))
			for i, kv := range mix {
				vals[i] = dbCoachNum(kv.v, "model_mix")
			}
			total = pySumN(vals...)
		}
		if pyGT(total, pyI(0)) {
			opusPct := pyMulN(pyDivN(dbCoachGetNum(mix, "opus"), total), pyI(100))
			haikuPct := pyMulN(pyDivN(dbCoachGetNum(mix, "haiku"), total), pyI(100))
			if pyGT(opusPct, pyI(85)) {
				fix := "Route data-gathering agents to Haiku, analysis to Sonnet"
				if ptQTruthy(defaultModel) && ssPyLowerContains(dbPlanStr(defaultModel), "opus") {
					fix += ". Root cause: settings.json has \"model\": \"" + dbPlanStr(defaultModel) + "\" which may override routing"
				}
				s.addBad("Opus Addiction", "medium",
					dbCoachFixed(opusPct, 0)+"% Opus, "+dbCoachFixed(haikuPct, 0)+"% Haiku", fix,
					"50-75% cost reduction (same context, less spend)")
				s.score -= 5
				opusFired = true
			}
		}
	}

	// Verbose skill descriptions.
	quality := dbCoachDict(comps, "skill_frontmatter_quality")
	var truncated, verboseOnly []pyObj
	for _, it := range dbCoachList(ptQGet(quality, "verbose_skills", []any{}), "verbose_skills") {
		sk, ok := it.(pyObj)
		if !ok {
			ptQFail("db_coach_verbose_skill_not_dict")
		}
		if dbPlanIsOwnToolSkill(ptQGet(sk, "name", nil)) || !pyGT(dbCoachGetNum(sk, "description_chars"), pyI(200)) {
			continue
		}
		if ptQTruthy(ptQGet(sk, "truncated", nil)) {
			truncated = append(truncated, sk)
		} else {
			verboseOnly = append(verboseOnly, sk)
		}
	}
	if len(truncated) > 0 {
		wasted := make([]pyNum, len(truncated))
		for i, sk := range truncated {
			over := pyDivN(pySubN(dbCoachGetNum(sk, "description_chars"), pyI(1536)), pyFl(4.0))
			wasted[i] = pyI(pyTruncInt(over.float()))
		}
		s.addBad("Truncated Skill Descriptions", "high",
			dbPlanItoa(int64(len(truncated)))+" skills exceed 1,536-char limit (silently truncated by Claude Code)",
			"Move overflow content to the SKILL.md body", "~"+dbCoachComma(pySumN(wasted...))+" tokens wasted")
		s.score -= 8
	}
	if len(verboseOnly) >= 3 {
		s.addBad("Verbose Skill Descriptions", "low",
			dbPlanItoa(int64(len(verboseOnly)))+" skills have descriptions over 200 chars",
			"Tighten descriptions to under 80 characters for efficiency", "Minor per-skill, adds up with many skills")
		s.score -= 3
	}

	// Subscription-limit advisory audits.
	dbCoachAppendAuditFindings(c, comps, trends, s)

	// claude.ai cloud MCP servers.
	// v.lower() != "false": a non-ASCII value never lowers to it (the only non-ASCII letter
	// whose lowercase is ASCII is the Kelvin sign, "k"), so only an ASCII one is case-mapped.
	if v, _ := c.Env.resolveFeatureEnv("ENABLE_CLAUDEAI_MCP_SERVERS"); (!ptQASCII(v) || strings.ToLower(v) != "false") && pyGT(mcpServers, pyI(3)) {
		s.questions = append(s.questions, "Cloud-synced MCP servers from claude.ai may be adding overhead. "+
			"Have you reviewed which servers are cloud-synced vs local?")
	}

	// WebSearch routing.
	if hasTrends {
		for _, f := range dbDetectWebsearchRouting(trends) {
			conf := dbCoachNum(ptQGet(f, "confidence", int64(0)), "confidence")
			if !pyGE(conf, pyFl(0.5)) {
				continue
			}
			sev := "low"
			if pyGE(dbCoachNum(dbCoachMust(f, "confidence"), "confidence"), pyFl(0.7)) {
				sev = "medium"
			}
			s.bad = append(s.bad, pyObj{{"name", "Web Search Overhead"}, {"severity", sev},
				{"detail", dbCoachMust(f, "evidence")}, {"fix", dbCoachMust(f, "suggestion")},
				{"savings", "~" + dbCoachComma(dbCoachNum(dbCoachMust(f, "savings_tokens"), "savings_tokens")) + " tokens across sessions"}})
			s.score -= 5
		}
	}

	// Session-level detectors.
	dbCoachDetectorPatterns(c, comps, opusFired, s)

	// Historical trend analysis.
	history := pyObj{}
	if hasTrends && ptQTruthy(ptQGet(t, "daily", nil)) {
		history = dbCoachHistory(c, t, s)
	}

	s.score = max(0, min(100, s.score))
	for _, p := range append(append([]pyObj{}, s.bad...), s.good...) {
		for i := range p {
			switch p[i].k {
			case "name", "detail", "fix", "savings":
				if str, ok := p[i].v.(string); ok {
					p[i].v = colStripANSI(str)
				}
			}
		}
	}
	for i, q := range s.questions {
		s.questions[i] = colStripANSI(q)
	}

	// The result's snapshot.
	est := dbCoachNum(dbCoachMust(totals, "estimated_total"), "estimated_total")
	overheadPct := dbCoachPct(est, cw)
	ceiling := pySubN(cw, pyI(33000))
	if w := c.Env.resolveCompactWindow(nil); w.userOverride && 0 < w.tokens && pyLT(pyI(w.tokens), ceiling) {
		ceiling = pyI(w.tokens)
	}
	usable := pySubN(ceiling, est)
	scope := ptQGet(mem, "scope", "file")
	scopeStr, scopeIsStr := scope.(string)
	snapshot := pyObj{
		{"total_overhead", dbCoachMust(totals, "estimated_total")},
		{"controllable", dbCoachMust(totals, "controllable_tokens")},
		{"fixed", dbCoachMust(totals, "fixed_tokens")},
		{"context_window", cwRaw},
		{"overhead_pct", pyRoundN(overheadPct, 1).value()},
		{"usable_tokens", pyMaxN(pyI(0), usable).value()},
		{"skill_count", skillCount.value()},
		{"skill_tokens", skillTokens.value()},
		{"claude_md_tokens", claudeTokens.value()},
		{"instruction_label", "CLAUDE.md"},
		{"memory_md_lines", memLines.value()},
		{"memory_md_scope", scope},
		{"memory_md_lines_measured", !(scopeIsStr && scopeStr == "all_threads")},
		{"mcp_server_count", mcpServers.value()},
		{"mcp_tokens", mcpTokens.value()},
		{"rules_count", rulesCount.value()},
		{"rules_always_loaded", alwaysLoaded.value()},
		{"imports_count", importsCount.value()},
		{"imports_tokens", importsTokens.value()},
	}

	compaction := pyGT(claudeTokens, pyI(5000))
	for _, p := range s.bad {
		if n, ok := ptQGet(p, "name", nil).(string); ok && dbCoachCompactionNames[n] {
			compaction = true
		}
	}

	// Subagent cost breakdown and costly prompts (recent sessions).
	costs := dbCoachCosts(c, s)

	// Usage recommendations (the record only; a stale one starts the detached refresh).
	recs := dbCoachUsageRecommendations(c)

	result := pyObj{
		{"snapshot", snapshot},
		{"patterns_good", dbCoachAnyList(s.good)},
		{"patterns_bad", dbCoachAnyList(s.bad)},
		{"questions", dbCoachStrList(s.questions)},
		{"health_score", s.score},
		{"focus_area", nil},
		{"history", history},
	}
	if compaction {
		result = append(result, pyKV{"compaction_guide", pyObj{
			{"compact_after", []any{"Research/exploration phase", "Debugging session", "Failed approach",
				"Completing a milestone (commit/merge)"}},
			{"avoid_during", []any{"Mid-implementation", "Mid-debugging", "Multi-step operations"}},
		}})
	}
	if costs.subagent != nil {
		result = append(result, pyKV{"subagent_costs", costs.subagent})
	}
	if len(costs.prompts) > 0 {
		result = append(result, pyKV{"costly_prompts", dbCoachAnyList(costs.prompts[:min(5, len(costs.prompts))])})
	}
	if recs != nil {
		result = append(result, pyKV{"usage_recommendations", recs})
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
	case pyObj:
		_, has := pyObjGet(x, needle)
		return has
	}
	ptQFail("db_coach_in_unsupported_type")
	return false
}

// dbCoachMeasureCLI is _measure_cli() (what _hint puts in place of "python3 measure.py").
func dbCoachMeasureCLI(c *dbCtx) string {
	if c.PluginRoot == "" {
		ptQFail("db_coach_plugin_root_unknown") // _measure_cli resolves measure.__file__
	}
	sc := &ssCtx{in: map[string]any{}, now: c.Now(), plan: hookPlan{root: c.PluginRoot},
		home: c.ClaudeDir, snap: c.SnapshotDir, env: c.Env}
	return ssMeasureCLI(sc)
}

func dbCoachAnyList(l []pyObj) []any {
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

func dbCoachDetectorPatterns(c *dbCtx, comps pyObj, opusFired bool, s *dbCoachState) {
	res := dbDetectRecentSessions(c, comps)
	for _, f := range res.Triaged {
		always := ptQTruthy(ptQGet(f, "always_show", nil))
		if !always && pyGT(res.TotalMessages, pyI(50)) {
			occ := dbCoachNum(ptQGet(f, "occurrence_count", int64(1)), "occurrence_count")
			if pyLT(pyMulN(pyDivN(occ, res.TotalMessages), pyI(100)), pyI(5)) {
				continue
			}
		}
		nameV := dbCoachMust(f, "name")
		name, nameIsStr := nameV.(string)
		overpowered := nameIsStr && name == "overpowered"
		if overpowered && opusFired {
			continue
		}
		detail := colStripANSI(dbDetectStr(dbCoachMust(f, "evidence")))
		if overpowered && len(res.RecentFiles) > 0 {
			latest := colParseSession(dbDetectColEnv(c), res.RecentFiles[0])
			if ptQTruthy(latest) {
				sim := dbPricingSimulateSwitch(c, latest, "sonnet")
				if usd := dbCoachNum(dbCoachMust(sim, "savings_usd"), "savings_usd"); pyGT(usd, pyI(0)) {
					detail += ". If Sonnet: ~$" + dbCoachFixed(usd, 2) + " saved (" +
						dbCoachFixed(dbCoachNum(dbCoachMust(sim, "savings_pct"), "savings_pct"), 0) + "%)"
				}
			}
		}
		sev := "low"
		if pyGE(dbCoachNum(ptQGet(f, "confidence", int64(0)), "confidence"), pyFl(0.7)) {
			sev = "medium"
		}
		savings := "Config fix"
		if !always {
			savings = "~" + dbCoachComma(dbCoachNum(ptQGet(f, "savings_tokens", int64(0)), "savings_tokens")) + " tokens"
		}
		if !nameIsStr {
			ptQFail("db_coach_finding_name_not_str") // .replace on a non-str
		}
		s.addBad(colStripANSI(dbCoachTitle(strings.ReplaceAll(name, "_", " "))), sev, detail,
			colStripANSI(dbDetectStr(dbCoachMust(f, "suggestion"))), savings)
		s.score -= 3
	}
}
