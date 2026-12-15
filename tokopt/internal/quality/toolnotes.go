package quality

// toolnotes.go: <snap>/tool-notes/<session>.jsonl, one JSON line per tool call
// Token Optimizer changed (a Read trimmed to a skeleton, a re-read served from
// the cache, a delta, compressed Bash output). The desktop app mod reads the
// file to draw a note under the matching tool row (matched by tool_use_id).
//
// The writers are hooks, so nothing here may fail the caller: every error is
// swallowed. The file rotates at ToolNotesMaxBytes (platform.AppendLog renames
// it to <name>.1 once it is at or past the cap), so it stays at most one line
// past the cap.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// ToolNotesMaxBytes is the size at which a session's notes file rotates.
const ToolNotesMaxBytes = 512 * 1024

// ToolNote kinds.
const (
	ToolNoteSkeleton     = "skeleton"
	ToolNoteReread       = "reread"
	ToolNoteDelta        = "delta"
	ToolNoteBashCompress = "bash_compress"
)

// ToolNote is one line of the notes file.
type ToolNote struct {
	ToolUseID string  `json:"tool_use_id"`
	Kind      string  `json:"kind"`     // "skeleton" | "reread" | "delta" | "bash_compress"
	Tokens    int64   `json:"tokens"`   // tokens kept out of context, 0 when unknown
	Original  string  `json:"original"` // archive key for `tokopt expand`, "" when none
	TS        float64 `json:"ts"`
}

// toolNotesSafeID keeps [a-zA-Z0-9_-] of the session id ("unknown" when none
// is left), as the read-cache decisions log does.
func toolNotesSafeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// ToolNotesPath is <snap>/tool-notes/<safe session id>.jsonl.
func ToolNotesPath(snap, sessionID string) string {
	return filepath.Join(snap, "tool-notes", toolNotesSafeID(sessionID)+".jsonl")
}

// AppendToolNote appends n to the session's notes file. It never fails the
// caller: a note that cannot be written is dropped. A zero TS is stamped now.
func AppendToolNote(snap, sessionID string, n ToolNote) {
	if snap == "" || n.ToolUseID == "" {
		return
	}
	if n.TS == 0 {
		n.TS = platform.Now()
	}
	line, err := json.Marshal(n)
	if err != nil {
		return
	}
	path := ToolNotesPath(snap, sessionID)
	if err := store.MkdirLeafMode(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = platform.AppendLog(path, append(line, '\n'), 0o600, ToolNotesMaxBytes)
}

// RemoveToolNotes deletes a session's notes file and its rotated copy.
func RemoveToolNotes(snap, sessionID string) {
	path := ToolNotesPath(snap, sessionID)
	_ = os.Remove(path)
	_ = os.Remove(path + ".1")
}

// RemoveAllToolNotes deletes every notes file (and rotated copy).
func RemoveAllToolNotes(snap string) {
	dir := filepath.Join(snap, "tool-notes")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.1") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
