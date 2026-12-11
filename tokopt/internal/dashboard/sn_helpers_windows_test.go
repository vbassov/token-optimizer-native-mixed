//go:build windows

package dashboard

// sn_*_test.go: the safety-net tests. They pin what the code that deletes or
// rewrites user data does today (characterisation, not a spec), so a refactor
// that changes it shows up. Every test works in t.TempDir() with the home,
// config dir and snapshot dir pointed there.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// snIsolate points every location the commands resolve at a fresh temp tree
// and returns the fake home and its .claude dir. platform.PtPluginRoot is restored.
func snIsolate(t *testing.T) (home, claudeDir string) {
	t.Helper()
	home = t.TempDir()
	claudeDir = filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_PLUGIN_ROOT", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", filepath.Join(home, "snap"))
	t.Setenv("TOKEN_OPTIMIZER_REMOTE_HOST", "local")
	for _, k := range []string{"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"CLAUDE_CODE_REMOTE_SESSION_ID", "CLAUDE_CODE_CONTAINER_ID", "CLAUDE_CODE_REMOTE"} {
		t.Setenv(k, "")
	}
	saved := platform.PtPluginRoot
	t.Cleanup(func() { platform.PtPluginRoot = saved })
	return home, claudeDir
}

// snCapture runs fn with os.Stdout and os.Stderr redirected to temp files and
// returns what was written.
func snCapture(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	fo, err := os.Create(filepath.Join(dir, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	fe, err := os.Create(filepath.Join(dir, "err.txt"))
	if err != nil {
		t.Fatal(err)
	}
	so, se := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = fo, fe
	func() {
		defer func() { os.Stdout, os.Stderr = so, se }()
		fn()
	}()
	fo.Close()
	fe.Close()
	ob, _ := os.ReadFile(fo.Name())
	eb, _ := os.ReadFile(fe.Name())
	return string(ob), string(eb)
}

// snWrite writes a file (creating its directory).
func snWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// snRead returns the file as a string; "" plus ok=false when it is missing.
func snRead(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatal(err)
	}
	return string(b), true
}

// snLines splits text into lines, treating CRLF and LF alike, without the
// trailing empty element.
func snLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// snLinkDir makes link point at target: a symlink when the account may create
// one, else a junction (no privilege needed). The test is skipped when
// neither works.
func snLinkDir(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("cannot create a link or junction: %v %s", err, out)
	}
}

// snGlob returns the files matching a pattern.
func snGlob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
