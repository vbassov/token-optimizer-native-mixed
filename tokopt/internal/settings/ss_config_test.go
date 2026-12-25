package settings

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// A config.json that exists but does not hold a readable object keeps its
// bytes; a missing or empty one is created.
func TestWriteConfigFlagNeverReplacesADamagedConfig(t *testing.T) {
	c, _, snap := snSettingsCtx(t)
	c.Env.Lookup = func(k string) (string, bool) {
		if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
			return snap, true
		}
		return "", false
	}
	cfg := quality.ConfigPath(c.Env)
	for name, text := range map[string]string{
		"cut off":       `{"daemon_disabled": true, "pricing_tier": "ven`,
		"trailing text": `{"daemon_disabled": true}}`,
		"not an object": `["daemon_disabled"]`,
		"not UTF-8":     "{\"a\": \"\xff\"}",
		"BOM":           "\ufeff{\"daemon_disabled\": true}",
	} {
		testkit.WriteFile(t, cfg, text)
		if c.WriteConfigFlag("quality_bar_disabled", false) {
			t.Errorf("%s: reported as written", name)
		}
		if b, err := os.ReadFile(cfg); err != nil || string(b) != text {
			t.Errorf("%s: config.json is now %q (%v)", name, b, err)
		}
	}

	// Held by another process: it cannot be read now.
	text := `{"daemon_disabled": true}`
	testkit.WriteFile(t, cfg, text)
	p, err := syscall.UTF16PtrFromString(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ, syscall.FILE_SHARE_DELETE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	wrote := c.WriteConfigFlag("quality_bar_disabled", false)
	_ = syscall.CloseHandle(h)
	if b, err := os.ReadFile(cfg); wrote || err != nil || string(b) != text {
		t.Errorf("held file: written=%v, config.json is now %q (%v)", wrote, b, err)
	}

	for name, prepare := range map[string]func(){
		"empty":   func() { testkit.WriteFile(t, cfg, "\r\n") },
		"missing": func() { _ = os.Remove(cfg) },
	} {
		prepare()
		if !c.WriteConfigFlag("a", int64(1)) {
			t.Errorf("%s: not written", name)
		}
	}
}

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
