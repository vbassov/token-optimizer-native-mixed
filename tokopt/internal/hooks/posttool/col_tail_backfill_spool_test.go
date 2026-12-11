package posttool

// The transcript backfill and the hook-write spool must count one archive
// once: a hook row still queued (trends_spool.go) while the backfill scans its
// transcript is not replaced by a backfill row. Every file is under t.TempDir().

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

func TestBackfillWaitsForAQueuedHookRow(t *testing.T) {
	e := fxEnv(t)
	// The built-in price cards: no plugin root (prices.json) in a test.
	e.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_PRICING_AS_OF" {
			return "2026-01-01", true
		}
		return "", false
	}
	fxInit(t, e)
	db := fxOpen(t, e)
	e.DB = db
	t.Cleanup(func() { e.DB = nil })

	path := filepath.Join(t.TempDir(), fxUUID1+".jsonl")
	transcript := `{"type":"assistant","timestamp":"2026-12-10T09:59:58Z","sessionId":"` + fxUUID1 + `","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_01","name":"Read","input":{"file_path":"big.log"}}]}}
{"type":"user","timestamp":"2026-12-10T10:00:00Z","sessionId":"` + fxUUID1 + `","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_01","content":"[Full result archived (120,000 chars).]"}]}}
`
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO session_log (jsonl_path, date, session_uuid) VALUES (?, '2026-12-10', ?)", path, fxUUID1); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}

	// The archive hook found trends.db locked by collect and queued its row.
	stamp := collect.ColTailLocalNaive("2026-12-10T10:00:01Z")
	hook := &store.TrendsRow{Table: "savings_events",
		Cols: []string{"timestamp", "event_type", "tokens_saved", "cost_saved_usd", "session_id", "detail", "origin"},
		Vals: []any{stamp, "tool_archive", int64(29000), 0.087, fxUUID1, "replaced Read (120,000 chars -> 39 chars)", "local"}}
	if !store.TrendsSpool(e.SnapDir, hook) {
		t.Fatal("trendsSpool failed")
	}

	pass := func(stage string) {
		t.Helper()
		var st collect.ColTBRunStats
		stats := collect.ColTBRun(e, db, ledger.ColCtdEraStart, -1, -1, &st)
		if v := collect.ColGet(stats, "error"); v != nil {
			t.Fatalf("%s: backfill error %v", stage, v)
		}
	}
	// The collect that held the lock scans the transcript before it drains.
	pass("backfill with the hook row queued")
	if n := store.TrendsSpoolDrain(db, e.SnapDir, time.Minute); n != 1 {
		t.Fatalf("drain wrote %d rows, want 1", n)
	}
	pass("backfill after the drain")

	if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE event_type = 'tool_archive'"); n != 1 {
		t.Errorf("the archive is counted %d times, want once", n)
	}
	if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE origin = '"+collect.ColTBOrigin+"'"); n != 0 {
		t.Errorf("%d backfill rows stand in for the queued hook row", n)
	}

	// With no hook row at all, the backfill still writes its substitute row.
	if _, err := db.Exec("DELETE FROM savings_events"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM transcript_backfill_progress"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DELETE FROM token_optimizer_meta WHERE key = ?", collect.ColTBMetaCursor); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	pass("backfill with nothing queued")
	if n := fxInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE origin = '"+collect.ColTBOrigin+"'"); n != 1 {
		t.Errorf("backfill wrote %d rows for a lost hook row, want 1", n)
	}
}
