package maint

import (
	"os"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// read-cache-clear removes the tool notes where it removes the decisions logs.
func TestReadCacheClearRemovesToolNotes(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	for _, sid := range []string{"sess1", "sess2"} {
		quality.AppendToolNote(snap, sid, quality.ToolNote{ToolUseID: "t", Kind: "reread"})
	}
	testkit.Capture(t, func() { RunReadCacheClear([]string{"--session", "sess1", "--quiet"}) })
	if snExists(quality.ToolNotesPath(snap, "sess1")) {
		t.Error("the session's notes were not cleared")
	}
	if !snExists(quality.ToolNotesPath(snap, "sess2")) {
		t.Error("another session's notes were deleted")
	}
	testkit.Capture(t, func() { RunReadCacheClear([]string{"--quiet"}) })
	if snExists(quality.ToolNotesPath(snap, "sess2")) {
		t.Error("clear all left notes behind")
	}
}
