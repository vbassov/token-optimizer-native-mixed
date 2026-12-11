package posttool

// Two collects that ingest a session and its fork at the same time (the
// dashboard regen, the flush worker and a manual `tokopt collect` can overlap)
// count a request both copies replay once. Every file is under t.TempDir().

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func claimsRaceTranscript(uuid string) string {
	return `{"type":"user","sessionId":"` + uuid + `","uuid":"u1","timestamp":"2026-12-09T10:00:00.000Z","message":{"role":"user","content":"hi"}}
{"type":"assistant","sessionId":"` + uuid + `","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-09T10:00:05.000Z","requestId":"req_011","message":{"id":"msg_011","type":"message","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}
`
}

func TestConcurrentCollectsCountAForkedRequestOnce(t *testing.T) {
	e := fxEnv(t)
	e.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_PRICING_AS_OF" {
			return "2026-01-01", true
		}
		return "", false
	}
	e.CacheRoot = "" // no process-wide compute cache left open in the temp dir
	fxInit(t, e)
	dir := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	orig := collect.ColFile{Path: filepath.Join(dir, fxUUID1+".jsonl"), Mtime: 2, Project: "p"}
	fork := collect.ColFile{Path: filepath.Join(dir, fxUUID2+".jsonl"), Mtime: 3, Project: "p"}
	for _, f := range []struct{ path, uuid string }{{orig.Path, fxUUID1}, {fork.Path, fxUUID2}} {
		if err := os.WriteFile(f.path, []byte(claimsRaceTranscript(f.uuid)), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	other := *e // collect A: its own connection, ingests the original
	savedFind, savedCopies := collect.ColDepFindAllJSONL, collect.ColDepSessionCopyFiles
	t.Cleanup(func() { collect.ColDepFindAllJSONL, collect.ColDepSessionCopyFiles = savedFind, savedCopies })
	collect.ColDepFindAllJSONL = func(x *store.ColEnv) []collect.ColFile {
		if x == &other {
			return []collect.ColFile{orig}
		}
		return []collect.ColFile{fork}
	}
	var otherErr error
	calls, ran := 0, false
	collect.ColDepSessionCopyFiles = func(x *store.ColEnv, path string) []string {
		if x != e || path != fork.Path {
			return nil
		}
		calls++
		// Collect B has parsed the fork; before it writes, collect A ingests
		// the original and commits.
		if calls == 2 && !ran {
			ran = true
			dbA, err := platform.SqlConnect(e.TrendsPath, 5*time.Second, false)
			if err != nil {
				otherErr = err
				return nil
			}
			defer dbA.Close()
			other.DB = dbA
			collect.ColCore(&other)
			other.DB = nil
			otherErr = dbA.Commit()
		}
		return nil
	}

	db := fxOpen(t, e)
	e.DB = db
	collect.ColCore(e)
	e.DB = nil
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if !ran || otherErr != nil {
		t.Fatalf("collect A ran=%v err=%v", ran, otherErr)
	}
	if n := fxInt(t, db, "SELECT COUNT(*) FROM session_log"); n != 2 {
		t.Fatalf("session_log has %d rows, want 2 (original and fork)", n)
	}
	if n := fxInt(t, db, "SELECT SUM(input_tokens) FROM session_log"); n != 1000 {
		t.Errorf("input tokens = %d across the copies, want 1000 (the shared request once)", n)
	}
	if n := fxInt(t, db, "SELECT SUM(output_tokens) FROM session_log"); n != 200 {
		t.Errorf("output tokens = %d across the copies, want 200", n)
	}
	if n := fxInt(t, db, "SELECT SUM(inp) FROM usage_request_claims"); n != 1000 {
		t.Errorf("claimed input = %d, want 1000", n)
	}
}
