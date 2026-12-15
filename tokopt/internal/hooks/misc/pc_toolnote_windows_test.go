package hookmisc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// A compaction (PreCompact / CwdChanged run pc_clear) clears the read-cache
// decisions but leaves the tool notes: the rows they describe are still shown.
func TestPcClearKeepsToolNotes(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	for _, sid := range []string{"s1", "s2"} {
		quality.AppendToolNote(snap, sid, quality.ToolNote{ToolUseID: "t", Kind: "reread"})
		testkit.WriteFile(t, filepath.Join(snap, "read-cache", "decisions", sid+".jsonl"), "x")
	}
	(&PcClearJob{Snap: snap, Sid: "s1"}).run()
	if _, err := os.Stat(filepath.Join(snap, "read-cache", "decisions", "s1.jsonl")); err == nil {
		t.Error("the decisions log was not cleared")
	}
	if _, err := os.Stat(filepath.Join(snap, "read-cache", "decisions", "s2.jsonl")); err != nil {
		t.Error("another session's decisions log was deleted")
	}
	for _, sid := range []string{"s1", "s2"} {
		if _, err := os.Stat(quality.ToolNotesPath(snap, sid)); err != nil {
			t.Errorf("%s: tool notes were deleted by a compaction clear", sid)
		}
	}
	(&PcClearJob{Snap: snap, Sid: "all"}).run()
	if _, err := os.Stat(quality.ToolNotesPath(snap, "s2")); err != nil {
		t.Error("clear-all deleted tool notes")
	}
}
