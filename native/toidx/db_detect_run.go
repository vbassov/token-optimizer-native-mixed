package main

// db_detect_run.go: the waste detectors the dashboard's coach runs (native/dashboard-contract.md,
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
// repr it cannot print, an exotic value type) calls ptQFail("db_detect_<reason>"), and the reused
// collect / compute code's hand-offs become the same through dbDetectGuard.
//
// Findings are pyObj dicts in Python's key order; their numbers are int64 / float64 when computed
// here and json.Number when they come back from the findings cache (as json.loads gives them).

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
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

// dbDetectGuard turns a hand-off of the reused collect / compute code (colFail, colDBFail, fb)
// into ptQFail. Every entry point that reaches that code defers it.
func dbDetectGuard() {
	switch r := recover().(type) {
	case nil:
	case colHandoff:
		ptQFail("db_detect_" + colReasonSlug(r.why))
	case colDBError:
		ptQFail("db_detect_db_error")
	case fallbackErr:
		ptQFail("db_detect_" + colReasonSlug(r.reason))
	default:
		panic(r)
	}
}

// dbDetectRunAll mirrors detectors.registry.run_all_detectors(session_data) -> list[dict] for one
// session dict (a _parse_session_jsonl result plus "jsonl_path", "claude_md_content" and "turns",
// as generate_coach_data builds it): the findings with always_show or confidence > 0.3, sorted by
// confidence (descending, stable), config findings (always_show) deduplicated by name.
func dbDetectRunAll(c *dbCtx, session pyObj) []pyObj {
	run := dbDetectBeginTranscript(c, session)
	var pass *dbDetectPassResult
	var findings []pyObj
	for _, name := range dbDetectNames {
		var results []any
		var exc string
		if cached, ok := run.cached[name]; ok {
			results = cached
		} else if dbInList(dbDetectTranscriptNames, name) {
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
		if n, ok := ptQNumOf(ptQGet(f, "confidence", int64(0))); ok && n.isF && n.f != n.f {
			ptQFail("db_detect_nan_confidence") // sort with NaN keys: not reproduced
		}
	}
	sort.SliceStable(findings, func(i, j int) bool {
		return pyGT(dbDetectNumOf(ptQGet(findings[i], "confidence", int64(0))),
			dbDetectNumOf(ptQGet(findings[j], "confidence", int64(0))))
	})
	seen := map[string]bool{}
	out := make([]pyObj, 0, len(findings))
	for _, f := range findings {
		if !ptQTruthy(ptQGet(f, "always_show", nil)) {
			out = append(out, f)
			continue
		}
		name := ptQGet(f, "name", nil)
		s, ok := name.(string)
		if !ok {
			ptQFail("db_detect_config_finding_name_not_str")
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
func dbDetectRunOne(c *dbCtx, name string, session pyObj) ([]any, string) {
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
	ptQFail("db_detect_unknown_detector")
	return nil, ""
}

// dbDetectKeep is the `for r in (results or [])` loop of run_all_detectors: it appends what passes
// the filter and returns the exception a malformed result raises (the findings appended before it
// stay, as in Python).
func dbDetectKeep(results []any, findings *[]pyObj) string {
	for _, r := range results {
		f, ok := r.(pyObj)
		if !ok {
			return "AttributeError: result has no attribute 'get'"
		}
		if ptQTruthy(ptQGet(f, "always_show", nil)) {
			*findings = append(*findings, f)
			continue
		}
		n, ok := ptQNumOf(ptQGet(f, "confidence", int64(0)))
		if !ok {
			return "TypeError: '>' not supported between the confidence and 'float'"
		}
		if pyGT(n, pyFl(0.3)) {
			*findings = append(*findings, f)
		}
	}
	return ""
}

// dbDetectTriage mirrors detectors.registry.triage(findings) -> list: the findings with
// always_show, or with savings_tokens above 5000.
func dbDetectTriage(findings []pyObj) []pyObj {
	out := []pyObj{}
	for _, f := range findings {
		if ptQTruthy(ptQGet(f, "always_show", nil)) {
			out = append(out, f)
			continue
		}
		n, ok := ptQNumOf(ptQGet(f, "savings_tokens", int64(0)))
		if !ok {
			ptQFail("db_detect_triage_savings_not_number")
		}
		if pyGT(n, pyI(dbDetectTriageMinTokens)) {
			out = append(out, f)
		}
	}
	return out
}

// dbDetectBestByName is the best_by_name loop of generate_coach_data (audit.py:4289-4293): per
// finding name (first-seen order), the finding with the highest confidence (the earlier one on a tie).
func dbDetectBestByName(all []pyObj) []pyObj {
	var order []string
	best := map[string]pyObj{}
	for _, f := range all {
		nv := ptQGet(f, "name", "")
		name, ok := nv.(string)
		if !ok {
			ptQFail("db_detect_finding_name_not_str")
		}
		cur, seen := best[name]
		if !seen {
			order = append(order, name)
			best[name] = f
			continue
		}
		if pyGT(dbDetectNumOf(ptQGet(f, "confidence", int64(0))), dbDetectNumOf(ptQGet(cur, "confidence", int64(0)))) {
			best[name] = f
		}
	}
	out := make([]pyObj, len(order))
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
func dbDetectWebsearchRouting(trends any) []pyObj {
	t, ok := trends.(pyObj)
	if !ok {
		ptQFail("db_detect_websearch_trends_not_dict")
	}
	tc, ok := ptQGet(t, "tool_calls", pyObj{}).(pyObj)
	if !ok {
		ptQFail("db_detect_websearch_tool_calls_not_dict")
	}
	var web int64
	for _, name := range dbDetectWebTools {
		web = pyAddN(pyI(web), pyI(dbDetectStrictInt(ptQGet(tc, name, int64(0)), "websearch_calls"))).i
	}
	est := pyMulN(pyI(web), pyI(5000)).i
	sessions := ptQGet(t, "session_count", int64(1))
	days := ptQGet(t, "days", int64(30))
	if web < 5 || est < 50_000 {
		return []pyObj{}
	}
	sn, ok := ptQNumOf(sessions)
	if !ok {
		ptQFail("db_detect_websearch_session_count")
	}
	avg := pyDivN(pyI(web), pyMaxN(sn, pyI(1))).f
	if avg < 1.0 {
		return []pyObj{}
	}
	conf := 0.5
	if avg >= 3 {
		conf = 0.7
	}
	return []pyObj{{
		{"name", "websearch_routing"},
		{"confidence", conf},
		{"evidence", strconv.FormatInt(web, 10) + " web search/fetch calls across " + ptQStr(sessions) +
			" sessions (" + ptQStr(days) + "d), ~" + dbDetectComma(est) + " tokens of web content"},
		{"savings_tokens", est},
		{"suggestion", "Web results consumed ~" + dbDetectComma(est) + " tokens (" + dbDetectFixed(avg, 1) +
			" calls/session avg). Run research in subagents so web content stays in their context (not yours). " +
			"Use search APIs (Exa, Perplexity) for focused snippets instead of full page dumps."},
		{"occurrence_count", web},
	}}
}

// ---- pdf_ingestion ----------------------------------------------------------------------------

// dbDetectPDFIngestionInline mirrors detectors.pdf_ingestion.detect_pdf_ingestion_inline(file_path,
// file_size_bytes, ext) -> dict | None (nil): the token-cost finding for an expensive binary read.
// (The read_cache hook calls it; its hook port is prr_plan.go's prrBinaryFinding.)
func dbDetectPDFIngestionInline(filePath string, size int64, ext string) pyObj {
	docs := map[string]bool{".pdf": true, ".docx": true, ".xlsx": true, ".pptx": true}
	media := map[string]bool{".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".bmp": true, ".webp": true}
	if !docs[ext] && !media[ext] || size < 1024 {
		return nil
	}
	mb := float64(float64(size) / float64(1024*1024))
	tpm := 1500.0
	if docs[ext] {
		tpm = 2500
	}
	est := pyTruncInt(float64(mb * tpm))
	suggestion := "Consider extracting text content first, or describe what you need from this file."
	if ext == ".pdf" {
		suggestion = "Extract text first (`pdftotext`), read specific pages (pages: param), or summarize externally."
	}
	return pyObj{
		{"name", "pdf_ingestion"},
		{"confidence", 0.9},
		{"evidence", ext + " file, " + dbDetectFixed(mb, 1) + "MB, ~" + dbDetectComma(est) + " estimated tokens"},
		{"savings_tokens", est},
		{"suggestion", suggestion},
		{"occurrence_count", int64(1)},
	}
}

// ---- value and text helpers ---------------------------------------------------------------------

// dbDetectNumOf is a finding's number (a non-number hands off: Python's comparison would raise).
func dbDetectNumOf(v any) pyNum {
	n, ok := ptQNumOf(v)
	if !ok {
		ptQFail("db_detect_compare_non_number")
	}
	return n
}

// dbDetectStrictInt is a value Python adds as an int; a float or another type hands off.
func dbDetectStrictInt(v any, what string) int64 {
	n, ok := ptQNumOf(v)
	if !ok || n.isF {
		ptQFail("db_detect_" + what + "_not_int")
	}
	return n.i
}

// dbDetectIsZero is `v == 0` for a decoded JSON value (a non-number is never equal).
func dbDetectIsZero(v any) bool {
	n, ok := ptQNumOf(v)
	if !ok {
		return false
	}
	if n.isF {
		return n.f == 0
	}
	return n.i == 0
}

// dbDetectComma is format(n, ",") for an int.
func dbDetectComma(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// dbDetectCommaN is format(n, ",") for a Python number (an int; a float hands off).
func dbDetectCommaN(n pyNum) string {
	if n.isF {
		ptQFail("db_detect_comma_format_of_float")
	}
	return dbDetectComma(n.i)
}

// dbDetectFixed is format(f, ".Nf") (correctly rounded, like CPython's dtoa).
func dbDetectFixed(f float64, prec int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		ptQFail("db_detect_format_non_finite")
	}
	return strconv.FormatFloat(f, 'f', prec, 64)
}

// dbDetectPct0 is format(f, ".0%"): f * 100 (one float multiply), ".0f", then "%".
func dbDetectPct0(f float64) string { return dbDetectFixed(float64(f*100), 0) + "%" }

// dbDetectFoldContains is `word in text.lower()` for an ASCII word. Only A-Z, U+212A (KELVIN
// SIGN -> "k") and U+0130 (-> "i" + U+0307) lowercase to ASCII; every other non-ASCII character
// stays non-ASCII and cannot take part in an ASCII match, so no Unicode tables are needed.
func dbDetectFoldContains(text, word string) bool {
	if ptQASCII(text) {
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

// dbDetectLower is str.lower(): Go's simple lowercase mapping plus CPython's one unconditional
// special case (U+0130). Final sigma (context dependent) and characters whose classification may
// differ between Go's and CPython's Unicode tables hand off.
func dbDetectLower(s string) string {
	if ptQASCII(s) {
		return strings.ToLower(s)
	}
	if !utf8.ValidString(s) || pyUnicodeRisky(s) || strings.ContainsRune(s, 0x3A3) {
		ptQFail("db_detect_lower_unicode")
	}
	return strings.ToLower(strings.ReplaceAll(s, "İ", "i̇"))
}

// dbDetectWordSet is set(text.lower().split()).
func dbDetectWordSet(text string) map[string]bool {
	out := map[string]bool{}
	for _, w := range pyFields(dbDetectLower(text)) {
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
	return dbDetectRepr(v)
}

// dbDetectRepr is repr(v) for a decoded JSON value, any text (upsRepr's isprintable rules).
func dbDetectRepr(v any) string {
	switch x := v.(type) {
	case string:
		return upsRepr(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = dbDetectRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = upsRepr(kv.k) + ": " + dbDetectRepr(kv.v)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	s, ok := pyStrScalar(v)
	if !ok {
		if f, isF := v.(float64); isF {
			return pyFloatStr(f)
		}
		ptQFail("db_detect_repr_type")
	}
	return s
}

// dbDetectText is a file's text as open(..., encoding="utf-8", errors="replace").read() gives it:
// universal newlines. Invalid UTF-8 ("replace" is not reproduced) hands off.
func dbDetectText(data []byte) string {
	if !utf8.Valid(data) {
		ptQFail("db_detect_text_not_utf8")
	}
	s := string(data)
	if strings.IndexByte(s, '\r') < 0 {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// dbDetectFinding builds one finding dict (name, confidence, evidence, savings_tokens, suggestion,
// occurrence_count), the shape of every session detector.
func dbDetectFinding(name string, conf float64, evidence string, savings any, suggestion string, occurrences any) pyObj {
	return pyObj{
		{"name", name}, {"confidence", conf}, {"evidence", evidence}, {"savings_tokens", savings},
		{"suggestion", suggestion}, {"occurrence_count", occurrences},
	}
}
