package checkpoint

// prr_rewind.go: does the model still hold a tool result, or did a /rewind drop
// the turn it was in? The transcript only grows, so the dropped rows stay in the
// file: the first row after a rewind (a prompt, or the record of a local command
// such as /model) hangs off a row older than the result, while in a straight
// conversation every later one hangs off the result or something after it.

import (
	"bytes"
	"encoding/json"
	"os"
)

// rewindWindows are the transcript tails searched for the result, smallest
// first. The largest one bounds the cost inside the PreRead deadline.
var rewindWindows = []int64{1 << 20, 4 << 20, 32 << 20}

// jsonKeyValue finds `"key":"value"` (one optional space after the colon).
func jsonKeyValue(data []byte, key, value string) int {
	v, err := json.Marshal(value)
	if err != nil {
		return -1
	}
	at := bytes.Index(data, append([]byte(`"`+key+`":`), v...))
	if at < 0 {
		at = bytes.Index(data, append([]byte(`"`+key+`": `), v...))
	}
	return at
}

// Rewound reports whether a rewind dropped the turn that holds toolUseID's
// result. known=false: the result was not found (or the transcript cannot be
// read), so nothing proves the model still has it.
func Rewound(transcript, toolUseID string) (rewound, known bool) {
	if transcript == "" || toolUseID == "" {
		return false, false
	}
	f, err := os.Open(transcript)
	if err != nil {
		return false, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return false, false
	}
	size := st.Size()
	var data []byte
	at := -1
	for _, window := range rewindWindows {
		n := min(window, size)
		data = make([]byte, n)
		if got, _ := f.ReadAt(data, size-n); int64(got) != n {
			return false, false
		}
		if at = jsonKeyValue(data, "tool_use_id", toolUseID); at >= 0 || n == size {
			break
		}
	}
	if at < 0 {
		return false, false
	}
	tail := data[bytes.LastIndexByte(data[:at], '\n')+1:]
	var held map[string]bool
	for line := range bytes.SplitSeq(tail, []byte("\n")) {
		// A quote inside a prompt's own text is escaped, so these match only keys
		// and values of the row itself.
		if bytes.Contains(line, []byte(`"tool_result"`)) ||
			!bytes.Contains(line, []byte(`"type":"user"`)) && !bytes.Contains(line, []byte(`"type": "user"`)) &&
				!bytes.Contains(line, []byte(`"type":"system"`)) && !bytes.Contains(line, []byte(`"type": "system"`)) {
			continue
		}
		var row struct {
			Type             string  `json:"type"`
			ParentUUID       *string `json:"parentUuid"`
			IsSidechain      bool    `json:"isSidechain"`
			IsCompactSummary bool    `json:"isCompactSummary"`
		}
		if json.Unmarshal(line, &row) != nil || row.Type != "user" && row.Type != "system" || row.IsSidechain || row.IsCompactSummary {
			continue
		}
		if row.ParentUUID == nil {
			if row.Type == "system" {
				continue // a compaction boundary; the reset it triggers is prr_compact.go's
			}
			return true, true // back to the very first prompt
		}
		if held == nil {
			held = rowIDs(tail)
		}
		if !held[*row.ParentUUID] {
			return true, true
		}
	}
	return false, true
}

// rowIDs collects every "uuid" value in data.
func rowIDs(data []byte) map[string]bool {
	ids := map[string]bool{}
	key := []byte(`"uuid":`)
	for {
		i := bytes.Index(data, key)
		if i < 0 {
			return ids
		}
		data = data[i+len(key):]
		rest := bytes.TrimPrefix(data, []byte(" "))
		if len(rest) == 0 || rest[0] != '"' {
			continue
		}
		if end := bytes.IndexByte(rest[1:], '"'); end >= 0 {
			ids[string(rest[1:1+end])] = true
		}
	}
}
