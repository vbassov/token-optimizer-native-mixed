package transcript

// Extraction for transcript_product.scan. Go does the per-line work (tag
// filter, json.loads, the type checks) and emits, per record that matters,
// only the values scan reads; Python replays them through the same logic
// (transcript_product._replay). Every shape outside what that replay covers
// exactly makes the whole file fall back to the Python reader.
//
// Event: [timestamp-or-null, kind-or-null, data, uses]
//   kind "skill_listing":          data = [len(content), skillCount] when
//                                  isInitial is truthy and content is a str,
//                                  else null
//   kind "deferred_tools_delta":   data = [removed, [[first token, len], ...]]
//   kind "mcp_instructions_delta": data = [removed, [[name, len], ...], mismatch]
//   uses: [[tool name, call id or null], ...] for tool_use items whose name
//         starts with "mcp__" (Python applies _server to them)

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pyLen is len(str) of a decoded JSON string. A lone surrogate is one
// stand-in rune here (pyx.CheckLine), so code points equal runes.
func pyLen(v pyx.Val) int64 {
	b, _ := v.StringBytes()
	return int64(utf8.RuneCount(b))
}

// listOrEmpty is `x or []` where scan then iterates or len()s the value:
// only falsy values and lists are reproduced.
func listOrEmpty(v pyx.Val) []pyx.Val {
	if !pyx.Truthy(v) {
		return nil
	}
	if !pyx.IsArr(v) {
		pyx.Fb("non-list attachment field")
	}
	return pyx.Items(v)
}

// removedNames: target.pop(name, None) for each name. Targets only hold
// str keys, so other hashable scalars are no-ops; unhashable values raise.
func removedNames(a pyx.Val) []byte {
	var out [][]byte
	for _, n := range listOrEmpty(pyx.Get(a, "removedNames")) {
		switch pyx.Jkind(n) {
		case '"':
			out = append(out, pyx.JSONStr(pyx.StrVal(n)))
		case '[', '{':
			pyx.Fb("unhashable removed name")
		}
	}
	return pyx.EncodeArr(out)
}

// FirstToken is `value.split(None, 1)[0]`, or "" when value.strip() is empty.
func FirstToken(s string) string {
	s = pyx.StripSpaceLeft(s)
	for i, c := range s {
		if pyx.IsPySpace(c) {
			return s[:i]
		}
	}
	return s
}

func productAttachment(kind string, a pyx.Val) []byte {
	switch kind {
	case "skill_listing":
		c := pyx.Get(a, "content")
		if !pyx.Truthy(pyx.Get(a, "isInitial")) || !pyx.IsStr(c) {
			return pyx.JSONNull
		}
		return pyx.EncodeArr([][]byte{pyx.JSONInt(pyLen(c)), pyx.RawOrNullV(pyx.Get(a, "skillCount"))})
	case "deferred_tools_delta":
		removed := removedNames(a)
		var pairs [][]byte
		for _, v := range listOrEmpty(pyx.Get(a, "addedLines")) {
			if !pyx.IsStr(v) {
				continue
			}
			name := FirstToken(pyx.StrVal(v))
			if strings.HasPrefix(name, "mcp__") {
				pairs = append(pairs, pyx.EncodeArr([][]byte{pyx.JSONStr(name), pyx.JSONInt(pyLen(v))}))
			}
		}
		return pyx.EncodeArr([][]byte{removed, pyx.EncodeArr(pairs)})
	}
	// mcp_instructions_delta
	removed := removedNames(a)
	names := listOrEmpty(pyx.Get(a, "addedNames"))
	values := listOrEmpty(pyx.Get(a, "addedBlocks"))
	var pairs [][]byte
	mismatch := len(names) != len(values)
	if !mismatch {
		for i, n := range names {
			if pyx.IsStr(n) && pyx.IsStr(values[i]) {
				pairs = append(pairs, pyx.EncodeArr([][]byte{pyx.JSONStr(pyx.StrVal(n)), pyx.JSONInt(pyLen(values[i]))}))
			}
		}
	}
	return pyx.EncodeArr([][]byte{removed, pyx.EncodeArr(pairs), pyx.JSONBool(mismatch)})
}

func computeProduct(lines func(func([]byte, pyx.Val) bool)) []byte {
	var events [][]byte
	for line, rec := range lines {
		body := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if bytes.IndexByte(body, '\r') >= 0 {
			pyx.Fb("carriage return") // text mode would split the line
		}
		if !hasProductTag(line) {
			continue
		}
		var att pyx.Val
		if a := pyx.Get(rec, "attachment"); pyx.Truthy(a) {
			if !pyx.IsObj(a) {
				continue // scan skips the whole record
			}
			att = a
		}
		kind := ""
		if k := pyx.Get(att, "type"); pyx.IsStr(k) {
			switch s := pyx.StrVal(k); s {
			case "skill_listing", "deferred_tools_delta", "mcp_instructions_delta":
				kind = s
			}
		}
		var data []byte = pyx.JSONNull
		if kind != "" {
			data = productAttachment(kind, att)
		}
		var uses [][]byte
		if pyx.StrEq(pyx.Get(rec, "type"), "assistant") {
			if msg := pyx.Get(rec, "message"); pyx.IsObj(msg) {
				for _, it := range pyx.Items(pyx.Get(msg, "content")) {
					if !pyx.IsObj(it) || !pyx.StrEq(pyx.Get(it, "type"), "tool_use") {
						continue
					}
					name := pyx.Get(it, "name")
					if !pyx.IsStr(name) || !strings.HasPrefix(pyx.StrVal(name), "mcp__") {
						continue // _server(name) is None: the item is ignored
					}
					id := pyx.Get(it, "id")
					idOut := pyx.JSONNull
					if pyx.Truthy(id) {
						if !pyx.IsStr(id) {
							pyx.Fb("non-string call id")
						}
						idOut = pyx.JSONStr(pyx.StrVal(id))
					}
					uses = append(uses, pyx.EncodeArr([][]byte{pyx.JSONStr(pyx.StrVal(name)), idOut}))
				}
			}
		}
		if kind == "" && len(uses) == 0 {
			continue
		}
		ts := pyx.JSONNull
		if t := pyx.Get(rec, "timestamp"); pyx.IsStr(t) {
			ts = pyx.JSONStr(pyx.StrVal(t))
		}
		k := pyx.JSONNull
		if kind != "" {
			k = pyx.JSONStr(kind)
		}
		events = append(events, pyx.EncodeArr([][]byte{ts, k, data, pyx.EncodeArr(uses)}))
	}
	return pyx.EncodeArr(events)
}
