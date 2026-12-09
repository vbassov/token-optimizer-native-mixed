package main

// pyjson_fast.go: the fast path of pyJSONLoads. The exact parser
// (pt_compress_json.go) turns the whole text into []rune and walks it a rune at
// a time, which dominated the dashboard's transcript scans. Here fastjson
// parses the text and the result is converted to the same Go values.
//
// The fast path only takes text whose meaning both parsers agree on, and hands
// everything else to the exact parser, which also decides every error:
//   - invalid UTF-8 (the exact parser reads it as U+FFFD);
//   - a control character inside a string, or one outside a string other than
//     JSON whitespace (json.loads is strict);
//   - an escape other than \" \\ \/ \b \f \n \r \t \uXXXX, and any surrogate
//     \uD800-\uDFFF (pairs and lone surrogates have their own rules);
//   - a number that is not strict JSON (NaN, Infinity, 1., 01) or an integer of
//     more than 4300 digits;
//   - nesting deeper than ptJSONMaxDepth;
//   - anything fastjson rejects.
// Duplicate keys keep their first position and take the last value, as
// json.loads does.

import (
	"encoding/json"
	"sync"
	"unicode/utf8"

	"github.com/valyala/fastjson"
)

var pyJSONFastParsers = sync.Pool{New: func() any { return new(fastjson.Parser) }}

// pyJSONLoadsFast is pyJSONLoads for text the fast path takes; ok=false means
// "ask the exact parser", never an error of its own.
func pyJSONLoadsFast(s string) (any, bool) {
	if s == "" || !pyJSONFastSafe(s) {
		return nil, false
	}
	p := pyJSONFastParsers.Get().(*fastjson.Parser)
	defer pyJSONFastParsers.Put(p)
	v, err := p.Parse(s)
	if err != nil {
		return nil, false
	}
	return pyJSONFromFast(v, 0)
}

// pyJSONFastSafe scans the text once for what the fast path leaves to the exact parser.
func pyJSONFastSafe(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	in := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !in {
			switch {
			case c == '"':
				in = true
			case c < 0x20 && c != ' ' && c != '\t' && c != '\n' && c != '\r':
				return false
			}
			continue
		}
		switch {
		case c == '"':
			in = false
		case c < 0x20:
			return false
		case c == '\\':
			if i+1 >= len(s) {
				return false
			}
			switch s[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i++
			case 'u':
				u, ok := surHex4(s, i+2)
				if !ok || (u >= 0xD800 && u <= 0xDFFF) {
					return false
				}
				i += 5
			default:
				return false
			}
		}
	}
	return true
}

// pyJSONFromFast copies a fastjson value out of the parser as pyJSONLoads values.
func pyJSONFromFast(v *fastjson.Value, depth int) (any, bool) {
	switch v.Type() {
	case fastjson.TypeNull:
		return nil, true
	case fastjson.TypeTrue:
		return true, true
	case fastjson.TypeFalse:
		return false, true
	case fastjson.TypeString:
		b, err := v.StringBytes()
		return string(b), err == nil
	case fastjson.TypeNumber:
		raw := string(v.MarshalTo(nil))
		if !pyJSONStrictNumber(raw) {
			return nil, false
		}
		return json.Number(raw), true
	case fastjson.TypeArray:
		if depth+1 > ptJSONMaxDepth {
			return nil, false
		}
		arr, _ := v.Array()
		out := make([]any, len(arr))
		for i, it := range arr {
			x, ok := pyJSONFromFast(it, depth+1)
			if !ok {
				return nil, false
			}
			out[i] = x
		}
		return out, true
	case fastjson.TypeObject:
		if depth+1 > ptJSONMaxDepth {
			return nil, false
		}
		o, _ := v.Object()
		out := make(pyObj, 0, o.Len())
		var pos map[string]int
		ok := true
		o.Visit(func(k []byte, item *fastjson.Value) {
			if !ok {
				return
			}
			x, good := pyJSONFromFast(item, depth+1)
			if !good {
				ok = false
				return
			}
			key := string(k)
			if pos == nil {
				pos = make(map[string]int, o.Len())
			}
			if at, dup := pos[key]; dup {
				out[at].v = x
				return
			}
			pos[key] = len(out)
			out = append(out, pyKV{key, x})
		})
		return out, ok
	}
	return nil, false
}

// pyJSONStrictNumber: s is -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?, and an
// integer has at most 4300 digits (int() refuses more).
func pyJSONStrictNumber(s string) bool {
	i, n := 0, len(s)
	if i < n && s[i] == '-' {
		i++
	}
	start := i
	switch {
	case i < n && s[i] == '0':
		i++
	case i < n && s[i] >= '1' && s[i] <= '9':
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
	default:
		return false
	}
	isInt := true
	if i < n && s[i] == '.' {
		isInt = false
		i++
		d := i
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == d {
			return false
		}
	}
	if i < n && (s[i] == 'e' || s[i] == 'E') {
		isInt = false
		i++
		if i < n && (s[i] == '+' || s[i] == '-') {
			i++
		}
		d := i
		for i < n && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		if i == d {
			return false
		}
	}
	if i != n {
		return false
	}
	return !isInt || i-start <= 4300
}
