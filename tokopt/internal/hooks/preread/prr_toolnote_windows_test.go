package preread

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func prrNoteJob(snap string, op checkpoint.PrrOp, toolUseID string) *checkpoint.PrrJob {
	return &checkpoint.PrrJob{Kind: prrStoreRun, Snap: snap, Sid: "agent-9", SessionID: "agent-9", ParentSID: "main-1", ToolUseID: toolUseID,
		Op: op, Entry: &checkpoint.PrrEntry{}, FilePath: filepath.Join(snap, "a.go"), StdoutJSON: "{}",
		Fun: newPrrFunnel("main-1", "agent-9", toolUseID, "warn")}
}

// A re-read denied by the cache leaves a "reread" note keyed by the hook's
// session_id (the main session), not by the subagent's store id.
func TestPrrBlockWritesToolNoteUnderMainSession(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	prrJobRun(prrNoteJob(snap, prrOpBlock, "toolu_01"), io.Discard, io.Discard)
	b, err := os.ReadFile(quality.ToolNotesPath(snap, "main-1"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"tool_use_id":"toolu_01"`) || !strings.Contains(s, `"kind":"reread"`) {
		t.Fatalf("note: %q", s)
	}
	if _, err := os.Stat(quality.ToolNotesPath(snap, "agent-9")); err == nil {
		t.Fatal("the note was keyed by the agent id")
	}
}

// Without a tool_use_id nothing can be matched to a row: no note.
func TestPrrNoToolUseIDWritesNoNote(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	prrJobRun(prrNoteJob(snap, prrOpBlock, ""), io.Discard, io.Discard)
	if _, err := os.Stat(filepath.Join(snap, "tool-notes")); err == nil {
		t.Fatal("tool-notes was created without a tool_use_id")
	}
}

func TestPrrToolNoteKindAndTokens(t *testing.T) {
	snap := t.TempDir()
	j := prrNoteJob(snap, prrOpStructureDeny, "toolu_02")
	j.Savings = &checkpoint.PrrSavings{Tokens: 777}
	prrToolNote(j, quality.ToolNoteSkeleton)
	b, err := os.ReadFile(quality.ToolNotesPath(snap, "main-1"))
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); !strings.Contains(s, `"kind":"skeleton"`) || !strings.Contains(s, `"tokens":777`) {
		t.Fatalf("note: %q", s)
	}
}
