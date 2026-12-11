package codesum

// sm_pytok.go: the CPython 3.12 tokenizer (Parser/tokenizer.c, string input,
// exec mode) for SmParsePython. It runs over the whole source up front and
// produces the token array the parser walks (pegen tokenizes lazily, but any
// tokenizer error is an error of the whole parse either way).
//
// Positions are CPython's: 1-based line, 0-based column in UTF-8 bytes, after
// the newline translation of _PyTokenizer_FromUTF8 (\r\n and \r become \n, a
// final \n is added when missing).

import (
	"strings"
)

// token types
const (
	smTokEnd     uint8 = iota // ENDMARKER
	smTokName                 // NAME (op = keyword code or 0)
	smTokNumber               // NUMBER
	smTokString               // STRING
	smTokOp                   // OP (op = operator code)
	smTokNewline              // NEWLINE
	smTokIndent               // INDENT
	smTokDedent               // DEDENT
	smTokFStart               // FSTRING_START (op = 1 for a t-string)
	smTokFMiddle              // FSTRING_MIDDLE
	smTokFEnd                 // FSTRING_END
)

// operator and keyword codes (smTok.op)
const (
	smOpNone uint8 = iota
	smOpLpar
	smOpRpar
	smOpLsqb
	smOpRsqb
	smOpColon
	smOpComma
	smOpSemi
	smOpPlus
	smOpMinus
	smOpStar
	smOpSlash
	smOpVbar
	smOpAmper
	smOpLess
	smOpGreater
	smOpEqual
	smOpDot
	smOpPercent
	smOpLbrace
	smOpRbrace
	smOpEqEqual
	smOpNotEqual // "!="
	smOpLtGt     // "<>" (NOTEQUAL in CPython; valid only with barry_as_FLUFL)
	smOpLessEqual
	smOpGreaterEqual
	smOpTilde
	smOpCircumflex
	smOpLeftShift
	smOpRightShift
	smOpDoubleStar
	smOpPlusEqual
	smOpMinEqual
	smOpStarEqual
	smOpSlashEqual
	smOpPercentEqual
	smOpAmperEqual
	smOpVbarEqual
	smOpCircumflexEqual
	smOpLeftShiftEqual
	smOpRightShiftEqual
	smOpDoubleStarEqual
	smOpDoubleSlash
	smOpDoubleSlashEqual
	smOpAt
	smOpAtEqual
	smOpRarrow
	smOpEllipsis
	smOpColonEqual
	smOpExclamation
	smOpOther // any other character (always a syntax error in the parser)

	smKwFalse
	smKwNone
	smKwTrue
	smKwAnd
	smKwAs
	smKwAssert
	smKwAsync
	smKwAwait
	smKwBreak
	smKwClass
	smKwContinue
	smKwDef
	smKwDel
	smKwElif
	smKwElse
	smKwExcept
	smKwFinally
	smKwFor
	smKwFrom
	smKwGlobal
	smKwIf
	smKwImport
	smKwIn
	smKwIs
	smKwLambda
	smKwNonlocal
	smKwNot
	smKwOr
	smKwPass
	smKwRaise
	smKwReturn
	smKwTry
	smKwWhile
	smKwWith
	smKwYield
)

var smTokKeywords = map[string]uint8{
	"False": smKwFalse, "None": smKwNone, "True": smKwTrue, "and": smKwAnd, "as": smKwAs,
	"assert": smKwAssert, "async": smKwAsync, "await": smKwAwait, "break": smKwBreak,
	"class": smKwClass, "continue": smKwContinue, "def": smKwDef, "del": smKwDel,
	"elif": smKwElif, "else": smKwElse, "except": smKwExcept, "finally": smKwFinally,
	"for": smKwFor, "from": smKwFrom, "global": smKwGlobal, "if": smKwIf,
	"import": smKwImport, "in": smKwIn, "is": smKwIs, "lambda": smKwLambda,
	"nonlocal": smKwNonlocal, "not": smKwNot, "or": smKwOr, "pass": smKwPass,
	"raise": smKwRaise, "return": smKwReturn, "try": smKwTry, "while": smKwWhile,
	"with": smKwWith, "yield": smKwYield,
}

// smTok is one token. ts/te bound the token text in the source; the position
// (line/col .. eline/ecol) is CPython's token position (for FSTRING_MIDDLE
// before an escaped "{{" the position ends one byte after the text).
type smTok struct {
	typ   uint8
	op    uint8
	ts    int32
	te    int32
	line  int32
	col   int32
	eline int32
	ecol  int32
}

// smpyError is a parse failure: Kind is the Python exception class.
type smpyError struct {
	Kind string // SyntaxError, IndentationError, TabError, ValueError, RecursionError, MemoryError
	Msg  string
	Line int
	Col  int
}

func (e *smpyError) Error() string {
	return e.Kind + ": " + e.Msg + " (line " + smpyItoa(e.Line) + ")"
}

func smpyItoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

const (
	smTokMaxLevel     = 200 // MAXLEVEL: nested brackets
	smTokMaxIndent    = 100 // MAXINDENT
	smTokMaxFString   = 150 // MAXFSTRINGLEVEL
	smTokMaxExprNest  = 3   // MAX_EXPR_NESTING (f-string replacement fields in format specs)
	smTokTabSize      = 8
	smTokModeRegular  = 0
	smTokModeFString  = 1
	smTokEOF          = -1
	smTokIntMaxDigits = 4300 // sys.int_info.default_max_str_digits
)

// smTokMode is CPython's tokenizer_mode (one per open f-string, plus the base).
type smTokMode struct {
	kind        uint8
	tstring     bool
	quote       byte
	quoteSize   int
	raw         bool
	start       int
	startLine   int32
	curlyDepth  int
	exprStart   int // curly_bracket_expr_start_depth
	lastExprBuf int // offset where the expression text of the current replacement field starts
	lastExprEnd int // offset where it ends (-1: not yet)
	debug       bool
}

type smTokenizer struct {
	src           string
	i             int
	line          int32
	lineStart     int
	prevLineStart int
	toks          []smTok
	meta          map[int32]string // f-string debug text attached to '!', ':' and '}' tokens
	modes         []smTokMode
	level         int
	parens        []byte
	parenLines    []int32
	ind           []int
	alt           []int
	pendin        int
	atbol         bool
	err           *smpyError
}

// smTokPrepare is translate_newlines: \r\n and \r become \n, and a final \n
// is added to non-empty input that lacks one.
func smTokPrepare(src string) string {
	if strings.IndexByte(src, '\r') >= 0 {
		src = strings.ReplaceAll(src, "\r\n", "\n")
		src = strings.ReplaceAll(src, "\r", "\n")
	}
	if len(src) > 0 && src[len(src)-1] != '\n' {
		src += "\n"
	}
	return src
}

// smTokenize tokenizes prepared source (see smTokPrepare).
func smTokenize(src string) ([]smTok, map[int32]string, *smpyError) {
	t := &smTokenizer{src: src, line: 1, atbol: true}
	t.toks = make([]smTok, 0, len(src)/4+16)
	t.modes = []smTokMode{{kind: smTokModeRegular, lastExprEnd: -1}}
	t.ind = []int{0}
	t.alt = []int{0}
	for {
		m := &t.modes[len(t.modes)-1]
		var ok bool
		if m.kind == smTokModeRegular {
			ok = t.normal(m)
		} else {
			ok = t.fstring(m)
		}
		if !ok {
			return nil, nil, t.err
		}
		if n := len(t.toks); n > 0 && t.toks[n-1].typ == smTokEnd {
			return t.toks, t.meta, nil
		}
	}
}

func (t *smTokenizer) fail(kind, msg string) bool {
	if t.err == nil {
		t.err = &smpyError{Kind: kind, Msg: msg, Line: int(t.line), Col: t.i - t.lineStart}
	}
	return false
}

func (t *smTokenizer) peek() int {
	if t.i >= len(t.src) {
		return smTokEOF
	}
	return int(t.src[t.i])
}

func (t *smTokenizer) nextc() int {
	if t.i >= len(t.src) {
		return smTokEOF
	}
	c := t.src[t.i]
	t.i++
	if c == '\n' {
		t.line++
		t.prevLineStart = t.lineStart
		t.lineStart = t.i
	}
	return int(c)
}

func (t *smTokenizer) backup(c int) {
	if c == smTokEOF {
		return
	}
	t.i--
	if c == '\n' {
		t.line--
		t.lineStart = t.prevLineStart
	}
}

// emit appends a token whose text is src[s:e], starting at (line, col) and
// ending at the current position.
func (t *smTokenizer) emit(typ, op uint8, s, e int, line int32, col int) {
	t.toks = append(t.toks, smTok{typ: typ, op: op, ts: int32(s), te: int32(e),
		line: line, col: int32(col), eline: t.line, ecol: int32(t.i - t.lineStart)})
}

func smTokIsIdentStart(c int) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 128
}

func smTokIsIdentChar(c int) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c >= 128
}

func smTokIsDigit(c int) bool { return c >= '0' && c <= '9' }

func smTokIsXDigit(c int) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// continuationLine is tok_continuation_line: the backslash is consumed.
func (t *smTokenizer) continuationLine() bool {
	c := t.nextc()
	if c != '\n' {
		return t.fail("SyntaxError", "unexpected character after line continuation character")
	}
	c = t.nextc()
	if c == smTokEOF {
		return t.fail("SyntaxError", "unexpected EOF while parsing")
	}
	t.backup(c)
	return true
}

// normal is tok_get_normal_mode: it appends one token (or INDENT/DEDENT).
func (t *smTokenizer) normal(m *smTokMode) bool {
	blankline := false
nextline:
	blankline = false
	if t.atbol {
		t.atbol = false
		col, altcol, contLineCol := 0, 0, 0
		var c int
		for {
			c = t.nextc()
			if c == ' ' {
				col++
				altcol++
			} else if c == '\t' {
				col = (col/smTokTabSize + 1) * smTokTabSize
				altcol++
			} else if c == '\f' {
				col, altcol = 0, 0
			} else if c == '\\' {
				if contLineCol == 0 {
					contLineCol = col
				}
				if !t.continuationLine() {
					return false
				}
			} else {
				break
			}
		}
		t.backup(c)
		if c == '#' || c == '\n' {
			blankline = true
		}
		if !blankline && t.level == 0 {
			if contLineCol != 0 {
				col = contLineCol
				altcol = contLineCol
			}
			top := len(t.ind) - 1
			if col == t.ind[top] {
				if altcol != t.alt[top] {
					return t.fail("TabError", "inconsistent use of tabs and spaces in indentation")
				}
			} else if col > t.ind[top] {
				if top+1 >= smTokMaxIndent {
					return t.fail("IndentationError", "too many levels of indentation")
				}
				if altcol <= t.alt[top] {
					return t.fail("TabError", "inconsistent use of tabs and spaces in indentation")
				}
				t.pendin++
				t.ind = append(t.ind, col)
				t.alt = append(t.alt, altcol)
			} else {
				for top > 0 && col < t.ind[top] {
					t.pendin--
					top--
				}
				t.ind = t.ind[:top+1]
				t.alt = t.alt[:top+1]
				if col != t.ind[top] {
					return t.fail("IndentationError", "unindent does not match any outer indentation level")
				}
				if altcol != t.alt[top] {
					return t.fail("TabError", "inconsistent use of tabs and spaces in indentation")
				}
			}
		}
	}

	if t.pendin != 0 {
		col := t.i - t.lineStart
		if t.pendin < 0 {
			t.pendin++
			t.emit(smTokDedent, 0, t.i, t.i, t.line, col)
		} else {
			t.pendin--
			t.emit(smTokIndent, 0, t.i, t.i, t.line, col)
		}
		return true
	}

again:
	for {
		c := t.peek()
		if c == ' ' || c == '\t' || c == '\f' {
			t.i++
			continue
		}
		break
	}
	start := t.i
	sline, scol := t.line, t.i-t.lineStart
	c := t.peek()
	if c == '#' {
		for t.i < len(t.src) && t.src[t.i] != '\n' {
			t.i++
		}
		c = t.peek()
	}
	if c == smTokEOF {
		if t.level > 0 {
			return t.fail("SyntaxError", "'"+string(t.parens[t.level-1])+"' was never closed")
		}
		t.emit(smTokEnd, 0, t.i, t.i, t.line, t.i-t.lineStart)
		return true
	}

	// identifier (and string prefixes)
	if smTokIsIdentStart(c) {
		sawB, sawR, sawU, sawF, sawT := false, false, false, false, false
		for {
			if !(sawB || sawU || sawF || sawT) && (c == 'b' || c == 'B') {
				sawB = true
			} else if !(sawB || sawU || sawR || sawF || sawT) && (c == 'u' || c == 'U') {
				sawU = true
			} else if !(sawR || sawU) && (c == 'r' || c == 'R') {
				sawR = true
			} else if !(sawF || sawB || sawU || sawT) && (c == 'f' || c == 'F') {
				sawF = true
			} else if !(sawT || sawF || sawB || sawU) && (c == 't' || c == 'T') {
				sawT = true
			} else {
				break
			}
			t.i++
			c = t.peek()
			if c == '"' || c == '\'' {
				if sawF || sawT {
					return t.fstringStart(start, sline, scol, sawT)
				}
				return t.stringLit(start, sline, scol)
			}
		}
		nonascii := false
		for smTokIsIdentChar(c) {
			if c >= 128 {
				nonascii = true
			}
			t.i++
			c = t.peek()
		}
		if nonascii {
			if bad, ok := smTokVerifyIdentifier(t.src[start:t.i]); !ok {
				return t.fail("SyntaxError", "invalid character "+bad)
			}
		}
		kw := uint8(0)
		if t.i-start <= 8 {
			kw = smTokKeywords[t.src[start:t.i]]
		}
		t.emit(smTokName, kw, start, t.i, sline, scol)
		return true
	}

	// newline
	if c == '\n' {
		t.nextc()
		t.atbol = true
		if blankline || t.level > 0 {
			goto nextline
		}
		t.toks = append(t.toks, smTok{typ: smTokNewline, ts: int32(start), te: int32(start),
			line: sline, col: int32(scol), eline: sline, ecol: int32(scol + 1)})
		return true
	}

	// period or number starting with period
	if c == '.' {
		t.i++
		c = t.nextc()
		if smTokIsDigit(c) {
			return t.number(start, sline, scol, c, true)
		} else if c == '.' {
			c = t.nextc()
			if c == '.' {
				t.emit(smTokOp, smOpEllipsis, start, t.i, sline, scol)
				return true
			}
			t.backup(c)
			t.backup('.')
		} else {
			t.backup(c)
		}
		t.emit(smTokOp, smOpDot, start, t.i, sline, scol)
		return true
	}

	if smTokIsDigit(c) {
		t.i++
		return t.number(start, sline, scol, c, false)
	}

	if c == '"' || c == '\'' {
		return t.stringLit(start, sline, scol)
	}

	// line continuation
	if c == '\\' {
		t.i++
		if !t.continuationLine() {
			return false
		}
		goto again
	}

	// punctuation
	t.i++
	insideF := len(t.modes) > 1
	if (c == ':' || c == '}' || c == '!' || c == '{') && insideF && m.exprStart >= 0 {
		cursor := m.curlyDepth
		if c != '{' {
			cursor--
		}
		if cursor == 0 {
			t.updateFStringExpr(m, c, start)
		}
		if cursor == 0 && c != '{' {
			t.setFStringExpr(m, int32(len(t.toks)))
		}
		if c == ':' && cursor == m.exprStart {
			m.kind = smTokModeFString
			t.emit(smTokOp, smOpColon, start, t.i, sline, scol)
			return true
		}
	}

	// two- and three-character operators
	if c2 := t.peek(); c2 >= 0 {
		if op := smTokTwoChars(byte(c), byte(c2)); op != smOpNone {
			t.i++
			if c3 := t.peek(); c3 >= 0 {
				if op3 := smTokThreeChars(byte(c), byte(c2), byte(c3)); op3 != smOpNone {
					op = op3
					t.i++
				}
			}
			t.emit(smTokOp, op, start, t.i, sline, scol)
			return true
		}
	}

	switch c {
	case '(', '[', '{':
		if t.level >= smTokMaxLevel {
			return t.fail("SyntaxError", "too many nested parentheses")
		}
		if t.level < len(t.parens) {
			t.parens[t.level] = byte(c)
			t.parenLines[t.level] = t.line
		} else {
			t.parens = append(t.parens, byte(c))
			t.parenLines = append(t.parenLines, t.line)
		}
		t.level++
		if insideF {
			m.curlyDepth++
		}
	case ')', ']', '}':
		if insideF && m.curlyDepth == 0 && c == '}' {
			return t.fail("SyntaxError", "f-string: single '}' is not allowed")
		}
		if t.level == 0 {
			return t.fail("SyntaxError", "unmatched '"+string(rune(c))+"'")
		}
		t.level--
		opening := t.parens[t.level]
		if !((opening == '(' && c == ')') || (opening == '[' && c == ']') || (opening == '{' && c == '}')) {
			return t.fail("SyntaxError", "closing parenthesis '"+string(rune(c))+"' does not match opening parenthesis '"+string(opening)+"'")
		}
		if insideF {
			m.curlyDepth--
			if c == '}' && m.curlyDepth == m.exprStart {
				m.exprStart--
				m.kind = smTokModeFString
				m.debug = false
			}
		}
	}
	if c < 32 || c == 127 {
		return t.fail("SyntaxError", "invalid non-printable character")
	}
	if c == '=' && m.exprStart >= 0 {
		m.debug = true
	}
	t.emit(smTokOp, smTokOneChar(byte(c)), start, t.i, sline, scol)
	return true
}

func smTokOneChar(c byte) uint8 {
	switch c {
	case '(':
		return smOpLpar
	case ')':
		return smOpRpar
	case '[':
		return smOpLsqb
	case ']':
		return smOpRsqb
	case ':':
		return smOpColon
	case ',':
		return smOpComma
	case ';':
		return smOpSemi
	case '+':
		return smOpPlus
	case '-':
		return smOpMinus
	case '*':
		return smOpStar
	case '/':
		return smOpSlash
	case '|':
		return smOpVbar
	case '&':
		return smOpAmper
	case '<':
		return smOpLess
	case '>':
		return smOpGreater
	case '=':
		return smOpEqual
	case '.':
		return smOpDot
	case '%':
		return smOpPercent
	case '{':
		return smOpLbrace
	case '}':
		return smOpRbrace
	case '~':
		return smOpTilde
	case '^':
		return smOpCircumflex
	case '@':
		return smOpAt
	case '!':
		return smOpExclamation
	}
	return smOpOther
}

func smTokTwoChars(c1, c2 byte) uint8 {
	switch c1 {
	case '!':
		if c2 == '=' {
			return smOpNotEqual
		}
	case '%':
		if c2 == '=' {
			return smOpPercentEqual
		}
	case '&':
		if c2 == '=' {
			return smOpAmperEqual
		}
	case '*':
		switch c2 {
		case '*':
			return smOpDoubleStar
		case '=':
			return smOpStarEqual
		}
	case '+':
		if c2 == '=' {
			return smOpPlusEqual
		}
	case '-':
		switch c2 {
		case '=':
			return smOpMinEqual
		case '>':
			return smOpRarrow
		}
	case '/':
		switch c2 {
		case '/':
			return smOpDoubleSlash
		case '=':
			return smOpSlashEqual
		}
	case ':':
		if c2 == '=' {
			return smOpColonEqual
		}
	case '<':
		switch c2 {
		case '<':
			return smOpLeftShift
		case '=':
			return smOpLessEqual
		case '>':
			return smOpLtGt
		}
	case '=':
		if c2 == '=' {
			return smOpEqEqual
		}
	case '>':
		switch c2 {
		case '=':
			return smOpGreaterEqual
		case '>':
			return smOpRightShift
		}
	case '@':
		if c2 == '=' {
			return smOpAtEqual
		}
	case '^':
		if c2 == '=' {
			return smOpCircumflexEqual
		}
	case '|':
		if c2 == '=' {
			return smOpVbarEqual
		}
	}
	return smOpNone
}

func smTokThreeChars(c1, c2, c3 byte) uint8 {
	if c3 != '=' {
		if c1 == '.' && c2 == '.' && c3 == '.' {
			return smOpEllipsis
		}
		return smOpNone
	}
	switch {
	case c1 == '*' && c2 == '*':
		return smOpDoubleStarEqual
	case c1 == '/' && c2 == '/':
		return smOpDoubleSlashEqual
	case c1 == '<' && c2 == '<':
		return smOpLeftShiftEqual
	case c1 == '>' && c2 == '>':
		return smOpRightShiftEqual
	}
	return smOpNone
}

// updateFStringExpr is update_fstring_expr for '{', '}', '!' and ':'.
func (t *smTokenizer) updateFStringExpr(m *smTokMode, c int, tokStart int) {
	switch c {
	case '{':
		m.lastExprBuf = t.i
		m.lastExprEnd = -1
	default:
		if m.lastExprEnd == -1 {
			m.lastExprEnd = tokStart
		}
	}
}

// setFStringExpr is set_fstring_expr: the debug text of `{expr=}` is attached
// to the next token (the '!', ':' or '}').
func (t *smTokenizer) setFStringExpr(m *smTokMode, tokIdx int32) {
	if !m.debug {
		return
	}
	if t.meta == nil {
		t.meta = map[int32]string{}
	}
	if _, ok := t.meta[tokIdx]; ok {
		return
	}
	end := m.lastExprEnd
	if end < m.lastExprBuf {
		end = m.lastExprBuf
	}
	text := t.src[m.lastExprBuf:end]
	if strings.IndexByte(text, '#') >= 0 {
		var b strings.Builder
		for i := 0; i < len(text); i++ {
			if text[i] == '#' {
				for i < len(text) {
					if text[i] == '\n' {
						b.WriteByte('\n')
						break
					}
					i++
				}
			} else {
				b.WriteByte(text[i])
			}
		}
		text = b.String()
	}
	t.meta[tokIdx] = text
}

// number scans a numeric literal; c is the (consumed) first character.
// startsWithDot: the literal began with '.', c is its first digit.
func (t *smTokenizer) number(start int, sline int32, scol int, c int, startsWithDot bool) bool {
	if startsWithDot {
		return t.numFraction(start, sline, scol, c)
	}
	if c == '0' {
		c = t.nextc()
		if c == 'x' || c == 'X' {
			c = t.nextc()
			for {
				if c == '_' {
					c = t.nextc()
				}
				if !smTokIsXDigit(c) {
					t.backup(c)
					return t.fail("SyntaxError", "invalid hexadecimal literal")
				}
				for {
					c = t.nextc()
					if !smTokIsXDigit(c) {
						break
					}
				}
				if c != '_' {
					break
				}
			}
			if !t.verifyEndOfNumber(c, "hexadecimal") {
				return false
			}
		} else if c == 'o' || c == 'O' {
			c = t.nextc()
			for {
				if c == '_' {
					c = t.nextc()
				}
				if c < '0' || c >= '8' {
					if smTokIsDigit(c) {
						return t.fail("SyntaxError", "invalid digit in octal literal")
					}
					t.backup(c)
					return t.fail("SyntaxError", "invalid octal literal")
				}
				for {
					c = t.nextc()
					if !('0' <= c && c < '8') {
						break
					}
				}
				if c != '_' {
					break
				}
			}
			if smTokIsDigit(c) {
				return t.fail("SyntaxError", "invalid digit in octal literal")
			}
			if !t.verifyEndOfNumber(c, "octal") {
				return false
			}
		} else if c == 'b' || c == 'B' {
			c = t.nextc()
			for {
				if c == '_' {
					c = t.nextc()
				}
				if c != '0' && c != '1' {
					if smTokIsDigit(c) {
						return t.fail("SyntaxError", "invalid digit in binary literal")
					}
					t.backup(c)
					return t.fail("SyntaxError", "invalid binary literal")
				}
				for {
					c = t.nextc()
					if c != '0' && c != '1' {
						break
					}
				}
				if c != '_' {
					break
				}
			}
			if smTokIsDigit(c) {
				return t.fail("SyntaxError", "invalid digit in binary literal")
			}
			if !t.verifyEndOfNumber(c, "binary") {
				return false
			}
		} else {
			nonzero := false
			for {
				if c == '_' {
					c = t.nextc()
					if !smTokIsDigit(c) {
						t.backup(c)
						return t.fail("SyntaxError", "invalid decimal literal")
					}
				}
				if c != '0' {
					break
				}
				c = t.nextc()
			}
			if smTokIsDigit(c) {
				nonzero = true
				var ok bool
				if c, ok = t.decimalTail(); !ok {
					return false
				}
			}
			if c == '.' {
				c = t.nextc()
				return t.numFraction(start, sline, scol, c)
			} else if c == 'e' || c == 'E' {
				return t.numExponent(start, sline, scol, c)
			} else if c == 'j' || c == 'J' {
				return t.numImaginary(start, sline, scol)
			} else if nonzero {
				t.backup(c)
				return t.fail("SyntaxError", "leading zeros in decimal integer literals are not permitted; use an 0o prefix for octal integers")
			}
			if !t.verifyEndOfNumber(c, "decimal") {
				return false
			}
		}
	} else {
		var ok bool
		if c, ok = t.decimalTail(); !ok {
			return false
		}
		if c == '.' {
			c = t.nextc()
			return t.numFraction(start, sline, scol, c)
		}
		if c == 'e' || c == 'E' {
			return t.numExponent(start, sline, scol, c)
		}
		if c == 'j' || c == 'J' {
			return t.numImaginary(start, sline, scol)
		}
		if !t.verifyEndOfNumber(c, "decimal") {
			return false
		}
	}
	t.backup(c)
	t.emit(smTokNumber, 0, start, t.i, sline, scol)
	return true
}

// decimalTail is tok_decimal_tail: the first digit was consumed (and is
// re-read here as in CPython, which starts by reading the next character).
func (t *smTokenizer) decimalTail() (int, bool) {
	// The caller consumed one digit; CPython's tok_decimal_tail starts with the
	// digit before it already consumed, so continue reading digits.
	var c int
	for {
		for {
			c = t.nextc()
			if !smTokIsDigit(c) {
				break
			}
		}
		if c != '_' {
			break
		}
		c = t.nextc()
		if !smTokIsDigit(c) {
			t.backup(c)
			t.fail("SyntaxError", "invalid decimal literal")
			return 0, false
		}
	}
	return c, true
}

// numFraction: c is the character after the '.' (consumed).
func (t *smTokenizer) numFraction(start int, sline int32, scol int, c int) bool {
	if smTokIsDigit(c) {
		var ok bool
		if c, ok = t.decimalTail(); !ok {
			return false
		}
	}
	if c == 'e' || c == 'E' {
		return t.numExponent(start, sline, scol, c)
	}
	if c == 'j' || c == 'J' {
		return t.numImaginary(start, sline, scol)
	}
	if !t.verifyEndOfNumber(c, "decimal") {
		return false
	}
	t.backup(c)
	t.emit(smTokNumber, 0, start, t.i, sline, scol)
	return true
}

// numExponent: c is the consumed 'e' / 'E'.
func (t *smTokenizer) numExponent(start int, sline int32, scol int, e int) bool {
	c := t.nextc()
	if c == '+' || c == '-' {
		c = t.nextc()
		if !smTokIsDigit(c) {
			t.backup(c)
			return t.fail("SyntaxError", "invalid decimal literal")
		}
	} else if !smTokIsDigit(c) {
		t.backup(c)
		if !t.verifyEndOfNumber(e, "decimal") {
			return false
		}
		t.backup(e)
		t.emit(smTokNumber, 0, start, t.i, sline, scol)
		return true
	}
	var ok bool
	if c, ok = t.decimalTail(); !ok {
		return false
	}
	if c == 'j' || c == 'J' {
		return t.numImaginary(start, sline, scol)
	}
	if !t.verifyEndOfNumber(c, "decimal") {
		return false
	}
	t.backup(c)
	t.emit(smTokNumber, 0, start, t.i, sline, scol)
	return true
}

// numImaginary: the 'j' was consumed.
func (t *smTokenizer) numImaginary(start int, sline int32, scol int) bool {
	c := t.nextc()
	if !t.verifyEndOfNumber(c, "imaginary") {
		return false
	}
	t.backup(c)
	t.emit(smTokNumber, 0, start, t.i, sline, scol)
	return true
}

func (t *smTokenizer) lookahead(test string) bool {
	n := 0
	res := false
	for {
		c := t.nextc()
		if n == len(test) {
			res = !smTokIsIdentChar(c)
		} else if c == int(test[n]) {
			n++
			continue
		}
		t.backup(c)
		for n > 0 {
			n--
			t.backup(int(test[n]))
		}
		return res
	}
}

// verifyEndOfNumber: c is the consumed character after the literal.
func (t *smTokenizer) verifyEndOfNumber(c int, kind string) bool {
	r := false
	switch c {
	case 'a':
		r = t.lookahead("nd")
	case 'e':
		r = t.lookahead("lse")
	case 'f':
		r = t.lookahead("or")
	case 'i':
		c2 := t.nextc()
		if c2 == 'f' || c2 == 'n' || c2 == 's' {
			r = true
		}
		t.backup(c2)
	case 'o':
		r = t.lookahead("r")
	case 'n':
		r = t.lookahead("ot")
	}
	if r {
		return true // SyntaxWarning only
	}
	if c >= 0 && c < 128 && smTokIsIdentChar(c) {
		t.backup(c)
		return t.fail("SyntaxError", "invalid "+kind+" literal")
	}
	return true
}

// stringLit scans a (non-f) string literal; t.i is at the opening quote.
func (t *smTokenizer) stringLit(start int, sline int32, scol int) bool {
	quote := t.nextc()
	quoteSize := 1
	endQuoteSize := 0
	c := t.nextc()
	if c == quote {
		c = t.nextc()
		if c == quote {
			quoteSize = 3
		} else {
			endQuoteSize = 1
		}
	}
	if c != quote {
		t.backup(c)
	}
	for endQuoteSize != quoteSize {
		c = t.nextc()
		if c == smTokEOF || (quoteSize == 1 && c == '\n') {
			t.line, t.lineStart = sline, start-scol
			if quoteSize == 3 {
				return t.fail("SyntaxError", "unterminated triple-quoted string literal")
			}
			return t.fail("SyntaxError", "unterminated string literal")
		}
		if c == quote {
			endQuoteSize++
		} else {
			endQuoteSize = 0
			if c == '\\' {
				t.nextc()
			}
		}
	}
	t.emit(smTokString, 0, start, t.i, sline, scol)
	return true
}

// fstringStart emits FSTRING_START; t.i is at the opening quote.
func (t *smTokenizer) fstringStart(start int, sline int32, scol int, tstr bool) bool {
	quote := t.nextc()
	quoteSize := 1
	after := t.nextc()
	if after == quote {
		afterAfter := t.nextc()
		if afterAfter == quote {
			quoteSize = 3
		} else {
			t.backup(afterAfter)
			t.backup(after)
		}
	}
	if after != quote {
		t.backup(after)
	}
	if len(t.modes)-1+1 >= smTokMaxFString {
		return t.fail("SyntaxError", "too many nested f-strings")
	}
	raw := false
	for k := start; k < t.i; k++ {
		if t.src[k] == 'r' || t.src[k] == 'R' {
			raw = true
		}
	}
	op := uint8(0)
	if tstr {
		op = 1
	}
	t.emit(smTokFStart, op, start, t.i, sline, scol)
	t.modes = append(t.modes, smTokMode{kind: smTokModeFString, tstring: tstr, quote: byte(quote),
		quoteSize: quoteSize, raw: raw, start: start, startLine: sline, curlyDepth: 0,
		exprStart: -1, lastExprEnd: -1})
	return true
}

// fstring is tok_get_fstring_mode.
func (t *smTokenizer) fstring(m *smTokMode) bool {
	start := t.i
	sline, scol := t.line, t.i-t.lineStart
	if t.peek() == '{' {
		if t.i+1 >= len(t.src) || t.src[t.i+1] != '{' {
			m.exprStart++
			if m.exprStart >= smTokMaxExprNest {
				return t.fail("SyntaxError", "f-string: expressions nested too deeply")
			}
			m.kind = smTokModeRegular
			return t.normal(m)
		}
	}
	// end of the string?
	isEnd := true
	for k := 0; k < m.quoteSize; k++ {
		if t.i+k >= len(t.src) || t.src[t.i+k] != m.quote {
			isEnd = false
			break
		}
	}
	if isEnd {
		t.i += m.quoteSize
		t.emit(smTokFEnd, 0, start, t.i, sline, scol)
		t.modes = t.modes[:len(t.modes)-1]
		return true
	}
	endQuoteSize := 0
	unicodeEscape := false
	for endQuoteSize != m.quoteSize {
		c := t.nextc()
		inFormatSpec := m.lastExprEnd != -1 && m.exprStart >= 0
		if c == smTokEOF || (m.quoteSize == 1 && c == '\n') {
			if inFormatSpec && c == '\n' {
				t.backup(c)
				m.kind = smTokModeRegular
				t.emit(smTokFMiddle, 0, start, t.i, sline, scol)
				return true
			}
			if m.quoteSize == 3 {
				return t.fail("SyntaxError", "unterminated triple-quoted f-string literal")
			}
			return t.fail("SyntaxError", "unterminated f-string literal")
		}
		if c == int(m.quote) {
			endQuoteSize++
			continue
		}
		endQuoteSize = 0
		switch c {
		case '{':
			peek := t.nextc()
			if peek != '{' || inFormatSpec {
				t.backup(peek)
				t.backup(c)
				m.exprStart++
				if m.exprStart >= smTokMaxExprNest {
					return t.fail("SyntaxError", "f-string: expressions nested too deeply")
				}
				m.kind = smTokModeRegular
				t.emit(smTokFMiddle, 0, start, t.i, sline, scol)
			} else {
				t.emit(smTokFMiddle, 0, start, t.i-1, sline, scol)
			}
			return true
		case '}':
			if unicodeEscape {
				t.emit(smTokFMiddle, 0, start, t.i, sline, scol)
				return true
			}
			peek := t.nextc()
			if peek == '}' && !inFormatSpec {
				t.emit(smTokFMiddle, 0, start, t.i-1, sline, scol)
			} else {
				t.backup(peek)
				t.backup(c)
				m.kind = smTokModeRegular
				t.emit(smTokFMiddle, 0, start, t.i, sline, scol)
			}
			return true
		case '\\':
			peek := t.nextc()
			if peek == '{' || peek == '}' {
				t.backup(peek)
				continue
			}
			if !m.raw && peek == 'N' {
				peek = t.nextc()
				if peek == '{' {
					unicodeEscape = true
				} else {
					t.backup(peek)
				}
			}
		}
	}
	t.i -= m.quoteSize
	t.emit(smTokFMiddle, 0, start, t.i, sline, scol)
	return true
}
