package codesum

// sm_pyparse.go: ast.parse for Python source, a port of CPython 3.12's PEG
// parser (Grammar/python.gram + Parser/action_helpers.c) on top of the
// tokenizer in sm_pytok.go. The tree mirrors `ast` (see sm_ast.go) with
// CPython's positions; any input CPython rejects (SyntaxError, IndentationError,
// TabError, the null-byte error, RecursionError, MemoryError) is an error here.
//
// Layout: sm_pyparse.go (driver, statements), sm_pyparse_expr.go
// (expressions, targets, arguments), sm_pyparse_str.go (literals, f-strings),
// sm_pyparse_pat.go (match patterns).
//
// The parser is recursive descent; where the grammar needs PEG backtracking
// (the `match` soft keyword, parenthesised with-items) a failed attempt is
// recovered and the next alternative parsed from the saved position.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// smpyMaxStack is pegen's MAXSTACK: deeper rule nesting is a MemoryError.
const smpyMaxStack = 6000

// smpyMaxASTDepth: converting a deeper tree to Python objects raises
// RecursionError ("maximum recursion depth exceeded during ast construction";
// Py_C_RECURSION_LIMIT is 3000 on Windows builds of 3.12).
const smpyMaxASTDepth = 2998

type smpyParser struct {
	src    string
	toks   []smTok
	pos    int
	meta   map[int32]string
	level  int
	barry  bool
	surr   bool // a decoded string holds surrogates (fixed up after the parse)
	nodes  []SmNode
	fields []smField
}

// SmParsePython is ast.parse(source): the Module node, or an error where CPython
// raises SyntaxError / ValueError (null bytes) / RecursionError / MemoryError.
func SmParsePython(source string) (root *SmNode, err error) {
	if strings.IndexByte(source, 0) >= 0 {
		return nil, &smpyError{Kind: "SyntaxError", Msg: "source code string cannot contain null bytes", Line: 1}
	}
	src := smTokPrepare(source)
	toks, meta, terr := smTokenize(src)
	if terr != nil {
		return nil, terr
	}
	p := &smpyParser{src: src, toks: toks, meta: meta}
	deep := false
	if e, raised := platform.CatchAs[*smpyError](func() {
		root = p.file()
		if p.surr {
			smpyFixSurrogatesTree(root)
		}
		deep = smpyDepth(root, 1) > smpyMaxASTDepth
	}); raised {
		return nil, e
	}
	if deep {
		return nil, &smpyError{Kind: "RecursionError", Msg: "maximum recursion depth exceeded during ast construction"}
	}
	return root, nil
}

// smpyDepth is the deepest node chain (the root counts 1); it stops early once
// past the limit.
func smpyDepth(n *SmNode, d int) int {
	if d > smpyMaxASTDepth {
		return d
	}
	best := d
	for i := range n.F {
		f := &n.F[i]
		if f.IsList {
			for _, c := range f.List {
				if c == nil {
					continue
				}
				if x := smpyDepth(c, d+1); x > best {
					best = x
					if best > smpyMaxASTDepth {
						return best
					}
				}
			}
		} else if f.Node != nil {
			if x := smpyDepth(f.Node, d+1); x > best {
				best = x
				if best > smpyMaxASTDepth {
					return best
				}
			}
		}
	}
	return best
}

// ---- infrastructure -------------------------------------------------------

func (p *smpyParser) node(kind string, nf int) *SmNode {
	if len(p.nodes) == 0 {
		p.nodes = make([]SmNode, 256)
	}
	n := &p.nodes[0]
	p.nodes = p.nodes[1:]
	n.Kind = kind
	if nf > 0 {
		if len(p.fields) < nf {
			p.fields = make([]smField, 1024)
		}
		n.F = p.fields[0:0:nf]
		p.fields = p.fields[nf:]
	}
	return n
}

// opNode is an operator leaf (Add, Not, Eq, ...).
func (p *smpyParser) opNode(kind string) *SmNode {
	return p.node(kind, 0)
}

func smpyF(name string, n *SmNode) smField { return smField{Name: name, Node: n} }

func smpyL(name string, l []*SmNode) smField { return smField{Name: name, List: l, IsList: true} }

func smpyV(name string, v any) smField { return smField{Name: name, Val: v} }

// lastTok is _PyPegen_get_last_nonnwhitespace_token.
func (p *smpyParser) lastTok() *smTok {
	for m := p.pos - 1; m >= 0; m-- {
		t := &p.toks[m]
		if t.typ != smTokEnd && t.typ != smTokNewline && t.typ != smTokIndent && t.typ != smTokDedent {
			return t
		}
	}
	return &p.toks[0]
}

// span sets n's position to EXTRA of a rule that started at token s and has
// consumed everything up to p.pos.
func (p *smpyParser) span(n *SmNode, s int) *SmNode {
	st := &p.toks[s]
	e := p.lastTok()
	n.Lineno, n.Col = int(st.line), int(st.col)
	n.EndLineno, n.EndCol = int(e.eline), int(e.ecol)
	return n
}

func (p *smpyParser) tokPos(n *SmNode, i int) *SmNode {
	t := &p.toks[i]
	n.Lineno, n.Col, n.EndLineno, n.EndCol = int(t.line), int(t.col), int(t.eline), int(t.ecol)
	return n
}

func (p *smpyParser) lv(k int) {
	p.level += k
	if p.level > smpyMaxStack {
		panic(&smpyError{Kind: "MemoryError", Msg: "Parser stack overflowed - Python source too complex to parse",
			Line: int(p.toks[p.pos].line), Col: int(p.toks[p.pos].col)})
	}
}

func (p *smpyParser) fail(msg string) {
	t := &p.toks[p.pos]
	panic(&smpyError{Kind: "SyntaxError", Msg: msg, Line: int(t.line), Col: int(t.col)})
}

func (p *smpyParser) t() *smTok { return &p.toks[p.pos] }

func (p *smpyParser) tokAt(i int) *smTok {
	if i >= len(p.toks) {
		return &p.toks[len(p.toks)-1]
	}
	return &p.toks[i]
}

func (p *smpyParser) op(o uint8) bool {
	t := &p.toks[p.pos]
	return t.typ == smTokOp && t.op == o
}

func (p *smpyParser) opAt(i int, o uint8) bool {
	t := p.tokAt(i)
	return t.typ == smTokOp && t.op == o
}

func (p *smpyParser) kw(k uint8) bool {
	t := &p.toks[p.pos]
	return t.typ == smTokName && t.op == k
}

func (p *smpyParser) kwAt(i int, k uint8) bool {
	t := p.tokAt(i)
	return t.typ == smTokName && t.op == k
}

// name: a NAME token that is not a keyword.
func (p *smpyParser) name() bool {
	t := &p.toks[p.pos]
	return t.typ == smTokName && t.op == 0
}

func (p *smpyParser) nameAt(i int) bool {
	t := p.tokAt(i)
	return t.typ == smTokName && t.op == 0
}

func (p *smpyParser) text(i int) string {
	t := &p.toks[i]
	return p.src[t.ts:t.te]
}

// soft: a NAME token with this text (soft keywords).
func (p *smpyParser) soft(s string) bool {
	t := &p.toks[p.pos]
	return t.typ == smTokName && t.op == 0 && int(t.te-t.ts) == len(s) && p.src[t.ts:t.te] == s
}

func (p *smpyParser) expectOp(o uint8) {
	if !p.op(o) {
		p.fail("invalid syntax")
	}
	p.pos++
}

func (p *smpyParser) expectKw(k uint8) {
	if !p.kw(k) {
		p.fail("invalid syntax")
	}
	p.pos++
}

// ident is the identifier of NAME token i (NFKC-normalised when non-ASCII).
func (p *smpyParser) ident(i int) string {
	s := p.text(i)
	for k := 0; k < len(s); k++ {
		if s[k] >= 0x80 {
			return smUniNFKC(s)
		}
	}
	return s
}

// expectName consumes a NAME and returns its identifier.
func (p *smpyParser) expectName() string {
	if !p.name() {
		p.fail("invalid syntax")
	}
	s := p.ident(p.pos)
	p.pos++
	return s
}

func (p *smpyParser) nameNode(i int) *SmNode {
	n := p.node("Name", 1)
	n.F = append(n.F, smpyV("id", p.ident(i)))
	return p.tokPos(n, i)
}

// tryParse runs f from the current position; on a parse error it restores
// the position (and the stack depth) and reports false.
func (p *smpyParser) tryParse(f func() bool) (ok bool) {
	save, saveLevel := p.pos, p.level
	if _, raised := platform.CatchAs[*smpyError](func() { ok = f() }); raised {
		ok = false
	}
	if !ok {
		p.pos, p.level = save, saveLevel
	}
	return ok
}

// ---- statements -----------------------------------------------------------

func (p *smpyParser) file() *SmNode {
	var body []*SmNode
	for p.t().typ != smTokEnd {
		body = p.statement(body)
	}
	m := p.node("Module", 2)
	m.F = append(m.F, smpyL("body", body), smpyL("type_ignores", nil))
	return m
}

func (p *smpyParser) statement(out []*SmNode) []*SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	t := p.t()
	switch t.typ {
	case smTokName:
		switch t.op {
		case smKwDef:
			return append(out, p.funcDef(nil))
		case smKwIf:
			return append(out, p.ifStmt())
		case smKwClass:
			return append(out, p.classDef(nil))
		case smKwWith:
			return append(out, p.withStmt())
		case smKwFor:
			return append(out, p.forStmt())
		case smKwTry:
			return append(out, p.tryStmt())
		case smKwWhile:
			return append(out, p.whileStmt())
		case smKwAsync:
			switch {
			case p.kwAt(p.pos+1, smKwDef):
				return append(out, p.funcDef(nil))
			case p.kwAt(p.pos+1, smKwWith):
				return append(out, p.withStmt())
			case p.kwAt(p.pos+1, smKwFor):
				return append(out, p.forStmt())
			}
			p.fail("invalid syntax")
		case 0:
			if p.soft("match") {
				if n := p.matchStmt(); n != nil {
					return append(out, n)
				}
			}
		}
	case smTokOp:
		if t.op == smOpAt {
			return append(out, p.decorated())
		}
	}
	return p.simpleStmts(out)
}

func (p *smpyParser) block() []*SmNode {
	p.lv(1)
	defer func() { p.level-- }()
	if p.t().typ == smTokNewline {
		p.pos++
		if p.t().typ != smTokIndent {
			p.fail("expected an indented block")
		}
		p.pos++
		var body []*SmNode
		for p.t().typ != smTokDedent {
			body = p.statement(body)
		}
		p.pos++
		return body
	}
	return p.simpleStmts(nil)
}

func (p *smpyParser) simpleStmts(out []*SmNode) []*SmNode {
	for {
		out = append(out, p.simpleStmt())
		if !p.op(smOpSemi) {
			break
		}
		p.pos++
		if p.t().typ == smTokNewline {
			break
		}
	}
	if p.t().typ != smTokNewline {
		p.fail("invalid syntax")
	}
	p.pos++
	return out
}

func (p *smpyParser) simpleStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	t := p.t()
	s := p.pos
	if t.typ == smTokName {
		switch t.op {
		case smKwReturn:
			p.pos++
			var v *SmNode
			if p.startsStarExpr() {
				v = p.starExpressions()
			}
			n := p.node("Return", 1)
			n.F = append(n.F, smpyF("value", v))
			return p.span(n, s)
		case smKwImport:
			return p.importName()
		case smKwFrom:
			return p.importFrom()
		case smKwRaise:
			p.pos++
			var exc, cause *SmNode
			if p.startsExpr() {
				exc = p.expression()
				if p.kw(smKwFrom) {
					p.pos++
					cause = p.expression()
				}
			}
			n := p.node("Raise", 2)
			n.F = append(n.F, smpyF("exc", exc), smpyF("cause", cause))
			return p.span(n, s)
		case smKwPass, smKwBreak, smKwContinue:
			p.pos++
			kind := "Pass"
			if t.op == smKwBreak {
				kind = "Break"
			} else if t.op == smKwContinue {
				kind = "Continue"
			}
			return p.span(p.node(kind, 0), s)
		case smKwDel:
			return p.delStmt()
		case smKwAssert:
			p.pos++
			test := p.expression()
			var msg *SmNode
			if p.op(smOpComma) {
				p.pos++
				msg = p.expression()
			}
			n := p.node("Assert", 2)
			n.F = append(n.F, smpyF("test", test), smpyF("msg", msg))
			return p.span(n, s)
		case smKwGlobal, smKwNonlocal:
			p.pos++
			var names []string
			for {
				names = append(names, p.expectName())
				if !p.op(smOpComma) {
					break
				}
				p.pos++
			}
			kind := "Global"
			if t.op == smKwNonlocal {
				kind = "Nonlocal"
			}
			n := p.node(kind, 1)
			n.F = append(n.F, smField{Name: "names", Val: names, IsList: true})
			return p.span(n, s)
		case 0:
			if p.soft("type") && p.nameAt(p.pos+1) {
				return p.typeAlias()
			}
		}
	}
	return p.exprStmt()
}

var smpyAugOps = map[uint8]string{
	smOpPlusEqual: "Add", smOpMinEqual: "Sub", smOpStarEqual: "Mult", smOpAtEqual: "MatMult",
	smOpSlashEqual: "Div", smOpPercentEqual: "Mod", smOpAmperEqual: "BitAnd", smOpVbarEqual: "BitOr",
	smOpCircumflexEqual: "BitXor", smOpLeftShiftEqual: "LShift", smOpRightShiftEqual: "RShift",
	smOpDoubleStarEqual: "Pow", smOpDoubleSlashEqual: "FloorDiv",
}

func (p *smpyParser) yieldOrStarExprs() *SmNode {
	if p.kw(smKwYield) {
		return p.yieldExpr()
	}
	return p.starExpressions()
}

// smpySingleTarget: single_target (Name / Attribute / Subscript, maybe in parentheses).
func smpySingleTarget(n *SmNode) bool {
	switch n.Kind {
	case "Name", "Attribute", "Subscript":
		return true
	}
	return false
}

func (p *smpyParser) exprStmt() *SmNode {
	s := p.pos
	if p.kw(smKwYield) {
		y := p.yieldExpr()
		n := p.node("Expr", 1)
		n.F = append(n.F, smpyF("value", y))
		return p.span(n, s)
	}
	e := p.starExpressions()
	t := p.t()
	if t.typ == smTokOp {
		switch t.op {
		case smOpEqual:
			targets := []*SmNode{e}
			var value *SmNode
			for {
				p.pos++
				v := p.yieldOrStarExprs()
				if p.op(smOpEqual) {
					targets = append(targets, v)
					continue
				}
				value = v
				break
			}
			for _, tg := range targets {
				if !smpyValidTarget(tg, true) {
					p.fail("cannot assign to expression")
				}
			}
			n := p.node("Assign", 3)
			n.F = append(n.F, smpyL("targets", targets), smpyF("value", value), smpyV("type_comment", nil))
			return p.span(n, s)
		case smOpColon:
			if !smpySingleTarget(e) {
				p.fail("illegal target for annotation")
			}
			simple := int64(0)
			if e.Kind == "Name" && p.toks[s].typ == smTokName {
				simple = 1
			}
			p.pos++
			ann := p.expression()
			var value *SmNode
			if p.op(smOpEqual) {
				p.pos++
				value = p.yieldOrStarExprs()
			}
			n := p.node("AnnAssign", 4)
			n.F = append(n.F, smpyF("target", e), smpyF("annotation", ann), smpyF("value", value), smpyV("simple", simple))
			return p.span(n, s)
		default:
			if opk, ok := smpyAugOps[t.op]; ok {
				if !smpySingleTarget(e) {
					p.fail("illegal expression for augmented assignment")
				}
				p.pos++
				value := p.yieldOrStarExprs()
				n := p.node("AugAssign", 3)
				n.F = append(n.F, smpyF("target", e), smpyF("op", p.opNode(opk)), smpyF("value", value))
				return p.span(n, s)
			}
		}
	}
	n := p.node("Expr", 1)
	n.F = append(n.F, smpyF("value", e))
	return p.span(n, s)
}

func (p *smpyParser) delStmt() *SmNode {
	s := p.pos
	p.pos++
	var targets []*SmNode
	for {
		e := p.primaryTarget()
		if !smpyValidDelTarget(e) {
			p.fail("cannot delete expression")
		}
		targets = append(targets, e)
		if !p.op(smOpComma) {
			break
		}
		p.pos++
		if !p.startsTarget() {
			break
		}
	}
	if !p.op(smOpSemi) && p.t().typ != smTokNewline {
		p.fail("invalid syntax")
	}
	n := p.node("Delete", 1)
	n.F = append(n.F, smpyL("targets", targets))
	return p.span(n, s)
}

func (p *smpyParser) dottedName() string {
	name := p.expectName()
	for p.op(smOpDot) {
		p.pos++
		name += "." + p.expectName()
	}
	return name
}

func (p *smpyParser) importName() *SmNode {
	s := p.pos
	p.pos++
	var names []*SmNode
	for {
		as := p.pos
		name := p.dottedName()
		var asname any
		if p.kw(smKwAs) {
			p.pos++
			asname = p.expectName()
		}
		a := p.node("alias", 2)
		a.F = append(a.F, smpyV("name", name), smpyV("asname", asname))
		names = append(names, p.span(a, as))
		if !p.op(smOpComma) {
			break
		}
		p.pos++
	}
	n := p.node("Import", 1)
	n.F = append(n.F, smpyL("names", names))
	return p.span(n, s)
}

func (p *smpyParser) importFromAsName() *SmNode {
	as := p.pos
	name := p.expectName()
	var asname any
	if p.kw(smKwAs) {
		p.pos++
		asname = p.expectName()
	}
	a := p.node("alias", 2)
	a.F = append(a.F, smpyV("name", name), smpyV("asname", asname))
	return p.span(a, as)
}

func (p *smpyParser) importFrom() *SmNode {
	s := p.pos
	p.pos++
	level := int64(0)
	for {
		if p.op(smOpDot) {
			level++
		} else if p.op(smOpEllipsis) {
			level += 3
		} else {
			break
		}
		p.pos++
	}
	var module any
	if level == 0 || !p.kw(smKwImport) {
		module = p.dottedName()
	}
	p.expectKw(smKwImport)
	var names []*SmNode
	switch {
	case p.op(smOpStar):
		a := p.node("alias", 2)
		a.F = append(a.F, smpyV("name", "*"), smpyV("asname", nil))
		names = append(names, p.tokPos(a, p.pos))
		p.pos++
	case p.op(smOpLpar):
		p.pos++
		for {
			names = append(names, p.importFromAsName())
			if !p.op(smOpComma) {
				break
			}
			p.pos++
			if p.op(smOpRpar) {
				break
			}
		}
		p.expectOp(smOpRpar)
	default:
		for {
			names = append(names, p.importFromAsName())
			if !p.op(smOpComma) {
				break
			}
			p.pos++
			if !p.name() {
				p.fail("trailing comma not allowed without surrounding parentheses")
			}
		}
	}
	if level == 0 && module == "__future__" {
		for _, a := range names {
			if a.Str("name") == "barry_as_FLUFL" {
				p.barry = true
			}
		}
	}
	n := p.node("ImportFrom", 3)
	n.F = append(n.F, smpyV("module", module), smpyL("names", names), smpyV("level", level))
	return p.span(n, s)
}

func (p *smpyParser) typeAlias() *SmNode {
	s := p.pos
	p.pos++ // type
	nm := p.nameNode(p.pos)
	p.pos++
	tps := p.typeParamsOpt()
	p.expectOp(smOpEqual)
	value := p.expression()
	n := p.node("TypeAlias", 3)
	n.F = append(n.F, smpyF("name", nm), smpyL("type_params", tps), smpyF("value", value))
	return p.span(n, s)
}

// typeParamsOpt parses `[type_params]` (PEP 695) when present.
func (p *smpyParser) typeParamsOpt() []*SmNode {
	if !p.op(smOpLsqb) {
		return nil
	}
	p.pos++
	var out []*SmNode
	for {
		s := p.pos
		var n *SmNode
		switch {
		case p.op(smOpStar):
			p.pos++
			nm := p.expectName()
			if p.op(smOpColon) {
				p.fail("cannot use bound with TypeVarTuple")
			}
			n = p.node("TypeVarTuple", 1)
			n.F = append(n.F, smpyV("name", nm))
		case p.op(smOpDoubleStar):
			p.pos++
			nm := p.expectName()
			if p.op(smOpColon) {
				p.fail("cannot use bound with ParamSpec")
			}
			n = p.node("ParamSpec", 1)
			n.F = append(n.F, smpyV("name", nm))
		default:
			nm := p.expectName()
			var bound *SmNode
			if p.op(smOpColon) {
				p.pos++
				bound = p.expression()
			}
			n = p.node("TypeVar", 2)
			n.F = append(n.F, smpyV("name", nm), smpyF("bound", bound))
		}
		out = append(out, p.span(n, s))
		if !p.op(smOpComma) {
			break
		}
		p.pos++
		if p.op(smOpRsqb) {
			break
		}
	}
	p.expectOp(smOpRsqb)
	return out
}

func (p *smpyParser) decorated() *SmNode {
	var decs []*SmNode
	for p.op(smOpAt) {
		p.pos++
		decs = append(decs, p.namedExpression())
		if p.t().typ != smTokNewline {
			p.fail("invalid syntax")
		}
		p.pos++
	}
	switch {
	case p.kw(smKwDef), p.kw(smKwAsync) && p.kwAt(p.pos+1, smKwDef):
		return p.funcDef(decs)
	case p.kw(smKwClass):
		return p.classDef(decs)
	}
	p.fail("invalid syntax")
	return nil
}

func (p *smpyParser) funcDef(decs []*SmNode) *SmNode {
	p.lv(3)
	defer func() { p.level -= 3 }()
	s := p.pos
	kind := "FunctionDef"
	if p.kw(smKwAsync) {
		kind = "AsyncFunctionDef"
		p.pos++
	}
	p.pos++ // def
	name := p.expectName()
	tps := p.typeParamsOpt()
	p.expectOp(smOpLpar)
	args := p.params(false)
	p.expectOp(smOpRpar)
	var returns *SmNode
	if p.op(smOpRarrow) {
		p.pos++
		returns = p.expression()
	}
	p.expectOp(smOpColon)
	body := p.block()
	n := p.node(kind, 7)
	n.F = append(n.F, smpyV("name", name), smpyF("args", args), smpyL("body", body), smpyL("decorator_list", decs),
		smpyF("returns", returns), smpyV("type_comment", nil), smpyL("type_params", tps))
	return p.span(n, s)
}

func (p *smpyParser) classDef(decs []*SmNode) *SmNode {
	p.lv(3)
	defer func() { p.level -= 3 }()
	s := p.pos
	p.pos++ // class
	name := p.expectName()
	tps := p.typeParamsOpt()
	var bases, kws []*SmNode
	if p.op(smOpLpar) {
		p.pos++
		if !p.op(smOpRpar) {
			bases, kws, _ = p.callArgs(false, 0)
		} else {
			p.pos++
		}
	}
	p.expectOp(smOpColon)
	body := p.block()
	n := p.node("ClassDef", 6)
	n.F = append(n.F, smpyV("name", name), smpyL("bases", bases), smpyL("keywords", kws), smpyL("body", body),
		smpyL("decorator_list", decs), smpyL("type_params", tps))
	return p.span(n, s)
}

func (p *smpyParser) elseBlock() []*SmNode {
	if !p.kw(smKwElse) {
		return nil
	}
	p.pos++
	p.expectOp(smOpColon)
	return p.block()
}

func (p *smpyParser) ifStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	s := p.pos
	p.pos++ // if / elif
	test := p.namedExpression()
	p.expectOp(smOpColon)
	body := p.block()
	var orelse []*SmNode
	if p.kw(smKwElif) {
		orelse = []*SmNode{p.ifStmt()}
	} else {
		orelse = p.elseBlock()
	}
	n := p.node("If", 3)
	n.F = append(n.F, smpyF("test", test), smpyL("body", body), smpyL("orelse", orelse))
	return p.span(n, s)
}

func (p *smpyParser) whileStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	s := p.pos
	p.pos++
	test := p.namedExpression()
	p.expectOp(smOpColon)
	body := p.block()
	orelse := p.elseBlock()
	n := p.node("While", 3)
	n.F = append(n.F, smpyF("test", test), smpyL("body", body), smpyL("orelse", orelse))
	return p.span(n, s)
}

func (p *smpyParser) forStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	s := p.pos
	kind := "For"
	if p.kw(smKwAsync) {
		kind = "AsyncFor"
		p.pos++
	}
	p.pos++ // for
	target := p.starTargets()
	p.expectKw(smKwIn)
	iter := p.starExpressions()
	p.expectOp(smOpColon)
	body := p.block()
	orelse := p.elseBlock()
	n := p.node(kind, 5)
	n.F = append(n.F, smpyF("target", target), smpyF("iter", iter), smpyL("body", body), smpyL("orelse", orelse),
		smpyV("type_comment", nil))
	return p.span(n, s)
}

func (p *smpyParser) withItem() *SmNode {
	e := p.expression()
	var t *SmNode
	if p.kw(smKwAs) {
		p.pos++
		t = p.starTarget()
		if !(p.op(smOpComma) || p.op(smOpRpar) || p.op(smOpColon)) {
			p.fail("invalid syntax")
		}
	}
	n := p.node("withitem", 2)
	n.F = append(n.F, smpyF("context_expr", e), smpyF("optional_vars", t))
	return n
}

func (p *smpyParser) withStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	s := p.pos
	kind := "With"
	if p.kw(smKwAsync) {
		kind = "AsyncWith"
		p.pos++
	}
	p.pos++ // with
	var items []*SmNode
	if p.op(smOpLpar) {
		var got []*SmNode
		if p.tryParse(func() bool {
			p.pos++
			got = append(got, p.withItem())
			for p.op(smOpComma) {
				p.pos++
				if p.op(smOpRpar) {
					break
				}
				got = append(got, p.withItem())
			}
			if !p.op(smOpRpar) || !p.opAt(p.pos+1, smOpColon) {
				return false
			}
			p.pos++
			return true
		}) {
			items = got
		}
	}
	if items == nil {
		for {
			items = append(items, p.withItem())
			if !p.op(smOpComma) {
				break
			}
			p.pos++
		}
	}
	p.expectOp(smOpColon)
	body := p.block()
	n := p.node(kind, 3)
	n.F = append(n.F, smpyL("items", items), smpyL("body", body), smpyV("type_comment", nil))
	return p.span(n, s)
}

func (p *smpyParser) tryStmt() *SmNode {
	p.lv(2)
	defer func() { p.level -= 2 }()
	s := p.pos
	p.pos++
	p.expectOp(smOpColon)
	body := p.block()
	var handlers, orelse, finalbody []*SmNode
	star := -1 // -1 unknown, 0 except, 1 except*
	for p.kw(smKwExcept) {
		hs := p.pos
		p.pos++
		isStar := 0
		if p.op(smOpStar) {
			isStar = 1
			p.pos++
		}
		if star == -1 {
			star = isStar
		} else if star != isStar {
			p.fail("cannot have both 'except' and 'except*' on the same 'try'")
		}
		var typ *SmNode
		var name any
		if isStar == 1 || !p.op(smOpColon) {
			ts := p.pos
			typ = p.expression()
			if p.op(smOpComma) {
				// PEP 758 (3.14): `except A, B:` without parentheses (no `as`)
				elts := []*SmNode{typ}
				for p.op(smOpComma) {
					p.pos++
					elts = append(elts, p.expression())
				}
				if p.kw(smKwAs) {
					p.fail("multiple exception types must be parenthesized when using 'as'")
				}
				tup := p.node("Tuple", 1)
				tup.F = append(tup.F, smpyL("elts", elts))
				typ = p.span(tup, ts)
			}
			if p.kw(smKwAs) {
				p.pos++
				name = p.expectName()
			}
		}
		p.expectOp(smOpColon)
		hb := p.block()
		h := p.node("ExceptHandler", 3)
		h.F = append(h.F, smpyF("type", typ), smpyV("name", name), smpyL("body", hb))
		handlers = append(handlers, p.span(h, hs))
	}
	if len(handlers) > 0 {
		orelse = p.elseBlock()
	}
	if p.kw(smKwFinally) {
		p.pos++
		p.expectOp(smOpColon)
		finalbody = p.block()
	} else if len(handlers) == 0 {
		p.fail("expected 'except' or 'finally' block")
	}
	kind := "Try"
	if star == 1 {
		kind = "TryStar"
	}
	n := p.node(kind, 4)
	n.F = append(n.F, smpyL("body", body), smpyL("handlers", handlers), smpyL("orelse", orelse), smpyL("finalbody", finalbody))
	return p.span(n, s)
}
