package settings

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PtShlexSplit is shlex.split(s) (posix, no comments).
func PtShlexSplit(s string) ([]string, error) {
	var out []string
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	const (
		stWS  = 0
		stA   = 1
		stSQ  = '\''
		stDQ  = '"'
		stEsc = '\\'
	)
	state, escaped := rune(stWS), rune(0)
	var tok strings.Builder
	quoted := false
	emit := func() {
		out = append(out, tok.String())
		tok.Reset()
		quoted = false
	}
	for _, r := range s {
		switch state {
		case stWS:
			switch {
			case isWS(r):
			case r == '\\':
				escaped, state = stA, stEsc
			case r == '\'' || r == '"':
				state = r
			default:
				tok.WriteRune(r)
				state = stA
			}
		case stSQ, stDQ:
			quoted = true
			switch {
			case r == state:
				state = stA
			case r == '\\' && state == stDQ:
				escaped, state = state, stEsc
			default:
				tok.WriteRune(r)
			}
		case stEsc:
			if (escaped == stSQ || escaped == stDQ) && r != '\\' && r != escaped {
				tok.WriteRune('\\')
			}
			tok.WriteRune(r)
			state = escaped
		case stA:
			switch {
			case isWS(r):
				state = stWS
				if tok.Len() > 0 || quoted {
					emit()
				}
			case r == '\'' || r == '"':
				state = r
			case r == '\\':
				escaped, state = stA, stEsc
			default:
				tok.WriteRune(r)
			}
		}
	}
	switch state {
	case stSQ, stDQ:
		return nil, pyx.ErrShlex
	case stEsc:
		return nil, pyx.ErrShlex
	}
	if tok.Len() > 0 || quoted {
		emit()
	}
	return out, nil
}
