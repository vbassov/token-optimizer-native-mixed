package dashboard

// dm_py.go: the small pieces of Python semantics the daemon server needs
// (daemon-spec.md, `git show dc0a5264:docs/archive/native/daemon-spec.md`).
// Everything here mirrors one stdlib behaviour the
// generated dashboard-server.py relies on.

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dmPyInt is int(s) for a str: surrounding whitespace, an optional sign and
// ASCII digits with single underscores between digits. Values beyond int64
// saturate (callers only compare against small bounds).
func dmPyInt(s string) (int64, bool) {
	s = pyx.StripSpace(s)
	if s == "" {
		return 0, false
	}
	neg := false
	if s[0] == '+' || s[0] == '-' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return 0, false
	}
	prev := byte('_') // an underscore may not come first
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			b.WriteByte(c)
		case c == '_':
			if prev == '_' {
				return 0, false
			}
		default:
			return 0, false
		}
		prev = c
	}
	if prev == '_' {
		return 0, false
	}
	v, err := strconv.ParseInt(b.String(), 10, 64)
	if err != nil {
		var ne *strconv.NumError
		if !errors.As(err, &ne) || ne.Err != strconv.ErrRange {
			return 0, false
		}
		if neg {
			return math.MinInt64, true
		}
		return math.MaxInt64, true
	}
	if neg {
		v = -v
	}
	return v, true
}

// dmMatchDollar is re.match(r'^...$', s) for a pattern compiled WITHOUT the
// anchors' newline slack: Python's `$` also matches just before one trailing
// "\n".
func dmMatchDollar(re *regexp.Regexp, s string) bool {
	if re.MatchString(s) {
		return true
	}
	return strings.HasSuffix(s, "\n") && re.MatchString(s[:len(s)-1])
}

// dmNtBasename is ntpath.basename (os.path.basename on Windows): the part after
// the drive (letter or UNC share) and after the last "/" or "\".
func dmNtBasename(p string) string {
	norm := strings.ReplaceAll(p, "/", `\`)
	rest := p
	switch {
	case strings.HasPrefix(norm, `\\`) && !strings.HasPrefix(norm[2:], `\`):
		idx := strings.Index(norm[2:], `\`)
		if idx < 0 {
			return "" // the whole string is the drive
		}
		idx += 2
		idx2 := strings.Index(norm[idx+1:], `\`)
		if idx2 < 0 {
			return "" // \\host\share: no tail
		}
		rest = p[idx+1+idx2:]
	case len(norm) >= 2 && norm[1] == ':':
		rest = p[2:]
	}
	i := strings.LastIndexAny(rest, `/\`)
	return rest[i+1:]
}

// dmUniversalNewlines is what text=True does to captured output: "\r\n" and a
// lone "\r" both become "\n".
func dmUniversalNewlines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// dmTruthy is bool(v) of a json.loads value as pyx.JsonLoads builds it.
func dmTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case pyx.JsonObj:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case float64:
		return x != 0 // NaN is truthy
	case json.Number:
		return pyx.PyTruthy(x)
	}
	return true
}

// dmObjGet is dict.get for a decoded JSON object (pyx.JsonObj or map).
func dmObjGet(v any, key string) (any, bool) {
	switch x := v.(type) {
	case pyx.JsonObj:
		for _, kv := range x {
			if kv.K == key {
				return kv.V, true
			}
		}
	case map[string]any:
		val, ok := x[key]
		return val, ok
	}
	return nil, false
}

func dmIsObj(v any) bool {
	switch v.(type) {
	case pyx.JsonObj, map[string]any:
		return true
	}
	return false
}

// dmLoads is json.loads(s). ok=false is a ValueError. A nesting depth this
// port cannot judge (Python's RecursionError, which nothing in the daemon
// catches) is reported as unsure, and the caller drops the connection.
func dmLoads(s string) (v any, ok, unsure bool) {
	v, err := pyx.JsonLoads(s)
	if err != nil {
		return nil, false, errors.Is(err, pyx.ErrPyJSONUnsure)
	}
	return v, true, false
}

// dmPyRepr is repr() of a str (the common cases: quotes, backslash, \n \r \t).
func dmPyRepr(s string) string {
	q := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + strconv.FormatInt(int64(r)+0x100, 16)[1:])
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

func dmPyListRepr(items []string) string {
	parts := make([]string, len(items))
	for i, s := range items {
		parts[i] = dmPyRepr(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
