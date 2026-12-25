package posttool

// pt_readseen.go: what the model has really been shown of a file. PreRead only
// notes the attempt (its tool_use_id and the file version, in file_reads);
// PostToolUse:Read, which the host runs only for a delivered result, compares
// that result with the file and records the lines it covers in ranges_seen. A
// read that failed, was denied or never came back records nothing, so the next
// one goes through.

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

const (
	readSeenMaxBytes  = 1 << 20 // a larger file is not compared, so its reads always go through
	readSeenMaxRanges = 20

	// ReplEditRefresh marks a file_reads row whose content the model knows
	// through its own edit of a file it had read in full.
	ReplEditRefresh = "edit_refresh"
	// ReplDeltaServed marks a row last answered with a diff: the host is still
	// owed one successful Read.
	ReplDeltaServed = "delta_served"
)

// ptReadSeenJob is one delivered Read to record.
type ptReadSeenJob struct {
	sid, filePath, toolUseID, content string
	start                             int // 1-based line the content begins at
}

// ptReadSeenPlan: nil when the payload proves no delivered text.
func ptReadSeenPlan(in map[string]any) *ptReadSeenJob {
	if tool, _ := in["tool_name"].(string); tool != "Read" {
		return nil
	}
	sid := ""
	for _, k := range []string{"agent_id", "session_id"} {
		if s, _ := in[k].(string); s != "" {
			sid = s
			break
		}
	}
	id, _ := in["tool_use_id"].(string)
	ti, _ := in["tool_input"].(map[string]any)
	raw, _ := ti["file_path"].(string)
	if id == "" || raw == "" || !store.PtSessionIDOK(sid) {
		return nil
	}
	j := &ptReadSeenJob{sid: sid, toolUseID: id, start: 1}
	if n, ok := ptPyIntOf(ti["offset"]); ok && n > 1 {
		j.start = n
	}
	switch resp := in["tool_response"].(type) {
	case string:
		j.content = resp
	case map[string]any:
		for _, k := range []string{"error", "is_error", "isError", "interrupted"} {
			if pyx.PyTruthy(resp[k]) {
				return nil
			}
		}
		file, _ := resp["file"].(map[string]any)
		j.content, _ = file["content"].(string)
		if n, ok := ptPyIntOf(file["startLine"]); ok && n >= 1 {
			j.start = n
		}
	}
	if j.content == "" {
		return nil
	}
	path, ok := platform.ResolveExisting(raw)
	if !ok {
		return nil
	}
	j.filePath = path
	return j
}

func normText(s string) string {
	s = strings.ReplaceAll(strings.TrimPrefix(s, "\ufeff"), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// deliveredRange is the file range that shown, starting at line start, covers:
// [0,0] the whole file, [n,0] from line n to the end, [n,m] m lines. ok=false
// when shown is not that part of the file.
func deliveredRange(text, shown string, start int) (r [2]int64, ok bool) {
	file, got := strings.Split(normText(text), "\n"), strings.Split(normText(shown), "\n")
	if start < 1 || start-1+len(got) > len(file) {
		return r, false
	}
	for i, line := range got {
		if file[start-1+i] != line {
			return r, false
		}
	}
	end := start - 1 + len(got)
	// The host may leave out the empty "line" after the final newline.
	toEnd := end == len(file) || end == len(file)-1 && file[end] == ""
	switch {
	case toEnd && start == 1:
		return [2]int64{0, 0}, true
	case toEnd:
		return [2]int64{int64(start), 0}, true
	}
	return [2]int64{int64(start), int64(len(got))}, true
}

func (j *ptReadSeenJob) run(r *quality.PtRun) {
	if j == nil {
		return
	}
	st, err := os.Stat(j.filePath)
	if err != nil || !st.Mode().IsRegular() || st.Size() > readSeenMaxBytes {
		return
	}
	text, fst, ok := TextRead(j.filePath)
	if !ok || fst.Size() != st.Size() || !fst.ModTime().Equal(st.ModTime()) {
		return
	}
	got, ok := deliveredRange(text, j.content, j.start)
	if !ok {
		return
	}
	s := store.NewPtStore(r.Snap, j.sid)
	defer s.Close()
	db, err := s.Connect()
	if err != nil {
		return
	}
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		_ = db.Rollback()
		return
	}
	// Only the row this very call left, for this very version: a later attempt, an
	// edit or a context reset in between changed or removed it.
	const where = " WHERE file_path = ? AND last_tool_use_id = ? AND mtime_ns = ? AND size_bytes = ?"
	key := []any{j.filePath, j.toolUseID, st.ModTime().UnixNano(), st.Size()}
	row, err := db.QueryRow("SELECT ranges_seen FROM file_reads"+where, key...)
	if err != nil || row == nil {
		_ = db.Rollback()
		return
	}
	seen, _ := row[0].(string)
	if _, err := db.Exec("UPDATE file_reads SET ranges_seen = ?"+where, append([]any{addRange(seen, got)}, key...)...); err != nil {
		_ = db.Rollback()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
	}
}

// addRange adds r to a stored ranges_seen value.
func addRange(seen string, r [2]int64) string {
	var ranges [][2]int64
	if json.Unmarshal([]byte(seen), &ranges) != nil {
		ranges = nil
	}
	whole := [2]int64{}
	if r == whole {
		return "[[0, 0]]"
	}
	for _, have := range ranges {
		if have == whole || have == r {
			return seen
		}
	}
	ranges = append(ranges, r)
	if len(ranges) > readSeenMaxRanges {
		ranges = ranges[len(ranges)-readSeenMaxRanges:]
	}
	list := make([]any, len(ranges))
	for i, x := range ranges {
		list[i] = []any{x[0], x[1]}
	}
	return pyx.Dumps(list, true, false)
}

// ---- the model's own edit as a baseline -------------------------------------------

// editExplains reports whether the edit in input turns before into after: a
// formatter that ran in between changed lines the model never saw, and then the
// file on disk is no baseline for a later diff.
func editExplains(tool string, input map[string]any, before, after string) bool {
	before, after = normText(before), normText(after)
	if tool == "Write" {
		content, ok := input["content"].(string)
		return ok && normText(content) == after
	}
	edits := []any{input}
	switch tool {
	case "Edit":
	case "MultiEdit":
		edits, _ = input["edits"].([]any)
	default:
		return false
	}
	if len(edits) == 0 {
		return false
	}
	texts := map[string]bool{before: true}
	for _, e := range edits {
		m, _ := e.(map[string]any)
		from, ok1 := m["old_string"].(string)
		to, ok2 := m["new_string"].(string)
		if !ok1 || !ok2 {
			return false
		}
		from, to = normText(from), normText(to)
		count := 1
		if all, _ := m["replace_all"].(bool); all {
			count = -1
		}
		next := map[string]bool{}
		for t := range texts {
			switch {
			case from == "":
				next[to] = true
			case strings.Contains(t, from):
				next[strings.Replace(t, from, to, count)] = true
				if to == "" && !strings.HasSuffix(from, "\n") { // the host drops the emptied line too
					next[strings.Replace(t, from+"\n", to, count)] = true
				}
			}
		}
		if texts = next; len(texts) == 0 || len(texts) > 8 {
			return false
		}
	}
	return texts[after]
}

// seenWhole reports whether a stored ranges_seen value holds the whole file.
func seenWhole(v any) bool {
	s, _ := v.(string)
	var ranges [][2]int64
	if json.Unmarshal([]byte(s), &ranges) != nil {
		return false
	}
	for _, r := range ranges {
		if r == ([2]int64{}) {
			return true
		}
	}
	return false
}
