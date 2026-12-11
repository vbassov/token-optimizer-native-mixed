package pyx

// shlex.go: Python's shlex (posix mode, with and without punctuation_chars)
// for the command lines the post-tool hook reads.

import (
	"errors"
	"strings"
)

// PtShlexOpts tokenizes s. comments: "#" starts a comment to end of line.
// punct: punctuation characters (runs of them form their own tokens).
func PtShlexOpts(s string, comments bool, punct string) ([]string, error) {
	rs := []rune(s)
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	isPunct := func(r rune) bool { return punct != "" && strings.ContainsRune(punct, r) }
	isComment := func(r rune) bool { return comments && r == '#' }
	var out []string
	pos := 0
	var pushback []rune
	next := func() (rune, bool) {
		if len(pushback) > 0 {
			r := pushback[len(pushback)-1]
			pushback = pushback[:len(pushback)-1]
			return r, true
		}
		if pos >= len(rs) {
			return 0, false
		}
		r := rs[pos]
		pos++
		return r, true
	}
	skipLine := func() {
		for pos < len(rs) && rs[pos] != '\n' {
			pos++
		}
		if pos < len(rs) {
			pos++
		}
	}
	const (
		stWS   = ' '
		stWord = 'a'
		stPun  = 'c'
	)
	for {
		state := rune(stWS)
		escaped := rune(stWord)
		var tok strings.Builder
		quoted := false
		eof := false
	loop:
		for {
			r, ok := next()
			switch {
			case state == stWS:
				switch {
				case !ok:
					eof = true
					break loop
				case isWS(r):
					if tok.Len() > 0 || quoted {
						break loop
					}
				case isComment(r):
					skipLine()
				case r == '\\':
					escaped, state = stWord, '\\'
				case isPunct(r):
					tok.WriteRune(r)
					state = stPun
				case r == '\'' || r == '"':
					state = r
				default:
					tok.WriteRune(r)
					state = stWord
				}
			case state == '\'' || state == '"':
				quoted = true
				if !ok {
					return nil, ErrShlex // No closing quotation
				}
				switch {
				case r == state:
					state = stWord
				case r == '\\' && state == '"':
					escaped, state = state, '\\'
				default:
					tok.WriteRune(r)
				}
			case state == '\\':
				if !ok {
					return nil, ErrShlex // No escaped character
				}
				if (escaped == '\'' || escaped == '"') && r != '\\' && r != escaped {
					tok.WriteRune('\\')
				}
				tok.WriteRune(r)
				state = escaped
			default: // 'a' or 'c'
				switch {
				case !ok:
					eof = true
					break loop
				case isWS(r):
					state = stWS
					if tok.Len() > 0 || quoted {
						break loop
					}
				case isComment(r):
					skipLine()
					state = stWS
					if tok.Len() > 0 || quoted {
						break loop
					}
				case state == stPun:
					if isPunct(r) {
						tok.WriteRune(r)
					} else {
						if !isWS(r) {
							pushback = append(pushback, r)
						}
						break loop
					}
				case r == '\'' || r == '"':
					state = r
				case r == '\\':
					escaped, state = stWord, '\\'
				case !isPunct(r):
					tok.WriteRune(r)
				default:
					pushback = append(pushback, r)
					if tok.Len() > 0 || quoted {
						break loop
					}
					state = stWS
				}
			}
		}
		if tok.Len() > 0 || quoted {
			out = append(out, tok.String())
		} else if eof {
			return out, nil
		}
		if eof {
			return out, nil
		}
	}
}

var errShlexPunct = errors.New("shlex ValueError")

const ptShlexPunctChars = "();<>|&"

// ptShlexWordChar: posix shlex.wordchars once punctuation_chars is set.
func ptShlexWordChar(r rune) bool {
	return r < 0x80 && (ptTomlBare(byte(r)) || strings.ContainsRune("~./*?=", r)) ||
		(r >= 0xc0 && r <= 0xff && r != 0xd7 && r != 0xf7)
}

// PtShlexPunct returns the tokens of list(lexer), or errShlexPunct for the
// ValueErrors ("No closing quotation", "No escaped character").
func PtShlexPunct(s string) ([]string, error) { return PtShlexLex(s, ptShlexPunctChars, true) }

// PtShlexLex is list(shlex.shlex(s, posix=True, punctuation_chars=punct)),
// with whitespace_split = split.
func PtShlexLex(s, punct string, split bool) ([]string, error) {
	ptShlexPunctIs := func(r rune) bool { return strings.ContainsRune(punct, r) }
	rs := []rune(s)
	pos := 0
	var pushback []rune // _pushback_chars, a stack
	read := func() (rune, bool) {
		if n := len(pushback); n > 0 {
			c := pushback[n-1]
			pushback = pushback[:n-1]
			return c, true
		}
		if pos >= len(rs) {
			return 0, false
		}
		c := rs[pos]
		pos++
		return c, true
	}
	skipLine := func() { // instream.readline(): through the next newline
		for pos < len(rs) {
			c := rs[pos]
			pos++
			if c == '\n' {
				return
			}
		}
	}
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	isQuote := func(r rune) bool { return r == '\'' || r == '"' }

	state := ' ' // the lexer's state persists between tokens
	eof := false
	var out []string
	for {
		// read_token
		quoted := false
		escapedState := ' '
		var tok []rune
		emitted := false
		for !emitted {
			c, ok := read()
			if !ok && state == ' ' || !ok && (state == 'a' || state == 'c') {
				state = 0
				eof = true
				break
			}
			switch {
			case state == 0:
				eof = true
				emitted = true
			case state == ' ':
				switch {
				case isWS(c):
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case c == '#':
					skipLine()
				case c == '\\':
					escapedState = 'a'
					state = '\\'
				case ptShlexPunctIs(c):
					tok = append(tok[:0], c)
					state = 'c'
				case isQuote(c):
					state = c
				case split || ptShlexWordChar(c):
					tok = append(tok[:0], c)
					state = 'a'
				default: // any other character is a token of its own
					tok = append(tok[:0], c)
					emitted = true
				}
			case isQuote(state):
				quoted = true
				if !ok {
					return nil, errShlexPunct
				}
				switch {
				case c == state:
					state = 'a'
				case c == '\\' && state == '"':
					escapedState = state
					state = '\\'
				default:
					tok = append(tok, c)
				}
			case state == '\\':
				if !ok {
					return nil, errShlexPunct
				}
				if isQuote(escapedState) && c != state && c != escapedState {
					tok = append(tok, state)
				}
				tok = append(tok, c)
				state = escapedState
			default: // 'a' or 'c'
				switch {
				case isWS(c):
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case c == '#':
					skipLine()
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				case state == 'c':
					if ptShlexPunctIs(c) {
						tok = append(tok, c)
					} else {
						pushback = append(pushback, c)
						state = ' '
						emitted = true
					}
				case isQuote(c):
					state = c
				case c == '\\':
					escapedState = 'a'
					state = '\\'
				case ptShlexWordChar(c) || (split && !ptShlexPunctIs(c)):
					tok = append(tok, c)
				default:
					pushback = append(pushback, c)
					state = ' '
					if len(tok) > 0 || quoted {
						emitted = true
					}
				}
			}
		}
		if eof && len(tok) == 0 && !quoted {
			return out, nil
		}
		out = append(out, string(tok))
		if eof {
			return out, nil
		}
	}
}

var ErrShlex = errors.New("shlex ValueError")
