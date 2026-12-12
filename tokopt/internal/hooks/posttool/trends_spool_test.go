package posttool

// The hook-write spool (trends_spool.go): a hook that finds trends.db locked
// queues its row instead of dropping it, and collect's drain writes each
// queued row exactly once. Every database and spool is under t.TempDir().

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// Session ids and query helpers, as in collect's schema fixture tests.
const (
	spUUID1 = "11111111-2222-4333-8444-555555555555"
	spUUID2 = "66666666-7777-4888-9999-aaaaaaaaaaaa"

	// spPostToolBusy is the busy wait of ptWriteSavingsEvent and
	// ptCoverageFull (SQLConnect and PRAGMA busy_timeout=50).
	spPostToolBusy = 50 * time.Millisecond
)

func spScalar(t *testing.T, db *platform.SQLDB, q string) any {
	t.Helper()
	row, err := db.QueryRow(q)
	if err != nil || row == nil {
		t.Fatalf("%s: %v", q, err)
	}
	return row[0]
}

func spInt(t *testing.T, db *platform.SQLDB, q string) int64 {
	t.Helper()
	n, _ := platform.SQLColInt(spScalar(t, db, q))
	return n
}

// spCounts is the row count of each table.
func spCounts(t *testing.T, db *platform.SQLDB, tables ...string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, table := range tables {
		out[table] = spInt(t, db, "SELECT COUNT(*) FROM "+table)
	}
	return out
}

func spWantCounts(t *testing.T, stage string, got, want map[string]int64) {
	t.Helper()
	for table, n := range want {
		if got[table] != n {
			t.Errorf("%s: %s has %d rows, want %d", stage, table, got[table], n)
		}
	}
}

func spoolPending(t *testing.T, snap string) []string {
	t.Helper()
	entries, err := os.ReadDir(store.TrendsSpoolDir(snap))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if _, ok := store.TrendsSpoolID(e.Name()); ok {
			out = append(out, e.Name())
		}
	}
	return out
}

// spWithin runs one hook write while another connection holds the trends.db
// write lock. The write must give up after its own busy wait and queue the
// row, not wait out the lock. The holder keeps the lock until every write
// returned, so a write that waited it out would hang; the bound only catches a
// busy wait raised back toward the old 5 s. It is a few busy waits (one per
// statement that may meet the lock) plus slack for a machine running the
// other test binaries at once, and stays under that old wait.
func spWithin(t *testing.T, name string, busy time.Duration, write func()) {
	t.Helper()
	limit := 4*busy + 3*time.Second
	start := time.Now()
	write()
	if took := time.Since(start); took > limit {
		t.Errorf("%s took %v under a held lock (busy wait %v, bound %v); it must queue, not wait out the lock",
			name, took, busy, limit)
	}
}

func spoolDB(t *testing.T, snap string) *platform.SQLDB {
	t.Helper()
	db, err := platform.SQLConnect(filepath.Join(snap, "trends.db"), 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	for table := range store.TrendsTables {
		if _, err := store.TrendsEnsureTable(db, table); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func TestHookWritesSpoolWhileLockedAndDrainOnce(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)

	// Another connection holds the write lock, as collect does while it commits.
	holder, err := platform.SQLConnect(filepath.Join(snap, "trends.db"), time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	spWithin(t, "ptWriteSavingsEvent", spPostToolBusy, func() {
		ptWriteSavingsEvent(snap, "tool_archive", 3000, spUUID1, "d", 1.0)
	})
	spWithin(t, "ptCoverageFull", spPostToolBusy, func() {
		ptCoverageFull(snap, "gate", "reason", "pat", "some text", 5, spUUID1)
	})
	s := &checkpoint.PrrSavings{EventType: "read_dedup", SessionID: spUUID1, Uuid: spUUID1, Model: "sonnet", Tokens: 700, Cost: 0.0021}
	spWithin(t, "codemap.Write", store.TrendsHookBusy, func() {
		if !codemap.Write(s, snap) {
			t.Error("the Read hook's savings write reported failure; a queued row counts as written")
		}
	})
	nudge := &store.TrendsRow{Table: "nudge_events", Unique: []string{"session_uuid", "kind", "ts"},
		Cols: []string{"session_uuid", "kind", "ts", "context_tokens", "model", "transcript_path"},
		Vals: []any{spUUID1, "compact_tip", "2026-12-10T10:00:00Z", int64(310000), "opus", nil}}
	budget := &store.TrendsRow{Table: "setup_budget_observations", OrIgnore: true,
		Cols: []string{"event_id", "session_id", "project", "transcript_path", "budget", "observed_at"},
		Vals: []any{"e1", spUUID1, "p", "t.jsonl", nil, "2026-12-10T10:00:00Z"}}
	if !store.TrendsSpool(snap, nudge) || !store.TrendsSpool(snap, budget) {
		t.Fatal("trendsSpool failed")
	}
	if got := spoolPending(t, snap); len(got) != 5 {
		t.Fatalf("queued %d rows, want 5: %v", len(got), got)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}

	tables := []string{"savings_events", "bash_coverage", "nudge_events", "setup_budget_observations"}
	want := map[string]int64{"savings_events": 2, "bash_coverage": 1, "nudge_events": 1, "setup_budget_observations": 1}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 5 {
		t.Errorf("first drain wrote %d rows, want 5", n)
	}
	spWantCounts(t, "first drain", spCounts(t, db, tables...), want)
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 0 {
		t.Errorf("second drain wrote %d rows, want 0", n)
	}
	spWantCounts(t, "second drain", spCounts(t, db, tables...), want)
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("%d files left in the queue", len(got))
	}
	if n := spInt(t, db, "SELECT COUNT(*) FROM trends_spool_receipts"); n != 0 {
		t.Errorf("%d receipts left after the files are gone", n)
	}
	// Values keep their SQLite types through the queue.
	row, err := db.QueryRow("SELECT tokens_saved, typeof(cost_saved_usd), session_uuid, origin FROM savings_events " +
		"WHERE event_type = 'tool_archive'")
	if err != nil || row == nil {
		t.Fatalf("tool_archive row: %v", err)
	}
	if n, _ := platform.SQLColInt(row[0]); n != 3000 || row[1] != "real" || row[2] != nil || row[3] != "local" {
		t.Errorf("tool_archive row = %v", row)
	}
	if v := spScalar(t, db, "SELECT session_uuid FROM savings_events WHERE event_type = 'read_dedup'"); v != spUUID1 {
		t.Errorf("read_dedup session_uuid = %v", v)
	}
}

// A drain killed after its commit and before it removed the file leaves the
// receipt: the next drain removes the file without writing the row again.
func TestSpoolDrainAfterACrashWritesNothingTwice(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	row := &store.TrendsRow{Table: "bash_coverage", Cols: []string{"timestamp", "gate"}, Vals: []any{"2026-12-10T10:00:00", "g"}}
	if !store.TrendsSpool(snap, row) {
		t.Fatal("trendsSpool failed")
	}
	names := spoolPending(t, snap)
	if len(names) != 1 {
		t.Fatalf("queue = %v", names)
	}
	id := strings.TrimSuffix(names[0], ".pending")
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS trends_spool_receipts (id TEXT PRIMARY KEY, applied_at TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO trends_spool_receipts (id) VALUES (?)", id); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 0 {
		t.Errorf("drain wrote %d rows for an applied receipt", n)
	}
	if n := spInt(t, db, "SELECT COUNT(*) FROM bash_coverage"); n != 0 {
		t.Errorf("bash_coverage has %d rows, want 0", n)
	}
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("the applied file was kept: %v", got)
	}
}

// An error that ends the whole drain transaction (SQLITE_FULL or IOERR may;
// a RAISE(ROLLBACK) trigger stands in for them) loses no queued row: the
// batch is abandoned with every file kept, and the next drain writes them.
func TestSpoolDrainKeepsTheFilesWhenTheTransactionIsLost(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	if _, err := db.Exec("CREATE TRIGGER spool_boom BEFORE INSERT ON bash_coverage WHEN NEW.gate = 'boom' " +
		"BEGIN SELECT RAISE(ROLLBACK, 'database or disk is full'); END"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"a", "boom", "b"} {
		if !store.TrendsSpool(snap, &store.TrendsRow{Table: "bash_coverage", Cols: []string{"timestamp", "gate"},
			Vals: []any{"2026-12-10T10:00:00", gate}}) {
			t.Fatal("trendsSpool failed")
		}
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 0 {
		t.Errorf("drain reported %d rows written from a rolled-back transaction", n)
	}
	if got := spoolPending(t, snap); len(got) != 3 {
		t.Errorf("%d of 3 queued files kept after the lost transaction", len(got))
	}
	if n := spInt(t, db, "SELECT COUNT(*) FROM bash_coverage"); n != 0 {
		t.Errorf("bash_coverage has %d rows after the rollback", n)
	}

	if _, err := db.Exec("DROP TRIGGER spool_boom"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 3 {
		t.Errorf("the next drain wrote %d rows, want 3", n)
	}
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("%d files left after the next drain", len(got))
	}
}

// A row the table refuses (a constraint) is dropped once; the rest of the
// batch is written.
func TestSpoolDrainDropsARefusedRowOnce(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	if _, err := db.Exec("CREATE TRIGGER spool_refuse BEFORE INSERT ON bash_coverage WHEN NEW.gate = 'bad' " +
		"BEGIN SELECT RAISE(ABORT, 'refused'); END"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"a", "bad", "b"} {
		if !store.TrendsSpool(snap, &store.TrendsRow{Table: "bash_coverage", Cols: []string{"timestamp", "gate"},
			Vals: []any{"2026-12-10T10:00:00", gate}}) {
			t.Fatal("trendsSpool failed")
		}
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 2 {
		t.Errorf("drain wrote %d rows, want 2", n)
	}
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("%d files left; the refused one must go too", len(got))
	}
}

// A resume_lean row keeps its once-per-session guard through the queue: a
// session already credited under either column gets no second row, written
// directly or drained; an unknown guard name is refused, not ignored.
func TestSpoolResumeLeanGuard(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	path := filepath.Join(snap, "trends.db")
	lean := func(sid string) *store.TrendsRow {
		r := checkpoint.PtSavingsRow("resume_lean", 900, 0.01, sid, nil, "d", "opus", 0, "local")
		r.Guard = "resume_lean_once"
		return r
	}
	// spUUID2 was credited by a row that named it in session_uuid only.
	if !store.TrendsWriteOrSpool(path, checkpoint.PtSavingsRow("resume_lean", 5, 0, "other", spUUID2, "d", "opus", 0, "local")) {
		t.Fatal("seed row not written")
	}
	if !store.TrendsWriteOrSpool(path, lean(spUUID1)) || !store.TrendsWriteOrSpool(path, lean(spUUID1)) {
		t.Fatal("unlocked guarded write failed")
	}

	holder, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	for _, sid := range []string{spUUID1, spUUID2, "fresh", "fresh"} {
		spWithin(t, "TrendsWriteOrSpool("+sid+")", store.TrendsHookBusy, func() {
			if !store.TrendsWriteOrSpool(path, lean(sid)) {
				t.Errorf("locked write of %s was neither written nor queued", sid)
			}
		})
	}
	bad := lean("bad")
	bad.Guard = "no_such_guard"
	if store.TrendsSpool(snap, bad) {
		t.Error("a row with an unknown guard was queued")
	}
	got := spoolPending(t, snap)
	if len(got) != 4 {
		t.Fatalf("queued %d rows, want 4", len(got))
	}
	// A drain from before guards reads only .pending names: a guarded row
	// must never carry one, or it would be written unguarded.
	for _, name := range got {
		if strings.HasSuffix(name, ".pending") {
			t.Errorf("guarded row queued as %s, readable by a drain that ignores the guard", name)
		}
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	// A receipt left by a crashed drain stays while its .pending2 file does.
	gid, _ := store.TrendsSpoolID(got[0])
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS trends_spool_receipts (id TEXT PRIMARY KEY, applied_at TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO trends_spool_receipts (id) VALUES (?)", gid); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	store.TrendsSpoolSweepReceipts(db, store.TrendsSpoolDir(snap))
	if n := spInt(t, db, "SELECT COUNT(*) FROM trends_spool_receipts WHERE id = '"+gid+"'"); n != 1 {
		t.Error("the receipt of a queued .pending2 file was swept")
	}
	if _, err := db.Exec("DELETE FROM trends_spool_receipts"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	store.TrendsSpoolDrain(db, snap, time.Minute)
	store.TrendsSpoolDrain(db, snap, time.Minute)
	for sid, want := range map[string]int64{spUUID1: 1, spUUID2: 0, "fresh": 1, "other": 1} {
		if n := spInt(t, db, "SELECT COUNT(*) FROM savings_events WHERE session_id = '"+sid+"'"); n != want {
			t.Errorf("%s: %d resume_lean rows by session_id, want %d", sid, n, want)
		}
	}
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("%d files left in the queue", len(got))
	}
}

// The Read hook's code-map rows: a codemap_reads row bumps its event's
// reads_after in the same savepoint, written directly or drained, and a queued
// one carries the .pending3 name a 6.1.0 drain does not read.
func TestSpoolCodemapReads(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	path := filepath.Join(snap, "trends.db")
	if _, err := db.Exec("INSERT INTO codemap_events (id, timestamp, ts_epoch, kind) VALUES (7, 't', 1, 'lookup')"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	read := func(p string) *store.TrendsRow {
		return &store.TrendsRow{Table: "codemap_reads", Cols: []string{"event_id", "path", "ts_epoch"},
			Vals: []any{int64(7), p, 2.5}, Then: "codemap_reads_after"}
	}
	if !store.TrendsWriteOrSpool(path, read("a.go"), read("b.go")) {
		t.Fatal("unlocked write failed")
	}

	holder, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err := holder.Begin("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	spWithin(t, "codemap reads", store.TrendsHookBusy, func() {
		if !store.TrendsWriteOrSpool(path, read("c.go")) {
			t.Error("locked write was neither written nor queued")
		}
	})
	spWithin(t, "codemap.LogOutlineServed", store.TrendsHookBusy, func() {
		codemap.LogOutlineServed(snap, "d.go", 100, 100, spUUID1)
	})
	bad := read("x.go")
	bad.Then = "no_such_then"
	if store.TrendsSpool(snap, bad) {
		t.Error("a row with an unknown follow-up was queued")
	}
	got := spoolPending(t, snap)
	if len(got) != 2 {
		t.Fatalf("queued %d rows, want 2: %v", len(got), got)
	}
	for _, name := range got {
		if !strings.HasSuffix(name, ".pending3") {
			t.Errorf("code-map row queued as %s, readable by a drain that does not know it", name)
		}
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	dir := store.TrendsSpoolDir(snap)
	saved := map[string][]byte{}
	for _, name := range got {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		saved[name] = data
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 2 {
		t.Errorf("drain wrote %d rows, want 2", n)
	}
	store.TrendsSpoolDrain(db, snap, time.Minute)
	check := func(stage string) {
		t.Helper()
		if n := spInt(t, db, "SELECT COUNT(*) FROM codemap_reads WHERE event_id = 7"); n != 3 {
			t.Errorf("%s: codemap_reads has %d rows, want 3", stage, n)
		}
		if n := spInt(t, db, "SELECT reads_after FROM codemap_events WHERE id = 7"); n != 3 {
			t.Errorf("%s: reads_after = %d, want 3", stage, n)
		}
		if n := spInt(t, db, "SELECT COUNT(*) FROM codemap_events WHERE kind = 'reread_outline' AND status = 'served'"); n != 1 {
			t.Errorf("%s: %d outline rows, want 1", stage, n)
		}
		if got := spoolPending(t, snap); len(got) != 0 {
			t.Errorf("%s: %d files left in the queue", stage, len(got))
		}
		for _, table := range []string{"trends_spool_receipts", "trends_spool_receipts_v3"} {
			if n := spInt(t, db, "SELECT COUNT(*) FROM "+table); n != 0 {
				t.Errorf("%s: %d receipts left in %s after the .pending3 files are gone", stage, n, table)
			}
		}
	}
	check("drained")

	// The drain committed but could not remove the files (an antivirus held
	// them): the rows are in, the receipts and the files stay.
	restore := func() {
		t.Helper()
		for name, data := range saved {
			if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	restore()
	for name := range saved {
		id, _ := store.TrendsSpoolID(name)
		if _, err := db.Exec("INSERT INTO trends_spool_receipts_v3 (id) VALUES (?)", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	// A 6.1.0 collect sweeps its receipt table: it deletes every receipt whose
	// .pending or .pending2 file is gone, and knows no .pending3.
	ids, err := db.Query("SELECT id FROM trends_spool_receipts")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range ids {
		id := r[0].(string)
		_, e1 := os.Lstat(filepath.Join(dir, id+".pending"))
		_, e2 := os.Lstat(filepath.Join(dir, id+".pending2"))
		if os.IsNotExist(e1) && os.IsNotExist(e2) {
			if _, err := db.Exec("DELETE FROM trends_spool_receipts WHERE id = ?", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if n := spInt(t, db, "SELECT COUNT(*) FROM trends_spool_receipts_v3"); n != 2 {
		t.Errorf("%d .pending3 receipts survived a 6.1.0 sweep, want 2", n)
	}
	store.TrendsSpoolDrain(db, snap, time.Minute)
	check("receipts kept")

	// The receipts lost anyway: the replayed rows are idempotent.
	restore()
	store.TrendsSpoolDrain(db, snap, time.Minute)
	check("receipts lost")
}

// A queued record is replayed only into the tables hooks write, with plain
// column names: a damaged or foreign file is removed, not executed.
func TestSpoolDrainRefusesForeignRecords(t *testing.T) {
	snap := t.TempDir()
	db := spoolDB(t, snap)
	dir := store.TrendsSpoolDir(snap)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := map[string]string{
		"aa": `{"id":"aa","table":"session_log","cols":["date"],"vals":[{"t":"s","v":"x"}]}`,
		"bb": `{"id":"bb","table":"bash_coverage","cols":["gate) VALUES ('x');--"],"vals":[{"t":"s","v":"x"}]}`,
		"cc": `{"id":"zz","table":"bash_coverage","cols":["gate"],"vals":[{"t":"s","v":"x"}]}`,
		"dd": `not json`,
	}
	for id, body := range bad {
		if err := os.WriteFile(filepath.Join(dir, id+".pending"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n := store.TrendsSpoolDrain(db, snap, time.Minute); n != 0 {
		t.Errorf("drain wrote %d foreign rows", n)
	}
	if got := spoolPending(t, snap); len(got) != 0 {
		t.Errorf("foreign files kept: %v", got)
	}
	if n := spInt(t, db, "SELECT COUNT(*) FROM bash_coverage"); n != 0 {
		t.Errorf("bash_coverage has %d rows", n)
	}
}
