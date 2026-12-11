// Package testkit holds helpers that tests of several packages share. Only
// _test.go files import it, so it is never linked into the binary.
package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

// ModuleDir is the tokopt module root: the nearest folder at or above the
// test's working folder (its package folder) that holds go.mod.
func ModuleDir(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's folder")
		}
		dir = parent
	}
}

// RepoDir is the repository root, the folder that holds the module.
func RepoDir(t testing.TB) string {
	t.Helper()
	return filepath.Dir(ModuleDir(t))
}
