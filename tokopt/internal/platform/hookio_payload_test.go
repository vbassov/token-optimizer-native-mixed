package platform

import (
	"reflect"
	"strings"
	"testing"
)

// ParsePayloadFrom, fed the members ParseHookPayload accepted, gives what
// ParsePayload gives: duplicate keys, escapes, numbers, nesting, refusals.
func TestParsePayloadFrom(t *testing.T) {
	for _, s := range []string{
		``,
		`{}`,
		` {"a": 1} `,
		`{"a": {"x": 1, "y": [1, 2]}, "a": {"z": 3}}`,
		`{"a": [1], "a": "s", "b": null, "b": false}`,
		`{"k\u00e9y": "v\u00e9", "e": "\ud83d\ude00", "n": [1e400, -0, 12345678901234567890123, 1.50]}`,
		`{"tool_name": "Bash", "tool_input": {"command": "ls"}, "tool_response": {"stdout": "a\r\nb\t\"c\"", "stderr": ""}}`,
		`{"x": "\ud83d"}`,   // a lone surrogate: refused by both
		`{"x": 1} trailing`, // refused by ParseHookPayload
		"{\"x\": \"\xff\"}", // invalid UTF-8
		`{"d": ` + strings.Repeat("[", 300) + strings.Repeat("]", 300) + `}`, // too deep
	} {
		want, wantOK := ParsePayload([]byte(s))
		members, ok := ParseHookPayload([]byte(s))
		if !ok {
			members = nil
		}
		got, gotOK := ParsePayloadFrom([]byte(s), members)
		if gotOK != wantOK || !reflect.DeepEqual(got, want) {
			t.Errorf("%.60q: got %v %v, want %v %v", s, got, gotOK, want, wantOK)
		}
	}
}

func payloadOfSize(n int) []byte {
	body := strings.Repeat(`line of output with \"quotes\" and \\ slashes 0123456789\n`, n/60+1)
	return []byte(`{"session_id": "abc", "transcript_path": "C:\\x\\t.jsonl", "cwd": "C:\\x", "hook_event_name": "PostToolUse", ` +
		`"tool_name": "Bash", "tool_input": {"command": "go test ./...", "description": "run"}, ` +
		`"tool_response": {"stdout": "` + body + `", "stderr": "", "interrupted": false}, "tool_use_id": "toolu_1"}`)
}

// BenchmarkParsePostTool: the PostToolUse parses of a call that is not a
// no-op, before (ParseHookPayload, then ParsePayload) and now
// (ParseHookPayload, then ParsePayloadFrom).
func BenchmarkParsePostTool(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"2KB", 2 << 10}, {"1MB", 1 << 20}} {
		data := payloadOfSize(size.n)
		b.Run(size.name+"/before", func(b *testing.B) {
			for b.Loop() {
				ParseHookPayload(data)
				ParsePayload(data)
			}
		})
		b.Run(size.name+"/after", func(b *testing.B) {
			for b.Loop() {
				m, _ := ParseHookPayload(data)
				ParsePayloadFrom(data, m)
			}
		})
	}
}
