package preread

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// readSession drives both Read hooks the way the host does. Mode "block" denies
// every re-read the ledger calls covered, so a deny shows what it believes.
type readSession struct {
	t          *testing.T
	file       string
	transcript string
	n          int
	last       string // uuid of the newest transcript row
}

func newReadSession(t *testing.T, content string) *readSession {
	home, _ := testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = filepath.Join(home, "plugin")
	t.Setenv("TOKEN_OPTIMIZER_READ_CACHE_MODE", "block")
	t.Setenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS", "0") // no deadline: a loaded machine must not end the test
	s := &readSession{t: t, file: filepath.Join(home, "notes.txt"), transcript: filepath.Join(home, "t.jsonl")}
	testkit.WriteFile(t, s.file, content)
	s.row("user", "null", `"message":{"role":"user","content":"start"}`)
	return s
}

func (s *readSession) row(typ, parent, rest string) string {
	s.t.Helper()
	s.n++
	id := fmt.Sprintf("row-%d", s.n)
	f, err := os.OpenFile(s.transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	if parent == "" {
		parent = `"` + s.last + `"`
	}
	fmt.Fprintf(f, `{"parentUuid":%s,"isSidechain":false,"type":"%s","uuid":"%s",%s}`+"\n", parent, typ, id, rest)
	s.last = id
	return id
}

func (s *readSession) payload(event, id string, input, response any) []byte {
	b, err := json.Marshal(map[string]any{"hook_event_name": event, "session_id": "sess-1", "transcript_path": s.transcript,
		"tool_name": "Read", "tool_use_id": id, "tool_input": input, "tool_response": response})
	if err != nil {
		s.t.Fatal(err)
	}
	return b
}

// ask is PreToolUse:Read; it returns the answer ("" = the read goes through).
func (s *readSession) ask(id string, offset, limit int) string {
	s.t.Helper()
	var out, errw bytes.Buffer
	in := map[string]any{"file_path": s.file}
	if offset > 0 {
		in["offset"] = offset
	}
	if limit > 0 {
		in["limit"] = limit
	}
	if !prrNativeTo(s.payload("PreToolUse", id, in, nil), time.Now(), &out, &errw) {
		s.t.Fatalf("read %s was handed off", id)
	}
	return out.String()
}

// result is PostToolUse for a delivered text beginning at line start.
func (s *readSession) result(id, text string, start int) {
	s.t.Helper()
	s.post(s.payload("PostToolUse", id, map[string]any{"file_path": s.file},
		map[string]any{"type": "text", "file": map[string]any{"filePath": s.file, "content": text, "startLine": start}}))
	s.row("user", "", `"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+id+`","content":"x"}]}`)
}

func (s *readSession) post(payload []byte) {
	s.t.Helper()
	p := filepath.Join(s.t.TempDir(), "in.json")
	testkit.WriteFile(s.t, p, string(payload))
	f, err := os.Open(p)
	if err != nil {
		s.t.Fatal(err)
	}
	defer f.Close()
	saved := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = saved }()
	testkit.Capture(s.t, func() { posttool.RunPostTool(settings.HookPlan{}) })
}

func (s *readSession) edit(old, repl, after string) {
	s.t.Helper()
	s.write(after)
	b, _ := json.Marshal(map[string]any{"hook_event_name": "PostToolUse", "session_id": "sess-1", "tool_name": "Edit", "tool_use_id": "edit",
		"tool_input": map[string]any{"file_path": s.file, "old_string": old, "new_string": repl}, "tool_response": map[string]any{}})
	s.post(b)
	s.row("user", "", `"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"edit","content":"x"}]}`)
}

// write changes the file, always with a new mtime.
func (s *readSession) write(content string) {
	s.t.Helper()
	testkit.WriteFile(s.t, s.file, content)
	s.n++
	at := time.Now().Add(time.Duration(s.n) * time.Second)
	if err := os.Chtimes(s.file, at, at); err != nil {
		s.t.Fatal(err)
	}
}

func manyLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "line %d of a plain text file\n", i+1)
	}
	return b.String()
}

func wantAllowed(t *testing.T, what, out string) {
	t.Helper()
	if out != "" {
		t.Fatalf("%s was answered instead of read: %s", what, out)
	}
}

func wantDenied(t *testing.T, what, out string) {
	t.Helper()
	if !strings.Contains(out, `"deny"`) {
		t.Fatalf("%s went through: %q", what, out)
	}
}

func TestOnlyADeliveredReadCountsAsSeen(t *testing.T) {
	text := manyLines(60)
	s := newReadSession(t, text)
	wantAllowed(t, "first read", s.ask("toolu_1", 0, 0))
	wantAllowed(t, "retry of a read that never came back", s.ask("toolu_2", 0, 0))
	s.result("toolu_1", text, 1) // a result that is not the last attempt's proves nothing
	wantAllowed(t, "retry after a stale result", s.ask("toolu_3", 0, 0))
	s.result("toolu_3", text, 1)
	wantDenied(t, "re-read of a delivered file", s.ask("toolu_4", 0, 0))
	wantAllowed(t, "a slice of a file seen whole", s.ask("toolu_5", 10, 5))
}

func TestPartOfAFileIsNotTheFile(t *testing.T) {
	text := manyLines(60)
	s := newReadSession(t, text)
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", strings.Join(strings.SplitAfter(text, "\n")[:20], ""), 1) // the host cut it
	wantAllowed(t, "whole read after a cut one", s.ask("toolu_2", 0, 0))
	s.result("toolu_2", strings.Replace(text, "line 7 ", "line X ", 1), 1)
	wantAllowed(t, "whole read after other content", s.ask("toolu_3", 0, 0))
}

func TestReadAfterOwnEditGoesThrough(t *testing.T) {
	text := manyLines(60)
	s := newReadSession(t, text)
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", text, 1)
	s.edit("line 7 of", "row 7 of", strings.Replace(text, "line 7 of", "row 7 of", 1))
	wantAllowed(t, "read after an edit", s.ask("toolu_2", 0, 0))
}

func TestDiffOnlyAgainstContentTheModelHas(t *testing.T) {
	text := manyLines(200)
	edited := strings.Replace(text, "line 7 of", "row 7 of", 1)

	s := newReadSession(t, text)
	s.ask("toolu_1", 0, 0) // never delivered
	s.write(edited)
	wantAllowed(t, "changed file never seen", s.ask("toolu_2", 0, 0))

	s = newReadSession(t, text)
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", text, 1)
	s.edit("line 7 of", "row 7 of", edited)
	s.write(strings.Replace(edited, "line 90 of", "row 90 of", 1))
	out := s.ask("toolu_2", 0, 0)
	wantDenied(t, "file changed after the model's own edit", out)
	if !strings.Contains(out, "row 90 of") {
		t.Fatalf("the diff lacks the change: %s", out)
	}
	wantAllowed(t, "the full read owed after a diff", s.ask("toolu_3", 0, 0))
	wantAllowed(t, "its retry", s.ask("toolu_4", 0, 0))

	// A formatter changed line 8 in the same step: the model never saw that.
	s = newReadSession(t, text)
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", text, 1)
	s.edit("line 7 of", "row 7 of", strings.Replace(edited, "line 8 of", "Line 8 of", 1))
	s.write(strings.Replace(edited, "line 90 of", "row 90 of", 1))
	wantAllowed(t, "file a formatter touched", s.ask("toolu_2", 0, 0))
}

func TestReadDroppedByARewindIsNotSeen(t *testing.T) {
	text := manyLines(60)
	s := newReadSession(t, text)
	first := s.last
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", text, 1)
	s.row("user", "", `"message":{"role":"user","content":"go on"}`)
	wantDenied(t, "re-read in a straight conversation", s.ask("toolu_2", 0, 0))
	s.row("user", "", `"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","is_error":true}]}`)
	s.row("user", `"`+first+`"`, `"message":{"role":"user","content":"another way"}`)
	wantAllowed(t, "read after the rewind", s.ask("toolu_3", 0, 0))
	s.result("toolu_3", text, 1)
	wantDenied(t, "re-read after it", s.ask("toolu_4", 0, 0))
}

// A local command typed right after the rewind is the row that hangs off the old
// one; the prompt after it looks like a straight conversation.
func TestRewindFollowedByALocalCommand(t *testing.T) {
	for name, row := range map[string][2]string{
		"meta row":   {"user", `"isMeta":true,"message":{"role":"user","content":"caveat"}`},
		"system row": {"system", `"subtype":"local_command","content":"/model"`},
	} {
		text := manyLines(60)
		s := newReadSession(t, text)
		first := s.last
		s.ask("toolu_1", 0, 0)
		s.result("toolu_1", text, 1)
		s.row(row[0], "", row[1])
		wantDenied(t, name+": re-read in a straight conversation", s.ask("toolu_2", 0, 0))
		s.row("user", "", `"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","is_error":true}]}`)
		s.row(row[0], `"`+first+`"`, row[1])
		s.row("user", "", `"message":{"role":"user","content":"another way"}`)
		wantAllowed(t, name+": read after the rewind", s.ask("toolu_3", 0, 0))
	}
}

// The rewind drops the edit and keeps the read before it: the edited text is no
// baseline for a diff any more.
func TestEditDroppedByARewindIsNoBaseline(t *testing.T) {
	text := manyLines(200)
	edited := strings.Replace(text, "line 7 of", "row 7 of", 1)
	s := newReadSession(t, text)
	s.ask("toolu_1", 0, 0)
	s.result("toolu_1", text, 1)
	read := s.last
	s.edit("line 7 of", "row 7 of", edited)
	s.row("user", `"`+read+`"`, `"message":{"role":"user","content":"another way"}`)
	s.write(strings.Replace(edited, "line 90 of", "row 90 of", 1))
	wantAllowed(t, "read after the edit was rewound", s.ask("toolu_2", 0, 0))
}
