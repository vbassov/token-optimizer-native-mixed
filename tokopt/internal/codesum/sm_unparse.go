package codesum

// sm_unparse.go: ast.unparse, a port of CPython 3.12's ast._Unparser
// (Lib/ast.py). The precedence that _Unparser keeps in a node-keyed dict
// (set_precedence before a child is traversed, TEST when never set) is passed
// down as an argument: every node is traversed once, right after its parent
// set it. Literals (repr, quote picking, isprintable) live in sm_unparse_lit.go.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// smuPrec is ast._Precedence.
type smuPrec int

const (
	smuPNamedExpr smuPrec = iota + 1 // <target> := <expr1>
	smuPTuple                        // <expr1>, <expr2>
	smuPYield                        // 'yield', 'yield from'
	smuPTest                         // 'if'-'else', 'lambda'
	smuPOr                           // 'or'
	smuPAnd                          // 'and'
	smuPNot                          // 'not'
	smuPCmp                          // comparisons, 'in', 'is'
	smuPExpr                         // also BOR '|'
	smuPBxor                         // '^'
	smuPBand                         // '&'
	smuPShift                        // '<<', '>>'
	smuPArith                        // '+', '-'
	smuPTerm                         // '*', '@', '/', '%', '//'
	smuPFactor                       // unary '+', '-', '~'
	smuPPower                        // '**'
	smuPAwait                        // 'await'
	smuPAtom
)

const smuPBor = smuPExpr

// next is _Precedence.next: the following member, ATOM saturates.
func (p smuPrec) next() smuPrec {
	if p >= smuPAtom {
		return p
	}
	return p + 1
}

// smuFail is the panic payload for the places where CPython's unparse raises.
type smuFail struct{ why string }

func smuRaise(why string) { panic(smuFail{why}) }

// smuW is one _Unparser: the output, whether anything was written yet (the
// truthiness of _source, which drives maybe_newline), the indentation level.
type smuW struct {
	b         strings.Builder
	started   bool
	indent    int
	inTryStar bool
	ignores   map[int]string
}

// smUnparse is ast.unparse(node). ok=false where CPython's unparse raises
// (the caller then uses its own fallback renderer, as structure_map._render_expr does).
func smUnparse(n *SmNode) (out string, ok bool) {
	if n == nil {
		return "", false
	}
	if _, failed := platform.CatchAs[smuFail](func() { out, ok = smUnparseNode(n) }); failed {
		return "", false
	}
	return out, ok
}

func smUnparseNode(n *SmNode) (out string, ok bool) {
	switch n.Kind {
	case "Expression":
		// no visit_Expression: NodeVisitor.generic_visit visits the body with a fresh output
		return smUnparse(n.Node("body"))
	case "Interactive":
		// generic_visit: each statement restarts the output, the last one remains
		body := n.List("body")
		if len(body) == 0 {
			return "", true
		}
		return smUnparse(body[len(body)-1])
	case "Load", "Store", "Del", "TypeIgnore":
		return "", true
	}
	if smOperatorKinds[n.Kind] {
		return "", true
	}
	w := &smuW{}
	w.traverse(n, smuPTest)
	return w.b.String(), true
}

// smuUnparseAt is a fresh _Unparser visiting n with precedence p preset.
func smuUnparseAt(n *SmNode, p smuPrec) string {
	w := &smuW{}
	w.traverse(n, p)
	return w.b.String()
}

// ---- output primitives ---------------------------------------------------------

func (w *smuW) write(s string) {
	w.started = true
	w.b.WriteString(s)
}

func (w *smuW) maybeNewline() {
	if w.started {
		w.write("\n")
	}
}

func (w *smuW) fill(text string) {
	w.maybeNewline()
	w.started = true
	for i := 0; i < w.indent; i++ {
		w.b.WriteString("    ")
	}
	w.b.WriteString(text)
}

func (w *smuW) open(cond bool) {
	if cond {
		w.write("(")
	}
}

func (w *smuW) close(cond bool) {
	if cond {
		w.write(")")
	}
}

// block is _Unparser.block: ":" + extra, then the statements one level deeper.
func (w *smuW) block(extra string, body []*SmNode) {
	w.write(":")
	if extra != "" {
		w.write(extra)
	}
	w.indent++
	w.stmts(body)
	w.indent--
}

func (w *smuW) stmts(list []*SmNode) {
	for _, s := range list {
		w.traverse(s, smuPTest)
	}
}

// commaList is interleave(", ", traverse, nodes) at the default precedence.
func (w *smuW) commaList(list []*SmNode) {
	for i, x := range list {
		if i > 0 {
			w.write(", ")
		}
		w.traverse(x, smuPTest)
	}
}

// itemsView is _Unparser.items_view: a single item gets a trailing comma.
func (w *smuW) itemsView(list []*SmNode) {
	if len(list) == 1 {
		w.traverse(list[0], smuPTest)
		w.write(",")
		return
	}
	w.commaList(list)
}

// typeComment is get_type_comment ("" for None).
func (w *smuW) typeComment(n *SmNode) string {
	if c, ok := w.ignores[n.Lineno]; ok && c != "" {
		return " # type: " + c
	}
	if f := n.field("type_comment"); f != nil {
		if s, ok := f.Val.(string); ok {
			return " # type: " + s
		}
	}
	return ""
}

// ---- dispatch ------------------------------------------------------------------

// traverse visits n; p is the precedence its parent set (TEST when none).
func (w *smuW) traverse(n *SmNode, p smuPrec) {
	if n == nil {
		smuRaise("None node")
	}
	switch n.Kind {
	// -- modules and statements
	case "Module":
		w.module(n)
	case "FunctionType":
		w.write("(")
		w.commaList(n.List("argtypes"))
		w.write(")")
		w.write(" -> ")
		w.traverse(n.Node("returns"), smuPTest)
	case "Expr":
		w.fill("")
		w.traverse(n.Node("value"), smuPYield)
	case "Import":
		w.fill("import ")
		w.commaList(n.List("names"))
	case "ImportFrom":
		w.fill("from ")
		w.write(strings.Repeat(".", int(max(n.Integer("level"), 0))))
		if m := n.Str("module"); m != "" {
			w.write(m)
		}
		w.write(" import ")
		w.commaList(n.List("names"))
	case "Assign":
		w.fill("")
		for _, t := range n.List("targets") {
			w.traverse(t, smuPTuple)
			w.write(" = ")
		}
		w.traverse(n.Node("value"), smuPTest)
		if tc := w.typeComment(n); tc != "" {
			w.write(tc)
		}
	case "AugAssign":
		w.fill("")
		w.traverse(n.Node("target"), smuPTest)
		op, _ := smuBinop(n.Node("op"))
		w.write(" " + op + "= ")
		w.traverse(n.Node("value"), smuPTest)
	case "AnnAssign":
		w.fill("")
		t := n.Node("target")
		paren := n.Integer("simple") == 0 && t != nil && t.Kind == "Name"
		w.open(paren)
		w.traverse(t, smuPTest)
		w.close(paren)
		w.write(": ")
		w.traverse(n.Node("annotation"), smuPTest)
		if v := n.Node("value"); v != nil {
			w.write(" = ")
			w.traverse(v, smuPTest)
		}
	case "Return":
		w.fill("return")
		if v := n.Node("value"); v != nil {
			w.write(" ")
			w.traverse(v, smuPTest)
		}
	case "Pass":
		w.fill("pass")
	case "Break":
		w.fill("break")
	case "Continue":
		w.fill("continue")
	case "Delete":
		w.fill("del ")
		w.commaList(n.List("targets"))
	case "Assert":
		w.fill("assert ")
		w.traverse(n.Node("test"), smuPTest)
		if m := n.Node("msg"); m != nil {
			w.write(", ")
			w.traverse(m, smuPTest)
		}
	case "Global", "Nonlocal":
		if n.Kind == "Global" {
			w.fill("global ")
		} else {
			w.fill("nonlocal ")
		}
		var names []string
		if f := n.field("names"); f != nil {
			names, _ = f.Val.([]string)
		}
		w.write(strings.Join(names, ", "))
	case "Raise":
		w.fill("raise")
		exc, cause := n.Node("exc"), n.Node("cause")
		if exc == nil {
			if cause != nil {
				smuRaise("Node can't use cause without an exception.")
			}
			return
		}
		w.write(" ")
		w.traverse(exc, smuPTest)
		if cause != nil {
			w.write(" from ")
			w.traverse(cause, smuPTest)
		}
	case "Try", "TryStar":
		prev := w.inTryStar
		w.inTryStar = n.Kind == "TryStar"
		w.fill("try")
		w.block("", n.List("body"))
		for _, h := range n.List("handlers") {
			w.traverse(h, smuPTest)
		}
		if orelse := n.List("orelse"); len(orelse) > 0 {
			w.fill("else")
			w.block("", orelse)
		}
		if fin := n.List("finalbody"); len(fin) > 0 {
			w.fill("finally")
			w.block("", fin)
		}
		w.inTryStar = prev
	case "ExceptHandler":
		if w.inTryStar {
			w.fill("except*")
		} else {
			w.fill("except")
		}
		if t := n.Node("type"); t != nil {
			w.write(" ")
			w.traverse(t, smuPTest)
		}
		if name := n.Str("name"); name != "" {
			w.write(" as ")
			w.write(name)
		}
		w.block("", n.List("body"))
	case "ClassDef":
		w.maybeNewline()
		for _, d := range n.List("decorator_list") {
			w.fill("@")
			w.traverse(d, smuPTest)
		}
		w.fill("class " + n.Str("name"))
		w.typeParams(n.List("type_params"))
		bases, kws := n.List("bases"), n.List("keywords")
		paren := len(bases) > 0 || len(kws) > 0
		w.open(paren)
		w.commaList(bases)
		if len(bases) > 0 && len(kws) > 0 {
			w.write(", ")
		}
		w.commaList(kws)
		w.close(paren)
		w.write(":")
		w.indent++
		w.docstringAndBody(n)
		w.indent--
	case "FunctionDef", "AsyncFunctionDef":
		w.maybeNewline()
		for _, d := range n.List("decorator_list") {
			w.fill("@")
			w.traverse(d, smuPTest)
		}
		if n.Kind == "FunctionDef" {
			w.fill("def " + n.Str("name"))
		} else {
			w.fill("async def " + n.Str("name"))
		}
		w.typeParams(n.List("type_params"))
		w.write("(")
		w.traverse(n.Node("args"), smuPTest)
		w.write(")")
		if r := n.Node("returns"); r != nil {
			w.write(" -> ")
			w.traverse(r, smuPTest)
		}
		w.write(":")
		if tc := w.typeComment(n); tc != "" {
			w.write(tc)
		}
		w.indent++
		w.docstringAndBody(n)
		w.indent--
	case "TypeVar":
		w.write(n.Str("name"))
		if b := n.Node("bound"); b != nil {
			w.write(": ")
			w.traverse(b, smuPTest)
		}
	case "TypeVarTuple":
		w.write("*" + n.Str("name"))
	case "ParamSpec":
		w.write("**" + n.Str("name"))
	case "TypeAlias":
		w.fill("type ")
		w.traverse(n.Node("name"), smuPTest)
		w.typeParams(n.List("type_params"))
		w.write(" = ")
		w.traverse(n.Node("value"), smuPTest)
	case "For", "AsyncFor":
		if n.Kind == "For" {
			w.fill("for ")
		} else {
			w.fill("async for ")
		}
		w.traverse(n.Node("target"), smuPTuple)
		w.write(" in ")
		w.traverse(n.Node("iter"), smuPTest)
		w.block(w.typeComment(n), n.List("body"))
		if orelse := n.List("orelse"); len(orelse) > 0 {
			w.fill("else")
			w.block("", orelse)
		}
	case "If":
		w.fill("if ")
		w.traverse(n.Node("test"), smuPTest)
		w.block("", n.List("body"))
		node := n
		for {
			orelse := node.List("orelse")
			if len(orelse) != 1 || orelse[0] == nil || orelse[0].Kind != "If" {
				break
			}
			node = orelse[0]
			w.fill("elif ")
			w.traverse(node.Node("test"), smuPTest)
			w.block("", node.List("body"))
		}
		if orelse := node.List("orelse"); len(orelse) > 0 {
			w.fill("else")
			w.block("", orelse)
		}
	case "While":
		w.fill("while ")
		w.traverse(n.Node("test"), smuPTest)
		w.block("", n.List("body"))
		if orelse := n.List("orelse"); len(orelse) > 0 {
			w.fill("else")
			w.block("", orelse)
		}
	case "With", "AsyncWith":
		if n.Kind == "With" {
			w.fill("with ")
		} else {
			w.fill("async with ")
		}
		w.commaList(n.List("items"))
		w.block(w.typeComment(n), n.List("body"))
	case "Match":
		w.fill("match ")
		w.traverse(n.Node("subject"), smuPTest)
		w.write(":")
		w.indent++
		for _, c := range n.List("cases") {
			w.traverse(c, smuPTest)
		}
		w.indent--

	// -- expressions
	case "NamedExpr":
		paren := p > smuPNamedExpr
		w.open(paren)
		w.traverse(n.Node("target"), smuPAtom)
		w.write(" := ")
		w.traverse(n.Node("value"), smuPAtom)
		w.close(paren)
	case "Await", "Yield":
		limit, word := smuPAwait, "await"
		if n.Kind == "Yield" {
			limit, word = smuPYield, "yield"
		}
		paren := p > limit
		w.open(paren)
		w.write(word)
		if v := n.Node("value"); v != nil {
			w.write(" ")
			w.traverse(v, smuPAtom)
		}
		w.close(paren)
	case "YieldFrom":
		paren := p > smuPYield
		w.open(paren)
		w.write("yield from ")
		v := n.Node("value")
		if v == nil {
			smuRaise("Node can't be used without a value attribute.")
		}
		w.traverse(v, smuPAtom)
		w.close(paren)
	case "JoinedStr":
		w.joinedStr(n)
	case "FormattedValue":
		w.formattedValue(n)
	case "Name":
		w.write(n.Str("id"))
	case "Constant":
		c, ok := n.constVal()
		if !ok {
			smuRaise("Constant without a value")
		}
		if c.T == "Ellipsis" {
			w.write("...")
			return
		}
		if n.Str("kind") == "u" {
			w.write("u")
		}
		w.constant(c)
	case "List":
		w.write("[")
		w.commaList(n.List("elts"))
		w.write("]")
	case "ListComp", "GeneratorExp", "SetComp":
		open, close := "[", "]"
		if n.Kind == "GeneratorExp" {
			open, close = "(", ")"
		} else if n.Kind == "SetComp" {
			open, close = "{", "}"
		}
		w.write(open)
		w.traverse(n.Node("elt"), smuPTest)
		for _, g := range n.List("generators") {
			w.traverse(g, smuPTest)
		}
		w.write(close)
	case "DictComp":
		w.write("{")
		w.traverse(n.Node("key"), smuPTest)
		w.write(": ")
		w.traverse(n.Node("value"), smuPTest)
		for _, g := range n.List("generators") {
			w.traverse(g, smuPTest)
		}
		w.write("}")
	case "comprehension":
		if n.Integer("is_async") != 0 {
			w.write(" async for ")
		} else {
			w.write(" for ")
		}
		w.traverse(n.Node("target"), smuPTuple)
		w.write(" in ")
		w.traverse(n.Node("iter"), smuPOr)
		for _, c := range n.List("ifs") {
			w.write(" if ")
			w.traverse(c, smuPOr)
		}
	case "IfExp":
		paren := p > smuPTest
		w.open(paren)
		w.traverse(n.Node("body"), smuPOr)
		w.write(" if ")
		w.traverse(n.Node("test"), smuPOr)
		w.write(" else ")
		w.traverse(n.Node("orelse"), smuPTest)
		w.close(paren)
	case "Set":
		if elts := n.List("elts"); len(elts) > 0 {
			w.write("{")
			w.commaList(elts)
			w.write("}")
		} else {
			w.write("{*()}")
		}
	case "Dict":
		keys, values := n.List("keys"), n.List("values")
		w.write("{")
		for i := 0; i < len(keys) && i < len(values); i++ {
			if i > 0 {
				w.write(", ")
			}
			if keys[i] == nil {
				w.write("**")
				w.traverse(values[i], smuPExpr)
			} else {
				w.traverse(keys[i], smuPTest)
				w.write(": ")
				w.traverse(values[i], smuPTest)
			}
		}
		w.write("}")
	case "Tuple":
		elts := n.List("elts")
		paren := len(elts) == 0 || p > smuPTuple
		w.open(paren)
		w.itemsView(elts)
		w.close(paren)
	case "UnaryOp":
		var op string
		opPrec := smuPFactor
		switch k := smuOpKind(n.Node("op")); k {
		case "Invert":
			op = "~"
		case "Not":
			op, opPrec = "not", smuPNot
		case "UAdd":
			op = "+"
		case "USub":
			op = "-"
		default:
			smuRaise("unknown unary operator " + k)
		}
		paren := p > opPrec
		w.open(paren)
		w.write(op)
		if opPrec != smuPFactor {
			w.write(" ")
		}
		w.traverse(n.Node("operand"), opPrec)
		w.close(paren)
	case "BinOp":
		op, opPrec := smuBinop(n.Node("op"))
		paren := p > opPrec
		w.open(paren)
		left, right := opPrec, opPrec.next()
		if op == "**" {
			left, right = opPrec.next(), opPrec
		}
		w.traverse(n.Node("left"), left)
		w.write(" " + op + " ")
		w.traverse(n.Node("right"), right)
		w.close(paren)
	case "Compare":
		paren := p > smuPCmp
		w.open(paren)
		w.traverse(n.Node("left"), smuPExpr)
		ops, comps := n.List("ops"), n.List("comparators")
		for i := 0; i < len(ops) && i < len(comps); i++ {
			w.write(" " + smuCmpop(ops[i]) + " ")
			w.traverse(comps[i], smuPExpr)
		}
		w.close(paren)
	case "BoolOp":
		var op string
		var opPrec smuPrec
		switch k := smuOpKind(n.Node("op")); k {
		case "And":
			op, opPrec = " and ", smuPAnd
		case "Or":
			op, opPrec = " or ", smuPOr
		default:
			smuRaise("unknown boolean operator " + k)
		}
		paren := p > opPrec
		w.open(paren)
		for i, v := range n.List("values") {
			if i > 0 {
				w.write(op)
			}
			opPrec = opPrec.next() // increasing_level_traverse: one level more per value
			w.traverse(v, opPrec)
		}
		w.close(paren)
	case "Attribute":
		v := n.Node("value")
		w.traverse(v, smuPAtom)
		if v != nil && v.Kind == "Constant" {
			if c, ok := v.constVal(); ok && (c.T == "int" || c.T == "bool") {
				w.write(" ")
			}
		}
		w.write(".")
		w.write(n.Str("attr"))
	case "Call":
		w.traverse(n.Node("func"), smuPAtom)
		w.write("(")
		args, kws := n.List("args"), n.List("keywords")
		w.commaList(args)
		if len(args) > 0 && len(kws) > 0 {
			w.write(", ")
		}
		w.commaList(kws)
		w.write(")")
	case "Subscript":
		w.traverse(n.Node("value"), smuPAtom)
		w.write("[")
		s := n.Node("slice")
		if s != nil && s.Kind == "Tuple" && len(s.List("elts")) > 0 {
			w.itemsView(s.List("elts"))
		} else {
			w.traverse(s, smuPTest)
		}
		w.write("]")
	case "Starred":
		w.write("*")
		w.traverse(n.Node("value"), smuPExpr)
	case "Slice":
		if lo := n.Node("lower"); lo != nil {
			w.traverse(lo, smuPTest)
		}
		w.write(":")
		if up := n.Node("upper"); up != nil {
			w.traverse(up, smuPTest)
		}
		if st := n.Node("step"); st != nil {
			w.write(":")
			w.traverse(st, smuPTest)
		}
	case "Lambda":
		paren := p > smuPTest
		w.open(paren)
		w.write("lambda")
		if a := n.Node("args"); a != nil && smuArgsNonEmpty(a) {
			w.write(" ")
			w.traverse(a, smuPTest)
		} else if a == nil {
			smuRaise("Lambda without arguments")
		}
		w.write(": ")
		w.traverse(n.Node("body"), smuPTest)
		w.close(paren)

	// -- helper nodes
	case "arg":
		w.write(n.Str("arg"))
		if a := n.Node("annotation"); a != nil {
			w.write(": ")
			w.traverse(a, smuPTest)
		}
	case "arguments":
		w.arguments(n)
	case "keyword":
		if n.isNoneStr("arg") {
			w.write("**")
		} else {
			w.write(n.Str("arg"))
			w.write("=")
		}
		w.traverse(n.Node("value"), smuPTest)
	case "alias":
		w.write(n.Str("name"))
		if as := n.Str("asname"); as != "" {
			w.write(" as " + as)
		}
	case "withitem":
		w.traverse(n.Node("context_expr"), smuPTest)
		if v := n.Node("optional_vars"); v != nil {
			w.write(" as ")
			w.traverse(v, smuPTest)
		}

	// -- match statement
	case "match_case":
		w.fill("case ")
		w.traverse(n.Node("pattern"), smuPTest)
		if g := n.Node("guard"); g != nil {
			w.write(" if ")
			w.traverse(g, smuPTest)
		}
		w.block("", n.List("body"))
	case "MatchValue":
		w.traverse(n.Node("value"), smuPTest)
	case "MatchSingleton":
		f := n.field("value")
		var v any
		if f != nil {
			v = f.Val
		}
		switch x := v.(type) {
		case nil:
			w.write("None")
		case bool:
			if x {
				w.write("True")
			} else {
				w.write("False")
			}
		case smConst:
			w.constant(x)
		default:
			smuRaise("MatchSingleton value")
		}
	case "MatchSequence":
		w.write("[")
		w.commaList(n.List("patterns"))
		w.write("]")
	case "MatchStar":
		name := n.Str("name")
		if n.isNoneStr("name") {
			name = "_"
		}
		w.write("*" + name)
	case "MatchMapping":
		keys, pats := n.List("keys"), n.List("patterns")
		if len(keys) != len(pats) {
			smuRaise("zip() strict: MatchMapping keys/patterns")
		}
		w.write("{")
		for i := range keys {
			if i > 0 {
				w.write(", ")
			}
			w.traverse(keys[i], smuPTest)
			w.write(": ")
			w.traverse(pats[i], smuPTest)
		}
		if !n.isNoneStr("rest") {
			if len(keys) > 0 {
				w.write(", ")
			}
			w.write("**" + n.Str("rest"))
		}
		w.write("}")
	case "MatchClass":
		w.traverse(n.Node("cls"), smuPAtom)
		w.write("(")
		pats := n.List("patterns")
		w.commaList(pats)
		var attrs []string
		if f := n.field("kwd_attrs"); f != nil {
			attrs, _ = f.Val.([]string)
		}
		if len(attrs) > 0 {
			kp := n.List("kwd_patterns")
			if len(kp) != len(attrs) {
				smuRaise("zip() strict: MatchClass kwd_attrs/kwd_patterns")
			}
			if len(pats) > 0 {
				w.write(", ")
			}
			for i, a := range attrs {
				if i > 0 {
					w.write(", ")
				}
				w.write(a + "=")
				w.traverse(kp[i], smuPTest)
			}
		}
		w.write(")")
	case "MatchAs":
		pat := n.Node("pattern")
		switch {
		case n.isNoneStr("name"):
			w.write("_")
		case pat == nil:
			w.write(n.Str("name"))
		default:
			paren := p > smuPTest
			w.open(paren)
			w.traverse(pat, smuPBor)
			w.write(" as " + n.Str("name"))
			w.close(paren)
		}
	case "MatchOr":
		paren := p > smuPBor
		w.open(paren)
		for i, x := range n.List("patterns") {
			if i > 0 {
				w.write(" | ")
			}
			w.traverse(x, smuPBor.next())
		}
		w.close(paren)
	default:
		smuRaise("no visitor for " + n.Kind)
	}
}

// ---- statement helpers ---------------------------------------------------------

func (w *smuW) module(n *SmNode) {
	w.ignores = map[int]string{}
	for _, ig := range n.List("type_ignores") {
		if ig != nil {
			w.ignores[ig.Lineno] = "ignore" + ig.Str("tag")
		}
	}
	w.docstringAndBody(n)
	w.ignores = nil
}

// docstringAndBody is _write_docstring_and_traverse_body.
func (w *smuW) docstringAndBody(n *SmNode) {
	body := n.List("body")
	if len(body) > 0 && body[0] != nil && body[0].Kind == "Expr" {
		if v := body[0].Node("value"); v != nil && v.Kind == "Constant" {
			if c, ok := v.constVal(); ok && c.T == "str" {
				// _write_docstring
				w.fill("")
				if v.Str("kind") == "u" {
					w.write("u")
				}
				s, quotes := smuStrLiteral(c.S, smuQuotesMulti, false)
				w.write(quotes[0] + s + quotes[0])
				w.stmts(body[1:])
				return
			}
		}
	}
	w.stmts(body)
}

func (w *smuW) typeParams(list []*SmNode) {
	if len(list) == 0 {
		return
	}
	w.write("[")
	w.commaList(list)
	w.write("]")
}

// smuArgsNonEmpty reports whether visit_arguments writes anything.
func smuArgsNonEmpty(a *SmNode) bool {
	return len(a.List("posonlyargs")) > 0 || len(a.List("args")) > 0 || len(a.List("kwonlyargs")) > 0 ||
		a.Node("vararg") != nil || a.Node("kwarg") != nil
}

func (w *smuW) arguments(n *SmNode) {
	first := true
	sep := func() {
		if first {
			first = false
		} else {
			w.write(", ")
		}
	}
	posonly, args := n.List("posonlyargs"), n.List("args")
	all := make([]*SmNode, 0, len(posonly)+len(args))
	all = append(append(all, posonly...), args...)
	defaults := n.List("defaults")
	off := len(all) - len(defaults)
	if off < 0 {
		all = nil // zip() over [None] * negative + defaults: Python pairs nothing sensible; never parsed
	}
	for i, a := range all {
		sep()
		w.traverse(a, smuPTest)
		if j := i - off; j >= 0 && defaults[j] != nil {
			w.write("=")
			w.traverse(defaults[j], smuPTest)
		}
		if i+1 == len(posonly) {
			w.write(", /")
		}
	}
	vararg := n.Node("vararg")
	kwonly := n.List("kwonlyargs")
	if vararg != nil || len(kwonly) > 0 {
		sep()
		w.write("*")
		if vararg != nil {
			w.write(vararg.Str("arg"))
			if ann := vararg.Node("annotation"); ann != nil {
				w.write(": ")
				w.traverse(ann, smuPTest)
			}
		}
	}
	kwd := n.List("kw_defaults")
	for i, a := range kwonly {
		if i >= len(kwd) {
			break
		}
		w.write(", ")
		w.traverse(a, smuPTest)
		if d := kwd[i]; d != nil {
			w.write("=")
			w.traverse(d, smuPTest)
		}
	}
	if kwarg := n.Node("kwarg"); kwarg != nil {
		sep()
		w.write("**" + kwarg.Str("arg"))
		if ann := kwarg.Node("annotation"); ann != nil {
			w.write(": ")
			w.traverse(ann, smuPTest)
		}
	}
}

// ---- operators -----------------------------------------------------------------

func smuOpKind(op *SmNode) string {
	if op == nil {
		return ""
	}
	return op.Kind
}

// smuBinop is the binop / binop_precedence tables.
func smuBinop(op *SmNode) (string, smuPrec) {
	switch k := smuOpKind(op); k {
	case "Add":
		return "+", smuPArith
	case "Sub":
		return "-", smuPArith
	case "Mult":
		return "*", smuPTerm
	case "MatMult":
		return "@", smuPTerm
	case "Div":
		return "/", smuPTerm
	case "Mod":
		return "%", smuPTerm
	case "LShift":
		return "<<", smuPShift
	case "RShift":
		return ">>", smuPShift
	case "BitOr":
		return "|", smuPBor
	case "BitXor":
		return "^", smuPBxor
	case "BitAnd":
		return "&", smuPBand
	case "FloorDiv":
		return "//", smuPTerm
	case "Pow":
		return "**", smuPPower
	default:
		smuRaise("unknown binary operator " + k)
	}
	return "", 0
}

func smuCmpop(op *SmNode) string {
	switch k := smuOpKind(op); k {
	case "Eq":
		return "=="
	case "NotEq":
		return "!="
	case "Lt":
		return "<"
	case "LtE":
		return "<="
	case "Gt":
		return ">"
	case "GtE":
		return ">="
	case "Is":
		return "is"
	case "IsNot":
		return "is not"
	case "In":
		return "in"
	case "NotIn":
		return "not in"
	default:
		smuRaise("unknown comparison operator " + k)
	}
	return ""
}

// ---- literals and f-strings ----------------------------------------------------

// constant is _write_constant for a Constant's value (Ellipsis handled by the caller).
func (w *smuW) constant(c smConst) {
	switch c.T {
	case "str":
		w.write(smuReprStr(c.S))
	case "bytes":
		w.write(smuReprBytes(c.B))
	case "int":
		s, ok := smuReprInt(c.I)
		if !ok {
			smuRaise("Exceeds the limit (4300 digits) for integer string conversion")
		}
		w.write(s)
	case "float":
		w.write(smuReprFloat(c.F))
	case "complex":
		w.write(smuReprImag(c.F))
	case "bool":
		if c.V {
			w.write("True")
		} else {
			w.write("False")
		}
	case "None":
		w.write("None")
	case "Ellipsis":
		w.write("Ellipsis")
	default:
		smuRaise("constant of type " + c.T)
	}
}

// joinedStr is visit_JoinedStr (3.12, PEP 701 quote selection).
func (w *smuW) joinedStr(n *SmNode) {
	w.write("f")
	values := n.List("values")
	type part struct {
		text    string
		isConst bool
	}
	parts := make([]part, len(values))
	for i, v := range values {
		sub := &smuW{}
		sub.fstringInner(v, false)
		parts[i] = part{sub.b.String(), v != nil && v.Kind == "Constant"}
	}
	quoteTypes := smuQuotesAll
	fallback := false
	newParts := make([]string, 0, len(parts))
	for _, pt := range parts {
		value := pt.text
		if pt.isConst {
			var nq []string
			value, nq = smuStrLiteral(value, quoteTypes, true)
			if smuDisjoint(nq, quoteTypes) {
				fallback = true
				break
			}
			quoteTypes = nq
		} else {
			if strings.IndexByte(value, '\n') >= 0 {
				var mq []string
				for _, q := range quoteTypes {
					if smuIsMultiQuote(q) {
						mq = append(mq, q)
					}
				}
				if len(mq) == 0 {
					smuRaise("AssertionError in visit_JoinedStr")
				}
				quoteTypes = mq
			}
			var nq []string
			for _, q := range quoteTypes {
				if !strings.Contains(value, q) {
					nq = append(nq, q)
				}
			}
			if len(nq) > 0 {
				quoteTypes = nq
			}
		}
		newParts = append(newParts, value)
	}
	if fallback {
		quoteTypes = []string{"'''"}
		newParts = newParts[:0]
		for _, pt := range parts {
			value := pt.text
			if pt.isConst {
				r := smuReprStr("\"" + value) // repr picks single quotes
				if !strings.HasPrefix(r, "'\"") {
					smuRaise("AssertionError in visit_JoinedStr fallback")
				}
				value = r[2 : len(r)-1]
			}
			newParts = append(newParts, value)
		}
	}
	q := quoteTypes[0]
	w.write(q)
	for _, s := range newParts {
		w.write(s)
	}
	w.write(q)
}

func smuDisjoint(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return false
			}
		}
	}
	return true
}

// fstringInner is _write_fstring_inner.
func (w *smuW) fstringInner(n *SmNode, isFormatSpec bool) {
	if n == nil {
		smuRaise("Unexpected node inside JoinedStr, None")
	}
	switch n.Kind {
	case "JoinedStr":
		for _, v := range n.List("values") {
			w.fstringInner(v, isFormatSpec)
		}
		return
	case "Constant":
		if c, ok := n.constVal(); ok && c.T == "str" {
			v := c.S
			if strings.ContainsAny(v, "{}") {
				v = strings.ReplaceAll(v, "{", "{{")
				v = strings.ReplaceAll(v, "}", "}}")
			}
			if isFormatSpec && strings.ContainsAny(v, "\\'\"\n") {
				v = strings.ReplaceAll(v, "\\", "\\\\")
				v = strings.ReplaceAll(v, "'", "\\'")
				v = strings.ReplaceAll(v, "\"", "\\\"")
				v = strings.ReplaceAll(v, "\n", "\\n")
			}
			w.write(v)
			return
		}
	case "FormattedValue":
		w.formattedValue(n)
		return
	}
	smuRaise("Unexpected node inside JoinedStr, " + n.Kind)
}

// formattedValue is visit_FormattedValue: the value is unparsed by a fresh
// _Unparser at precedence TEST.next().
func (w *smuW) formattedValue(n *SmNode) {
	w.write("{")
	expr := smuUnparseAt(n.Node("value"), smuPTest.next())
	if strings.HasPrefix(expr, "{") {
		w.write(" ")
	}
	w.write(expr)
	if conv := n.Integer("conversion"); conv != -1 {
		w.write("!" + string(rune(conv)))
	}
	if spec := n.Node("format_spec"); spec != nil {
		w.write(":")
		w.fstringInner(spec, true)
	}
	w.write("}")
}
