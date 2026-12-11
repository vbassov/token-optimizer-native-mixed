package codesum

// sm_pyparse_expr.go: expressions, assignment targets, call arguments,
// comprehensions, lambda and def parameters (see sm_pyparse.go).

func (p *smpyParser) unlv(k int) { p.level -= k }

// startsExpr: the current token can begin an `expression`.
func (p *smpyParser) startsExpr() bool {
	t := &p.toks[p.pos]
	switch t.typ {
	case smTokName:
		switch t.op {
		case 0, smKwNone, smKwTrue, smKwFalse, smKwNot, smKwLambda, smKwAwait:
			return true
		}
		return false
	case smTokNumber, smTokString, smTokFStart:
		return true
	case smTokOp:
		switch t.op {
		case smOpLpar, smOpLsqb, smOpLbrace, smOpMinus, smOpPlus, smOpTilde, smOpEllipsis:
			return true
		}
	}
	return false
}

func (p *smpyParser) startsStarExpr() bool { return p.op(smOpStar) || p.startsExpr() }

// startsAtom: the current token can begin an `atom`.
func (p *smpyParser) startsAtom() bool {
	t := &p.toks[p.pos]
	switch t.typ {
	case smTokName:
		switch t.op {
		case 0, smKwNone, smKwTrue, smKwFalse:
			return true
		}
		return false
	case smTokNumber, smTokString, smTokFStart:
		return true
	case smTokOp:
		switch t.op {
		case smOpLpar, smOpLsqb, smOpLbrace, smOpEllipsis:
			return true
		}
	}
	return false
}

// startsTarget: the current token can begin a `star_target`.
func (p *smpyParser) startsTarget() bool { return p.op(smOpStar) || p.startsAtom() }

func (p *smpyParser) isForClause() bool {
	return p.kw(smKwFor) || (p.kw(smKwAsync) && p.kwAt(p.pos+1, smKwFor))
}

func (p *smpyParser) tuple(elts []*SmNode, s int) *SmNode {
	n := p.node("Tuple", 1)
	n.F = append(n.F, smpyL("elts", elts))
	return p.span(n, s)
}

func (p *smpyParser) starred(v *SmNode, s int) *SmNode {
	n := p.node("Starred", 1)
	n.F = append(n.F, smpyF("value", v))
	return p.span(n, s)
}

// star_expressions
func (p *smpyParser) starExpressions() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	e := p.starExpression()
	if !p.op(smOpComma) {
		return e
	}
	elts := []*SmNode{e}
	for p.op(smOpComma) {
		p.pos++
		if !p.startsStarExpr() {
			break
		}
		elts = append(elts, p.starExpression())
	}
	return p.tuple(elts, s)
}

// star_expression: '*' bitwise_or | expression
func (p *smpyParser) starExpression() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.op(smOpStar) {
		s := p.pos
		p.pos++
		return p.starred(p.bitwiseOr(), s)
	}
	return p.expression()
}

// star_named_expression: '*' bitwise_or | named_expression
func (p *smpyParser) starNamedExpression() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.op(smOpStar) {
		s := p.pos
		p.pos++
		return p.starred(p.bitwiseOr(), s)
	}
	return p.namedExpression()
}

// named_expression: NAME ':=' expression | expression !':='
func (p *smpyParser) namedExpression() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.name() && p.opAt(p.pos+1, smOpColonEqual) {
		s := p.pos
		target := p.nameNode(p.pos)
		p.pos += 2
		value := p.expression()
		n := p.node("NamedExpr", 2)
		n.F = append(n.F, smpyF("target", target), smpyF("value", value))
		return p.span(n, s)
	}
	e := p.expression()
	if p.op(smOpColonEqual) {
		p.fail("cannot use assignment expressions with this expression")
	}
	return e
}

func (p *smpyParser) expression() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.kw(smKwLambda) {
		return p.lambdef()
	}
	s := p.pos
	body := p.disjunction()
	if !p.kw(smKwIf) {
		return body
	}
	p.pos++
	test := p.disjunction()
	p.expectKw(smKwElse)
	orelse := p.expression()
	n := p.node("IfExp", 3)
	n.F = append(n.F, smpyF("test", test), smpyF("body", body), smpyF("orelse", orelse))
	return p.span(n, s)
}

func (p *smpyParser) boolOp(op string, vals []*SmNode, s int) *SmNode {
	n := p.node("BoolOp", 2)
	n.F = append(n.F, smpyF("op", p.opNode(op)), smpyL("values", vals))
	return p.span(n, s)
}

func (p *smpyParser) disjunction() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	a := p.conjunction()
	if !p.kw(smKwOr) {
		return a
	}
	vals := []*SmNode{a}
	for p.kw(smKwOr) {
		p.pos++
		vals = append(vals, p.conjunction())
	}
	return p.boolOp("Or", vals, s)
}

func (p *smpyParser) conjunction() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	a := p.inversion()
	if !p.kw(smKwAnd) {
		return a
	}
	vals := []*SmNode{a}
	for p.kw(smKwAnd) {
		p.pos++
		vals = append(vals, p.inversion())
	}
	return p.boolOp("And", vals, s)
}

func (p *smpyParser) unary(op string, v *SmNode, s int) *SmNode {
	n := p.node("UnaryOp", 2)
	n.F = append(n.F, smpyF("op", p.opNode(op)), smpyF("operand", v))
	return p.span(n, s)
}

func (p *smpyParser) inversion() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.kw(smKwNot) {
		s := p.pos
		p.pos++
		return p.unary("Not", p.inversion(), s)
	}
	return p.comparison()
}

func (p *smpyParser) comparison() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	a := p.bitwiseOr()
	var ops, comps []*SmNode
	for {
		t := p.t()
		var op string
		if t.typ == smTokOp {
			switch t.op {
			case smOpEqEqual:
				op = "Eq"
			case smOpNotEqual:
				if p.barry {
					p.fail("with Barry as BDFL, use '<>' instead of '!='")
				}
				op = "NotEq"
			case smOpLtGt:
				if !p.barry {
					p.fail("invalid syntax")
				}
				op = "NotEq"
			case smOpLessEqual:
				op = "LtE"
			case smOpLess:
				op = "Lt"
			case smOpGreaterEqual:
				op = "GtE"
			case smOpGreater:
				op = "Gt"
			}
			if op != "" {
				p.pos++
			}
		} else if t.typ == smTokName {
			switch t.op {
			case smKwIn:
				op = "In"
				p.pos++
			case smKwNot:
				if p.kwAt(p.pos+1, smKwIn) {
					op = "NotIn"
					p.pos += 2
				}
			case smKwIs:
				if p.kwAt(p.pos+1, smKwNot) {
					op = "IsNot"
					p.pos += 2
				} else {
					op = "Is"
					p.pos++
				}
			}
		}
		if op == "" {
			break
		}
		ops = append(ops, p.opNode(op))
		comps = append(comps, p.bitwiseOr())
	}
	if ops == nil {
		return a
	}
	n := p.node("Compare", 3)
	n.F = append(n.F, smpyF("left", a), smpyL("ops", ops), smpyL("comparators", comps))
	return p.span(n, s)
}

func (p *smpyParser) binop(a *SmNode, op string, b *SmNode, s int) *SmNode {
	n := p.node("BinOp", 3)
	n.F = append(n.F, smpyF("left", a), smpyF("op", p.opNode(op)), smpyF("right", b))
	return p.span(n, s)
}

func (p *smpyParser) bitwiseOr() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.bitwiseXor()
	for p.op(smOpVbar) {
		p.pos++
		a = p.binop(a, "BitOr", p.bitwiseXor(), s)
	}
	return a
}

func (p *smpyParser) bitwiseXor() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.bitwiseAnd()
	for p.op(smOpCircumflex) {
		p.pos++
		a = p.binop(a, "BitXor", p.bitwiseAnd(), s)
	}
	return a
}

func (p *smpyParser) bitwiseAnd() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.shiftExpr()
	for p.op(smOpAmper) {
		p.pos++
		a = p.binop(a, "BitAnd", p.shiftExpr(), s)
	}
	return a
}

func (p *smpyParser) shiftExpr() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.sum()
	for {
		var op string
		if p.op(smOpLeftShift) {
			op = "LShift"
		} else if p.op(smOpRightShift) {
			op = "RShift"
		} else {
			return a
		}
		p.pos++
		a = p.binop(a, op, p.sum(), s)
	}
}

func (p *smpyParser) sum() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.term()
	for {
		var op string
		if p.op(smOpPlus) {
			op = "Add"
		} else if p.op(smOpMinus) {
			op = "Sub"
		} else {
			return a
		}
		p.pos++
		a = p.binop(a, op, p.term(), s)
	}
}

func (p *smpyParser) term() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	a := p.factor()
	for {
		t := p.t()
		if t.typ != smTokOp {
			return a
		}
		var op string
		switch t.op {
		case smOpStar:
			op = "Mult"
		case smOpSlash:
			op = "Div"
		case smOpDoubleSlash:
			op = "FloorDiv"
		case smOpPercent:
			op = "Mod"
		case smOpAt:
			op = "MatMult"
		default:
			return a
		}
		p.pos++
		a = p.binop(a, op, p.factor(), s)
	}
}

func (p *smpyParser) factor() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	t := p.t()
	if t.typ == smTokOp {
		var op string
		switch t.op {
		case smOpPlus:
			op = "UAdd"
		case smOpMinus:
			op = "USub"
		case smOpTilde:
			op = "Invert"
		}
		if op != "" {
			s := p.pos
			p.pos++
			return p.unary(op, p.factor(), s)
		}
	}
	return p.power()
}

func (p *smpyParser) power() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	a := p.awaitPrimary()
	if p.op(smOpDoubleStar) {
		p.pos++
		return p.binop(a, "Pow", p.factor(), s)
	}
	return a
}

func (p *smpyParser) awaitPrimary() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.kw(smKwAwait) {
		s := p.pos
		p.pos++
		v := p.primary()
		n := p.node("Await", 1)
		n.F = append(n.F, smpyF("value", v))
		return p.span(n, s)
	}
	return p.primary()
}

// primary: atom followed by attribute / call / subscript trailers.
func (p *smpyParser) primary() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	e := p.atom()
	for {
		t := p.t()
		if t.typ != smTokOp {
			return e
		}
		switch t.op {
		case smOpDot:
			p.pos++
			attr := p.expectName()
			n := p.node("Attribute", 2)
			n.F = append(n.F, smpyF("value", e), smpyV("attr", attr))
			e = p.span(n, s)
		case smOpLpar:
			open := p.pos
			p.pos++
			var args, kws []*SmNode
			if p.op(smOpRpar) {
				p.pos++
			} else {
				var gen *SmNode
				args, kws, gen = p.callArgs(true, open)
				if gen != nil {
					args = []*SmNode{gen}
				}
			}
			n := p.node("Call", 3)
			n.F = append(n.F, smpyF("func", e), smpyL("args", args), smpyL("keywords", kws))
			e = p.span(n, s)
		case smOpLsqb:
			p.pos++
			sl := p.slices()
			p.expectOp(smOpRsqb)
			n := p.node("Subscript", 2)
			n.F = append(n.F, smpyF("value", e), smpyF("slice", sl))
			e = p.span(n, s)
		default:
			return e
		}
	}
}

// callArgs parses `arguments ')'` after the '(' (consumed). With genexp, a
// lone generator argument `f(x for x in y)` is returned as gen (its
// parentheses are the call's, starting at token open).
func (p *smpyParser) callArgs(genexp bool, open int) (args, kws []*SmNode, gen *SmNode) {
	p.lv(2)
	defer p.unlv(2)
	state := 0 // 0 positional, 1 keywords, 2 after '**'
	first := true
	for {
		is := p.pos
		switch {
		case p.op(smOpStar):
			if state == 2 {
				p.fail("iterable argument unpacking follows keyword argument unpacking")
			}
			p.pos++
			args = append(args, p.starred(p.expression(), is))
		case p.op(smOpDoubleStar):
			p.pos++
			v := p.expression()
			k := p.node("keyword", 2)
			k.F = append(k.F, smpyV("arg", nil), smpyF("value", v))
			kws = append(kws, p.span(k, is))
			state = 2
		case p.name() && p.opAt(p.pos+1, smOpEqual):
			arg := p.ident(p.pos)
			p.pos += 2
			v := p.expression()
			k := p.node("keyword", 2)
			k.F = append(k.F, smpyV("arg", arg), smpyF("value", v))
			kws = append(kws, p.span(k, is))
			if state == 0 {
				state = 1
			}
		default:
			if state != 0 {
				if state == 2 {
					p.fail("positional argument follows keyword argument unpacking")
				}
				p.fail("positional argument follows keyword argument")
			}
			e := p.namedExpression()
			if first && genexp && p.isForClause() {
				gens := p.forIfClauses()
				p.expectOp(smOpRpar)
				g := p.node("GeneratorExp", 2)
				g.F = append(g.F, smpyF("elt", e), smpyL("generators", gens))
				return nil, nil, p.span(g, open)
			}
			if p.op(smOpEqual) {
				p.fail("expression cannot contain assignment, perhaps you meant \"==\"?")
			}
			args = append(args, e)
		}
		first = false
		if !p.op(smOpComma) {
			break
		}
		p.pos++
		if p.op(smOpRpar) {
			break
		}
	}
	p.expectOp(smOpRpar)
	return args, kws, nil
}

// slices: slice !',' | ','.(slice | starred_expression)+ [',']
func (p *smpyParser) slices() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	first, isStar := p.sliceItem()
	if !p.op(smOpComma) {
		if isStar {
			return p.tuple([]*SmNode{first}, s)
		}
		return first
	}
	elts := []*SmNode{first}
	for p.op(smOpComma) {
		p.pos++
		if p.op(smOpRsqb) {
			break
		}
		e, _ := p.sliceItem()
		elts = append(elts, e)
	}
	return p.tuple(elts, s)
}

func (p *smpyParser) sliceItem() (*SmNode, bool) {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	if p.op(smOpStar) {
		p.pos++
		return p.starred(p.expression(), s), true
	}
	if p.name() && p.opAt(p.pos+1, smOpColonEqual) {
		return p.namedExpression(), false
	}
	var lower, upper, step *SmNode
	if !p.op(smOpColon) {
		lower = p.expression()
		if !p.op(smOpColon) {
			if p.op(smOpColonEqual) {
				p.fail("invalid syntax")
			}
			return lower, false
		}
	}
	p.pos++ // ':'
	if p.startsExpr() {
		upper = p.expression()
	}
	if p.op(smOpColon) {
		p.pos++
		if p.startsExpr() {
			step = p.expression()
		}
	}
	n := p.node("Slice", 3)
	n.F = append(n.F, smpyF("lower", lower), smpyF("upper", upper), smpyF("step", step))
	return p.span(n, s), false
}

func (p *smpyParser) constNode(c smConst, i int) *SmNode {
	n := p.node("Constant", 2)
	n.F = append(n.F, smpyV("value", c), smpyV("kind", nil))
	return p.tokPos(n, i)
}

func (p *smpyParser) atom() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	t := p.t()
	switch t.typ {
	case smTokName:
		var c smConst
		switch t.op {
		case 0:
			n := p.nameNode(p.pos)
			p.pos++
			return n
		case smKwTrue:
			c = smConst{T: "bool", V: true}
		case smKwFalse:
			c = smConst{T: "bool", V: false}
		case smKwNone:
			c = smConst{T: "None"}
		default:
			p.fail("invalid syntax")
		}
		n := p.constNode(c, p.pos)
		p.pos++
		return n
	case smTokNumber:
		n := p.constNode(p.numberValue(p.pos), p.pos)
		p.pos++
		return n
	case smTokString, smTokFStart:
		return p.strings()
	case smTokOp:
		switch t.op {
		case smOpLpar:
			return p.parenAtom()
		case smOpLsqb:
			return p.listAtom()
		case smOpLbrace:
			return p.braceAtom()
		case smOpEllipsis:
			n := p.constNode(smConst{T: "Ellipsis"}, p.pos)
			p.pos++
			return n
		}
	}
	p.fail("invalid syntax")
	return nil
}

func (p *smpyParser) comp(kind string, elt *SmNode, s int) *SmNode {
	gens := p.forIfClauses()
	n := p.node(kind, 2)
	n.F = append(n.F, smpyF("elt", elt), smpyL("generators", gens))
	return n
}

// parenAtom: tuple | group | genexp
func (p *smpyParser) parenAtom() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	p.pos++
	if p.op(smOpRpar) {
		p.pos++
		return p.tuple(nil, s)
	}
	if p.kw(smKwYield) {
		y := p.yieldExpr()
		p.expectOp(smOpRpar)
		return y
	}
	first := p.starNamedExpression()
	if first.Kind != "Starred" && p.isForClause() {
		n := p.comp("GeneratorExp", first, s)
		p.expectOp(smOpRpar)
		return p.span(n, s)
	}
	if p.op(smOpComma) {
		elts := []*SmNode{first}
		for p.op(smOpComma) {
			p.pos++
			if p.op(smOpRpar) {
				break
			}
			elts = append(elts, p.starNamedExpression())
		}
		p.expectOp(smOpRpar)
		return p.tuple(elts, s)
	}
	if first.Kind == "Starred" {
		p.fail("cannot use starred expression here")
	}
	p.expectOp(smOpRpar)
	return first
}

func (p *smpyParser) listAtom() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	p.pos++
	var elts []*SmNode
	if !p.op(smOpRsqb) {
		first := p.starNamedExpression()
		if first.Kind != "Starred" && p.isForClause() {
			n := p.comp("ListComp", first, s)
			p.expectOp(smOpRsqb)
			return p.span(n, s)
		}
		elts = append(elts, first)
		for p.op(smOpComma) {
			p.pos++
			if p.op(smOpRsqb) {
				break
			}
			elts = append(elts, p.starNamedExpression())
		}
	}
	p.expectOp(smOpRsqb)
	n := p.node("List", 1)
	n.F = append(n.F, smpyL("elts", elts))
	return p.span(n, s)
}

// braceAtom: dict | set | dictcomp | setcomp
func (p *smpyParser) braceAtom() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	p.pos++
	if p.op(smOpRbrace) {
		p.pos++
		n := p.node("Dict", 2)
		n.F = append(n.F, smpyL("keys", nil), smpyL("values", nil))
		return p.span(n, s)
	}
	var keys, vals []*SmNode
	if p.op(smOpDoubleStar) {
		p.pos++
		keys = append(keys, nil)
		vals = append(vals, p.bitwiseOr())
	} else {
		first := p.starNamedExpression()
		if p.op(smOpColon) {
			if first.Kind == "Starred" || first.Kind == "NamedExpr" && p.toks[s+1].typ == smTokName && p.opAt(s+2, smOpColonEqual) {
				p.fail("invalid syntax")
			}
			p.pos++
			v := p.expression()
			if p.isForClause() {
				gens := p.forIfClauses()
				p.expectOp(smOpRbrace)
				n := p.node("DictComp", 3)
				n.F = append(n.F, smpyF("key", first), smpyF("value", v), smpyL("generators", gens))
				return p.span(n, s)
			}
			keys = append(keys, first)
			vals = append(vals, v)
		} else {
			// set / setcomp
			if first.Kind != "Starred" && p.isForClause() {
				n := p.comp("SetComp", first, s)
				p.expectOp(smOpRbrace)
				return p.span(n, s)
			}
			elts := []*SmNode{first}
			for p.op(smOpComma) {
				p.pos++
				if p.op(smOpRbrace) {
					break
				}
				elts = append(elts, p.starNamedExpression())
			}
			p.expectOp(smOpRbrace)
			n := p.node("Set", 1)
			n.F = append(n.F, smpyL("elts", elts))
			return p.span(n, s)
		}
	}
	for p.op(smOpComma) {
		p.pos++
		if p.op(smOpRbrace) {
			break
		}
		if p.op(smOpDoubleStar) {
			p.pos++
			keys = append(keys, nil)
			vals = append(vals, p.bitwiseOr())
			continue
		}
		k := p.expression()
		p.expectOp(smOpColon)
		keys = append(keys, k)
		vals = append(vals, p.expression())
	}
	p.expectOp(smOpRbrace)
	n := p.node("Dict", 2)
	n.F = append(n.F, smpyL("keys", keys), smpyL("values", vals))
	return p.span(n, s)
}

// for_if_clauses
func (p *smpyParser) forIfClauses() []*SmNode {
	p.lv(2)
	defer p.unlv(2)
	var gens []*SmNode
	for p.isForClause() {
		isAsync := int64(0)
		if p.kw(smKwAsync) {
			isAsync = 1
			p.pos++
		}
		p.pos++ // for
		target := p.starTargets()
		p.expectKw(smKwIn)
		iter := p.disjunction()
		var ifs []*SmNode
		for p.kw(smKwIf) {
			p.pos++
			ifs = append(ifs, p.disjunction())
		}
		g := p.node("comprehension", 4)
		g.F = append(g.F, smpyF("target", target), smpyF("iter", iter), smpyL("ifs", ifs), smpyV("is_async", isAsync))
		gens = append(gens, g)
	}
	if gens == nil {
		p.fail("invalid syntax")
	}
	return gens
}

func (p *smpyParser) yieldExpr() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	p.pos++ // yield
	if p.kw(smKwFrom) {
		p.pos++
		v := p.expression()
		n := p.node("YieldFrom", 1)
		n.F = append(n.F, smpyF("value", v))
		return p.span(n, s)
	}
	var v *SmNode
	if p.startsStarExpr() {
		v = p.starExpressions()
	}
	n := p.node("Yield", 1)
	n.F = append(n.F, smpyF("value", v))
	return p.span(n, s)
}

func (p *smpyParser) lambdef() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	p.pos++ // lambda
	args := p.params(true)
	p.expectOp(smOpColon)
	body := p.expression()
	n := p.node("Lambda", 2)
	n.F = append(n.F, smpyF("args", args), smpyF("body", body))
	return p.span(n, s)
}

func (p *smpyParser) param(lambda, starAnn bool) *SmNode {
	s := p.pos
	name := p.expectName()
	var ann *SmNode
	if !lambda && p.op(smOpColon) {
		p.pos++
		if starAnn {
			ann = p.starExpression()
		} else {
			ann = p.expression()
		}
	}
	n := p.node("arg", 3)
	n.F = append(n.F, smpyV("arg", name), smpyF("annotation", ann), smpyV("type_comment", nil))
	return p.span(n, s)
}

// params parses def parameters (up to ')') or lambda parameters (up to ':').
func (p *smpyParser) params(lambda bool) *SmNode {
	p.lv(2)
	defer p.unlv(2)
	term := smOpRpar
	if lambda {
		term = smOpColon
	}
	var posonly, args, kwonly, defaults, kwdefaults []*SmNode
	var vararg, kwarg *SmNode
	seenSlash, seenStar, bareStar, seenDefault := false, false, false, false
	for !p.op(term) {
		if kwarg != nil {
			p.fail("arguments cannot follow var-keyword argument")
		}
		switch {
		case p.op(smOpSlash):
			if seenSlash || seenStar || len(args) == 0 {
				p.fail("invalid syntax")
			}
			posonly, args = args, nil
			seenSlash = true
			p.pos++
		case p.op(smOpStar):
			if seenStar {
				p.fail("* argument may appear only once")
			}
			seenStar = true
			p.pos++
			if p.op(smOpComma) {
				bareStar = true
			} else {
				vararg = p.param(lambda, true)
			}
		case p.op(smOpDoubleStar):
			p.pos++
			kwarg = p.param(lambda, false)
		default:
			a := p.param(lambda, false)
			var def *SmNode
			if p.op(smOpEqual) {
				p.pos++
				def = p.expression()
			}
			if !seenStar {
				if def != nil {
					defaults = append(defaults, def)
					seenDefault = true
				} else if seenDefault {
					p.fail("non-default argument follows default argument")
				}
				args = append(args, a)
			} else {
				kwonly = append(kwonly, a)
				kwdefaults = append(kwdefaults, def)
			}
		}
		if p.op(smOpComma) {
			p.pos++
			continue
		}
		if !p.op(term) {
			p.fail("invalid syntax")
		}
	}
	if bareStar && len(kwonly) == 0 {
		p.fail("named arguments must follow bare *")
	}
	n := p.node("arguments", 7)
	n.F = append(n.F, smpyL("posonlyargs", posonly), smpyL("args", args), smpyF("vararg", vararg),
		smpyL("kwonlyargs", kwonly), smpyL("kw_defaults", kwdefaults), smpyF("kwarg", kwarg), smpyL("defaults", defaults))
	return n
}

// ---- assignment targets ---------------------------------------------------

// smpyValidTarget: the expression is a valid star_target (top: star_targets).
func smpyValidTarget(n *SmNode, allowStar bool) bool {
	switch n.Kind {
	case "Name", "Attribute", "Subscript":
		return true
	case "Starred":
		if !allowStar {
			return false
		}
		v := n.Node("value")
		return v.Kind != "Starred" && smpyValidTarget(v, false)
	case "Tuple", "List":
		for _, e := range n.List("elts") {
			if !smpyValidTarget(e, true) {
				return false
			}
		}
		return true
	}
	return false
}

// smpyValidDelTarget: the expression is a valid del_target.
func smpyValidDelTarget(n *SmNode) bool {
	switch n.Kind {
	case "Name", "Attribute", "Subscript":
		return true
	case "Tuple", "List":
		for _, e := range n.List("elts") {
			if !smpyValidDelTarget(e) {
				return false
			}
		}
		return true
	}
	return false
}

// primaryTarget parses the t_primary / star_atom part of a target.
func (p *smpyParser) primaryTarget() *SmNode {
	if !p.startsAtom() {
		p.fail("invalid syntax")
	}
	return p.primary()
}

// star_target
func (p *smpyParser) starTarget() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	if p.op(smOpStar) {
		s := p.pos
		p.pos++
		if p.op(smOpStar) {
			p.fail("invalid syntax")
		}
		v := p.primaryTarget()
		if !smpyValidTarget(v, false) {
			p.fail("cannot assign to expression")
		}
		return p.starred(v, s)
	}
	v := p.primaryTarget()
	if !smpyValidTarget(v, false) {
		p.fail("cannot assign to expression")
	}
	return v
}

// star_targets
func (p *smpyParser) starTargets() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	first := p.starTarget()
	if !p.op(smOpComma) {
		return first
	}
	elts := []*SmNode{first}
	for p.op(smOpComma) {
		p.pos++
		if !p.startsTarget() {
			break
		}
		elts = append(elts, p.starTarget())
	}
	return p.tuple(elts, s)
}
