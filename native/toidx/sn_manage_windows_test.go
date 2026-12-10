//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---- skill archive / restore ------------------------------------------------

// snSkill creates <claude>/skills/<name> with the given files.
func snSkill(t *testing.T, claudeDir, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(claudeDir, "skills", name)
	for rel, content := range files {
		snWrite(t, filepath.Join(dir, rel), content)
	}
	return dir
}

// snTree is every file under dir (relative path -> content).
func snTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		out[rel] = string(b)
		return nil
	})
	return out
}

func snSameTree(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

const snSkillMD = "---\nname: demo\ndescription: A demo skill\n---\nbody ü\n"

func TestSnSkillArchiveRestoreRoundTrip(t *testing.T) {
	c, _, _ := snSettingsCtx(t)
	claude := c.env.claudeDir
	files := map[string]string{"SKILL.md": snSkillMD, "refs/a.txt": "alpha", "refs/deep/b.bin": "\x00\x01\x02"}
	src := snSkill(t, claude, "demo", files)
	before := snTree(t, src)

	if !dmArchiveSkill(c, "demo") {
		t.Fatal("archive refused")
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Error("skill is still in skills/ after the archive")
	}
	archives := snGlob(t, filepath.Join(claude, "_backups", "skills-archived-*", "demo"))
	if len(archives) != 1 {
		t.Fatalf("archives: %v", archives)
	}
	if !snSameTree(snTree(t, archives[0]), before) {
		t.Errorf("archive differs from the original skill: %v", snTree(t, archives[0]))
	}

	if !dmRestoreSkill(c, "demo") {
		t.Fatal("restore refused")
	}
	if !snSameTree(snTree(t, src), before) {
		t.Errorf("restored skill differs from the original: %v", snTree(t, src))
	}
	if m := snGlob(t, filepath.Join(claude, "_backups", "skills-archived-*")); len(m) != 0 {
		t.Errorf("empty archive dir left behind: %v", m)
	}
}

func TestSnSkillArchiveNeverLosesTheSkill(t *testing.T) {
	t.Run("missing skill", func(t *testing.T) {
		c, _, _ := snSettingsCtx(t)
		if dmArchiveSkill(c, "ghost") {
			t.Error("archived a skill that does not exist")
		}
		if m := snGlob(t, filepath.Join(c.env.claudeDir, "_backups", "skills-archived-*")); len(m) != 0 {
			t.Errorf("archive dir created: %v", m)
		}
	})
	t.Run("archive target already exists", func(t *testing.T) {
		c, _, _ := snSettingsCtx(t)
		src := snSkill(t, c.env.claudeDir, "demo", map[string]string{"SKILL.md": snSkillMD})
		if !dmArchiveSkill(c, "demo") {
			t.Fatal("first archive refused")
		}
		snSkill(t, c.env.claudeDir, "demo", map[string]string{"SKILL.md": "new version"})
		if dmArchiveSkill(c, "demo") {
			t.Error("a second archive overwrote the first")
		}
		if got, _ := snRead(t, filepath.Join(src, "SKILL.md")); got != "new version" {
			t.Errorf("live skill touched: %q", got)
		}
		arch := snGlob(t, filepath.Join(c.env.claudeDir, "_backups", "skills-archived-*", "demo", "SKILL.md"))
		if len(arch) != 1 {
			t.Fatalf("archives: %v", arch)
		}
		if got, _ := snRead(t, arch[0]); got != snSkillMD {
			t.Errorf("first archive was overwritten: %q", got)
		}
	})
	t.Run("unsafe names", func(t *testing.T) {
		c, _, _ := snSettingsCtx(t)
		outside := filepath.Join(c.env.claudeDir, "keepme.txt")
		snWrite(t, outside, "x")
		snSkill(t, c.env.claudeDir, "demo", map[string]string{"SKILL.md": snSkillMD})
		for _, name := range []string{"", "..", "../keepme.txt", `..\keepme.txt`, "a/b", "C:evil", "demo.", "demo ", ".. "} {
			if dmArchiveSkill(c, name) || dmRestoreSkill(c, name) {
				t.Errorf("name %q accepted", name)
			}
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("file outside skills/ is gone: %v", err)
		}
		if _, err := os.Stat(filepath.Join(c.env.claudeDir, "skills", "demo", "SKILL.md")); err != nil {
			t.Errorf("skill disturbed: %v", err)
		}
	})
}

func TestSnSkillRestoreNeverOverwrites(t *testing.T) {
	c, _, _ := snSettingsCtx(t)
	claude := c.env.claudeDir
	src := snSkill(t, claude, "demo", map[string]string{"SKILL.md": snSkillMD})
	if !dmArchiveSkill(c, "demo") {
		t.Fatal("archive refused")
	}
	snSkill(t, claude, "demo", map[string]string{"SKILL.md": "user rewrote it"})
	if dmRestoreSkill(c, "demo") {
		t.Fatal("restore over an existing skill")
	}
	if got, _ := snRead(t, filepath.Join(src, "SKILL.md")); got != "user rewrote it" {
		t.Errorf("live skill overwritten: %q", got)
	}
	if arch := snGlob(t, filepath.Join(claude, "_backups", "skills-archived-*", "demo", "SKILL.md")); len(arch) != 1 {
		t.Errorf("archive was consumed: %v", arch)
	}
	// nothing archived under that name
	if dmRestoreSkill(c, "nothing-archived") {
		t.Error("restored a skill that was never archived")
	}
}

func TestSnSkillSymlinkIsArchivedAsMarker(t *testing.T) {
	c, _, _ := snSettingsCtx(t)
	claude := c.env.claudeDir
	target := filepath.Join(t.TempDir(), "real-skill")
	snWrite(t, filepath.Join(target, "SKILL.md"), snSkillMD)
	if err := os.MkdirAll(filepath.Join(claude, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(claude, "skills", "linked")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlink privilege: %v", err)
	}
	if !dmArchiveSkill(c, "linked") {
		t.Fatal("archive refused")
	}
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
		t.Fatalf("archiving a link deleted the target's files: %v", err)
	}
	if !dmRestoreSkill(c, "linked") {
		t.Fatal("restore refused")
	}
	if got, err := os.Readlink(link); err != nil || !strings.EqualFold(got, target) {
		t.Errorf("link not restored: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(target, "SKILL.md")); err != nil {
		t.Errorf("target damaged by restore: %v", err)
	}
}

// apply-safe has its own copy of the archive/restore flow (with printed lines).
func TestSnApplySafeManageSkillRoundTrip(t *testing.T) {
	c, _, _ := snSettingsCtx(t)
	r := &avApplyRun{x: &avCtx{c: c}}
	files := map[string]string{"SKILL.md": snSkillMD, "x/y.txt": "why"}
	src := snSkill(t, c.env.claudeDir, "demo", files)
	before := snTree(t, src)

	if !r.manageSkill("archive", "demo") {
		t.Fatalf("archive refused: %s", c.out.String())
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Error("skill still in skills/")
	}
	if !r.manageSkill("archive", "demo") {
		// second archive: source is gone, must report not found and not fail loudly
		if !strings.Contains(c.out.String(), "not found") {
			t.Errorf("unexpected output: %s", c.out.String())
		}
	}
	if !r.manageSkill("restore", "demo") {
		t.Fatalf("restore refused: %s", c.out.String())
	}
	if !snSameTree(snTree(t, src), before) {
		t.Errorf("restored tree differs: %v", snTree(t, src))
	}
	for _, bad := range []string{"", "..", "a/b", `a\b`, "."} {
		if r.manageSkill("archive", bad) || r.manageSkill("restore", bad) {
			t.Errorf("name %q accepted", bad)
		}
	}
}

// ---- MCP disable / enable ---------------------------------------------------

const snMCPSettings = `{
  "theme": "dark",
  "futureThing": {"a": [1, 2]},
  "mcpServers": {
    "alpha": {"command": "node", "args": ["a.js"]},
    "beta": {"command": "python", "args": ["b.py"], "env": {"K": "v"}}
  },
  "hooks": {"Stop": []}
}
`

func TestSnMCPDisableEnableRoundTrip(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, snMCPSettings)

	if !dmDisableMCP(c, "alpha") {
		t.Fatalf("disable refused: %s", ssSettingsState.lastRefusal)
	}
	mid := snParse(t, mustRead(t, p))
	servers, _ := jsonObjGet(mid, "mcpServers")
	disabled, _ := jsonObjGet(mid, dmDisabledMCPKey)
	if _, has := jsonObjGet(servers.(jsonObj), "alpha"); has {
		t.Error("alpha still active")
	}
	if _, has := jsonObjGet(servers.(jsonObj), "beta"); !has {
		t.Error("beta lost")
	}
	if _, has := jsonObjGet(disabled.(jsonObj), "alpha"); !has {
		t.Error("alpha not in the disabled list")
	}
	for _, k := range []string{"theme", "futureThing", "hooks"} {
		if _, has := jsonObjGet(mid, k); !has {
			t.Errorf("key %q lost", k)
		}
	}

	if !dmEnableMCP(c, "alpha") {
		t.Fatalf("enable refused: %s", ssSettingsState.lastRefusal)
	}
	end := snParse(t, mustRead(t, p))
	if _, has := jsonObjGet(end, dmDisabledMCPKey); has {
		t.Error("empty disabled list was kept")
	}
	orig := snParse(t, snMCPSettings)
	for _, k := range []string{"theme", "futureThing", "hooks"} {
		a, _ := jsonObjGet(orig, k)
		b, _ := jsonObjGet(end, k)
		if jsonDumps(a, true, true) != jsonDumps(b, true, true) {
			t.Errorf("key %q changed", k)
		}
	}
	a, _ := jsonObjGet(orig, "mcpServers")
	b, _ := jsonObjGet(end, "mcpServers")
	// same servers and configs; order may differ (alpha moved to the end)
	if !ssPyEqual(a, b) {
		t.Errorf("servers after round trip:\n%s\nwant\n%s", jsonDumps(b, true, true), jsonDumps(a, true, true))
	}
	snNoSettingsTemps(t, p)
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	s, ok := snRead(t, p)
	if !ok {
		t.Fatalf("%s is missing", p)
	}
	return s
}

func TestSnMCPNeverWritesWhenItCannotRead(t *testing.T) {
	for name, content := range map[string]string{
		"malformed": "{ nope",
		"empty obj": "{}",
		"array":     "[]",
	} {
		t.Run(name, func(t *testing.T) {
			c, p, _ := snSettingsCtx(t)
			snWrite(t, p, content)
			if dmDisableMCP(c, "alpha") || dmEnableMCP(c, "alpha") {
				t.Error("changed an unreadable or empty settings.json")
			}
			if after, _ := snRead(t, p); after != content {
				t.Errorf("file changed: %q", after)
			}
			snNoSettingsTemps(t, p)
		})
	}
	t.Run("unknown server", func(t *testing.T) {
		c, p, _ := snSettingsCtx(t)
		snWrite(t, p, snMCPSettings)
		if dmDisableMCP(c, "nope") || dmEnableMCP(c, "alpha") {
			t.Error("acted on a server that is not there")
		}
		if after, _ := snRead(t, p); after != snMCPSettings {
			t.Errorf("file changed: %q", after)
		}
	})
}

// ---- apply-safe: receipts, backup, undo --------------------------------------

func TestSnApplySafeArgs(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		args    []string
		want    avApplyOpts
		help    bool
		problem string
	}{
		{nil, avApplyOpts{}, false, ""},
		{[]string{"--json", "--yes"}, avApplyOpts{json: true, yes: true}, false, ""},
		{[]string{"--yes", "--token", "abc"}, avApplyOpts{yes: true, token: str("abc")}, false, ""},
		{[]string{"--token=abc", "--only", "a,b"}, avApplyOpts{token: str("abc"), only: str("a,b")}, false, ""},
		{[]string{"--undo", "r1"}, avApplyOpts{undo: str("r1")}, false, ""},
		{[]string{"--li"}, avApplyOpts{list: true}, false, ""}, // argparse abbreviation
		{[]string{"-h"}, avApplyOpts{}, true, ""},
		{[]string{"--token"}, avApplyOpts{}, false, "argument --token: expected one argument"},
		{[]string{"--token", "--yes"}, avApplyOpts{}, false, "argument --token: expected one argument"},
		{[]string{"--json=1"}, avApplyOpts{}, false, "argument --json: ignored explicit argument '1'"},
		{[]string{"--bogus"}, avApplyOpts{}, false, "unrecognized arguments: --bogus"},
		{[]string{"stray"}, avApplyOpts{}, false, "unrecognized arguments: stray"},
	}
	for _, tc := range cases {
		got, help, problem := avApplyArgs(tc.args)
		if help != tc.help || problem != tc.problem {
			t.Errorf("%v: help=%v problem=%q, want help=%v problem=%q", tc.args, help, problem, tc.help, tc.problem)
			continue
		}
		if problem == "" && !help {
			eq := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
			if got.json != tc.want.json || got.yes != tc.want.yes || got.list != tc.want.list ||
				!eq(got.token, tc.want.token) || !eq(got.only, tc.want.only) || !eq(got.undo, tc.want.undo) {
				t.Errorf("%v: opts %+v, want %+v", tc.args, got, tc.want)
			}
		}
	}
}

func TestSnApplySafeReceiptsAndBackup(t *testing.T) {
	c, p, snap := snSettingsCtx(t)
	r := &avApplyRun{x: &avCtx{c: c}}

	if rows := avReceipts(r.x); len(rows) != 0 {
		t.Errorf("receipts before any write: %v", rows)
	}
	r.appendReceipt(jsonObj{{"receipt_id", "r1"}, {"status", "pending"}})
	r.appendReceipt(jsonObj{{"receipt_id", "r1"}, {"status", "complete"}})
	rows := avReceipts(r.x)
	if len(rows) != 2 {
		t.Fatalf("receipts: %v", rows)
	}
	if id, _ := jsonObjGet(rows[1], "status"); id != "complete" {
		t.Errorf("order not kept: %v", rows)
	}
	// a damaged line does not hide the others
	f, err := os.OpenFile(filepath.Join(snap, "apply_safe_receipts.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{not json\n")
	f.Close()
	if rows := avReceipts(r.x); len(rows) != 2 {
		t.Errorf("a bad line changed the receipts: %d rows", len(rows))
	}

	// no settings.json: no backup, no directory
	if got := r.backupSettings(); got != "" {
		t.Errorf("backup of a missing file: %q", got)
	}
	snWrite(t, p, snMCPSettings)
	first := r.backupSettings()
	snWrite(t, p, `{"changed": true}`)
	second := r.backupSettings()
	if first == "" || second == "" || first == second {
		t.Fatalf("backups: %q %q", first, second)
	}
	if got, _ := snRead(t, first); got != snMCPSettings {
		t.Errorf("first backup is not a copy of the original: %q", got)
	}
	if got, _ := snRead(t, second); got != `{"changed": true}` {
		t.Errorf("second backup: %q", got)
	}
	if filepath.Base(second) != "settings.json-1" {
		t.Errorf("second backup name: %s", filepath.Base(second))
	}
}

// disable an MCP server through apply-safe's own path, then undo it from the
// receipt: settings.json comes back byte for byte (the format promise).
func TestSnApplySafeUndoRestoresOriginalBytes(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	// tab-indented, no trailing newline: nothing the writer would produce
	original := "{\n\t\"mcpServers\": {\n\t\t\"alpha\": {\"command\": \"node\"}\n\t},\n\t\"keep\": 1\n}"
	snWrite(t, p, original)
	r := &avApplyRun{x: &avCtx{c: c}}

	backup := r.backupSettings()
	if backup == "" {
		t.Fatal("no backup")
	}
	if !r.manageMCP("disable", "alpha") {
		t.Fatalf("disable refused: %s %s", c.out.String(), c.err.String())
	}
	if now, _ := snRead(t, p); now == original || !strings.Contains(now, dmDisabledMCPKey) {
		t.Fatalf("settings not changed: %q", now)
	}
	r.appendReceipt(jsonObj{{"receipt_id", "r1"}, {"status", "complete"}, {"backup_path", backup},
		{"items", []any{jsonObj{{"id", "unused_mcp:alpha"}, {"kind", "unused_mcp"}, {"ok", true}, {"undo_action", "enable"}}}}})

	res := r.undo("r1")
	if ok, _ := jsonObjGet(res, "ok"); ok != true {
		t.Fatalf("undo failed: %s", jsonDumps(res, true, true))
	}
	if after, _ := snRead(t, p); after != original {
		t.Errorf("settings.json after undo:\n%q\nwant\n%q", after, original)
	}
	snNoSettingsTemps(t, p)

	// a second undo of the same receipt is refused and changes nothing
	again := r.undo("r1")
	if e, _ := jsonObjGet(again, "error"); e != "This receipt was already undone." {
		t.Errorf("second undo: %s", jsonDumps(again, true, true))
	}
	if after, _ := snRead(t, p); after != original {
		t.Error("second undo touched settings.json")
	}
}

func TestSnApplySafeUndoRefusals(t *testing.T) {
	c, p, snap := snSettingsCtx(t)
	snWrite(t, p, `{"a": 1}`)
	r := &avApplyRun{x: &avCtx{c: c}}

	if res := r.undo("nope"); jsonDumps(res, true, true) != `{"error": "Receipt not found.", "ok": false}` {
		t.Errorf("unknown receipt: %s", jsonDumps(res, true, true))
	}

	// a backup outside <snap>/apply-safe-backups is never trusted
	outside := filepath.Join(t.TempDir(), "evil.json")
	snWrite(t, outside, `{"hacked": true}`)
	r.appendReceipt(jsonObj{{"receipt_id", "r2"}, {"status", "complete"}, {"backup_path", outside}, {"items", []any{}}})
	res := r.undo("r2")
	if e, _ := jsonObjGet(res, "error"); e != "Settings backup is unavailable." {
		t.Errorf("outside backup: %s", jsonDumps(res, true, true))
	}
	if after, _ := snRead(t, p); after != `{"a": 1}` {
		t.Errorf("settings.json changed: %q", after)
	}
	// and a missing backup inside the directory (when the directory itself is
	// missing the undo hands off instead: ssResolveLoose cannot resolve it)
	if err := os.MkdirAll(filepath.Join(snap, "apply-safe-backups"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.appendReceipt(jsonObj{{"receipt_id", "r3"}, {"status", "complete"},
		{"backup_path", filepath.Join(snap, "apply-safe-backups", "settings.json")}, {"items", []any{}}})
	res = r.undo("r3")
	if e, _ := jsonObjGet(res, "error"); e != "Settings backup is unavailable." {
		t.Errorf("missing backup: %s", jsonDumps(res, true, true))
	}
}

// restoreFormat only rewrites the file when it still means what the backup
// meant; a semantic change by someone else is never overwritten.
func TestSnApplySafeRestoreFormat(t *testing.T) {
	c, p, snap := snSettingsCtx(t)
	r := &avApplyRun{x: &avCtx{c: c}}
	backup := filepath.Join(snap, "apply-safe-backups", "settings.json")
	snWrite(t, backup, "{\"a\":   1,\r\n \"b\": [1,2]}")

	// same meaning, other formatting: the backup's bytes come back
	snWrite(t, p, "{\n  \"a\": 1,\n  \"b\": [\n    1,\n    2\n  ]\n}\n")
	if !r.restoreFormat(backup) {
		t.Fatal("restoreFormat returned false")
	}
	if got, _ := snRead(t, p); got != "{\"a\":   1,\r\n \"b\": [1,2]}" {
		t.Errorf("format not restored: %q", got)
	}

	// different meaning: left alone
	snWrite(t, p, `{"a": 2}`)
	_ = r.restoreFormat(backup)
	if got, _ := snRead(t, p); got != `{"a": 2}` {
		t.Errorf("a changed file was overwritten: %q", got)
	}
	snNoSettingsTemps(t, p)
}
