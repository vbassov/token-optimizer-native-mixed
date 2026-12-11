package collect

// collect commits after every transcript, so a hook writer that arrives while
// collect parses the next transcript is not locked out (audit D1).

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

func TestCollectReleasesTheWriteLockBetweenTranscripts(t *testing.T) {
	e := fxEnv(t)
	fxInit(t, e)
	dir := t.TempDir()
	files := []ColFile{
		{Path: filepath.Join(dir, fxUUID1+".jsonl"), Mtime: 3, Project: "p"},
		{Path: filepath.Join(dir, fxUUID2+".jsonl"), Mtime: 2, Project: "p"},
	}
	savedFind, savedParse := ColDepFindAllJSONL, ColDepParseSession
	t.Cleanup(func() { ColDepFindAllJSONL, ColDepParseSession = savedFind, savedParse })
	ColDepFindAllJSONL = func(*store.ColEnv) []ColFile { return files }

	var hookErr error
	hookRan := false
	ColDepParseSession = func(e *store.ColEnv, path string) pyx.JsonObj {
		// The first transcript parses to nothing; collect stamps its row (a
		// write). While the second one is parsed, a hook writes a savings row
		// with the 50 ms busy wait hooks use.
		if path == files[1].Path {
			hookRan = true
			hook, err := platform.SqlConnect(e.TrendsPath, 50*time.Millisecond, false)
			if err != nil {
				hookErr = err
				return nil
			}
			defer hook.Close()
			if _, hookErr = hook.Exec("INSERT INTO savings_events (timestamp, event_type, tokens_saved) " +
				"VALUES ('2026-12-10T10:00:00', 'tool_archive', 10)"); hookErr == nil {
				hookErr = hook.Commit()
			}
		}
		return nil
	}

	db, err := platform.SqlConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e.DB = db
	ColCore(e)
	e.DB = nil
	if !hookRan {
		t.Fatal("the second transcript was not parsed")
	}
	if hookErr != nil {
		t.Fatalf("a hook write during the parse of the next transcript failed: %v", hookErr)
	}
	if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events"); n != 1 {
		t.Fatalf("savings_events has %d rows, want 1", n)
	}
}
