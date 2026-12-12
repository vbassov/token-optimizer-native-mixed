package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func jsonMemoReset(t testing.TB) {
	jsonMemo.mu.Lock()
	jsonMemo.m = nil
	jsonMemo.mu.Unlock()
	t.Cleanup(func() {
		jsonMemo.mu.Lock()
		jsonMemo.m, jsonMemo.off = nil, false
		jsonMemo.mu.Unlock()
	})
}

func jsonMemoWrite(t *testing.T, p, body string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func jsonMemoRead(t *testing.T, p string) pyx.Dict {
	t.Helper()
	f := ReadJSONOrSkip(p, false)
	if f.State != JsonFileOK {
		t.Fatalf("state %d", f.State)
	}
	return f.V.(pyx.Dict)
}

// A caller that changes what it was handed does not change the next read,
// whether that read is answered from the stat or from the bytes.
func TestReadJSONMemoCopies(t *testing.T) {
	jsonMemoReset(t)
	p := filepath.Join(t.TempDir(), "config.json")
	old := time.Now().Add(-time.Hour)
	jsonMemoWrite(t, p, `{"a": {"b": [1, 2]}, "c": "x"}`, old)

	for i := range 3 {
		d := jsonMemoRead(t, p)
		if got := pyx.Dumps(d, false, false); got != `{"a": {"b": [1, 2]}, "c": "x"}` {
			t.Fatalf("read %d: %s", i, got)
		}
		inner := d[0].V.(pyx.Dict)
		inner[0].V.([]any)[0] = "changed"
		inner[0].K = "renamed"
		d[1].V = "changed"
		d[1].K = "renamed"
	}
	jsonMemo.mu.Lock()
	n := len(jsonMemo.m)
	jsonMemo.mu.Unlock()
	if n != 1 {
		t.Fatalf("memo entries = %d, want 1", n)
	}
}

// The memo follows the file: an atomic write of this process, a rewrite by
// someone else (new bytes, same size and mtime included) and a recent mtime.
func TestReadJSONMemoFresh(t *testing.T) {
	jsonMemoReset(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "settings.json")
	old := time.Now().Add(-time.Hour)
	jsonMemoWrite(t, p, `{"k": 1}`, old)
	if v := jsonMemoRead(t, p); pyx.Dumps(v, false, false) != `{"k": 1}` {
		t.Fatal(v)
	}

	// This process's atomic write. The new file gets the old, settled mtime
	// back (and has the same size), so the stat alone would still answer
	// {"k": 1}: only the write dropping its entry makes the read see {"k": 2}.
	if err := WriteStringAtomic(p, `{"k": 2}`, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if v := jsonMemoRead(t, p); pyx.Dumps(v, false, false) != `{"k": 2}` {
		t.Fatalf("after an atomic write: %v", v)
	}

	// Another writer, same size, same (settled) mtime: the stat cannot tell,
	// so only the TTL bounds it; with the entry aged past the TTL the bytes are
	// read again and the new ones win.
	jsonMemoWrite(t, p, `{"k": 3}`, old)
	jsonMemoRead(t, p) // settles the entry on {"k": 3}
	jsonMemoWrite(t, p, `{"k": 4}`, old)
	jsonMemo.mu.Lock()
	for _, e := range jsonMemo.m {
		e.readAt = e.readAt.Add(-jsonMemoTTL)
	}
	jsonMemo.mu.Unlock()
	if v := jsonMemoRead(t, p); pyx.Dumps(v, false, false) != `{"k": 4}` {
		t.Fatalf("past the TTL: %v", v)
	}

	// A file written just now is never answered from its stat: a same-size
	// rewrite in the same tick is read.
	now := time.Now()
	jsonMemoWrite(t, p, `{"k": 5}`, now)
	jsonMemoRead(t, p)
	jsonMemoWrite(t, p, `{"k": 6}`, now)
	if v := jsonMemoRead(t, p); pyx.Dumps(v, false, false) != `{"k": 6}` {
		t.Fatalf("recent mtime: %v", v)
	}

	// Gone, then a bad file: the outcomes are the file's, not the memo's.
	os.Remove(p)
	if f := ReadJSONOrSkip(p, false); f.State != JSONFileMissing {
		t.Fatalf("missing: state %d", f.State)
	}
	jsonMemoWrite(t, p, `{"k": `, old)
	if f := ReadJSONOrSkip(p, false); f.State != JsonFileBadJSON {
		t.Fatalf("bad JSON: state %d", f.State)
	}
	// A BOM depends on the reader: the two rules keep separate entries.
	jsonMemoWrite(t, p, "\ufeff{\"k\": 7}", old)
	if f := ReadJSONOrSkip(p, false); f.State != JsonFileBadJSON {
		t.Fatalf("BOM, utf-8: state %d", f.State)
	}
	if f := ReadJSONOrSkip(p, true); f.State != JsonFileOK || !strings.HasPrefix(string(f.Raw), "\ufeff") {
		t.Fatalf("BOM, utf-8-sig: state %d raw %q", f.State, f.Raw)
	}
}

// BenchmarkReadJSONTick is a SessionStart-like tick: config.json and
// settings.json read 30 times each.
func BenchmarkReadJSONTick(b *testing.B) {
	dir := b.TempDir()
	cfg := filepath.Join(dir, "config.json")
	set := filepath.Join(dir, "settings.json")
	var cb, sb strings.Builder
	cb.WriteString("{\r\n")
	for i := range 40 {
		cb.WriteString(`  "flag_` + string(rune('a'+i%26)) + strings.Repeat("x", i) + `": 1765400000,` + "\r\n")
	}
	cb.WriteString(`  "last": true` + "\r\n}\r\n")
	sb.WriteString(`{"permissions": {"allow": [`)
	for i := range 400 {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`"Bash(some-tool --flag ` + strings.Repeat("y", i%40) + `:*)"`)
	}
	sb.WriteString(`]}, "hooks": {"PreToolUse": [`)
	for i := range 40 {
		if i > 0 {
			sb.WriteString(",")
		}
		sb.WriteString(`{"matcher": "Read", "hooks": [{"type": "command", "command": "C:/x/tokopt.exe hook --root C:/x pre-read", "timeout": 5}]}`)
	}
	sb.WriteString(`]}, "enabledPlugins": {"token-optimizer@x": true}}`)
	old := time.Now().Add(-time.Hour)
	for _, f := range [][2]string{{cfg, cb.String()}, {set, sb.String()}} {
		if err := os.WriteFile(f[0], []byte(f[1]), 0o666); err != nil {
			b.Fatal(err)
		}
		_ = os.Chtimes(f[0], old, old)
	}
	b.Logf("config %d B, settings %d B", cb.Len(), sb.Len())
	for _, mode := range []struct {
		name   string
		off    bool
		recent bool // files written just now: the bytes are read and compared
	}{{"nomemo", true, false}, {"memo", false, false}, {"memo-recent", false, true}} {
		b.Run(mode.name, func(b *testing.B) {
			jsonMemoReset(b)
			jsonMemo.off = mode.off
			if mode.recent {
				now := time.Now()
				_ = os.Chtimes(cfg, now, now)
				_ = os.Chtimes(set, now, now)
			}
			for b.Loop() {
				for range 30 {
					ReadJSONOrSkip(cfg, false)
					ReadJSONOrSkip(set, false)
				}
			}
		})
	}
}
