package cmdmisc

import (
	"os"
	"path/filepath"
	"testing"
)

// What a move across volumes does once the rename is refused.
func TestHwCopyThenDelete(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "SKILL.md"), []byte("x"), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := avCopyThenDelete(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sub", "SKILL.md")); err != nil || string(b) != "x" {
		t.Fatalf("copy: %q, %v", b, err)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Fatalf("src still there: %v", err)
	}
}
