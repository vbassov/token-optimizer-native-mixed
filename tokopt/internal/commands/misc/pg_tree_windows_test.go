package cmdmisc

// Data-integrity checks of the purge / archive-cleanup / cleanup delete
// primitives: a junction is never followed into and deleted through, a
// linked root is refused, containment fails closed. Everything lives under
// t.TempDir(); no process is started and the real home is never resolved.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func pgTestFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("keep"), 0o666); err != nil {
		t.Fatal(err)
	}
}

func pgTestExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func TestPgRemoveTreeNeverFollowsAJunction(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	keep := filepath.Join(outside, "keep.txt")
	pgTestFile(t, keep)
	root := filepath.Join(tmp, "root")
	pgTestFile(t, filepath.Join(root, "a", "b", "file.txt"))
	testkit.PgTestJunction(t, filepath.Join(root, "a", "j"), outside)
	if !PgIsReparse(filepath.Join(root, "a", "j")) {
		t.Fatal("the junction does not read as a reparse point")
	}
	if err := PgRemoveTree(root); err != nil {
		t.Fatalf("pgRemoveTree: %v", err)
	}
	if pgTestExists(root) {
		t.Fatal("root survived")
	}
	if !pgTestExists(keep) {
		t.Fatal("deleted a file through a junction")
	}
}

func TestPgRemoveTreeRefusesALinkedRoot(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	keep := filepath.Join(outside, "keep.txt")
	pgTestFile(t, keep)
	link := filepath.Join(tmp, "data")
	testkit.PgTestJunction(t, link, outside)
	if err := PgRemoveTree(link); err != PgRmtreeLink {
		t.Fatalf("want the rmtree link refusal, got %v", err)
	}
	if !pgTestExists(keep) || !pgTestExists(link) {
		t.Fatal("a linked root was touched")
	}
	if err := PgRemoveTree(keep); err == nil {
		t.Fatal("rmtree of a file succeeded")
	}
	if !pgTestExists(keep) {
		t.Fatal("rmtree of a file deleted it")
	}
}

func TestPgInsideFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "home")
	realDir := filepath.Join(root, "token-optimizer")
	pgTestFile(t, filepath.Join(realDir, "x.txt"))
	outside := filepath.Join(tmp, "outside")
	pgTestFile(t, filepath.Join(outside, "token-optimizer", "y.txt"))
	testkit.PgTestJunction(t, filepath.Join(root, "_backups"), outside)

	if !PgInside(realDir, root) {
		t.Fatal("a real child is not inside its root")
	}
	for _, p := range []string{
		filepath.Join(root, "_backups"),                    // the junction itself
		filepath.Join(root, "_backups", "token-optimizer"), // a real dir reached through it
		root, // the root itself
		filepath.Join(outside, "token-optimizer"), // elsewhere
		filepath.Join(root, "missing"),            // cannot be resolved
		filepath.Join(root, "..", "outside"),      // ".." parts
	} {
		if PgInside(p, root) {
			t.Errorf("pgInside(%s) = true", p)
		}
	}
}

func TestPgUnlinkRemovesLinksNotTargets(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	keep := filepath.Join(outside, "keep.txt")
	pgTestFile(t, keep)
	link := filepath.Join(tmp, "daemon-token")
	testkit.PgTestJunction(t, link, outside)
	if removed, err := PgUnlink(link); !removed || err != nil {
		t.Fatalf("pgUnlink(junction) = %v, %v", removed, err)
	}
	if pgTestExists(link) || !pgTestExists(keep) {
		t.Fatal("the junction's target was touched or the junction survived")
	}
	if removed, err := PgUnlink(outside); removed || err == nil || !pgTestExists(keep) {
		t.Fatal("pgUnlink removed a real directory")
	}
	if removed, err := PgUnlink(filepath.Join(tmp, "absent")); removed || err != nil {
		t.Fatal("pgUnlink of a missing path is not a quiet no-op")
	}
}

func TestPgDirSizeSkipsJunctions(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	pgTestFile(t, filepath.Join(outside, "big.txt"))
	root := filepath.Join(tmp, "root")
	pgTestFile(t, filepath.Join(root, "small.txt"))
	testkit.PgTestJunction(t, filepath.Join(root, "j"), outside)
	if got := PgDirSize(root); got != 4 {
		t.Fatalf("pgDirSize = %d, want 4", got)
	}
}

func TestPgArchiveSessionIDIsSanitized(t *testing.T) {
	for in, want := range map[string]string{
		`..\..\Windows`:   "Windows",
		"../..":           "unknown",
		"abc-123_DEF/../": "abc-123_DEF",
		"":                "unknown",
	} {
		if got := pyx.PtSanitizeSessionID(in); got != want {
			t.Errorf("ptSanitizeSessionID(%q) = %q, want %q", in, got, want)
		}
	}
}
