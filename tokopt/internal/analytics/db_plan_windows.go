//go:build windows

package analytics

// db_plan_windows.go: the Plan tab's markdown (unit "plan", key "plan").
//
// Mirrors skills/token-optimizer/scripts/_measure/audit.py
// generate_auto_recommendations(components, trends=trends, days=days) as
// generate_standalone_dashboard calls it ("plan": auto_plan if auto_plan else None),
// with lifecycle._model_routing_handled_elsewhere, _resolve_feature_env and
// dashboard._measure_cli. The subscription audits and transcript_product pieces are in
// db_plan_audits_windows.go.
//
// The call sits in no try block of the generator: whatever it lets escape aborts
// Python's build, so the unit hands off (pyx.PtQFail) there.

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "plan", Keys: []string{"plan"}, Deps: []string{"snapshot", "trends"}, Build: dbPlanBuild})
}

func dbPlanBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_plan_plugin_root_unknown") // _measure_cli resolves measure.__file__
	}
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(pyx.JsonObj)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	tres, err := c.Result("trends")
	if err != nil {
		return nil, err
	}
	tobj, _ := tres.(pyx.JsonObj)
	trends, _ := pyx.JsonObjGet(tobj, "trends")

	plan := dbPlanRecommendations(c, comps, trends)
	if plan == "" {
		return pyx.JsonObj{{K: "plan", V: nil}}, nil
	}
	return pyx.JsonObj{{K: "plan", V: plan}}, nil
}

// ---- component access (a wrong type raises in Python: hand off) -------------------

// dbPlanDictGet is components.get(key, {}) where the result is used as a dict.
func dbPlanDictGet(o pyx.JsonObj, key string) pyx.JsonObj {
	v, has := pyx.JsonObjGet(o, key)
	if !has {
		return pyx.JsonObj{}
	}
	d, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("db_plan_not_dict_" + key)
	}
	return d
}

// dbPlanIntGet is o.get(key, def) used as an int in comparisons and f-strings.
func dbPlanIntGet(o pyx.JsonObj, key string, def int64) int64 {
	return dbPlanAsInt(pyx.PtQGet(o, key, def), key)
}

func dbPlanAsInt(v any, what string) int64 {
	if _, isBool := v.(bool); isBool {
		pyx.PtQFail("db_plan_bool_" + what) // str(True) is not "1"
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok {
		pyx.PtQFail("db_plan_not_number_" + what) // TypeError on comparison
	}
	if n.IsF {
		pyx.PtQFail("db_plan_float_" + what) // float formatting not reproduced
	}
	return n.I
}

func dbPlanComma(n int64) string { return ledger.DbDetectComma(n) }

func DbPlanItoa(n int64) string { return strconv.FormatInt(n, 10) }

// dbPlanJoinNames is ', '.join(_strip_ansi(str(x))) over names.
func dbPlanJoinNames(names []any) string {
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = ledger.ColStripANSI(dbPlanStr(n))
	}
	return strings.Join(parts, ", ")
}

// dbPlanList is v as a list of dicts (verbose_skills, suspicious_paths).
func dbPlanList(v any, what string) []pyx.JsonObj {
	list, ok := v.([]any)
	if !ok {
		pyx.PtQFail("db_plan_not_list_" + what)
	}
	out := make([]pyx.JsonObj, len(list))
	for i, it := range list {
		d, ok := it.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_plan_item_not_dict_" + what)
		}
		out[i] = d
	}
	return out
}

func dbPlanMust(o pyx.JsonObj, key string) any {
	v, has := pyx.JsonObjGet(o, key)
	if !has {
		pyx.PtQFail("db_plan_key_error_" + key)
	}
	return v
}

// ---- generate_auto_recommendations ----------------------------------------------------

func dbPlanRecommendations(c *dbcore.DbCtx, comps pyx.JsonObj, trends any) string {
	b := &dbPlanBuckets{}
	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}
	cli := func() string { return settings.SsMeasureCLI(sc) }

	// Rule 1: MEMORY.md over 200 lines.
	mem := dbPlanDictGet(comps, "memory_md")
	memLines, memTokens := dbPlanIntGet(mem, "lines", 0), dbPlanIntGet(mem, "tokens", 0)
	if memLines > 200 {
		excess := memLines - 200
		est := pyx.TruncInt(float64(excess) * (float64(memTokens) / float64(max(memLines, 1))))
		b.quick = append(b.quick,
			"**Trim MEMORY.md from "+DbPlanItoa(memLines)+" to under 200 lines**: "+
				"Claude auto-loads the first 200 lines of MEMORY.md every session. "+
				"Your file is "+DbPlanItoa(memLines)+" lines ("+dbPlanComma(memTokens)+" tokens). The extra "+DbPlanItoa(excess)+" lines "+
				"are truncated from the visible context but their tokens are still counted toward your window.\n"+
				"  Review each entry and ask: is this still accurate? Is it actionable today? "+
				"Could it live in a topic-specific file (e.g., debugging.md, patterns.md) in the memory/ directory instead? "+
				"Entries to prioritize for removal: resolved issues, completed migrations, one-time setup notes, "+
				"and verbose implementation details that belong in reference files. "+
				"Preserve: active project context, recurring patterns, correction logs, and partner/relationship notes. "+
				"~"+dbPlanComma(est)+" tokens recoverable.")
	} else if memLines > 150 {
		b.quick = append(b.quick,
			"**MEMORY.md approaching 200-line limit ("+DbPlanItoa(memLines)+" lines)**: "+
				"Claude truncates MEMORY.md after 200 lines. You have "+DbPlanItoa(200-memLines)+" lines of headroom. "+
				"Proactively move detailed notes to topic files in the memory/ directory. "+
				"Keep MEMORY.md as an index of high-signal, frequently-referenced items.")
	}

	// Rule 2: each CLAUDE.md on its own.
	keys := make([]string, 0, len(comps))
	for _, kv := range comps {
		keys = append(keys, kv.K)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !strings.HasPrefix(key, "claude_md") {
			continue
		}
		cm, ok := pyx.PtQGet(comps, key, nil).(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_plan_claude_md_not_dict") // .get on a non-dict
		}
		if !pyx.PtQTruthy(pyx.PtQGet(cm, "exists", nil)) {
			continue
		}
		tokens, lines := dbPlanIntGet(cm, "tokens", 0), dbPlanIntGet(cm, "lines", 0)
		label := key
		if pv := pyx.PtQGet(cm, "path", ""); pyx.PtQTruthy(pv) {
			s, isStr := pv.(string)
			if !isStr {
				pyx.PtQFail("db_plan_claude_md_path_type") // .replace on a non-str
			}
			label = strings.ReplaceAll(s, c.Home, "~")
		}
		if tokens > 6000 && lines > 200 {
			tpl := float64(tokens) / float64(max(lines, 1))
			target := pyx.TruncInt(200 * tpl)
			if rec := max(0, tokens-target); rec > 0 {
				b.quick = append(b.quick,
					"**Slim "+label+" ("+dbPlanComma(tokens)+" tokens, "+DbPlanItoa(lines)+" lines; target under 200 lines)**: "+
						"Everything in this CLAUDE.md loads every single message you send. "+
						"Anthropic recommends under 200 lines per CLAUDE.md file (https://code.claude.com/docs/en/memory). "+
						"The ~300 lines / ~4,500 tokens figure is an internal heuristic, not an Anthropic recommendation — "+
						"Anthropic documents only the 200-line target, no token threshold.\n"+
						"  Move to skills (loaded on-demand, ~100 tokens in menu): workflow guides, coding standards, "+
						"deployment procedures, detailed templates. "+
						"Move to reference files (zero cost until read): API docs, config examples, architecture notes. "+
						"Keep in CLAUDE.md: identity/personality, critical behavioral rules, key file paths, "+
						"and short pointers to skills and references. "+
						"Don't delete content, reorganize it. A 2-line pointer to a skill costs 100x less than "+
						"the same content inline. ~"+dbPlanComma(rec)+" tokens recoverable (slimming to 200 lines at ~"+
						strconv.FormatFloat(tpl, 'f', 1, 64)+" tokens/line).")
			}
		} else if lines > 200 && tokens > 5000 {
			b.medium = append(b.medium,
				"**Consider slimming "+label+" ("+DbPlanItoa(lines)+" lines, "+dbPlanComma(tokens)+" tokens)**: "+
					"This CLAUDE.md is over Anthropic's documented 200-line guidance (https://code.claude.com/docs/en/memory) but not critically large. "+
					"Review for any sections that could become skills or reference files. "+
					"Focus on content that's only relevant for specific workflows.")
		}
	}

	// detect_runtime() is always "claude".
	product := DbPlanProductFromFacade(c)
	b.quick = append(b.quick, DbPlanListingMessage(product), DbPlanConnectorMessage(product))
	b.quick = append(b.quick, dbPlanSkillRecommendations(comps, trends)...)

	// Rule 4: file exclusion rules.
	if !pyx.PtQTruthy(pyx.PtQGet(dbPlanDictGet(comps, "file_exclusion"), "has_rules", nil)) {
		b.medium = append(b.medium,
			"**Add file exclusion rules**: "+
				"No permissions.deny rules found. Without them, Claude Code can read large "+
				"or sensitive files, wasting tokens on irrelevant content. Apply at the "+
				"project level first (.claude/settings.json in the repo), not global. "+
				"Never deny *.sqlite or *.db globally because that breaks tools that read "+
				"databases for session memory, search indexes, and WhatsApp. Credential "+
				"denies like .env and *.key are usually safe and desired. "+
				"Starter template to drop into .claude/settings.json at the project root: "+
				`{ "permissions": { "deny": [ "Read(./.env)", "Read(./.env.*)", `+
				`"Read(./build/**)", "Read(./dist/**)", "Read(./node_modules/**)", `+
				`"Read(./**/*.log)", "Read(./**/*.key)", "Read(./**/*.pem)" ] } }. `+
				"Tune the globs to match your project layout.")
	}

	// Rule 5: verbose skill descriptions.
	quality := dbPlanDictGet(comps, "skill_frontmatter_quality")
	verbose := dbPlanList(pyx.PtQGet(quality, "verbose_skills", []any{}), "verbose_skills")
	var truncated, very, moderate []pyx.JsonObj
	for _, s := range verbose {
		if pyx.PtQTruthy(pyx.PtQGet(s, "truncated", nil)) {
			truncated = append(truncated, s)
		} else {
			very = append(very, s)
		}
	}
	for _, s := range verbose {
		if n := dbPlanAsInt(pyx.PtQGet(s, "description_chars", int64(0)), "description_chars"); 120 < n && n <= 200 {
			moderate = append(moderate, s)
		}
	}
	verboseItem := func(group []pyx.JsonObj, base float64) (string, string, int64) {
		var names []any
		var est int64
		for i, s := range group {
			if i < 10 {
				names = append(names, dbPlanMust(s, "name"))
			}
		}
		for _, s := range group {
			n := dbPlanAsInt(dbPlanMust(s, "description_chars"), "description_chars")
			est += pyx.TruncInt((float64(n) - base) / 4.0)
		}
		more := ""
		if len(group) > 10 {
			more = "..."
		}
		return dbPlanJoinNames(names), more, est
	}
	if len(truncated) > 0 {
		names, more, est := verboseItem(truncated, 1536)
		b.quick = append(b.quick,
			"**"+strconv.Itoa(len(truncated))+" skill descriptions TRUNCATED by Claude Code (>1,536 chars)**: "+
				names+more+". "+
				"Claude Code silently cuts combined description + when_to_use at 1,536 characters. "+
				"The overflow tokens load every session but Claude never sees them.\n"+
				"  Move detailed usage instructions into the SKILL.md body (loaded only when invoked). "+
				"~"+dbPlanComma(est)+" tokens wasted.")
	}
	if len(very) > 0 {
		names, more, est := verboseItem(very, 80)
		b.quick = append(b.quick,
			"**Tighten "+strconv.Itoa(len(very))+" verbose skill descriptions (>200 chars)**: "+
				names+more+". "+
				"Target: under 80 characters. The description field loads every session.\n"+
				"  Move detailed usage instructions into the SKILL.md body (loaded only when invoked). "+
				"~"+dbPlanComma(est)+" tokens recoverable.")
	}
	if len(moderate) > 0 {
		names, more, est := verboseItem(moderate, 80)
		b.medium = append(b.medium,
			"**Tighten "+strconv.Itoa(len(moderate))+" verbose skill descriptions (120-200 chars, target 80)**: "+
				names+more+". "+
				"The description field loads every session as part of the skill menu.\n"+
				"  Tighten each to under 80 characters while keeping the core trigger phrase. "+
				"~"+dbPlanComma(est)+" tokens recoverable.")
	}

	// Rule 6: command count.
	cmds := dbPlanDictGet(comps, "commands")
	cmdCount, cmdTokens := dbPlanIntGet(cmds, "count", 0), dbPlanIntGet(cmds, "tokens", 0)
	if cmdCount > 30 {
		b.quick = append(b.quick,
			"**Archive unused commands ("+DbPlanItoa(cmdCount)+" commands, "+dbPlanComma(cmdTokens)+" tokens)**: "+
				"You have "+DbPlanItoa(cmdCount)+" custom commands. Each adds ~50 tokens to the command menu, every session. "+
				"Review the list and archive rarely-used commands to ~/.claude/commands/_archived/.\n"+
				"  Good archive candidates: one-time setup commands, project-specific commands for finished projects, "+
				"and commands superseded by skills. Keep: daily-use commands, automation triggers, "+
				"and anything referenced in hooks or scripts. "+
				"~"+dbPlanComma(cmdTokens)+" tokens recoverable.")
	} else if cmdCount > 20 {
		b.medium = append(b.medium,
			"**Review "+DbPlanItoa(cmdCount)+" commands ("+dbPlanComma(cmdTokens)+" tokens)**: "+
				"Consider archiving rarely-used commands to ~/.claude/commands/_archived/ to reduce menu overhead. "+
				"~"+dbPlanComma(cmdTokens)+" tokens recoverable.")
	}

	// Rule 7: model mix (needs trends).
	settingsLocal := dbPlanDictGet(comps, "settings_local")
	defaultModel := pyx.PtQGet(settingsLocal, "defaultModel", nil)
	if pyx.PtQTruthy(trends) {
		t, ok := trends.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_plan_trends_not_dict")
		}
		var mix pyx.JsonObj
		if mv := pyx.PtQGet(t, "model_mix", pyx.JsonObj{}); pyx.PtQTruthy(mv) {
			if mix, ok = mv.(pyx.JsonObj); !ok {
				pyx.PtQFail("db_plan_model_mix_not_dict") // .values() on a non-dict
			}
		}
		var total int64
		for _, kv := range mix {
			total += dbPlanAsInt(kv.V, "model_mix")
		}
		if total > 0 {
			opus := float64(dbPlanIntGet(mix, "opus", 0)) / float64(total) * 100
			haiku := float64(dbPlanIntGet(mix, "haiku", 0)) / float64(total) * 100
			if opus > 50 && haiku < 15 {
				if pyx.PtQTruthy(defaultModel) && settings.SsPyLowerContains(dbPlanStr(defaultModel), "opus") && !dbPlanRoutingElsewhere(c) {
					dm := dbPlanStr(defaultModel)
					b.quick = append(b.quick,
						"**Remove hardcoded model from settings.json (`\"model\": \""+dm+"\"`)**: "+
							"This forces ALL operations to use "+dm+", overriding any CLAUDE.md routing. "+
							"Subagents inherit this default even when Haiku would suffice.\n"+
							"  Fix: open ~/.claude/settings.json, delete the `\"model\"` key entirely. "+
							"Then add routing instructions to CLAUDE.md instead (see Behavioral Habits below). "+
							"This one change lets Claude auto-select appropriate models per task.")
				}
				b.habits = append(b.habits,
					"**Route subagents by task type ("+strconv.FormatFloat(opus, 'f', 0, 64)+"% Opus, "+
						strconv.FormatFloat(haiku, 'f', 0, 64)+"% Haiku)**: "+
						"For data-gathering agents (file reads, counting, directory scans, grep searches), "+
						"Haiku is 60x cheaper and often just as accurate.\n"+
						"  Add to CLAUDE.md: 'Default subagents to model=\"haiku\" for data gathering, "+
						"model=\"sonnet\" for analysis and judgment calls. Reserve model=\"opus\" for "+
						"complex multi-step reasoning.' This doesn't save context tokens but significantly "+
						"reduces cost and rate limit consumption.")
			}
		}
	}

	// Rule 8: SessionEnd hook.
	hooks := dbPlanDictGet(comps, "hooks")
	missing := !pyx.PtQTruthy(pyx.PtQGet(hooks, "configured", nil))
	if !missing {
		names, ok := pyx.PtQGet(hooks, "names", []any{}).([]any)
		if !ok {
			pyx.PtQFail("db_plan_hook_names_not_list")
		}
		missing = true
		for _, n := range names {
			if s, ok := n.(string); ok && s == "SessionEnd" {
				missing = false
			}
		}
	}
	if missing {
		installed, err := settings.SsPluginInstalled(sc)
		if err != nil {
			pyx.PtQFail("db_plan_plugin_installed_raised")
		}
		if !installed {
			b.quick = append(b.quick,
				"**Install SessionEnd hook for usage tracking**: "+
					"No SessionEnd hook detected. One-time setup, takes 10 seconds. "+
					"Run `"+cli()+" setup-hook`. "+
					"This enables the Trends tab (which skills you actually use, model mix, daily patterns) "+
					"and the Health tab (stale sessions, version checks). Without it, you only get data "+
					"from manual `"+keepwarm.McCmdText(c.PluginRoot, "measure.py")+" collect` runs. The hook runs automatically after every session "+
					"(~2 seconds, no background process).")
		}
	}

	// Rule 9: broken skill symlinks (iterdir order).
	skillsDir := filepath.Join(c.ClaudeDir, "skills")
	var broken []string
	if settings.SsStructExists(skillsDir) {
		names, ok := settings.SsStructListDir(skillsDir)
		if !ok {
			pyx.PtQFail("db_plan_skills_iterdir") // OSError escapes
		}
		for _, n := range names {
			p := filepath.Join(skillsDir, n)
			if settings.SsStructIsLink(p) && !settings.SsStructExists(p) {
				broken = append(broken, n)
			}
		}
	}
	if len(broken) > 0 {
		paths := make([]string, len(broken))
		for i, n := range broken {
			paths[i] = filepath.Join(skillsDir, n)
		}
		b.quick = append(b.quick,
			"**Remove "+strconv.Itoa(len(broken))+" broken skill symlinks**: "+
				"These skill directories are broken symlinks pointing to deleted targets: "+
				strings.Join(broken, ", ")+". "+
				"Claude Code still tries to parse them at startup, generating errors. "+
				"Safe to delete: rm "+strings.Join(paths, " "))
	}

	// Rule 9b: duplicate plugin skills.
	ps := dbPlanDictGet(comps, "plugin_skills")
	var dupes pyx.JsonObj
	if dv := pyx.PtQGet(ps, "duplicate_skills", pyx.JsonObj{}); pyx.PtQTruthy(dv) {
		d, ok := dv.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_plan_duplicate_skills_not_dict") // .values() on a non-dict
		}
		dupes = d
	}
	var suspicious []pyx.JsonObj
	if sv := pyx.PtQGet(ps, "suspicious_paths", []any{}); pyx.PtQTruthy(sv) {
		suspicious = dbPlanList(sv, "suspicious_paths")
	}
	if len(dupes) > 0 {
		var count int64
		var names []any
		for _, kv := range dupes {
			l, ok := kv.V.([]any)
			if !ok {
				pyx.PtQFail("db_plan_duplicate_skills_not_list")
			}
			count += int64(len(l)) - 1
			names = append(names, kv.K)
		}
		avg := int64(100) // TOKENS_PER_SKILL_APPROX
		if dbPlanIntGet(ps, "count", 0) > 0 {
			avg = pyFloorDiv(dbPlanIntGet(ps, "tokens", 0), dbPlanIntGet(ps, "count", 1))
		}
		wasted := count * avg
		first := dupes[0].V.([]any)
		example := min(len(first), 2)
		b.quick = append(b.quick,
			"**Remove "+DbPlanItoa(count)+" duplicate plugin skills (likely from worktrees)**: "+
				"These skills are loaded "+strconv.Itoa(example)+"+ times each because the plugin registry "+
				"has multiple install paths: "+dbPlanJoinNames(names[:min(5, len(names))])+".\n"+
				"  Claude Code loads skills from EVERY registered install path, so duplicates "+
				"genuinely consume extra context tokens (a Claude Code bug).\n"+
				"  Fix: `"+cli()+" plugin-cleanup` (or `--dry-run` to preview). "+
				"Run `--dry-run` first to preview changes. "+
				"~"+dbPlanComma(wasted)+" tokens recoverable.")
	}
	if len(suspicious) > 0 {
		var nodeMod, worktree []pyx.JsonObj
		for _, s := range suspicious {
			switch r := dbPlanMust(s, "reason"); {
			case dbEffectIsStr(r, "node_modules"):
				nodeMod = append(nodeMod, s)
			case dbEffectIsStr(r, "worktree"):
				worktree = append(worktree, s)
			}
		}
		plural := func(n int) string {
			if n > 1 {
				return "s"
			}
			return ""
		}
		if len(nodeMod) > 0 {
			b.quick = append(b.quick,
				"**Plugin loaded from node_modules ("+strconv.Itoa(len(nodeMod))+" path"+plural(len(nodeMod))+")**: "+
					"Plugin '"+dbPlanStr(dbPlanMust(nodeMod[0], "plugin"))+"' has an install path inside node_modules. "+
					"This is likely unintentional and may load skills from dependency internals.\n"+
					"  Path: "+dbPlanStr(dbPlanMust(nodeMod[0], "path"))+"\n"+
					"  Fix: `"+cli()+" plugin-cleanup` removes stale/suspicious paths.")
		}
		if len(worktree) > 0 && len(dupes) == 0 {
			b.quick = append(b.quick,
				"**Plugin loaded from worktree directory ("+strconv.Itoa(len(worktree))+" path"+plural(len(worktree))+")**: "+
					"Plugin '"+dbPlanStr(dbPlanMust(worktree[0], "plugin"))+"' has install paths inside worktree directories. "+
					"These accumulate as you create worktrees and may cause duplicate skill loading "+
					"(a Claude Code bug).\n"+
					"  Fix: 1) Remove old manual worktrees: `git worktree list` then `git worktree remove <name>` "+
					"for unused ones. 2) Use `claude -w` instead of `git worktree add` going forward, "+
					"the built-in flag avoids the duplication bug. "+
					"3) `"+cli()+" plugin-cleanup` removes stale cache dirs.")
		}
	}

	// Rule 10: rules directory.
	rules := dbPlanDictGet(comps, "rules")
	rulesCount, rulesTokens := dbPlanIntGet(rules, "count", 0), dbPlanIntGet(rules, "tokens", 0)
	if rulesCount > 5 && rulesTokens > 300 {
		always := dbPlanIntGet(rules, "always_loaded", 0)
		alwaysTokens := dbPlanIntGet(rules, "always_loaded_tokens", rulesTokens)
		b.medium = append(b.medium,
			"**Review "+DbPlanItoa(rulesCount)+" rule files ("+dbPlanComma(rulesTokens)+" tokens, "+DbPlanItoa(always)+" always-loaded)**: "+
				"Files in .claude/rules/ without a paths: frontmatter field load every session regardless "+
				"of which project you're in. Review whether all "+DbPlanItoa(always)+" always-loaded rules are still relevant.\n"+
				"  Add 'paths:' frontmatter to scope rules to specific directories. "+
				"Consolidate overlapping rules into fewer files. "+
				"Archive stale rules (old project conventions, resolved style decisions). "+
				"~"+dbPlanComma(alwaysTokens)+" tokens recoverable by scoping always-loaded rules.")
	}

	// Rule 11: @imports.
	imports := dbPlanDictGet(comps, "imports")
	impCount, impTokens := dbPlanIntGet(imports, "count", 0), dbPlanIntGet(imports, "tokens", 0)
	if impCount > 0 && impTokens > 500 {
		b.medium = append(b.medium,
			"**Review @imports in CLAUDE.md ("+DbPlanItoa(impCount)+" imports, "+dbPlanComma(impTokens)+" tokens)**: "+
				"Each @import pulls a file into every message. Total: "+dbPlanComma(impTokens)+" tokens.\n"+
				"  Ask for each import: does this need to load every single message? "+
				"If it's a reference doc, coding standard, or config guide, consider converting it to "+
				"a skill reference file (loaded only when invoked) or removing the @import and reading "+
				"the file on demand. Keep imports only for content that genuinely affects every interaction. "+
				"~"+dbPlanComma(impTokens)+" tokens recoverable.")
	}

	// Rule 12: MCP tools.
	mcp := dbPlanDictGet(comps, "mcp_tools")
	mcpTokens := dbPlanIntGet(mcp, "tokens", 0)
	if mcpTokens > 2000 {
		servers := dbPlanIntGet(mcp, "server_count", 0)
		b.medium = append(b.medium,
			"**Review MCP server overhead ("+DbPlanItoa(servers)+" servers, ~"+dbPlanComma(mcpTokens)+" tokens)**: "+
				"MCP tools add up. Each deferred tool costs ~15 tokens in the Tool Search menu, "+
				"plus server instructions.\n"+
				"  Review your MCP servers in settings.json. Disable servers you rarely use "+
				"(you can re-enable anytime). Check for duplicate tools across servers. "+
				"Note: ask yourself which servers you actually use in conversation before disabling. "+
				"Some servers are used interactively even if they have no code references. "+
				"~"+dbPlanComma(mcpTokens)+" tokens recoverable.")
	}

	// Rule 14: git instructions.
	includeGit := pyx.PtQTruthy(pyx.PtQGet(settingsLocal, "includeGitInstructions", true))
	if v, ok := qualitypkg.ResolveFeatureEnv(c.Env, "CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS"); ok && v == "1" {
		includeGit = false
	}
	if includeGit {
		b.deep = append(b.deep,
			"**Disable built-in git instructions (includeGitInstructions: false)**: "+
				"Claude Code injects ~2,000 tokens of commit/PR workflow instructions into "+
				"every session. If you don't use Claude for git operations, disable them. "+
				"Two equivalent ways: add the key `\"includeGitInstructions\": false` to "+
				"the top level of ~/.claude/settings.json, or export the env var "+
				"CLAUDE_CODE_DISABLE_GIT_INSTRUCTIONS=1. This is the only user-facing "+
				"setting that reduces Core System overhead directly. ~2,000 tokens recoverable.")
	}

	// Rule 15: claude.ai MCP servers.
	// v.lower() != "false": a non-ASCII value never lowers to it (the only
	// non-ASCII letter whose lowercase is ASCII is the Kelvin sign, "k"; U+0130
	// keeps a U+0307), as in db_coach_windows.go.
	if v, _ := qualitypkg.ResolveFeatureEnv(c.Env, "ENABLE_CLAUDEAI_MCP_SERVERS"); !pyx.PtQASCII(v) || strings.ToLower(v) != "false" {
		local := DbPlanItoa(dbPlanIntGet(mcp, "server_count", 0))
		b.medium = append(b.medium,
			"**Check for cloud-synced MCP servers (~300-500 tokens each)**: "+
				"You have "+local+" locally configured MCP servers, but Claude Code can also "+
				"sync additional servers from your claude.ai account settings.\n"+
				"  Diagnostic: run `/mcp` in Claude Code and count servers. If you see more than "+
				local+" (your local count), the extras are cloud-synced.\n"+
				"  To opt out of cloud MCPs in CLI: add `\"ENABLE_CLAUDEAI_MCP_SERVERS\": \"false\"` "+
				"to the `env` section of ~/.claude/settings.json. "+
				"This prevents cloud MCPs from loading in CLI sessions while keeping them on claude.ai.")
	}

	// Rule 16+: subscription audits.
	dbPlanAppendClaudeRecommendations(c, comps, trends, b)

	// Rule 13: habits.
	cw := qualitypkg.ResolveCompactWindow(c.Env, nil)
	where := "Auto-compact fires at ~" + dbPlanComma(cw.Tokens) + " tokens (" + cw.Source + "). "
	b.habits = append(b.habits,
		"**Compact on your own schedule, not at the auto-compact line**: "+
			"Output quality degrades as context fills, well before auto-compact runs. "+
			where+
			"Run /compact proactively when the conversation gets long or the topic changes, "+
			"and use `/autocompact <tokens>` to pull the line in for a model. "+
			"`"+keepwarm.McCmdText(c.PluginRoot, "measure.py")+" compact-advice` replays your own session history to estimate "+
			"whether compacting earlier would save tokens.",
		"**Use /clear between unrelated topics**: "+
			"Each message re-sends your entire config stack. Starting fresh with /clear "+
			"gives you a clean context window without stale conversation history dragging down quality.",
		"**Batch related requests into one message**: "+
			"Every message round-trip re-sends your full config stack. "+
			"Instead of 5 separate messages, combine related requests into one. "+
			"This is especially impactful with large CLAUDE.md or many skills.")

	// Assemble.
	var sections []string
	for _, s := range []struct {
		title string
		items []string
	}{{"## Quick Wins", b.quick}, {"## Medium Effort", b.medium}, {"## Deep Optimization", b.deep}, {"## Behavioral Habits", b.habits}} {
		if len(s.items) == 0 {
			continue
		}
		parts := make([]string, len(s.items))
		for i, it := range s.items {
			parts[i] = "- [ ] " + it
		}
		sections = append(sections, s.title+"\n\n"+strings.Join(parts, "\n\n"))
	}
	return strings.Join(sections, "\n\n")
}

// dbPlanRoutingElsewhere is lifecycle._model_routing_handled_elsewhere().
func dbPlanRoutingElsewhere(c *dbcore.DbCtx) bool {
	switch settings.SsStructLower(pyx.StripSpace(c.Getenv("TOKEN_OPTIMIZER_SKIP_MODEL_PIN_HINT"))) {
	case "1", "true", "yes":
		return true
	}
	v := dbPlanResolveSettings(c, "enabledPlugins", pyx.JsonObj{})
	if !pyx.PtQTruthy(v) {
		return false
	}
	plugins, ok := v.(pyx.JsonObj)
	if !ok {
		return false
	}
	for _, kv := range plugins {
		if pyx.PtQTruthy(kv.V) && settings.SsPyLowerContains(strings.SplitN(kv.K, "@", 2)[0], "router") {
			return true
		}
	}
	return false
}
