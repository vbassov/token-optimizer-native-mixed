package posttool

// The file loop's snapshot of collected_at (collect.ColLoadCollectedRows) decides which
// transcripts collect parses again: it must answer as the per-file lookup does.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func TestCollectedSnapshotMatchesLiveLookup(t *testing.T) {
	e := fxEnv(t)
	fxInit(t, e)
	db, err := platform.SqlConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	dir := t.TempDir()
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	write := func(rel string, mtime time.Time) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mtime, mtime); err != nil {
			t.Fatal(err)
		}
		return p
	}
	iso := func(t time.Time) string { return t.Format("2006-01-02T15:04:05.000000") }
	before, after := base.Add(-time.Hour), base.Add(time.Hour)

	fresh := write("a.jsonl", before)   // collected after its last change
	changed := write("b.jsonl", after)  // changed after it was collected
	alias := write("c.jsonl", before)   // only an alias row
	unknown := write("d.jsonl", before) // no row at all
	withSub := write("e.jsonl", before) // a subagent file changed later
	write(filepath.Join("e", "subagents", "agent-x.jsonl"), after)
	nullStamp := write("f.jsonl", before) // collected_at NULL
	gone := filepath.Join(dir, "g.jsonl") // row, no file

	for _, r := range [][]any{{fresh, iso(base)}, {changed, iso(base)}, {withSub, iso(base)}, {nullStamp, nil}, {gone, iso(base)}} {
		if _, err := db.Exec("INSERT INTO session_log (jsonl_path, date, collected_at) VALUES (?, '2026-12-01', ?)", r...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("INSERT INTO session_log_aliases (jsonl_path, session_uuid, collected_at) VALUES (?, 'u', ?)", alias, iso(base)); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}

	rows := collect.ColLoadCollectedRows(db)
	if rows == nil {
		t.Fatal("snapshot not read")
	}
	want := map[string]bool{fresh: true, changed: false, alias: true, unknown: false, withSub: false, nullStamp: false, gone: false}
	for p, w := range want {
		live := collect.ColIsFileCollected(e, db, p)
		fast := collect.ColIsFileCollectedFast(e, db, rows, p)
		if live != w || fast != live {
			t.Errorf("%s: live=%v fast=%v, want %v", filepath.Base(p), live, fast, w)
		}
	}
}
