package sessionstart

import (
	"os"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SessionStart drops tool-notes files (and a rotated .1) past 7 days and keeps fresh ones.
func TestSessionStartPrunesOldToolNotes(t *testing.T) {
	snap := t.TempDir()
	for _, sid := range []string{"old", "fresh"} {
		quality.AppendToolNote(snap, sid, quality.ToolNote{ToolUseID: "t", Kind: "reread"})
	}
	oldPath := quality.ToolNotesPath(snap, "old")
	if err := os.WriteFile(oldPath+".1", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * 24 * time.Hour)
	for _, p := range []string{oldPath, oldPath + ".1"} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	ssEHPrune(&settings.SsCtx{Snap: snap, Env: &platform.Env{CacheDir: t.TempDir(), Now: time.Now()}})
	for _, p := range []string{oldPath, oldPath + ".1"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s was not pruned", p)
		}
	}
	if _, err := os.Stat(quality.ToolNotesPath(snap, "fresh")); err != nil {
		t.Error("a fresh notes file was pruned")
	}
}
