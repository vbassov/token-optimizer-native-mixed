package hookmisc

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const tlShapeLine = `{"type":"api-request-shape","shape":{"tools":[{"name":"Bash"},{"name":"Workflow"},{"name":"Agent"},{"name":"mcp__a__b"},{"name":"WebSearch","defer_loading":true}]}}` + "\n"

func tlUseLine(tool string) string {
	return fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":%q}]}}`+"\n", tool)
}

func tlWrite(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func tlTools(t *testing.T, snap string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(snap, tlPolicyFile))
	if err != nil {
		return nil
	}
	var p tlPolicy
	if err := json.Unmarshal(data, &p); err != nil || p.V != 1 {
		t.Fatalf("policy %s: %v", data, err)
	}
	return p.Tools
}

func TestToolLoadingPolicy(t *testing.T) {
	projects, snap := t.TempDir(), t.TempDir()
	path := func(i int) string { return filepath.Join(projects, "p", fmt.Sprintf("s%02d.jsonl", i)) }
	for i := range 12 {
		tlWrite(t, path(i), tlShapeLine+tlUseLine("Agent"))
	}
	now := time.Now()

	// No time to read: no policy from half the evidence.
	tlRun(projects, snap, now, now.Add(-time.Second))
	if got := tlTools(t, snap); got != nil {
		t.Fatalf("policy from unread transcripts: %v", got)
	}

	// Never called in 12 sessions: moved. Used, kept, MCP and deferred ones are not.
	run := func() []string {
		tlRun(projects, snap, time.Now(), time.Now().Add(time.Minute))
		return tlTools(t, snap)
	}
	if got := run(); !slices.Equal(got, []string{"Workflow"}) {
		t.Fatalf("tools = %v, want [Workflow]", got)
	}

	// Once moved it is no longer in front; the receipts keep it counted. Calls
	// appended to transcripts already read bring it back.
	for i := range 12 {
		tlWrite(t, filepath.Join(snap, tlReceiptDir, fmt.Sprintf("s%02d.json", i)), `{"v":1,"tools":["Workflow"]}`)
	}
	for i := range 2 {
		f, err := os.OpenFile(path(i), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(tlUseLine("Workflow"))
		_ = f.Close()
	}
	if got := run(); len(got) != 0 {
		t.Fatalf("a tool used in 2 of 12 sessions still waits: %v", got)
	}
}

func TestToolLoadingDecide(t *testing.T) {
	mk := func(total, used int) []tlSession {
		out := make([]tlSession, total)
		for i := range out {
			out[i].Carried = []string{"Workflow", "Workflow"}
			if i < used {
				out[i].Used = []string{"Workflow"}
			}
		}
		return out
	}
	for _, c := range []struct {
		total, used int
		held, want  bool
	}{
		{9, 0, false, false}, {10, 0, false, true}, {19, 1, false, false}, {20, 1, false, true},
		{20, 2, false, false}, {20, 2, true, true}, {20, 3, true, false}, {9, 0, true, false},
	} {
		var held []string
		if c.held {
			held = []string{"Workflow"}
		}
		if got := len(tlDecide(mk(c.total, c.used), held)) == 1; got != c.want {
			t.Errorf("%d/%d held=%v: moved=%v, want %v", c.used, c.total, c.held, got, c.want)
		}
	}
}

func TestToolLoadingPrunesOnlyOldReceipts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), tlReceiptDir)
	old, fresh, other := filepath.Join(dir, "old.json"), filepath.Join(dir, "new.json"), filepath.Join(dir, "old.txt")
	for _, p := range []string{old, fresh, other} {
		tlWrite(t, p, "{}")
	}
	past := time.Now().Add(-tlReceiptKeep - time.Hour)
	for _, p := range []string{old, other} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	tlPruneReceipts(dir, time.Now())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("old receipt kept")
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s removed", filepath.Base(p))
		}
	}
}
