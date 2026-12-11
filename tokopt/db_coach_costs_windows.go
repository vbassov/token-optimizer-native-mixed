//go:build windows

package main

// db_coach_costs_windows.go: the parts of generate_coach_data (db_coach_windows.go) outside
// audit.py:
//
//	subscription_audits.append_coach_findings and the coach fields of audit_claude_effort,
//	  audit_monorepo_claude_md, audit_output_style (their scans: db_plan_audits_windows.go)
//	sessions._analyze_subagent_costs, _extract_costly_prompts (through transcript_stream's
//	  raw line reader), runtime._usage_buckets, _billed_usage_parts, _price_usage_parts
//	audit.py:4641-4698 (recent sessions' cost, subagent spend, costly prompts)
//	cache_policy._recs_ensure_fresh (ssEHRecsFresh), _recs_block (mcRecsBlock)

import (
	"bytes"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
)

// ---- subscription_audits.append_coach_findings ---------------------------------------------

// dbCoachFinding is the part of an audit finding append_coach_findings reads.
type dbCoachFinding struct{ severity, title, detail, fix string }

// dbCoachAppendAuditFindings is append_coach_findings(components, trends, True, ...): an
// audit that raises adds nothing.
func dbCoachAppendAuditFindings(c *dbCtx, comps jsonObj, trends any, s *dbCoachState) {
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
func dbCoachAuditEffort(c *dbCtx, comps jsonObj) []dbCoachFinding {
	var out []dbCoachFinding
	var effort any
	if sl, _ := jsonObjGet(comps, "settings_local"); ptQTruthy(sl) {
		d, ok := sl.(jsonObj)
		if !ok {
			dbPlanThrow("AttributeError")
		}
		effort = ptQGet(d, "effortLevel", nil)
	}
	if effort == nil {
		effort = dbPlanResolveSettings(c, "effortLevel", nil)
	}
	if ptQTruthy(effort) {
		low := ssStructLower(stripSpace(ptQEnvStr(effort)))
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
	if env, ok := resolveFeatureEnv(c.Env, "CLAUDE_CODE_EFFORT_LEVEL"); ok && env != "" {
		low := ssStructLower(stripSpace(env))
		if dbPlanHighEffort[low] {
			out = append(out, dbCoachFinding{"medium",
				"`CLAUDE_CODE_EFFORT_LEVEL` env is set to \"" + low + "\"",
				"CLAUDE_CODE_EFFORT_LEVEL=" + low + " overrides settings globally, draining weekly " +
					"quota on routine turns.",
				"Unset CLAUDE_CODE_EFFORT_LEVEL or lower it to medium/high; escalate per turn with /effort."})
		}
	}
	if c.Env.cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	var labels []string
	for _, ag := range dbPlanScanAgents(c) {
		lvl := ""
		switch e := ag.fm["effort"].(type) {
		case string:
			lvl = ssStructLower(stripSpace(e))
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
func dbCoachAuditMonorepo(c *dbCtx, comps jsonObj) []dbCoachFinding {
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
		info, ok := ptQGet(comps, k, nil).(jsonObj)
		if !strings.HasPrefix(k, "claude_md") || !ok || !ptQTruthy(ptQGet(info, "exists", nil)) {
			continue
		}
		raw := ptQGet(info, "path", "")
		path := ""
		if ptQTruthy(raw) {
			str, isStr := raw.(string)
			if !isStr {
				dbPlanThrow("TypeError") // Path(<non-str>)
			}
			path = str
			seenReal[dbPlanResolve(ssStructPathlib(str))] = true
		}
		stack = append(stack, file{path, dbPlanIntOr(ptQGet(info, "tokens", int64(0)))})
	}
	if c.Env.cwd == "" {
		dbPlanThrow("OSError") // Path.cwd()
	}
	nested := dbPlanScanNested(c.Env.cwd, seenReal)
	var ancestor int64
	for _, f := range stack {
		ancestor = pyAddN(pyI(ancestor), pyI(f.tokens)).i
	}
	total := ancestor
	for _, n := range nested {
		total = pyAddN(pyI(total), pyI(n)).i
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
		if hits := dbPlanDomainHits(text); len(hits) >= 2 {
			set := map[string]bool{}
			var uniq []string
			for _, h := range hits {
				if l := ssStructLower(h); !set[l] {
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
	n, tok := strconv.Itoa(allFiles), dbDetectComma(total)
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
func dbCoachAuditOutputStyle(c *dbCtx, trends any) []dbCoachFinding {
	if raw, ok := dbPlanResolveSettings(c, "outputStyle", nil).(string); ok {
		cleaned := ssStructLower(stripSpace(raw))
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
	subagent jsonObj   // result["subagent_costs"], nil when Python leaves it out
	prompts  []jsonObj // all_costly_prompts, sorted
}

// dbCoachSessionCost is the parsed session's dominant-model cost (the same formula for the
// session and for each subagent transcript).
func dbCoachSessionCost(c *dbCtx, parsed jsonObj, tier string) (dom string, totalIn, totalOut pyNum, cost float64) {
	dom = dbCoachDominant(dbCoachMust(parsed, "model_usage"))
	totalIn = dbCoachNum(dbCoachMust(parsed, "total_input_tokens"), "total_input_tokens")
	hit := dbCoachNum(ptQGet(parsed, "cache_hit_rate", int64(0)), "cache_hit_rate")
	cacheRead := pyI(ptQSafeInt(pyMulN(totalIn, hit).value()))
	totalOut = dbCoachNum(dbCoachMust(parsed, "total_output_tokens"), "total_output_tokens")
	cost = dbPricingModelCostN(c, dom, pyMaxN(pyI(0), pySubN(totalIn, cacheRead)), totalOut, cacheRead, pyI(0),
		tier, nil, nil, false)
	return
}

// dbCoachParsedUsable is `parsed and parsed.get("total_input_tokens", 0) != 0`.
func dbCoachParsedUsable(parsed jsonObj) bool {
	if len(parsed) == 0 {
		return false
	}
	return dbCoachNum(ptQGet(parsed, "total_input_tokens", int64(0)), "total_input_tokens").truthy()
}

// dbCoachCosts is audit.py:4641-4698: the five newest transcripts of the last 7 days, their
// cost, their subagents' cost and their costliest prompts.
func dbCoachCosts(c *dbCtx, s *dbCoachState) dbCoachCostResult {
	e := dbDetectColEnv(c)
	files := colFindAllJSONLDays(e, 7)
	if len(files) > 5 {
		files = files[:5]
	}
	tier := dbPricingTier(c)
	var allSub, allPrompts []jsonObj
	totalSession, totalSub := pyI(0), pyI(0)
	for _, f := range files {
		parsed := colParseSession(e, f.Path)
		if !dbCoachParsedUsable(parsed) {
			continue
		}
		_, _, _, cost := dbCoachSessionCost(c, parsed, tier)
		totalSession = pyAddN(totalSession, pyFl(cost))
		sub := dbCoachSubagentCosts(c, e, f.Path, tier)
		costs := make([]pyNum, len(sub))
		for i, r := range sub {
			costs[i] = dbCoachNum(ptQGet(r, "cost_usd", nil), "cost_usd")
		}
		totalSub = pyAddN(totalSub, pySumN(costs...))
		allSub = append(allSub, sub...)
		allPrompts = append(allPrompts, dbCoachCostlyPrompts(c, e, f.Path, tier, 3)...)
	}
	dbCoachSortByCost(allSub)
	dbCoachSortByCost(allPrompts)

	out := dbCoachCostResult{prompts: allPrompts}
	combined := pyAddN(totalSession, totalSub)
	if pyGT(combined, pyI(0)) && pyGT(totalSub, pyI(0)) {
		pct := pyRoundN(pyMulN(pyDivN(totalSub, combined), pyI(100)), 1)
		out.subagent = jsonObj{
			{"total_usd", pyRoundN(totalSub, 2).value()},
			{"pct_of_spend", pct.value()},
			{"top_subagents", dbCoachAnyList(allSub[:min(5, len(allSub))])},
		}
		if pyGT(pct, pyI(30)) {
			s.addBad("Heavy Subagent Spend", "medium",
				"Subagents consumed $"+dbCoachFixed(totalSub, 2)+" ("+pct.str()+"% of recent spend)",
				"Route data-gathering subagents to Haiku. Reserve Opus for synthesis.",
				"~$"+dbCoachFixed(pyMulN(totalSub, pyFl(0.6)), 2)+" with Haiku routing")
			s.score = max(0, s.score-5)
		}
	}
	return out
}

// dbCoachSortByCost is list.sort(key=cost_usd, reverse=True) (stable).
func dbCoachSortByCost(l []jsonObj) {
	keys := make([]pyNum, len(l))
	for i, r := range l {
		keys[i] = dbCoachNum(ptQGet(r, "cost_usd", int64(0)), "cost_usd")
		if keys[i].isF && keys[i].f != keys[i].f {
			ptQFail("db_coach_nan_cost") // sorting NaN keys is not reproduced
		}
	}
	idx := make([]int, len(l))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return pyGT(keys[idx[a]], keys[idx[b]]) })
	sorted := make([]jsonObj, len(l))
	for i, j := range idx {
		sorted[i] = l[j]
	}
	copy(l, sorted)
}

// dbCoachSubagentCosts is sessions._analyze_subagent_costs(path, tier): per agent type, the
// tokens, cost and dominant model of the session's subagent transcripts.
func dbCoachSubagentCosts(c *dbCtx, e *colEnv, path, tier string) []jsonObj {
	type entry struct {
		tokens pyNum
		cost   float64
		models jsonObj // normalized model -> count
		count  int64
	}
	var order []string
	byType := map[string]*entry{}
	for _, sf := range colFindSubagentJSONL(path) {
		parsed := colParseSession(e, sf)
		if !dbCoachParsedUsable(parsed) {
			continue
		}
		dom, totalIn, totalOut, cost := dbCoachSessionCost(c, parsed, tier)
		agent := mcScAgentType(sf)
		norm := dom
		if n, ok := colNormalizeModelName(dom); ok && n != "" {
			norm = n
		}
		en, seen := byType[agent]
		if !seen {
			en = &entry{tokens: pyI(0), models: jsonObj{}}
			byType[agent] = en
			order = append(order, agent)
		}
		en.tokens = pyAddN(en.tokens, pyAddN(totalIn, totalOut))
		en.cost = float64(en.cost + cost)
		en.count++
		en.models = colCountKey(en.models, norm)
	}
	out := make([]jsonObj, 0, len(order))
	for _, agent := range order {
		en := byType[agent]
		label := agent
		if en.count > 1 {
			label = agent + " (" + strconv.FormatInt(en.count, 10) + "x)"
		}
		out = append(out, jsonObj{
			{"name", label},
			{"tokens", en.tokens.value()},
			{"cost_usd", pyRoundN(pyFl(en.cost), 4).value()},
			{"model", dbCoachDominant(en.models)},
			{"count", en.count},
		})
	}
	dbCoachSortByCost(out)
	return out
}

// ---- _extract_costly_prompts ----------------------------------------------------------------

// dbCoachCostlyPrompts is sessions._extract_costly_prompts(path, tier=tier, top_n=topN): each
// real user prompt with the usage and cost of the assistant record that answers it, costliest
// first. An OSError while reading keeps what was read.
func dbCoachCostlyPrompts(c *dbCtx, e *colEnv, path, tier string, topN int) []jsonObj {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil // open_transcript's stat / open raises OSError: caught
	}
	var f io.ReadCloser
	if st.Size() > largeBytes {
		f, err = colTSOpenIndexed(path) // open_transcript reads the transcript index
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return nil
	}
	defer f.Close()
	var prompts []jsonObj
	var pending jsonObj
	_ = colEachRawLine(f, func(line []byte) {
		// Only "user" and "assistant" records change anything; without a \u escape both words
		// can only be spelled literally.
		if !bytes.Contains(line, []byte(`\u`)) && !bytes.Contains(line, []byte("user")) &&
			!bytes.Contains(line, []byte("assistant")) {
			return
		}
		text := cmDecodeUTF8Replace(line)
		if len(line) > maxLineChars && runeLen(text) > maxLineChars {
			return
		}
		v, jerr := jsonLoads(text)
		if jerr == errPyJSONUnsure {
			ptQFail("db_coach_costly_prompts_json")
		}
		rec, ok := v.(jsonObj)
		if jerr != nil || !ok {
			return
		}
		switch typ, _ := ptQGet(rec, "type", nil).(string); {
		case typ == "user":
			msg := ptQGet(rec, "message", jsonObj{})
			if ptQTruthy(ptQGet(rec, "isSidechain", false)) {
				return
			}
			content := msg
			if m, isObj := msg.(jsonObj); isObj {
				content = ptQGet(m, "content", nil)
			}
			if items, isList := content.([]any); isList {
				n, allResults := 0, true
				for _, it := range items {
					if d, isObj := it.(jsonObj); isObj {
						n++
						if t, _ := ptQGet(d, "type", nil).(string); t != "tool_result" {
							allResults = false
						}
					}
				}
				if n > 0 && allResults {
					return
				}
			}
			if t := colTaskUserText(e, rec); t != "" && runeLen(t) > 5 {
				pending = jsonObj{{"text", runeHead(t, 300)}, {"timestamp", ptQGet(rec, "timestamp", nil)}}
			}
		case typ == "assistant" && pending != nil:
			msg, isObj := ptQGet(rec, "message", jsonObj{}).(jsonObj)
			if !isObj {
				msg = jsonObj{}
			}
			if usage, isObj := ptQGet(msg, "usage", jsonObj{}).(jsonObj); isObj && len(usage) > 0 {
				inp := ptQSafeInt(ptQGet(usage, "input_tokens", int64(0)))
				out := ptQSafeInt(ptQGet(usage, "output_tokens", int64(0)))
				cr := ptQSafeInt(ptQGet(usage, "cache_read_input_tokens", int64(0)))
				cc := ptQSafeInt(ptQGet(usage, "cache_creation_input_tokens", int64(0)))
				model := "unknown"
				if m, isStr := ptQGet(msg, "model", nil).(string); isStr && m != "" {
					model = m
				}
				cost := dbCoachPriceParts(c, dbCoachBilledParts(c, usage, model, tier), tier)
				norm := model
				if n, ok := colNormalizeModelName(model); ok && n != "" {
					norm = n
				}
				pending = append(pending,
					jsonKV{"tokens_in", pyAddN(pyAddN(pyI(inp), pyI(cr)), pyI(cc)).i},
					jsonKV{"tokens_out", out},
					jsonKV{"fresh_input", inp},
					jsonKV{"cache_read", cr},
					jsonKV{"cache_create", cc},
					jsonKV{"cost_usd", pyRoundN(pyFl(cost), 4).value()},
					jsonKV{"model", norm})
				prompts = append(prompts, pending)
			}
			pending = nil
		}
	})
	dbCoachSortByCost(prompts)
	if len(prompts) > topN {
		prompts = prompts[:topN]
	}
	return prompts
}

// dbCoachBuckets is runtime._usage_buckets(usage): inp, out, cr, cc, cc_1h, cc_5m.
type dbCoachBuckets [6]int64

func dbCoachUsageBuckets(u any) dbCoachBuckets {
	usage, ok := u.(jsonObj)
	if !ok {
		return dbCoachBuckets{}
	}
	nested, ok := ptQGet(usage, "cache_creation", jsonObj{}).(jsonObj)
	if !ok {
		nested = jsonObj{}
	}
	or := func(a, b any) any {
		if ptQTruthy(a) {
			return a
		}
		return b
	}
	cc1h := ptQSafeInt(or(ptQGet(nested, "ephemeral_1h_input_tokens", int64(0)), ptQGet(usage, "ephemeral_1h_input_tokens", int64(0))))
	cc5m := ptQSafeInt(or(ptQGet(nested, "ephemeral_5m_input_tokens", int64(0)), ptQGet(usage, "ephemeral_5m_input_tokens", int64(0))))
	cc := ptQSafeInt(ptQGet(usage, "cache_creation_input_tokens", int64(0)))
	if cc == 0 {
		cc = pyAddN(pyI(cc1h), pyI(cc5m)).i
	}
	return dbCoachBuckets{
		max(0, ptQSafeInt(ptQGet(usage, "input_tokens", int64(0)))),
		max(0, ptQSafeInt(ptQGet(usage, "output_tokens", int64(0)))),
		max(0, ptQSafeInt(ptQGet(usage, "cache_read_input_tokens", int64(0)))),
		max(0, cc), max(0, cc1h), max(0, cc5m),
	}
}

type dbCoachPart struct {
	model string
	b     dbCoachBuckets
}

// dbCoachBilledParts is runtime._billed_usage_parts(usage, model, tier).
func dbCoachBilledParts(c *dbCtx, usage jsonObj, model, tier string) []dbCoachPart {
	agg := dbCoachUsageBuckets(usage)
	iters, ok := ptQGet(usage, "iterations", nil).([]any)
	if !ok {
		return []dbCoachPart{{model, agg}}
	}
	var exSum, advSum dbCoachBuckets
	var advisors []dbCoachPart
	add := func(sum *dbCoachBuckets, b dbCoachBuckets) {
		for k := range sum {
			sum[k] = pyAddN(pyI(sum[k]), pyI(b[k])).i
		}
	}
	for _, it := range iters {
		d, ok := it.(jsonObj)
		if !ok {
			continue
		}
		switch kind, _ := ptQGet(d, "type", nil).(string); kind {
		case "message":
			add(&exSum, dbCoachUsageBuckets(d))
		case "advisor_message":
			b := dbCoachUsageBuckets(d)
			if b == (dbCoachBuckets{}) {
				continue
			}
			adv, isStr := ptQGet(d, "model", nil).(string)
			if !isStr || adv == "" || !dbPricingIsPriced(c, adv, tier) {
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
		if agg[k] < pyAddN(pyI(exSum[k]), pyI(advSum[k])).i {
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
func dbCoachPriceParts(c *dbCtx, parts []dbCoachPart, tier string) float64 {
	total := 0.0
	for _, p := range parts {
		total = float64(total + dbPricingModelCost(c, p.model, p.b[0], p.b[1], p.b[2], p.b[3], tier, nil, nil, true))
	}
	return total
}

// ---- usage recommendations ------------------------------------------------------------------

// dbCoachUsageRecommendations is `_recs_ensure_fresh(); _recs_block()` (a local Claude host:
// the block is never None). The refresh it may start is the native one (mcSelfJob).
func dbCoachUsageRecommendations(c *dbCtx) jsonObj {
	sc := &ssCtx{in: map[string]any{}, now: c.Now(), plan: hookPlan{root: c.PluginRoot},
		home: c.ClaudeDir, snap: c.SnapshotDir, env: c.Env, stderr: io.Discard}
	ssEHRecsFresh(sc)
	return mcRecsBlock(&mcScEnv{c: sc})
}
