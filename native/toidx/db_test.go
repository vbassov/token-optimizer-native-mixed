package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dbTestCtx is a home in a temp dir with a fixed clock and an empty registry.
func dbTestCtx(t *testing.T) *dbCtx {
	t.Helper()
	home := t.TempDir()
	claude := filepath.Join(home, ".claude")
	snap := filepath.Join(home, "snap")
	root := filepath.Join(home, "plugin")
	dbTestWrite(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version": "5.13.76"}`)
	now := time.Date(2026, 3, 10, 12, 0, 0, 500_000_000, time.UTC)
	getenv := func(string) string { return "" }
	return &dbCtx{
		Home: home, ClaudeDir: claude, SnapshotDir: snap, RuntimeDir: claude, PluginRoot: root,
		TrendsDB: filepath.Join(snap, "trends.db"), DashboardPath: filepath.Join(snap, "dashboard.html"),
		Env: &ptQEnv{lookup: func(string) (string, bool) { return "", false }, claudeDir: claude},
		Now: func() time.Time { return now }, Loc: time.UTC, Getenv: getenv, Warn: func(string) {},
		reg: newDbRegistry(),
	}
}

func dbTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
}

func dbTestUnit(id string, value any, keys ...string) dbUnit {
	return dbUnit{ID: id, Keys: keys, Build: func(*dbCtx) (pyObj, error) {
		out := pyObj{}
		for _, k := range keys {
			out = append(out, pyKV{k, value})
		}
		return out, nil
	}}
}

func TestDbBuildOrderAndFallback(t *testing.T) {
	c := dbTestCtx(t)
	c.reg.add(dbTestUnit("z", 1, "savings.billing_mode", "savings.total_tokens", "trends"))
	c.reg.add(dbUnit{ID: "bad", Keys: []string{"health"}, Build: func(*dbCtx) (pyObj, error) {
		ptQFail("db_bad_reason")
		return nil, nil
	}})
	built, err := dbBuild(c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Days != 30 || !strings.Contains(built.Failed["bad"], "db_bad_reason") {
		t.Fatalf("days %d, failed %v", c.Days, built.Failed)
	}
	want := `{"audit": {}, "trends": 1, "savings": {"total_tokens": 1, "billing_mode": 1}, "standalone": true, ` +
		`"auto_plan": true, "generated_at": "2026-03-10T12:00:00.500000", "pricing_tiers": {"anthropic": "Anthropic API", ` +
		`"vertex-global": "Vertex AI Global", "vertex-regional": "Vertex AI Regional", "bedrock": "AWS Bedrock"}, ` +
		`"version": "5.13.76", "runtime": "claude", "runtime_label": "Claude Code"}`
	if got := pyDumps(built.Data, true, false); got != want {
		t.Fatalf("data:\n got %s\nwant %s", got, want)
	}
	if _, err := dbGenerate(c); !errors.Is(err, errDbFallback) {
		t.Fatalf("a partial port must not write a page: %v", err)
	}
}

func TestDbClaudeMDHealthAndSanitize(t *testing.T) {
	c := dbTestCtx(t)
	snapshot := pyObj{
		{"components", pyObj{
			{"claude_md_global", pyObj{{"exists", true}, {"tokens", 1234}}},
			{"claude_md_home", pyObj{{"exists", false}, {"tokens", 9999}}},
		}},
		{"context_window", 200000},
	}
	coach := pyObj{{"patterns_bad", []any{pyObj{{"name", "Heavy CLAUDE.md"}, {"severity", "medium"}}}}}
	if got := pyDumps(dbClaudeMDHealth(snapshot, coach), true, false); got != `{"tokens": 1234, "pct": 0.6, "status": "warning"}` {
		t.Fatal(got)
	}
	data := pyObj{
		{"quality", pyObj{{"session_file", filepath.Join(c.Home, "a", "s.jsonl")}}},
		{"memory_review", pyObj{{"target", filepath.Join(c.Home, "MEMORY.md")}}},
	}
	dbSanitize(c, data)
	want := `{"quality": {"session_file": "s.jsonl"}, "memory_review": {"target": "~` +
		strings.ReplaceAll(string(os.PathSeparator), `\`, `\\`) + `MEMORY.md"}}`
	if got := pyDumps(data, true, false); got != want {
		t.Fatal(got)
	}
}

// The embedded assets are the plugin's, and dbAssetsDigest names their content.
func TestDbAssets(t *testing.T) {
	h := sha256.New()
	lf := func(b []byte, name string) []byte {
		if strings.HasSuffix(name, ".woff2") {
			return b
		}
		return []byte(strings.ReplaceAll(string(b), "\r\n", "\n"))
	}
	assets := dbAssets()
	err := fs.WalkDir(assets, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			return err
		}
		h.Write([]byte(name + "\x00"))
		h.Write(lf(b, name))
		original, err := os.ReadFile(filepath.Join("..", "..", "skills", "token-optimizer", "assets", filepath.FromSlash(name)))
		if err != nil {
			return err
		}
		if string(lf(original, name)) != string(lf(b, name)) {
			t.Errorf("dbassets/%s differs from the plugin's asset: copy it again", name)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != dbAssetsDigest {
		t.Errorf("set dbAssetsDigest to %q", got)
	}
}

func TestDbRenderAndWrite(t *testing.T) {
	c := dbTestCtx(t)
	html, err := dbRender(dbAssets(), pyObj{{"x", "</script>"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(html, `window.__TOKEN_DATA__ = {"x": "<\/script>"};`) ||
		strings.Contains(html, "/*@include ") || strings.Contains(html, dbFontsMarker) ||
		!strings.Contains(html, "font-family: 'JetBrains Mono'") || strings.Contains(html, "\r") {
		t.Fatal("render: data, includes, fonts or line ends are wrong")
	}
	path, ok := dbWriteDashboard(c, html, "5.13.76")
	if !ok || path != c.DashboardPath {
		t.Fatal("write failed")
	}
	for _, p := range dbWritePaths(c) {
		page, err := os.ReadFile(p)
		if err != nil || strings.Count(string(page), "\r\n") != strings.Count(html, "\n") {
			t.Fatalf("%s: %v", p, err)
		}
		meta, err := os.ReadFile(dbMetaPath(p))
		if err != nil || string(meta) != `{"version": "5.13.76", "shape": "estimated_volume_transformation_usd"}` {
			t.Fatalf("meta %s: %v", meta, err)
		}
	}
	if dbOnDiskIsNewer(path, "5.13.76") || !dbOnDiskIsNewer(path, "v5.13.75+x") {
		t.Fatal("downgrade guard")
	}
}

func TestDbHistoryDays(t *testing.T) {
	c := dbTestCtx(t)
	file := filepath.Join(c.RuntimeDir, "token-optimizer", "dashboard-history.json")
	for content, want := range map[string]int{`{"days": 90}`: 90, `{"days": 90.0}`: 30, `{"days": true}`: 30, `[1]`: 30} {
		dbTestWrite(t, file, content)
		if got := dbLoadDays(c); got != want {
			t.Errorf("%s: %d, want %d", content, got, want)
		}
	}
	dbTestWrite(t, file, `{"days": "all"}`)
	if got := dbLoadDays(c); got < 46000 { // no trends.db: since 1900
		t.Errorf("all: %d", got)
	}
}

func TestDbStatusBarCache(t *testing.T) {
	c := dbTestCtx(t)
	savings := pyObj{{"unit", "tokens"}, {"session_tokens", 1}, {"session_usd", 0.5}}
	if err := dbStatusBarWriteCache(c, savings, "", nil); err != nil {
		t.Fatal(err)
	}
	got, ok := dbStatusBarReadCache(c)
	if !ok {
		t.Fatal("no cache")
	}
	first, _ := dbGet(got, "computed_at")
	// A failed refresh keeps the savings and their stamp, and counts the failure.
	for range 2 {
		if err := dbStatusBarWriteCache(c, nil, "locked", nil); err != nil {
			t.Fatal(err)
		}
	}
	got, _ = dbStatusBarReadCache(c)
	for key, want := range map[string]string{
		"computed_at": pyDumps(first, true, false), "stale": "true", "failures": "2",
		"refresh_failed": "true", "reason": "null", "schema": "1",
	} {
		v, _ := dbGet(got, key)
		if s := pyDumps(v, true, false); s != want {
			t.Errorf("%s = %s, want %s", key, s, want)
		}
	}
	calls := 0
	bucket := func() (int64, float64, error) { calls++; return 7, 1.5, nil }
	for range 2 {
		merged := dbStatusBarForSession(c, "sid", savings, bucket)
		if v, _ := dbGet(merged, "session_tokens"); pyDumps(v, true, false) != "7" {
			t.Fatal("session figures", merged)
		}
	}
	if calls != 1 {
		t.Fatal("the session figures are reused for 300 s, queried", calls)
	}
	token := dbStatusBarAcquire(c)
	if token == "" || dbStatusBarAcquire(c) != "" || !dbStatusBarAdopt(c, token) ||
		dbStatusBarRelease(c, "other") || !dbStatusBarRelease(c, token) {
		t.Fatal("refresh lock")
	}
}
