package settings

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// TestWriteConfigFlagSkipsSameBytes: a flag that leaves config.json byte for
// byte as it is does not rewrite it (whether the check runs before the lease
// or under it); any change is written, and so is the same value in another
// layout (rewritten in the canonical one).
func TestWriteConfigFlagSkipsSameBytes(t *testing.T) {
	c, _, snap := snSettingsCtx(t)
	c.Env.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
			return snap, true
		}
		return "", false
	}
	cfg := quality.ConfigPath(c.Env)
	read := func() string {
		t.Helper()
		b, err := os.ReadFile(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !c.WriteConfigFlag("a", int64(1)) {
		t.Fatal("first write failed")
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(cfg, old, old); err != nil {
		t.Fatal(err)
	}
	before := read()
	if !c.WriteConfigFlag("a", int64(1)) {
		t.Fatal("same value: want true (the flag is there)")
	}
	if st, err := os.Stat(cfg); err != nil || !st.ModTime().Equal(old) {
		t.Errorf("same bytes rewritten (mtime %v, want %v)", st.ModTime(), old)
	}
	if read() != before {
		t.Error("content changed")
	}
	if !c.WriteConfigFlag("a", int64(2)) || !strings.Contains(read(), `"a": 2`) {
		t.Errorf("changed value not written: %q", read())
	}
	if !c.WriteConfigFlag("b", "x") || !strings.Contains(read(), `"a": 2`) || !strings.Contains(read(), `"b": "x"`) {
		t.Errorf("new key not merged: %q", read())
	}
	testkit.WriteFile(t, cfg, `{"a": 2, "b": "x"}`)
	if want := "{\r\n  \"a\": 2,\r\n  \"b\": \"x\"\r\n}\r\n"; !c.WriteConfigFlag("b", "x") || read() != want {
		t.Errorf("same value in another layout not rewritten: %q", read())
	}
}
