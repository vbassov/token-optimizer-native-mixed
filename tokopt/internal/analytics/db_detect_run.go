package analytics

// db_detect_run.go: the waste detectors the dashboard's coach runs (dashboard-contract.md,
// unit "coach-detectors"). It delivers no model key and registers no unit: coach-core calls the
// db_detect_ entry points below from its port of audit.generate_coach_data.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	detectors/registry.py: ALL_DETECTORS, run_all_detectors, triage        dbDetectRunAll, dbDetectTriage
//	detectors/__init__.py: jsonl_records, the findings cache, TranscriptRun db_detect_transcript.go
//	detectors/{retry_churn,tool_cascade,looping,bad_decomposition,
//	  wasteful_thinking}.py                                                db_detect_transcript.go
//	detectors/{overpowered,weak_model,output_waste,respond_to_bash,
//	  pdf_ingestion,websearch_routing}.py                                  db_detect_session.go
//	detectors/cache_instability.py                                         db_detect_cache.go
//	_measure/audit.py generate_coach_data 4250-4295 (recent sessions,
//	  CLAUDE.md content, best finding per name, triage)                    db_detect_sessions_windows.go
//
// Python exceptions: a detector that raises inside run_all_detectors is printed to stderr and
// skipped; here a detector returns its findings and a non-empty exc ("TypeName: message") for
// that case. Whatever this port cannot reproduce exactly (a str.lower() it cannot case-map, a
// repr it cannot print, an exotic value type) calls pyx.Fail("db_detect_<reason>"), and the reused
// collect / compute code's hand-offs become the same through dbcore.DbDetectGuard.
//
// Findings are pyx.Dict dicts in Python's key order; their numbers are int64 / float64 when computed
// here and json.Number when they come back from the findings cache (as json.loads gives them).

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbDetectNames is ALL_DETECTORS (registry order).
var dbDetectNames = []string{
	"respond_to_bash_commands", "retry_churn", "tool_cascade", "looping", "overpowered",
	"weak_model", "bad_decomposition", "wasteful_thinking", "output_waste", "cache_instability",
}

// dbDetectTranscriptNames is detectors.TRANSCRIPT_DETECTORS, in the order run_all_detectors fills
// `fresh` (the order the findings cache stores them in).
var dbDetectTranscriptNames = []string{"retry_churn", "tool_cascade", "looping", "bad_decomposition", "wasteful_thinking"}

const dbDetectTriageMinTokens = 5000 // registry._TRIAGE_MIN_TOKENS

// dbDetectRunAll mirrors detectors.registry.run_all_detectors(session_data) -> list[dict] for one
// session dict (a _parse_session_jsonl result plus "jsonl_path", "claude_md_content" and "turns",
// as generate_coach_data builds it): the findings with always_show or confidence > 0.3, sorted by
// confidence (descending, stable), config findings (always_show) deduplicated by name.
func dbDetectRunAll(c *dbcore.Ctx, session pyx.Dict) []pyx.Dict {
	run := dbDetectBeginTranscript(c, session)
	var pass *dbDetectPassResult
	var findings []pyx.Dict
	for _, name := range dbDetectNames {
		var results []any
		var exc string
		if cached, ok := run.cached[name]; ok {
			results = cached
		} else if dbcore.InList(dbDetectTranscriptNames, name) {
			if pass == nil {
				pass = dbDetectTranscriptPass(c, session)
			}
			results, exc = pass.results(name)
		} else {
			results, exc = dbDetectRunOne(c, name, session)
		}
		if exc == "" {
			exc = dbDetectKeep(results, &findings)
		}
		if exc != "" {
			c.Warn("[token-optimizer] detector " + name + " failed: " + exc)
		}
	}
	if pass != nil {
		dbDetectEndTranscript(c, session, run, pass)
	}
	for _, f := range findings {
		if n, ok := pyx.NumOf(pyx.DictGetOr(f, "confidence", int64(0))); ok && n.IsF && n.F != n.F {
			pyx.Fail("db_detect_nan_confidence") // sort with NaN keys: not reproduced
		}
	}
	sort.SliceStable(findings, func(i, j int) bool {
		return pyx.GT(dbDetectNumOf(pyx.DictGetOr(findings[i], "confidence", int64(0))),
			dbDetectNumOf(pyx.DictGetOr(findings[j], "confidence", int64(0))))
	})
	seen := map[string]bool{}
	out := make([]pyx.Dict, 0, len(findings))
	for _, f := range findings {
		if !pyx.PtQTruthy(pyx.DictGetOr(f, "always_show", nil)) {
			out = append(out, f)
			continue
		}
		name := pyx.DictGetOr(f, "name", nil)
		s, ok := name.(string)
		if !ok {
			pyx.Fail("db_detect_config_finding_name_not_str")
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, f)
		}
	}
	return out
}

// dbDetectRunOne runs one of the detectors that read the session dict, the settings or the
// working directory (not the transcript).
func dbDetectRunOne(c *dbcore.Ctx, name string, session pyx.Dict) ([]any, string) {
	switch name {
	case "respond_to_bash_commands":
		return dbDetectRespondToBash(c)
	case "overpowered":
		return dbDetectOverpowered(session)
	case "weak_model":
		return dbDetectWeakModel(session)
	case "output_waste":
		return dbDetectOutputWaste(session)
	case "cache_instability":
		return dbDetectCacheInstability(c, session)
	}
	pyx.Fail("db_detect_unknown_detector")
	return nil, ""
}

// dbDetectKeep is the `for r in (results or [])` loop of run_all_detectors: it appends what passes
// the filter and returns the exception a malformed result raises (the findings appended before it
// stay, as in Python).
func dbDetectKeep(results []any, findings *[]pyx.Dict) string {
	for _, r := range results {
		f, ok := r.(pyx.Dict)
		if !ok {
			return "AttributeError: result has no attribute 'get'"
		}
		if pyx.PtQTruthy(pyx.DictGetOr(f, "always_show", nil)) {
			*findings = append(*findings, f)
			continue
		}
		n, ok := pyx.NumOf(pyx.DictGetOr(f, "confidence", int64(0)))
		if !ok {
			return "TypeError: '>' not supported between the confidence and 'float'"
		}
		if pyx.GT(n, pyx.Fl(0.3)) {
			*findings = append(*findings, f)
		}
	}
	return ""
}

// dbDetectTriage mirrors detectors.registry.triage(findings) -> list: the findings with
// always_show, or with savings_tokens above 5000.
func dbDetectTriage(findings []pyx.Dict) []pyx.Dict {
	out := []pyx.Dict{}
	for _, f := range findings {
		if pyx.PtQTruthy(pyx.DictGetOr(f, "always_show", nil)) {
			out = append(out, f)
			continue
		}
		n, ok := pyx.NumOf(pyx.DictGetOr(f, "savings_tokens", int64(0)))
		if !ok {
			pyx.Fail("db_detect_triage_savings_not_number")
		}
		if pyx.GT(n, pyx.I(dbDetectTriageMinTokens)) {
			out = append(out, f)
		}
	}
	return out
}

// dbDetectBestByName is the best_by_name loop of generate_coach_data (audit.py:4289-4293): per
// finding name (first-seen order), the finding with the highest confidence (the earlier one on a tie).
func dbDetectBestByName(all []pyx.Dict) []pyx.Dict {
	var order []string
	best := map[string]pyx.Dict{}
	for _, f := range all {
		nv := pyx.DictGetOr(f, "name", "")
		name, ok := nv.(string)
		if !ok {
			pyx.Fail("db_detect_finding_name_not_str")
		}
		cur, seen := best[name]
		if !seen {
			order = append(order, name)
			best[name] = f
			continue
		}
		if pyx.GT(dbDetectNumOf(pyx.DictGetOr(f, "confidence", int64(0))), dbDetectNumOf(pyx.DictGetOr(cur, "confidence", int64(0)))) {
			best[name] = f
		}
	}
	out := make([]pyx.Dict, len(order))
	for i, n := range order {
		out[i] = best[n]
	}
	return out
}

// ---- websearch_routing ----------------------------------------------------------------------

var dbDetectWebTools = []string{"WebSearch", "WebFetch", "mcp__tavily__tavily_crawl"}

// dbDetectWebsearchRouting mirrors detectors.websearch_routing.detect_websearch_routing(trends) ->
// list[dict] for the trends dict (_collect_trends_data's result): one "websearch_routing" finding
// when the web search/fetch calls of the window are heavy, else [].
func dbDetectWebsearchRouting(trends any) []pyx.Dict {
	t, ok := trends.(pyx.Dict)
	if !ok {
		pyx.Fail("db_detect_websearch_trends_not_dict")
	}
	tc, ok := pyx.DictGetOr(t, "tool_calls", pyx.Dict{}).(pyx.Dict)
	if !ok {
		pyx.Fail("db_detect_websearch_tool_calls_not_dict")
	}
	var web int64
	for _, name := range dbDetectWebTools {
		web = pyx.AddN(pyx.I(web), pyx.I(dbDetectStrictInt(pyx.DictGetOr(tc, name, int64(0)), "websearch_calls"))).I
	}
	est := pyx.MulN(pyx.I(web), pyx.I(5000)).I
	sessions := pyx.DictGetOr(t, "session_count", int64(1))
	days := pyx.DictGetOr(t, "days", int64(30))
	if web < 5 || est < 50_000 {
		return []pyx.Dict{}
	}
	sn, ok := pyx.NumOf(sessions)
	if !ok {
		pyx.Fail("db_detect_websearch_session_count")
	}
	avg := pyx.DivN(pyx.I(web), pyx.MaxN(sn, pyx.I(1))).F
	if avg < 1.0 {
		return []pyx.Dict{}
	}
	conf := 0.5
	if avg >= 3 {
		conf = 0.7
	}
	return []pyx.Dict{{
		{K: "name", V: "websearch_routing"},
		{K: "confidence", V: conf},
		{K: "evidence", V: strconv.FormatInt(web, 10) + " web search/fetch calls across " + pyx.Str(sessions) +
			" sessions (" + pyx.Str(days) + "d), ~" + ledger.DbDetectComma(est) + " tokens of web content"},
		{K: "savings_tokens", V: est},
		{K: "suggestion", V: "Web results consumed ~" + ledger.DbDetectComma(est) + " tokens (" + DbDetectFixed(avg, 1) +
			" calls/session avg). Run research in subagents so web content stays in their context (not yours). " +
			"Use search APIs (Exa, Perplexity) for focused snippets instead of full page dumps."},
		{K: "occurrence_count", V: web},
	}}
}

// ---- pdf_ingestion ----------------------------------------------------------------------------

// ---- value and text helpers ---------------------------------------------------------------------

// dbDetectNumOf is a finding's number (a non-number hands off: Python's comparison would raise).
func dbDetectNumOf(v any) pyx.Num {
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("db_detect_compare_non_number")
	}
	return n
}

// dbDetectStrictInt is a value Python adds as an int; a float or another type hands off.
func dbDetectStrictInt(v any, what string) int64 {
	n, ok := pyx.NumOf(v)
	if !ok || n.IsF {
		pyx.Fail("db_detect_" + what + "_not_int")
	}
	return n.I
}

// dbDetectIsZero is `v == 0` for a decoded JSON value (a non-number is never equal).
func dbDetectIsZero(v any) bool {
	n, ok := pyx.NumOf(v)
	if !ok {
		return false
	}
	if n.IsF {
		return n.F == 0
	}
	return n.I == 0
}

// DbDetectCommaN is format(n, ",") for a Python number (an int; a float hands off).
func DbDetectCommaN(n pyx.Num) string {
	if n.IsF {
		pyx.Fail("db_detect_comma_format_of_float")
	}
	return ledger.DbDetectComma(n.I)
}

// DbDetectFixed is format(f, ".Nf") (correctly rounded, like CPython's dtoa).
func DbDetectFixed(f float64, prec int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		pyx.Fail("db_detect_format_non_finite")
	}
	return strconv.FormatFloat(f, 'f', prec, 64)
}

// dbDetectPct0 is format(f, ".0%"): f * 100 (one float multiply), ".0f", then "%".
func dbDetectPct0(f float64) string { return DbDetectFixed(float64(f*100), 0) + "%" }

// dbDetectFoldContains is `word in text.lower()` for an ASCII word. Only A-Z, U+212A (KELVIN
// SIGN -> "k") and U+0130 (-> "i" + U+0307) lowercase to ASCII; every other non-ASCII character
// stays non-ASCII and cannot take part in an ASCII match, so no Unicode tables are needed.
func dbDetectFoldContains(text, word string) bool {
	if pyx.PtQASCII(text) {
		return strings.Contains(strings.ToLower(text), word)
	}
	b := make([]byte, 0, len(text))
	for _, r := range text {
		switch {
		case r >= 'A' && r <= 'Z':
			b = append(b, byte(r+32))
		case r < 0x80:
			b = append(b, byte(r))
		case r == 0x212A:
			b = append(b, 'k')
		case r == 0x130:
			b = append(b, 'i', 0x80)
		default:
			b = append(b, 0x80)
		}
	}
	return strings.Contains(string(b), word)
}

// dbDetectLower is str.lower(): pyx.Lower (pyre.go), Go's simple lowercase mapping plus CPython's
// special cases (U+0130, final sigma). Characters whose classification may differ between Go's
// and CPython's Unicode tables hand off.
func dbDetectLower(s string) string {
	if pyx.PtQASCII(s) {
		return strings.ToLower(s)
	}
	if !utf8.ValidString(s) || pyx.UnicodeRisky(s) {
		pyx.Fail("db_detect_lower_unicode")
	}
	return pyx.Lower(s)
}

// dbDetectWordSet is set(text.lower().split()).
func dbDetectWordSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range pyx.SplitSpace(dbDetectLower(text)) {
		out[w] = true
	}
	return out
}

// dbDetectJaccard is |a & b| / |a | b| (0.0 when either is empty).
func dbDetectJaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0.0
	}
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	return float64(float64(inter) / float64(union))
}

// dbDetectStr is str(v) for a decoded JSON value (repr for containers).
func dbDetectStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return DbDetectRepr(v)
}

// DbDetectRepr is repr(v) for a decoded JSON value, any text (checkpoint.UpsRepr's isprintable rules).
func DbDetectRepr(v any) string {
	switch x := v.(type) {
	case string:
		return pyx.UpsRepr(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = DbDetectRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyx.Dict:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = pyx.UpsRepr(kv.K) + ": " + DbDetectRepr(kv.V)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	s, ok := pyx.StrScalar(v)
	if !ok {
		if f, isF := v.(float64); isF {
			return pyx.FloatStr(f)
		}
		pyx.Fail("db_detect_repr_type")
	}
	return s
}

// dbDetectText is a file's text as open(..., encoding="utf-8", errors="replace").read() gives it:
// one U+FFFD per invalid sequence, universal newlines.
func dbDetectText(data []byte) string {
	s := pyx.CmDecodeUTF8Replace(data)
	if strings.IndexByte(s, '\r') < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// dbDetectFinding builds one finding dict (name, confidence, evidence, savings_tokens, suggestion,
// occurrence_count), the shape of every session detector.
func dbDetectFinding(name string, conf float64, evidence string, savings any, suggestion string, occurrences any) pyx.Dict {
	return pyx.Dict{
		{K: "name", V: name}, {K: "confidence", V: conf}, {K: "evidence", V: evidence}, {K: "savings_tokens", V: savings},
		{K: "suggestion", V: suggestion}, {K: "occurrence_count", V: occurrences},
	}
}
