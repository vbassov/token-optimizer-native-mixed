package transcript

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func computeTestStore(t *testing.T, root string) *computeStore {
	t.Helper()
	s := openComputeStore(root)
	if s == nil {
		t.Fatal("store did not open")
	}
	t.Cleanup(func() { s.close() })
	return s
}

func computeTestInt(t *testing.T, s *computeStore, q string) int64 {
	t.Helper()
	v, ok := platform.CacheDBInt(s.c, q)
	if !ok {
		t.Fatalf("%s: failed", q)
	}
	return v
}

// computeTestV1 writes a layout-1 compute-cache.db under root.
func computeTestV1(t *testing.T, root string, projections map[string]string) {
	t.Helper()
	c := platform.CacheDBOpen(filepath.Join(root, ComputeCacheName), computeCacheBusy)
	if c == nil {
		t.Fatal("open")
	}
	const tab = ` (key TEXT PRIMARY KEY, size INTEGER NOT NULL, mtime INTEGER NOT NULL,
		used INTEGER NOT NULL, deps BLOB NOT NULL, data BLOB NOT NULL);`
	sql := "CREATE TABLE results" + tab + "CREATE TABLE projections" + tab +
		"INSERT INTO results VALUES ('k', 1, 2, 3, x'', x'00');"
	for k, v := range projections {
		sql += "INSERT INTO projections VALUES ('" + k + "', 10, 20, 30, x'', CAST('" + v + "' AS BLOB));"
	}
	if err := c.Exec(sql + "PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// A layout-1 file (uncompressed, keyed on the exe hash) is put aside and a
// layout-2 file made; the dashboard's migration copies the old projections of
// the current format (compressed) and deletes the old file. With a WAL still
// there the old file is deleted outright, the WAL first. A newer layout is
// left alone.
func TestComputeStoreReplacesOldLayout(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, ComputeCacheName)
	cur := "session|v" + pyx.Itoa64(int64(FormatVersion)) + `|c:\p\a.jsonl`
	computeTestV1(t, root, map[string]string{cur: `{"x":1}` + "\n", `session|v0|c:\p\a.jsonl`: "old"})

	s := computeTestStore(t, root)
	if _, err := os.Stat(path + computeOldSuffix); err != nil {
		t.Fatalf("old file not put aside: %v", err)
	}
	if n := s.migrateOld(path + computeOldSuffix); n != 1 {
		t.Fatalf("migrated %d projections, want 1", n)
	}
	if _, got, ok := s.lookup("projections", cur, 10, 20); !ok || string(got) != `{"x":1}`+"\n" {
		t.Fatalf("migrated projection: ok=%v %q", ok, got)
	}
	if v := computeTestInt(t, s, "SELECT COUNT(*) FROM projections WHERE path = 'c:\\p\\a.jsonl' AND ver = "+pyx.Itoa64(int64(FormatVersion))); v != 1 {
		t.Fatalf("migrated row has %d matching path/ver", v)
	}
	if _, err := os.Stat(path + computeOldSuffix); !os.IsNotExist(err) {
		t.Fatalf("old file kept after the migration: %v", err)
	}
	s.close()

	// An old file already aside (its migration not run yet): the new old file
	// is deleted, the one aside is left for the migration.
	root = t.TempDir()
	path = filepath.Join(root, ComputeCacheName)
	computeTestV1(t, root, nil)
	if err := os.WriteFile(path+computeOldSuffix, []byte("aside"), 0o600); err != nil {
		t.Fatal(err)
	}

	s = computeTestStore(t, root)
	if b, err := os.ReadFile(path + computeOldSuffix); err != nil || string(b) != "aside" {
		t.Fatalf("the file aside changed: %q %v", b, err)
	}
	if n := s.migrateOld(path + computeOldSuffix); n != 0 {
		t.Fatalf("migrated %d rows from a file that is not a database", n)
	}
	if _, err := os.Stat(path + computeOldSuffix); !os.IsNotExist(err) {
		t.Fatalf("an unreadable file aside was kept: %v", err)
	}
	if v := computeTestInt(t, s, "PRAGMA user_version"); v != computeSchema {
		t.Fatalf("user_version %d", v)
	}
	if v := computeTestInt(t, s, "PRAGMA auto_vacuum"); v != 2 {
		t.Fatalf("auto_vacuum %d, want 2 (incremental)", v)
	}
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM results"); n != 0 {
		t.Fatalf("%d old rows kept", n)
	}
	s.close()

	// A newer tokopt's layout: not opened, not deleted.
	other := t.TempDir()
	op := filepath.Join(other, ComputeCacheName)
	c := platform.CacheDBOpen(op, computeCacheBusy)
	if err := c.Exec("CREATE TABLE x (a); PRAGMA user_version=3"); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if openComputeStore(other) != nil {
		t.Fatal("a newer layout was opened")
	}
	if _, err := os.Stat(op); err != nil {
		t.Fatalf("a newer layout was deleted: %v", err)
	}
}

// What is stored comes back byte for byte, compressed on disk; a changed
// size or mtime is a miss.
func TestComputeStoreRoundTrip(t *testing.T) {
	s := computeTestStore(t, t.TempDir())
	data := []byte(strings.Repeat(`{"type":"assistant","message":{"usage":{"input_tokens":12}}}`+"\n", 2000))
	deps := []byte(`{"m":[]}`)
	s.store("results", computeRow{key: "k1", kind: "session", ver: 1, path: `c:\x.jsonl`}, 10, 20, deps, data)
	gotDeps, got, ok := s.lookup("results", "k1", 10, 20)
	if !ok || !bytes.Equal(got, data) || !bytes.Equal(gotDeps, deps) {
		t.Fatalf("round trip: ok=%v, %d bytes back of %d", ok, len(got), len(data))
	}
	if stored := computeTestInt(t, s, "SELECT length(data) FROM results"); stored*5 > int64(len(data)) {
		t.Fatalf("stored %d bytes for %d: not compressed", stored, len(data))
	}
	if _, _, ok := s.lookup("results", "k1", 11, 20); ok {
		t.Fatal("served for another size")
	}
	s.store("projections", computeRow{key: "p", kind: "session", ver: FormatVersion, path: `c:\x.jsonl`}, 1, 2, nil, []byte{})
	if _, got, ok := s.lookup("projections", "p", 1, 2); !ok || len(got) != 0 {
		t.Fatalf("empty projection: ok=%v len=%d", ok, len(got))
	}
}

// Maintenance deletes rows of missing transcripts, then the least recently
// used rows past the cap, never the rows in use; prune deletes rows of
// another version once the grace hour is over.
func TestComputeStoreMaintain(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.jsonl")
	if err := os.WriteFile(live, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(dir, "gone.jsonl")
	s := computeTestStore(t, t.TempDir())
	blob := func(seed byte) []byte { // incompressible, so bytes ~ 64 KB
		b := make([]byte, 64<<10)
		x := uint32(seed) + 1
		for i := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[i] = byte(x)
		}
		return b
	}
	now := time.Now()
	for i := range 10 {
		key := "r" + pyx.Itoa64(int64(i))
		s.store("projections", computeRow{key: key, kind: "session", ver: FormatVersion, path: live}, 1, 1, nil, blob(byte(i)))
		// r0 is the least recently used, r9 the most.
		if err := s.c.Exec("UPDATE projections SET used=" + pyx.Itoa64(now.Unix()-int64(100-i)) + " WHERE key='" + key + "'"); err != nil {
			t.Fatal(err)
		}
	}
	s.store("results", computeRow{key: "g", kind: "session", ver: 1, path: gone}, 1, 1, nil, []byte("{}"))

	st := s.maintain(now, 6*(64<<10)+(64<<10)/2)
	if st.missing != 1 {
		t.Fatalf("missing=%d, want 1", st.missing)
	}
	if _, _, ok := s.lookup("results", "g", 1, 1); ok {
		t.Fatal("row of a deleted transcript kept")
	}
	left := map[string]bool{}
	rows, _, _ := s.c.Prepare("SELECT key FROM projections")
	for rows.Step() {
		left[rows.ColumnText(0)] = true
	}
	_ = rows.Close()
	if st.evicted == 0 || len(left) > 5 {
		t.Fatalf("evicted %d, %d left: %v", st.evicted, len(left), left)
	}
	for i := 10 - len(left); i < 10; i++ {
		if !left["r"+pyx.Itoa64(int64(i))] {
			t.Fatalf("a recently used row was evicted before an older one: %v", left)
		}
	}
	// A second pass the same day does not stat the paths again.
	if st := s.maintain(now, 1<<40); st.missing != 0 || st.evicted != 0 {
		t.Fatalf("second pass: %+v", st)
	}

	// Rows of another version go once unused for the grace hour.
	old := now.Unix() - 2*3600
	s.store("results", computeRow{key: "v0", kind: "session", ver: 999, path: live}, 1, 1, nil, []byte("{}"))
	s.store("results", computeRow{key: "v1", kind: "session", ver: ScanVerSession, path: live}, 1, 1, nil, []byte("{}"))
	s.store("results", computeRow{key: "v2", kind: "session", ver: 999, path: live}, 1, 1, nil, []byte("{}"))
	if err := s.c.Exec("UPDATE results SET used=" + pyx.Itoa64(old) + " WHERE key IN ('v0','v1');DELETE FROM meta WHERE k='pruned'"); err != nil {
		t.Fatal(err)
	}
	s.prune(now)
	for key, want := range map[string]bool{"v0": false, "v1": true, "v2": true} {
		if _, _, ok := s.lookup("results", key, 1, 1); ok != want {
			t.Fatalf("%s: kept=%v, want %v", key, ok, want)
		}
	}
}

// Prune deletes the rows of another version (any kind, either side of the
// current one) through the (ver, kind) index, which a file made without it
// gets at its first prune; current rows stay, and projections go at most
// computePruneProjections per run.
func TestComputeStorePrune(t *testing.T) {
	s := computeTestStore(t, t.TempDir())
	// A file from before the index.
	if err := s.c.Exec("DROP INDEX results_ver; DROP INDEX projections_ver"); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old, recent := now.Unix()-2*3600, now.Unix()-60
	ins := func(table, key, kind string, ver, used int64) {
		t.Helper()
		if err := s.c.Exec("INSERT INTO " + table + " VALUES ('" + key + "', '" + kind + "', " + pyx.Itoa64(ver) +
			", 'p', 1, 1, " + pyx.Itoa64(used) + ", 1, x'', x'')"); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]bool{} // results key -> kept
	for _, k := range []string{"session", "turns", "product", "counted"} {
		v := scanVersion(k)
		ins("results", k+"-cur", k, v, old)
		ins("results", k+"-lo", k, v-1, old)
		ins("results", k+"-hi", k, v+1, old)
		ins("results", k+"-hi-recent", k, v+1, recent) // another version may still be running
		want[k+"-cur"], want[k+"-lo"], want[k+"-hi"], want[k+"-hi-recent"] = true, false, false, true
	}
	for _, k := range []string{"aaa", "zzz"} { // a kind this binary does not know
		ins("results", k, k, scanVersion("session"), old)
		want[k] = false
	}
	ins("results", "expired", "session", scanVersion("session"), now.Unix()-int64(computeCacheTTL/time.Second)-60)
	want["expired"] = false
	for i := range computePruneProjections + 30 {
		ins("projections", "p"+pyx.Itoa64(int64(i)), "session", int64(FormatVersion)+1, old)
	}
	ins("projections", "cur", "session", int64(FormatVersion), old)

	if err := s.c.Exec("DELETE FROM meta WHERE k='pruned'"); err != nil {
		t.Fatal(err)
	}
	s.prune(now)
	for key, kept := range want {
		if n := computeTestInt(t, s, "SELECT COUNT(*) FROM results WHERE key='"+key+"'"); (n == 1) != kept {
			t.Errorf("results %s: kept=%v, want %v", key, n == 1, kept)
		}
	}
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM projections"); n != 31 {
		t.Errorf("%d projections left after one prune, want 31 (%d deleted at most)", n, computePruneProjections)
	}
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name IN ('results_ver','projections_ver')"); n != 2 {
		t.Errorf("%d of 2 ver indexes after the prune", n)
	}
	if err := s.c.Exec("DELETE FROM meta WHERE k='pruned'"); err != nil {
		t.Fatal(err)
	}
	s.prune(now)
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM projections"); n != 1 {
		t.Errorf("%d projections left after two prunes, want 1 (the current one)", n)
	}

	// No full scan of either table.
	for _, table := range computeTables {
		st, _, err := s.c.Prepare("EXPLAIN QUERY PLAN " + strings.TrimSuffix(computePruneSQL(table, now.Unix()), ";"))
		if err != nil {
			t.Fatal(err)
		}
		for st.Step() {
			if d := st.ColumnText(3); strings.HasPrefix(d, "SCAN ") && strings.Contains(d, table) {
				t.Errorf("%s prune plan scans the table: %s", table, d)
			}
		}
		_ = st.Close()
	}
}

// dropMissing deletes the rows of every transcript that is gone, in both
// tables, in one statement per table, and only those; a later pass reuses the
// staging table without carrying its paths over.
func TestComputeStoreDropMissing(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "live.jsonl")
	if err := os.WriteFile(live, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := computeTestStore(t, t.TempDir())
	put := func(key, path string) {
		s.store("results", computeRow{key: key, kind: "session", ver: ScanVerSession, path: path}, 1, 1, nil, []byte("{}"))
		s.store("projections", computeRow{key: key, kind: "session", ver: FormatVersion, path: path}, 1, 1, nil, []byte("{}"))
	}
	put("live", live)
	for _, name := range []string{"a", "b", "c"} {
		put(name, filepath.Join(dir, name+".jsonl"))
	}
	if n := s.dropMissing(time.Now().Unix()); n != 3 {
		t.Fatalf("dropMissing = %d, want 3", n)
	}
	for _, table := range computeTables {
		if n := computeTestInt(t, s, "SELECT COUNT(*) FROM "+table); n != 1 {
			t.Errorf("%s: %d rows left, want 1", table, n)
		}
		if _, _, ok := s.lookup(table, "live", 1, 1); !ok {
			t.Errorf("%s: the live transcript's row was deleted", table)
		}
	}
	if v := computeTestInt(t, s, "SELECT COUNT(*) FROM meta WHERE k='paths'"); v != 1 {
		t.Error("a complete pass did not record its time")
	}

	put("d", filepath.Join(dir, "d.jsonl"))
	if n := s.dropMissing(time.Now().Unix()); n != 1 {
		t.Fatalf("second dropMissing = %d, want 1", n)
	}
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM temp.compute_missing"); n != 1 {
		t.Errorf("staging table holds %d paths, want 1 (this pass's)", n)
	}
	if n := computeTestInt(t, s, "SELECT COUNT(*) FROM results"); n != 1 {
		t.Errorf("results: %d rows left after the second pass, want 1", n)
	}
}

// Batched stores (the dashboard build) reach the file through the timer, the
// byte cap, the maintenance, stop and close: another connection then sees
// every row once, and its writer gets the lock without the batch ending
// first. Right after a batch no new one opens (the gap): a store commits on
// its own. When another writer holds the lock past the busy timeout, the store
// is dropped, not retried in autocommit. Without batching each store commits
// on its own.
func TestComputeStoreBatch(t *testing.T) {
	root := t.TempDir()
	s := computeTestStore(t, root)
	other := platform.CacheDBOpen(filepath.Join(root, ComputeCacheName), 2*time.Second)
	if other == nil {
		t.Fatal("second connection")
	}
	defer func() { _ = other.Close() }()
	seen := func() int64 {
		v, ok := platform.CacheDBInt(other, "SELECT COUNT(*) FROM results")
		if !ok {
			t.Fatal("count from the other connection")
		}
		return v
	}
	open := func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.inTx }
	src := filepath.Join(root, "x.jsonl") // exists: the maintenance keeps its rows
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(key string, data []byte) {
		s.store("results", computeRow{key: key, kind: "session", ver: ScanVerSession, path: src}, 1, 1, nil, data)
	}
	stop := ComputeCacheBatch()
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	saved := ComputeDB
	ComputeDB = s // stop commits the process's store
	defer func() { ComputeDB = saved }()

	put("timer", []byte("{}"))
	if !open() || seen() != 0 {
		t.Fatalf("first store: batch open %v, %d rows visible", open(), seen())
	}
	deadline := time.Now().Add(5 * time.Second)
	for seen() != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if seen() != 1 || open() {
		t.Fatalf("timer: %d rows visible, batch open %v", seen(), open())
	}

	big := make([]byte, computeBatchBytes) // incompressible: over the cap alone
	x := uint32(7)
	for i := range big {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		big[i] = byte(x)
	}
	put("cap", big)
	if open() || seen() != 2 {
		t.Fatalf("byte cap: batch open %v, %d rows visible", open(), seen())
	}

	put("gap", []byte("{}")) // right after the commit
	if open() || seen() != 3 {
		t.Fatalf("gap: batch open %v, %d rows visible", open(), seen())
	}
	gap := func() { time.Sleep(computeBatchGap + 5*time.Millisecond) }

	gap()
	put("maintain", []byte("{}"))
	if !open() {
		t.Fatal("no batch after the gap")
	}
	if st := s.maintain(time.Now(), 1<<40); open() || seen() != 4 || st.evicted != 0 {
		t.Fatalf("maintain: batch open %v, %d rows visible, %+v", open(), seen(), st)
	}

	gap()
	put("writer", []byte("{}"))
	if err := other.Exec("BEGIN IMMEDIATE; INSERT INTO meta VALUES ('w', 1); COMMIT"); err != nil {
		t.Fatalf("a writer waiting on the batch: %v", err)
	}
	if seen() != 5 {
		t.Fatalf("writer: %d rows visible", seen())
	}

	// Another writer holds the lock past the busy timeout, then lets go while
	// an autocommit retry would still be waiting: the row must not be there.
	gap()
	if err := other.Exec("BEGIN IMMEDIATE; INSERT INTO meta VALUES ('b', 1)"); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(computeCacheBusy + 150*time.Millisecond)
		released <- other.Exec("COMMIT")
	}()
	put("busy", []byte("{}"))
	busyOpen := open()
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if busyOpen || seen() != 5 {
		t.Fatalf("BEGIN failed: batch open %v, %d rows visible (want the store dropped)", busyOpen, seen())
	}

	gap()
	put("stop", []byte("{}"))
	stop()
	stop = nil
	if open() || seen() != 6 {
		t.Fatalf("stop: batch open %v, %d rows visible", open(), seen())
	}
	put("plain", []byte("{}"))
	if open() || seen() != 7 {
		t.Fatalf("no batching: batch open %v, %d rows visible", open(), seen())
	}

	stop = ComputeCacheBatch()
	gap()
	put("close", []byte("{}"))
	if !open() {
		t.Fatal("no batch before close")
	}
	s.mu.Lock()
	s.close()
	s.mu.Unlock()
	if seen() != 8 {
		t.Fatalf("close: %d rows visible", seen())
	}
	if n, _ := platform.CacheDBInt(other, "SELECT COUNT(DISTINCT key) FROM results"); n != 8 {
		t.Fatalf("%d distinct keys of 8 rows", n)
	}
}

// Free pages are given back to the disk once they are a large share of it.
func TestComputeStoreVacuum(t *testing.T) {
	root := t.TempDir()
	s := computeTestStore(t, root)
	b := make([]byte, 1<<20)
	for i := range 40 {
		x := uint32(i) + 7
		for j := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[j] = byte(x)
		}
		s.store("projections", computeRow{key: "p" + pyx.Itoa64(int64(i)), kind: "session", ver: FormatVersion, path: "x"}, 1, 1, nil, b)
	}
	if err := s.c.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(filepath.Join(root, ComputeCacheName))
	if err := s.c.Exec("DELETE FROM projections WHERE key != 'p0'"); err != nil {
		t.Fatal(err)
	}
	if !s.vacuum() {
		t.Fatal("no vacuum with most of the file free")
	}
	after, _ := os.Stat(filepath.Join(root, ComputeCacheName))
	if after.Size()*4 > before.Size() {
		t.Fatalf("file %d -> %d bytes", before.Size(), after.Size())
	}
	if _, got, ok := s.lookup("projections", "p0", 1, 1); !ok || len(got) != 1<<20 {
		t.Fatal("the kept row was lost")
	}
}
