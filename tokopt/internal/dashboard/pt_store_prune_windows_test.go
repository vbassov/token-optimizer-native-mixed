//go:build windows

package dashboard

// Delete safety of the session-store prune (pt_store_prune_windows.go).
// Everything lives under t.TempDir(); the real data folder is never resolved.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

var spSQLite = append([]byte("SQLite format 3\x00"), make([]byte, 100)...)

func spFile(t *testing.T, path string, body []byte, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// spSpool makes dir/<name>.spool holding one .pending event of the given age.
func spSpool(t *testing.T, dir, name string, pending, mtime time.Time) {
	t.Helper()
	spool := filepath.Join(dir, name+".spool")
	if err := os.Mkdir(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	spFile(t, filepath.Join(spool, "e1.pending"), []byte("{}"), pending)
	if err := os.Chtimes(spool, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func spExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestStorePruneDeletesOnlyOldIdleStoresOfThePlugin(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "session-store")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old, recent, ancient := now.Add(-72*time.Hour), now.Add(-time.Hour), now.Add(-40*24*time.Hour)
	at := func(name string) string { return filepath.Join(dir, name) }

	// Pruned: old, idle, ours.
	spFile(t, at("gone.db"), spSQLite, old)
	spFile(t, at("gone.db-shm"), []byte("shm"), old)
	spSpool(t, dir, "gone", ancient, old)
	spFile(t, at("empty.db"), nil, old)
	spSpool(t, dir, "orphan", ancient, old) // a queue without a store

	// Kept.
	spFile(t, at("fresh.db"), spSQLite, recent)
	spFile(t, at("wal.db"), spSQLite, old)
	spFile(t, at("wal.db-wal"), []byte("wal"), old)
	spFile(t, at("live.db"), spSQLite, old) // the caller's session
	spFile(t, at("notdb.db"), []byte("not a database at all"), old)
	spFile(t, at("bad name.db"), spSQLite, old)
	spFile(t, at("queued.db"), spSQLite, old)
	spSpool(t, dir, "queued", recent, old) // an event the next collect may drain
	spFile(t, at("busy.db"), spSQLite, old)
	busy, err := os.Open(at("busy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { busy.Close() })
	spFile(t, at("readonly.db"), spSQLite, old)
	if err := os.Chmod(at("readonly.db"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(at("readonly.db"), 0o600) })
	outside := filepath.Join(root, "outside.db")
	spFile(t, outside, spSQLite, old)
	if err := os.Link(outside, at("linked.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(outside, old, old); err != nil {
		t.Fatal(err)
	}

	n := store.PtPruneOldStores(dir, "live", now, now.Add(-48*time.Hour), now.Add(time.Minute))

	if n != 2 {
		t.Errorf("deleted %d stores, want 2 (gone, empty)", n)
	}
	for _, p := range []string{"gone.db", "gone.db-shm", "gone.spool", "empty.db", "orphan.spool"} {
		if spExists(at(p)) {
			t.Errorf("%s was kept", p)
		}
	}
	for _, p := range []string{"fresh.db", "wal.db", "wal.db-wal", "live.db", "notdb.db", "bad name.db",
		"queued.db", "queued.spool", "busy.db", "readonly.db", "linked.db"} {
		if !spExists(at(p)) {
			t.Errorf("%s was deleted", p)
		}
	}
	if !spExists(outside) {
		t.Error("the file behind a hard link was deleted")
	}
}

// An event queued between ptSpoolPrunable's look and the removal (a resumed
// session) stays, and so does its queue folder; the old files still go.
func TestStorePruneKeepsAnEventQueuedDuringTheRemoval(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	cutoff := now.Add(-48 * time.Hour)
	ancient := now.Add(-40 * 24 * time.Hour)
	spSpool(t, dir, "s", ancient, ancient)
	spool := filepath.Join(dir, "s.spool")
	spFile(t, filepath.Join(spool, "new.pending"), []byte("{}"), now)
	spFile(t, filepath.Join(spool, "new.123.writing"), []byte("{"), now)

	store.PtStoreRemoveSpool(spool, cutoff)

	if spExists(filepath.Join(spool, "e1.pending")) {
		t.Error("the old event was kept")
	}
	for _, name := range []string{"new.pending", "new.123.writing"} {
		if !spExists(filepath.Join(spool, name)) {
			t.Errorf("%s, queued just now, was deleted", name)
		}
	}

	// Once only old files are left, the folder goes too.
	old := now.Add(-72 * time.Hour)
	for _, name := range []string{"new.pending", "new.123.writing"} {
		if err := os.Chtimes(filepath.Join(spool, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	store.PtStoreRemoveSpool(spool, cutoff)
	if spExists(spool) {
		t.Error("an emptied queue folder was kept")
	}
}

func TestStorePruneRefusesALinkedStoreFolder(t *testing.T) {
	root := platform.ResolveLoose(t.TempDir()) // CI temp paths use 8.3 names
	target := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	spFile(t, filepath.Join(target, "gone.db"), spSQLite, old)
	link := filepath.Join(root, "session-store")
	pgTestJunction(t, link, target)

	now := time.Now()
	if n := store.PtPruneOldStores(link, "", now, now.Add(-48*time.Hour), now.Add(time.Minute)); n != 0 {
		t.Errorf("deleted %d stores through a junction", n)
	}
	if !spExists(filepath.Join(target, "gone.db")) {
		t.Error("a store behind a junction was deleted")
	}
}

// spStaleWAL makes dir/<name>.db with the -wal a killed session leaves: the
// files of a live WAL database with uncheckpointed rows, copied while it is
// open. Both get mtime.
func spStaleWAL(t *testing.T, dir, name string, mtime time.Time) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src.db")
	c, err := platform.SqlOpen(src, platform.SqlOpenOpts{Busy: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE t(x)", "INSERT INTO t VALUES (1), (2), (3)"} {
		if err := c.Exec(q); err != nil {
			c.Close()
			t.Fatal(q, err)
		}
	}
	dst := filepath.Join(dir, name+".db")
	for _, suf := range []string{"", "-wal"} {
		data, err := os.ReadFile(src + suf)
		if err != nil {
			c.Close()
			t.Fatal(err)
		}
		spFile(t, dst+suf, data, mtime)
	}
	c.Close()
	if st, err := os.Stat(dst + "-wal"); err != nil || st.Size() == 0 {
		t.Fatalf("no WAL content copied: %v", err)
	}
}

func spPrune(dir string) int {
	now := time.Now()
	return store.PtPruneOldStores(dir, "", now, now.Add(-48*time.Hour), now.Add(time.Minute))
}

func TestStorePruneFoldsAStaleWAL(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-72 * time.Hour)
	spStaleWAL(t, dir, "stale", old)
	spSpool(t, dir, "stale", time.Now().Add(-40*24*time.Hour), old)

	if n := spPrune(dir); n != 1 {
		t.Fatalf("deleted %d stores, want 1", n)
	}
	for _, p := range []string{"stale.db", "stale.db-wal", "stale.db-shm", "stale.spool"} {
		if spExists(filepath.Join(dir, p)) {
			t.Errorf("%s was kept", p)
		}
	}
}

// The usual leftover of a killed session: an empty -wal and a -shm.
func TestStorePruneFoldsAStaleEmptyWAL(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-72 * time.Hour)
	spStaleWAL(t, dir, "s", old)
	spFile(t, filepath.Join(dir, "s.db-wal"), nil, old)
	spFile(t, filepath.Join(dir, "s.db-shm"), make([]byte, 32768), old)

	if n := spPrune(dir); n != 1 {
		t.Fatalf("deleted %d stores, want 1", n)
	}
	for _, p := range []string{"s.db", "s.db-wal", "s.db-shm"} {
		if spExists(filepath.Join(dir, p)) {
			t.Errorf("%s was kept", p)
		}
	}
}

func TestStorePruneKeepsAFreshWAL(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-72 * time.Hour)
	spStaleWAL(t, dir, "s", old)
	now := time.Now()
	if err := os.Chtimes(filepath.Join(dir, "s.db-wal"), now, now); err != nil {
		t.Fatal(err)
	}
	if n := spPrune(dir); n != 0 {
		t.Fatalf("deleted %d stores, want 0", n)
	}
	for _, p := range []string{"s.db", "s.db-wal"} {
		if !spExists(filepath.Join(dir, p)) {
			t.Errorf("%s was deleted", p)
		}
	}
	if st, _ := os.Stat(filepath.Join(dir, "s.db")); !st.ModTime().Equal(old) {
		t.Errorf("the store was touched: mtime %v", st.ModTime())
	}
}

func TestStorePruneKeepsAStaleWALStoreThatIsOpen(t *testing.T) {
	dir := t.TempDir()
	spStaleWAL(t, dir, "s", time.Now().Add(-72*time.Hour))
	h, err := os.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if n := spPrune(dir); n != 0 {
		t.Fatalf("deleted %d stores, want 0", n)
	}
	for _, p := range []string{"s.db", "s.db-wal"} {
		if !spExists(filepath.Join(dir, p)) {
			t.Errorf("%s was deleted", p)
		}
	}
}

func TestStorePruneKeepsAStaleWALStoreWithAYoungPendingEvent(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-72 * time.Hour)
	spStaleWAL(t, dir, "s", old)
	spSpool(t, dir, "s", time.Now().Add(-time.Hour), old)
	if n := spPrune(dir); n != 0 {
		t.Fatalf("deleted %d stores, want 0", n)
	}
	for _, p := range []string{"s.db", "s.db-wal", "s.spool"} {
		if !spExists(filepath.Join(dir, p)) {
			t.Errorf("%s was deleted", p)
		}
	}
}

func TestStoreRetentionHoursKnob(t *testing.T) {
	for raw, want := range map[string]int64{"": 48, "1_0": 48, "abc": 48, "0": 1, "-5": 1, "72": 72, "99999": 720} {
		t.Setenv("TOKEN_OPTIMIZER_CACHE_RETENTION_HOURS", raw)
		if got := store.PtStoreRetentionHours(); got != want {
			t.Errorf("%q: %d hours, want %d", raw, got, want)
		}
	}
}
