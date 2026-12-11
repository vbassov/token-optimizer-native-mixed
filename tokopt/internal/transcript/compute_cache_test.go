package transcript

import (
	"os"
	"path/filepath"
	"testing"
)

// RemoveLegacyCacheDirs deletes only the four file-per-entry cache folders
// directly under the cache root.
func TestRemoveLegacyCacheDirs(t *testing.T) {
	root := t.TempDir()
	write := func(rel string) {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gone := []string{
		"compute/v2/a.1.2.json",
		"session/v2/b.1.2.jsonl",
		"turns/v2/c.1.2.jsonl",
		"product/v2/d.1.2.jsonl",
	}
	kept := []string{
		"detect/findings/e.json",
		"dashboard-cache.db",
		"compute-cache.db",
		"compute.txt",
		"other/compute/v2/f.json",
		"other/session/v2/g.jsonl",
	}
	for _, rel := range append(append([]string{}, gone...), kept...) {
		write(rel)
	}
	// A file named like a legacy folder is not a folder: left alone.
	if err := os.RemoveAll(filepath.Join(root, "product")); err != nil {
		t.Fatal(err)
	}
	write("product")
	kept = append(kept, "product")
	gone = gone[:3]

	RemoveLegacyCacheDirs(root)

	for _, rel := range gone {
		if _, err := os.Lstat(filepath.Join(root, filepath.Dir(filepath.Dir(rel)))); !os.IsNotExist(err) {
			t.Errorf("%s: folder still there (%v)", rel, err)
		}
	}
	for _, rel := range kept {
		if _, err := os.Lstat(filepath.Join(root, rel)); err != nil {
			t.Errorf("%s: removed (%v)", rel, err)
		}
	}

	RemoveLegacyCacheDirs("") // no root: nothing happens
	if _, err := os.Lstat(root); err != nil {
		t.Fatal(err)
	}
}
