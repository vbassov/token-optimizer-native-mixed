package analytics

// db_detect_session.go: the detectors that read the session dict or the settings, not the
// transcript: detectors/overpowered.py, weak_model.py, output_waste.py, respond_to_bash.py.
// runtime_env.detect_runtime() is always "claude" (Claude Code only), so their runtime gates
// always pass and output_waste names CLAUDE.md.

import (
	"path/filepath"
	"strconv"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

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
		dbDetectANSIRe, _ = pyx.ReCompile(`\x1b\[[0-9;:<=>?]*[ -/]*[@-~]`+
			`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`+
			`|\x1b[()][0-2A-Z]`+
			`|\x1b[@-Z\\-_]`, 0)
	})
	if dbDetectANSIRe == nil {
		pyx.PtQFail("db_detect_ansi_regex")
	}
	return pyx.ReSub(dbDetectANSIRe, s, func(*regexp2.Match) string { return "" }, 0)
}

// dbDetectModelUsage is session_data.get("model_usage", {}) for the model detectors: ok=false when
// it is falsy (the detector returns []); exc when .values() / sum() raise.
func dbDetectModelUsage(session pyx.JsonObj) (mu pyx.JsonObj, vals []pyx.Num, ok bool, exc string) {
	raw := pyx.PtQGet(session, "model_usage", pyx.JsonObj{})
	if !pyx.PtQTruthy(raw) {
		return nil, nil, false, ""
	}
	mu, isDict := raw.(pyx.JsonObj)
	if !isDict {
		return nil, nil, false, "AttributeError: model_usage has no attribute 'values'"
	}
	vals = make([]pyx.Num, len(mu))
	for i, kv := range mu {
		n, isNum := pyx.PtQNumOf(kv.V)
		if !isNum {
			return nil, nil, false, "TypeError: unsupported operand type(s) for +"
		}
		vals[i] = n
	}
	return mu, vals, true, ""
}

func dbDetectNumIsZero(n pyx.Num) bool {
	if n.IsF {
		return n.F == 0
	}
	return n.I == 0
}

// dbDetectToolCallTotals is sum(tool_calls.values()) and sum(tool_calls.get(t, 0) for t in names)
// for the session's tool_calls dict (int counts; anything else hands off: the frozenset order of a
// float sum is not reproduced).
func dbDetectToolCallTotals(session pyx.JsonObj, names []string) (total, picked int64, exc string) {
	tc, ok := pyx.PtQGet(session, "tool_calls", pyx.JsonObj{}).(pyx.JsonObj)
	if !ok {
		return 0, 0, "AttributeError: tool_calls has no attribute 'values'"
	}
	for _, kv := range tc {
		total = pyx.AddN(pyx.I(total), pyx.I(dbDetectStrictInt(kv.V, "tool_calls"))).I
	}
	for _, n := range names {
		picked = pyx.AddN(pyx.I(picked), pyx.I(dbDetectStrictInt(pyx.PtQGet(tc, n, int64(0)), "tool_calls"))).I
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
func dbDetectOverpowered(session pyx.JsonObj) ([]any, string) {
	mu, vals, ok, exc := dbDetectModelUsage(session)
	if !ok {
		return []any{}, exc
	}
	total := pyx.SumN(vals...)
	if dbDetectNumIsZero(total) {
		return []any{}, ""
	}
	var top []pyx.Num
	for i, kv := range mu {
		if dbDetectAnyIn(kv.K, dbDetectTopTier) {
			top = append(top, vals[i])
		}
	}
	topTokens := pyx.SumN(top...)
	topPct := pyx.DivN(topTokens, total).F
	if topPct < 0.5 {
		return []any{}, ""
	}
	totalOut, ok1 := pyx.PtQNumOf(pyx.PtQGet(session, "total_output_tokens", int64(0)))
	apiCalls, ok2 := pyx.PtQNumOf(pyx.PtQGet(session, "api_calls", int64(1)))
	if !ok1 || !ok2 {
		pyx.PtQFail("db_detect_overpowered_session_numbers")
	}
	avg := pyx.DivN(totalOut, pyx.MaxN(apiCalls, pyx.I(1))).F
	totalTools, simple, exc := dbDetectToolCallTotals(session, []string{"Read", "Glob", "Grep", "Edit", "Write", "Bash"})
	if exc != "" {
		return nil, exc
	}
	simplePct := pyx.DivN(pyx.I(simple), pyx.MaxN(pyx.I(totalTools), pyx.I(1))).F
	if avg > 5000 || simplePct < 0.7 {
		return []any{}, ""
	}
	// _dominant_top_tier
	bestRaw, bestNorm, best := "", "opus", pyx.I(0)
	for i, kv := range mu {
		if !dbDetectAnyIn(kv.K, dbDetectTopTier) {
			continue
		}
		if pyx.GT(vals[i], best) {
			best, bestRaw = vals[i], kv.K
			bestNorm = "opus"
			if dbDetectFoldContains(kv.K, "fable") {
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
	savings := pyx.TruncInt(pyx.MulN(topTokens, pyx.Fl(ratio)).Float())
	return []any{dbDetectFinding("overpowered", 0.6,
		dbDetectPct0(topPct)+" "+display+" usage, "+DbDetectFixed(avg, 0)+" avg output tokens/turn, "+
			dbDetectPct0(simplePct)+" simple tool calls",
		savings,
		"This session used "+display+" for mostly simple edits and file reads. "+
			"Sonnet would save ~"+ledger.DbDetectComma(savings)+" tokens (~"+dbDetectPct0(ratio)+" cost reduction) "+
			"for equivalent quality on these tasks.",
		int64(1))}, ""
}

// dbDetectWeakModel mirrors detectors.weak_model.detect_weak_model(session_data) -> list[dict]:
// Haiku dominant on a large, tool-heavy session.
func dbDetectWeakModel(session pyx.JsonObj) ([]any, string) {
	mu, vals, ok, exc := dbDetectModelUsage(session)
	if !ok {
		return []any{}, exc
	}
	total := pyx.SumN(vals...)
	if dbDetectNumIsZero(total) {
		return []any{}, ""
	}
	var cheap []pyx.Num
	for i, kv := range mu {
		if dbDetectAnyIn(kv.K, []string{"haiku", "claude-haiku"}) {
			cheap = append(cheap, vals[i])
		}
	}
	pct := pyx.DivN(pyx.SumN(cheap...), total).F
	if pct < 0.5 {
		return []any{}, ""
	}
	totalIn, ok := pyx.PtQNumOf(pyx.PtQGet(session, "total_input_tokens", int64(0)))
	if !ok {
		pyx.PtQFail("db_detect_weak_model_input_not_number")
	}
	tools, _, exc := dbDetectToolCallTotals(session, nil)
	if exc != "" {
		return nil, exc
	}
	if pyx.LT(totalIn, pyx.I(100_000)) || tools < 10 {
		return []any{}, ""
	}
	return []any{dbDetectFinding("weak_model", 0.5,
		dbDetectPct0(pct)+" Haiku usage with "+DbDetectCommaN(totalIn)+" input tokens "+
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
		td, ok := t.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("db_detect_turn_not_dict")
		}
		var dt dbDetectTurn
		tools := pyx.PtQGet(td, "tools_used", []any{})
		if pyx.PtQTruthy(tools) {
			tl, ok := tools.([]any)
			if !ok {
				pyx.PtQFail("db_detect_tools_used_not_list")
			}
			dt.simple = len(tl) <= 2
			for _, x := range tl {
				s, isStr := x.(string)
				if !isStr {
					pyx.PtQFail("db_detect_tool_name_not_str")
				}
				if !simpleTools[s] {
					dt.simple = false
				}
			}
		}
		if dt.simple { // only simple turns' token counts are read
			dt.out = dbDetectStrictInt(pyx.PtQGet(td, "output_tokens", int64(0)), "turn_output_tokens")
			dt.in = dbDetectStrictInt(pyx.PtQGet(td, "input_tokens", int64(1)), "turn_input_tokens")
		}
		at, ok := pyx.PtQGet(td, "assistant_text", "").(string)
		if !ok {
			pyx.PtQFail("db_detect_assistant_text_not_str")
		}
		dt.assistant = at
		out[i] = dt
	}
	return out
}

// dbDetectOutputWaste mirrors detectors.output_waste.detect_output_waste(session_data) ->
// list[dict] over session_data["turns"] (parse_session_turns): high output/input ratio on simple
// turns, verbose replies after simple operations, repeated explanations.
func dbDetectOutputWaste(session pyx.JsonObj) ([]any, string) {
	tv := pyx.PtQGet(session, "turns", []any{})
	tl, ok := tv.([]any)
	if !ok {
		pyx.PtQFail("db_detect_turns_not_list")
	}
	if len(tl) < 5 {
		return []any{}, ""
	}
	if dbDetectIsZero(pyx.PtQGet(session, "total_output_tokens", int64(0))) {
		return []any{}, ""
	}
	turns := dbDetectTurns(tl)
	const instr = "CLAUDE.md"
	findings := []any{}

	// Signal 1
	var sOut, sIn, sCount int64
	for _, t := range turns {
		if t.simple {
			sOut = pyx.AddN(pyx.I(sOut), pyx.I(t.out)).I
			sIn = pyx.AddN(pyx.I(sIn), pyx.I(t.in)).I
			sCount++
		}
	}
	if sCount >= 3 && sIn > 0 {
		ratio := pyx.DivN(pyx.I(sOut), pyx.I(sIn)).F
		if ratio > 3.0 {
			excess := pyx.SubN(pyx.I(sOut), pyx.I(pyx.TruncInt(float64(float64(sIn)*1.5)))).I
			if excess > 5000 {
				conf := pyx.MinN(pyx.Fl(float64(0.5+float64(float64(ratio-3.0)*0.1))), pyx.Fl(0.85)).F
				r1 := DbDetectFixed(ratio, 1)
				findings = append(findings, dbDetectFinding("output_waste", conf,
					r1+"x output/input ratio across "+strconv.FormatInt(sCount, 10)+" simple turns "+
						"("+ledger.DbDetectComma(sOut)+" output vs "+ledger.DbDetectComma(sIn)+" input tokens)",
					excess,
					"Output tokens are "+r1+"x higher than input on simple file operations. "+
						"This session could save ~"+ledger.DbDetectComma(excess)+" output tokens by requesting concise responses. "+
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
			vWaste = pyx.AddN(pyx.I(vWaste), pyx.I(t.out-2000)).I
		}
	}
	if verbose >= 3 && vWaste > 5000 {
		findings = append(findings, dbDetectFinding("output_waste", 0.65,
			strconv.FormatInt(verbose, 10)+" turns had >2K output tokens after simple file operations "+
				"(~"+ledger.DbDetectComma(vWaste)+" excess output tokens)",
			vWaste,
			"Found "+strconv.FormatInt(verbose, 10)+" cases of verbose responses to simple edits/reads. "+
				"~"+ledger.DbDetectComma(vWaste)+" output tokens could be saved with more targeted instructions.",
			verbose))
	}

	// Signal 3
	var msgs []string
	for _, t := range turns {
		if pyx.RuneLen(t.assistant) > 200 {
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
				rWaste += int64(pyx.RuneLen(msgs[j]) / 4)
			}
		}
	}
	if pairs >= 2 && rWaste > 5000 {
		findings = append(findings, dbDetectFinding("output_waste", 0.55,
			strconv.FormatInt(pairs, 10)+" pairs of similar assistant responses detected "+
				"(>"+dbDetectPct0(0.6)+" word overlap, ~"+ledger.DbDetectComma(rWaste)+" repeated tokens)",
			rWaste,
			"The model repeated similar explanations "+strconv.FormatInt(pairs, 10)+" times. "+
				"~"+ledger.DbDetectComma(rWaste)+" tokens could be saved. "+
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
func dbDetectRespondToBash(c *dbcore.DbCtx) ([]any, string) {
	path := filepath.Join(c.ClaudeDir, "settings.json")
	state := c.Memo("db_detect.respond_settings", func() any {
		f := platform.PtQReadJSON(path, false)
		switch f.State {
		case platform.JsonFileMissing:
			return "empty"
		case platform.JsonFileNotRegular, platform.JsonFileReadError:
			c.Warn("[token-optimizer] respond_to_bash: cannot read " + path)
			return "unknown" // PermissionError: None
		case platform.JsonFileBadUTF8, platform.JsonFileBadJSON:
			return "empty"
		}
		if o, ok := f.V.(pyx.JsonObj); ok {
			if v, present := pyx.JsonObjGet(o, "respondToBashCommands"); present && v == false {
				return "off"
			}
		}
		return "empty"
	}).(string)
	if state == "unknown" || state == "off" {
		return []any{}, ""
	}
	return []any{pyx.JsonObj{
		{K: "name", V: "respond_to_bash_commands"},
		{K: "confidence", V: 0.9},
		{K: "always_show", V: true},
		{K: "savings_tokens", V: int64(0)},
		{K: "evidence", V: "respondToBashCommands is not disabled in settings.json. " +
			"Since v2.1.186, Claude Code generates a model reply after every " +
			"/command and !bash output by default, spending output tokens on " +
			"unrequested replies."},
		{K: "suggestion", V: `Set "respondToBashCommands": false in ` + path + " " +
			"to stop Claude from generating unsolicited replies to command outputs."},
	}}, ""
}
