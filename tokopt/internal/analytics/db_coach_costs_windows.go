//go:build windows

package analytics

// db_coach_costs_windows.go: the parts of generate_coach_data (db_coach_windows.go) outside
// audit.py:
//
//	subscription_audits.append_coach_findings and the coach fields of audit_claude_effort,
//	  audit_monorepo_claude_md, audit_output_style (their scans: db_plan_audits_windows.go)
//	sessions._analyze_subagent_costs, _extract_costly_prompts (through transcript_stream's
//	  raw line reader), runtime._usage_buckets, _billed_usage_parts, _price_usage_parts
//	audit.py:4641-4698 (recent sessions' cost, subagent spend, costly prompts)
//	cache_policy._recs_ensure_fresh (SsEHRecsFresh), _recs_block (ledger.McRecsBlock)

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- subscription_audits.append_coach_findings ---------------------------------------------

// dbCoachFinding is the part of an audit finding append_coach_findings reads.
type dbCoachFinding struct{ severity, title, detail, fix string }

// dbCoachAppendAuditFindings is append_coach_findings(components, trends, True, ...): an
// audit that raises adds nothing.
func dbCoachAppendAuditFindings(c *dbcore.Ctx, comps pyx.Dict, trends any, s *dbCoachState) {
	for _, fn := range []func() []dbCoachFinding{
		func() []dbCoachFinding { return dbCoachAuditEffort(c, comps) },
		func() []dbCoachFinding { return dbCoachAuditMonorepo(c, comps) },
		func() []dbCoachFinding { return dbCoachAuditOutputStyle(c, trends) },
	} {
		var found []dbCoachFinding
		if dbPlanTry(func() { found = fn() }) {
			continue
		}
		for _, f := range found {
			if f.severity == "info" {
				s.addGood(f.title, f.detail, false)
			} else {
				s.addBad(f.title, f.severity, f.detail, f.fix, "Subscription quota / context hygiene (advisory)")
			}
		}
	}
}

// dbCoachAuditEffort is audit_claude_effort(components, facade) (its coach fields).
func dbCoachAuditEffort(c *dbcore.Ctx, comps pyx.Dict) []dbCoachFinding {
	var out []dbCoachFinding
	var effort any
	if sl, _ := pyx.DictGet(comps, "settings_local"); pyx.PtQTruthy(sl) {
		d, ok := sl.(pyx.Dict)
		if !ok {
			dbPlanThrow("AttributeError")
		}
		effort = pyx.DictGetOr(d, "effortLevel", nil)
	}
	if effort == nil {
		effort = dbPlanResolveSettings(c, "effortLevel", nil)
	}
	if pyx.PtQTruthy(effort) {
		low := settings.SsStructLower(pyx.StripSpace(quality.PtQEnvStr(effort)))
		if dbPlanHighEffort[low] {
			out = append(out, dbCoachFinding{"medium",
				"Default `effortLevel` is set to \"" + low + "\"",
				"settings.json sets effortLevel: \"" + low + "\" globally, burning extra " +
					"thinking/output tokens against 5-hour and weekly subscription limits on routine turns.",
				"Set \"effortLevel\": \"medium\" or \"high\" in settings.json and use /effort " +
					"for hard debugging or architecture turns (never auto-downgraded)."})
		} else if low == "high" {
			out = append(out, dbCoachFinding{"info", "Effort Level Set",
				"effortLevel: \"high\" - deliberate quality choice. Uses ~15-25% more output tokens than \"medium\".", ""})
		}
	}
	if env, ok := quality.ResolveFeatureEnv(c.Env, "CLAUDE_CODE_EFFORT_LEVEL"); ok && env != "" {
		low := settings.SsStructLower(pyx.StripSpace(env))
		if dbPlanHighEffort[low] {
			out = append(out, dbCoachFinding{"medium",
				"`CLAUDE_CODE_EFFORT_LEVEL` env is set to \"" + low + "\"",
				"CLAUDE_CODE_EFFORT_LEVEL=" + low + " overrides settings globally, draining weekly " +
					"quota on routine turns.",
				"Unset CLAUDE_CODE_EFFORT_LEVEL or lower it to medium/high; escalate per turn with /effort."})
		}
	}
	if c.Env.Cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	var labels []string
	for _, ag := range dbPlanScanAgents(c) {
		lvl := ""
		switch e := ag.fm["effort"].(type) {
		case string:
			lvl = settings.SsStructLower(pyx.StripSpace(e))
		case nil:
		default:
			continue // str() of a list never names a level
		}
		if dbPlanHighEffort[lvl] {
			labels = append(labels, ag.label()+" ("+lvl+")")
		}
	}
	if len(labels) > 0 {
		joined := strings.Join(labels[:min(8, len(labels))], ", ")
		if len(labels) > 8 {
			joined += " (+" + strconv.Itoa(len(labels)-8) + " more)"
		}
		n := strconv.Itoa(len(labels))
		out = append(out, dbCoachFinding{"medium",
			n + " subagent(s) default to xhigh/max effort",
			n + " subagent(s) set effort to xhigh/max (" + joined + "), multiplying weekly quota burn per dispatch.",
			"Review subagent frontmatter and set effort: medium or high unless maximum reasoning is required."})
	}
	return out
}

// dbCoachAuditMonorepo is audit_monorepo_claude_md(components, facade) (its coach fields).
func dbCoachAuditMonorepo(c *dbcore.Ctx, comps pyx.Dict) []dbCoachFinding {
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
		info, ok := pyx.DictGetOr(comps, k, nil).(pyx.Dict)
		if !strings.HasPrefix(k, "claude_md") || !ok || !pyx.PtQTruthy(pyx.DictGetOr(info, "exists", nil)) {
			continue
		}
		raw := pyx.DictGetOr(info, "path", "")
		path := ""
		if pyx.PtQTruthy(raw) {
			str, isStr := raw.(string)
			if !isStr {
				dbPlanThrow("TypeError") // Path(<non-str>)
			}
			path = str
			seenReal[dbPlanResolve(settings.SsStructPathlib(str))] = true
		}
		stack = append(stack, file{path, dbPlanIntOr(pyx.DictGetOr(info, "tokens", int64(0)))})
	}
	if c.Env.Cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	nested := dbPlanScanNested(c.Env.Cwd, seenReal)
	var ancestor int64
	for _, f := range stack {
		ancestor = pyx.AddN(pyx.I(ancestor), pyx.I(f.tokens)).I
	}
	total := ancestor
	for _, n := range nested {
		total = pyx.AddN(pyx.I(total), pyx.I(n)).I
	}
	allFiles := len(stack) + len(nested)

	var headings []string
	for _, f := range stack {
		if f.tokens < 2500 || f.path == "" || !settings.SsStructIsFile(f.path) {
			continue
		}
		text, ok := settings.SsStructReadText(f.path)
		if !ok {
			continue
		}
		if hits := dbPlanDomainHits(text); len(hits) >= 2 {
			set := map[string]bool{}
			var uniq []string
			for _, h := range hits {
				if l := settings.SsStructLower(h); !set[l] {
					set[l] = true
					uniq = append(uniq, l)
				}
			}
			sort.Strings(uniq)
			headings = append(headings, uniq...)
		}
	}
	if !(allFiles >= 3 || (len(stack) >= 2 && ancestor >= 3000)) && len(headings) == 0 {
		return nil
	}
	hasExcludes := false
	if l, ok := dbPlanResolveSettings(c, "claudeMdExcludes", nil).([]any); ok && len(l) > 0 {
		hasExcludes = true
	}
	n, tok := strconv.Itoa(allFiles), ledger.DbDetectComma(total)
	detail := n + " CLAUDE.md files (~" + tok + " tokens) across ancestor/nested stack"
	fix := "Split path-specific sections into .claude/rules/*.md with paths: frontmatter"
	if !hasExcludes {
		detail += " without claudeMdExcludes"
		fix += " and exclude unrelated packages via claudeMdExcludes in .claude/settings.local.json"
	}
	return []dbCoachFinding{{"medium", "Monorepo CLAUDE.md Stack (" + n + " files, ~" + tok + " tokens)",
		detail + ".", fix + "."}}
}

// dbCoachAuditOutputStyle is audit_output_style(facade, trends) (its coach fields).
func dbCoachAuditOutputStyle(c *dbcore.Ctx, trends any) []dbCoachFinding {
	if raw, ok := dbPlanResolveSettings(c, "outputStyle", nil).(string); ok {
		cleaned := settings.SsStructLower(pyx.StripSpace(raw))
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
	return []dbCoachFinding{{"low", "Configure Concise `outputStyle` (" + n + " verbosity nudges in 30d)",
		"verbosity-steer fired " + n + " times in 30 days with no concise outputStyle configured.",
		"Set \"outputStyle\": \"Concise\" in ~/.claude/settings.json (or run /output-style concise)."}}
}

// ---- recent sessions' cost (audit.py:4641-4698) ---------------------------------------------

type dbCoachCostResult struct {
	subagent pyx.Dict   // result["subagent_costs"], nil when Python leaves it out
	prompts  []pyx.Dict // all_costly_prompts, sorted
}

// dbCoachSessionCost is the parsed session's dominant-model cost (the same formula for the
// session and for each subagent transcript).
func dbCoachSessionCost(c *dbcore.Ctx, parsed pyx.Dict, tier string) (dom string, totalIn, totalOut pyx.Num, cost float64) {
	dom = dbCoachDominant(DbCoachMust(parsed, "model_usage"))
	totalIn = DbCoachNum(DbCoachMust(parsed, "total_input_tokens"), "total_input_tokens")
	hit := DbCoachNum(pyx.DictGetOr(parsed, "cache_hit_rate", int64(0)), "cache_hit_rate")
	cacheRead := pyx.I(pyx.PtQSafeInt(pyx.MulN(totalIn, hit).Value()))
	totalOut = DbCoachNum(DbCoachMust(parsed, "total_output_tokens"), "total_output_tokens")
	cost = dbcore.PricingModelCostN(c, dom, pyx.MaxN(pyx.I(0), pyx.SubN(totalIn, cacheRead)), totalOut, cacheRead, pyx.I(0),
		tier, nil, nil, false)
	return
}

// dbCoachParsedUsable is `parsed and parsed.get("total_input_tokens", 0) != 0`.
func dbCoachParsedUsable(parsed pyx.Dict) bool {
	if len(parsed) == 0 {
		return false
	}
	return DbCoachNum(pyx.DictGetOr(parsed, "total_input_tokens", int64(0)), "total_input_tokens").Truthy()
}

// dbCoachCosts is audit.py:4641-4698: the five newest transcripts of the last 7 days, their
// cost, their subagents' cost and their costliest prompts.
func dbCoachCosts(c *dbcore.Ctx, s *dbCoachState) dbCoachCostResult {
	dbCoachDropPromptStore(c)
	e := dbDetectColEnv(c)
	files := collect.FindAllJSONLDays(e, 7)
	if len(files) > 5 {
		files = files[:5]
	}
	tier := dbcore.PricingTier(c)
	var allSub, allPrompts, allAgents []pyx.Dict
	totalSession, totalSub := pyx.I(0), pyx.I(0)
	for _, f := range files {
		parsed := ledger.ColParseSessionShared(e, f.Path) // read only
		if !dbCoachParsedUsable(parsed) {
			continue
		}
		_, _, _, cost := dbCoachSessionCost(c, parsed, tier)
		totalSession = pyx.AddN(totalSession, pyx.Fl(cost))
		sub := dbCoachSubagentCosts(c, e, f.Path, tier)
		allAgents = append(allAgents, dbCoachAgentRows(c, e, f.Path, parsed, tier)...)
		costs := make([]pyx.Num, len(sub))
		for i, r := range sub {
			costs[i] = DbCoachNum(pyx.DictGetOr(r, "cost_usd", nil), "cost_usd")
		}
		totalSub = pyx.AddN(totalSub, pyx.SumN(costs...))
		allSub = append(allSub, sub...)
		allPrompts = append(allPrompts, dbCoachCostlyPrompts(c, e, f.Path, tier, 3)...)
	}
	dbCoachSortByCost(allSub)
	dbCoachSortByCost(allPrompts)

	out := dbCoachCostResult{prompts: allPrompts}
	combined := pyx.AddN(totalSession, totalSub)
	if pyx.GT(combined, pyx.I(0)) && pyx.GT(totalSub, pyx.I(0)) {
		pct := pyx.RoundN(pyx.MulN(pyx.DivN(totalSub, combined), pyx.I(100)), 1)
		out.subagent = pyx.Dict{
			{K: "total_usd", V: pyx.RoundN(totalSub, 2).Value()},
			{K: "pct_of_spend", V: pct.Value()},
			{K: "top_subagents", V: dbCoachAnyList(allSub[:min(5, len(allSub))])},
		}
		if len(allAgents) > 0 {
			dbCoachSortByCost(allAgents)
			var agentsUSD float64
			for _, a := range allAgents {
				f, _ := pyx.DictGetOr(a, "cost_usd", 0.0).(float64)
				agentsUSD += f
			}
			out.subagent = append(out.subagent,
				pyx.DictItem{K: "agents", V: dbCoachAnyList(allAgents[:min(dbCoachAgentRowsMax, len(allAgents))])},
				pyx.DictItem{K: "agents_count", V: int64(len(allAgents))},
				pyx.DictItem{K: "agents_total_usd", V: pyx.RoundN(pyx.Fl(agentsUSD), 2).Value()})
		}
		if pyx.GT(pct, pyx.I(30)) {
			s.addBad("Heavy Subagent Spend", "medium",
				"Subagents consumed $"+DbCoachFixed(totalSub, 2)+" ("+pct.Str()+"% of recent spend)",
				"Route data-gathering subagents to Haiku. Reserve Opus for synthesis.",
				"~$"+DbCoachFixed(pyx.MulN(totalSub, pyx.Fl(0.6)), 2)+" with Haiku routing")
			s.score = max(0, s.score-5)
		}
	}
	return out
}

// dbCoachSortByCost is list.sort(key=cost_usd, reverse=True) (stable).
func dbCoachSortByCost(l []pyx.Dict) {
	keys := make([]pyx.Num, len(l))
	for i, r := range l {
		keys[i] = DbCoachNum(pyx.DictGetOr(r, "cost_usd", int64(0)), "cost_usd")
		if keys[i].IsF && keys[i].F != keys[i].F {
			pyx.Fail("db_coach_nan_cost") // sorting NaN keys is not reproduced
		}
	}
	idx := make([]int, len(l))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return pyx.GT(keys[idx[a]], keys[idx[b]]) })
	sorted := make([]pyx.Dict, len(l))
	for i, j := range idx {
		sorted[i] = l[j]
	}
	copy(l, sorted)
}

// dbCoachSubagentCosts is sessions._analyze_subagent_costs(path, tier): per agent type, the
// tokens, cost and dominant model of the session's subagent transcripts.
func dbCoachSubagentCosts(c *dbcore.Ctx, e *store.ColEnv, path, tier string) []pyx.Dict {
	type entry struct {
		tokens pyx.Num
		cost   float64
		models pyx.Dict // normalized model -> count
		count  int64
	}
	var order []string
	byType := map[string]*entry{}
	for _, sf := range collect.FindSubagentJSONL(path) {
		parsed := ledger.ColParseSessionShared(e, sf) // read only
		if !dbCoachParsedUsable(parsed) {
			continue
		}
		dom, totalIn, totalOut, cost := dbCoachSessionCost(c, parsed, tier)
		agent := ledger.McScAgentType(sf)
		norm := dom
		if n, ok := prices.ColNormalizeModelName(dom); ok && n != "" {
			norm = n
		}
		en, seen := byType[agent]
		if !seen {
			en = &entry{tokens: pyx.I(0), models: pyx.Dict{}}
			byType[agent] = en
			order = append(order, agent)
		}
		en.tokens = pyx.AddN(en.tokens, pyx.AddN(totalIn, totalOut))
		en.cost = float64(en.cost + cost)
		en.count++
		en.models = collect.CountKey(en.models, norm)
	}
	out := make([]pyx.Dict, 0, len(order))
	for _, agent := range order {
		en := byType[agent]
		label := agent
		if en.count > 1 {
			label = agent + " (" + strconv.FormatInt(en.count, 10) + "x)"
		}
		out = append(out, pyx.Dict{
			{K: "name", V: label},
			{K: "tokens", V: en.tokens.Value()},
			{K: "cost_usd", V: pyx.RoundN(pyx.Fl(en.cost), 4).Value()},
			{K: "model", V: dbCoachDominant(en.models)},
			{K: "count", V: en.count},
		})
	}
	dbCoachSortByCost(out)
	return out
}

// ---- _extract_costly_prompts ----------------------------------------------------------------

// dbCoachCostlyPrompts is sessions._extract_costly_prompts(path, tier=tier, top_n=topN): each
// real user prompt with the usage and cost of the assistant record that answers it, costliest
// first. An OSError while reading keeps what was read.
func dbCoachCostlyPrompts(c *dbcore.Ctx, e *store.ColEnv, path, tier string, topN int) []pyx.Dict {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil // open_transcript's stat / open raises OSError: caught
	}
	var f io.ReadCloser
	if st.Size() > transcript.LargeBytes {
		f, err = quality.ColTSOpenIndexed(path) // open_transcript reads the transcript index
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil
	}
	defer f.Close()
	var prompts []pyx.Dict
	var pending pyx.Dict
	_ = collect.EachRawLine(f, func(line []byte) {
		// Only "user" and "assistant" records change anything; without a \u escape both words
		// can only be spelled literally.
		if !bytes.Contains(line, []byte(`\u`)) && !bytes.Contains(line, []byte("user")) &&
			!bytes.Contains(line, []byte("assistant")) {
			return
		}
		text := pyx.CmDecodeUTF8Replace(line)
		if len(line) > transcript.MaxLineChars && pyx.RuneLen(text) > transcript.MaxLineChars {
			return
		}
		v, jerr := pyx.Loads(text)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.Fail("db_coach_costly_prompts_json")
		}
		rec, ok := v.(pyx.Dict)
		if jerr != nil || !ok {
			return
		}
		switch typ, _ := pyx.DictGetOr(rec, "type", nil).(string); {
		case typ == "user":
			msg := pyx.DictGetOr(rec, "message", pyx.Dict{})
			if pyx.PtQTruthy(pyx.DictGetOr(rec, "isSidechain", false)) {
				return
			}
			content := msg
			if m, isObj := msg.(pyx.Dict); isObj {
				content = pyx.DictGetOr(m, "content", nil)
			}
			if items, isList := content.([]any); isList {
				n, allResults := 0, true
				for _, it := range items {
					if d, isObj := it.(pyx.Dict); isObj {
						n++
						if t, _ := pyx.DictGetOr(d, "type", nil).(string); t != "tool_result" {
							allResults = false
						}
					}
				}
				if n > 0 && allResults {
					return
				}
			}
			if t := ledger.ColTaskUserText(e, rec); t != "" && pyx.RuneLen(t) > 5 {
				// The whole text for now: the kept prompts are redacted and cut below.
				pending = pyx.Dict{{K: "text", V: t}, {K: "timestamp", V: pyx.DictGetOr(rec, "timestamp", nil)}}
			}
		case typ == "assistant" && pending != nil:
			msg, isObj := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
			if !isObj {
				msg = pyx.Dict{}
			}
			if usage, isObj := pyx.DictGetOr(msg, "usage", pyx.Dict{}).(pyx.Dict); isObj && len(usage) > 0 {
				inp := pyx.PtQSafeInt(pyx.DictGetOr(usage, "input_tokens", int64(0)))
				out := pyx.PtQSafeInt(pyx.DictGetOr(usage, "output_tokens", int64(0)))
				cr := pyx.PtQSafeInt(pyx.DictGetOr(usage, "cache_read_input_tokens", int64(0)))
				cc := pyx.PtQSafeInt(pyx.DictGetOr(usage, "cache_creation_input_tokens", int64(0)))
				model := "unknown"
				if m, isStr := pyx.DictGetOr(msg, "model", nil).(string); isStr && m != "" {
					model = m
				}
				cost := dbCoachPriceParts(c, DbCoachBilledParts(c, usage, model, tier), tier)
				norm := model
				if n, ok := prices.ColNormalizeModelName(model); ok && n != "" {
					norm = n
				}
				pending = append(pending,
					pyx.DictItem{K: "tokens_in", V: pyx.AddN(pyx.AddN(pyx.I(inp), pyx.I(cr)), pyx.I(cc)).I},
					pyx.DictItem{K: "tokens_out", V: out},
					pyx.DictItem{K: "fresh_input", V: inp},
					pyx.DictItem{K: "cache_read", V: cr},
					pyx.DictItem{K: "cache_create", V: cc},
					pyx.DictItem{K: "cost_usd", V: pyx.RoundN(pyx.Fl(cost), 4).Value()},
					pyx.DictItem{K: "model", V: norm})
				if c.PageOnly {
					pending = append(pending, pyx.DictItem{K: "session_key", V: dbTrendsSessionKey(path)})
				}
				prompts = append(prompts, pending)
			}
			pending = nil
		}
	})
	dbCoachSortByCost(prompts)
	if len(prompts) > topN {
		prompts = prompts[:topN]
	}
	for i, p := range prompts {
		text, _ := pyx.DictGetOr(p, "text", "").(string)
		prompts[i] = quality.JsonObjSet(p, "text", dbCoachPromptExcerpt(text))
	}
	return prompts
}

const (
	dbCoachPromptMax      = 300
	dbCoachPromptWithheld = "[prompt text not kept]"
)

// dbCoachPromptExcerpt is what the page, `coach` and `coach --json` get of a typed prompt:
// redacted before the cut (a secret split by the cut matches no pattern), and nothing of it
// when the redactor refuses.
func dbCoachPromptExcerpt(text string) string {
	safe, ok := redact.ForCut(text, dbCoachPromptMax, redact.CutMargin, nil)
	if !ok {
		return dbCoachPromptWithheld
	}
	return pyx.RuneHead(safe, dbCoachPromptMax)
}

// dbCoachDropPromptStore deletes coach_costly_prompts.json, where the Python build kept the
// excerpts as typed. Nothing reads it.
func dbCoachDropPromptStore(c *dbcore.Ctx) {
	if c.SnapshotDir != "" {
		_ = os.Remove(filepath.Join(c.SnapshotDir, "coach_costly_prompts.json"))
	}
}

// DbCoachBuckets is runtime._usage_buckets(usage): inp, out, cr, cc, cc_1h, cc_5m.
type DbCoachBuckets [6]int64

func dbCoachUsageBuckets(u any) DbCoachBuckets {
	usage, ok := u.(pyx.Dict)
	if !ok {
		return DbCoachBuckets{}
	}
	nested, ok := pyx.DictGetOr(usage, "cache_creation", pyx.Dict{}).(pyx.Dict)
	if !ok {
		nested = pyx.Dict{}
	}
	or := func(a, b any) any {
		if pyx.PtQTruthy(a) {
			return a
		}
		return b
	}
	cc1h := pyx.PtQSafeInt(or(pyx.DictGetOr(nested, "ephemeral_1h_input_tokens", int64(0)), pyx.DictGetOr(usage, "ephemeral_1h_input_tokens", int64(0))))
	cc5m := pyx.PtQSafeInt(or(pyx.DictGetOr(nested, "ephemeral_5m_input_tokens", int64(0)), pyx.DictGetOr(usage, "ephemeral_5m_input_tokens", int64(0))))
	cc := pyx.PtQSafeInt(pyx.DictGetOr(usage, "cache_creation_input_tokens", int64(0)))
	if cc == 0 {
		cc = pyx.AddN(pyx.I(cc1h), pyx.I(cc5m)).I
	}
	return DbCoachBuckets{
		max(0, pyx.PtQSafeInt(pyx.DictGetOr(usage, "input_tokens", int64(0)))),
		max(0, pyx.PtQSafeInt(pyx.DictGetOr(usage, "output_tokens", int64(0)))),
		max(0, pyx.PtQSafeInt(pyx.DictGetOr(usage, "cache_read_input_tokens", int64(0)))),
		max(0, cc), max(0, cc1h), max(0, cc5m),
	}
}

type dbCoachPart struct {
	Model string
	B     DbCoachBuckets
}

// DbCoachBilledParts is runtime._billed_usage_parts(usage, model, tier).
func DbCoachBilledParts(c *dbcore.Ctx, usage pyx.Dict, model, tier string) []dbCoachPart {
	agg := dbCoachUsageBuckets(usage)
	iters, ok := pyx.DictGetOr(usage, "iterations", nil).([]any)
	if !ok {
		return []dbCoachPart{{model, agg}}
	}
	var exSum, advSum DbCoachBuckets
	var advisors []dbCoachPart
	add := func(sum *DbCoachBuckets, b DbCoachBuckets) {
		for k := range sum {
			sum[k] = pyx.AddN(pyx.I(sum[k]), pyx.I(b[k])).I
		}
	}
	for _, it := range iters {
		d, ok := it.(pyx.Dict)
		if !ok {
			continue
		}
		switch kind, _ := pyx.DictGetOr(d, "type", nil).(string); kind {
		case "message":
			add(&exSum, dbCoachUsageBuckets(d))
		case "advisor_message":
			b := dbCoachUsageBuckets(d)
			if b == (DbCoachBuckets{}) {
				continue
			}
			adv, isStr := pyx.DictGetOr(d, "model", nil).(string)
			if !isStr || adv == "" || !dbcore.PricingIsPriced(c, adv, tier) {
				adv = model
			}
			advisors = append(advisors, dbCoachPart{adv, b})
			add(&advSum, b)
		}
	}
	if len(advisors) == 0 {
		return []dbCoachPart{{model, agg}}
	}
	ex := agg
	covered := true
	for k := range agg {
		if agg[k] < pyx.AddN(pyx.I(exSum[k]), pyx.I(advSum[k])).I {
			covered = false
		}
	}
	if covered {
		for k := range ex {
			ex[k] = agg[k] - advSum[k]
		}
	}
	return append([]dbCoachPart{{model, ex}}, advisors...)
}

// dbCoachPriceParts is _price_usage_parts(parts, tier=tier, per_request=True, ttl_split=False).
func dbCoachPriceParts(c *dbcore.Ctx, parts []dbCoachPart, tier string) float64 {
	total := 0.0
	for _, p := range parts {
		total = float64(total + dbcore.PricingModelCost(c, p.Model, p.B[0], p.B[1], p.B[2], p.B[3], tier, nil, nil, true))
	}
	return total
}

// ---- usage recommendations ------------------------------------------------------------------

// dbCoachUsageRecommendations is `_recs_ensure_fresh(); _recs_block()` (a local Claude host:
// the block is never None). The refresh it may start is the native one (McSelfJob).
func dbCoachUsageRecommendations(c *dbcore.Ctx) pyx.Dict {
	sc := &settings.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settings.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env, Stderr: io.Discard}
	SsEHRecsFresh(sc)
	return ledger.McRecsBlock(&keepwarm.McScEnv{C: sc})
}
