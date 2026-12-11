package pyx

// json_parse.go: json.loads as Python does it (order-keeping objects, Python's
// number and escape rules, its depth limit); a document it cannot be sure
// about is ErrPyJSONUnsure.

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"unicode/utf16"
)

var (
	ErrPyJSONDecode = errors.New("json.JSONDecodeError") // caught by the handlers
	ErrPyJSONUnsure = errors.New("json: not sure")       // hand off
)

const PtJSONMaxDepth = 200 // RecursionError's exact depth is not knowable here

type JsonParser struct {
	S     []rune
	I     int
	depth int
	// wtf8 (the transcript index, col_tstream_windows.go): a lone surrogate
	// escape becomes its 3-byte WTF-8 form in the string, where Python keeps
	// the surrogate, and an int over 4300 digits is ErrPyJSONDecode (the
	// ValueError Python raises) instead of ErrPyJSONUnsure.
	Wtf8 bool
}

// JsonLoads is json.loads(s): values are nil, bool, string, json.Number,
// float64 (NaN/Infinity), []any and JsonObj. Plain JSON goes through fastjson
// (json_fast.go); what only json.loads reads its own way goes through the
// exact parser below.
func JsonLoads(s string) (any, error) {
	if v, ok := jsonLoadsFast(s); ok {
		return v, nil
	}
	return jsonLoadsExact(s)
}

// jsonLoadsExact is json.loads(s) through the exact, slower parser.
func jsonLoadsExact(s string) (any, error) {
	p := &JsonParser{S: []rune(s)}
	p.Ws()
	v, err := p.Value()
	if err != nil {
		return nil, err
	}
	p.Ws()
	if p.I != len(p.S) {
		return nil, ErrPyJSONDecode // Extra data
	}
	return v, nil
}

func (p *JsonParser) Ws() {
	for p.I < len(p.S) && (p.S[p.I] == ' ' || p.S[p.I] == '\t' || p.S[p.I] == '\n' || p.S[p.I] == '\r') {
		p.I++
	}
}

func (p *JsonParser) lit(word string) bool {
	w := []rune(word)
	if p.I+len(w) > len(p.S) {
		return false
	}
	for k, r := range w {
		if p.S[p.I+k] != r {
			return false
		}
	}
	p.I += len(w)
	return true
}

func isASCIIDigit(r rune) bool { return r >= '0' && r <= '9' }

func (p *JsonParser) Value() (any, error) {
	if p.I >= len(p.S) {
		return nil, ErrPyJSONDecode
	}
	switch c := p.S[p.I]; {
	case c == '"':
		p.I++
		return p.str()
	case c == '{':
		p.I++
		return p.object()
	case c == '[':
		p.I++
		return p.array()
	case c == 'n' && p.lit("null"):
		return nil, nil
	case c == 't' && p.lit("true"):
		return true, nil
	case c == 'f' && p.lit("false"):
		return false, nil
	case c == 'N' && p.lit("NaN"):
		return math.NaN(), nil
	case c == 'I' && p.lit("Infinity"):
		return math.Inf(1), nil
	case c == '-' || isASCIIDigit(c):
		return p.number()
	}
	return nil, ErrPyJSONDecode
}

func (p *JsonParser) number() (any, error) {
	start := p.I
	if p.S[p.I] == '-' {
		if p.I+1 >= len(p.S) || !isASCIIDigit(p.S[p.I+1]) {
			if p.lit("-Infinity") {
				return math.Inf(-1), nil
			}
			return nil, ErrPyJSONDecode
		}
		p.I++
	}
	if p.S[p.I] == '0' {
		p.I++
	} else {
		for p.I < len(p.S) && isASCIIDigit(p.S[p.I]) {
			p.I++
		}
	}
	isFloat := false
	if p.I+1 < len(p.S) && p.S[p.I] == '.' && isASCIIDigit(p.S[p.I+1]) {
		isFloat = true
		p.I += 2
		for p.I < len(p.S) && isASCIIDigit(p.S[p.I]) {
			p.I++
		}
	}
	if p.I < len(p.S) && (p.S[p.I] == 'e' || p.S[p.I] == 'E') {
		j := p.I + 1
		if j < len(p.S) && (p.S[j] == '+' || p.S[j] == '-') {
			j++
		}
		if j < len(p.S) && isASCIIDigit(p.S[j]) {
			for j < len(p.S) && isASCIIDigit(p.S[j]) {
				j++
			}
			isFloat = true
			p.I = j
		}
	}
	text := string(p.S[start:p.I])
	if !isFloat && len(strings.TrimPrefix(text, "-")) > 4300 {
		if p.Wtf8 {
			return nil, ErrPyJSONDecode
		}
		return nil, ErrPyJSONUnsure // int() raises ValueError (sys.int_info.str_digits_check_threshold)
	}
	return json.Number(text), nil
}

func HexVal(r rune) int {
	switch {
	case r >= '0' && r <= '9':
		return int(r - '0')
	case r >= 'a' && r <= 'f':
		return int(r-'a') + 10
	case r >= 'A' && r <= 'F':
		return int(r-'A') + 10
	}
	return -1
}

func (p *JsonParser) hex4() (rune, bool) {
	if p.I+4 > len(p.S) {
		return 0, false
	}
	v := 0
	for k := range 4 {
		h := HexVal(p.S[p.I+k])
		if h < 0 {
			return 0, false
		}
		v = v<<4 | h
	}
	p.I += 4
	return rune(v), true
}

func (p *JsonParser) str() (any, error) {
	var b strings.Builder
	for {
		if p.I >= len(p.S) {
			return nil, ErrPyJSONDecode
		}
		c := p.S[p.I]
		p.I++
		switch {
		case c == '"':
			return b.String(), nil
		case c < 0x20:
			return nil, ErrPyJSONDecode // Invalid control character (strict)
		case c != '\\':
			b.WriteRune(c)
			continue
		}
		if p.I >= len(p.S) {
			return nil, ErrPyJSONDecode
		}
		e := p.S[p.I]
		p.I++
		switch e {
		case '"', '\\', '/':
			b.WriteRune(e)
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'u':
			u, ok := p.hex4()
			if !ok {
				return nil, ErrPyJSONDecode
			}
			if utf16.IsSurrogate(u) {
				if u < 0xDC00 && p.I+1 < len(p.S) && p.S[p.I] == '\\' && p.S[p.I+1] == 'u' {
					save := p.I
					p.I += 2
					lo, ok := p.hex4()
					if ok && lo >= 0xDC00 && lo <= 0xDFFF {
						b.WriteRune(utf16.DecodeRune(u, lo))
						continue
					}
					p.I = save
				}
				if p.Wtf8 {
					b.WriteByte(0xED)
					b.WriteByte(byte(0x80 | (u>>6)&0x3F))
					b.WriteByte(byte(0x80 | u&0x3F))
					continue
				}
				return nil, ErrPyJSONUnsure // a lone surrogate in a Python str
			}
			b.WriteRune(u)
		default:
			return nil, ErrPyJSONDecode
		}
	}
}

func (p *JsonParser) enter() error {
	p.depth++
	if p.depth > PtJSONMaxDepth {
		return ErrPyJSONUnsure
	}
	return nil
}

func (p *JsonParser) object() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	obj := JsonObj{}
	pos := map[string]int{}
	p.Ws()
	if p.I < len(p.S) && p.S[p.I] == '}' {
		p.I++
		return obj, nil
	}
	for {
		if p.I >= len(p.S) || p.S[p.I] != '"' {
			return nil, ErrPyJSONDecode
		}
		p.I++
		kv, err := p.str()
		if err != nil {
			return nil, err
		}
		k := kv.(string)
		p.Ws()
		if p.I >= len(p.S) || p.S[p.I] != ':' {
			return nil, ErrPyJSONDecode
		}
		p.I++
		p.Ws()
		v, err := p.Value()
		if err != nil {
			return nil, err
		}
		if at, dup := pos[k]; dup {
			obj[at].V = v
		} else {
			pos[k] = len(obj)
			obj = append(obj, JsonKV{k, v})
		}
		p.Ws()
		if p.I >= len(p.S) {
			return nil, ErrPyJSONDecode
		}
		if p.S[p.I] == '}' {
			p.I++
			return obj, nil
		}
		if p.S[p.I] != ',' {
			return nil, ErrPyJSONDecode
		}
		p.I++
		p.Ws()
	}
}

func (p *JsonParser) array() (any, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	arr := []any{}
	p.Ws()
	if p.I < len(p.S) && p.S[p.I] == ']' {
		p.I++
		return arr, nil
	}
	for {
		v, err := p.Value()
		if err != nil {
			return nil, err
		}
		arr = append(arr, v)
		p.Ws()
		if p.I >= len(p.S) {
			return nil, ErrPyJSONDecode
		}
		if p.S[p.I] == ']' {
			p.I++
			return arr, nil
		}
		if p.S[p.I] != ',' {
			return nil, ErrPyJSONDecode
		}
		p.I++
		p.Ws()
	}
}
