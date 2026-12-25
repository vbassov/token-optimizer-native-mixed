package posttool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

var checkToken = "ghp_" + "Z9y8X7w6V5u4T3s2R1q0P9o8N7m6L5k4J3i2" // invented

// hookOutput runs the whole PostToolUse hook and returns its answer.
func hookOutput(t *testing.T, tool string, input, response any, extra map[string]any) map[string]any {
	t.Helper()
	t.Setenv("TOKEN_OPTIMIZER_HOOK_BUDGET_MS", "0") // no deadline on a loaded machine
	in := map[string]any{"hook_event_name": "PostToolUse", "session_id": "sess-1", "tool_use_id": "toolu_check1",
		"tool_name": tool, "tool_input": input, "tool_response": response}
	for k, v := range extra {
		in[k] = v
	}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "in.json")
	testkit.WriteFile(t, p, string(b))
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	saved := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = saved }()
	out, _ := testkit.Capture(t, func() { RunPostTool(settings.HookPlan{}) })
	if strings.TrimSpace(out) == "" {
		return nil
	}
	var env struct {
		H map[string]any `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return env.H
}

func archived(t *testing.T, snap string) string {
	t.Helper()
	var all strings.Builder
	for _, p := range testkit.Glob(t, filepath.Join(snap, "tool-archive", "*", "*.json")) {
		all.WriteString(testkit.MustRead(t, p))
	}
	return all.String()
}

func TestMCPReplacementOnlyForALoneText(t *testing.T) {
	const tool = "mcp__tracker__list"
	long := numbered("ticket %d is waiting for an answer from the team", 400)
	block := map[string]any{"type": "text", "text": long}

	snap := losslessHome(t)
	h := hookOutput(t, tool, map[string]any{}, []any{block}, nil)
	got, _ := h["updatedMCPToolOutput"].(string)
	if got == "" || savingsRows(t, snap) != 1 {
		t.Fatalf("a lone text was not shortened, or its saving not booked: %d", savingsRows(t, snap))
	}
	for _, want := range []string{"middle omitted: characters", "Full result archived", "again returns fresh data", "expand toolu_check1"} {
		if !strings.Contains(got, want) {
			t.Errorf("the replacement lacks %q", want)
		}
	}
	if strings.Contains(got, "Do NOT") {
		t.Error("the replacement forbids a fresh call")
	}

	for name, c := range map[string]struct {
		response any
		extra    map[string]any
	}{
		"structured content":        {map[string]any{"content": []any{block}, "structuredContent": map[string]any{"total": 400}}, nil},
		"structured content beside": {[]any{block}, map[string]any{"structuredContent": map[string]any{"total": 400}}},
		"next page":                 {map[string]any{"content": []any{block}, "nextCursor": "p2"}, nil},
		"two blocks":                {[]any{block, map[string]any{"type": "text", "text": "and a note"}}, nil},
		"annotated block":           {[]any{map[string]any{"type": "text", "text": long, "annotations": map[string]any{"priority": 1}}}, nil},
	} {
		snap := losslessHome(t)
		if h := hookOutput(t, tool, map[string]any{}, c.response, c.extra); h["updatedMCPToolOutput"] != nil {
			t.Errorf("%s: the result was replaced by a string", name)
		}
		if n := savingsRows(t, snap); n != 0 {
			t.Errorf("%s: %d savings booked for a result delivered whole", name, n)
		}
	}
}

func savingsRows(t *testing.T, snap string) int64 {
	t.Helper()
	db, exists := platform.SQLConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if !exists {
		return 0
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT COUNT(*) FROM savings_events")
	if err != nil {
		return 0 // no such table: nothing was ever booked
	}
	n, _ := row[0].(int64)
	return n
}

// What the stored copy lacks must stay on screen, and never reaches the disk.
func TestSecretNeitherLostNorStored(t *testing.T) {
	secret := "token = " + checkToken
	lines := strings.Split(strings.TrimSuffix(numbered("ticket %d is waiting for an answer from the team", 400), "\n"), "\n")

	for at, replaced := range map[int]bool{3: true, 200: false} {
		snap := losslessHome(t)
		text := strings.Join(append(append(append([]string(nil), lines[:at]...), secret), lines[at:]...), "\n")
		h := hookOutput(t, "mcp__tracker__list", map[string]any{}, []any{map[string]any{"type": "text", "text": text}}, nil)
		got, _ := h["updatedMCPToolOutput"].(string)
		if (got != "") != replaced {
			t.Errorf("secret on line %d: replaced=%v", at, got != "")
		}
		if replaced && !strings.Contains(got, secret) {
			t.Error("the preview was built from the redacted copy")
		}
		if disk := archived(t, snap); disk == "" || strings.Contains(disk, checkToken[4:]) {
			t.Error("the archive is missing or holds the secret")
		}
	}

	snap := losslessHome(t)
	content := numbered("src/some/long/folder/name/file.go:%d:value of the thing", 200) + "src/other.go:1:" + secret + "\n"
	h := hookOutput(t, "Grep", map[string]any{"pattern": "value"},
		map[string]any{"mode": "content", "numFiles": 2, "filenames": []any{}, "content": content}, nil)
	if h["updatedToolOutput"] != nil {
		t.Error("a Grep result with a secret was replaced")
	}
	if disk := archived(t, snap); strings.Contains(disk, checkToken[4:]) {
		t.Error("the Grep archive holds the secret")
	}
}

func TestSearchResultsKeepEveryMatch(t *testing.T) {
	losslessHome(t)
	var b strings.Builder
	var bodies []string
	for f := range 12 {
		for n := range 20 {
			body := fmt.Sprintf("%d:	call(%d, %d) // panic: kept", n+1, f, n)
			bodies = append(bodies, body)
			fmt.Fprintf(&b, "internal/some/package/folder/file%d.go:%s\n", f, body)
		}
	}
	text := b.String()
	check := func(what, got string) {
		if len(got) >= len(text) || !strings.Contains(got, "every match is shown in full") {
			t.Fatalf("%s: not grouped: %.300s", what, got)
		}
		for _, body := range bodies {
			if strings.Count(got, body) != 1 {
				t.Fatalf("%s: match %q appears %d times", what, body, strings.Count(got, body))
			}
		}
		if strings.Contains(got, "omitted") || !strings.Contains(got, "Full result archived") {
			t.Errorf("%s: claims an omission or lacks the pointer", what)
		}
	}
	check("bash", bashShown(t, "grep -rn call internal", text))

	h := hookOutput(t, "Grep", map[string]any{"pattern": "call"},
		map[string]any{"mode": "content", "numFiles": 12, "filenames": []any{}, "content": text}, nil)
	up, _ := h["updatedToolOutput"].(map[string]any)
	got, _ := up["content"].(string)
	check("Grep", got)
}

func TestArchiveMustReadBack(t *testing.T) {
	losslessHome(t)
	p := filepath.Join(t.TempDir(), "k.json")
	for body, want := range map[string]bool{`{"response":"abc"}`: true, `{"response":"ab"}`: false, `{"response":"ab`: false, `{}`: false} {
		testkit.WriteFile(t, p, body)
		if ptArchiveReadsBack(p, "abc") != want {
			t.Errorf("%s: want %v", body, want)
		}
	}
	if ptArchiveReadsBack(p+".gone", "abc") {
		t.Error("a missing entry reads back")
	}
}

func TestArchivesAreKeptSevenDays(t *testing.T) {
	snap := losslessHome(t)
	root := filepath.Join(snap, "tool-archive")
	age := func(name string, days int) string {
		dir := filepath.Join(root, name)
		testkit.WriteFile(t, filepath.Join(dir, "k.json"), "{}")
		at := time.Now().AddDate(0, 0, -days)
		for _, p := range []string{filepath.Join(dir, "k.json"), dir} {
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	kept, gone := age("six-days", 6), age("eight-days", 8)
	CleanupOldArchives([]string{root}, "current")
	if !platform.IsDirFollow(kept) || platform.IsDirFollow(gone) {
		t.Errorf("six days kept=%v, eight days kept=%v", platform.IsDirFollow(kept), platform.IsDirFollow(gone))
	}
	t.Setenv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_BYTES", "1")
	CleanupOldArchives([]string{root}, "current")
	if platform.IsDirFollow(kept) {
		t.Error("the size cap did not apply")
	}
}
