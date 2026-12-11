package codesum

// sm_python.go: structure_map.summarize_python_source and everything under it
// (module structure collection, signature building, the four renderings, the
// reference graph and its PageRank ordering), on the Go syntax tree of sm_ast.go.

import (
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// smPyRecursionBudget approximates CPython's recursion limit (1000) minus the
// frames the hook already uses: a syntax tree deeper than this makes
// structure_map's recursive reference-graph walk raise RecursionError, which it
// turns into "no ranking". The exact depth in Python depends on the stack under
// the caller, so this is an approximation (quirks ledger).
const smPyRecursionBudget = 960

// smRenderExpr is _render_expr: ast.unparse, else the fallback renderer.
func smRenderExpr(n *SmNode) string {
	if s, ok := smUnparse(n); ok {
		return s
	}
	return smFallbackRender(n)
}

func smRenderAll(nodes []*SmNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, smRenderExpr(n))
	}
	return out
}

// smFallbackRender is _fallback_render_expr (used only where ast.unparse raises).
func smFallbackRender(n *SmNode) string {
	if n == nil {
		return "NoneType"
	}
	join := func(items []*SmNode) string {
		parts := make([]string, 0, len(items))
		for _, it := range items {
			parts = append(parts, smFallbackRender(it))
		}
		return strings.Join(parts, ", ")
	}
	switch n.Kind {
	case "Name":
		return n.Str("id")
	case "Attribute":
		return smFallbackRender(n.Node("value")) + "." + n.Str("attr")
	case "Constant":
		c, _ := n.constVal()
		return smConstRepr(c)
	case "Subscript":
		return smFallbackRender(n.Node("value")) + "[" + smFallbackRender(n.Node("slice")) + "]"
	case "Tuple":
		return join(n.List("elts"))
	case "List":
		return "[" + join(n.List("elts")) + "]"
	case "Dict":
		keys, vals := n.List("keys"), n.List("values")
		var pairs []string
		for i := 0; i < len(keys) && i < len(vals); i++ {
			if keys[i] == nil {
				pairs = append(pairs, "**"+smFallbackRender(vals[i]))
			} else {
				pairs = append(pairs, smFallbackRender(keys[i])+": "+smFallbackRender(vals[i]))
			}
		}
		return "{" + strings.Join(pairs, ", ") + "}"
	case "BinOp":
		return smFallbackRender(n.Node("left")) + " " + smFallbackOperator(n.Node("op")) + " " + smFallbackRender(n.Node("right"))
	case "UnaryOp":
		return smFallbackUnary(n.Node("op")) + smFallbackRender(n.Node("operand"))
	case "Call":
		var all []string
		for _, a := range n.List("args") {
			all = append(all, smFallbackRender(a))
		}
		for _, kw := range n.List("keywords") {
			if kw.isNoneStr("arg") {
				all = append(all, "**"+smFallbackRender(kw.Node("value")))
			} else {
				all = append(all, kw.Str("arg")+"="+smFallbackRender(kw.Node("value")))
			}
		}
		return smFallbackRender(n.Node("func")) + "(" + strings.Join(all, ", ") + ")"
	case "JoinedStr":
		var b strings.Builder
		for _, v := range n.List("values") {
			b.WriteString(smFallbackRender(v))
		}
		return "f" + pyx.ReprStr(b.String())
	case "FormattedValue":
		return "{" + smFallbackRender(n.Node("value")) + "}"
	}
	if id := n.Str("id"); id != "" {
		return id
	}
	if attr := n.Str("attr"); attr != "" {
		return attr
	}
	return n.Kind
}

func smFallbackOperator(op *SmNode) string {
	if op == nil {
		return "?"
	}
	switch op.Kind {
	case "Add":
		return "+"
	case "Sub":
		return "-"
	case "Mult":
		return "*"
	case "MatMult":
		return "@"
	case "Div":
		return "/"
	case "FloorDiv":
		return "//"
	case "Mod":
		return "%"
	case "Pow":
		return "**"
	case "LShift":
		return "<<"
	case "RShift":
		return ">>"
	case "BitOr":
		return "|"
	case "BitXor":
		return "^"
	case "BitAnd":
		return "&"
	case "And":
		return "and"
	case "Or":
		return "or"
	}
	return "?"
}

func smFallbackUnary(op *SmNode) string {
	if op == nil {
		return ""
	}
	switch op.Kind {
	case "Not":
		return "not "
	case "UAdd":
		return "+"
	case "USub":
		return "-"
	case "Invert":
		return "~"
	}
	return ""
}

// smConstRepr is repr(Constant.value) (the fallback renderer's only use of it).
func smConstRepr(c smConst) string {
	switch c.T {
	case "str":
		return pyx.ReprStr(c.S)
	case "int":
		return c.I.String()
	case "float":
		return pyx.Repr(c.F)
	case "complex":
		return pyx.Repr(c.F) + "j"
	case "bool":
		if c.V {
			return "True"
		}
		return "False"
	case "None":
		return "None"
	case "Ellipsis":
		return "Ellipsis"
	case "bytes":
		var b strings.Builder
		b.WriteString("b'")
		for _, x := range c.B {
			switch {
			case x == '\\':
				b.WriteString(`\\`)
			case x == '\'':
				b.WriteString(`\'`)
			case x == '\n':
				b.WriteString(`\n`)
			case x == '\r':
				b.WriteString(`\r`)
			case x == '\t':
				b.WriteString(`\t`)
			case x < 0x20 || x >= 0x7f:
				b.WriteString(`\x` + strconv.FormatInt(int64(x)+0x100, 16)[1:])
			default:
				b.WriteByte(x)
			}
		}
		b.WriteString("'")
		return b.String()
	}
	return ""
}

// ---- module structure ----

type smPyStructure struct {
	imports     []string
	classes     []smClassSum
	functions   []smFnSum
	assignments []string
}

func smCollectModule(tree *SmNode) smPyStructure {
	var s smPyStructure
	for _, node := range tree.List("body") {
		switch node.Kind {
		case "Import":
			s.imports = append(s.imports, smRenderImport(node))
		case "ImportFrom":
			s.imports = append(s.imports, smRenderImportFrom(node))
		case "FunctionDef", "AsyncFunctionDef":
			s.functions = append(s.functions, SmSummarizeFunction(node, ""))
		case "ClassDef":
			s.classes = append(s.classes, SmSummarizeClass(node))
		case "Assign":
			s.assignments = append(s.assignments, smSummarizeAssign(node)...)
		case "AnnAssign":
			s.assignments = append(s.assignments, smSummarizeAnnAssign(node)...)
		}
	}
	return s
}

func smAliasList(node *SmNode) string {
	var parts []string
	for _, a := range node.List("names") {
		if as := a.Str("asname"); as != "" {
			parts = append(parts, a.Str("name")+" as "+as)
		} else {
			parts = append(parts, a.Str("name"))
		}
	}
	return strings.Join(parts, ", ")
}

func smRenderImport(node *SmNode) string { return "import " + smAliasList(node) }

func smRenderImportFrom(node *SmNode) string {
	module := strings.Repeat(".", int(node.Integer("level"))) + node.Str("module")
	return "from " + module + " import " + smAliasList(node)
}

// SmSummarizeClass is _summarize_class.
func SmSummarizeClass(node *SmNode) smClassSum {
	name := node.Str("name")
	bases := smShorten(smRenderAll(node.List("bases")), smMaxBases)
	decos := smShorten(smRenderAll(node.List("decorator_list")), smMaxDecorators)
	var methods []smFnSum
	for _, child := range node.List("body") {
		if child.Kind == "FunctionDef" || child.Kind == "AsyncFunctionDef" {
			methods = append(methods, SmSummarizeFunction(child, name))
		}
	}
	return smClassSum{Name: name, Signature: smBuildClassSignature(name, bases, decos), Lineno: node.Lineno, decos: decos, Methods: methods}
}

// SmSummarizeFunction is _summarize_function.
func SmSummarizeFunction(node *SmNode, owner string) smFnSum {
	sig := smBuildFunctionSignature(node, owner)
	decos := smShorten(smRenderAll(node.List("decorator_list")), smMaxDecorators)
	return smFnSum{Name: node.Str("name"), Signature: sig, Lineno: node.Lineno, decos: decos, isAsync: node.Kind == "AsyncFunctionDef"}
}

func smBuildClassSignature(name string, bases, decos []string) string {
	var parts []string
	if len(decos) > 0 {
		parts = append(parts, "decorators="+strings.Join(decos, ","))
	}
	if len(bases) > 0 {
		parts = append(parts, "bases="+strings.Join(bases, ","))
	}
	if len(parts) > 0 {
		return "class " + name + " (" + strings.Join(parts, "; ") + ")"
	}
	return "class " + name
}

// smBuildFunctionSignature is _build_function_signature.
func smBuildFunctionSignature(node *SmNode, owner string) string {
	prefix := "def"
	if node.Kind == "AsyncFunctionDef" {
		prefix = "async def"
	}
	name := node.Str("name")
	if owner != "" {
		name = owner + "." + name
	}
	sig := prefix + " " + name + "(" + smRenderArguments(node.Node("args")) + ")"
	if r := node.Node("returns"); r != nil {
		sig += " -> " + smRenderExpr(r)
	}
	if dl := node.List("decorator_list"); len(dl) > 0 {
		decos := smShorten(smRenderAll(dl), smMaxDecorators)
		if len(decos) > 0 {
			sig += " [decorators: " + strings.Join(decos, ", ") + "]"
		}
	}
	return sig
}

// smRenderArguments is _render_arguments.
func smRenderArguments(args *SmNode) string {
	if args == nil {
		return ""
	}
	posonly, plain := args.List("posonlyargs"), args.List("args")
	defaults := args.List("defaults")
	positional := len(posonly) + len(plain)
	padded := make([]*SmNode, 0, positional)
	for i := 0; i < positional-len(defaults); i++ {
		padded = append(padded, nil)
	}
	padded = append(padded, defaults...)
	var rendered []string
	for i, a := range posonly {
		rendered = append(rendered, smRenderSingleArg(a, smAt(padded, i)))
	}
	if len(posonly) > 0 {
		rendered = append(rendered, "/")
	}
	off := len(posonly)
	for i, a := range plain {
		rendered = append(rendered, smRenderSingleArg(a, smAt(padded, off+i)))
	}
	kwonly := args.List("kwonlyargs")
	if v := args.Node("vararg"); v != nil {
		rendered = append(rendered, "*"+v.Str("arg"))
	} else if len(kwonly) > 0 {
		rendered = append(rendered, "*")
	}
	kwd := args.List("kw_defaults")
	for i, a := range kwonly {
		if i >= len(kwd) {
			break // zip(args.kwonlyargs, args.kw_defaults)
		}
		rendered = append(rendered, smRenderSingleArg(a, kwd[i]))
	}
	if k := args.Node("kwarg"); k != nil {
		rendered = append(rendered, "**"+k.Str("arg"))
	}
	var out []string
	for _, p := range rendered {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

func smAt(list []*SmNode, i int) *SmNode {
	if i >= 0 && i < len(list) {
		return list[i]
	}
	return nil
}

func smRenderSingleArg(arg, def *SmNode) string {
	r := arg.Str("arg")
	if ann := arg.Node("annotation"); ann != nil {
		r += ": " + smRenderExpr(ann)
	}
	if def != nil {
		r += "=" + smRenderExpr(def)
	}
	return r
}

// SmFlattenTargets is _flatten_targets.
func SmFlattenTargets(node *SmNode) []string {
	switch node.Kind {
	case "Name":
		return []string{node.Str("id")}
	case "Tuple", "List":
		var names []string
		for _, c := range node.List("elts") {
			names = append(names, SmFlattenTargets(c)...)
		}
		return names
	case "Attribute":
		return []string{smRenderExpr(node)}
	}
	return nil
}

func smIsPublicSymbol(name string) bool { return name == "__all__" || !strings.HasPrefix(name, "_") }

// smSummarizeAssign is _summarize_assign.
func smSummarizeAssign(node *SmNode) []string {
	var targets []string
	for _, t := range node.List("targets") {
		targets = append(targets, SmFlattenTargets(t)...)
	}
	for _, t := range targets {
		if t == "__all__" {
			if names := smExtractAllNames(node.Node("value")); len(names) > 0 {
				return []string{"__all__ = " + strings.Join(names, ", ")}
			}
			return []string{"__all__"}
		}
	}
	var out []string
	for _, t := range targets {
		if smIsPublicSymbol(t) {
			out = append(out, t)
		}
	}
	return out
}

// smSummarizeAnnAssign is _summarize_ann_assign.
func smSummarizeAnnAssign(node *SmNode) []string {
	var out []string
	for _, t := range SmFlattenTargets(node.Node("target")) {
		if smIsPublicSymbol(t) {
			out = append(out, t)
		}
	}
	return out
}

// smExtractAllNames is _extract_all_export_names.
func smExtractAllNames(value *SmNode) []string {
	if value == nil {
		return nil
	}
	switch value.Kind {
	case "List", "Tuple", "Set":
	default:
		return nil
	}
	var names []string
	for _, item := range value.List("elts") {
		if item.Kind == "Constant" {
			if c, ok := item.constVal(); ok && c.T == "str" {
				names = append(names, c.S)
				continue
			}
		}
		if r := smRenderExpr(item); r != "" {
			names = append(names, r)
		}
	}
	if len(names) > 10 {
		names = names[:10]
	}
	return names
}

// ---- rendering ----

func SmShortDocstring(doc string) string {
	if doc == "" {
		return ""
	}
	compact := strings.Join(pyx.SplitSpace(pyx.StripSpace(doc)), " ")
	if pyx.RuneLen(compact) <= smMaxDocstringChars {
		return compact
	}
	// Redacted before the whitespace collapse and the cut; no redactor, no text.
	safe, _ := redact.RdRedactForCut(pyx.StripSpace(doc), smMaxDocstringChars, redact.RdCutMargin, nil)
	return pyx.RuneHead(strings.Join(pyx.SplitSpace(safe), " "), smMaxDocstringChars-1) + "…"
}

type smRenderIn struct {
	path      string
	lineCount int
	docstring string
	st        smPyStructure
	ranking   map[string]float64
}

// smRenderCandidate is _render_candidate.
func smRenderCandidate(replType string, in smRenderIn) string {
	sections := []string{"python " + replType, "lines: " + strconv.Itoa(in.lineCount)}
	if doc := SmShortDocstring(in.docstring); doc != "" {
		sections = append(sections, "docstring: "+doc)
	}
	switch replType {
	case "skeleton":
		sections = append(sections, smRenderSkeleton(in)...)
	case "top_level":
		sections = append(sections, smRenderTopLevel(in)...)
	case "signatures":
		sections = append(sections, smRenderSignatures(in)...)
	default:
		sections = append(sections, smDigestLines(in.path, in.lineCount)...)
	}
	var kept []string
	for _, s := range sections {
		if s != "" {
			kept = append(kept, s)
		}
	}
	return strings.Join(kept, "\n")
}

func smKeyClass(c smClassSum) (string, int) { return c.Name, c.Lineno }
func smKeyFn(f smFnSum) (string, int)       { return f.Name, f.Lineno }

func smRenderSkeleton(in smRenderIn) []string {
	var lines []string
	st := in.st
	if len(st.imports) > 0 {
		lines = append(lines, "imports ("+strconv.Itoa(len(st.imports))+"):")
		for _, it := range smShorten(st.imports, smMaxSkeletonTopLevelImports) {
			lines = append(lines, "  - "+it)
		}
	}
	if len(st.classes) > 0 {
		ranked := smRankSort(st.classes, in.ranking, smKeyClass)
		lines = append(lines, "classes ("+strconv.Itoa(len(st.classes))+"):")
		for _, cls := range smShorten(ranked, smMaxSkeletonClasses) {
			lines = append(lines, "  - "+cls.Signature+" @ L"+strconv.Itoa(cls.Lineno))
			if len(cls.Methods) > 0 {
				lines = append(lines, "    methods:")
				rm := smRankSort(cls.Methods, in.ranking, smKeyFn)
				for _, m := range smShorten(rm, smMaxSkeletonMethodsPerClass) {
					lines = append(lines, "      - "+smStripSignaturePrefix(m.Signature)+" @ L"+strconv.Itoa(m.Lineno))
				}
			}
		}
	}
	if len(st.functions) > 0 {
		rf := smRankSort(st.functions, in.ranking, smKeyFn)
		lines = append(lines, "functions ("+strconv.Itoa(len(st.functions))+"):")
		for _, f := range smShorten(rf, smMaxSkeletonTopLevelFunctions) {
			lines = append(lines, "  - "+f.Signature+" @ L"+strconv.Itoa(f.Lineno))
		}
	}
	if len(st.assignments) > 0 {
		lines = append(lines, "assignments ("+strconv.Itoa(len(st.assignments))+"):")
		for _, a := range smShorten(st.assignments, smMaxSkeletonTopLevelAssigns) {
			lines = append(lines, "  - "+a)
		}
	}
	return lines
}

type smTriple struct {
	label  string
	name   string
	lineno int
}

func smRankTriples(ts []smTriple, ranking map[string]float64) []smTriple {
	return smRankSort(ts, ranking, func(t smTriple) (string, int) { return t.name, t.lineno })
}

func smRenderTopLevel(in smRenderIn) []string {
	var lines []string
	st := in.st
	if len(st.imports) > 0 {
		lines = append(lines, "imports ("+strconv.Itoa(len(st.imports))+"):")
		for _, it := range smShorten(st.imports, smMaxTopLevelImports) {
			lines = append(lines, "  - "+it)
		}
	}
	var triples []smTriple
	for _, c := range st.classes {
		triples = append(triples, smTriple{c.Signature + " @ L" + strconv.Itoa(c.Lineno), c.Name, c.Lineno})
	}
	for _, f := range st.functions {
		triples = append(triples, smTriple{f.Signature + " @ L" + strconv.Itoa(f.Lineno), f.Name, f.Lineno})
	}
	for _, a := range st.assignments {
		triples = append(triples, smTriple{"assign " + a, a, 0})
	}
	if len(triples) > 0 {
		ordered := smRankTriples(triples, in.ranking)
		lines = append(lines, "symbols ("+strconv.Itoa(len(ordered))+"):")
		for _, t := range smShorten(ordered, smMaxTopLevelSymbols) {
			lines = append(lines, "  - "+t.label)
		}
	}
	return lines
}

func smRenderSignatures(in smRenderIn) []string {
	var lines []string
	st := in.st
	if len(st.imports) > 0 {
		lines = append(lines, "imports ("+strconv.Itoa(len(st.imports))+"):")
		for _, it := range smShorten(st.imports, smMaxSkeletonTopLevelImports) {
			lines = append(lines, "  - "+it)
		}
	}
	var triples []smTriple
	for _, c := range st.classes {
		triples = append(triples, smTriple{c.Signature + " @ L" + strconv.Itoa(c.Lineno), c.Name, c.Lineno})
		for _, m := range c.Methods {
			triples = append(triples, smTriple{smStripSignaturePrefix(m.Signature) + " @ L" + strconv.Itoa(m.Lineno), m.Name, m.Lineno})
		}
	}
	for _, f := range st.functions {
		triples = append(triples, smTriple{f.Signature + " @ L" + strconv.Itoa(f.Lineno), f.Name, f.Lineno})
	}
	for _, a := range st.assignments {
		triples = append(triples, smTriple{"assign " + a, a, 0})
	}
	if len(triples) > 0 {
		ordered := smRankTriples(triples, in.ranking)
		lines = append(lines, "signatures ("+strconv.Itoa(len(ordered))+"):")
		for _, t := range smShorten(ordered, smMaxSignatureItems) {
			lines = append(lines, "  - "+t.label)
		}
	}
	return lines
}

// smChoosePyType is _choose_replacement_type.
func smChoosePyType(fileTokens int64, lineCount, classes, functions, assigns, methods int) string {
	total := classes + functions + assigns
	large := fileTokens >= 3500 || lineCount >= 900 || total >= 18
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

// smShrinkOrFallback is _shrink_or_fallback.
func smShrinkOrFallback(in smRenderIn, preferred string) (string, string) {
	for _, t := range smShrinkOrder(preferred) {
		r := smRenderCandidate(t, in)
		if pyx.RuneLen(r) <= smMaxReplacementChars[t] {
			return r, t
		}
	}
	return strings.Join(smDigestLines(in.path, in.lineCount), "\n"), "digest"
}

// smScorePyConfidence is _score_confidence.
func smScorePyConfidence(replType string, lineCount int, fileTokens int64, classes, functions, methods, renderedLen int, parseOK, generated bool) float64 {
	base := 0.35
	switch replType {
	case "skeleton":
		base = 0.90
	case "top_level":
		base = 0.94
	case "signatures":
		base = 0.86
	case "digest":
		base = 0.28
	}
	if parseOK {
		base += 0.02
	}
	if generated {
		base -= 0.20
	}
	if fileTokens >= 4000 {
		base -= 0.05
	}
	if lineCount >= 1200 {
		base -= 0.05
	}
	if classes >= 3 {
		base -= 0.03
	}
	if methods >= 8 {
		base -= 0.04
	}
	if functions >= 12 {
		base -= 0.03
	}
	capN, known := smMaxReplacementChars[replType]
	if !known {
		capN = renderedLen
	}
	if renderedLen >= capN {
		base -= 0.04
	}
	return pyx.RoundN(pyx.Fl(math.Max(0.05, math.Min(0.98, base))), 3).Float()
}

// ---- reference graph + PageRank ----

type smRefGraph struct {
	nodes []string
	edges [][2]string
}

func SmIsDef(n *SmNode) bool {
	return n.Kind == "FunctionDef" || n.Kind == "AsyncFunctionDef" || n.Kind == "ClassDef"
}

func SmCallTarget(fn *SmNode) string {
	if fn == nil {
		return ""
	}
	switch fn.Kind {
	case "Name":
		return fn.Str("id")
	case "Attribute":
		return fn.Str("attr")
	}
	return ""
}

// smExtractRefGraph is _extract_python_reference_graph for an already parsed tree.
func smExtractRefGraph(tree *SmNode) smRefGraph {
	defined := map[string]bool{}
	var collectDefs func(n *SmNode)
	collectDefs = func(n *SmNode) {
		if SmIsDef(n) {
			defined[n.Str("name")] = true
		}
		for _, c := range SmChildren(n) {
			collectDefs(c)
		}
	}
	collectDefs(tree)
	var edges [][2]string
	tooDeep := false
	var direct func(node *SmNode, caller string, depth int)
	direct = func(node *SmNode, caller string, depth int) {
		if tooDeep {
			return
		}
		if depth > smPyRecursionBudget {
			tooDeep = true
			return
		}
		for _, child := range SmChildren(node) {
			if SmIsDef(child) {
				continue
			}
			if child.Kind == "Call" {
				if name := SmCallTarget(child.Node("func")); name != "" && defined[name] {
					edges = append(edges, [2]string{caller, name})
				}
			}
			direct(child, caller, depth+1)
		}
	}
	var walkScopes func(node *SmNode, caller string, depth int)
	walkScopes = func(node *SmNode, caller string, depth int) {
		direct(node, caller, depth+1)
		for _, child := range SmChildren(node) {
			if SmIsDef(child) {
				walkScopes(child, child.Str("name"), depth+1)
			}
		}
	}
	walkScopes(tree, "<module>", 0)
	if tooDeep {
		return smRefGraph{}
	}
	nodes := []string{"<module>"}
	for name := range defined {
		if name != "<module>" {
			nodes = append(nodes, name)
		}
	}
	sort.Strings(nodes)
	return smRefGraph{nodes: nodes, edges: edges}
}

// smPageRank is pagerank_symbols (damping 0.85, 50 iterations, 5000 nodes).
func smPageRank(g smRefGraph) map[string]float64 {
	const damping = 0.85
	nodes := g.nodes
	if len(nodes) == 0 {
		return nil
	}
	n := len(nodes)
	if n > 5000 {
		out := make(map[string]float64, n)
		for _, nd := range nodes {
			out[nd] = 1.0 / float64(n)
		}
		return out
	}
	idx := make(map[string]int, n)
	for i, nd := range nodes {
		idx[nd] = i
	}
	outDeg := make([]int, n)
	incoming := make([][]int, n)
	for _, e := range g.edges {
		s, sok := idx[e[0]]
		d, dok := idx[e[1]]
		if sok && dok {
			outDeg[s]++
			incoming[d] = append(incoming[d], s)
		}
	}
	score := make([]float64, n)
	for i := range score {
		score[i] = 1.0 / float64(n)
	}
	fn := float64(n)
	for it := 0; it < 50; it++ {
		var dangling []float64
		for i := 0; i < n; i++ {
			if outDeg[i] == 0 {
				dangling = append(dangling, score[i])
			}
		}
		dsum := pyx.Sum(dangling)
		next := make([]float64, n)
		for i := 0; i < n; i++ {
			rank := float64((1.0 - damping) / fn)
			inSum := 0.0
			for _, src := range incoming[i] {
				if od := outDeg[src]; od > 0 {
					inSum = float64(inSum + float64(score[src]/float64(od)))
				}
			}
			rank = float64(rank + float64(damping*inSum))
			rank = float64(rank + float64(float64(damping*dsum)/fn))
			next[i] = rank
		}
		score = next
	}
	out := make(map[string]float64, n)
	for i, nd := range nodes {
		out[nd] = score[i]
	}
	return out
}

// ---- summarize_python_source ----

// smSummarizePython is summarize_python_source for a source that passed the
// caller's partial-range / empty / size gates (they are repeated here so the
// function stands on its own, exactly in Python's order).
func smSummarizePython(source, path string, offset, limit, fileTokens, size int64) *smResult {
	lineCount := smLineCount(source)
	if suffix, ok := PrrSuffix(path); !ok || suffix != ".py" {
		return smFallback(path, SmLanguage(path), source, "unsupported_language", 0.10, false, false, fileTokens, size)
	}
	fb := func(reason string, conf float64, generated bool) *smResult {
		return smFallback(path, "python", source, reason, conf, false, generated, fileTokens, size)
	}
	switch {
	case offset != 0 || limit != 0:
		return fb("partial_range_not_supported", 0.12, false)
	case pyx.StripSpace(source) == "":
		return fb("empty_file", 0.05, false)
	case fileTokens < smMinTokensForStructure:
		return fb("below_min_tokens", 0.18, false)
	case size > PrrMaxASTBytes || lineCount > prrMaxASTLines:
		return fb("over_ast_caps", 0.20, false)
	}
	gen, ok := prrLooksGenerated(source, true)
	if !ok {
		// str.lower() may differ from the ASCII lower() the port uses: not reproduced
		SmNoteUnmatched(path, "generated_lower_unicode")
		gen = false
	}
	if gen {
		return fb("generated_like", 0.16, true)
	}
	tree, err := SmParsePython(source)
	if err != nil {
		return fb("ast_parse_failed", 0.14, false)
	}
	doc, _ := smDocstring(tree)
	st := smCollectModule(tree)
	totalMethods := 0
	for _, c := range st.classes {
		totalMethods += len(c.Methods)
	}
	replType := smChoosePyType(fileTokens, lineCount, len(st.classes), len(st.functions), len(st.assignments), totalMethods)
	ranking := smPageRank(smExtractRefGraph(tree))
	in := smRenderIn{path: path, lineCount: lineCount, docstring: doc, st: st, ranking: ranking}
	rendered := smRenderCandidate(replType, in)
	if pyx.RuneLen(rendered) > smMaxReplacementChars[replType] {
		rendered, replType = smShrinkOrFallback(in, replType)
	}
	if pyx.RuneLen(rendered) > smMaxReplacementChars[replType] {
		return smFallback(path, "python", source, "structure_over_cap", 0.22, true, false, fileTokens, size)
	}
	eligible := replType != "digest"
	reason := "ok"
	if !eligible {
		reason = "fallback_digest"
	}
	conf := smScorePyConfidence(replType, lineCount, fileTokens, len(st.classes), len(st.functions), totalMethods, pyx.RuneLen(rendered), true, false)
	return &smResult{
		filePath: path, language: "python", replType: replType, text: rendered, tokens: pyx.PtEstimateTokens(rendered),
		confidence: conf, fingerprint: prrFingerprint(path, replType, rendered, lineCount, size), eligible: eligible, reason: reason,
		parseOK: true, lineCount: lineCount, fileTokens: fileTokens, fileSize: size,
	}
}
