package quality

// pt_quality_ckrender.go: the checkpoint markdown:
// continuity._checkpoint_section,
// _cap_section_lines, _render_checkpoint_sections, _checkpoint_sections, the
// fill phrase helpers they call (quality_archive._format_context_fill,
// _format_window_note, _format_reduced_window_note, _format_window_size,
// _safe_note_text) and runtime._strip_ansi.
//
// The state is the generic tree extractSessionState builds, after
// redact_credentials_deep. Anything Python would crash on (a missing "text", a
// container formatted into an f-string) hands off.

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

var (
	ptQAnsiEscapeRe = pyx.LazyPy(`\x1b\[[0-9;:<=>?]*[ -/]*[@-~]`+
		`|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`+
		`|\x1b[()][0-2A-Z]`+
		`|\x1b[@-Z\\-_]`+
		`|\x1b\]`+
		`|\x1b\[[\x00-\x1f]*[ -/]*[@-~]`+
		`|\x1b\[`, 0)
	ptQBelRe = pyx.LazyPy(`\x07`, 0)
)

const ptQWindowSourceMaxChars = 48

// PtQStripANSI is runtime._strip_ansi for a str.
func PtQStripANSI(s string) string {
	if !strings.ContainsRune(s, 0x1b) && !strings.ContainsRune(s, 7) {
		return s
	}
	s = pyx.ReSub(ptQAnsiEscapeRe(), s, func(*regexp2.Match) string { return "" }, 0)
	return pyx.ReSub(ptQBelRe(), s, func(*regexp2.Match) string { return "" }, 0)
}

// ---- fill phrases -----------------------------------------------------------------------

// ptQPyInt is int(v) for a decoded JSON value: ok=false where Python raises
// TypeError, ValueError or OverflowError (the callers catch all three).
func ptQPyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil, []any, pyx.Dict, map[string]any:
		return 0, false
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			pyx.Fail("int() of an unusual str")
		}
		return n, valid
	}
	n, ok := pyx.NumOf(v)
	if !ok {
		pyx.Fail("int() of an unexpected type")
	}
	if !n.IsF {
		return n.I, true
	}
	if n.F != n.F || math.IsInf(n.F, 0) {
		return 0, false
	}
	if n.F >= 9.2e18 || n.F <= -9.2e18 {
		pyx.Fail("int() of a huge float")
	}
	return pyx.TruncInt(n.F), true
}

// ptQFormatWindowSize is _format_window_size(window).
func ptQFormatWindowSize(window int64) string {
	if window >= 1_000_000 && window%1_000_000 == 0 {
		return strconv.FormatInt(window/1_000_000, 10) + "M"
	}
	if window >= 1000 {
		return strconv.FormatInt(window/1000, 10) + "k"
	}
	return strconv.FormatInt(window, 10)
}

// ptQSafeNoteText is _safe_note_text(text, extra, limit) (limit < 0: None).
func ptQSafeNoteText(text any, extra string, limit int) string {
	var s string
	if pyx.PtQTruthy(text) {
		var isStr bool
		if s, isStr = text.(string); !isStr {
			pyx.Fail("_safe_note_text of a non-str")
		}
	}
	var b strings.Builder // a byte that is not UTF-8 is neither a letter nor a number: dropped, as a surrogate is
	for _, c := range s {
		if unicode.IsLetter(c) || unicode.IsNumber(c) || strings.ContainsRune(" _-:/+"+extra, c) {
			b.WriteRune(c)
		}
	}
	out := strings.Join(strings.FieldsFunc(b.String(), pyx.IsPySpace), " ")
	if limit >= 0 {
		out = pyx.RuneHead(out, limit)
	}
	return pyx.StripSpace(out)
}

// ptQFormatReducedWindowNote is _format_reduced_window_note.
func ptQFormatReducedWindowNote(cached pyx.Dict, modelWindow int64, modelSize string) string {
	if !pyx.PtQTruthy(pyx.DictGetOr(cached, "compact_window_reduced", nil)) {
		return ""
	}
	compact, ok := ptQPyInt(PtQOr(pyx.DictGetOr(cached, "compact_window", nil), int64(0)))
	if !ok {
		return ""
	}
	if !(0 < compact && compact < modelWindow) {
		return ""
	}
	modelFill := pyx.DictGetOr(cached, "model_fill_pct", nil)
	var fillNum pyx.Num
	haveFill := false
	if n, isNum := pyx.NumOf(modelFill); isNum {
		fillNum, haveFill = n, true
	} else if f, isNum := pyx.NumOf(pyx.DictGetOr(cached, "fill_pct", nil)); isNum {
		fillNum = pyx.DivN(pyx.MulN(f, pyx.I(compact)), pyx.I(modelWindow))
		haveFill = true
	}
	share := ""
	if haveFill {
		share = PtQFmt0f(fillNum) + "% of "
	}
	source := ptQSafeNoteText(pyx.DictGetOr(cached, "compact_window_source", nil), "=.[]'", 64)
	origin := ""
	if source != "" {
		origin = ", source: " + source
	}
	return " (of " + ptQFormatWindowSize(compact) + " compact window, " + share + modelSize + " model window" + origin + ")"
}

// PtQFmt0f is format(x, ".0f").
func PtQFmt0f(n pyx.Num) string {
	f := n.Float()
	if f != f || math.IsInf(f, 0) {
		pyx.Fail("format of a non-finite float")
	}
	return strconv.FormatFloat(f, 'f', 0, 64)
}

// PtQFormatWindowNote is _format_window_note(cached).
func PtQFormatWindowNote(cached pyx.Dict) string {
	w := pyx.DictGetOr(cached, "model_context_window", nil)
	if !pyx.PtQTruthy(w) {
		return ""
	}
	window, ok := ptQPyInt(w)
	if !ok || window <= 0 {
		return ""
	}
	size := ptQFormatWindowSize(window)
	if reduced := ptQFormatReducedWindowNote(cached, window, size); reduced != "" {
		return reduced
	}
	src := pyx.DictGetOr(cached, "model_context_window_source", nil)
	if !pyx.PtQTruthy(src) {
		src = ""
	}
	srcStr, isStr := src.(string)
	if !isStr {
		pyx.Fail("model_context_window_source that is not a str")
	}
	srcStr = pyx.StripSpace(strings.SplitN(strings.SplitN(srcStr, ".", 2)[0], "(", 2)[0])
	source := ptQSafeNoteText(srcStr, "", ptQWindowSourceMaxChars)
	if source != "" {
		return " (" + size + " window, source: " + source + ")"
	}
	return " (" + size + " window)"
}

// PtQFormatContextFill is _format_context_fill(fill_pct, cached).
func PtQFormatContextFill(fillPct any, cachedAny any) string {
	cached, _ := cachedAny.(pyx.Dict)
	if cachedAny != nil && cached == nil {
		if pyx.PtQTruthy(cachedAny) {
			pyx.Fail("cached window dict that is not a dict")
		}
	}
	var modelWindow, compact int64
	mw, ok1 := ptQPyInt(PtQOr(pyx.DictGetOr(cached, "model_context_window", nil), int64(0)))
	cw, ok2 := ptQPyInt(PtQOr(pyx.DictGetOr(cached, "compact_window", nil), int64(0)))
	if ok1 && ok2 {
		modelWindow, compact = mw, cw
	}
	fill, fillIsNum := pyx.NumOf(fillPct)
	if pyx.PtQTruthy(pyx.DictGetOr(cached, "compact_window_reduced", nil)) && 0 < compact && compact < modelWindow && fillIsNum {
		modelFill, isNum := pyx.NumOf(pyx.DictGetOr(cached, "model_fill_pct", nil))
		if !isNum {
			modelFill = pyx.DivN(pyx.MulN(fill, pyx.I(compact)), pyx.I(modelWindow))
		}
		source := ptQSafeNoteText(pyx.DictGetOr(cached, "compact_window_source", nil), "=.[]'", 64)
		origin := ""
		if source != "" {
			origin = ", source: " + source
		}
		return PtQFmt0f(modelFill) + "% of " + ptQFormatWindowSize(modelWindow) + " window (auto-compact at " +
			ptQFormatWindowSize(compact) + ", " + PtQFmt0f(fill) + "% of the way there" + origin + ")"
	}
	if !fillIsNum {
		return "?%"
	}
	return PtQFmt0f(fill) + "%" + PtQFormatWindowNote(cached)
}

// ---- sections ----------------------------------------------------------------------------

type ptQSection struct {
	title    string
	lines    []string
	tier     string // "" is "optional"
	maxChars int    // 0 is None
	cut      int    // 0 is None (50 at render time)
}

// ptQCapSectionLines is _cap_section_lines(lines, max_chars).
func ptQCapSectionLines(lines []string, maxChars int) ([]string, int) {
	if maxChars == 0 || len(lines) <= 1 {
		return append([]string(nil), lines...), 0
	}
	kept := []string{lines[0]}
	used := pyx.RuneLen(lines[0])
	omitted := 0
	for _, ln := range lines[1:] {
		add := pyx.RuneLen(ln) + 1
		if used+add > maxChars {
			omitted++
			continue
		}
		kept = append(kept, ln)
		used += add
	}
	return kept, omitted
}

type ptQRenderItem struct {
	title   string
	tier    string
	cut     int
	lines   []string
	dropped int
}

// ptQRenderCheckpointSections is _render_checkpoint_sections(sections) with the
// default budget argument (budget = _CHECKPOINT_RENDER_BUDGET).
func ptQRenderCheckpointSections(sections []ptQSection, budget int64) string {
	budget = max(400, budget)
	var items []*ptQRenderItem
	for _, s := range sections {
		var lines []string
		for _, l := range s.lines {
			if pyx.StripSpace(l) != "" {
				lines = append(lines, l)
			}
		}
		if len(lines) == 0 {
			continue
		}
		kept, omitted := ptQCapSectionLines(lines, s.maxChars)
		cut := s.cut
		if cut == 0 {
			cut = 50
		}
		tier := s.tier
		if tier == "" {
			tier = "optional"
		}
		items = append(items, &ptQRenderItem{s.title, tier, cut, kept, omitted})
	}
	markerLen := pyx.RuneLen("- … (000 lines omitted; full state in the .json sidecar)") + 1
	size := func(it *ptQRenderItem) int {
		if len(it.lines) == 0 {
			return 0
		}
		n := 0
		for _, l := range it.lines {
			n += pyx.RuneLen(l) + 1
		}
		if it.dropped > 0 {
			n += markerLen
		}
		return n
	}
	total := func() int {
		t := 0
		for _, it := range items {
			t += size(it)
		}
		return t + 2*max(0, len(items)-1)
	}
	for guard := 0; int64(total()) > budget && guard < 20000; guard++ {
		var optionals, keeps []*ptQRenderItem
		for _, it := range items {
			if it.tier == "hard" || len(it.lines) <= 1 {
				continue
			}
			if it.tier == "optional" {
				optionals = append(optionals, it)
			} else if it.tier == "keep" {
				keeps = append(keeps, it)
			}
		}
		var victim *ptQRenderItem
		switch {
		case len(optionals) > 0:
			victim = optionals[0]
			for _, it := range optionals[1:] {
				if it.cut > victim.cut || it.cut == victim.cut &&
					(size(it) > size(victim) || size(it) == size(victim) && it.title > victim.title) {
					victim = it
				}
			}
		case len(keeps) > 0:
			victim = keeps[0]
			for _, it := range keeps[1:] {
				if size(it) > size(victim) || size(it) == size(victim) && it.title > victim.title {
					victim = it
				}
			}
		default:
			guard = 20000
			continue
		}
		content := victim.lines[1:]
		remove := max(1, len(content)/2)
		keep := len(content) - remove
		if keep < 0 {
			keep = 0
		}
		victim.lines = append([]string{victim.lines[0]}, content[:keep]...)
		victim.dropped += remove
	}
	var out []string
	for _, it := range items {
		if len(it.lines) == 0 {
			continue
		}
		secLines := append([]string(nil), it.lines...)
		if it.dropped > 0 {
			secLines = append(secLines, "- … ("+strconv.Itoa(it.dropped)+" lines omitted; full state in the .json sidecar)")
		}
		out = append(out, strings.Join(secLines, "\n"))
	}
	return strings.Join(out, "\n\n")
}

// ptQItemText is item["text"] for a "- " + item["text"] line.
func ptQItemText(item any) string {
	d, ok := item.(pyx.Dict)
	if !ok {
		pyx.Fail("checkpoint item that is not a dict")
	}
	v, has := pyx.DictGet(d, "text")
	s, isStr := v.(string)
	if !has || !isStr {
		pyx.Fail("checkpoint item without a str text")
	}
	return s
}

// ptQDictItemsText is [f"- {c.get('text', ”)}" for c in items if
// isinstance(c, dict) and c.get("text")] (no heading).
func ptQDictItemsText(items any) []string {
	l, isList := items.([]any)
	if !isList {
		if pyx.PtQTruthy(items) {
			pyx.Fail("checkpoint list that is not a list")
		}
		return nil
	}
	var out []string
	for _, c := range l {
		d, ok := c.(pyx.Dict)
		if !ok || !pyx.PtQTruthy(pyx.DictGetOr(d, "text", nil)) {
			continue
		}
		out = append(out, "- "+pyx.Str(pyx.DictGetOr(d, "text", "")))
	}
	return out
}

func ptQOrList(v any) []any {
	if !pyx.PtQTruthy(v) {
		return nil
	}
	l, ok := v.([]any)
	if !ok {
		pyx.Fail("expected a list")
	}
	return l
}

// ptQCheckpointSections is _checkpoint_sections(state, quality_summary,
// archive_entries). qualitySummary is nil for None.
func ptQCheckpointSections(state pyx.Dict, qualitySummary pyx.Dict, archiveEntries []pyx.Dict) []ptQSection {
	tsTask, _ := PtQOr(pyx.DictGetOr(state, "task_state", nil), pyx.Dict{}).(pyx.Dict)
	var sections []ptQSection
	add := func(title string, lines []string, tier string, maxChars, cut int) {
		sections = append(sections, ptQSection{title, lines, tier, maxChars, cut})
	}
	currentStep, _ := pyx.DictGetOr(state, "current_step", nil).(pyx.Dict)

	direction := ptQOrList(pyx.DictGetOr(tsTask, "current_direction", nil))
	if len(direction) > 0 {
		lines := []string{"## Current direction"}
		for _, it := range direction {
			lines = append(lines, "- "+ptQItemText(it))
		}
		add("Current direction", lines, "hard", 0, 0)
	}
	if obj, ok := PtQOr(pyx.DictGetOr(tsTask, "objective", nil), pyx.Dict{}).(pyx.Dict); ok && pyx.PtQTruthy(pyx.DictGetOr(obj, "text", nil)) {
		add("Session began", []string{"## Session began", "Session began with: " + pyx.RuneHead(pyx.Str(pyx.DictGetOr(obj, "text", nil)), 200)}, "optional", 0, 999)
	}
	conLines := append([]string{"## User Constraints"}, ptQDictItemsText(pyx.DictGetOr(tsTask, "user_constraints", nil))...)
	if len(conLines) > 1 {
		add("User Constraints", conLines, "hard", 0, 0)
	}
	if nxt, ok := PtQOr(pyx.DictGetOr(tsTask, "next_action", nil), pyx.Dict{}).(pyx.Dict); ok && pyx.PtQTruthy(pyx.DictGetOr(nxt, "text", nil)) {
		srcKind := "?"
		if src, isObj := PtQOr(pyx.DictGetOr(nxt, "source", nil), pyx.Dict{}).(pyx.Dict); isObj {
			srcKind = pyx.Str(pyx.DictGetOr(src, "kind", "?"))
		}
		title := "Next Action"
		if pyx.DictGetOr(nxt, "basis", nil) == "assistant_statement" {
			title = "Last assistant statement (no tracked next step)"
		}
		add(title, []string{"## " + title, "- " + pyx.Str(pyx.DictGetOr(nxt, "text", nil)),
			"  (basis: " + pyx.Str(PtQOr(pyx.DictGetOr(nxt, "basis", nil), "unknown")) + "; source: " + srcKind + ")"}, "hard", 700, 0)
	}

	lastUser := ptQNeedStr(pyx.DictGetOr(currentStep, "last_user", ""), "last_user")
	if lastUser != "" && len(direction) == 0 {
		add("Active Task", []string{"## Active Task", lastUser}, "keep", 1200, 0)
	}
	todoMarker := map[string]string{"completed": "[x]", "in_progress": "[~]", "pending": "[ ]"}
	reqLines := []string{"## Requirements"}
	for _, r := range ptQOrList(pyx.DictGetOr(tsTask, "requirements", nil)) {
		d, ok := r.(pyx.Dict)
		if !ok || !pyx.PtQTruthy(pyx.DictGetOr(d, "text", nil)) {
			continue
		}
		st := pyx.Str(PtQOr(pyx.DictGetOr(d, "status", nil), ""))
		mark, known := todoMarker[st]
		if !known {
			mark = "[?]"
		}
		line := "- " + mark + " " + pyx.Str(pyx.DictGetOr(d, "text", nil))
		if st != "" && !known {
			line += " (" + st + ")"
		}
		reqLines = append(reqLines, line)
	}
	if todos, _ := pyx.DictGetOr(state, "todos", nil).([]any); len(reqLines) == 1 && len(todos) > 0 {
		for i, t := range todos {
			if i >= 12 {
				break
			}
			pair, ok := t.([]any)
			if !ok || len(pair) != 2 {
				pyx.Fail("todo that is not a pair")
			}
			mark := "[?]"
			switch st := pair[1].(type) {
			case string:
				if m, known := todoMarker[st]; known {
					mark = m
				}
			case []any, pyx.Dict:
				pyx.Fail("unhashable todo status")
			}
			reqLines = append(reqLines, "- "+mark+" "+pyx.Str(pair[0]))
		}
	}
	if len(reqLines) > 1 {
		add("Requirements", reqLines, "keep", 3000, 0)
	}
	if l := ptQDictItemsText(pyx.DictGetOr(tsTask, "verified_facts", nil)); len(l) > 0 {
		add("Verified Facts", append([]string{"## Verified Facts"}, l...), "keep", 2000, 0)
	}
	if checks := ptQOrList(pyx.DictGetOr(tsTask, "checks", nil)); len(checks) > 0 {
		lines := []string{"## Checks Run"}
		for _, c := range checks {
			d, ok := c.(pyx.Dict)
			if !ok {
				continue
			}
			lines = append(lines, "- "+pyx.Str(pyx.DictGetOr(d, "tool", "?"))+" "+pyx.Str(pyx.DictGetOr(d, "target", ""))+": "+pyx.Str(pyx.DictGetOr(d, "outcome", "?")))
		}
		add("Checks Run", lines, "keep", 3000, 0)
	}
	if l := ptQDictItemsText(pyx.DictGetOr(tsTask, "dead_ends", nil)); len(l) > 0 {
		add("Dead Ends", append([]string{"## Dead Ends"}, l...), "keep", 2000, 0)
	}
	if l := ptQDictItemsText(pyx.DictGetOr(tsTask, "assumptions", nil)); len(l) > 0 {
		add("Assumptions", append([]string{"## Assumptions"}, l...), "keep", 1500, 0)
	}
	if files := ptQOrList(pyx.DictGetOr(state, "active_files", nil)); len(files) > 0 {
		lines := []string{"## Modified Files"}
		for _, f := range files {
			t, ok := f.([]any)
			if !ok || len(t) != 3 {
				pyx.Fail("active file that is not a triple")
			}
			suffix := ""
			if pyx.PtQTruthy(t[2]) {
				suffix = " (" + pyx.Str(t[2]) + ")"
			}
			lines = append(lines, "- "+pyx.Str(t[0])+suffix+" ["+pyx.Str(t[1])+"]")
		}
		add("Modified Files", lines, "keep", 1500, 0)
	}
	if decisions := ptQOrList(pyx.DictGetOr(state, "decisions", nil)); len(decisions) > 0 {
		lines := []string{"## Key Decisions"}
		for _, d := range decisions {
			lines = append(lines, "- "+pyx.Str(d))
		}
		add("Key Decisions", lines, "keep", 2000, 0)
	}

	if len(qualitySummary) > 0 {
		var cfd pyx.Dict
		if bd, has := pyx.DictGet(qualitySummary, "breakdown"); has {
			b, ok := bd.(pyx.Dict)
			if !ok {
				pyx.Fail("breakdown that is not a dict")
			}
			if c, has := pyx.DictGet(b, "context_fill_degradation"); has {
				if cfd, ok = c.(pyx.Dict); !ok {
					pyx.Fail("context_fill_degradation that is not a dict")
				}
			}
		}
		type sig struct {
			name  string
			score pyx.Num
			raw   any
		}
		var signals []sig
		if sv, has := pyx.DictGet(qualitySummary, "signals"); has {
			so, ok := sv.(pyx.Dict)
			if !ok {
				pyx.Fail("signals that is not a dict")
			}
			for _, kv := range so {
				if n, isNum := pyx.NumOf(kv.V); isNum {
					if _, isBool := kv.V.(bool); isBool {
						pyx.Fail("boolean quality signal")
					}
					signals = append(signals, sig{kv.K, n, kv.V})
				}
			}
		}
		sort.SliceStable(signals, func(i, j int) bool { return pyx.LT(signals[i].score, signals[j].score) })
		if len(signals) > 3 {
			signals = signals[:3]
		}
		model := PtQOr(pyx.DictGetOr(cfd, "model", nil), PtQOr(pyx.DictGetOr(qualitySummary, "model", nil), "unknown"))
		qLines := []string{"## Context Quality",
			"- Score: " + pyx.Str(pyx.DictGetOr(qualitySummary, "grade", "?")) + " (" + pyx.Str(pyx.DictGetOr(qualitySummary, "score", "?")) + "/100)" +
				" | Fill: " + PtQFormatContextFill(pyx.DictGetOr(cfd, "fill_pct", nil), cfd) +
				" | Model: " + pyx.Str(model)}
		if curve := pyx.DictGetOr(cfd, "quality_curve", nil); pyx.PtQTruthy(curve) {
			qLines = append(qLines, "- Long-context curve: "+pyx.Str(curve)+" ("+pyx.Str(pyx.DictGetOr(cfd, "detail", ""))+")")
		}
		if len(signals) > 0 {
			var parts []string
			for _, s := range signals {
				parts = append(parts, s.name+"="+pyx.Str(s.raw))
			}
			qLines = append(qLines, "- Weakest signals: "+strings.Join(parts, ", "))
		}
		if topic := pyx.DictGetOr(qualitySummary, "topic", nil); pyx.PtQTruthy(topic) {
			qLines = append(qLines, "- Topic hint: "+pyx.Str(topic))
		}
		add("Context Quality", qLines, "optional", 1200, 20)
	}
	if plan := pyx.DictGetOr(state, "active_plan", nil); pyx.PtQTruthy(plan) {
		add("Active Plan", []string{"## Active Plan", "- " + pyx.Str(plan)}, "optional", 0, 30)
	}
	if reads := ptQOrList(pyx.DictGetOr(state, "recent_reads", nil)); len(reads) > 0 {
		lines := []string{"## Recently Read"}
		for _, p := range reads[pyx.SliceTailStart(len(reads), 8):] {
			lines = append(lines, "- "+pyx.Str(p))
		}
		add("Recently Read", lines, "optional", 0, 40)
	}
	if qs := ptQOrList(pyx.DictGetOr(state, "open_questions", nil)); len(qs) > 0 {
		lines := []string{"## Open Questions"}
		for _, q := range qs {
			lines = append(lines, "- "+pyx.Str(q))
		}
		add("Open Questions", lines, "optional", 0, 50)
	}
	if ecs := ptQOrList(pyx.DictGetOr(state, "error_context", nil)); len(ecs) > 0 {
		lines := []string{"## Error Context"}
		for _, ec := range ecs {
			pair, ok := ec.([]any)
			if !ok || len(pair) != 2 {
				pyx.Fail("error_context entry that is not a pair")
			}
			lines = append(lines, "- Error: "+pyx.RuneHead(ptQNeedStr(pair[0], "error"), 150), "  Fix: "+pyx.RuneHead(ptQNeedStr(pair[1], "fix"), 150))
		}
		add("Error Context", lines, "optional", 0, 60)
	}
	if ags := ptQOrList(pyx.DictGetOr(state, "agent_state", nil)); len(ags) > 0 {
		lines := []string{"## Agent State"}
		for _, a := range ags {
			pair, ok := a.([]any)
			if !ok || len(pair) != 2 {
				pyx.Fail("agent_state entry that is not a pair")
			}
			lines = append(lines, "- "+pyx.Str(pair[0])+": "+pyx.Str(pair[1]))
		}
		add("Agent State", lines, "optional", 0, 70)
	}
	if len(archiveEntries) > 0 {
		lines := []string{"## Archived Tool Results", "The following large tool results were archived and can be expanded:"}
		last := archiveEntries
		if len(last) > 10 {
			last = last[len(last)-10:]
		}
		for _, entry := range last {
			lines = append(lines, "- "+pyx.Str(pyx.DictGetOr(entry, "tool_name", "?"))+" ("+pyx.Str(pyx.DictGetOr(entry, "chars", "?"))+" chars): expand "+
				pyx.Str(pyx.DictGetOr(entry, "tool_use_id", "?")))
		}
		add("Archived Tool Results", lines, "optional", 0, 80)
	}
	if lastAssistant := ptQNeedStr(pyx.DictGetOr(currentStep, "last_assistant", ""), "last_assistant"); lastAssistant != "" {
		add("Continuation", []string{"## Continuation", lastAssistant}, "optional", 800, 90)
	}
	return sections
}
