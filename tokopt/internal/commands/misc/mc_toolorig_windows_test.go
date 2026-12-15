//go:build windows

package cmdmisc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// toolOrigSandbox isolates the home and snapshot dir, points the temp folder at
// a fresh one and stubs the open step: it returns the snapshot dir, the temp
// folder and the paths the stub was asked to open.
func toolOrigSandbox(t *testing.T) (snap, tmp string, opened *[]string) {
	t.Helper()
	testkit.Isolate(t, &platform.PluginRoot)
	snap = os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	tmp = t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	got := []string{}
	saved := openWithDefaultApp
	openWithDefaultApp = func(path string) error {
		got = append(got, path)
		return nil
	}
	t.Cleanup(func() { openWithDefaultApp = saved })
	return snap, tmp, &got
}

func TestToolOriginalWritesTempCopy(t *testing.T) {
	snap, tmp, opened := toolOrigSandbox(t)
	original := "line one\nline two\nünïcode\n"
	testkit.WriteFile(t, filepath.Join(snap, "tool-archive", "sess-1234", "abc123def4567890.json"),
		`{"tool_name":"Bash","tool_use_id":"abc123def4567890","response":"line one\nline two\nünïcode\n"}`)

	var code int
	testkit.Capture(t, func() { code = RunToolOriginal([]string{"abc123def4567890", "--session", "sess-1234"}) })
	if code != 0 {
		t.Fatalf("exit %d, want 0", code)
	}
	want := filepath.Join(tmp, "token-optimizer-original-abc123def4567890.txt")
	if got := testkit.MustRead(t, want); got != original {
		t.Errorf("temp copy %q, want %q", got, original)
	}
	if len(*opened) != 1 || (*opened)[0] != want {
		t.Errorf("opened %v, want [%s]", *opened, want)
	}
}

func TestToolOriginalMissingKeyWritesNothing(t *testing.T) {
	snap, tmp, opened := toolOrigSandbox(t)
	testkit.WriteFile(t, filepath.Join(snap, "tool-archive", "sess-1234", "other.json"), `{"response":"x"}`)

	for _, args := range [][]string{
		{"nokey", "--session", "sess-1234"},       // no such entry
		{"other", "--session", "another-session"}, // the entry belongs to another session
		{}, // no key
	} {
		var code int
		testkit.Capture(t, func() { code = RunToolOriginal(args) })
		if code != 1 {
			t.Errorf("%v: exit %d, want 1", args, code)
		}
	}
	if m := testkit.Glob(t, filepath.Join(tmp, "*")); len(m) != 0 {
		t.Errorf("files written for a missing archive: %v", m)
	}
	if len(*opened) != 0 {
		t.Errorf("opened %v for a missing archive", *opened)
	}
}

// A key is the name of a file: nothing that is not one is looked up or written.
func TestToolOriginalRefusesPathKeys(t *testing.T) {
	snap, tmp, opened := toolOrigSandbox(t)
	testkit.WriteFile(t, filepath.Join(snap, "secret.json"), `{"response":"outside the archive"}`)
	testkit.WriteFile(t, filepath.Join(snap, "tool-archive", "sess-1234", "ok.json"), `{"response":"x"}`)

	for _, key := range []string{`..\..\secret`, "../../secret", `C:\x`, "a b", "a.b", "k\x00", ""} {
		var code int
		testkit.Capture(t, func() { code = RunToolOriginal([]string{key, "--session", "sess-1234"}) })
		if code != 1 {
			t.Errorf("key %q: exit %d, want 1", key, code)
		}
	}
	if m := testkit.Glob(t, filepath.Join(tmp, "*")); len(m) != 0 {
		t.Errorf("files written: %v", m)
	}
	if len(*opened) != 0 {
		t.Errorf("opened %v", *opened)
	}
}
