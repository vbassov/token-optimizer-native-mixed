package platform

import (
	"bytes"
	"encoding/json"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PtParsePayload decodes a hook payload read to EOF (hook_io semantics:
// empty -> {}, non-object -> {} with a stderr line, which this port leaves to
// Python).
func PtParsePayload(data []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, len(data) == 0
	}
	if _, ok := ParseHookPayload(data); !ok {
		return nil, false
	}
	if !pyx.PtSurrogatesPaired(data) || pyx.PtDepth(data) > pyx.PtMaxDepth {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}
