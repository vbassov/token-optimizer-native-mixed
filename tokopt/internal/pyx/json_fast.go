package pyx

// json_fast.go: the fast path of Loads. The exact parser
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
//   - nesting deeper than JSONMaxDepth;
//   - anything fastjson rejects.
// Duplicate keys keep their first position and take the last value, as
// json.loads does.

import (
	"encoding/json"
	"sync"
	"unicode/utf8"

	"github.com/valyala/fastjson"
)

var JSONFastParsers = sync.Pool{New: func() any { return new(fastjson.Parser) }}

// jsonLoadsFast is Loads for text the fast path takes; ok=false means
// "ask the exact parser", never an error of its own.
func jsonLoadsFast(s string) (any, bool) {
	if s == "" || !JSONFastSafe(s) {
		return nil, false
	}
	p := JSONFastParsers.Get().(*fastjson.Parser)
	defer JSONFastParsers.Put(p)
	v, err := p.Parse(s)
	if err != nil {
		return nil, false
	}
	return JSONFromFast(v, 0)
}

// jsonStrStop marks the bytes JSONFastSafe looks at inside a string.
var jsonStrStop = func() (t [256]bool) {
	for c := range 0x20 {
		t[c] = true
	}
	t['"'], t['\\'] = true, true
	return t
}()

// JSONFastSafe scans the text once for what the fast path leaves to the exact parser.
func JSONFastSafe(s string) bool {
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
		// Inside a string only '"', '\\' and control characters matter:
		// skip the run of other bytes.
		for !jsonStrStop[c] {
			if i++; i == len(s) {
				return true
			}
			c = s[i]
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
				u, ok := SurHex4(s, i+2)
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

// JSONFromFast copies a fastjson value out of the parser as Loads values.
func JSONFromFast(v *fastjson.Value, depth int) (any, bool) {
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
		if !jsonStrictNumber(raw) {
			return nil, false
		}
		return json.Number(raw), true
	case fastjson.TypeArray:
		if depth+1 > JSONMaxDepth {
			return nil, false
		}
		arr, _ := v.Array()
		out := make([]any, len(arr))
		for i, it := range arr {
			x, ok := JSONFromFast(it, depth+1)
			if !ok {
				return nil, false
			}
			out[i] = x
		}
		return out, true
	case fastjson.TypeObject:
		if depth+1 > JSONMaxDepth {
			return nil, false
		}
		o, _ := v.Object()
		out := make(Dict, 0, o.Len())
		var pos map[string]int
		ok := true
		o.Visit(func(k []byte, item *fastjson.Value) {
			if !ok {
				return
			}
			x, good := JSONFromFast(item, depth+1)
			if !good {
				ok = false
				return
			}
			key := string(k)
			if pos == nil {
				pos = make(map[string]int, o.Len())
			}
			if at, dup := pos[key]; dup {
				out[at].V = x
				return
			}
			pos[key] = len(out)
			out = append(out, DictItem{key, x})
		})
		return out, ok
	}
	return nil, false
}

// jsonFastValid is whether JSONFromFast(v, depth) converts v, without
// building the values: it fails exactly where JSONFromFast does.
func jsonFastValid(v *fastjson.Value, depth int, num []byte) bool {
	switch v.Type() {
	case fastjson.TypeNull, fastjson.TypeTrue, fastjson.TypeFalse, fastjson.TypeString:
		return true
	case fastjson.TypeNumber:
		return jsonStrictNumber(v.MarshalTo(num[:0]))
	case fastjson.TypeArray:
		if depth+1 > JSONMaxDepth {
			return false
		}
		arr, _ := v.Array()
		for _, it := range arr {
			if !jsonFastValid(it, depth+1, num) {
				return false
			}
		}
		return true
	case fastjson.TypeObject:
		if depth+1 > JSONMaxDepth {
			return false
		}
		o, _ := v.Object()
		ok := true
		o.Visit(func(_ []byte, item *fastjson.Value) {
			ok = ok && jsonFastValid(item, depth+1, num)
		})
		return ok
	}
	return false
}

// JSONFastStrAt answers, for a text Loads reads through its fast path, what
// Loads(s) holds at the path of object keys: the str there (found), or
// found=false when a step is no object, a key is missing or the value is no
// str. A duplicate key's last value counts, as in the Dict Loads returns.
// decided=false: Loads reads s some other way (or fails); ask Loads.
func JSONFastStrAt(s string, keys ...string) (str string, found, decided bool) {
	decided = jsonFastAt(s, keys, func(v *fastjson.Value) {
		if v != nil && v.Type() == fastjson.TypeString {
			b, _ := v.StringBytes()
			str, found = string(b), true
		}
	})
	return str, found, decided
}

// JSONFastValueAt is JSONFastStrAt for a value of any type: what Loads(s)
// holds at the path of object keys (found), or found=false when a step is no
// object or a key is missing. Only that value is built, not the whole
// document. decided=false: Loads reads s some other way (or fails); ask Loads.
func JSONFastValueAt(s string, keys ...string) (val any, found, decided bool) {
	decided = jsonFastAt(s, keys, func(v *fastjson.Value) {
		if v != nil {
			// jsonFastValid passed on the whole document: the conversion succeeds.
			val, found = JSONFromFast(v, len(keys))
		}
	})
	if decided && !found {
		val = nil
	}
	return val, found, decided
}

// jsonFastAt parses s as Loads' fast path does and hands use the value at the
// path of object keys (a duplicate key's last value), or nil when a step is no
// object or a key is missing. False: Loads would not take its fast path (use
// is not called).
func jsonFastAt(s string, keys []string, use func(*fastjson.Value)) bool {
	if s == "" || !JSONFastSafe(s) {
		return false
	}
	p := JSONFastParsers.Get().(*fastjson.Parser)
	defer JSONFastParsers.Put(p)
	root, err := p.Parse(s)
	if err != nil {
		return false
	}
	var num [64]byte
	if !jsonFastValid(root, 0, num[:]) {
		return false
	}
	v := root
	for _, k := range keys {
		if v.Type() != fastjson.TypeObject {
			use(nil)
			return true
		}
		o, _ := v.Object()
		var last *fastjson.Value
		o.Visit(func(key []byte, item *fastjson.Value) {
			if string(key) == k {
				last = item
			}
		})
		if last == nil {
			use(nil)
			return true
		}
		v = last
	}
	use(v)
	return true
}

// jsonStrictNumber: s is -?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?, and an
// integer has at most 4300 digits (int() refuses more).
func jsonStrictNumber[T ~string | ~[]byte](s T) bool {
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
