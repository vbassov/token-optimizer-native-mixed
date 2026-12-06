package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestExRanges(t *testing.T) {
	got := exSubtractRanges([][2]int{{0, 100}}, [][2]int{{10, 20}, {50, 200}})
	if want := [][2]int{{0, 10}, {20, 50}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("subtract: %v", got)
	}
	if got := exDetailRanges("abc (Bash) chars 0-5,5-9,200-300", 100); !reflect.DeepEqual(got, [][2]int{{0, 9}}) {
		t.Fatalf("detail ranges: %v", got)
	}
	for _, full := range []string{"abc", "abc (Bash)", "abc chars 200-300"} {
		if got := exDetailRanges(full, 100); got != nil {
			t.Fatalf("%q must count as full coverage, got %v", full, got)
		}
	}
	if got := exDebitName("mcp__x y/z"); got != "mcp__xyz" {
		t.Fatalf("name: %q", got)
	}
}

// exSandbox is a private home with one archived Bash result.
func exSandbox(t *testing.T) (snap string) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if u := strings.ToUpper(k); strings.HasPrefix(u, "CLAUDE") || strings.HasPrefix(u, "TOKEN_OPTIMIZER") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_MODEL", "claude-sonnet-5-5")
	snap = filepath.Join(home, "snap")
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	old := ptPluginRoot
	ptPluginRoot = root
	t.Cleanup(func() { ptPluginRoot = old })
	dir := filepath.Join(snap, "tool-archive", "sess1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := `{"tool_name":"Bash","tool_use_id":"key12345","chars":18,"truncated":false,` +
		`"timestamp":"2026-12-01T10:20:30.5+00:00","response":"one\ntwo\nthree\nfour"}`
	if err := os.WriteFile(filepath.Join(dir, "key12345.json"), []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.jsonl"), []byte(entry+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestExPlan(t *testing.T) {
	snap := exSandbox(t)

	res, why := exPlan([]string{"--list"})
	if res == nil || !strings.Contains(res.stdout, "Session: sess1 (1 archived)") {
		t.Fatalf("list: %q %+v", why, res)
	}
	if res, why := exPlan([]string{"--bogus"}); res == nil || res.code != 1 || res.stdout != "[Error] Unknown expand option: --bogus\n" {
		t.Fatalf("bad flag: %q %+v", why, res)
	}
	if res, why := exPlan([]string{"nothere1"}); res == nil || res.code != 1 || !strings.Contains(res.stderr, "not found: nothere1") {
		t.Fatalf("missing: %q %+v", why, res)
	}
	// No trends.db yet: a read that has to be debited goes to Python.
	if res, why := exPlan([]string{"key12345"}); res != nil || !strings.Contains(why, "trends.db") {
		t.Fatalf("without trends.db: %q %+v", why, res)
	}

	env, ok := ptQualityEnvLive(time.Now())
	if !ok {
		t.Fatal("env")
	}
	ptQSeedTrends(t, env, // the real columns the helper leaves out
		"ALTER TABLE savings_events ADD COLUMN timestamp TEXT",
		"ALTER TABLE savings_events ADD COLUMN event_type TEXT",
		"ALTER TABLE savings_events ADD COLUMN tokens_saved INTEGER",
		"ALTER TABLE savings_events ADD COLUMN cost_saved_usd REAL",
		"ALTER TABLE savings_events ADD COLUMN detail TEXT",
		"ALTER TABLE session_log ADD COLUMN session_id TEXT")
	run := func(args ...string) *exResult {
		t.Helper()
		res, why := exPlan(args)
		if res == nil {
			t.Fatalf("%v went to Python: %s", args, why)
		}
		for _, f := range append(res.pre, res.post...) {
			f()
		}
		return res
	}
	if res := run("key12345", "--lines", "2:3"); !strings.Contains(res.stdout, "\ntwo\nthree\n[window chars ") {
		t.Fatalf("lines: %q", res.stdout)
	}
	if res := run("key12345]"); res.stdout != "one\ntwo\nthree\nfour" {
		t.Fatalf("full: %q", res.stdout)
	}
	run("key12345") // already covered: no further debit

	db, ok := pyConnectRO(filepath.Join(snap, "trends.db"), time.Second)
	if !ok {
		t.Fatal("db")
	}
	defer db.close()
	rows, err := db.query("SELECT event_type, tokens_saved > 0, detail FROM savings_events ORDER BY rowid")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, exCol(r[0])+"|"+exCol(r[1])+"|"+exCol(r[2]))
	}
	want := []string{
		"tool_archive_reexpand|1|key12345 (Bash) chars 4-14",
		"expand_round_trip|0|key12345 (Bash) round_trip_unknown",
		"tool_archive_reexpand|1|key12345 (Bash) chars 0-4,14-18",
		"expand_round_trip|0|key12345 (Bash) round_trip_unknown",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows:\n%s", strings.Join(got, "\n"))
	}
	n, err := db.queryRow("SELECT COUNT(*) FROM archive_full_fetches")
	if err != nil || n[0] != int64(2) {
		t.Fatalf("full fetches: %v %v", n, err)
	}
}

func TestExSearch(t *testing.T) {
	exSandbox(t)
	res, why := exPlan([]string{"--search", "nothing-here", "--session", "sess1"})
	if res == nil || res.stdout != "[Search] No results found for: nothing-here\n" {
		t.Fatalf("search: %q %+v", why, res)
	}
}

func TestExPointerRecognised(t *testing.T) {
	exSandbox(t)
	t.Setenv("TOKEN_OPTIMIZER_EXPAND_POINTER", "python")
	cmd, ok := ptExpandCommand("key12345")
	if !ok || !strings.HasSuffix(cmd, "measure.py expand key12345") && !strings.HasSuffix(cmd, `measure.py" expand key12345`) {
		t.Fatalf("pointer: %q", cmd)
	}
	if is, sure := ptIsExpandCommand(cmd); !is || !sure {
		t.Fatalf("not recognised: %q %v %v", cmd, is, sure)
	}
}
