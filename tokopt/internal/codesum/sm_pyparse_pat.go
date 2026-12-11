package codesum

// sm_pyparse_pat.go: the match statement (PEP 634) and its patterns.

// matchStmt parses `match subject: NEWLINE INDENT case_block+ DEDENT`, or
// returns nil (position unchanged) when the statement is not a match
// statement ("match" is a soft keyword).
func (p *smpyParser) matchStmt() *SmNode {
	s := p.pos
	var subject *SmNode
	if !p.tryParse(func() bool {
		p.pos++ // match
		subject = p.subjectExpr()
		if !p.op(smOpColon) || p.tokAt(p.pos+1).typ != smTokNewline {
			return false
		}
		p.pos += 2
		return true
	}) {
		return nil
	}
	p.lv(2)
	defer p.unlv(2)
	if p.t().typ != smTokIndent {
		p.fail("expected an indented block")
	}
	p.pos++
	var cases []*SmNode
	for p.soft("case") {
		cases = append(cases, p.caseBlock())
	}
	if len(cases) == 0 || p.t().typ != smTokDedent {
		p.fail("invalid syntax")
	}
	p.pos++
	n := p.node("Match", 2)
	n.F = append(n.F, smpyF("subject", subject), smpyL("cases", cases))
	return p.span(n, s)
}

// subject_expr: star_named_expression ',' star_named_expressions? | named_expression
func (p *smpyParser) subjectExpr() *SmNode {
	s := p.pos
	first := p.starNamedExpression()
	if !p.op(smOpComma) {
		if first.Kind == "Starred" {
			p.fail("invalid syntax")
		}
		return first
	}
	elts := []*SmNode{first}
	for p.op(smOpComma) {
		p.pos++
		if !p.startsStarExpr() {
			break
		}
		elts = append(elts, p.starNamedExpression())
	}
	return p.tuple(elts, s)
}

func (p *smpyParser) caseBlock() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	p.pos++ // case
	pat := p.patterns()
	var guard *SmNode
	if p.kw(smKwIf) {
		p.pos++
		guard = p.namedExpression()
	}
	p.expectOp(smOpColon)
	body := p.block()
	n := p.node("match_case", 3)
	n.F = append(n.F, smpyF("pattern", pat), smpyF("guard", guard), smpyL("body", body))
	return n
}

func (p *smpyParser) startsPattern() bool {
	t := p.t()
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
		case smOpStar, smOpMinus, smOpLpar, smOpLsqb, smOpLbrace:
			return true
		}
	}
	return false
}

// patterns: open_sequence_pattern | pattern
func (p *smpyParser) patterns() *SmNode {
	s := p.pos
	first := p.maybeStarPattern()
	if p.op(smOpComma) {
		pats := []*SmNode{first}
		for p.op(smOpComma) {
			p.pos++
			if !p.startsPattern() {
				break
			}
			pats = append(pats, p.maybeStarPattern())
		}
		n := p.node("MatchSequence", 1)
		n.F = append(n.F, smpyL("patterns", pats))
		return p.span(n, s)
	}
	if first.Kind == "MatchStar" {
		p.fail("invalid syntax")
	}
	return first
}

func (p *smpyParser) maybeStarPattern() *SmNode {
	if p.op(smOpStar) {
		s := p.pos
		p.pos++
		var name any
		if p.soft("_") {
			p.pos++
		} else {
			name = p.captureTargetName()
		}
		n := p.node("MatchStar", 1)
		n.F = append(n.F, smpyV("name", name))
		return p.span(n, s)
	}
	return p.pattern()
}

// captureTargetName: pattern_capture_target: !"_" NAME !('.' | '(' | '=')
func (p *smpyParser) captureTargetName() string {
	if !p.name() || p.soft("_") || p.opAt(p.pos+1, smOpDot) || p.opAt(p.pos+1, smOpLpar) || p.opAt(p.pos+1, smOpEqual) {
		p.fail("invalid syntax")
	}
	s := p.ident(p.pos)
	p.pos++
	return s
}

// pattern: as_pattern | or_pattern
func (p *smpyParser) pattern() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	or := p.orPattern()
	if p.kw(smKwAs) {
		p.pos++
		name := p.captureTargetName()
		n := p.node("MatchAs", 2)
		n.F = append(n.F, smpyF("pattern", or), smpyV("name", name))
		return p.span(n, s)
	}
	return or
}

func (p *smpyParser) orPattern() *SmNode {
	s := p.pos
	first := p.closedPattern()
	if !p.op(smOpVbar) {
		return first
	}
	pats := []*SmNode{first}
	for p.op(smOpVbar) {
		p.pos++
		pats = append(pats, p.closedPattern())
	}
	n := p.node("MatchOr", 1)
	n.F = append(n.F, smpyL("patterns", pats))
	return p.span(n, s)
}

func (p *smpyParser) matchValue(v *SmNode, s int) *SmNode {
	n := p.node("MatchValue", 1)
	n.F = append(n.F, smpyF("value", v))
	return p.span(n, s)
}

// signedNumber: NUMBER | '-' NUMBER, plus the complex_number forms.
func (p *smpyParser) numberPattern() *SmNode {
	s := p.pos
	neg := false
	if p.op(smOpMinus) {
		neg = true
		p.pos++
	}
	if p.t().typ != smTokNumber {
		p.fail("invalid syntax")
	}
	numTok := p.pos
	v := p.constNode(p.numberValue(p.pos), p.pos)
	p.pos++
	if neg {
		v = p.unary("USub", v, s)
	}
	if !p.op(smOpPlus) && !p.op(smOpMinus) {
		return v
	}
	if smpyConstOf(p.toksConst(numTok)).T == "complex" {
		p.fail("real number required in complex literal")
	}
	op := "Add"
	if p.op(smOpMinus) {
		op = "Sub"
	}
	p.pos++
	if p.t().typ != smTokNumber {
		p.fail("invalid syntax")
	}
	im := p.constNode(p.numberValue(p.pos), p.pos)
	if smpyConstOf(im).T != "complex" {
		p.fail("imaginary number required in complex literal")
	}
	p.pos++
	return p.binop(v, op, im, s)
}

func (p *smpyParser) toksConst(i int) *SmNode {
	return p.constNode(p.numberValue(i), i)
}

// nameOrAttr: NAME ('.' NAME)*
func (p *smpyParser) nameOrAttr() *SmNode {
	s := p.pos
	e := p.nameNode(p.pos)
	p.pos++
	for p.op(smOpDot) {
		p.pos++
		attr := p.expectName()
		n := p.node("Attribute", 2)
		n.F = append(n.F, smpyF("value", e), smpyV("attr", attr))
		e = p.span(n, s)
	}
	return e
}

func (p *smpyParser) closedPattern() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	t := p.t()
	switch t.typ {
	case smTokNumber:
		return p.matchValue(p.numberPattern(), s)
	case smTokString, smTokFStart:
		return p.matchValue(p.strings(), s)
	case smTokName:
		switch t.op {
		case smKwNone, smKwTrue, smKwFalse:
			var v any
			if t.op == smKwTrue {
				v = true
			} else if t.op == smKwFalse {
				v = false
			}
			p.pos++
			n := p.node("MatchSingleton", 1)
			n.F = append(n.F, smpyV("value", v))
			return p.span(n, s)
		case 0:
			if p.soft("_") {
				p.pos++
				n := p.node("MatchAs", 2)
				n.F = append(n.F, smpyF("pattern", nil), smpyV("name", nil))
				return p.span(n, s)
			}
			if !p.opAt(p.pos+1, smOpDot) && !p.opAt(p.pos+1, smOpLpar) {
				if p.opAt(p.pos+1, smOpEqual) {
					p.fail("invalid syntax")
				}
				name := p.ident(p.pos)
				p.pos++
				n := p.node("MatchAs", 2)
				n.F = append(n.F, smpyF("pattern", nil), smpyV("name", name))
				return p.span(n, s)
			}
			cls := p.nameOrAttr()
			if p.op(smOpLpar) {
				return p.classPattern(cls, s)
			}
			if p.op(smOpEqual) {
				p.fail("invalid syntax")
			}
			return p.matchValue(cls, s)
		}
	case smTokOp:
		switch t.op {
		case smOpMinus:
			return p.matchValue(p.numberPattern(), s)
		case smOpLpar:
			p.pos++
			if p.op(smOpRpar) {
				p.pos++
				return p.seqPattern(nil, s)
			}
			first := p.maybeStarPattern()
			if p.op(smOpComma) {
				pats := []*SmNode{first}
				for p.op(smOpComma) {
					p.pos++
					if p.op(smOpRpar) {
						break
					}
					pats = append(pats, p.maybeStarPattern())
				}
				p.expectOp(smOpRpar)
				return p.seqPattern(pats, s)
			}
			if first.Kind == "MatchStar" {
				p.fail("invalid syntax")
			}
			p.expectOp(smOpRpar)
			return first
		case smOpLsqb:
			p.pos++
			var pats []*SmNode
			for !p.op(smOpRsqb) {
				pats = append(pats, p.maybeStarPattern())
				if !p.op(smOpComma) {
					break
				}
				p.pos++
			}
			p.expectOp(smOpRsqb)
			return p.seqPattern(pats, s)
		case smOpLbrace:
			return p.mappingPattern()
		}
	}
	p.fail("invalid syntax")
	return nil
}

func (p *smpyParser) seqPattern(pats []*SmNode, s int) *SmNode {
	n := p.node("MatchSequence", 1)
	n.F = append(n.F, smpyL("patterns", pats))
	return p.span(n, s)
}

func (p *smpyParser) classPattern(cls *SmNode, s int) *SmNode {
	p.pos++ // '('
	var pats, kwPats []*SmNode
	var kwAttrs []string
	for !p.op(smOpRpar) {
		if p.name() && p.opAt(p.pos+1, smOpEqual) {
			kwAttrs = append(kwAttrs, p.ident(p.pos))
			p.pos += 2
			kwPats = append(kwPats, p.pattern())
		} else {
			if kwAttrs != nil {
				p.fail("positional patterns follow keyword patterns")
			}
			pats = append(pats, p.pattern())
		}
		if !p.op(smOpComma) {
			break
		}
		p.pos++
	}
	p.expectOp(smOpRpar)
	n := p.node("MatchClass", 4)
	n.F = append(n.F, smpyF("cls", cls), smpyL("patterns", pats), smField{Name: "kwd_attrs", Val: kwAttrs, IsList: true},
		smpyL("kwd_patterns", kwPats))
	return p.span(n, s)
}

// literalExprOrAttr: a mapping key (literal_expr | attr).
func (p *smpyParser) mappingKey() *SmNode {
	s := p.pos
	t := p.t()
	switch t.typ {
	case smTokNumber:
		return p.numberPattern()
	case smTokString, smTokFStart:
		return p.strings()
	case smTokName:
		var c smConst
		switch t.op {
		case smKwNone:
			c = smConst{T: "None"}
		case smKwTrue:
			c = smConst{T: "bool", V: true}
		case smKwFalse:
			c = smConst{T: "bool", V: false}
		case 0:
			if !p.opAt(p.pos+1, smOpDot) {
				p.fail("invalid syntax")
			}
			return p.nameOrAttr()
		default:
			p.fail("invalid syntax")
		}
		n := p.constNode(c, s)
		p.pos++
		return n
	case smTokOp:
		if t.op == smOpMinus {
			return p.numberPattern()
		}
	}
	p.fail("invalid syntax")
	return nil
}

func (p *smpyParser) mappingPattern() *SmNode {
	s := p.pos
	p.pos++ // '{'
	var keys, pats []*SmNode
	var rest any
	for !p.op(smOpRbrace) {
		if p.op(smOpDoubleStar) {
			p.pos++
			rest = p.captureTargetName()
			if p.op(smOpComma) {
				p.pos++
			}
			break
		}
		keys = append(keys, p.mappingKey())
		p.expectOp(smOpColon)
		pats = append(pats, p.pattern())
		if !p.op(smOpComma) {
			break
		}
		p.pos++
	}
	p.expectOp(smOpRbrace)
	n := p.node("MatchMapping", 3)
	n.F = append(n.F, smpyL("keys", keys), smpyL("patterns", pats), smpyV("rest", rest))
	return p.span(n, s)
}
