//go:build windows

package analytics

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func TestNudgeAutoCompactIsNotUserAction(t *testing.T) {
	row := func(meta pyx.Dict) pyx.Dict {
		r := pyx.Dict{{K: "type", V: "system"}, {K: "subtype", V: "compact_boundary"}}
		if meta != nil {
			r = append(r, pyx.DictItem{K: "compactMetadata", V: meta})
		}
		return r
	}
	if !dbSvEstNudgeAutoCompact(row(pyx.Dict{{K: "trigger", V: "auto"}})) {
		t.Error("auto trigger must count as automatic")
	}
	if !dbSvEstNudgeAutoCompact(row(nil)) {
		t.Error("a boundary without a trigger must count as automatic")
	}
	if dbSvEstNudgeAutoCompact(row(pyx.Dict{{K: "trigger", V: "manual"}})) {
		t.Error("manual /compact is the user acting")
	}
	if dbSvEstNudgeAutoCompact(pyx.Dict{{K: "type", V: "user"}}) {
		t.Error("a user row is no boundary")
	}
}

// Revalidate deletes only credits whose action was an automatic compaction, keeps the
// rest, and runs once per row.
func TestNudgeRevalidateDeletesOnlyAutoCompactCredits(t *testing.T) {
	dir := t.TempDir()
	transcript := filepath.Join(dir, "s.jsonl")
	lines := `{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-01T10:00:00.000Z","compactMetadata":{"trigger":"auto"}}
{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-01T11:00:00.000Z","compactMetadata":{"trigger":"manual"}}
{"type":"user","timestamp":"2026-12-01T12:00:00.000Z","message":{"content":"/clear"}}
`
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// Invalid UTF-8 (rows() refuses it with pyx.Unsure): treated as unreadable, not a failure.
	badBytes := filepath.Join(dir, "bad.jsonl")
	bad := []byte(`{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-01T10:00:00.000Z","compactMetadata":{"trigger":"auto"},"x":"` + "\xff\xfe" + `"}` + "\n")
	if err := os.WriteFile(badBytes, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	conn, err := store.ColConnectTrendsErr(filepath.Join(dir, "trends.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, q := range []string{
		`CREATE TABLE nudge_events (id INTEGER PRIMARY KEY, session_uuid TEXT NOT NULL, kind TEXT NOT NULL, ts TEXT NOT NULL, context_tokens INTEGER, model TEXT, transcript_path TEXT, status TEXT NOT NULL DEFAULT "pending", action_ts TEXT, savings_event_id INTEGER)`,
		`CREATE TABLE savings_events (id INTEGER PRIMARY KEY, event_type TEXT, tokens_saved INTEGER)`,
		`INSERT INTO savings_events VALUES (1,'nudge_followed',100),(2,'nudge_followed',100),(3,'nudge_followed',100),(4,'nudge_followed',100),(5,'checkpoint_restore',100),(6,'nudge_followed',100)`,
	} {
		if _, err := conn.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	missing := filepath.Join(dir, "gone.jsonl")
	ins := `INSERT INTO nudge_events (id,session_uuid,kind,ts,transcript_path,status,action_ts,savings_event_id) VALUES (?,'s','compact_tip','2026-12-01T09:00:00Z',?,'followed',?,?)`
	for _, a := range [][]any{
		{int64(1), transcript, "2026-12-01T10:00:00.000Z", int64(1)}, // auto: deleted
		{int64(2), transcript, "2026-12-01T11:00:00.000Z", int64(2)}, // manual: kept
		{int64(3), transcript, "2026-12-01T12:00:00.000Z", int64(3)}, // /clear: kept
		{int64(4), missing, "2026-12-01T10:00:00.000Z", int64(4)},    // unreadable: kept
		{int64(6), badBytes, "2026-12-01T10:00:00.000Z", int64(6)},   // invalid UTF-8: kept
	} {
		if _, err := conn.Exec(ins, a...); err != nil {
			t.Fatal(err)
		}
	}
	n := &dbSvEstNudge{}
	n.addColumns(conn)
	n.revalidate(conn)
	n.revalidate(conn) // second run changes nothing

	left, err := conn.Query("SELECT id FROM savings_events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, r := range left {
		ids = append(ids, r[0].(int64))
	}
	if want := []int64{2, 3, 4, 5, 6}; len(ids) != len(want) || ids[0] != 2 || ids[1] != 3 || ids[2] != 4 || ids[3] != 5 || ids[4] != 6 {
		t.Fatalf("savings_events ids = %v, want %v", ids, want)
	}
	rows, err := conn.Query("SELECT id,status,savings_event_id,rule FROM nudge_events ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r[3] != int64(dbSvEstNudgeRule) {
			t.Errorf("nudge %v rule = %v, want %d", r[0], r[3], dbSvEstNudgeRule)
		}
		if r[0] == int64(1) {
			if r[1] != "ignored" || r[2] != nil {
				t.Errorf("auto-compact nudge = %v, want ignored with no credit", r)
			}
		} else if r[1] != "followed" || r[2] == nil {
			t.Errorf("nudge %v = %v, want followed with its credit", r[0], r)
		}
	}
}
