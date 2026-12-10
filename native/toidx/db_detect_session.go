package main

// db_detect_session.go: the detectors that read the session dict or the settings, not the
// transcript: detectors/overpowered.py, weak_model.py, output_waste.py, respond_to_bash.py.
// runtime_env.detect_runtime() is always "claude" (Claude Code only), so their runtime gates
// always pass and output_waste names CLAUDE.md.

import (
	"path/filepath"
	"strconv"
	"sync"

	"github.com/dlclark/regexp2"
)

// ---- overpowered / weak_model -------------------------------------------------------------------

var (
	dbDetectANSIOnce sync.Once
	dbDetectANSIRe   *regexp2.Regexp
)

// dbDetectStripANSI is overpowered._strip_ansi(text) for a str (its own escape pattern, not
// runtime._strip_ansi).
func dbDetectStripANSI(s string) string {
	dbDetectANSIOnce.Do(func() {
		dbDetectANSIRe, _ = reCompile(`\x1b\[[0-9;:<=>?]*[ -/]*[@-~]`+
			`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`+
			`|\x1b[()][0-2A-Z]`+
			`|\x1b[@-Z\\-_]`, 0)
	})
	if dbDetectANSIRe == nil {
		ptQFail("db_detect_ansi_regex")
	}
	return reSub(dbDetectANSIRe, s, func(*regexp2.Match) string { return "" }, 0)
}

// dbDetectModelUsage is session_data.get("model_usage", {}) for the model detectors: ok=false when
// it is falsy (the detector returns []); exc when .values() / sum() raise.
func dbDetectModelUsage(session jsonObj) (mu jsonObj, vals []pyNum, ok bool, exc string) {
	raw := ptQGet(session, "model_usage", jsonObj{})
	if !ptQTruthy(raw) {
		return nil, nil, false, ""
	}
	mu, isDict := raw.(jsonObj)
	if !isDict {
		return nil, nil, false, "AttributeError: model_usage has no attribute 'values'"
	}
	vals = make([]pyNum, len(mu))
	for i, kv := range mu {
		n, isNum := ptQNumOf(kv.v)
		if !isNum {
			return nil, nil, false, "TypeError: unsupported operand type(s) for +"
		}
		vals[i] = n
	}
	return mu, vals, true, ""
}

func dbDetectNumIsZero(n pyNum) bool {
	if n.isF {
		return n.f == 0
	}
	return n.i == 0
}

// dbDetectToolCallTotals is sum(tool_calls.values()) and sum(tool_calls.get(t, 0) for t in names)
// for the session's tool_calls dict (int counts; anything else hands off: the frozenset order of a
// float sum is not reproduced).
func dbDetectToolCallTotals(session jsonObj, names []string) (total, picked int64, exc string) {
	tc, ok := ptQGet(session, "tool_calls", jsonObj{}).(jsonObj)
	if !ok {
		return 0, 0, "AttributeError: tool_calls has no attribute 'values'"
	}
	for _, kv := range tc {
		total = pyAddN(pyI(total), pyI(dbDetectStrictInt(kv.v, "tool_calls"))).i
	}
	for _, n := range names {
		picked = pyAddN(pyI(picked), pyI(dbDetectStrictInt(ptQGet(tc, n, int64(0)), "tool_calls"))).i
	}
	return total, picked, ""
}

var dbDetectTopTier = []string{"fable", "opus", "claude-opus"}

func dbDetectAnyIn(k string, needles []string) bool {
	for _, t := range needles {
		if dbDetectFoldContains(k, t) {
			return true
		}
	}
	return false
}

// dbDetectOverpowered mirrors detectors.overpowered.detect_overpowered(session_data) -> list[dict]:
// a top-tier model (Fable/Opus) dominant on light output and simple tools.
func dbDetectOverpowered(session jsonObj) ([]any, string) {
	mu, vals, ok, exc := dbDetectModelUsage(session)
	if !ok {
		return []any{}, exc
	}
	total := pySumN(vals...)
	if dbDetectNumIsZero(total) {
		return []any{}, ""
	}
	var top []pyNum
	for i, kv := range mu {
		if dbDetectAnyIn(kv.k, dbDetectTopTier) {
			top = append(top, vals[i])
		}
	}
	topTokens := pySumN(top...)
	topPct := pyDivN(topTokens, total).f
	if topPct < 0.5 {
		return []any{}, ""
	}
	totalOut, ok1 := ptQNumOf(ptQGet(session, "total_output_tokens", int64(0)))
	apiCalls, ok2 := ptQNumOf(ptQGet(session, "api_calls", int64(1)))
	if !ok1 || !ok2 {
		ptQFail("db_detect_overpowered_session_numbers")
	}
	avg := pyDivN(totalOut, pyMaxN(apiCalls, pyI(1))).f
	totalTools, simple, exc := dbDetectToolCallTotals(session, []string{"Read", "Glob", "Grep", "Edit", "Write", "Bash"})
	if exc != "" {
		return nil, exc
	}
	simplePct := pyDivN(pyI(simple), pyMaxN(pyI(totalTools), pyI(1))).f
	if avg > 5000 || simplePct < 0.7 {
		return []any{}, ""
	}
	// _dominant_top_tier
	bestRaw, bestNorm, best := "", "opus", pyI(0)
	for i, kv := range mu {
		if !dbDetectAnyIn(kv.k, dbDetectTopTier) {
			continue
		}
		if pyGT(vals[i], best) {
			best, bestRaw = vals[i], kv.k
			bestNorm = "opus"
			if dbDetectFoldContains(kv.k, "fable") {
				bestNorm = "fable"
			}
		}
	}
	display := bestRaw
	if display == "" {
		display = bestNorm
	}
	display = dbDetectStripANSI(display)
	rate := 5.0
	if bestNorm == "fable" {
		rate = 10.0
	}
	ratio := float64(1 - float64(3.0/rate))
	savings := pyTruncInt(pyMulN(topTokens, pyFl(ratio)).float())
	return []any{dbDetectFinding("overpowered", 0.6,
		dbDetectPct0(topPct)+" "+display+" usage, "+dbDetectFixed(avg, 0)+" avg output tokens/turn, "+
			dbDetectPct0(simplePct)+" simple tool calls",
		savings,
		"This session used "+display+" for mostly simple edits and file reads. "+
			"Sonnet would save ~"+dbDetectComma(savings)+" tokens (~"+dbDetectPct0(ratio)+" cost reduction) "+
			"for equivalent quality on these tasks.",
		int64(1))}, ""
}

// dbDetectWeakModel mirrors detectors.weak_model.detect_weak_model(session_data) -> list[dict]:
// Haiku dominant on a large, tool-heavy session.
func dbDetectWeakModel(session jsonObj) ([]any, string) {
	mu, vals, ok, exc := dbDetectModelUsage(session)
	if !ok {
		return []any{}, exc
	}
	total := pySumN(vals...)
	if dbDetectNumIsZero(total) {
		return []any{}, ""
	}
	var cheap []pyNum
	for i, kv := range mu {
		if dbDetectAnyIn(kv.k, []string{"haiku", "claude-haiku"}) {
			cheap = append(cheap, vals[i])
		}
	}
	pct := pyDivN(pySumN(cheap...), total).f
	if pct < 0.5 {
		return []any{}, ""
	}
	totalIn, ok := ptQNumOf(ptQGet(session, "total_input_tokens", int64(0)))
	if !ok {
		ptQFail("db_detect_weak_model_input_not_number")
	}
	tools, _, exc := dbDetectToolCallTotals(session, nil)
	if exc != "" {
		return nil, exc
	}
	if pyLT(totalIn, pyI(100_000)) || tools < 10 {
		return []any{}, ""
	}
	return []any{dbDetectFinding("weak_model", 0.5,
		dbDetectPct0(pct)+" Haiku usage with "+dbDetectCommaN(totalIn)+" input tokens "+
			"and "+strconv.FormatInt(tools, 10)+" tool calls",
		int64(0),
		"This complex session used Haiku as the primary model. "+
			"Consider Sonnet for sessions with >100K context and many tool calls "+
			"to reduce errors and retries.",
		int64(1))}, ""
}

// ---- output_waste -----------------------------------------------------------------------------------

type dbDetectTurn struct {
	simple    bool
	out, in   int64
	assistant string
}

// dbDetectTurns reads the fields output_waste uses from session_data["turns"].
func dbDetectTurns(turns []any) []dbDetectTurn {
	simpleTools := map[string]bool{"Read": true, "Glob": true, "Grep": true, "Edit": true, "Write": true}
	out := make([]dbDetectTurn, len(turns))
	for i, t := range turns {
		td, ok := t.(jsonObj)
		if !ok {
			ptQFail("db_detect_turn_not_dict")
		}
		var dt dbDetectTurn
		tools := ptQGet(td, "tools_used", []any{})
		if ptQTruthy(tools) {
			tl, ok := tools.([]any)
			if !ok {
				ptQFail("db_detect_tools_used_not_list")
			}
			dt.simple = len(tl) <= 2
			for _, x := range tl {
				s, isStr := x.(string)
				if !isStr {
					ptQFail("db_detect_tool_name_not_str")
				}
				if !simpleTools[s] {
					dt.simple = false
				}
			}
		}
		if dt.simple { // only simple turns' token counts are read
			dt.out = dbDetectStrictInt(ptQGet(td, "output_tokens", int64(0)), "turn_output_tokens")
			dt.in = dbDetectStrictInt(ptQGet(td, "input_tokens", int64(1)), "turn_input_tokens")
		}
		at, ok := ptQGet(td, "assistant_text", "").(string)
		if !ok {
			ptQFail("db_detect_assistant_text_not_str")
		}
		dt.assistant = at
		out[i] = dt
	}
	return out
}

// dbDetectOutputWaste mirrors detectors.output_waste.detect_output_waste(session_data) ->
// list[dict] over session_data["turns"] (parse_session_turns): high output/input ratio on simple
// turns, verbose replies after simple operations, repeated explanations.
func dbDetectOutputWaste(session jsonObj) ([]any, string) {
	tv := ptQGet(session, "turns", []any{})
	tl, ok := tv.([]any)
	if !ok {
		ptQFail("db_detect_turns_not_list")
	}
	if len(tl) < 5 {
		return []any{}, ""
	}
	if dbDetectIsZero(ptQGet(session, "total_output_tokens", int64(0))) {
		return []any{}, ""
	}
	turns := dbDetectTurns(tl)
	const instr = "CLAUDE.md"
	findings := []any{}

	// Signal 1
	var sOut, sIn, sCount int64
	for _, t := range turns {
		if t.simple {
			sOut = pyAddN(pyI(sOut), pyI(t.out)).i
			sIn = pyAddN(pyI(sIn), pyI(t.in)).i
			sCount++
		}
	}
	if sCount >= 3 && sIn > 0 {
		ratio := pyDivN(pyI(sOut), pyI(sIn)).f
		if ratio > 3.0 {
			excess := pySubN(pyI(sOut), pyI(pyTruncInt(float64(float64(sIn)*1.5)))).i
			if excess > 5000 {
				conf := pyMinN(pyFl(float64(0.5+float64(float64(ratio-3.0)*0.1))), pyFl(0.85)).f
				r1 := dbDetectFixed(ratio, 1)
				findings = append(findings, dbDetectFinding("output_waste", conf,
					r1+"x output/input ratio across "+strconv.FormatInt(sCount, 10)+" simple turns "+
						"("+dbDetectComma(sOut)+" output vs "+dbDetectComma(sIn)+" input tokens)",
					excess,
					"Output tokens are "+r1+"x higher than input on simple file operations. "+
						"This session could save ~"+dbDetectComma(excess)+" output tokens by requesting concise responses. "+
						"Add 'Be concise' or 'No explanations' to "+instr+" for routine tasks.",
					sCount))
			}
		}
	}

	// Signal 2
	var verbose, vWaste int64
	for _, t := range turns {
		if t.simple && t.out > 2000 {
			verbose++
			vWaste = pyAddN(pyI(vWaste), pyI(t.out-2000)).i
		}
	}
	if verbose >= 3 && vWaste > 5000 {
		findings = append(findings, dbDetectFinding("output_waste", 0.65,
			strconv.FormatInt(verbose, 10)+" turns had >2K output tokens after simple file operations "+
				"(~"+dbDetectComma(vWaste)+" excess output tokens)",
			vWaste,
			"Found "+strconv.FormatInt(verbose, 10)+" cases of verbose responses to simple edits/reads. "+
				"~"+dbDetectComma(vWaste)+" output tokens could be saved with more targeted instructions.",
			verbose))
	}

	// Signal 3
	var msgs []string
	for _, t := range turns {
		if runeLen(t.assistant) > 200 {
			msgs = append(msgs, t.assistant)
		}
	}
	if len(msgs) > 100 {
		msgs = msgs[:100]
	}
	sets := make([]map[string]bool, len(msgs))
	for i, m := range msgs {
		sets[i] = dbDetectWordSet(m)
	}
	var pairs, rWaste int64
	for i := range msgs {
		for j := i + 1; j < min(i+5, len(msgs)); j++ {
			if dbDetectJaccard(sets[i], sets[j]) > 0.6 {
				pairs++
				rWaste += int64(runeLen(msgs[j]) / 4)
			}
		}
	}
	if pairs >= 2 && rWaste > 5000 {
		findings = append(findings, dbDetectFinding("output_waste", 0.55,
			strconv.FormatInt(pairs, 10)+" pairs of similar assistant responses detected "+
				"(>"+dbDetectPct0(0.6)+" word overlap, ~"+dbDetectComma(rWaste)+" repeated tokens)",
			rWaste,
			"The model repeated similar explanations "+strconv.FormatInt(pairs, 10)+" times. "+
				"~"+dbDetectComma(rWaste)+" tokens could be saved. "+
				"Consider adding 'Don't repeat previous explanations' to "+instr+".",
			pairs))
	}
	return findings, ""
}

// ---- respond_to_bash -----------------------------------------------------------------------------------

// dbDetectRespondToBash mirrors detectors.respond_to_bash.detect_respond_to_bash(_session_data) ->
// list[dict]: the always-shown config finding unless claude_home()/settings.json sets
// "respondToBashCommands": false. The settings are read once per build (_load_settings is an
// lru_cache in Python).
func dbDetectRespondToBash(c *dbCtx) ([]any, string) {
	path := filepath.Join(c.ClaudeDir, "settings.json")
	state := c.Memo("db_detect.respond_settings", func() any {
		f := ptQReadJSON(path, false)
		switch f.state {
		case jsonFileMissing:
			return "empty"
		case jsonFileNotRegular, jsonFileReadError:
			c.Warn("[token-optimizer] respond_to_bash: cannot read " + path)
			return "unknown" // PermissionError: None
		case jsonFileBadUTF8, jsonFileBadJSON:
			return "empty"
		}
		if o, ok := f.v.(jsonObj); ok {
			if v, present := jsonObjGet(o, "respondToBashCommands"); present && v == false {
				return "off"
			}
		}
		return "empty"
	}).(string)
	if state == "unknown" || state == "off" {
		return []any{}, ""
	}
	return []any{jsonObj{
		{"name", "respond_to_bash_commands"},
		{"confidence", 0.9},
		{"always_show", true},
		{"savings_tokens", int64(0)},
		{"evidence", "respondToBashCommands is not disabled in settings.json. " +
			"Since v2.1.186, Claude Code generates a model reply after every " +
			"/command and !bash output by default, spending output tokens on " +
			"unrequested replies."},
		{"suggestion", `Set "respondToBashCommands": false in ` + path + " " +
			"to stop Claude from generating unsolicited replies to command outputs."},
	}}, ""
}
