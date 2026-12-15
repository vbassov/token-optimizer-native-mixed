package quality

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func readNoteLines(t *testing.T, path string) []ToolNote {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(b, []byte("\n")) || bytes.Contains(b, []byte("\r")) {
		t.Fatalf("lines must end in a bare \\n: %q", b)
	}
	var out []ToolNote
	for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		var n ToolNote
		if err := json.Unmarshal([]byte(l), &n); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		out = append(out, n)
	}
	return out
}

func TestAppendToolNoteWritesOneLine(t *testing.T) {
	snap := t.TempDir()
	AppendToolNote(snap, "sess-1", ToolNote{ToolUseID: "toolu_a", Kind: "skeleton", Tokens: 1200, TS: 1.5})
	AppendToolNote(snap, "sess-1", ToolNote{ToolUseID: "toolu_b", Kind: "bash_compress", Tokens: 30, Original: "abcd1234abcd1234", TS: 2.5})
	got := readNoteLines(t, filepath.Join(snap, "tool-notes", "sess-1.jsonl"))
	if len(got) != 2 {
		t.Fatalf("want 2 lines, got %d", len(got))
	}
	if got[0] != (ToolNote{ToolUseID: "toolu_a", Kind: "skeleton", Tokens: 1200, TS: 1.5}) {
		t.Fatalf("line 0: %+v", got[0])
	}
	if got[1] != (ToolNote{ToolUseID: "toolu_b", Kind: "bash_compress", Tokens: 30, Original: "abcd1234abcd1234", TS: 2.5}) {
		t.Fatalf("line 1: %+v", got[1])
	}
}

func TestAppendToolNoteCapsFile(t *testing.T) {
	snap := t.TempDir()
	note := ToolNote{ToolUseID: "toolu_" + strings.Repeat("x", 200), Kind: "reread", Tokens: 5, TS: 1}
	one, _ := json.Marshal(note)
	lineLen := int64(len(one) + 1)
	path := ToolNotesPath(snap, "s")
	// Past the cap at least once: the file rotates to .1 and restarts.
	for i := int64(0); i < ToolNotesMaxBytes/lineLen+50; i++ {
		AppendToolNote(snap, "s", note)
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > ToolNotesMaxBytes+lineLen {
			t.Fatalf("file is %d bytes, over cap %d + one line %d", st.Size(), ToolNotesMaxBytes, lineLen)
		}
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("the full file should have rotated to .1: %v", err)
	}
	st, _ := os.Stat(path)
	if st.Size() >= ToolNotesMaxBytes {
		t.Fatalf("file did not restart after rotation: %d", st.Size())
	}
}

func TestAppendToolNoteBadSessionID(t *testing.T) {
	root := t.TempDir()
	snap := filepath.Join(root, "snap")
	AppendToolNote(snap, "../x", ToolNote{ToolUseID: "toolu_a", Kind: "delta", TS: 1})
	AppendToolNote(snap, "", ToolNote{ToolUseID: "toolu_b", Kind: "delta", TS: 1})
	if _, err := os.Stat(filepath.Join(root, "x.jsonl")); err == nil {
		t.Fatal("note escaped the tool-notes dir")
	}
	if _, err := os.Stat(filepath.Join(snap, "x.jsonl")); err == nil {
		t.Fatal("note escaped the tool-notes dir")
	}
	for _, name := range []string{"x.jsonl", "unknown.jsonl"} {
		if got := readNoteLines(t, filepath.Join(snap, "tool-notes", name)); len(got) != 1 {
			t.Fatalf("%s: %d lines", name, len(got))
		}
	}
}

func TestAppendToolNoteUnwritableDir(t *testing.T) {
	snap := t.TempDir()
	if err := os.WriteFile(filepath.Join(snap, "tool-notes"), []byte("a file, not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	AppendToolNote(snap, "s", ToolNote{ToolUseID: "toolu_a", Kind: "skeleton", TS: 1}) // must not panic
	if b, _ := os.ReadFile(filepath.Join(snap, "tool-notes")); string(b) != "a file, not a dir" {
		t.Fatalf("the blocking file was touched: %q", b)
	}
}

func TestRemoveToolNotes(t *testing.T) {
	snap := t.TempDir()
	AppendToolNote(snap, "a", ToolNote{ToolUseID: "t", Kind: "reread", TS: 1})
	AppendToolNote(snap, "b", ToolNote{ToolUseID: "t", Kind: "reread", TS: 1})
	RemoveToolNotes(snap, "a")
	if _, err := os.Stat(ToolNotesPath(snap, "a")); err == nil {
		t.Fatal("a's notes should be gone")
	}
	if _, err := os.Stat(ToolNotesPath(snap, "b")); err != nil {
		t.Fatal("b's notes should stay")
	}
	RemoveAllToolNotes(snap)
	if _, err := os.Stat(ToolNotesPath(snap, "b")); err == nil {
		t.Fatal("all notes should be gone")
	}
	RemoveToolNotes(t.TempDir(), "none") // a missing file is fine
}
