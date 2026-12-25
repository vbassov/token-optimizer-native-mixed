package posttool

// pt_archive_check.go: when a shortened result may stand in for the original.
// The model sees original text; the copy on disk is redacted. So the copy must
// read back, and a line the redaction changed must still be on screen: nobody
// could recover it otherwise.

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptArchiveReadsBack reports whether the entry at path holds response.
func ptArchiveReadsBack(path, response string) bool {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var entry struct {
		Response *string `json:"response"`
	}
	return json.Unmarshal(raw, &entry) == nil && entry.Response != nil && *entry.Response == response
}

// ptHidesRedacted reports whether shown leaves out a line of raw that its
// stored copy safe does not hold as it was.
func ptHidesRedacted(raw, safe, shown string) bool {
	if raw == safe {
		return false
	}
	before, after := strings.Split(raw, "\n"), strings.Split(safe, "\n")
	if len(before) != len(after) {
		return true
	}
	visible := ptLineSet(shown)
	for i, line := range before {
		if line != after[i] && !visible[line] && !visible[pyx.StripSpace(ptStripANSI(line))] {
			return true
		}
	}
	return false
}

// ptMCPSingleText is the one text an MCP result consists of. ok=false for
// anything a plain string cannot stand for: structured content, several blocks,
// annotations, a cursor, an error.
func ptMCPSingleText(in map[string]any) (string, bool) {
	for _, k := range []string{"isError", "is_error", "error", "tool_error", "tool_response_error"} {
		if pyx.PyTruthy(in[k]) {
			return "", false
		}
	}
	for _, k := range []string{"structuredContent", "cursor", "nextCursor"} {
		if _, present := in[k]; present {
			return "", false
		}
	}
	only := func(m map[string]any, keys ...string) bool {
		for k := range m {
			if !ptIn(k, keys...) {
				return false
			}
		}
		return true
	}
	v := in["tool_response"]
	if m, ok := v.(map[string]any); ok {
		if content, present := m["content"]; present {
			if !only(m, "content", "isError", "is_error") || pyx.PyTruthy(m["isError"]) || pyx.PyTruthy(m["is_error"]) {
				return "", false
			}
			v = content
		}
	}
	if list, ok := v.([]any); ok && len(list) == 1 {
		v = list[0]
	}
	if m, ok := v.(map[string]any); ok {
		if typ, present := m["type"]; !only(m, "type", "text") || present && typ != "text" {
			return "", false
		}
		v = m["text"]
	}
	s, ok := v.(string)
	return s, ok && !strings.Contains(s, "\x00")
}
