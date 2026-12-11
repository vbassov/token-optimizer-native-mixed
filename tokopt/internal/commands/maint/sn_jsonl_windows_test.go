package maint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
	"golang.org/x/sys/windows"
)

// snToolResult is a user record holding one tool_result block.
func snToolResult(id, content string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "user",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": content},
		}},
	})
	return string(b)
}

func snReminder(text string) string {
	b, _ := json.Marshal(map[string]any{"type": "system", "message": "<system-reminder>" + text + "</system-reminder>"})
	return string(b)
}

const snAssistantLine = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}`

// snTranscript writes lines (LF terminated) under <claude>/projects/p/s.jsonl.
func snTranscript(t *testing.T, claudeDir string, lines []string) string {
	t.Helper()
	p := filepath.Join(claudeDir, "projects", "p", "sess-0001.jsonl")
	testkit.SnWrite(t, p, strings.Join(lines, "\n")+"\n")
	return p
}

func TestSnJsonlTrim(t *testing.T) {
	big := strings.Repeat("x", 5000)
	small := "tiny"
	lines := []string{
		snAssistantLine,
		snToolResult("toolu_big", big),
		"this line is not json",
		snToolResult("toolu_small", small),
	}

	t.Run("dry run changes nothing", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		before, _ := testkit.SnRead(t, p)
		var code int
		out, _ := testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{p}) })
		if code != 0 {
			t.Fatalf("exit %d, out %q", code, out)
		}
		if !strings.Contains(out, "(DRY RUN)") || !strings.Contains(out, "Trimmable tool results: 1") {
			t.Errorf("unexpected output: %s", out)
		}
		after, _ := testkit.SnRead(t, p)
		if after != before {
			t.Error("dry run rewrote the transcript")
		}
		if m := testkit.SnGlob(t, p+".*.bak"); len(m) != 0 {
			t.Errorf("dry run made a backup: %v", m)
		}
		if _, ok := testkit.SnRead(t, strings.ReplaceAll(p, ".jsonl", ".trimmed.jsonl")); ok {
			t.Error("dry run wrote a sidecar")
		}
	})

	t.Run("apply keeps a backup and a sidecar and trims only big results", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		before, _ := testkit.SnRead(t, p)
		var code int
		out, _ := testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{p, "--apply"}) })
		if code != 0 {
			t.Fatalf("exit %d, out %q", code, out)
		}
		baks := testkit.SnGlob(t, p+".*.bak")
		if len(baks) != 1 {
			t.Fatalf("want 1 backup, got %v", baks)
		}
		if got, _ := testkit.SnRead(t, baks[0]); got != before {
			t.Error("backup is not a byte copy of the original")
		}
		after, _ := testkit.SnRead(t, p)
		got := testkit.SnLines(after)
		if len(got) != len(lines) {
			t.Fatalf("line count %d -> %d", len(lines), len(got))
		}
		for _, i := range []int{0, 2, 3} {
			if got[i] != lines[i] {
				t.Errorf("line %d changed: %q -> %q", i, lines[i], got[i])
			}
		}
		var rec struct {
			Message struct {
				Content []struct {
					ToolUseID string `json:"tool_use_id"`
					Content   string `json:"content"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(got[1]), &rec); err != nil {
			t.Fatalf("trimmed line is not JSON: %v", err)
		}
		if c := rec.Message.Content[0]; c.ToolUseID != "toolu_big" || !strings.HasPrefix(c.Content, "[trimmed - 5000 chars") {
			t.Errorf("trimmed block: %+v", c)
		}
		side, ok := testkit.SnRead(t, strings.ReplaceAll(p, ".jsonl", ".trimmed.jsonl"))
		if !ok {
			t.Fatal("no sidecar")
		}
		if !strings.Contains(side, big) || !strings.Contains(side, `"record_index": 1`) {
			t.Errorf("sidecar does not hold the original content: %.200s", side)
		}
		if tmps := testkit.SnGlob(t, filepath.Join(filepath.Dir(p), "tmp*.jsonl")); len(tmps) != 0 {
			t.Errorf("leftover temp files: %v", tmps)
		}
	})

	t.Run("threshold flag", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		var code int
		out, _ := testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{p, "--threshold", "2"}) })
		if code != 0 || !strings.Contains(out, "Trimmable tool results: 2") {
			t.Errorf("exit %d, out %s", code, out)
		}
		out, _ = testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{p, "--threshold", "abc"}) })
		if code != 1 || !strings.Contains(out, "Invalid --threshold value: abc") {
			t.Errorf("bad threshold: exit %d, out %s", code, out)
		}
	})

	t.Run("nothing over the threshold writes nothing even with apply", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, []string{snAssistantLine, snToolResult("a", small)})
		before, _ := testkit.SnRead(t, p)
		out, _ := testkit.SnCapture(t, func() { RunJsonlTrim([]string{p, "--apply"}) })
		if !strings.Contains(out, "Nothing to trim") {
			t.Errorf("out: %s", out)
		}
		if after, _ := testkit.SnRead(t, p); after != before {
			t.Error("file changed")
		}
		if m := testkit.SnGlob(t, p+".*.bak"); len(m) != 0 {
			t.Errorf("backup without a change: %v", m)
		}
	})

	t.Run("unknown session never creates files", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		var code int
		out, _ := testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{"no-such-session", "--apply"}) })
		if code != 0 || !strings.Contains(out, "Session 'no-such-session' not found.") {
			t.Errorf("exit %d, out %s", code, out)
		}
		if m := testkit.SnGlob(t, filepath.Join(claudeDir, "projects", "*")); len(m) != 0 {
			t.Errorf("created %v", m)
		}
	})

	t.Run("session id resolves under projects", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		var code int
		out, _ := testkit.SnCapture(t, func() { code = RunJsonlTrim([]string{"sess-0001"}) })
		if code != 0 || !strings.Contains(out, "Trimmable tool results: 1") || !strings.Contains(out, p) {
			t.Errorf("exit %d, out %s", code, out)
		}
	})
}

// The sidecar path is the whole transcript path with every ".jsonl" replaced,
// so a ".jsonl" in a folder name points the sidecar into a folder that does not
// exist. The sidecar is written before the transcript is replaced, so that
// failure leaves the transcript untouched and "Original file is unchanged" is
// true.
func TestSnJsonlTrimSidecarFailureLeavesTranscriptUnchanged(t *testing.T) {
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	big := strings.Repeat("x", 5000)
	p := filepath.Join(claudeDir, "projects", "p.jsonl.d", "sess-0001.jsonl")
	testkit.SnWrite(t, p, snToolResult("toolu_big", big)+"\n")
	before, _ := testkit.SnRead(t, p)
	out, _ := testkit.SnCapture(t, func() { RunJsonlTrim([]string{p, "--apply"}) })
	if !strings.Contains(out, "Trim failed") || !strings.Contains(out, "Original file is unchanged") {
		t.Fatalf("expected the failure report, got:\n%s", out)
	}
	if after, _ := testkit.SnRead(t, p); after != before {
		t.Errorf("the command says the original is unchanged, but it was rewritten:\n%s", out)
	}
	baks := testkit.SnGlob(t, p+".*.bak")
	if len(baks) != 1 {
		t.Fatalf("want 1 backup, got %v", baks)
	}
	if got, _ := testkit.SnRead(t, baks[0]); got != before {
		t.Error("backup is not a byte copy of the original")
	}
	if tmps := testkit.SnGlob(t, filepath.Join(filepath.Dir(p), "tmp*.jsonl")); len(tmps) != 0 {
		t.Errorf("leftover temp files: %v", tmps)
	}
}

// A replace that fails (the transcript is held open without delete sharing)
// leaves the transcript and the backup as they were, and no new sidecar.
func TestSnJsonlTrimReplaceFailureLeavesTranscriptAndBackupIntact(t *testing.T) {
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	big := strings.Repeat("x", 5000)
	p := snTranscript(t, claudeDir, []string{snToolResult("toolu_big", big)})
	before, _ := testkit.SnRead(t, p)
	held, err := os.Open(p) // Go opens without FILE_SHARE_DELETE: the rename over it is refused
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	out, _ := testkit.SnCapture(t, func() { RunJsonlTrim([]string{p, "--apply"}) })
	if strings.Contains(out, "Trimmed ") {
		t.Skip("the replace was not refused on this machine")
	}
	if !strings.Contains(out, "Trim failed") || !strings.Contains(out, "Original file is unchanged") {
		t.Fatalf("expected the failure report, got:\n%s", out)
	}
	if after, _ := testkit.SnRead(t, p); after != before {
		t.Errorf("the transcript changed although the replace failed:\n%s", out)
	}
	baks := testkit.SnGlob(t, p+".*.bak")
	if len(baks) != 1 {
		t.Fatalf("want 1 backup, got %v", baks)
	}
	if got, _ := testkit.SnRead(t, baks[0]); got != before {
		t.Error("backup is not a byte copy of the original")
	}
	if _, ok := testkit.SnRead(t, strings.ReplaceAll(p, ".jsonl", ".trimmed.jsonl")); ok {
		t.Error("a sidecar was left behind")
	}
	if tmps := testkit.SnGlob(t, filepath.Join(filepath.Dir(p), "tmp*.jsonl")); len(tmps) != 0 {
		t.Errorf("leftover temp files: %v", tmps)
	}
}

// A sidecar from an earlier trim that exists but cannot be read (another
// process holds it without read sharing) could not be restored after a failed
// write, so the trim writes nothing: transcript and sidecar stay as they were.
func TestSnJsonlTrimUnreadablePriorSidecarWritesNothing(t *testing.T) {
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	big := strings.Repeat("x", 5000)
	p := snTranscript(t, claudeDir, []string{snToolResult("toolu_big", big)})
	before, _ := testkit.SnRead(t, p)
	sidecar := strings.ReplaceAll(p, ".jsonl", ".trimmed.jsonl")
	const priorSide = `{"record_index": 0, "tool_use_id": "earlier"}` + "\n"
	testkit.SnWrite(t, sidecar, priorSide)
	name, err := windows.UTF16PtrFromString(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	// Held with no read sharing: a read is refused, a write or delete is not.
	h, err := windows.CreateFile(name, windows.FILE_WRITE_DATA, windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(sidecar); err == nil {
		windows.CloseHandle(h)
		t.Skip("the held sidecar is still readable on this machine")
	}
	out, _ := testkit.SnCapture(t, func() { RunJsonlTrim([]string{p, "--apply"}) })
	windows.CloseHandle(h)
	if !strings.Contains(out, "Trim failed") || !strings.Contains(out, "Original file is unchanged") {
		t.Fatalf("expected the failure report, got:\n%s", out)
	}
	if after, _ := testkit.SnRead(t, p); after != before {
		t.Error("the transcript was rewritten although the prior sidecar could not be read")
	}
	if side, ok := testkit.SnRead(t, sidecar); !ok || side != priorSide {
		t.Errorf("the prior sidecar was changed or removed: ok=%v %q", ok, side)
	}
	if tmps := testkit.SnGlob(t, filepath.Join(filepath.Dir(p), "tmp*.jsonl")); len(tmps) != 0 {
		t.Errorf("leftover temp files: %v", tmps)
	}
}

func TestSnJsonlDedup(t *testing.T) {
	r1 := snReminder("first")
	r2 := snReminder("second")
	lines := []string{
		r1, snAssistantLine, r1, r2, "not json at all", r1, r2,
	}

	t.Run("dry run changes nothing", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		before, _ := testkit.SnRead(t, p)
		out, _ := testkit.SnCapture(t, func() { RunJsonlDedup([]string{p}) })
		if !strings.Contains(out, "Unique system reminders: 2") || !strings.Contains(out, "Duplicate injections: 3") {
			t.Errorf("out: %s", out)
		}
		if after, _ := testkit.SnRead(t, p); after != before {
			t.Error("dry run rewrote the file")
		}
		if m := testkit.SnGlob(t, p+".*.bak"); len(m) != 0 {
			t.Errorf("backup on a dry run: %v", m)
		}
	})

	t.Run("apply drops only later duplicates and keeps a backup", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, lines)
		before, _ := testkit.SnRead(t, p)
		out, _ := testkit.SnCapture(t, func() { RunJsonlDedup([]string{p, "--apply"}) })
		if !strings.Contains(out, "Removed 3 duplicate system reminders.") {
			t.Errorf("out: %s", out)
		}
		baks := testkit.SnGlob(t, p+".*.bak")
		if len(baks) != 1 {
			t.Fatalf("backups: %v", baks)
		}
		if got, _ := testkit.SnRead(t, baks[0]); got != before {
			t.Error("backup differs from the original")
		}
		after, _ := testkit.SnRead(t, p)
		want := []string{r1, snAssistantLine, r2, "not json at all"}
		got := testkit.SnLines(after)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("after dedup:\n%q\nwant\n%q", got, want)
		}
	})

	t.Run("clean file with apply is left alone", func(t *testing.T) {
		_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
		p := snTranscript(t, claudeDir, []string{r1, snAssistantLine, r2})
		before, _ := testkit.SnRead(t, p)
		out, _ := testkit.SnCapture(t, func() { RunJsonlDedup([]string{p, "--apply"}) })
		if !strings.Contains(out, "File is clean.") {
			t.Errorf("out: %s", out)
		}
		if after, _ := testkit.SnRead(t, p); after != before {
			t.Error("file changed")
		}
		if m := testkit.SnGlob(t, p+".*.bak"); len(m) != 0 {
			t.Errorf("backup without a change: %v", m)
		}
	})
}

func TestSnJsonlInspectIsReadOnly(t *testing.T) {
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	p := snTranscript(t, claudeDir, []string{snAssistantLine, snToolResult("a", "abc"), snReminder("x"), snReminder("x")})
	before, _ := testkit.SnRead(t, p)
	st0, _ := os.Stat(p)
	var code int
	out, _ := testkit.SnCapture(t, func() { code = RunJsonlInspect([]string{p, "--json"}) })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got struct {
		TotalRecords int64            `json:"total_records"`
		Counts       map[string]int64 `json:"counts_by_type"`
		Dups         int64            `json:"duplicate_system_reminders"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got.TotalRecords != 4 || got.Dups != 1 || got.Counts["tool_result"] != 1 || got.Counts["system_reminder"] != 2 {
		t.Errorf("inspect: %+v", got)
	}
	if after, _ := testkit.SnRead(t, p); after != before {
		t.Error("inspect rewrote the file")
	}
	if st1, _ := os.Stat(p); !st1.ModTime().Equal(st0.ModTime()) {
		t.Error("inspect touched the file")
	}
}
