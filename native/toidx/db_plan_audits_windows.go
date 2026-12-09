//go:build windows

package main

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
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/valyala/fastjson"
)

// ---- Python exceptions ----------------------------------------------------------------

// dbPlanRaise is a Python exception on its way to an `except Exception`.
type dbPlanRaise struct{ what string }

func dbPlanThrow(what string) { panic(dbPlanRaise{what}) }

// dbPlanTry runs fn; true when a Python exception escaped it.
func dbPlanTry(fn func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbPlanRaise); ok {
				raised = true
				return
			}
			panic(r)
		}
	}()
	fn()
	return false
}

// ---- small Python helpers ---------------------------------------------------------------

// dbPlanResolveSettings is lifecycle._resolve_settings_value(key, default).
func dbPlanResolveSettings(c *dbCtx, key string, def any) any {
	for _, p := range c.Env.settingsEnvPaths() {
		loaded := c.Env.loadSettingsFile(p)
		if loaded == nil {
			continue
		}
		if v, has := pyObjGet(loaded, key); has {
			return v
		}
	}
	return def
}

// dbPlanStr is str(v) / an f-string field for a JSON scalar.
func dbPlanStr(v any) string {
	switch v.(type) {
	case []any, pyObj, map[string]any, []string:
		ptQFail("db_plan_str_of_container") // repr() of a list or dict
	}
	return ptQStr(v)
}

// dbPlanLoadJSON is json.loads(Path(p).read_text(encoding="utf-8")): ok=false where Python
// raises OSError or ValueError (a BOM, bad UTF-8, bad JSON).
func dbPlanLoadJSON(p string) (any, bool) {
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		if errors.Is(err, errPyJSONUnsure) {
			ptQFail("db_plan_json")
		}
		return nil, false
	}
	return v, true
}

// dbPlanPathLess is Path ordering on Windows (case-folded parts).
func dbPlanPathLess(a, b string) bool { return ssStructLower(a) < ssStructLower(b) }

// dbPlanResolve is Path(p).resolve() (non-strict), compared case-insensitively.
func dbPlanResolve(p string) string {
	if r, ok := ptResolveExisting(p); ok {
		return ssStructLower(r)
	}
	if a, err := filepath.Abs(p); err == nil {
		return ssStructLower(a)
	}
	return ssStructLower(p)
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
	names, ok := ssStructListDir(dir)
	if !ok {
		return nil
	}
	var out []string
	for _, n := range names {
		if strings.HasSuffix(ssStructLower(n), suffix) {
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

// dbPlanIsOwnToolSkill is audit._is_own_tool_skill(name).
func dbPlanIsOwnToolSkill(name any) bool {
	if !ptQTruthy(name) {
		return false
	}
	n := ssStructLower(pyStrip(dbPlanStr(name)))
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
func dbPlanAppendClaudeRecommendations(c *dbCtx, comps pyObj, trends any, b *dbPlanBuckets) {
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
func dbPlanAuditEffort(c *dbCtx, comps pyObj) []dbPlanFinding {
	var out []dbPlanFinding
	var effort any
	if sl, _ := pyObjGet(comps, "settings_local"); ptQTruthy(sl) {
		d, ok := sl.(pyObj)
		if !ok {
			dbPlanThrow("AttributeError")
		}
		effort = ptQGet(d, "effortLevel", nil)
	}
	if effort == nil {
		effort = dbPlanResolveSettings(c, "effortLevel", nil)
	}
	if ptQTruthy(effort) {
		low := ssStructLower(pyStrip(ptQEnvStr(effort))) // a repr never names a level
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
	if env, ok := c.Env.resolveFeatureEnv("CLAUDE_CODE_EFFORT_LEVEL"); ok && env != "" {
		low := ssStructLower(pyStrip(env))
		if dbPlanHighEffort[low] {
			out = append(out, dbPlanFinding{"quick",
				"**Review `CLAUDE_CODE_EFFORT_LEVEL=" + low + "`**: " +
					"This environment variable overrides `settings.json` globally for every session. " +
					"Defaulting to `" + low + "` multiplies thinking-token usage on simple turns and " +
					"depletes your weekly subscription quota faster. Advisory only (never auto-downgraded): " +
					"unset `CLAUDE_CODE_EFFORT_LEVEL` or set it to `medium`/`high` and use `/effort` per task."})
		}
	}
	if c.Env.cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	type agent struct{ name, level string }
	var high []agent
	for _, ag := range dbPlanScanAgents(c) {
		lvl := ""
		switch e := ag.fm["effort"].(type) {
		case string:
			lvl = ssStructLower(pyStrip(e))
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
			ptQFail("db_plan_agent_name_list") // str(list) is its repr
		}
	}
	if raw == "" {
		raw = a.stem
	}
	name := pyStrip(colStripANSI(raw))
	if p, ok := strings.CutPrefix(a.source, "plugin:"); ok {
		return p + ":" + name
	}
	return name
}

// dbPlanScanAgents is _scan_claude_agents(facade, cwd=None).
func dbPlanScanAgents(c *dbCtx) []dbPlanAgent {
	type root struct{ source, dir string }
	claude := c.Env.claudeDir
	roots := []root{{"global", filepath.Join(claude, "agents")}, {"project", filepath.Join(c.Env.cwd, ".claude", "agents")}}
	registry := filepath.Join(claude, "plugins", "installed_plugins.json")
	if ssStructIsFile(registry) {
		func() { // try: ... except Exception: pass
			regV, ok := dbPlanLoadJSON(registry)
			if !ok {
				return
			}
			reg, ok := regV.(pyObj)
			if !ok {
				return // .get on a non-dict
			}
			plugins := ptQGet(reg, "plugins", nil)
			var enabled any
			hasEnabled := false
			settings := filepath.Join(claude, "settings.json")
			if ssStructIsFile(settings) {
				if sv, ok := dbPlanLoadJSON(settings); ok {
					if sd, ok := sv.(pyObj); ok {
						enabled = ptQGet(sd, "enabledPlugins", nil)
						hasEnabled = enabled != nil
					}
				}
			}
			pl, ok := plugins.(pyObj)
			if !ok {
				return
			}
			for _, kv := range pl {
				installs, ok := kv.v.([]any)
				if !ok {
					continue
				}
				if hasEnabled {
					ed, ok := enabled.(pyObj)
					if !ok {
						return // .get on a non-dict: AttributeError
					}
					if !ptQTruthy(ptQGet(ed, kv.k, false)) {
						continue
					}
				}
				name := strings.SplitN(kv.k, "@", 2)[0]
				if name == "" {
					name = kv.k
				}
				for _, inst := range installs {
					raw := ""
					if d, ok := inst.(pyObj); ok {
						if v := ptQGet(d, "installPath", nil); ptQTruthy(v) {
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
					p := ssStructPathlib(raw)
					if filepath.IsAbs(p) && ssStructIsDir(filepath.Join(p, "agents")) {
						roots = append(roots, root{"plugin:" + name, filepath.Join(p, "agents")})
					}
				}
			}
		}()
	}
	var agents []dbPlanAgent
	seen := map[string]bool{}
	for _, r := range roots {
		if !ssStructIsDir(r.dir) {
			continue
		}
		for _, md := range dbPlanGlob(r.dir, ".md") {
			if !ssStructIsFile(md) {
				continue
			}
			key := dbPlanResolve(md)
			if seen[key] {
				continue
			}
			seen[key] = true
			text, ok := ssStructReadText(md)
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
	lines := pySplitlines(strings.TrimLeft(text, string(rune(0xFEFF))))
	if len(lines) == 0 || pyStrip(lines[0]) != "---" {
		return data
	}
	end := -1
	for i := 1; i < len(lines); i++ {
		if pyStrip(lines[i]) == "---" {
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
		stripped := pyStrip(raw)
		if stripped == "" || strings.HasPrefix(stripped, "#") {
			continue
		}
		if (raw[0] == ' ' || raw[0] == '\t') && hasCurrent {
			if strings.HasPrefix(stripped, "-") {
				item := unquote(pyStrip(stripped[1:]))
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
		key, val := pyStrip(raw[:i]), pyStrip(raw[i+1:])
		if key == "" {
			hasCurrent = false
			continue
		}
		current, hasCurrent = key, true
		switch {
		case val == "":
			data[key] = ""
		case strings.HasPrefix(val, "[") && strings.HasSuffix(val, "]") && len(val) >= 2:
			inner := pyStrip(val[1 : len(val)-1])
			items := []string{}
			if inner != "" {
				for _, p := range strings.Split(inner, ",") {
					if s := unquote(pyStrip(p)); s != "" {
						items = append(items, s)
					}
				}
			}
			data[key] = items
		default:
			if j := strings.Index(val, " #"); j >= 0 {
				val = pyStrip(val[:j])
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
var dbPlanDomainHeadingRe = regexp.MustCompile(`(?im)^#{1,3}` + dbEffectUWS + `+.*\b(test|tests|testing|frontend|backend|ui|css|sql|` +
	`database|db|migration|docker|kubernetes|k8s|ci|cd|deploy|infra|terraform|mobile|ios|android|` +
	`api|graphql|docs|documentation|python|typescript|rust|go|golang|scripts)\b`)

// dbPlanDomainHits is _DOMAIN_HEADING_RE.findall(text) (text read in universal-newline mode).
func dbPlanDomainHits(text string) []string {
	var hits []string
	for _, m := range dbPlanDomainHeadingRe.FindAllStringSubmatchIndex(text, -1) {
		s, e := m[2], m[3]
		// Python's \b is Unicode-aware: a non-ASCII letter or digit next to the word is no boundary.
		if s > 0 {
			if r, _ := utf8.DecodeLastRuneInString(text[:s]); r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_') {
				ptQFail("db_plan_domain_heading_unicode_boundary")
			}
		}
		if e < len(text) {
			if r, _ := utf8.DecodeRuneInString(text[e:]); r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
				ptQFail("db_plan_domain_heading_unicode_boundary")
			}
		}
		hits = append(hits, text[s:e])
	}
	return hits
}

// dbPlanAuditMonorepo is audit_monorepo_claude_md(components, facade).
func dbPlanAuditMonorepo(c *dbCtx, comps pyObj) []dbPlanFinding {
	type file struct {
		path   string
		tokens int64
	}
	var stack []file
	seenReal := map[string]bool{}
	keys := make([]string, 0, len(comps))
	for _, kv := range comps {
		keys = append(keys, kv.k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		info, ok := ptQGet(comps, k, nil).(pyObj)
		if !strings.HasPrefix(k, "claude_md") || !ok || !ptQTruthy(ptQGet(info, "exists", nil)) {
			continue
		}
		raw := ptQGet(info, "path", "")
		path := ""
		if ptQTruthy(raw) {
			s, isStr := raw.(string)
			if !isStr {
				dbPlanThrow("TypeError") // Path(<non-str>)
			}
			path = s
			seenReal[dbPlanResolve(ssStructPathlib(s))] = true
		}
		stack = append(stack, file{path, dbPlanIntOr(ptQGet(info, "tokens", int64(0)))})
	}
	if c.Env.cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	nested := dbPlanScanNested(c.Env.cwd, seenReal)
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
		if f.tokens < 2500 || f.path == "" || !ssStructIsFile(f.path) {
			continue
		}
		text, ok := ssStructReadText(f.path)
		if !ok {
			continue
		}
		hits := dbPlanDomainHits(text)
		if len(hits) >= 2 {
			set := map[string]bool{}
			var uniq []string
			for _, h := range hits {
				l := ssStructLower(h)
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
	if !ptQTruthy(v) {
		return 0
	}
	n, ok := dbPricingIntStrict(v)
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
		names, ok := ssStructListDir(cur.dir)
		if !ok {
			continue
		}
		sort.SliceStable(names, func(i, j int) bool { return dbPlanPathLess(names[i], names[j]) })
		for _, name := range names {
			child := filepath.Join(cur.dir, name)
			if !ssStructIsDir(child) || ssStructIsLink(child) {
				continue
			}
			if dbPlanSkipWalkDirs[name] || (strings.HasPrefix(name, ".") && name != ".claude") {
				continue
			}
			if cur.depth < 3 {
				queue = append(queue, item{child, cur.depth + 1})
			}
			for _, cand := range []string{filepath.Join(child, "CLAUDE.md"), filepath.Join(child, ".claude", "CLAUDE.md")} {
				if !ssStructIsFile(cand) {
					continue
				}
				real := dbPlanResolve(cand)
				if existing[real] {
					continue
				}
				existing[real] = true
				found = append(found, ssStructTokensFromFile(cand))
			}
		}
	}
	return found
}

// dbPlanAuditOutputStyle is audit_output_style(facade, trends).
func dbPlanAuditOutputStyle(c *dbCtx, trends any) []dbPlanFinding {
	if raw, ok := dbPlanResolveSettings(c, "outputStyle", nil).(string); ok {
		cleaned := ssStructLower(pyStrip(raw))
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
	n, ok := ptQNumOf(v)
	if !ok || n.isF {
		return 0, false
	}
	return n.i, true
}

// dbPlanVerbosityNudges is count_recent_verbosity_nudges(facade, trends, days=30).
func dbPlanVerbosityNudges(c *dbCtx, trends any) int64 {
	if t, ok := trends.(pyObj); ok {
		if n, ok := dbPlanPyInt(ptQGet(t, "verbosity_steer_count", nil)); ok {
			return max(0, n)
		}
		if nudges, ok := ptQGet(t, "nudges", nil).(pyObj); ok {
			if n, ok := dbPlanPyInt(ptQGet(nudges, "verbosity_steer", nil)); ok {
				return max(0, n)
			}
		}
	}
	if !ssStructIsFile(c.TrendsDB) {
		return 0
	}
	cutoff := c.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02T15:04:05")
	db, err := c.DB()
	if err != nil {
		return 0
	}
	row, err := db.queryRow("SELECT COUNT(*) FROM savings_events WHERE event_type = 'verbosity_steer' AND timestamp >= ?", cutoff)
	if err != nil || row == nil || row[0] == nil {
		return 0
	}
	n, _ := row[0].(int64)
	return n
}

// ---- transcript_product ---------------------------------------------------------------------

// dbPlanProductCheck is the part of transcript_product.scan's result the messages read.
type dbPlanProductCheck struct {
	atCap      any // nil (None) or bool
	basis      string
	incomplete bool
	unused     []dbPlanConnector
	obj        pyObj // the whole dict, as `quick --json` prints it
}

type dbPlanConnector struct {
	server                    string
	tool, instruction, tokens int64
}

// dbPlanScanAbort is an OSError / ValueError / TypeError escaping scan: from_facade's except.
type dbPlanScanAbort struct{}

// dbPlanProductFromFacade is transcript_product.from_facade(facade, days=30). The scan reads
// every transcript of the last 30 days and both plan and coach ask for it, so one build runs
// it once; each caller gets its own copy.
func dbPlanProductFromFacade(c *dbCtx) dbPlanProductCheck {
	const key = "transcript_product"
	v, ok := c.memo[key].(dbPlanProductCheck)
	if !ok {
		v = dbPlanProductCompute(c)
		if c.memo == nil {
			c.memo = map[string]any{}
		}
		c.memo[key] = v
	}
	v.unused = slices.Clone(v.unused)
	v.obj, _ = dbCopy(v.obj).(pyObj)
	return v
}

func dbPlanProductCompute(c *dbCtx) (check dbPlanProductCheck) {
	var budget any
	if v := c.Getenv("SLASH_COMMAND_TOOL_CHAR_BUDGET"); v != "" {
		budget = v
	} else {
		if sv, ok := dbPlanLoadJSON(filepath.Join(c.ClaudeDir, "settings.json")); ok {
			if sd, ok := sv.(pyObj); ok {
				envV := ptQGet(sd, "env", nil)
				if !ptQTruthy(envV) {
					budget = nil
				} else if ed, ok := envV.(pyObj); ok {
					budget = ptQGet(ed, "SLASH_COMMAND_TOOL_CHAR_BUDGET", nil)
				}
			}
		}
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(dbPlanScanAbort); ok {
				check = dbPlanProductCheck{atCap: nil, incomplete: true, obj: pyObj{
					{"listing", pyObj{{"at_cap", nil}}}, {"unused_connectors", []any{}}, {"incomplete", true}}}
				return
			}
			panic(r)
		}
	}()
	e := dbDetectColEnv(c)
	var paths []string
	for _, f := range colFindAllJSONLDays(e, 30) {
		paths = append(paths, f.Path)
	}
	return dbPlanProductScan(c, paths, budget, 30)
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
	d, ok := colTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
	if !ok {
		return 0, false
	}
	if d.aware {
		return d.utcUS(), true
	}
	return d.wallUS, true
}

// dbPlanIter is `for x in (v or [])` for a JSON value: a list, the chars of a str or the
// keys of a dict; anything else raises TypeError (the scan's abort).
func dbPlanIter(v any) []any {
	if !ptQTruthy(v) {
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
	case pyObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.k
		}
		return out
	}
	panic(dbPlanScanAbort{})
}

// dbPlanPopName is target.pop(name, None): only a str can be a key; an unhashable name raises.
func dbPlanPopName(target map[string]int64, name any) {
	switch n := name.(type) {
	case string:
		delete(target, n)
	case []any, pyObj:
		panic(dbPlanScanAbort{})
	}
}

type dbPlanListing struct {
	size  int64
	count any
}

// dbPlanProductScan is transcript_product.scan(paths, budget, days) through its reader loop.
func dbPlanProductScan(c *dbCtx, paths []string, budget any, days int) dbPlanProductCheck {
	nowUS := c.Now().UTC().UnixMicro()
	cutoff := nowUS - int64(days)*86_400_000_000
	week := nowUS - 7*86_400_000_000
	var listing []dbPlanListing
	samples := map[string][][2]int64{}
	used := map[string]bool{}
	seenCalls := map[string]bool{}
	incomplete := false
	var p fastjson.Parser
	var buf []byte
	for _, path := range paths {
		dir := filepath.Join(filepath.Dir(path), dbPlanStem(filepath.Base(path)), "subagents")
		files := append([]string{path}, dbPlanGlob(dir, ".jsonl")...)
		tools, instructions := map[string]int64{}, map[string]int64{}
		haveListing := false
		for i, source := range files {
			main := i == 0
			var ok bool
			buf, ok = dbPlanProductFile(source, &p, buf, func(rec val) {
				var a val
				if av := get(rec, "attachment"); truthy(av) {
					if !isObj(av) {
						return // the record is skipped
					}
					a = av
				}
				kind := get(a, "type")
				stamp, hasStamp := dbPlanStamp(dbPlanAny(get(rec, "timestamp")))
				recent := hasStamp && week <= stamp && stamp <= nowUS
				if main && recent && !haveListing && strEq(kind, "skill_listing") && truthy(get(a, "isInitial")) {
					if content := get(a, "content"); isStr(content) {
						listing = append(listing, dbPlanListing{int64(pyStrLen(strVal(content))), dbPlanAny(get(a, "skillCount"))})
						haveListing = true
					}
				}
				deferred := strEq(kind, "deferred_tools_delta")
				if main && recent && (deferred || strEq(kind, "mcp_instructions_delta")) {
					rawNames := dbPlanAny(get(a, "addedNames"))
					valuesKey := "addedBlocks"
					target := instructions
					if deferred {
						valuesKey, target = "addedLines", tools
					}
					rawValues := dbPlanAny(get(a, valuesKey))
					for _, n := range dbPlanIter(dbPlanAny(get(a, "removedNames"))) {
						dbPlanPopName(target, n)
					}
					var names []any
					values := dbPlanIter(rawValues)
					if !deferred {
						names = dbPlanIter(rawNames) // len() of the names: only this branch takes it
					}
					switch {
					case deferred:
						for _, v := range values {
							s, ok := v.(string)
							if !ok {
								continue
							}
							name := ""
							if pyStrip(s) != "" {
								name = firstToken(s)
							}
							if dbPlanServer(name) != "" {
								target[name] = int64(pyStrLen(s))
							}
						}
					case len(names) == len(values):
						for j := range names {
							n, ok1 := names[j].(string)
							v, ok2 := values[j].(string)
							if ok1 && ok2 {
								target[n] = int64(pyStrLen(v))
							}
						}
					default:
						incomplete = true
					}
				}
				if !strEq(get(rec, "type"), "assistant") {
					return
				}
				mv := get(rec, "message")
				if !truthy(mv) || !isObj(mv) {
					return // no content list for a missing or non-dict message
				}
				for _, item := range items(get(mv, "content")) {
					if !isObj(item) || !strEq(get(item, "type"), "tool_use") {
						continue
					}
					server := dbPlanServer(dbPlanAny(get(item, "name")))
					callID := dbPlanAny(get(item, "id"))
					if server == "" || !(!hasStamp || (cutoff <= stamp && stamp <= nowUS)) {
						continue
					}
					id := ""
					if ptQTruthy(callID) {
						s, isStr := callID.(string)
						if !isStr {
							switch callID.(type) {
							case []any, pyObj:
								panic(dbPlanScanAbort{}) // unhashable
							}
							ptQFail("db_plan_product_call_id_type")
						}
						id = s
					}
					if id == "" || !seenCalls[id] {
						used[dbPlanNormalize(server)] = true
					}
					if id != "" {
						seenCalls[id] = true
					}
				}
			}, &incomplete)
			if !ok {
				incomplete = true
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

	out := dbPlanProductCheck{incomplete: incomplete}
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
			if n, ok := dbPlanPyInt(l.count); ok && float64(d) <= float64(median)*.01 && n > 0 {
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
			connectors = append(connectors, pyObj{{"server", s}, {"tool_chars", t}, {"instruction_chars", in},
				{"estimated_tokens_per_call", pyFloorDiv(t+in, 4)}, {"sessions", int64(len(rows))}})
		}
	}
	var medianChars, budgetChars any
	if hasMedian {
		medianChars = median
	}
	if hasBudget {
		budgetChars = b
	}
	out.obj = pyObj{{"listing", pyObj{{"median_chars", medianChars}, {"samples", int64(len(listing))},
		{"budget_chars", budgetChars}, {"at_cap", out.atCap}, {"basis", out.basis}}},
		{"unused_connectors", connectors}, {"incomplete", incomplete}}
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
	return pyTruncInt(float64(s[n/2-1]+s[n/2]) / 2)
}

// dbPlanBudget is `int(budget)`, None when it raises or is <= 0.
func dbPlanBudget(v any) (int64, bool) {
	n, ok := dbPricingIntStrict(v)
	if !ok || n <= 0 {
		return 0, false
	}
	return n, true
}

var dbPlanProductTags = [][]byte{[]byte(`"tool_use"`), []byte(`"skill_listing"`),
	[]byte(`"deferred_tools_delta"`), []byte(`"mcp_instructions_delta"`)}

// dbPlanAny copies a small decoded value out of the parser (which reuses its memory) in the
// shapes the scan's helpers take: nil, bool, string, json.Number, []any and pyObj.
func dbPlanAny(v val) any {
	switch jkind(v) {
	case 0, 'n':
		return nil
	case 't':
		return true
	case 'f':
		return false
	case '"':
		return strVal(v)
	case '0':
		return json.Number(v.MarshalTo(nil))
	case '[':
		arr := items(v)
		out := make([]any, len(arr))
		for i, it := range arr {
			out[i] = dbPlanAny(it)
		}
		return out
	}
	o, _ := v.Object()
	out := make(pyObj, 0, o.Len())
	pos := map[string]int{}
	o.Visit(func(k []byte, item *fastjson.Value) {
		key := string(k)
		if at, dup := pos[key]; dup {
			out[at].v = dbPlanAny(item) // json.loads keeps the last value
			return
		}
		pos[key] = len(out)
		out = append(out, pyKV{key, dbPlanAny(item)})
	})
	return out
}

// dbPlanProductFile reads one transcript and hands each tagged dict record to fn. Only lines
// holding one of the tags are decoded (UTF-8 with errors="replace", lone surrogate escapes
// as their stand-ins). ok=false is an error opening or reading the file; a line that does
// not parse marks the scan incomplete. buf is reused between files.
func dbPlanProductFile(path string, p *fastjson.Parser, buf []byte, fn func(val), incomplete *bool) ([]byte, bool) {
	f, err := os.Open(path)
	if err != nil {
		return buf, false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return buf, false
	}
	br := bufio.NewReaderSize(f, 1<<20)
	var sm surMasker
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
				ptQFail("db_plan_product_carriage_return") // universal newlines would split the line
			}
			if !utf8.Valid(body) {
				body = []byte(cmDecodeUTF8Replace(body))
			}
			line, ok := sm.line(body)
			if !ok {
				*incomplete = true // stand-ins would be ambiguous in this file
			} else if v, err := p.ParseBytes(line); err != nil {
				*incomplete = true
			} else if isObj(v) {
				fn(v)
			}
		}
		if rerr == io.EOF {
			break
		}
	}
	return buf, true
}

func dbPlanTagged(b []byte) bool {
	for _, t := range dbPlanProductTags {
		if bytes.Contains(b, t) {
			return true
		}
	}
	return false
}

// dbPlanListingMessage is transcript_product.listing_message(check).
func dbPlanListingMessage(p dbPlanProductCheck) string {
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

// dbPlanConnectorMessage is transcript_product.connector_message(check).
func dbPlanConnectorMessage(p dbPlanProductCheck) string {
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
func dbPlanSkillRecommendations(comps pyObj, trends any) []string {
	var names []string
	t := pyObj{}
	if ptQTruthy(trends) {
		d, ok := trends.(pyObj)
		if !ok {
			ptQFail("db_plan_trends_not_dict")
		}
		t = d
	}
	skills := dbPlanDictGet(t, "skills")
	never := ptQGet(skills, "never_used", []any{})
	list, ok := never.([]any)
	if !ok {
		ptQFail("db_plan_never_used_not_list")
	}
	for _, n := range list {
		if !dbPlanIsOwnToolSkill(n) {
			names = append(names, dbPlanStr(n))
		}
	}
	sort.Strings(names)
	if len(names) < 2 {
		if ptQTruthy(trends) {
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
			shown = append(shown, colStripANSI(n))
		}
		display = strings.Join(shown, ", ")
	}
	return []string{"Review skills not invoked (counting Skill calls and slash commands): " + display + dbPlanSkillSlimClause +
		"  Archive (harder step) only skills you no longer need. Measure the resulting listing change."}
}
