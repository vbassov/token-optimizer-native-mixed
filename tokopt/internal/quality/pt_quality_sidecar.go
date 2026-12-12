package quality

// pt_quality_sidecar.go: a checkpoint's JSON sidecar as the relevance scorers
// read it (audit E9). A sidecar is up to 1.5 MB, and almost all of it is the
// "quality" result; UserPromptSubmit and SessionStart score every recent
// checkpoint, reading each sidecar up to three times. ReadCheckpointSidecarSlim
// is ReadCheckpointSidecar without the "quality" key: the document is still
// checked whole, but "quality" is never parsed into values, and
// the result is kept for the process (keyed on the file's size and mtime). A
// reader that needs "quality" reads the full sidecar.

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

type ptQSidecarSlimEntry struct {
	size, mtime int64
	v           pyx.Dict
}

var ptQSidecarSlimMemo struct {
	sync.Mutex
	m map[string]ptQSidecarSlimEntry
}

// ReadCheckpointSidecarSlim is ReadCheckpointSidecar(path) minus its "quality"
// key. The returned value is shared: callers must not change it.
func ReadCheckpointSidecarSlim(e *platform.Env, path string) pyx.Dict {
	side := strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
	st, err := os.Stat(side)
	if err != nil || !st.Mode().IsRegular() || st.Size() > platform.JSONFileMax {
		return ptQDropKey(ReadCheckpointSidecar(e, path), "quality") // the full reader decides these cases
	}
	size, mtime := st.Size(), st.ModTime().UnixNano()
	ptQSidecarSlimMemo.Lock()
	hit, ok := ptQSidecarSlimMemo.m[side]
	ptQSidecarSlimMemo.Unlock()
	if ok && hit.size == size && hit.mtime == mtime {
		return hit.v
	}
	v, fast := ptQSidecarSlimFast(side)
	if !fast {
		v = ptQDropKey(ReadCheckpointSidecar(e, path), "quality")
	}
	ptQSidecarSlimMemo.Lock()
	if ptQSidecarSlimMemo.m == nil {
		ptQSidecarSlimMemo.m = map[string]ptQSidecarSlimEntry{}
	}
	ptQSidecarSlimMemo.m[side] = ptQSidecarSlimEntry{size, mtime, v}
	ptQSidecarSlimMemo.Unlock()
	return v
}

// ptQSidecarSlimFast reads side through the fast JSON path, converting every
// top-level value but "quality"; fast=false hands the file to the full reader
// (anything the fast path does not take, read errors included).
//
// The document is checked whole with ptQJSONSkip, which accepts exactly what
// fastjson's Parse accepts but builds no values; only the members other than
// "quality" (a few KB of a sidecar up to 1.5 MB) are then parsed.
func ptQSidecarSlimFast(side string) (pyx.Dict, bool) {
	data, err := platform.ReadFileShared(side)
	if err != nil || len(data) == 0 {
		return nil, false
	}
	s := string(data)
	if !pyx.JSONFastSafe(s) {
		return nil, false
	}
	p := pyx.JSONFastParsers.Get().(*fastjson.Parser)
	defer pyx.JSONFastParsers.Put(p)
	if t := ptQJSONSkipWS(s); len(t) > 0 && t[0] == '{' {
		var members []ptQJSONMember
		escKey := false
		tail, ok := ptQJSONSkipObject(t[1:], 1, func(k, v string) {
			if strings.IndexByte(k, '\\') >= 0 {
				escKey = true // Visit unescapes keys: leave those to the whole parse
			}
			members = append(members, ptQJSONMember{k, v})
		})
		if !ok || len(ptQJSONSkipWS(tail)) > 0 {
			return nil, false // Parse fails on it too
		}
		if !escKey {
			return ptQSidecarSlimMembers(p, members)
		}
	}
	v, err := p.Parse(s)
	if err != nil {
		return nil, false
	}
	if v.Type() != fastjson.TypeObject {
		return nil, true // a sidecar that is not a dict reads as None
	}
	o, _ := v.Object()
	out := make(pyx.Dict, 0, o.Len())
	var pos map[string]int
	ok := true
	o.Visit(func(k []byte, item *fastjson.Value) {
		if !ok {
			return
		}
		key := string(k)
		if key == "quality" {
			return
		}
		x, good := pyx.JSONFromFast(item, 1)
		if !good {
			ok = false
			return
		}
		if pos == nil {
			pos = make(map[string]int, o.Len())
		}
		if at, dup := pos[key]; dup {
			out[at].V = x // duplicate keys: first position, last value (json.loads)
			return
		}
		pos[key] = len(out)
		out = append(out, pyx.DictItem{K: key, V: x})
	})
	if !ok {
		return nil, false
	}
	return out, true
}

type ptQJSONMember struct{ k, v string } // a top-level key (raw) and its value text

// ptQSidecarSlimMembers is the Visit loop above over members already checked
// by ptQJSONSkip: each value but "quality" parsed on its own (a value of a
// document Parse accepts parses alone too, to the same Value).
func ptQSidecarSlimMembers(p *fastjson.Parser, members []ptQJSONMember) (pyx.Dict, bool) {
	out := make(pyx.Dict, 0, len(members))
	var pos map[string]int
	for _, m := range members {
		if m.k == "quality" {
			continue
		}
		item, err := p.Parse(m.v)
		if err != nil {
			return nil, false
		}
		x, good := pyx.JSONFromFast(item, 1)
		if !good {
			return nil, false
		}
		if pos == nil {
			pos = make(map[string]int, len(members))
		}
		if at, dup := pos[m.k]; dup {
			out[at].V = x // duplicate keys: first position, last value (json.loads)
			continue
		}
		k := strings.Clone(m.k) // the memo must not pin the whole file text
		pos[k] = len(out)
		out = append(out, pyx.DictItem{K: k, V: x})
	}
	return out, true
}

// ptQJSONSkipWS is fastjson's skipWS.
func ptQJSONSkipWS(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != ' ' && c != '\n' && c != '\t' && c != '\r' {
			return s[i:]
		}
	}
	return ""
}

// ptQJSONSkip is fastjson's (*cache).parseValue (v1.6.10) without building
// values: the tail after one value, ok=false wherever Parse fails. Same
// grammar, same leniency (NaN, Inf, any run of number characters, unchecked
// escapes) and the same depth cap.
func ptQJSONSkip(s string, depth int) (string, bool) {
	if len(s) == 0 {
		return s, false
	}
	depth++
	if depth > fastjson.MaxDepth {
		return s, false
	}
	switch s[0] {
	case '{':
		return ptQJSONSkipObject(s[1:], depth, nil)
	case '[':
		return ptQJSONSkipArray(s[1:], depth)
	case '"':
		_, tail, ok := ptQJSONRawString(s[1:])
		return tail, ok
	case 't':
		if strings.HasPrefix(s, "true") {
			return s[4:], true
		}
		return s, false
	case 'f':
		if strings.HasPrefix(s, "false") {
			return s[5:], true
		}
		return s, false
	case 'n':
		if strings.HasPrefix(s, "null") {
			return s[4:], true
		}
		if len(s) >= 3 && strings.EqualFold(s[:3], "nan") {
			return s[3:], true
		}
		return s, false
	}
	return ptQJSONRawNumber(s)
}

func ptQJSONSkipArray(s string, depth int) (string, bool) {
	s = ptQJSONSkipWS(s)
	if len(s) == 0 {
		return s, false
	}
	if s[0] == ']' {
		return s[1:], true
	}
	for {
		var ok bool
		s, ok = ptQJSONSkip(ptQJSONSkipWS(s), depth)
		if !ok {
			return s, false
		}
		s = ptQJSONSkipWS(s)
		if len(s) == 0 {
			return s, false
		}
		switch s[0] {
		case ',':
			s = s[1:]
			continue
		case ']':
			return s[1:], true
		}
		return s, false
	}
}

// ptQJSONSkipObject is parseObject; member, when set, gets each raw key and
// value text in document order.
func ptQJSONSkipObject(s string, depth int, member func(k, v string)) (string, bool) {
	s = ptQJSONSkipWS(s)
	if len(s) == 0 {
		return s, false
	}
	if s[0] == '}' {
		return s[1:], true
	}
	for {
		s = ptQJSONSkipWS(s)
		if len(s) == 0 || s[0] != '"' {
			return s, false
		}
		k, tail, ok := ptQJSONRawKey(s[1:])
		if !ok {
			return tail, false
		}
		s = ptQJSONSkipWS(tail)
		if len(s) == 0 || s[0] != ':' {
			return s, false
		}
		v := ptQJSONSkipWS(s[1:])
		s, ok = ptQJSONSkip(v, depth)
		if !ok {
			return s, false
		}
		if member != nil {
			member(k, v[:len(v)-len(s)])
		}
		s = ptQJSONSkipWS(s)
		if len(s) == 0 {
			return s, false
		}
		switch s[0] {
		case ',':
			s = s[1:]
			continue
		case '}':
			return s[1:], true
		}
		return s, false
	}
}

// ptQJSONRawKey is parseRawKey.
func ptQJSONRawKey(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			return s[:i], s[i+1:], true
		}
		if s[i] == '\\' {
			return ptQJSONRawString(s)
		}
	}
	return s, "", false
}

// ptQJSONRawString is parseRawString: the closing quote is the first one
// preceded by an even run of backslashes.
func ptQJSONRawString(s string) (string, string, bool) {
	n := strings.IndexByte(s, '"')
	if n < 0 {
		return s, "", false
	}
	if n == 0 || s[n-1] != '\\' {
		return s[:n], s[n+1:], true
	}
	ss := s
	for {
		i := n - 1
		for i > 0 && s[i-1] == '\\' {
			i--
		}
		if uint(n-i)%2 == 0 {
			return ss[:len(ss)-len(s)+n], s[n+1:], true
		}
		s = s[n+1:]
		n = strings.IndexByte(s, '"')
		if n < 0 {
			return ss, "", false
		}
		if n == 0 || s[n-1] != '\\' {
			return ss[:len(ss)-len(s)+n], s[n+1:], true
		}
	}
}

// ptQJSONRawNumber is parseRawNumber (len(s) > 0).
func ptQJSONRawNumber(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= '0' && ch <= '9' || ch == '.' || ch == '-' || ch == 'e' || ch == 'E' || ch == '+' {
			continue
		}
		if i == 0 || i == 1 && (s[0] == '-' || s[0] == '+') {
			if len(s[i:]) >= 3 {
				if xs := s[i : i+3]; strings.EqualFold(xs, "inf") || strings.EqualFold(xs, "nan") {
					return s[i+3:], true
				}
			}
			return s, false
		}
		return s[i:], true
	}
	return "", true
}

// ptQDropKey is o without key (o itself when key is absent).
func ptQDropKey(o pyx.Dict, key string) pyx.Dict {
	if o == nil {
		return nil
	}
	if _, has := pyx.DictGet(o, key); !has {
		return o
	}
	out := make(pyx.Dict, 0, len(o)-1)
	for _, kv := range o {
		if kv.K != key {
			out = append(out, kv)
		}
	}
	return out
}
