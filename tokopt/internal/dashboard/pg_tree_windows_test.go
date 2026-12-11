//go:build windows

package dashboard

// Data-integrity checks of the purge / archive-cleanup / cleanup delete
// primitives: a junction is never followed into and deleted through, a
// linked root is refused, containment fails closed. Everything lives under
// t.TempDir(); no process is started and the real home is never resolved.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

// pgTestJunction makes link a directory junction to target (no admin needed).
func pgTestJunction(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Mkdir(link, 0o777); err != nil {
		t.Fatal(err)
	}
	sub := utf16.Encode([]rune(`\??\` + target))
	prn := utf16.Encode([]rune(target))
	pathBytes := (len(sub) + 1 + len(prn) + 1) * 2
	buf := make([]byte, 16+pathBytes)
	binary.LittleEndian.PutUint32(buf[0:], 0xA0000003) // IO_REPARSE_TAG_MOUNT_POINT
	binary.LittleEndian.PutUint16(buf[4:], uint16(8+pathBytes))
	binary.LittleEndian.PutUint16(buf[8:], 0)
	binary.LittleEndian.PutUint16(buf[10:], uint16(len(sub)*2))
	binary.LittleEndian.PutUint16(buf[12:], uint16((len(sub)+1)*2))
	binary.LittleEndian.PutUint16(buf[14:], uint16(len(prn)*2))
	off := 16
	for _, u := range append(append(sub, 0), append(prn, 0)...) {
		binary.LittleEndian.PutUint16(buf[off:], u)
		off += 2
	}
	name, err := windows.UTF16PtrFromString(link)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", link, err)
	}
	defer windows.CloseHandle(h)
	var ret uint32
	const fsctlSetReparsePoint = 0x000900A4
	if err := windows.DeviceIoControl(h, fsctlSetReparsePoint, &buf[0], uint32(len(buf)), nil, 0, &ret, nil); err != nil {
		t.Skipf("cannot create a junction here: %v", err)
	}
}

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
	pgTestJunction(t, filepath.Join(root, "a", "j"), outside)
	if !cmdmisc.PgIsReparse(filepath.Join(root, "a", "j")) {
		t.Fatal("the junction does not read as a reparse point")
	}
	if err := cmdmisc.PgRemoveTree(root); err != nil {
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
	pgTestJunction(t, link, outside)
	if err := cmdmisc.PgRemoveTree(link); err != cmdmisc.PgRmtreeLink {
		t.Fatalf("want the rmtree link refusal, got %v", err)
	}
	if !pgTestExists(keep) || !pgTestExists(link) {
		t.Fatal("a linked root was touched")
	}
	if err := cmdmisc.PgRemoveTree(keep); err == nil {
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
	pgTestJunction(t, filepath.Join(root, "_backups"), outside)

	if !cmdmisc.PgInside(realDir, root) {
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
		if cmdmisc.PgInside(p, root) {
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
	pgTestJunction(t, link, outside)
	if removed, err := cmdmisc.PgUnlink(link); !removed || err != nil {
		t.Fatalf("pgUnlink(junction) = %v, %v", removed, err)
	}
	if pgTestExists(link) || !pgTestExists(keep) {
		t.Fatal("the junction's target was touched or the junction survived")
	}
	if removed, err := cmdmisc.PgUnlink(outside); removed || err == nil || !pgTestExists(keep) {
		t.Fatal("pgUnlink removed a real directory")
	}
	if removed, err := cmdmisc.PgUnlink(filepath.Join(tmp, "absent")); removed || err != nil {
		t.Fatal("pgUnlink of a missing path is not a quiet no-op")
	}
}

func TestPgDirSizeSkipsJunctions(t *testing.T) {
	tmp := t.TempDir()
	outside := filepath.Join(tmp, "outside")
	pgTestFile(t, filepath.Join(outside, "big.txt"))
	root := filepath.Join(tmp, "root")
	pgTestFile(t, filepath.Join(root, "small.txt"))
	pgTestJunction(t, filepath.Join(root, "j"), outside)
	if got := cmdmisc.PgDirSize(root); got != 4 {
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
