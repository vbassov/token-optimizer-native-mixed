package codesum

// sm_pyparse_str.go: number and string literals, implicit concatenation and
// f-strings (PEP 701), ported from Parser/action_helpers.c and
// Parser/string_parser.c of CPython 3.12.

import (
	"math/big"
	"strconv"
	"strings"
	"unicode/utf8"
)

// numberValue is parsenumber() for NUMBER token i.
func (p *smpyParser) numberValue(i int) smConst {
	s := p.text(i)
	if strings.IndexByte(s, '_') >= 0 {
		s = strings.ReplaceAll(s, "_", "")
	}
	last := s[len(s)-1]
	if last == 'j' || last == 'J' {
		f, _ := strconv.ParseFloat(s[:len(s)-1], 64)
		return smConst{T: "complex", F: f}
	}
	if len(s) > 1 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			v, _ := new(big.Int).SetString(s[2:], base)
			return smConst{T: "int", I: v}
		}
	}
	if strings.ContainsAny(s, ".eE") {
		f, _ := strconv.ParseFloat(s, 64)
		return smConst{T: "float", F: f}
	}
	if len(s) > smTokIntMaxDigits && strings.Trim(s, "0") != "" {
		p.pos = i
		p.fail("Exceeds the limit (4300 digits) for integer string conversion")
	}
	if len(s) <= 18 {
		v, _ := strconv.ParseInt(s, 10, 64)
		return smConst{T: "int", I: big.NewInt(v)}
	}
	v, _ := new(big.Int).SetString(s, 10)
	return smConst{T: "int", I: v}
}

// ---- escape decoding ------------------------------------------------------

func smpyHexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// smpyAppendRune appends r as UTF-8; surrogates are kept as WTF-8 (fixed up
// after the parse, see smpyFixSurrogatesTree).
func (p *smpyParser) appendRune(b []byte, r rune) []byte {
	if r >= 0xD800 && r <= 0xDFFF {
		p.surr = true
		return append(b, byte(0xE0|(r>>12)), byte(0x80|((r>>6)&0x3F)), byte(0x80|(r&0x3F)))
	}
	return utf8.AppendRune(b, r)
}

// decodeUnicodeEscapes is decode_unicode_with_escapes: Python's
// unicode-escape codec over the literal body (non-ASCII text passes through;
// a backslash before non-ASCII text or at the end stays a backslash).
func (p *smpyParser) decodeUnicodeEscapes(s string) (string, bool) {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\\' {
			b = append(b, c)
			i++
			continue
		}
		i++
		if i >= len(s) || s[i] >= 0x80 {
			b = append(b, '\\')
			continue
		}
		c = s[i]
		i++
		switch c {
		case '\n':
		case '\\', '\'', '"':
			b = append(b, c)
		case 'a':
			b = append(b, 7)
		case 'b':
			b = append(b, 8)
		case 'f':
			b = append(b, 12)
		case 'n':
			b = append(b, '\n')
		case 'r':
			b = append(b, '\r')
		case 't':
			b = append(b, '\t')
		case 'v':
			b = append(b, 11)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := rune(c - '0')
			if i < len(s) && s[i] >= '0' && s[i] <= '7' {
				v = v*8 + rune(s[i]-'0')
				i++
				if i < len(s) && s[i] >= '0' && s[i] <= '7' {
					v = v*8 + rune(s[i]-'0')
					i++
				}
			}
			b = p.appendRune(b, v)
		case 'x', 'u', 'U':
			n := 2
			if c == 'u' {
				n = 4
			} else if c == 'U' {
				n = 8
			}
			if i+n > len(s) {
				return "", false
			}
			v := rune(0)
			for k := 0; k < n; k++ {
				h := smpyHexVal(s[i+k])
				if h < 0 {
					return "", false
				}
				v = v*16 + rune(h)
			}
			i += n
			if v > 0x10FFFF || v < 0 {
				return "", false
			}
			b = p.appendRune(b, v)
		case 'N':
			if i >= len(s) || s[i] != '{' {
				return "", false
			}
			end := strings.IndexByte(s[i+1:], '}')
			if end <= 0 {
				return "", false
			}
			r, ok := smUniLookupName(s[i+1 : i+1+end])
			if !ok {
				return "", false
			}
			i += end + 2
			b = p.appendRune(b, r)
		default:
			b = append(b, '\\', c)
		}
	}
	return string(b), true
}

// decodeBytesEscapes is _PyBytes_DecodeEscape.
func smpyDecodeBytesEscapes(s string) ([]byte, bool) {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\\' {
			b = append(b, c)
			i++
			continue
		}
		i++
		if i >= len(s) {
			return nil, false // "\ at end of string"
		}
		c = s[i]
		i++
		switch c {
		case '\n':
		case '\\', '\'', '"':
			b = append(b, c)
		case 'a':
			b = append(b, 7)
		case 'b':
			b = append(b, 8)
		case 'f':
			b = append(b, 12)
		case 'n':
			b = append(b, '\n')
		case 'r':
			b = append(b, '\r')
		case 't':
			b = append(b, '\t')
		case 'v':
			b = append(b, 11)
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := int(c - '0')
			if i < len(s) && s[i] >= '0' && s[i] <= '7' {
				v = v*8 + int(s[i]-'0')
				i++
				if i < len(s) && s[i] >= '0' && s[i] <= '7' {
					v = v*8 + int(s[i]-'0')
					i++
				}
			}
			b = append(b, byte(v))
		case 'x':
			if i+2 > len(s) {
				return nil, false
			}
			h1, h2 := smpyHexVal(s[i]), smpyHexVal(s[i+1])
			if h1 < 0 || h2 < 0 {
				return nil, false
			}
			b = append(b, byte(h1*16+h2))
			i += 2
		default:
			b = append(b, '\\', c)
		}
	}
	return b, true
}

// stringConst is _PyPegen_constant_from_string for STRING token i.
func (p *smpyParser) stringConst(i int) *SmNode {
	raw := p.text(i)
	k := 0
	bytesMode, rawMode := false, false
	for k < len(raw) && raw[k] != '\'' && raw[k] != '"' {
		switch raw[k] {
		case 'b', 'B':
			bytesMode = true
		case 'r', 'R':
			rawMode = true
		}
		k++
	}
	quote := raw[k]
	body := raw[k+1 : len(raw)-1]
	if len(body) >= 4 && body[0] == quote && body[1] == quote {
		body = body[2 : len(body)-2]
	}
	var c smConst
	if bytesMode {
		for j := 0; j < len(body); j++ {
			if body[j] >= 0x80 {
				p.pos = i
				p.fail("bytes can only contain ASCII literal characters")
			}
		}
		if rawMode || strings.IndexByte(body, '\\') < 0 {
			c = smConst{T: "bytes", B: []byte(body)}
		} else {
			bb, ok := smpyDecodeBytesEscapes(body)
			if !ok {
				p.pos = i
				p.fail("(value error) invalid \\x escape")
			}
			c = smConst{T: "bytes", B: bb}
		}
	} else if rawMode || strings.IndexByte(body, '\\') < 0 {
		c = smConst{T: "str", S: body}
	} else {
		v, ok := p.decodeUnicodeEscapes(body)
		if !ok {
			p.pos = i
			p.fail("(unicode error) 'unicodeescape' codec can't decode bytes")
		}
		c = smConst{T: "str", S: v}
	}
	n := p.node("Constant", 2)
	var kind any
	if raw[0] == 'u' {
		kind = "u"
	}
	n.F = append(n.F, smpyV("value", c), smpyV("kind", kind))
	return p.tokPos(n, i)
}

func smpyConstOf(n *SmNode) smConst {
	c, _ := n.F[0].Val.(smConst)
	return c
}

func (p *smpyParser) strConst(s string, kind any, line, col, eline, ecol int) *SmNode {
	n := p.node("Constant", 2)
	n.F = append(n.F, smpyV("value", smConst{T: "str", S: s}), smpyV("kind", kind))
	n.Lineno, n.Col, n.EndLineno, n.EndCol = line, col, eline, ecol
	return n
}

// strings: (fstring | string)+ -> _PyPegen_concatenate_strings
func (p *smpyParser) strings() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	s := p.pos
	var parts []*SmNode
	for {
		t := p.t()
		if t.typ == smTokString {
			parts = append(parts, p.stringConst(p.pos))
			p.pos++
		} else if t.typ == smTokFStart {
			parts = append(parts, p.fstring())
		} else {
			break
		}
	}
	st, e := &p.toks[s], p.lastTok()
	return p.concatStrings(parts, int(st.line), int(st.col), int(e.eline), int(e.ecol))
}

// concatStrings is _PyPegen_concatenate_strings.
func (p *smpyParser) concatStrings(strs []*SmNode, line, col, eline, ecol int) *SmNode {
	fstr, uni, bytesFound := false, false, false
	nflat := 0
	for _, e := range strs {
		switch e.Kind {
		case "Constant":
			if smpyConstOf(e).T == "bytes" {
				bytesFound = true
			} else {
				uni = true
			}
			nflat++
		case "JoinedStr":
			nflat += len(e.F[0].List)
			fstr = true
		default:
			nflat++
			fstr = true
		}
	}
	if (uni || fstr) && bytesFound {
		p.fail("cannot mix bytes and nonbytes literals")
	}
	if bytesFound {
		var b []byte
		for _, e := range strs {
			b = append(b, smpyConstOf(e).B...)
		}
		if b == nil {
			b = []byte{}
		}
		n := p.node("Constant", 2)
		n.F = append(n.F, smpyV("value", smConst{T: "bytes", B: b}), strs[0].F[1])
		n.Lineno, n.Col, n.EndLineno, n.EndCol = line, col, eline, ecol
		return n
	}
	if !fstr && len(strs) == 1 {
		return strs[0]
	}
	flat := make([]*SmNode, 0, nflat)
	for _, e := range strs {
		if e.Kind == "JoinedStr" {
			flat = append(flat, e.F[0].List...)
		} else {
			flat = append(flat, e)
		}
	}
	var values []*SmNode
	for i := 0; i < len(flat); i++ {
		e := flat[i]
		if e.Kind == "Constant" {
			if i+1 < len(flat) && flat[i+1].Kind == "Constant" {
				first := e
				last := e
				var sb strings.Builder
				j := i
				for ; j < len(flat) && flat[j].Kind == "Constant"; j++ {
					sb.WriteString(smpyConstOf(flat[j]).S)
					last = flat[j]
				}
				i = j - 1
				e = p.strConst(sb.String(), first.F[1].Val, first.Lineno, first.Col, last.EndLineno, last.EndCol)
			}
			if fstr && smpyConstOf(e).S == "" {
				continue
			}
		}
		values = append(values, e)
	}
	if !fstr {
		return values[0]
	}
	n := p.node("JoinedStr", 1)
	n.F = append(n.F, smpyL("values", values))
	n.Lineno, n.Col, n.EndLineno, n.EndCol = line, col, eline, ecol
	return n
}

// fstring: FSTRING_START fstring_middle* FSTRING_END -> _PyPegen_joined_str
func (p *smpyParser) fstring() *SmNode {
	p.lv(1)
	defer p.unlv(1)
	a := p.pos
	if p.toks[a].op == 1 {
		p.fail("template strings are not supported") // t-strings (3.14)
	}
	p.pos++
	var items []*SmNode
	for {
		t := p.t()
		if t.typ == smTokFMiddle {
			items = append(items, p.strConst(p.text(p.pos), nil, int(t.line), int(t.col), int(t.eline), int(t.ecol)))
			p.pos++
			continue
		}
		if t.typ == smTokOp && t.op == smOpLbrace {
			items = append(items, p.replacementField())
			continue
		}
		break
	}
	if p.t().typ != smTokFEnd {
		p.fail("f-string: expecting '}'")
	}
	b := p.pos
	p.pos++
	// unpack_top_level_joined_strs
	var flat []*SmNode
	for _, it := range items {
		if it.Kind == "JoinedStr" {
			flat = append(flat, it.F[0].List...)
		} else {
			flat = append(flat, it)
		}
	}
	prefix := p.text(a)
	isRaw := strings.ContainsAny(prefix, "rR")
	var values []*SmNode
	for _, it := range flat {
		if it.Kind == "Constant" {
			it = p.decodeFStringPart(isRaw, it)
			if smpyConstOf(it).S == "" {
				continue
			}
		}
		values = append(values, it)
	}
	n := p.node("JoinedStr", 1)
	n.F = append(n.F, smpyL("values", values))
	ta, tb := &p.toks[a], &p.toks[b]
	n.Lineno, n.Col, n.EndLineno, n.EndCol = int(ta.line), int(ta.col), int(tb.eline), int(tb.ecol)
	return n
}

// decodeFStringPart is _PyPegen_decode_fstring_part.
func (p *smpyParser) decodeFStringPart(isRaw bool, c *SmNode) *SmNode {
	s := smpyConstOf(c).S
	if s == "{{" || s == "}}" {
		s = s[:1]
	}
	if !isRaw && strings.IndexByte(s, '\\') >= 0 {
		v, ok := p.decodeUnicodeEscapes(s)
		if !ok {
			p.fail("(unicode error) 'unicodeescape' codec can't decode bytes")
		}
		s = v
	}
	return p.strConst(s, nil, c.Lineno, c.Col, c.EndLineno, c.EndCol)
}

// replacementField: '{' (yield_expr | star_expressions) '='? [conversion] [format] '}'
func (p *smpyParser) replacementField() *SmNode {
	p.lv(2)
	defer p.unlv(2)
	s := p.pos
	p.pos++ // '{'
	a := p.yieldOrStarExprs()
	debug := false
	if p.op(smOpEqual) {
		debug = true
		p.pos++
	}
	var conv *SmNode
	convTok := -1
	if p.op(smOpExclamation) {
		convTok = p.pos
		p.pos++
		if !p.name() {
			p.fail("f-string: invalid conversion character")
		}
		bt, ct := &p.toks[convTok], p.t()
		if bt.eline != ct.line || bt.ecol != ct.col {
			p.fail("f-string: conversion type must come right after the exclamanation mark")
		}
		conv = p.nameNode(p.pos)
		p.pos++
	}
	var format *SmNode
	colonTok := -1
	if p.op(smOpColon) {
		colonTok = p.pos
		p.pos++
		var spec []*SmNode
		for {
			t := p.t()
			if t.typ == smTokFMiddle {
				spec = append(spec, p.decodedMiddle(p.pos))
				p.pos++
				continue
			}
			if t.typ == smTokOp && t.op == smOpLbrace {
				spec = append(spec, p.replacementField())
				continue
			}
			break
		}
		format = p.fullFormatSpec(colonTok, spec)
	}
	if !p.op(smOpRbrace) {
		p.fail("f-string: expecting '}'")
	}
	rb := p.pos
	p.pos++
	convVal := int64(-1)
	if conv != nil {
		id := conv.F[0].Val.(string)
		r, size := utf8.DecodeRuneInString(id)
		if size != len(id) || !(r == 's' || r == 'r' || r == 'a') {
			p.pos = convTok + 1
			p.fail("f-string: invalid conversion character: expected 's', 'r', or 'a'")
		}
		convVal = int64(r)
	} else if debug && format == nil {
		convVal = 'r'
	}
	fv := p.node("FormattedValue", 3)
	fv.F = append(fv.F, smpyF("value", a), smpyV("conversion", convVal), smpyF("format_spec", format))
	p.span(fv, s)
	if !debug {
		return fv
	}
	var endLine, endCol int
	var meta string
	var ok bool
	switch {
	case conv != nil:
		endLine, endCol = conv.Lineno, conv.Col
		meta, ok = p.meta[int32(convTok)]
	case format != nil:
		endLine, endCol = format.Lineno, format.Col+1
		meta, ok = p.meta[int32(colonTok)]
	default:
		endLine, endCol = fv.EndLineno, fv.EndCol
		meta, ok = p.meta[int32(rb)]
	}
	if !ok {
		p.pos = rb
		p.fail("f-string: debug expression without text")
	}
	dt := p.strConst(meta, nil, fv.Lineno, fv.Col+1, endLine, endCol-1)
	js := p.node("JoinedStr", 1)
	js.F = append(js.F, smpyL("values", []*SmNode{dt, fv}))
	js.Lineno, js.Col, js.EndLineno, js.EndCol = fv.Lineno, fv.Col, endLine, endCol
	return js
}

// decodedMiddle is _PyPegen_decoded_constant_from_token (format specs: never raw).
func (p *smpyParser) decodedMiddle(i int) *SmNode {
	t := &p.toks[i]
	s := p.text(i)
	if strings.IndexByte(s, '\\') >= 0 {
		v, ok := p.decodeUnicodeEscapes(s)
		if !ok {
			p.pos = i
			p.fail("(unicode error) 'unicodeescape' codec can't decode bytes")
		}
		s = v
	}
	return p.strConst(s, nil, int(t.line), int(t.col), int(t.eline), int(t.ecol))
}

// fullFormatSpec is _PyPegen_setup_full_format_spec.
func (p *smpyParser) fullFormatSpec(colon int, spec []*SmNode) *SmNode {
	var kept []*SmNode
	for _, it := range spec {
		if it.Kind == "Constant" && smpyConstOf(it).T == "str" && smpyConstOf(it).S == "" {
			continue
		}
		kept = append(kept, it)
	}
	st, e := &p.toks[colon], p.lastTok()
	line, col, eline, ecol := int(st.line), int(st.col), int(e.eline), int(e.ecol)
	if len(kept) == 0 || (len(kept) == 1 && kept[0].Kind == "Constant") {
		n := p.node("JoinedStr", 1)
		n.F = append(n.F, smpyL("values", kept))
		n.Lineno, n.Col, n.EndLineno, n.EndCol = line, col, eline, ecol
		return n
	}
	return p.concatStrings(kept, line, col, eline, ecol)
}

// ---- surrogates -------------------------------------------------------------

// smpyFixSurrogatesTree rewrites str constants holding surrogates (kept as
// WTF-8 while parsing) the way a JSON round trip of the Python str would read
// in Go: a high+low pair becomes one code point, a lone surrogate U+FFFD.
func smpyFixSurrogatesTree(root *SmNode) {
	var walk func(n *SmNode)
	walk = func(n *SmNode) {
		for i := range n.F {
			f := &n.F[i]
			if c, ok := f.Val.(smConst); ok && c.T == "str" && strings.IndexByte(c.S, 0xED) >= 0 {
				c.S = smpyFixSurrogates(c.S)
				f.Val = c
			}
			if f.Node != nil {
				walk(f.Node)
			}
			for _, x := range f.List {
				if x != nil {
					walk(x)
				}
			}
		}
	}
	walk(root)
}

func smpySurrogateAt(s string, i int) (rune, bool) {
	if i+3 <= len(s) && s[i] == 0xED && s[i+1] >= 0xA0 && s[i+1] <= 0xBF {
		return rune(s[i]&0x0F)<<12 | rune(s[i+1]&0x3F)<<6 | rune(s[i+2]&0x3F), true
	}
	return 0, false
}

func smpyFixSurrogates(s string) string {
	var b []byte
	for i := 0; i < len(s); {
		if r, ok := smpySurrogateAt(s, i); ok {
			if r < 0xDC00 {
				if r2, ok2 := smpySurrogateAt(s, i+3); ok2 && r2 >= 0xDC00 {
					b = utf8.AppendRune(b, 0x10000+((r-0xD800)<<10)+(r2-0xDC00))
					i += 6
					continue
				}
			}
			b = utf8.AppendRune(b, utf8.RuneError)
			i += 3
			continue
		}
		b = append(b, s[i])
		i++
	}
	return string(b)
}
