//go:build windows

package analytics

// db_plan_audits_windows.go: the pieces generate_auto_recommendations calls outside
// audit.py, for the plan unit (db_plan_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	subscription_audits.append_claude_recommendations, _dispatch_to_bucket,
//	  audit_claude_effort, _scan_claude_agents, parse_yaml_frontmatter, _clean_label,
//	  audit_monorepo_claude_md, _scan_nested_claude_md, audit_output_style,
//	  is_concise_output_style_active, count_recent_verbosity_nudges
//	transcript_product.from_facade, scan (its Python reader loop: the native replay
//	  of product.go reads the same records), _server, _normalize, _time,
//	  listing_message, connector_message, skill_recommendations
//	lifecycle._resolve_settings_value
//	audit._is_own_tool_skill, _skill_slim_clause; measure._OWN_TOOL_SKILLS

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

// ---- Python exceptions ----------------------------------------------------------------

func dbPlanThrow(what string) { panic(dbcore.DbPlanRaise{What: what}) }

// dbPlanTry runs fn; true when a Python exception escaped it.
func dbPlanTry(fn func()) (raised bool) {
	_, raised = platform.CatchAs[dbcore.DbPlanRaise](fn)
	return raised
}

// ---- small Python helpers ---------------------------------------------------------------

// dbPlanResolveSettings is lifecycle._resolve_settings_value(key, default).
func dbPlanResolveSettings(c *dbcore.DbCtx, key string, def any) any {
	for _, p := range quality.SettingsEnvPaths(c.Env) {
		loaded := quality.LoadSettingsFile(c.Env, p)
		if loaded == nil {
			continue
		}
		if v, has := pyx.JsonObjGet(loaded, key); has {
			return v
		}
	}
	return def
}

// dbPlanStr is str(v) / an f-string field for a JSON scalar.
func dbPlanStr(v any) string {
	switch v.(type) {
	case []any, pyx.JsonObj, map[string]any, []string:
		pyx.PtQFail("db_plan_str_of_container") // repr() of a list or dict
	}
	return pyx.PtQStr(v)
}

// dbPlanLoadJSON is json.loads(Path(p).read_text(encoding="utf-8")): ok=false where Python
// raises OSError or ValueError (a BOM, bad UTF-8, bad JSON).
func dbPlanLoadJSON(p string) (any, bool) {
	f := platform.ReadJSONFile(p, platform.JsonFileOpts{})
	if f.State == platform.JsonFileUnsure {
		pyx.PtQFail("db_plan_json")
	}
	return f.V, f.State == platform.JsonFileOK
}

// dbPlanPathLess is Path ordering on Windows (case-folded parts).
func dbPlanPathLess(a, b string) bool {
	return settingspkg.SsStructLower(a) < settingspkg.SsStructLower(b)
}

// dbPlanResolve is Path(p).resolve() (non-strict), compared case-insensitively.
func dbPlanResolve(p string) string {
	if r, ok := platform.ResolveExisting(p); ok {
		return settingspkg.SsStructLower(r)
	}
	if a, err := filepath.Abs(p); err == nil {
		return settingspkg.SsStructLower(a)
	}
	return settingspkg.SsStructLower(p)
}

// dbPlanStem is Path(name).stem.
func dbPlanStem(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 && i < len(name)-1 {
		return name[:i]
	}
	return name
}

// dbPlanGlob is sorted(dir.glob(pattern)) for "*<suffix>" (case-insensitive on Windows).
func dbPlanGlob(dir, suffix string) []string {
	names, ok := settingspkg.SsStructListDir(dir)
	if !ok {
		return nil
	}
	var out []string
	for _, n := range names {
		if strings.HasSuffix(settingspkg.SsStructLower(n), suffix) {
			out = append(out, filepath.Join(dir, n))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return dbPlanPathLess(out[i], out[j]) })
	return out
}

// ---- audit._is_own_tool_skill / _skill_slim_clause -------------------------------------

var dbPlanOwnToolSkills = map[string]bool{
	"token-optimizer": true, "token-coach": true, "token-dashboard": true, "fleet-auditor": true, "resume-checkpoint": true,
	"token-optimizer:token-optimizer": true, "token-optimizer:token-coach": true,
	"token-optimizer:token-dashboard": true, "token-optimizer:fleet-auditor": true, "token-optimizer:resume-checkpoint": true,
	"token-optimizer:health": true, "token-optimizer:next": true, "token-optimizer:quick": true, "token-optimizer:apply-safe": true,
}

// DbPlanIsOwnToolSkill is audit._is_own_tool_skill(name).
func DbPlanIsOwnToolSkill(name any) bool {
	if !pyx.PtQTruthy(name) {
		return false
	}
	n := settingspkg.SsStructLower(pyx.StripSpace(dbPlanStr(name)))
	base := n
	if i := strings.LastIndex(base, ":"); i >= 0 {
		base = base[i+1:]
	}
	if i := strings.LastIndex(base, "/"); i >= 0 {
		base = base[i+1:]
	}
	if dbPlanOwnToolSkills[n] || dbPlanOwnToolSkills[base] {
		return true
	}
	for _, p := range []string{"token-optimizer", "token-coach", "token-dashboard", "fleet-auditor", "resume-checkpoint"} {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// dbPlanSkillSlimClause is audit._skill_slim_clause(avg_tokens, runtime) (both unused).
const dbPlanSkillSlimClause = "\n  Softer than archiving -- two Claude Code levers keep the skill installed. " +
	"The token change depends on the observed listing and its budget:" +
	"\n    - Name-only (keep it discoverable): in the `/skills` menu press Space to cycle a skill to " +
	"`name-only` (writes `skillOverrides` in .claude/settings.local.json). The model still sees the " +
	"NAME so it can invoke it, but the description drops from context and it stops auto-triggering. " +
	"Best for skills you still want suggested by name." +
	"\n    - Fully hidden (user-only): set `disable-model-invocation: true` in the SKILL.md frontmatter " +
	"(or the `off` / `user-invocable-only` `skillOverrides` state). The model sees nothing; only you " +
	"invoke it via `/name`. Best for skills you alone ever trigger." +
	"\n  Both are Claude-Code-specific and survive `/compact`. Keep skills whose value is proactive " +
	"auto-triggering on the default.\n"

// ---- subscription_audits ------------------------------------------------------------------

// dbPlanBuckets are the four recommendation lists.
type dbPlanBuckets struct{ quick, medium, deep, habits []string }

// dispatch is _dispatch_to_bucket(finding, ...) for a finding's bucket and markdown.
func (b *dbPlanBuckets) dispatch(bucket, md string) {
	if md == "" {
		return
	}
	switch bucket {
	case "quick":
		b.quick = append(b.quick, md)
	case "deep":
		b.deep = append(b.deep, md)
	case "habits":
		b.habits = append(b.habits, md)
	default:
		b.medium = append(b.medium, md)
	}
}

type dbPlanFinding struct{ bucket, md string }

// dbPlanAppendClaudeRecommendations is subscription_audits.append_claude_recommendations: an
// audit that raises adds nothing.
func dbPlanAppendClaudeRecommendations(c *dbcore.DbCtx, comps pyx.JsonObj, trends any, b *dbPlanBuckets) {
	for _, fn := range []func() []dbPlanFinding{
		func() []dbPlanFinding { return dbPlanAuditEffort(c, comps) },
		func() []dbPlanFinding { return dbPlanAuditMonorepo(c, comps) },
		func() []dbPlanFinding { return dbPlanAuditOutputStyle(c, trends) },
	} {
		var found []dbPlanFinding
		if dbPlanTry(func() { found = fn() }) {
			continue
		}
		for _, f := range found {
			b.dispatch(f.bucket, f.md)
		}
	}
}

var dbPlanHighEffort = map[string]bool{"xhigh": true, "max": true}

// dbPlanAuditEffort is audit_claude_effort(components, facade).
func dbPlanAuditEffort(c *dbcore.DbCtx, comps pyx.JsonObj) []dbPlanFinding {
	var out []dbPlanFinding
	var effort any
	if sl, _ := pyx.JsonObjGet(comps, "settings_local"); pyx.PtQTruthy(sl) {
		d, ok := sl.(pyx.JsonObj)
		if !ok {
			dbPlanThrow("AttributeError")
		}
		effort = pyx.PtQGet(d, "effortLevel", nil)
	}
	if effort == nil {
		effort = dbPlanResolveSettings(c, "effortLevel", nil)
	}
	if pyx.PtQTruthy(effort) {
		low := settingspkg.SsStructLower(pyx.StripSpace(quality.PtQEnvStr(effort))) // a repr never names a level
		if dbPlanHighEffort[low] {
			out = append(out, dbPlanFinding{"quick",
				"**Lower default `effortLevel` from \"" + low + "\" to \"medium\" or \"high\"**: " +
					"Your settings.json sets `\"effortLevel\": \"" + low + "\"` globally. " +
					"Running `" + low + "` effort on every routine turn burns substantially more " +
					"thinking and output tokens, accelerating 5-hour and weekly subscription quota " +
					"exhaustion. Advisory only (never auto-downgraded): consider setting " +
					"`\"effortLevel\": \"medium\"` (or `\"high\"` for consistently complex repos) " +
					"and escalating individual hard turns with `/effort`."})
		} else if low == "high" {
			out = append(out, dbPlanFinding{"habits",
				"**`effortLevel` is set to \"high\" (FYI)**: " +
					"Your settings.json has `effortLevel: \"high\"`. This maximizes response quality " +
					"and thinking depth. If you chose this deliberately, no action needed, " +
					"the optimizer respects your model and effort choices.\n" +
					"  For awareness: \"high\" uses ~15-25% more output tokens per response than \"medium\". " +
					"You can check token usage with `/cost`. Claude's adaptive thinking still adjusts " +
					"within the effort level based on task complexity."})
		}
	}
	if env, ok := quality.ResolveFeatureEnv(c.Env, "CLAUDE_CODE_EFFORT_LEVEL"); ok && env != "" {
		low := settingspkg.SsStructLower(pyx.StripSpace(env))
		if dbPlanHighEffort[low] {
			out = append(out, dbPlanFinding{"quick",
				"**Review `CLAUDE_CODE_EFFORT_LEVEL=" + low + "`**: " +
					"This environment variable overrides `settings.json` globally for every session. " +
					"Defaulting to `" + low + "` multiplies thinking-token usage on simple turns and " +
					"depletes your weekly subscription quota faster. Advisory only (never auto-downgraded): " +
					"unset `CLAUDE_CODE_EFFORT_LEVEL` or set it to `medium`/`high` and use `/effort` per task."})
		}
	}
	if c.Env.Cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	type agent struct{ name, level string }
	var high []agent
	for _, ag := range dbPlanScanAgents(c) {
		lvl := ""
		switch e := ag.fm["effort"].(type) {
		case string:
			lvl = settingspkg.SsStructLower(pyx.StripSpace(e))
		case nil:
		default:
			continue // str() of a list never names a level
		}
		if dbPlanHighEffort[lvl] {
			high = append(high, agent{ag.label(), lvl})
		}
	}
	if len(high) > 0 {
		var parts []string
		for i, a := range high {
			if i == 8 {
				break
			}
			parts = append(parts, a.name+" ("+a.level+")")
		}
		more := ""
		if len(high) > 8 {
			more = " (+" + strconv.Itoa(len(high)-8) + " more)"
		}
		out = append(out, dbPlanFinding{"medium",
			"**Review high-effort subagents (" + strings.Join(parts, ", ") + more + ")**: " +
				"Subagents with `effort: xhigh` or `effort: max` multiply thinking-token burn on every " +
				"delegation, eating directly into your 5-hour and weekly subscription quota. " +
				"Advisory only (never auto-downgraded): lower routine explore/review subagents to " +
				"`effort: medium` or `effort: high` in their YAML frontmatter."})
	}
	return out
}

type dbPlanAgent struct {
	source, stem string
	fm           map[string]any // values: string or []string
}

// label is the agent's display name: _clean_label(fm.get("name") or md.stem), plugin-prefixed.
func (a dbPlanAgent) label() string {
	var raw string
	switch v := a.fm["name"].(type) {
	case string:
		raw = v
	case []string:
		if len(v) > 0 {
			pyx.PtQFail("db_plan_agent_name_list") // str(list) is its repr
		}
	}
	if raw == "" {
		raw = a.stem
	}
	name := pyx.StripSpace(ledger.ColStripANSI(raw))
	if p, ok := strings.CutPrefix(a.source, "plugin:"); ok {
		return p + ":" + name
	}
	return name
}

// dbPlanScanAgents is _scan_claude_agents(facade, cwd=None).
func dbPlanScanAgents(c *dbcore.DbCtx) []dbPlanAgent {
	type root struct{ source, dir string }
	claude := c.Env.ClaudeDir
	roots := []root{{"global", filepath.Join(claude, "agents")}, {"project", filepath.Join(c.Env.Cwd, ".claude", "agents")}}
	registry := filepath.Join(claude, "plugins", "installed_plugins.json")
	if settingspkg.SsStructIsFile(registry) {
		func() { // try: ... except Exception: pass
			regV, ok := dbPlanLoadJSON(registry)
			if !ok {
				return
			}
			reg, ok := regV.(pyx.JsonObj)
			if !ok {
				return // .get on a non-dict
			}
			plugins := pyx.PtQGet(reg, "plugins", nil)
			var enabled any
			hasEnabled := false
			settings := filepath.Join(claude, "settings.json")
			if settingspkg.SsStructIsFile(settings) {
				if sv, ok := dbPlanLoadJSON(settings); ok {
					if sd, ok := sv.(pyx.JsonObj); ok {
						enabled = pyx.PtQGet(sd, "enabledPlugins", nil)
						hasEnabled = enabled != nil
					}
				}
			}
			pl, ok := plugins.(pyx.JsonObj)
			if !ok {
				return
			}
			for _, kv := range pl {
				installs, ok := kv.V.([]any)
				if !ok {
					continue
				}
				if hasEnabled {
					ed, ok := enabled.(pyx.JsonObj)
					if !ok {
						return // .get on a non-dict: AttributeError
					}
					if !pyx.PtQTruthy(pyx.PtQGet(ed, kv.K, false)) {
						continue
					}
				}
				name := strings.SplitN(kv.K, "@", 2)[0]
				if name == "" {
					name = kv.K
				}
				for _, inst := range installs {
					raw := ""
					if d, ok := inst.(pyx.JsonObj); ok {
						if v := pyx.PtQGet(d, "installPath", nil); pyx.PtQTruthy(v) {
							s, isStr := v.(string)
							if !isStr {
								return // Path(<non-str>): TypeError
							}
							raw = s
						}
					}
					if raw == "" {
						continue
					}
					p := settingspkg.SsStructPathlib(raw)
					if filepath.IsAbs(p) && settingspkg.SsStructIsDir(filepath.Join(p, "agents")) {
						roots = append(roots, root{"plugin:" + name, filepath.Join(p, "agents")})
					}
				}
			}
		}()
	}
	var agents []dbPlanAgent
	seen := map[string]bool{}
	for _, r := range roots {
		if !settingspkg.SsStructIsDir(r.dir) {
			continue
		}
		for _, md := range dbPlanGlob(r.dir, ".md") {
			if !settingspkg.SsStructIsFile(md) {
				continue
			}
			key := dbPlanResolve(md)
			if seen[key] {
				continue
			}
			seen[key] = true
			text, ok := settingspkg.SsStructReadText(md)
			if !ok {
				continue
			}
			agents = append(agents, dbPlanAgent{r.source, dbPlanStem(filepath.Base(md)), dbPlanFrontmatter(text)})
		}
	}
	return agents
}

// dbPlanFrontmatter is parse_yaml_frontmatter(text) (values: string or []string).
func dbPlanFrontmatter(text string) map[string]any {
	data := map[string]any{}
	if text == "" {
		return data
	}
	lines := pyx.SplitLines(strings.TrimLeft(text, string(rune(0xFEFF))))
	if len(lines) == 0 || pyx.StripSpace(lines[0]) != "---" {
		return data
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if pyx.StripSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return data
	}
	unquote := func(s string) string { return strings.Trim(strings.Trim(s, `"`), "'") }
	current, hasCurrent := "", false
	for _, raw := range lines[1:end] {
		stripped := pyx.StripSpace(raw)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		if (raw[0] == ' ' || raw[0] == '\t') && hasCurrent {
			if strings.HasPrefix(stripped, "-") {
				item := unquote(pyx.StripSpace(stripped[1:]))
				if item != "" {
					switch ex := data[current].(type) {
					case []string:
						data[current] = append(ex, item)
					case nil:
						data[current] = []string{item}
					case string:
						if ex == "" {
							data[current] = []string{item}
						}
					}
				}
			}
			continue
		}
		i := strings.IndexByte(raw, ':')
		if i < 0 {
			hasCurrent = false
			continue
		}
		key, val := pyx.StripSpace(raw[:i]), pyx.StripSpace(raw[i+1:])
		if key == "" {
			hasCurrent = false
			continue
		}
		current, hasCurrent = key, true
		switch {
		case val == "":
			data[key] = ""
		case strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") && len(val) >= 2:
			inner := pyx.StripSpace(val[1 : len(val)-1])
			items := []string{}
			if inner != "" {
				for _, p := range strings.Split(inner, ",") {
					if s := unquote(pyx.StripSpace(p)); s != "" {
						items = append(items, s)
					}
				}
			}
			data[key] = items
		default:
			if j := strings.Index(val, " #"); j >= 0 {
				val = pyx.StripSpace(val[:j])
			}
			data[key] = unquote(val)
		}
	}
	return data
}

var dbPlanSkipWalkDirs = map[string]bool{".git": true, "node_modules": true, ".venv": true, "venv": true, "dist": true,
	"build": true, "target": true, "vendor": true, "__pycache__": true, ".tox": true, ".mypy_cache": true,
	".pytest_cache": true, ".next": true}

// dbPlanDomainHeadingRe is _DOMAIN_HEADING_RE (IGNORECASE | MULTILINE; \s is str.isspace()).
var dbPlanDomainHeadingRe = pyx.LazyRe(`(?im)^#{1,3}` + dbEffectUWS + `+.*\b(test|tests|testing|frontend|backend|ui|css|sql|` +
	`database|db|migration|docker|kubernetes|k8s|ci|cd|deploy|infra|terraform|mobile|ios|android|` +
	`api|graphql|docs|documentation|python|typescript|rust|go|golang|scripts)\b`)

// dbPlanDomainHits is _DOMAIN_HEADING_RE.findall(text) (text read in universal-newline mode).
func dbPlanDomainHits(text string) []string {
	var hits []string
	for _, m := range dbPlanDomainHeadingRe().FindAllStringSubmatchIndex(text, -1) {
		s, e := m[2], m[3]
		// Python's \b is Unicode-aware: a non-ASCII letter or digit next to the word is no boundary.
		if s > 0 {
			if r, _ := utf8.DecodeLastRuneInString(text[:s]); r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
				pyx.PtQFail("db_plan_domain_heading_unicode_boundary")
			}
		}
		if e < len(text) {
			if r, _ := utf8.DecodeRuneInString(text[e:]); r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
				pyx.PtQFail("db_plan_domain_heading_unicode_boundary")
			}
		}
		hits = append(hits, text[s:e])
	}
	return hits
}

// dbPlanAuditMonorepo is audit_monorepo_claude_md(components, facade).
func dbPlanAuditMonorepo(c *dbcore.DbCtx, comps pyx.JsonObj) []dbPlanFinding {
	type file struct {
		path   string
		tokens int64
	}
	var stack []file
	seenReal := map[string]bool{}
	keys := make([]string, 0, len(comps))
	for _, kv := range comps {
		keys = append(keys, kv.K)
	}
	sort.Strings(keys)
	for _, k := range keys {
		info, ok := pyx.PtQGet(comps, k, nil).(pyx.JsonObj)
		if !strings.HasPrefix(k, "claude_md") || !ok || !pyx.PtQTruthy(pyx.PtQGet(info, "exists", nil)) {
			continue
		}
		raw := pyx.PtQGet(info, "path", "")
		path := ""
		if pyx.PtQTruthy(raw) {
			s, isStr := raw.(string)
			if !isStr {
				dbPlanThrow("TypeError") // Path(<non-str>)
			}
			path = s
			seenReal[dbPlanResolve(settingspkg.SsStructPathlib(s))] = true
		}
		stack = append(stack, file{path, dbPlanIntOr(pyx.PtQGet(info, "tokens", int64(0)))})
	}
	if c.Env.Cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	nested := dbPlanScanNested(c.Env.Cwd, seenReal)
	var ancestor, total int64
	for _, f := range stack {
		ancestor += f.tokens
	}
	total = ancestor
	for _, n := range nested {
		total += n
	}
	allFiles := len(stack) + len(nested)

	var headings []string
	for _, f := range stack {
		if f.tokens < 2500 || f.path == "" || !settingspkg.SsStructIsFile(f.path) {
			continue
		}
		text, ok := settingspkg.SsStructReadText(f.path)
		if !ok {
			continue
		}
		hits := dbPlanDomainHits(text)
		if len(hits) >= 2 {
			set := map[string]bool{}
			var uniq []string
			for _, h := range hits {
				l := settingspkg.SsStructLower(h)
				if !set[l] {
					set[l] = true
					uniq = append(uniq, l)
				}
			}
			sort.Strings(uniq)
			headings = append(headings, uniq...)
		}
	}
	isStack := allFiles >= 3 || (len(stack) >= 2 && ancestor >= 3000)
	if !isStack && len(headings) == 0 {
		return nil
	}
	hasExcludes := false
	if l, ok := dbPlanResolveSettings(c, "claudeMdExcludes", nil).([]any); ok && len(l) > 0 {
		hasExcludes = true
	}
	excludeClause := ""
	if !hasExcludes {
		excludeClause = " For unrelated monorepo packages or vendor trees, add `\"claudeMdExcludes\"` globs " +
			"(for example `[\"**/packages/legacy-*/**\"]`) to `.claude/settings.local.json` " +
			"(managed policy files cannot be excluded)."
	}
	domainClause := ""
	if len(headings) > 0 {
		domainClause = " Detected domain-scoped sections (" + strings.Join(headings[:min(5, len(headings))], ", ") +
			") that can load lazily."
	}
	n := strconv.Itoa(allFiles)
	return []dbPlanFinding{{"medium",
		"**Scope monorepo CLAUDE.md stack (" + n + " files)**: " +
			"Claude Code concatenates ancestor `CLAUDE.md` files on every turn, and nested package " +
			"files add further overhead as you traverse the repo." + domainClause + "\n" +
			"  Move path-specific instructions into `.claude/rules/<topic>.md` with `paths:` YAML " +
			"frontmatter so they stay at 0 tokens until matching files are touched." + excludeClause}}
}

// dbPlanIntOr is int(v or 0) for a component value.
func dbPlanIntOr(v any) int64 {
	if !pyx.PtQTruthy(v) {
		return 0
	}
	n, ok := dbcore.DbPricingIntStrict(v)
	if !ok {
		dbPlanThrow("TypeError")
	}
	return n
}

// dbPlanScanNested is _scan_nested_claude_md(cwd, facade, existing_real): token counts of
// nested package CLAUDE.md files (depth <= 3, <= 200 directories).
func dbPlanScanNested(cwd string, existing map[string]bool) []int64 {
	type item struct {
		dir   string
		depth int
	}
	var found []int64
	visited := 0
	queue := []item{{cwd, 0}}
	for len(queue) > 0 && visited < 200 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth > 3 {
			continue
		}
		visited++
		names, ok := settingspkg.SsStructListDir(cur.dir)
		if !ok {
			continue
		}
		sort.SliceStable(names, func(i, j int) bool { return dbPlanPathLess(names[i], names[j]) })
		for _, name := range names {
			child := filepath.Join(cur.dir, name)
			if !settingspkg.SsStructIsDir(child) || settingspkg.SsStructIsLink(child) {
				continue
			}
			if dbPlanSkipWalkDirs[name] || (strings.HasPrefix(name, ".") && name != ".claude") {
				continue
			}
			if cur.depth < 3 {
				queue = append(queue, item{child, cur.depth + 1})
			}
			for _, cand := range []string{filepath.Join(child, "CLAUDE.md"), filepath.Join(child, ".claude", "CLAUDE.md")} {
				if !settingspkg.SsStructIsFile(cand) {
					continue
				}
				real := dbPlanResolve(cand)
				if existing[real] {
					continue
				}
				existing[real] = true
				found = append(found, settingspkg.SsStructTokensFromFile(cand))
			}
		}
	}
	return found
}

// dbPlanAuditOutputStyle is audit_output_style(facade, trends).
func dbPlanAuditOutputStyle(c *dbcore.DbCtx, trends any) []dbPlanFinding {
	if raw, ok := dbPlanResolveSettings(c, "outputStyle", nil).(string); ok {
		cleaned := settingspkg.SsStructLower(pyx.StripSpace(raw))
		for _, tok := range []string{"concise", "terse", "brief", "minimal"} {
			if cleaned != "" && strings.Contains(cleaned, tok) {
				return nil
			}
		}
	}
	count := dbPlanVerbosityNudges(c, trends)
	if count < 5 {
		return nil
	}
	n := strconv.FormatInt(count, 10)
	return []dbPlanFinding{{"quick",
		"**Switch to a concise `outputStyle` (" + n + " verbosity nudges in 30d)**: " +
			"Token Optimizer's `verbosity-steer` hook fired frequently because responses stayed verbose " +
			"as context filled, adding per-turn `UserPromptSubmit` nudge tokens.\n" +
			"  Set `\"outputStyle\": \"Concise\"` (capital C) in `~/.claude/settings.json` " +
			"(or run `/output-style concise`). Native output styles live in the cached system prompt " +
			"with zero per-turn injection overhead, and Token Optimizer automatically suppresses " +
			"`verbosity-steer` nudges while a concise output style is active."}}
}

// dbPlanPyInt is isinstance(v, int) (bool included) and its value.
func dbPlanPyInt(v any) (int64, bool) {
	if b, ok := v.(bool); ok {
		if b {
			return 1, true
		}
		return 0, true
	}
	n, ok := pyx.PtQNumOf(v)
	if !ok || n.IsF {
		return 0, false
	}
	return n.I, true
}

// dbPlanVerbosityNudges is count_recent_verbosity_nudges(facade, trends, days=30).
func dbPlanVerbosityNudges(c *dbcore.DbCtx, trends any) int64 {
	if t, ok := trends.(pyx.JsonObj); ok {
		if n, ok := dbPlanPyInt(pyx.PtQGet(t, "verbosity_steer_count", nil)); ok {
			return max(0, n)
		}
		if nudges, ok := pyx.PtQGet(t, "nudges", nil).(pyx.JsonObj); ok {
			if n, ok := dbPlanPyInt(pyx.PtQGet(nudges, "verbosity_steer", nil)); ok {
				return max(0, n)
			}
		}
	}
	if !settingspkg.SsStructIsFile(c.TrendsDB) {
		return 0
	}
	cutoff := c.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02T15:04:05")
	db, err := c.DB()
	if err != nil {
		return 0
	}
	row, err := db.QueryRow("SELECT COUNT(*) FROM savings_events WHERE event_type = 'verbosity_steer' AND timestamp >= ?", cutoff)
	if err != nil || row == nil || row[0] == nil {
		return 0
	}
	n, _ := row[0].(int64)
	return n
}

// ---- transcript_product ---------------------------------------------------------------------

// DbPlanProductCheck is the part of transcript_product.scan's result the messages read.
type DbPlanProductCheck struct {
	atCap      any // nil (None) or bool
	basis      string
	incomplete bool
	unused     []dbPlanConnector
	Obj        pyx.JsonObj `json:"-"` // the whole dict, as `quick --json` prints it
}

type dbPlanConnector struct {
	server                    string
	tool, instruction, tokens int64
}

// dbPlanScanAbort is an OSError / ValueError / TypeError escaping scan: from_facade's except.
type dbPlanScanAbort struct{}

// DbPlanProductFromFacade is transcript_product.from_facade(facade, days=30). The scan reads
// every transcript of the last 30 days and both plan and coach ask for it, so one build runs
// it once; each caller gets its own copy.
func DbPlanProductFromFacade(c *dbcore.DbCtx) DbPlanProductCheck {
	const key = "transcript_product"
	v, ok := c.MemoStore[key].(DbPlanProductCheck)
	if !ok {
		v = dbPlanProductCompute(c)
		if c.MemoStore == nil {
			c.MemoStore = map[string]any{}
		}
		c.MemoStore[key] = v
	}
	v.unused = slices.Clone(v.unused)
	v.Obj, _ = dbcore.DbCopy(v.Obj).(pyx.JsonObj)
	return v
}

func dbPlanProductCompute(c *dbcore.DbCtx) (check DbPlanProductCheck) {
	var budget any
	if v := c.Getenv("SLASH_COMMAND_TOOL_CHAR_BUDGET"); v != "" {
		budget = v
	} else {
		if sv, ok := dbPlanLoadJSON(filepath.Join(c.ClaudeDir, "settings.json")); ok {
			if sd, ok := sv.(pyx.JsonObj); ok {
				envV := pyx.PtQGet(sd, "env", nil)
				if !pyx.PtQTruthy(envV) {
					budget = nil
				} else if ed, ok := envV.(pyx.JsonObj); ok {
					budget = pyx.PtQGet(ed, "SLASH_COMMAND_TOOL_CHAR_BUDGET", nil)
				}
			}
		}
	}
	if _, aborted := platform.CatchAs[dbPlanScanAbort](func() {
		e := dbDetectColEnv(c)
		var paths []string
		for _, f := range collect.ColFindAllJSONLDays(e, 30) {
			paths = append(paths, f.Path)
		}
		check = dbPlanProductScan(c, paths, budget, 30)
	}); aborted {
		return DbPlanProductCheck{atCap: nil, incomplete: true, Obj: pyx.JsonObj{
			{K: "listing", V: pyx.JsonObj{{K: "at_cap", V: nil}}}, {K: "unused_connectors", V: []any{}}, {K: "incomplete", V: true}}}
	}
	return check
}

// dbPlanServer is transcript_product._server(name) ("" = None).
func dbPlanServer(name any) string {
	s, ok := name.(string)
	if !ok || !strings.HasPrefix(s, "mcp__") {
		return ""
	}
	parts := strings.SplitN(s, "__", 3)
	if len(parts) == 3 && parts[1] != "" {
		return parts[1]
	}
	return ""
}

// dbPlanNormalize is _normalize(name): re.sub(r'[^A-Za-z0-9_-]', '_', name).
func dbPlanNormalize(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// dbPlanStamp is _time(value) as UTC microseconds; ok=false is None.
func dbPlanStamp(v any) (int64, bool) {
	s, ok := v.(string)
	if !ok {
		return 0, false
	}
	d, ok := ledger.ColTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
	if !ok {
		return 0, false
	}
	if d.Aware {
		return d.UtcUS(), true
	}
	return d.WallUS, true
}

// dbPlanIter is `for x in (v or [])` for a JSON value: a list, the chars of a str or the
// keys of a dict; anything else raises TypeError (the scan's abort).
func dbPlanIter(v any) []any {
	if !pyx.PtQTruthy(v) {
		return nil
	}
	switch x := v.(type) {
	case []any:
		return x
	case string:
		out := make([]any, 0, len(x))
		for _, r := range x {
			out = append(out, string(r))
		}
		return out
	case pyx.JsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out
	}
	panic(dbPlanScanAbort{})
}

type dbPlanListing struct {
	size    int64
	count   int64
	countOK bool // count is int(skillCount)
}

// dbPlanProductScan is transcript_product.scan(paths, budget, days) through its reader loop.
// Each transcript is reduced to what it holds (dbPlanProductX, cached per file and read in
// parallel); the windows and the cross-file call dedupe apply when they are merged, in the
// order the reader loop met the records.
func dbPlanProductScan(c *dbcore.DbCtx, paths []string, budget any, days int) DbPlanProductCheck {
	nowUS := c.Now().UTC().UnixMicro()
	cutoff := nowUS - int64(days)*86_400_000_000
	week := nowUS - 7*86_400_000_000
	inWeek := func(t int64) bool { return week <= t && t <= nowUS }
	var listing []dbPlanListing
	samples := map[string][][2]int64{}
	used := map[string]bool{}
	seenCalls := map[string]bool{}
	incomplete := false
	groups := make([][]string, len(paths))
	var all []string
	for i, path := range paths {
		dir := filepath.Join(filepath.Dir(path), dbPlanStem(filepath.Base(path)), "subagents")
		groups[i] = append([]string{path}, dbPlanGlob(dir, ".jsonl")...)
		all = append(all, groups[i]...)
	}
	extracted := dbPlanProductExtractAll(transcript.CacheRoot(c.SnapshotDir), all)
	next := 0
	for _, files := range groups {
		tools, instructions := map[string]int64{}, map[string]int64{}
		haveListing := false
		for i := range files {
			x := extracted[next]
			next++
			main := i == 0
			if !x.OK {
				incomplete = true
				continue
			}
			for _, r := range x.Recs {
				switch r.Kind {
				case dbPlanXListing:
					if main && !haveListing && inWeek(r.T) {
						listing = append(listing, dbPlanListing{r.Size, r.Count, r.CountOK})
						haveListing = true
					}
				case dbPlanXDeferred, dbPlanXInstructions:
					if !main || !inWeek(r.T) {
						continue
					}
					if r.Fail == dbPlanXAbort {
						panic(dbPlanScanAbort{})
					}
					target := instructions
					if r.Kind == dbPlanXDeferred {
						target = tools
					}
					for _, n := range r.Removed {
						delete(target, n)
					}
					for _, s := range r.Set {
						target[s.Name] = s.Len
					}
					if r.Mismatch {
						incomplete = true
					}
				case dbPlanXCall:
					if r.HasT && !(cutoff <= r.T && r.T <= nowUS) {
						continue
					}
					switch r.Fail {
					case dbPlanXAbort:
						panic(dbPlanScanAbort{}) // unhashable
					case dbPlanXQFail:
						pyx.PtQFail("db_plan_product_call_id_type")
					}
					if r.ID == "" || !seenCalls[r.ID] {
						used[dbPlanNormalize(r.Server)] = true
					}
					if r.ID != "" {
						seenCalls[r.ID] = true
					}
				case dbPlanXBadLine:
					incomplete = true
				}
			}
		}
		session := map[string]*[2]int64{}
		var order []string
		add := func(k string, i int, n int64) {
			s, ok := session[k]
			if !ok {
				s = &[2]int64{}
				session[k] = s
				order = append(order, k)
			}
			s[i] += n
		}
		for name, size := range tools {
			if server := dbPlanServer(name); server != "" {
				add(dbPlanNormalize(server), 0, size)
			}
		}
		for name, size := range instructions {
			add(dbPlanNormalize(name), 1, size)
		}
		for _, k := range order {
			samples[k] = append(samples[k], *session[k])
		}
	}

	out := DbPlanProductCheck{incomplete: incomplete}
	var median int64
	hasMedian := len(listing) > 0
	if hasMedian {
		sizes := make([]int64, len(listing))
		for i, l := range listing {
			sizes[i] = l.size
		}
		median = dbPlanMedian(sizes)
	}
	b, hasBudget := dbPlanBudget(budget)
	switch {
	case hasMedian && hasBudget:
		out.atCap = float64(median) >= float64(b)*.98
		out.basis = "configured budget"
	default:
		out.basis = "unknown"
	}
	if out.atCap == nil && hasMedian && median != 0 {
		var counts []int64
		for _, l := range listing {
			d := l.size - median
			if d < 0 {
				d = -d
			}
			if n := l.count; l.countOK && float64(d) <= float64(median)*.01 && n > 0 {
				counts = append(counts, n)
			}
		}
		if len(counts) >= 5 {
			lo, hi := counts[0], counts[0]
			for _, n := range counts {
				lo, hi = min(lo, n), max(hi, n)
			}
			if float64(hi) >= float64(lo)*1.1 {
				out.atCap, out.basis = true, "observed plateau"
			}
		}
	}
	connectors := []any{}
	if !incomplete {
		var servers []string
		for s := range samples {
			if !used[s] {
				servers = append(servers, s)
			}
		}
		sort.Strings(servers)
		for _, s := range servers {
			rows := samples[s]
			tool, instr := make([]int64, len(rows)), make([]int64, len(rows))
			for i, r := range rows {
				tool[i], instr[i] = r[0], r[1]
			}
			t, in := dbPlanMedian(tool), dbPlanMedian(instr)
			out.unused = append(out.unused, dbPlanConnector{s, t, in, pyFloorDiv(t+in, 4)})
			connectors = append(connectors, pyx.JsonObj{{K: "server", V: s}, {K: "tool_chars", V: t}, {K: "instruction_chars", V: in},
				{K: "estimated_tokens_per_call", V: pyFloorDiv(t+in, 4)}, {K: "sessions", V: int64(len(rows))}})
		}
	}
	var medianChars, budgetChars any
	if hasMedian {
		medianChars = median
	}
	if hasBudget {
		budgetChars = b
	}
	out.Obj = pyx.JsonObj{{K: "listing", V: pyx.JsonObj{{K: "median_chars", V: medianChars}, {K: "samples", V: int64(len(listing))},
		{K: "budget_chars", V: budgetChars}, {K: "at_cap", V: out.atCap}, {K: "basis", V: out.basis}}},
		{K: "unused_connectors", V: connectors}, {K: "incomplete", V: incomplete}}
	return out
}

// pyFloorDiv is a // b for b > 0.
func pyFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) {
		q--
	}
	return q
}

// dbPlanMedian is int(statistics.median(values)) for ints.
func dbPlanMedian(values []int64) int64 {
	s := append([]int64(nil), values...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return pyx.TruncInt(float64(s[n/2-1]+s[n/2]) / 2)
}

// dbPlanBudget is `int(budget)`, None when it raises or is <= 0.
func dbPlanBudget(v any) (int64, bool) {
	n, ok := dbcore.DbPricingIntStrict(v)
	if !ok || n <= 0 {
		return 0, false
	}
	return n, true
}

var dbPlanProductTags = [][]byte{[]byte(`"tool_use"`), []byte(`"skill_listing"`),
	[]byte(`"deferred_tools_delta"`), []byte(`"mcp_instructions_delta"`)}

// dbPlanTagUnder is the offset of the first '_' in each tag: dbPlanTagged jumps
// from one '_' of the line to the next and checks only the tags that could
// hold it there. Every tag has one (checked at start-up).
var dbPlanTagUnder = func() []int {
	out := make([]int, len(dbPlanProductTags))
	for i, t := range dbPlanProductTags {
		out[i] = bytes.IndexByte(t, '_')
		if out[i] < 0 {
			panic("dbPlanProductTags: every tag needs a '_' (dbPlanTagged anchors on it)")
		}
	}
	return out
}()

// dbPlanAny copies a small decoded value out of the parser (which reuses its memory) in the
// shapes the scan's helpers take: nil, bool, string, json.Number, []any and pyx.JsonObj.
func dbPlanAny(v pyx.Val) any {
	switch pyx.Jkind(v) {
	case 0, 'n':
		return nil
	case 't':
		return true
	case 'f':
		return false
	case '"':
		return pyx.StrVal(v)
	case '0':
		return json.Number(v.MarshalTo(nil))
	case '[':
		arr := pyx.Items(v)
		out := make([]any, len(arr))
		for i, it := range arr {
			out[i] = dbPlanAny(it)
		}
		return out
	}
	o, _ := v.Object()
	out := make(pyx.JsonObj, 0, o.Len())
	pos := map[string]int{}
	o.Visit(func(k []byte, item *fastjson.Value) {
		key := string(k)
		if at, dup := pos[key]; dup {
			out[at].V = dbPlanAny(item) // json.loads keeps the last value
			return
		}
		pos[key] = len(out)
		out = append(out, pyx.JsonKV{K: key, V: dbPlanAny(item)})
	})
	return out
}

// dbPlanProductFile reads one transcript and hands each tagged dict record to fn. Only lines
// holding one of the tags are decoded (UTF-8 with errors="replace", lone surrogate escapes
// as their stand-ins). ok=false is an error opening or reading the file; a line that does
// not parse marks the scan incomplete. buf is reused between files.
func dbPlanProductFile(path string, p *fastjson.Parser, buf []byte, fn func(pyx.Val), incomplete *bool) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return buf, false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return buf, false
	}
	br := bufio.NewReaderSize(f, 1<<20)
	var sm pyx.SurMasker
	for {
		buf = buf[:0]
		var rerr error
		for {
			chunk, err := br.ReadSlice('\n')
			buf = append(buf, chunk...)
			if err != bufio.ErrBufferFull {
				rerr = err
				break
			}
		}
		if rerr != nil && rerr != io.EOF {
			return buf, false // error while reading
		}
		if len(buf) == 0 {
			break
		}
		body := buf
		if n := len(body); n >= 2 && body[n-2] == '\r' && body[n-1] == '\n' {
			body = body[:n-2]
		}
		if dbPlanTagged(body) {
			if bytes.IndexByte(body, '\r') >= 0 {
				pyx.PtQFail("db_plan_product_carriage_return") // universal newlines would split the line
			}
			if !utf8.Valid(body) {
				body = []byte(pyx.CmDecodeUTF8Replace(body))
			}
			line, ok := sm.Line(body)
			if !ok {
				*incomplete = true // stand-ins would be ambiguous in this file
			} else if v, err := p.ParseBytes(line); err != nil {
				*incomplete = true
			} else if pyx.IsObj(v) {
				fn(v)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	return buf, true
}

// dbPlanTagged says whether b contains one of dbPlanProductTags (the same answer
// as a bytes.Contains per tag). One pass: the tags all start with '"', the most
// common byte of a JSON line, so a per-tag search stops at every quote (about
// 250 MB/s on real transcripts); '_' is rare and found with IndexByte, and the
// pass runs at several GB/s.
func dbPlanTagged(b []byte) bool {
	for i := 0; ; i++ {
		k := bytes.IndexByte(b[i:], '_')
		if k < 0 {
			return false
		}
		i += k
		for n, t := range dbPlanProductTags {
			s := i - dbPlanTagUnder[n]
			if s >= 0 && s+len(t) <= len(b) && b[s] == '"' && bytes.Equal(b[s:s+len(t)], t) {
				return true
			}
		}
	}
}

// DbPlanListingMessage is transcript_product.listing_message(check).
func DbPlanListingMessage(p DbPlanProductCheck) string {
	if v, ok := p.atCap.(bool); ok && v {
		prefix := "Skill listing is at its character budget. "
		if p.basis == "observed plateau" {
			prefix = "Skill listing appears at its budget (stable listing despite changing skill counts). "
		}
		return prefix + "Archiving skills frees ~0 tokens while the cap holds; " +
			"lower SLASH_COMMAND_TOOL_CHAR_BUDGET for shorter descriptions and weaker triggering."
	}
	if p.atCap == nil {
		return "Skill-list savings unknown: the effective character budget or transcript listing was not observed."
	}
	return "Skill listing is below the observed character budget; archive savings require a before/after measurement."
}

// DbPlanConnectorMessage is transcript_product.connector_message(check).
func DbPlanConnectorMessage(p DbPlanProductCheck) string {
	if p.incomplete {
		return "Unused connectors unknown: some transcript records could not be read."
	}
	if len(p.unused) == 0 {
		return "No observed connector qualifies as unused in readable transcripts from the last 30 days."
	}
	parts := make([]string, len(p.unused))
	for i, r := range p.unused {
		parts[i] = r.server + ": ~" + strconv.FormatInt(r.tokens, 10) + " tokens per call (" +
			strconv.FormatInt(r.tool, 10) + " tool chars, " + strconv.FormatInt(r.instruction, 10) + " instruction chars)"
	}
	return "No calls in the last 30 days (observed transcripts; median prefix in recent sessions where present): " +
		strings.Join(parts, "; ")
}

// dbPlanSkillRecommendations is transcript_product.skill_recommendations(facade, components,
// trends, 'counting Skill calls and slash commands').
func dbPlanSkillRecommendations(comps pyx.JsonObj, trends any) []string {
	var names []string
	t := pyx.JsonObj{}
	if pyx.PtQTruthy(trends) {
		d, ok := trends.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_plan_trends_not_dict")
		}
		t = d
	}
	skills := dbPlanDictGet(t, "skills")
	never := pyx.PtQGet(skills, "never_used", []any{})
	list, ok := never.([]any)
	if !ok {
		pyx.PtQFail("db_plan_never_used_not_list")
	}
	for _, n := range list {
		if !DbPlanIsOwnToolSkill(n) {
			names = append(names, dbPlanStr(n))
		}
	}
	sort.Strings(names)
	if len(names) < 2 {
		if pyx.PtQTruthy(trends) {
			return nil
		}
		if dbPlanIntGet(dbPlanDictGet(comps, "skills"), "count", 0) <= 10 {
			return nil
		}
	}
	display := "Review installed skills."
	if len(names) > 0 {
		shown := make([]string, 0, 8)
		for i, n := range names {
			if i == 8 {
				break
			}
			shown = append(shown, ledger.ColStripANSI(n))
		}
		display = strings.Join(shown, ", ")
	}
	return []string{"Review skills not invoked (counting Skill calls and slash commands): " + display + dbPlanSkillSlimClause +
		"  Archive (harder step) only skills you no longer need. Measure the resulting listing change."}
}
