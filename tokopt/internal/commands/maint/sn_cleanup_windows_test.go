package maint

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// snFakePluginRoot makes a directory that dbcore.ExFindPluginRoot accepts and points
// CLAUDE_PLUGIN_ROOT at it.
func snFakePluginRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	testkit.SnWrite(t, filepath.Join(root, "skills", "token-optimizer", "pricing", "prices.json"), "{}")
	t.Setenv("CLAUDE_PLUGIN_ROOT", root)
	return root
}

// snAge sets a path's modification time to age ago.
func snAge(t *testing.T, path string, age time.Duration) {
	t.Helper()
	ts := time.Now().Add(-age)
	if err := os.Chtimes(path, ts, ts); err != nil {
		t.Fatal(err)
	}
}

func snExists(p string) bool { _, err := os.Lstat(p); return err == nil }

func snArchiveSession(t *testing.T, root, name string, manifest string, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(root, name)
	testkit.SnWrite(t, filepath.Join(dir, "manifest.jsonl"), manifest)
	testkit.SnWrite(t, filepath.Join(dir, "result-1.txt"), "payload")
	snAge(t, dir, age)
	return dir
}

func TestSnArchiveCleanupRetention(t *testing.T) {
	_, _ = testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	root := filepath.Join(snap, "tool-archive")
	old := snArchiveSession(t, root, "old-session", "{\"chars\": 10}\n{\"chars\": 20}\n", 48*time.Hour)
	fresh := snArchiveSession(t, root, "fresh-session", "{\"chars\": 5}\n", time.Hour)
	stray := filepath.Join(root, "stray-file.txt")
	testkit.SnWrite(t, stray, "not a session")
	snAge(t, stray, 400*time.Hour)

	var code int
	out, _ := testkit.SnCapture(t, func() { code = cmdmisc.RunArchiveCleanup(nil) })
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	if snExists(old) {
		t.Error("a session older than the retention was kept")
	}
	if !snExists(fresh) {
		t.Error("a fresh session was deleted")
	}
	if !snExists(stray) {
		t.Error("a plain file in the archive root was deleted")
	}
	if !strings.Contains(out, "Cleaned 2 archived results (30 chars) older than 24h.") {
		t.Errorf("output: %q", out)
	}

	// a longer retention keeps everything
	old = snArchiveSession(t, root, "old-session", "{\"chars\": 1}\n", 48*time.Hour)
	t.Setenv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", "1000")
	out, _ = testkit.SnCapture(t, func() { code = cmdmisc.RunArchiveCleanup(nil) })
	if !snExists(old) || !strings.Contains(out, "No stale archives to clean (all < 1000h old).") {
		t.Errorf("retention override ignored: %q", out)
	}
}

func TestSnArchiveCleanupOneSession(t *testing.T) {
	testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	root := filepath.Join(snap, "tool-archive")
	a := snArchiveSession(t, root, "sess-a", "{\"chars\": 7}\n", time.Minute) // fresh: an explicit id deletes it anyway
	b := snArchiveSession(t, root, "sess-b", "{\"chars\": 9}\n", time.Minute)

	out, _ := testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup([]string{"sess-a"}) })
	if snExists(a) || !snExists(b) {
		t.Errorf("sess-a kept=%v sess-b kept=%v", snExists(a), snExists(b))
	}
	if !strings.Contains(out, "Cleaned session sess-a: 1 results, 7 chars freed.") {
		t.Errorf("output: %q", out)
	}

	out, _ = testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup([]string{"never-was"}) })
	if !strings.Contains(out, "No archive found for session never-was.") || !snExists(b) {
		t.Errorf("unknown session: %q", out)
	}

	// path tricks are sanitised to a name inside the root, never outside it
	outside := t.TempDir()
	testkit.SnWrite(t, filepath.Join(outside, "precious.txt"), "keep")
	testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup([]string{`..\..\` + filepath.Base(outside)}) })
	testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup([]string{outside}) })
	if !snExists(filepath.Join(outside, "precious.txt")) {
		t.Error("an explicit session id reached outside the archive root")
	}
}

func TestSnArchiveCleanupDoesNotFollowLinks(t *testing.T) {
	testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	root := filepath.Join(snap, "tool-archive")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	testkit.SnWrite(t, filepath.Join(outside, "precious.txt"), "keep")
	snAge(t, outside, 500*time.Hour)
	link := filepath.Join(root, "linked-session")
	testkit.SnLinkDir(t, link, outside)
	testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup(nil) })
	testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup([]string{"linked-session"}) })
	if !snExists(filepath.Join(outside, "precious.txt")) {
		t.Error("cleanup deleted through a link")
	}
}

func TestSnArchiveCleanupWithoutArchive(t *testing.T) {
	testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	out, _ := testkit.SnCapture(t, func() { cmdmisc.RunArchiveCleanup(nil) })
	if !strings.Contains(out, "No archive directory found. Nothing to clean.") {
		t.Errorf("output: %q", out)
	}
}

func TestSnReadCacheClearAll(t *testing.T) {
	testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	cache := filepath.Join(snap, "read-cache")
	for _, f := range []string{"a.json", "b.JSON", "leftover.tmp", "notes.txt", "decisions/x.jsonl", "decisions/keep.txt"} {
		testkit.SnWrite(t, filepath.Join(cache, f), "x")
	}
	// something outside the cache dir that must never be touched
	other := filepath.Join(snap, "trends-notes.json")
	testkit.SnWrite(t, other, "x")

	var code int
	testkit.SnCapture(t, func() { code = RunReadCacheClear([]string{"--quiet"}) })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, gone := range []string{"a.json", "b.JSON", "leftover.tmp", "decisions/x.jsonl"} {
		if snExists(filepath.Join(cache, gone)) {
			t.Errorf("%s not cleared", gone)
		}
	}
	for _, kept := range []string{"notes.txt", "decisions/keep.txt"} {
		if !snExists(filepath.Join(cache, kept)) {
			t.Errorf("%s was deleted", kept)
		}
	}
	if !snExists(other) {
		t.Error("a file outside read-cache was deleted")
	}
}

func TestSnReadCacheClearOneSession(t *testing.T) {
	testkit.SnIsolate(t, &platform.PtPluginRoot)
	snFakePluginRoot(t)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	cache := filepath.Join(snap, "read-cache")
	for _, f := range []string{"sess1.json", "sess2.json", "decisions/sess1.jsonl", "decisions/sess2.jsonl"} {
		testkit.SnWrite(t, filepath.Join(cache, f), "x")
	}
	var code int
	_, errOut := testkit.SnCapture(t, func() { code = RunReadCacheClear([]string{"--session", "sess1"}) })
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if snExists(filepath.Join(cache, "sess1.json")) || snExists(filepath.Join(cache, "decisions", "sess1.jsonl")) {
		t.Error("the session's cache was not cleared")
	}
	if !snExists(filepath.Join(cache, "sess2.json")) || !snExists(filepath.Join(cache, "decisions", "sess2.jsonl")) {
		t.Error("another session's cache was deleted")
	}
	if !strings.Contains(errOut, "Cleared cache for session sess1") {
		t.Errorf("stderr: %q", errOut)
	}

	// a hostile id is reduced to its safe characters: it cannot name a path outside the cache
	outside := filepath.Join(snap, "victim.json")
	testkit.SnWrite(t, outside, "x")
	testkit.SnCapture(t, func() { RunReadCacheClear([]string{"--session", `..\victim`, "--quiet"}) })
	if !snExists(outside) {
		t.Error("a path-like session id deleted a file outside the cache")
	}
}
