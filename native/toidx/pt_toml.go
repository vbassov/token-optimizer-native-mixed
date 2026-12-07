package main

// pt_toml.go: a TOML reader for command-filters.toml (pt_cmdfilters.go), in
// place of Python's tomllib. Tables come back as pyObj in file order, strings
// as string, arrays as []any; every other scalar (bool, number, date) is only
// validated and returned as ptTomlScalar.

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

type ptTomlScalar string

var errToml = errors.New("invalid TOML")

var ptTomlScalarRe = regexp.MustCompile(`^(?:true|false|[+-]?(?:inf|nan)|0x[0-9A-Fa-f_]+|0o[0-7_]+|0b[01_]+|` +
	`[+-]?(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*)?(?:[eE][+-]?[0-9](?:_?[0-9])*)?|` +
	`\d{4}-\d{2}-\d{2}(?:[Tt ]\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?(?:[Zz]|[+-]\d{2}:\d{2})?)?|` +
	`\d{2}:\d{2}(?::\d{2}(?:\.\d+)?)?)$`)

const ptTomlMaxDepth = 64

type ptTomlTable struct {
	keys []string
	vals map[string]any // *ptTomlTable, []any, string, ptTomlScalar
	// defined: named by its own [header] or written inline.
	defined bool
}

func newPtTomlTable() *ptTomlTable { return &ptTomlTable{vals: map[string]any{}} }

func (t *ptTomlTable) set(k string, v any) {
	if _, ok := t.vals[k]; !ok {
		t.keys = append(t.keys, k)
	}
	t.vals[k] = v
}

// sub walks to the table named by path, creating missing ones.
func (t *ptTomlTable) sub(path []string) (*ptTomlTable, error) {
	for _, k := range path {
		switch v := t.vals[k].(type) {
		case nil:
			n := newPtTomlTable()
			t.set(k, n)
			t = n
		case *ptTomlTable:
			t = v
		case []any: // [[array of tables]]: the last one
			last, ok := v[len(v)-1].(*ptTomlTable)
			if !ok {
				return nil, errToml
			}
			t = last
		default:
			return nil, errToml
		}
	}
	return t, nil
}

func ptTomlExport(v any) any {
	switch x := v.(type) {
	case *ptTomlTable:
		o := pyObj{}
		for _, k := range x.keys {
			o = append(o, pyKV{k, ptTomlExport(x.vals[k])})
		}
		return o
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = ptTomlExport(e)
		}
		return out
	}
	return v
}

type ptTomlParser struct {
	s string
	i int
}

func ptTomlLoad(data []byte) (pyObj, error) {
	if !utf8.Valid(data) {
		return nil, errToml
	}
	p := &ptTomlParser{s: strings.ReplaceAll(string(data), "\r\n", "\n")}
	root := newPtTomlTable()
	cur := root
	for {
		p.skip(true)
		if p.i >= len(p.s) {
			break
		}
		if p.s[p.i] == '[' {
			array := strings.HasPrefix(p.s[p.i:], "[[")
			closer := "]"
			if array {
				closer = "]]"
			}
			p.i += len(closer)
			path, err := p.key()
			if err != nil || !strings.HasPrefix(p.s[p.i:], closer) {
				return nil, errToml
			}
			p.i += len(closer)
			parent, err := root.sub(path[:len(path)-1])
			if err != nil {
				return nil, err
			}
			name := path[len(path)-1]
			if array {
				list, ok := parent.vals[name].([]any)
				if !ok && parent.vals[name] != nil {
					return nil, errToml
				}
				cur = newPtTomlTable()
				parent.set(name, append(list, cur))
			} else {
				if cur, err = parent.sub([]string{name}); err != nil || cur.defined {
					return nil, errToml
				}
				cur.defined = true
			}
		} else if err := p.pair(cur, 0); err != nil {
			return nil, err
		}
		p.skip(false)
		if p.i < len(p.s) && p.s[p.i] != '\n' {
			return nil, errToml
		}
	}
	return ptTomlExport(root).(pyObj), nil
}

// skip passes blanks and comments, and newlines when nl is set.
func (p *ptTomlParser) skip(nl bool) {
	for p.i < len(p.s) {
		switch c := p.s[p.i]; {
		case c == ' ' || c == '\t' || (c == '\n' && nl):
			p.i++
		case c == '#':
			for p.i < len(p.s) && p.s[p.i] != '\n' {
				p.i++
			}
		default:
			return
		}
	}
}

func ptTomlBare(c byte) bool {
	return c == '_' || c == '-' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// key reads a dotted key and the blanks after it.
func (p *ptTomlParser) key() ([]string, error) {
	var out []string
	for {
		p.skip(false)
		if p.i >= len(p.s) {
			return nil, errToml
		}
		if c := p.s[p.i]; c == '"' || c == '\'' {
			s, err := p.str()
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		} else {
			j := p.i
			for p.i < len(p.s) && ptTomlBare(p.s[p.i]) {
				p.i++
			}
			if p.i == j {
				return nil, errToml
			}
			out = append(out, p.s[j:p.i])
		}
		p.skip(false)
		if p.i >= len(p.s) || p.s[p.i] != '.' {
			return out, nil
		}
		p.i++
	}
}

func (p *ptTomlParser) pair(t *ptTomlTable, depth int) error {
	path, err := p.key()
	if err != nil || p.i >= len(p.s) || p.s[p.i] != '=' {
		return errToml
	}
	p.i++
	p.skip(false)
	parent, err := t.sub(path[:len(path)-1])
	if err != nil {
		return err
	}
	name := path[len(path)-1]
	if _, dup := parent.vals[name]; dup {
		return errToml
	}
	v, err := p.value(depth)
	if err != nil {
		return err
	}
	parent.set(name, v)
	return nil
}

func (p *ptTomlParser) value(depth int) (any, error) {
	if p.i >= len(p.s) || depth > ptTomlMaxDepth {
		return nil, errToml
	}
	switch p.s[p.i] {
	case '"', '\'':
		return p.str()
	case '[':
		p.i++
		list := []any{}
		for {
			p.skip(true)
			if p.i >= len(p.s) {
				return nil, errToml
			}
			if p.s[p.i] == ']' {
				p.i++
				return list, nil
			}
			v, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
			p.skip(true)
			if p.i < len(p.s) && p.s[p.i] == ',' {
				p.i++
			} else if p.i >= len(p.s) || p.s[p.i] != ']' {
				return nil, errToml
			}
		}
	case '{':
		p.i++
		t := newPtTomlTable()
		t.defined = true
		p.skip(false)
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return t, nil
		}
		for {
			if err := p.pair(t, depth+1); err != nil {
				return nil, err
			}
			p.skip(false)
			if p.i >= len(p.s) {
				return nil, errToml
			}
			switch p.s[p.i] {
			case '}':
				p.i++
				return t, nil
			case ',':
				p.i++
			default:
				return nil, errToml
			}
		}
	}
	j := p.i
	for p.i < len(p.s) && !strings.ContainsRune(",]}#\n", rune(p.s[p.i])) {
		p.i++
	}
	raw := strings.TrimRight(p.s[j:p.i], " \t")
	if !ptTomlScalarRe.MatchString(raw) {
		return nil, errToml
	}
	return ptTomlScalar(raw), nil
}

// str reads any of the four string forms at p.i.
func (p *ptTomlParser) str() (string, error) {
	q := p.s[p.i]
	delim := string(q)
	multi := strings.HasPrefix(p.s[p.i:], strings.Repeat(delim, 3))
	if multi {
		delim = strings.Repeat(delim, 3)
	}
	p.i += len(delim)
	if multi && p.i < len(p.s) && p.s[p.i] == '\n' {
		p.i++
	}
	var b strings.Builder
	for p.i < len(p.s) {
		if strings.HasPrefix(p.s[p.i:], delim) {
			p.i += len(delim)
			// up to two quotes may sit right before the closing delimiter
			for n := 0; multi && n < 2 && p.i < len(p.s) && p.s[p.i] == q; n++ {
				b.WriteByte(q)
				p.i++
			}
			return b.String(), nil
		}
		c := p.s[p.i]
		if (c == '\n' && !multi) || (c < 0x20 && c != '\t' && c != '\n') || c == 0x7f {
			return "", errToml
		}
		if c != '\\' || q != '"' {
			b.WriteByte(c)
			p.i++
			continue
		}
		p.i++
		if p.i >= len(p.s) {
			break
		}
		e := p.s[p.i]
		p.i++
		switch e {
		case 'b':
			b.WriteByte('\b')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case '"', '\\':
			b.WriteByte(e)
		case 'u', 'U':
			n := 4
			if e == 'U' {
				n = 8
			}
			if p.i+n > len(p.s) {
				return "", errToml
			}
			r, err := strconv.ParseUint(p.s[p.i:p.i+n], 16, 32)
			if err != nil || !utf8.ValidRune(rune(r)) {
				return "", errToml
			}
			b.WriteRune(rune(r))
			p.i += n
		case ' ', '\t', '\n': // line-ending backslash
			if !multi {
				return "", errToml
			}
			p.i--
			sawNL := false
			for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n') {
				sawNL = sawNL || p.s[p.i] == '\n'
				p.i++
			}
			if !sawNL {
				return "", errToml
			}
		default:
			return "", errToml
		}
	}
	return "", errToml
}
