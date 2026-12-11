package cmdmisc

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// cacheWrite creates p (and its folders) holding s.
func cacheWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cacheWant fails unless p holds s.
func cacheWant(t *testing.T, p, s string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil || string(b) != s {
		t.Fatalf("%s: got %q, %v; want %q", p, b, err, s)
	}
}

func cacheGone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatalf("%s still exists (%v)", p, err)
	}
}

// cacheJunction makes link a junction to target (no privilege needed).
func cacheJunction(t *testing.T, link, target string) {
	t.Helper()
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("cannot create a junction: %v %s", err, out)
	}
}

func TestCacheRootMovesTheOldFolder(t *testing.T) {
	snap := t.TempDir()
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	cacheWrite(t, filepath.Join(old, transcript.ComputeCacheName), "projections")
	cacheWrite(t, filepath.Join(old, "detect", "findings", "a.json"), "{}")

	root := transcript.CacheRoot(snap)
	if root != filepath.Join(snap, "tokopt") {
		t.Fatalf("cacheRoot = %s", root)
	}
	cacheWant(t, filepath.Join(root, transcript.ComputeCacheName), "projections")
	cacheWant(t, filepath.Join(root, "detect", "findings", "a.json"), "{}")
	cacheGone(t, old)

	// Once per process: an old folder made again later stays for the build's
	// delayed removal.
	cacheWrite(t, filepath.Join(old, "late"), "x")
	if transcript.CacheRoot(snap) != root {
		t.Fatal("cacheRoot changed")
	}
	cacheWant(t, filepath.Join(old, "late"), "x")
}

func TestCacheRootKeepsAnExistingNewFolder(t *testing.T) {
	snap := t.TempDir()
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	cacheWrite(t, filepath.Join(old, transcript.ComputeCacheName), "old")
	cacheWrite(t, filepath.Join(snap, "tokopt", transcript.ComputeCacheName), "new")

	if transcript.CacheMoveLegacy(snap) {
		t.Fatal("moved over an existing folder")
	}
	cacheWant(t, filepath.Join(snap, "tokopt", transcript.ComputeCacheName), "new")
	cacheWant(t, filepath.Join(old, transcript.ComputeCacheName), "old")
}

func TestCacheRootLeavesALinkedOldFolder(t *testing.T) {
	snap, elsewhere := t.TempDir(), t.TempDir()
	cacheWrite(t, filepath.Join(elsewhere, transcript.ComputeCacheName), "theirs")
	cacheJunction(t, filepath.Join(snap, platform.LegacyCacheDirName), elsewhere)

	if transcript.CacheMoveLegacy(snap) {
		t.Fatal("moved a junction")
	}
	cacheGone(t, filepath.Join(snap, "tokopt"))
	cacheWant(t, filepath.Join(snap, platform.LegacyCacheDirName, transcript.ComputeCacheName), "theirs")
	cacheWant(t, filepath.Join(elsewhere, transcript.ComputeCacheName), "theirs")

	// Nor is it deleted, whatever its age.
	if err := os.MkdirAll(filepath.Join(snap, "tokopt"), 0o700); err != nil {
		t.Fatal(err)
	}
	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	cacheWant(t, filepath.Join(elsewhere, transcript.ComputeCacheName), "theirs")
	if !PgIsReparse(filepath.Join(snap, platform.LegacyCacheDirName)) {
		t.Fatal("the junction is gone")
	}
}

// A file held open inside the old folder: the rename fails, the caches start
// fresh in the new folder, the old one is untouched until it is released.
func TestCacheRootHeldOldFolderStartsFresh(t *testing.T) {
	snap := t.TempDir()
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	held := filepath.Join(old, "detect", "findings", "a.json")
	cacheWrite(t, held, "{}")
	cacheWrite(t, filepath.Join(old, transcript.ComputeCacheName), "projections")
	f, err := os.Open(held)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	root := transcript.CacheRoot(snap)
	cacheGone(t, root) // nothing moved; users make it when they first write
	c := platform.CacheDBOpen(filepath.Join(root, transcript.ComputeCacheName), time.Second)
	if c == nil {
		t.Fatal("no fresh cache in the new folder")
	}
	_ = c.Close()
	cacheWant(t, filepath.Join(old, transcript.ComputeCacheName), "projections")

	// Past the grace, still held: the removal's rename fails as well.
	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	cacheWant(t, held, "{}")
	cacheWant(t, filepath.Join(old, transcript.ComputeCacheName), "projections")

	f.Close()
	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	cacheGone(t, old)
	if !platform.PgIsRealDir(root) {
		t.Fatal("the new folder is gone")
	}
}

func TestCacheRemoveLegacyWaitsForTheGrace(t *testing.T) {
	snap := t.TempDir()
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	cacheWrite(t, filepath.Join(old, "sub", "f"), "x")

	// No new folder yet: never removed.
	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	cacheWant(t, filepath.Join(old, "sub", "f"), "x")

	if err := os.MkdirAll(filepath.Join(snap, "tokopt"), 0o700); err != nil {
		t.Fatal(err)
	}
	transcript.CacheRemoveLegacy(snap, time.Now())
	cacheWant(t, filepath.Join(old, "sub", "f"), "x")

	// One file written within the grace keeps the whole folder.
	stale := time.Now().Add(-3 * time.Hour)
	for _, p := range []string{filepath.Join(old, "sub"), old} {
		if err := os.Chtimes(p, stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	transcript.CacheRemoveLegacy(snap, time.Now())
	cacheWant(t, filepath.Join(old, "sub", "f"), "x")

	if err := os.Chtimes(filepath.Join(old, "sub", "f"), stale, stale); err != nil {
		t.Fatal(err)
	}
	transcript.CacheRemoveLegacy(snap, time.Now())
	cacheGone(t, old)
	if entries, _ := os.ReadDir(snap); len(entries) != 1 {
		t.Fatalf("left behind: %v", entries)
	}
}

// A junction inside the old folder is removed as a link: its target survives.
func TestCacheRemoveLegacyNeverFollowsALink(t *testing.T) {
	snap, elsewhere := t.TempDir(), t.TempDir()
	cacheWrite(t, filepath.Join(elsewhere, "keep"), "mine")
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	cacheWrite(t, filepath.Join(old, "f"), "x")
	cacheJunction(t, filepath.Join(old, "link"), elsewhere)
	if err := os.MkdirAll(filepath.Join(snap, "tokopt"), 0o700); err != nil {
		t.Fatal(err)
	}

	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	cacheGone(t, old)
	cacheWant(t, filepath.Join(elsewhere, "keep"), "mine")
}

func TestCacheRemoveLegacySweepsTrash(t *testing.T) {
	snap, elsewhere := t.TempDir(), t.TempDir()
	cacheWrite(t, filepath.Join(elsewhere, "keep"), "mine")
	trash := filepath.Join(snap, platform.LegacyCacheDirName+transcript.CacheTrashInfix+"123")
	cacheWrite(t, filepath.Join(trash, "a", "b"), "x")
	linked := filepath.Join(snap, platform.LegacyCacheDirName+transcript.CacheTrashInfix+"456")
	cacheJunction(t, linked, elsewhere)
	cacheWrite(t, filepath.Join(snap, "unrelated"+transcript.CacheTrashInfix+"1", "f"), "x")

	transcript.CacheRemoveLegacy(snap, time.Now())
	cacheGone(t, trash)
	cacheWant(t, filepath.Join(elsewhere, "keep"), "mine")
	cacheWant(t, filepath.Join(snap, "unrelated"+transcript.CacheTrashInfix+"1", "f"), "x")
}

// An older binary still running keeps its open database through the move
// attempt and the removal attempt; after a move it starts cold in a folder it
// makes again, next to the new one.
func TestCacheRootOlderBinaryMeanwhile(t *testing.T) {
	snap := t.TempDir()
	old := filepath.Join(snap, platform.LegacyCacheDirName)
	oldDB := filepath.Join(old, analytics.DbFileCacheName)
	conn := platform.CacheDBOpen(oldDB, time.Second)
	if conn == nil {
		t.Fatal("cannot open the old binary's cache")
	}
	if err := conn.Exec("CREATE TABLE t (v TEXT); INSERT INTO t VALUES ('before')"); err != nil {
		t.Fatal(err)
	}

	root := transcript.CacheRoot(snap)
	transcript.CacheRemoveLegacy(snap, time.Now().Add(48*time.Hour))
	if err := conn.Exec("INSERT INTO t VALUES ('after')"); err != nil {
		t.Fatalf("the old binary lost its database: %v", err)
	}
	if n, ok := platform.CacheDBInt(conn, "SELECT count(*) FROM t"); !ok || n != 2 {
		t.Fatalf("rows = %d, %v", n, ok)
	}
	_ = conn.Close()
	if !platform.PgIsRealDir(old) {
		t.Fatal("the old folder went while it was open")
	}
	fc := analytics.DbOpenFileCache(root)
	if fc == nil {
		t.Fatal("no cache in the new folder")
	}
	analytics.DbFileCacheClose(fc)

	// The other order: the move wins, then the older binary writes again.
	snap2 := t.TempDir()
	cacheWrite(t, filepath.Join(snap2, platform.LegacyCacheDirName, "f"), "x")
	root2 := transcript.CacheRoot(snap2)
	cacheWant(t, filepath.Join(root2, "f"), "x")
	conn = platform.CacheDBOpen(filepath.Join(snap2, platform.LegacyCacheDirName, analytics.DbFileCacheName), time.Second)
	if conn == nil {
		t.Fatal("the old binary cannot make its folder again")
	}
	if err := conn.Exec("CREATE TABLE t (v TEXT)"); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	cacheWant(t, filepath.Join(root2, "f"), "x")
}
