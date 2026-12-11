package main

// pt_compress_json.go: bash_compress slice 5e, the json and docker_output
// handlers of bash_compress.compress(), with an order-preserving port of
// json.loads (duplicate keys keep their first position and take the last
// value; NaN/Infinity literals; arbitrary-size ints) and json.dumps with
// indent=2.

import (
	"fmt"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// jsonDumpsIndent is json.dumps(v, indent=2, ensure_ascii=ea).
func jsonDumpsIndent(v any, ea bool) string {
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

func headRunes(s string, n int) string {
	if pyx.RuneLen(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

// ptCompressJSON is bash_compress._compress_json; ok=false when this port
// is not sure.
func ptCompressJSON(output string) (string, bool) {
	stripped := pyx.StripSpace(output)
	if pyx.RuneLen(stripped) < 500 || !(strings.HasPrefix(stripped, "[") || strings.HasPrefix(stripped, "{")) {
		return output, true
	}
	data, err := pyx.JsonLoads(headRunes(stripped, 500_000))
	if err == pyx.ErrPyJSONUnsure {
		return "", false
	}
	if err != nil {
		return output, true
	}
	switch x := data.(type) {
	case []any:
		var rows []pyx.JsonObj
		for _, r := range x {
			if o, ok := r.(pyx.JsonObj); ok {
				rows = append(rows, o)
			}
		}
		if len(rows) >= max(3, int(float64(len(x))*0.8)) {
			var cols []string
			seen := map[string]bool{}
			for _, row := range rows {
				for _, kv := range row {
					if !seen[kv.K] {
						seen[kv.K] = true
						cols = append(cols, kv.K)
					}
				}
			}
			if len(cols) > 0 && len(cols) <= 40 {
				cell := func(v any) string {
					s, ok := v.(string)
					if !ok {
						s = pyx.JsonDumps(v, false, false)
					}
					s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\t", " ")
					if pyx.RuneLen(s) > 100 {
						return string([]rune(s)[:100]) + "…"
					}
					return s
				}
				lines := []string{fmt.Sprintf("JSON array (%d items), columnar (schema-stripped, values preserved):", len(x)),
					"cols: " + strings.Join(cols, ", ")}
				for _, r := range x {
					o, ok := r.(pyx.JsonObj)
					if !ok {
						lines = append(lines, "- "+cell(r))
						continue
					}
					cells := make([]string, len(cols))
					for i, c := range cols {
						var v any = ""
						for _, kv := range o {
							if kv.K == c {
								v = kv.V
								break
							}
						}
						cells[i] = cell(v)
					}
					lines = append(lines, "- "+strings.Join(cells, " | "))
				}
				result := strings.Join(lines, "\n")
				if pyx.RuneLen(result) <= 8192 && float64(pyx.RuneLen(result)) < float64(pyx.RuneLen(stripped))*(1.0-0.40) {
					return result, true
				}
			}
		}
		if len(x) > 20 {
			first := headRunes(jsonDumpsIndent(x[0], false), 500)
			return fmt.Sprintf("JSON array (%d items), first:\n%s\n... (%d more items)", len(x), first, len(x)-1), true
		}
		return output, true
	case pyx.JsonObj:
		keys := make([]string, 0, min(50, len(x)))
		for _, kv := range x[:min(50, len(x))] {
			keys = append(keys, kv.K)
		}
		result := fmt.Sprintf("JSON object (%d keys): %s", len(x), strings.Join(keys, ", "))
		if float64(pyx.RuneLen(result)) < float64(pyx.RuneLen(stripped))*0.9 {
			return result, true
		}
	}
	return output, true
}

// ptCompressDockerOutput is bash_compress._compress_docker_output; ok=false
// when this port is not sure.
func ptCompressDockerOutput(output string) (string, bool) {
	stripped := pyx.StripSpace(output)
	if strings.HasPrefix(stripped, "[") || strings.HasPrefix(stripped, "{") {
		data, err := pyx.JsonLoads(headRunes(stripped, 200_000))
		if err == pyx.ErrPyJSONUnsure {
			return "", false
		}
		if err == nil {
			switch x := data.(type) {
			case []any:
				if len(x) > 0 {
					first := headRunes(jsonDumpsIndent(x[0], true), 500)
					return fmt.Sprintf("[%d items, first:\n%s\n...]", len(x), first), true
				}
			case pyx.JsonObj:
				keys := make([]string, 0, min(10, len(x)))
				for _, kv := range x[:min(10, len(x))] {
					keys = append(keys, kv.K)
				}
				return fmt.Sprintf("Object with %d keys: %s", len(x), strings.Join(keys, ", ")), true
			}
		}
	}
	return ptCompressLogs(output), true
}
