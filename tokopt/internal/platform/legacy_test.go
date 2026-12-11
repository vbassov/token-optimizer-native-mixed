package platform

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// legacyNameAllowed are the only tracked files that may spell the binary's
// former name: this constant file, the verbatim Python-era hook lines and the
// leak-scanner fingerprints that name historical paths.
var legacyNameAllowed = map[string]bool{
	"tokopt/internal/platform/legacy.go":           true,
	"tokopt/internal/settings/rp_shipped_hooks.go": true,
	".betterleaksignore":                           true,
}

// The former name stays behind legacy.go: no other tracked file names it, in
// its path or its content (any case).
func TestLegacyNameOnlyInAllowedFiles(t *testing.T) {
	repo := testkit.RepoDir(t)
	out, err := exec.Command("git", "-C", repo, "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("no git checkout to scan: %v", err)
	}
	needle := strings.ToLower(LegacyBinName)
	scanned := 0
	for _, name := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if name == "" || legacyNameAllowed[name] {
			continue
		}
		if strings.Contains(strings.ToLower(name), needle) {
			t.Errorf("%s: the path names the former binary name", name)
		}
		b, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(name)))
		if err != nil {
			continue // deleted in the work tree, or not a regular file
		}
		scanned++
		if i := bytes.Index(bytes.ToLower(b), []byte(needle)); i >= 0 {
			line := 1 + bytes.Count(b[:i], []byte("\n"))
			t.Errorf("%s:%d: names the former binary name; use LegacyBinName (legacy.go)", name, line)
		}
	}
	if scanned == 0 {
		t.Fatal("no tracked file was scanned")
	}
}

// legacyDirAllowed are the only tracked files that may spell the binary's
// former folder: this constant file, the verbatim Python-era hook lines and
// the changelog's history.
var legacyDirAllowed = map[string]bool{
	"tokopt/internal/platform/legacy.go":           true,
	"tokopt/internal/settings/rp_shipped_hooks.go": true,
	"CHANGELOG.md":                                 true,
}

// The former folder (LegacyBinDirRel, either separator) stays behind
// legacy.go: no other tracked file names it.
func TestLegacyBinDirOnlyInAllowedFiles(t *testing.T) {
	repo := testkit.RepoDir(t)
	out, err := exec.Command("git", "-C", repo, "ls-files", "-z").Output()
	if err != nil {
		t.Skipf("no git checkout to scan: %v", err)
	}
	needles := [][]byte{[]byte(LegacyBinDirRel), []byte(strings.ReplaceAll(LegacyBinDirRel, "/", `\`)),
		[]byte(strings.ReplaceAll(LegacyBinDirRel, "/", `\\`))}
	scanned := 0
	for _, name := range strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if name == "" || legacyDirAllowed[name] {
			continue
		}
		b, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(name)))
		if err != nil {
			continue
		}
		scanned++
		lower := bytes.ToLower(b)
		for _, needle := range needles {
			if i := bytes.Index(lower, needle); i >= 0 {
				line := 1 + bytes.Count(b[:i], []byte("\n"))
				t.Errorf("%s:%d: names the binary's former folder; use legacyBinDirRel (legacy.go)", name, line)
			}
		}
	}
	if scanned == 0 {
		t.Fatal("no tracked file was scanned")
	}
}
