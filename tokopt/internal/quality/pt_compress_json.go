package quality

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// JsonDumpsIndent is json.dumps(v, indent=2, ensure_ascii=ea).
func JsonDumpsIndent(v any, ea bool) string {
	var b strings.Builder
	jsonDumpIndentTo(&b, v, ea, 0)
	return b.String()
}

func jsonDumpIndentTo(b *strings.Builder, v any, ea bool, level int) {
	pad := func(n int) { b.WriteByte('\n'); b.WriteString(strings.Repeat("  ", n)) }
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			jsonDumpIndentTo(b, e, ea, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyx.JsonObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyx.JsonDumpStr(b, kv.K, ea)
			b.WriteString(": ")
			jsonDumpIndentTo(b, kv.V, ea, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyx.JsonDumpTo(b, v, ea, false)
	}
}
