package platform

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// ParseHookPayload is hook_io.read_stdin_hook_input's parse, for payloads
// this port reads exactly as json.loads would: ok=false otherwise (and for a
// non-object, where Python warns on stderr).
func ParseHookPayload(data []byte) (map[string]json.RawMessage, bool) {
	if len(data) == 0 {
		return map[string]json.RawMessage{}, true // `if not data: return {}`
	}
	if !utf8.Valid(data) {
		return nil, false
	}
	if t := bytes.TrimLeft(data, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}
