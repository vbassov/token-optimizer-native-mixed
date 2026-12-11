package codesum

// sm_js.go: structure_map.summarize_js_ts_source and its line scanner
// (_collect_js_ts_structure, _strip_js_ts_comments_and_strings and the regex
// matchers), the pieces codemap_index reuses for JS/TS. The regexes are CPython
// `re` patterns compiled through pyx.ReCompile (pyre.go), so the semantics are the
// same engine rules, not a translation by hand.

import (
	"strconv"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

var smJSMethodSkip = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "constructor": true}

type smJSRegexps struct {
	Imp, class, iface, typ, enum, function, varFunction *regexp2.Regexp
	exportDefault, exportList, method, propArrow        *regexp2.Regexp
	importBrace, importModule, FromSpec, SideEffectSpec *regexp2.Regexp
}

var (
	smJSRe     *smJSRegexps
	smJSReOnce sync.Once
)

func SmJS() *smJSRegexps {
	smJSReOnce.Do(func() {
		smJSRe = &smJSRegexps{
			Imp:      pyx.MustPy(`^(?:import\b.*|export\s+\{[^}]+\}\s+from\b.*|export\s+\*\s+from\b.*)$`, 0),
			class:    pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?(?:abstract\s+)?)class\s+(?P<name>[A-Za-z_$][\w$]*)`, 0),
			iface:    pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?)interface\s+(?P<name>[A-Za-z_$][\w$]*)`, 0),
			typ:      pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?)type\s+(?P<name>[A-Za-z_$][\w$]*)\b`, 0),
			enum:     pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?)enum\s+(?P<name>[A-Za-z_$][\w$]*)\b`, 0),
			function: pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?)(?P<async>async\s+)?function\s+(?P<name>[A-Za-z_$][\w$]*)\s*\(`, 0),
			varFunction: pyx.MustPy(`^(?P<prefix>(?:export\s+)?(?:default\s+)?)`+
				`(?P<kind>const|let|var)\s+`+
				`(?P<name>[A-Za-z_$][\w$]*)`+
				`(?P<type>\s*:\s*[^=]+)?\s*=\s*`+
				`(?:(?P<async>async)\s+)?(?:(?:function\b)|(?:\([^)]*\)|[A-Za-z_$][\w$]*)\s*=>)`, 0),
			exportDefault: pyx.MustPy(`^export\s+default\s+(?P<name>[A-Za-z_$][\w$]*)\s*;?$`, 0),
			exportList:    pyx.MustPy(`^export\s+\{(?P<body>[^}]+)\}(?:\s+from\b.*)?$`, 0),
			method: pyx.MustPy(`^(?:(?:public|private|protected|static|readonly|async|abstract|override|get|set)\s+)*`+
				`(?P<name>[A-Za-z_$][\w$]*)\s*\(`, 0),
			propArrow: pyx.MustPy(`^(?:(?:public|private|protected|static|readonly|async|override)\s+)*`+
				`(?P<name>[A-Za-z_$][\w$]*)`+
				`(?:\??\s*:\s*[^=]+)?\s*=\s*(?:async\s+)?(?:\([^)]*\)|[A-Za-z_$][\w$]*)\s*=>`, 0),
			importBrace:    pyx.MustPy(`import\s+\{(?P<body>[^}]+)\}`, 0),
			importModule:   pyx.MustPy(`\sfrom\s+(['"][^'"]+['"])`, 0),
			FromSpec:       pyx.MustPy(`from\s+['"]([^'"]+)['"]`, 0),
			SideEffectSpec: pyx.MustPy(`import\s+['"]([^'"]+)['"]`, 0),
		}
	})
	return smJSRe
}

// smGroupByName is m.group(name) (ok=false: the group did not take part).
func smGroupByName(m *regexp2.Match, name string) (string, bool) {
	g := m.GroupByName(name)
	if g == nil || len(g.Captures) == 0 {
		return "", false
	}
	return g.String(), true
}

// SmGroupN is m.group(n) for an unnamed group.
func SmGroupN(m *regexp2.Match, n int) (string, bool) {
	s, _, _, ok := pyx.PyreGroup(m, n)
	return s, ok
}

// SmStripJS is _strip_js_ts_comments_and_strings (same length, same newlines).
func SmStripJS(source string) string {
	const (
		normal = iota
		lineComment
		blockComment
		singleQuote
		doubleQuote
		template
	)
	rs := []rune(source)
	out := make([]rune, 0, len(rs))
	state := normal
	escaped := false
	for i, ch := range rs {
		var nxt rune
		if i+1 < len(rs) {
			nxt = rs[i+1]
		}
		switch state {
		case lineComment:
			if ch == '\n' {
				state = normal
				out = append(out, '\n')
			} else {
				out = append(out, ' ')
			}
			continue
		case blockComment:
			if ch == '*' && nxt == '/' {
				out = append(out, ' ', ' ')
				state = normal
				continue
			}
			if ch == '\n' {
				out = append(out, '\n')
			} else {
				out = append(out, ' ')
			}
			continue
		case singleQuote, doubleQuote, template:
			if ch == '\n' && state != template {
				state = normal
				out = append(out, '\n')
				escaped = false
				continue
			}
			if escaped {
				out = append(out, ' ')
				escaped = false
				continue
			}
			if ch == '\\' {
				out = append(out, ' ')
				escaped = true
				continue
			}
			if (state == singleQuote && ch == '\'') || (state == doubleQuote && ch == '"') || (state == template && ch == '`') {
				state = normal
				out = append(out, ' ')
				continue
			}
			if ch == '\n' {
				out = append(out, '\n')
			} else {
				out = append(out, ' ')
			}
			continue
		}
		if ch == '/' && nxt == '/' {
			out = append(out, ' ', ' ')
			state = lineComment
			continue
		}
		if ch == '/' && nxt == '*' {
			out = append(out, ' ', ' ')
			state = blockComment
			continue
		}
		switch ch {
		case '\'':
			out = append(out, ' ')
			state = singleQuote
			continue
		case '"':
			out = append(out, ' ')
			state = doubleQuote
			continue
		case '`':
			out = append(out, ' ')
			state = template
			continue
		}
		out = append(out, ch)
	}
	return string(out)
}

// SmNormalizeJSSignature is _normalize_js_ts_signature; fallback "" means None.
func SmNormalizeJSSignature(raw, fallback string) string {
	s := pyx.StripSpace(raw)
	s = strings.TrimRight(s, "{")
	s = strings.TrimRight(s, ";")
	compact := strings.Join(pyx.SplitSpace(s), " ")
	if compact == "" {
		if fallback != "" {
			return fallback
		}
		return "..."
	}
	if strings.HasPrefix(compact, "import ") {
		compact = smCompressJSImport(compact)
	} else if strings.HasPrefix(compact, "export {") {
		compact = smCompressJSExportList(compact)
	}
	if pyx.RuneLen(compact) <= 120 {
		return compact
	}
	return redact.RdCutText(compact, 119, "…") // path_privacy.cut_text: redacted before the cut
}

func smSplitNames(body string) []string {
	var names []string
	for _, part := range strings.Split(body, ",") {
		if p := pyx.StripSpace(part); p != "" {
			names = append(names, p)
		}
	}
	return names
}

// smCompressJSImport is _compress_js_ts_import.
func smCompressJSImport(compact string) string {
	re := SmJS()
	module := ""
	if m := pyx.ReSearch(re.importModule, compact); m != nil {
		if g, ok := SmGroupN(m, 1); ok {
			module = " from " + g
		}
	}
	if strings.HasPrefix(compact, "import * as ") {
		left := compact
		if i := strings.Index(compact, " from "); i >= 0 {
			left = compact[:i]
		}
		return left + module
	}
	if m := pyx.ReMatch(re.importBrace, compact); m != nil {
		body, _ := smGroupByName(m, "body")
		names := smSplitNames(body)
		preview := strings.Join(names[:min(3, len(names))], ", ")
		if len(names) > 3 {
			preview += ", …"
		}
		return "import { " + preview + " }" + module
	}
	return compact
}

// smCompressJSExportList is _compress_js_ts_export_list.
func smCompressJSExportList(compact string) string {
	m := pyx.ReMatch(SmJS().exportList, compact)
	if m == nil {
		return compact
	}
	body, _ := smGroupByName(m, "body")
	names := smSplitNames(body)
	preview := strings.Join(names[:min(4, len(names))], ", ")
	if len(names) > 4 {
		preview += ", …"
	}
	suffix := ""
	if i := strings.Index(compact, " from "); i >= 0 {
		suffix = compact[i:]
	}
	return "export { " + preview + " }" + suffix
}

func smMatchJSClass(clean, raw string, lineno int) (smClassSum, bool) {
	m := pyx.ReMatch(SmJS().class, clean)
	if m == nil {
		return smClassSum{}, false
	}
	name, _ := smGroupByName(m, "name")
	exported := strings.HasPrefix(clean, "export ")
	sig := SmNormalizeJSSignature(raw, "class "+name)
	if exported && !strings.HasPrefix(sig, "export ") {
		sig = "export " + sig
	}
	return smClassSum{Name: name, Signature: sig, Lineno: lineno}, true
}

func smMatchJSFunction(clean, raw string, lineno int) (smFnSum, bool) {
	re := SmJS()
	if m := pyx.ReMatch(re.function, clean); m != nil {
		prefix, _ := smGroupByName(m, "prefix")
		name, _ := smGroupByName(m, "name")
		_, isAsync := smGroupByName(m, "async")
		exported := pyx.StripSpace(prefix) != ""
		sig := SmNormalizeJSSignature(raw, "function "+name+"(...)")
		if exported && !strings.HasPrefix(sig, "export ") {
			sig = "export " + sig
		}
		return smFnSum{Name: name, Signature: sig, Lineno: lineno, isAsync: isAsync}, true
	}
	m := pyx.ReMatch(re.varFunction, clean)
	if m == nil {
		return smFnSum{}, false
	}
	prefixG, _ := smGroupByName(m, "prefix")
	kind, _ := smGroupByName(m, "kind")
	name, _ := smGroupByName(m, "name")
	typ, hasType := smGroupByName(m, "type")
	_, isAsync := smGroupByName(m, "async")
	exported := pyx.StripSpace(prefixG) != ""
	prefix := kind + " " + name
	if hasType && typ != "" {
		t := strings.Join(pyx.SplitSpace(typ), " ")
		t = strings.TrimLeft(t, ":")
		prefix += ": " + pyx.StripSpace(t)
	}
	if strings.Contains(clean, "=>") {
		prefix += " = (...) =>"
	} else {
		prefix += " = function(...)"
	}
	if exported {
		prefix = "export " + prefix
	}
	return smFnSum{Name: name, Signature: prefix, Lineno: lineno, isAsync: isAsync}, true
}

func smMatchJSSymbol(clean, raw string, lineno int) (smSymSum, bool) {
	re := SmJS()
	for _, k := range []struct {
		re   *regexp2.Regexp
		kind string
	}{{re.iface, "interface"}, {re.typ, "type"}, {re.enum, "enum"}} {
		if m := pyx.ReMatch(k.re, clean); m != nil {
			prefix, _ := smGroupByName(m, "prefix")
			name, _ := smGroupByName(m, "name")
			exported := pyx.StripSpace(prefix) != ""
			sig := SmNormalizeJSSignature(raw, k.kind+" "+name)
			if exported && !strings.HasPrefix(sig, "export ") {
				sig = "export " + sig
			}
			return smSymSum{Kind: k.kind, Name: name, Signature: sig, Lineno: lineno, exported: exported}, true
		}
	}
	if m := pyx.ReMatch(re.exportDefault, clean); m != nil {
		name, _ := smGroupByName(m, "name")
		return smSymSum{Kind: "export", Name: name, Signature: "export default " + name, Lineno: lineno, exported: true}, true
	}
	if m := pyx.ReMatch(re.exportList, clean); m != nil {
		bodyRaw, _ := smGroupByName(m, "body")
		names := smSplitNames(bodyRaw)
		body := strings.Join(names, ", ")
		if body != "" {
			first := strings.SplitN(body, ",", 2)[0]
			return smSymSum{Kind: "export", Name: first, Signature: "export { " + body + " }", Lineno: lineno, exported: true}, true
		}
	}
	return smSymSum{}, false
}

func smMatchJSMethod(clean, raw string, lineno int, owner string) (smFnSum, bool) {
	re := SmJS()
	if m := pyx.ReMatch(re.method, clean); m != nil {
		name, _ := smGroupByName(m, "name")
		if !smJSMethodSkip[name] {
			return smFnSum{Name: name, Signature: owner + "." + SmNormalizeJSSignature(raw, name+"(...)"), Lineno: lineno,
				isAsync: strings.Contains(clean, "async ")}, true
		}
	}
	if m := pyx.ReMatch(re.propArrow, clean); m != nil {
		name, _ := smGroupByName(m, "name")
		if !smJSMethodSkip[name] {
			return smFnSum{Name: name, Signature: owner + "." + name + " = (...) =>", Lineno: lineno,
				isAsync: strings.Contains(clean, "async ")}, true
		}
	}
	return smFnSum{}, false
}

// smJSStructure is the four lists of _collect_js_ts_structure.
type smJSStructure struct {
	imports   []string
	Classes   []smClassSum
	Functions []smFnSum
	Symbols   []smSymSum
}

// SmCollectJS is _collect_js_ts_structure.
func SmCollectJS(source string) smJSStructure {
	rawLines := pyx.SplitLines(source)
	cleanLines := pyx.SplitLines(SmStripJS(source))
	re := SmJS()
	var imports []string
	var classes []smClassSum
	var functions []smFnSum
	var symbols []smSymSum

	depth := 0
	curClass := -1
	curBody := -1 // None
	bodyDepth := func() int {
		if curBody < 0 {
			return 0
		}
		return curBody
	}
	n := min(len(rawLines), len(cleanLines))
	for i := 0; i < n; i++ {
		lineno := i + 1
		rawLine, cleanLine := rawLines[i], cleanLines[i]
		clean, raw := pyx.StripSpace(cleanLine), pyx.StripSpace(rawLine)
		delta := strings.Count(cleanLine, "{") - strings.Count(cleanLine, "}")
		if clean == "" {
			depth = max(0, depth+delta)
			if curClass >= 0 && depth < bodyDepth() {
				curClass, curBody = -1, -1
			}
			continue
		}
		if depth == 0 {
			if pyx.ReMatch(re.Imp, clean) != nil {
				imports = append(imports, SmNormalizeJSSignature(raw, ""))
			} else if c, ok := smMatchJSClass(clean, raw, lineno); ok {
				classes = append(classes, c)
				curClass = len(classes) - 1
			} else if f, ok := smMatchJSFunction(clean, raw, lineno); ok {
				functions = append(functions, f)
			} else if s, ok := smMatchJSSymbol(clean, raw, lineno); ok {
				symbols = append(symbols, s)
			}
		} else if curClass >= 0 && curBody >= 0 && depth == curBody {
			if m, ok := smMatchJSMethod(clean, raw, lineno, classes[curClass].Name); ok {
				classes[curClass].Methods = append(classes[curClass].Methods, m)
			}
		}
		next := max(0, depth+delta)
		if curClass >= 0 && depth == 0 && next > depth {
			curBody = next
		}
		if curClass >= 0 && next < bodyDepth() {
			curClass, curBody = -1, -1
		}
		depth = next
	}
	// dict.fromkeys(imports), then the symbol dedupe
	seen := map[string]bool{}
	var uniq []string
	for _, im := range imports {
		if !seen[im] {
			seen[im] = true
			uniq = append(uniq, im)
		}
	}
	type key struct{ kind, name, sig string }
	seenSym := map[key]bool{}
	var dedup []smSymSum
	for _, s := range symbols {
		k := key{s.Kind, s.Name, s.Signature}
		if !seenSym[k] {
			seenSym[k] = true
			dedup = append(dedup, s)
		}
	}
	return smJSStructure{imports: uniq, Classes: classes, Functions: functions, Symbols: dedup}
}

// ---- rendering ----

func smRenderJSCandidate(language, replType string, lineCount int, st smJSStructure) string {
	sections := []string{language + " " + replType, "lines: " + strconv.Itoa(lineCount)}
	switch replType {
	case "skeleton":
		sections = append(sections, smRenderJSSkeleton(st)...)
	case "top_level":
		sections = append(sections, smRenderJSTopLevel(st)...)
	case "signatures":
		sections = append(sections, smRenderJSSignatures(st)...)
	default:
		sections = append(sections, smDigestLines("memory", lineCount)...)
	}
	var kept []string
	for _, s := range sections {
		if s != "" {
			kept = append(kept, s)
		}
	}
	return strings.Join(kept, "\n")
}

func smRenderJSImports(st smJSStructure) []string {
	var lines []string
	if len(st.imports) > 0 {
		lines = append(lines, "imports ("+strconv.Itoa(len(st.imports))+"):")
		for _, it := range smShorten(st.imports, smMaxJSImports) {
			lines = append(lines, "  - "+it)
		}
	}
	return lines
}

func smRenderJSSkeleton(st smJSStructure) []string {
	lines := smRenderJSImports(st)
	if len(st.Classes) > 0 {
		lines = append(lines, "classes ("+strconv.Itoa(len(st.Classes))+"):")
		for _, c := range smShorten(st.Classes, smMaxSkeletonClasses) {
			lines = append(lines, "  - "+c.Signature+" @ L"+strconv.Itoa(c.Lineno))
			if len(c.Methods) > 0 {
				lines = append(lines, "    methods:")
				for _, m := range smShorten(c.Methods, smMaxSkeletonMethodsPerClass) {
					lines = append(lines, "      - "+smStripSignaturePrefix(m.Signature)+" @ L"+strconv.Itoa(m.Lineno))
				}
			}
		}
	}
	if len(st.Functions) > 0 {
		lines = append(lines, "functions ("+strconv.Itoa(len(st.Functions))+"):")
		for _, f := range smShorten(st.Functions, smMaxJSSkeletonFuncs) {
			lines = append(lines, "  - "+f.Signature+" @ L"+strconv.Itoa(f.Lineno))
		}
	}
	if len(st.Symbols) > 0 {
		lines = append(lines, "types/exports ("+strconv.Itoa(len(st.Symbols))+"):")
		for _, s := range smShorten(st.Symbols, smMaxJSSkeletonSymbols) {
			lines = append(lines, "  - "+s.Signature+" @ L"+strconv.Itoa(s.Lineno))
		}
	}
	return lines
}

func smRenderJSTopLevel(st smJSStructure) []string {
	lines := smRenderJSImports(st)
	var items []string
	for _, c := range st.Classes {
		items = append(items, c.Signature+" @ L"+strconv.Itoa(c.Lineno))
	}
	for _, f := range st.Functions {
		items = append(items, f.Signature+" @ L"+strconv.Itoa(f.Lineno))
	}
	for _, s := range st.Symbols {
		items = append(items, s.Signature+" @ L"+strconv.Itoa(s.Lineno))
	}
	if len(items) > 0 {
		lines = append(lines, "symbols ("+strconv.Itoa(len(items))+"):")
		for _, it := range smShorten(items, smMaxJSTopLevelSymbols) {
			lines = append(lines, "  - "+it)
		}
	}
	return lines
}

func smRenderJSSignatures(st smJSStructure) []string {
	lines := smRenderJSImports(st)
	var items []string
	for _, c := range st.Classes {
		items = append(items, c.Signature+" @ L"+strconv.Itoa(c.Lineno))
		for _, m := range c.Methods {
			items = append(items, smStripSignaturePrefix(m.Signature)+" @ L"+strconv.Itoa(m.Lineno))
		}
	}
	for _, f := range st.Functions {
		items = append(items, f.Signature+" @ L"+strconv.Itoa(f.Lineno))
	}
	for _, s := range st.Symbols {
		items = append(items, s.Signature+" @ L"+strconv.Itoa(s.Lineno))
	}
	if len(items) > 0 {
		lines = append(lines, "signatures ("+strconv.Itoa(len(items))+"):")
		for _, it := range smShorten(items, smMaxJSSignatureItems) {
			lines = append(lines, "  - "+it)
		}
	}
	return lines
}

// smChooseJSType is _choose_js_ts_replacement_type.
func smChooseJSType(fileTokens int64, lineCount, classes, functions, symbols, methods int) string {
	total := classes + functions + symbols
	large := fileTokens >= 3200 || lineCount >= 850 || total >= 18
	moderate := fileTokens >= 1500 || lineCount >= 220 || total >= 8
	switch {
	case classes > 0 && methods > 0 && moderate:
		return "skeleton"
	case large:
		return "signatures"
	case total <= 6 && lineCount <= 180:
		return "top_level"
	case classes > 0 && moderate:
		return "skeleton"
	case total <= 12:
		return "top_level"
	}
	return "signatures"
}

func smScoreJSConfidence(replType string, lineCount int, fileTokens int64, classes, functions, symbols, methods, renderedLen int) float64 {
	base := 0.35
	switch replType {
	case "skeleton":
		base = 0.89
	case "top_level":
		base = 0.95
	case "signatures":
		base = 0.90
	case "digest":
		base = 0.30
	}
	if fileTokens >= 4500 {
		base -= 0.02
	}
	if lineCount >= 1200 {
		base -= 0.02
	}
	if classes >= 4 {
		base -= 0.02
	}
	if methods >= 10 {
		base -= 0.02
	}
	if functions >= 14 {
		base -= 0.02
	}
	if symbols >= 16 {
		base -= 0.01
	}
	capN, known := smMaxReplacementChars[replType]
	if !known {
		capN = renderedLen
	}
	if renderedLen >= capN {
		base -= 0.04
	}
	b := base
	if b > 0.96 {
		b = 0.96
	}
	if b < 0.05 {
		b = 0.05
	}
	return pyx.RoundN(pyx.Fl(b), 3).Float()
}

// smLooksGeneratedJS is looks_generated_js_ts (false when the port cannot judge).
func smLooksGeneratedJS(source string) (bool, bool) { return prrLooksGenerated(source, false) }

// smSummarizeJS is summarize_js_ts_source for a JS/TS suffix.
func smSummarizeJS(source, path string, offset, limit, fileTokens, size int64) *smResult {
	language := SmLanguage(path)
	lineCount := smLineCount(source)
	fb := func(reason string, conf float64, generated bool) *smResult {
		return smFallback(path, language, source, reason, conf, false, generated, fileTokens, size)
	}
	switch {
	case offset != 0 || limit != 0:
		return fb("partial_range_not_supported", 0.12, false)
	case pyx.StripSpace(source) == "":
		return fb("empty_file", 0.05, false)
	case fileTokens < smMinTokensForStructure:
		return fb("below_min_tokens", 0.20, false)
	case size > PrrMaxJSBytes || lineCount > prrMaxJSLines:
		return fb("over_ast_caps", 0.22, false)
	}
	gen, ok := smLooksGeneratedJS(source)
	if !ok {
		SmNoteUnmatched(path, "generated_lower_unicode")
		gen = false
	}
	if gen {
		return fb("generated_like", 0.18, true)
	}
	st := SmCollectJS(source)
	if len(st.imports) == 0 && len(st.Classes) == 0 && len(st.Functions) == 0 && len(st.Symbols) == 0 {
		return fb("low_signal_structure", 0.24, false)
	}
	methods := 0
	for _, c := range st.Classes {
		methods += len(c.Methods)
	}
	replType := smChooseJSType(fileTokens, lineCount, len(st.Classes), len(st.Functions), len(st.Symbols), methods)
	rendered := smRenderJSCandidate(language, replType, lineCount, st)
	if pyx.RuneLen(rendered) > smMaxReplacementChars[replType] {
		done := false
		for _, t := range smShrinkOrder(replType) {
			r := smRenderJSCandidate(language, t, lineCount, st)
			if pyx.RuneLen(r) <= smMaxReplacementChars[t] {
				rendered, replType, done = r, t, true
				break
			}
		}
		if !done {
			rendered, replType = strings.Join(smDigestLines("memory", lineCount), "\n"), "digest"
		}
	}
	if pyx.RuneLen(rendered) > smMaxReplacementChars[replType] {
		return fb("structure_over_cap", 0.24, false)
	}
	conf := smScoreJSConfidence(replType, lineCount, fileTokens, len(st.Classes), len(st.Functions), len(st.Symbols), methods, pyx.RuneLen(rendered))
	eligible := replType != "digest"
	reason := "ok"
	if !eligible {
		reason = "fallback_digest"
	}
	return &smResult{
		filePath: path, language: language, replType: replType, text: rendered, tokens: pyx.PtEstimateTokens(rendered),
		confidence: conf, fingerprint: prrFingerprint(path, replType, rendered, lineCount, size), eligible: eligible, reason: reason,
		lineCount: lineCount, fileTokens: fileTokens, fileSize: size,
	}
}
