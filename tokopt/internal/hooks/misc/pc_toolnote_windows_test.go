package hookmisc

import (
	"os"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// Clearing a session's read cache deletes its tool notes too, and only its own.
func TestPcClearRemovesToolNotes(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	for _, sid := range []string{"s1", "s2"} {
		quality.AppendToolNote(snap, sid, quality.ToolNote{ToolUseID: "t", Kind: "reread"})
	}
	(&PcClearJob{Snap: snap, Sid: "s1"}).run()
	if _, err := os.Stat(quality.ToolNotesPath(snap, "s1")); err == nil {
		t.Error("the cleared session's notes stayed")
	}
	if _, err := os.Stat(quality.ToolNotesPath(snap, "s2")); err != nil {
		t.Error("another session's notes were deleted")
	}
}
