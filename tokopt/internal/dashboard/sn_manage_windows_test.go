//go:build windows

package dashboard

// ---- skill archive / restore ------------------------------------------------

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/advice"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// snManageCtx is a command context whose Claude dir is a temp dir. It
// returns the context, the settings.json path and the snapshot dir.
func snManageCtx(t *testing.T) (c *settings.SsCtx, settingsPath, snap string) {
	t.Helper()
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	snap = filepath.Join(t.TempDir(), "snap")
	c = &settings.SsCtx{Home: claudeDir, Snap: snap, Now: time.Now(), Env: &platform.Env{
		ClaudeDir: claudeDir,
		Now:       time.Now(),
		Lookup:    func(string) (string, bool) { return "", false },
	}}
	// the read -> write state lives on the context: a new one starts clean
	return c, filepath.Join(claudeDir, "settings.json"), snap
}

// snManageNoTemps fails when a write left a temp file next to settings.json.
func snManageNoTemps(t *testing.T, settingsPath string) {
	t.Helper()
	dir := filepath.Dir(settingsPath)
	for _, pat := range []string{".settings-*.json", ".apply-safe-*"} {
		if m := testkit.SnGlob(t, filepath.Join(dir, pat)); len(m) != 0 {
			t.Errorf("leftover temp files: %v", m)
		}
	}
}

// ---- skill archive / restore ------------------------------------------------

// snSkill creates <claude>/skills/<name> with the given files.
func snSkill(t *testing.T, claudeDir, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(claudeDir, "skills", name)
	for rel, content := range files {
		testkit.SnWrite(t, filepath.Join(dir, rel), content)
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
	c, _, _ := snManageCtx(t)
	claude := c.Env.ClaudeDir
	files := map[string]string{"SKILL.md": snSkillMD, "refs/a.txt": "alpha", "refs/deep/b.bin": "\x00\x01\x02"}
	src := snSkill(t, claude, "demo", files)
	before := snTree(t, src)

	if !dmArchiveSkill(c, "demo") {
		t.Fatal("archive refused")
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Error("skill is still in skills/ after the archive")
	}
	archives := testkit.SnGlob(t, filepath.Join(claude, "_backups", "skills-archived-*", "demo"))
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
	if m := testkit.SnGlob(t, filepath.Join(claude, "_backups", "skills-archived-*")); len(m) != 0 {
		t.Errorf("empty archive dir left behind: %v", m)
	}
}

func TestSnSkillArchiveNeverLosesTheSkill(t *testing.T) {
	t.Run("missing skill", func(t *testing.T) {
		c, _, _ := snManageCtx(t)
		if dmArchiveSkill(c, "ghost") {
			t.Error("archived a skill that does not exist")
		}
		if m := testkit.SnGlob(t, filepath.Join(c.Env.ClaudeDir, "_backups", "skills-archived-*")); len(m) != 0 {
			t.Errorf("archive dir created: %v", m)
		}
	})
	t.Run("archive target already exists", func(t *testing.T) {
		c, _, _ := snManageCtx(t)
		src := snSkill(t, c.Env.ClaudeDir, "demo", map[string]string{"SKILL.md": snSkillMD})
		if !dmArchiveSkill(c, "demo") {
			t.Fatal("first archive refused")
		}
		snSkill(t, c.Env.ClaudeDir, "demo", map[string]string{"SKILL.md": "new version"})
		if dmArchiveSkill(c, "demo") {
			t.Error("a second archive overwrote the first")
		}
		if got, _ := testkit.SnRead(t, filepath.Join(src, "SKILL.md")); got != "new version" {
			t.Errorf("live skill touched: %q", got)
		}
		arch := testkit.SnGlob(t, filepath.Join(c.Env.ClaudeDir, "_backups", "skills-archived-*", "demo", "SKILL.md"))
		if len(arch) != 1 {
			t.Fatalf("archives: %v", arch)
		}
		if got, _ := testkit.SnRead(t, arch[0]); got != snSkillMD {
			t.Errorf("first archive was overwritten: %q", got)
		}
	})
	t.Run("unsafe names", func(t *testing.T) {
		c, _, _ := snManageCtx(t)
		outside := filepath.Join(c.Env.ClaudeDir, "keepme.txt")
		testkit.SnWrite(t, outside, "x")
		snSkill(t, c.Env.ClaudeDir, "demo", map[string]string{"SKILL.md": snSkillMD})
		for _, name := range []string{"", "..", "../keepme.txt", `..\keepme.txt`, "a/b", "C:evil", "demo.", "demo ", ".. "} {
			if dmArchiveSkill(c, name) || dmRestoreSkill(c, name) {
				t.Errorf("name %q accepted", name)
			}
		}
		if _, err := os.Stat(outside); err != nil {
			t.Errorf("file outside skills/ is gone: %v", err)
		}
		if _, err := os.Stat(filepath.Join(c.Env.ClaudeDir, "skills", "demo", "SKILL.md")); err != nil {
			t.Errorf("skill disturbed: %v", err)
		}
	})
}

func TestSnSkillRestoreNeverOverwrites(t *testing.T) {
	c, _, _ := snManageCtx(t)
	claude := c.Env.ClaudeDir
	src := snSkill(t, claude, "demo", map[string]string{"SKILL.md": snSkillMD})
	if !dmArchiveSkill(c, "demo") {
		t.Fatal("archive refused")
	}
	snSkill(t, claude, "demo", map[string]string{"SKILL.md": "user rewrote it"})
	if dmRestoreSkill(c, "demo") {
		t.Fatal("restore over an existing skill")
	}
	if got, _ := testkit.SnRead(t, filepath.Join(src, "SKILL.md")); got != "user rewrote it" {
		t.Errorf("live skill overwritten: %q", got)
	}
	if arch := testkit.SnGlob(t, filepath.Join(claude, "_backups", "skills-archived-*", "demo", "SKILL.md")); len(arch) != 1 {
		t.Errorf("archive was consumed: %v", arch)
	}
	// nothing archived under that name
	if dmRestoreSkill(c, "nothing-archived") {
		t.Error("restored a skill that was never archived")
	}
}

func TestSnSkillSymlinkIsArchivedAsMarker(t *testing.T) {
	c, _, _ := snManageCtx(t)
	claude := c.Env.ClaudeDir
	target := filepath.Join(t.TempDir(), "real-skill")
	testkit.SnWrite(t, filepath.Join(target, "SKILL.md"), snSkillMD)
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
	c, _, _ := snManageCtx(t)
	r := &cmdmisc.AvApplyRun{X: &analytics.AvCtx{C: c}}
	files := map[string]string{"SKILL.md": snSkillMD, "x/y.txt": "why"}
	src := snSkill(t, c.Env.ClaudeDir, "demo", files)
	before := snTree(t, src)

	if !r.ManageSkill("archive", "demo") {
		t.Fatalf("archive refused: %s", c.Out.String())
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Error("skill still in skills/")
	}
	if !r.ManageSkill("archive", "demo") {
		// second archive: source is gone, must report not found and not fail loudly
		if !strings.Contains(c.Out.String(), "not found") {
			t.Errorf("unexpected output: %s", c.Out.String())
		}
	}
	if !r.ManageSkill("restore", "demo") {
		t.Fatalf("restore refused: %s", c.Out.String())
	}
	if !snSameTree(snTree(t, src), before) {
		t.Errorf("restored tree differs: %v", snTree(t, src))
	}
	for _, bad := range []string{"", "..", "a/b", `a\b`, "."} {
		if r.ManageSkill("archive", bad) || r.ManageSkill("restore", bad) {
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
	c, p, _ := snManageCtx(t)
	testkit.SnWrite(t, p, snMCPSettings)

	if !cmdmisc.DmDisableMCP(c, "alpha") {
		t.Fatalf("disable refused: %s", c.Settings.LastRefusal)
	}
	mid := testkit.SnParse(t, testkit.MustRead(t, p))
	servers, _ := pyx.JsonObjGet(mid, "mcpServers")
	disabled, _ := pyx.JsonObjGet(mid, analytics.DmDisabledMCPKey)
	if _, has := pyx.JsonObjGet(servers.(pyx.JsonObj), "alpha"); has {
		t.Error("alpha still active")
	}
	if _, has := pyx.JsonObjGet(servers.(pyx.JsonObj), "beta"); !has {
		t.Error("beta lost")
	}
	if _, has := pyx.JsonObjGet(disabled.(pyx.JsonObj), "alpha"); !has {
		t.Error("alpha not in the disabled list")
	}
	for _, k := range []string{"theme", "futureThing", "hooks"} {
		if _, has := pyx.JsonObjGet(mid, k); !has {
			t.Errorf("key %q lost", k)
		}
	}

	if !cmdmisc.DmEnableMCP(c, "alpha") {
		t.Fatalf("enable refused: %s", c.Settings.LastRefusal)
	}
	end := testkit.SnParse(t, testkit.MustRead(t, p))
	if _, has := pyx.JsonObjGet(end, analytics.DmDisabledMCPKey); has {
		t.Error("empty disabled list was kept")
	}
	orig := testkit.SnParse(t, snMCPSettings)
	for _, k := range []string{"theme", "futureThing", "hooks"} {
		a, _ := pyx.JsonObjGet(orig, k)
		b, _ := pyx.JsonObjGet(end, k)
		if pyx.JsonDumps(a, true, true) != pyx.JsonDumps(b, true, true) {
			t.Errorf("key %q changed", k)
		}
	}
	a, _ := pyx.JsonObjGet(orig, "mcpServers")
	b, _ := pyx.JsonObjGet(end, "mcpServers")
	// same servers and configs; order may differ (alpha moved to the end)
	if !settings.SsPyEqual(a, b) {
		t.Errorf("servers after round trip:\n%s\nwant\n%s", pyx.JsonDumps(b, true, true), pyx.JsonDumps(a, true, true))
	}
	snManageNoTemps(t, p)
}

func TestSnMCPNeverWritesWhenItCannotRead(t *testing.T) {
	for name, content := range map[string]string{
		"malformed": "{ nope",
		"empty obj": "{}",
		"array":     "[]",
	} {
		t.Run(name, func(t *testing.T) {
			c, p, _ := snManageCtx(t)
			testkit.SnWrite(t, p, content)
			if cmdmisc.DmDisableMCP(c, "alpha") || cmdmisc.DmEnableMCP(c, "alpha") {
				t.Error("changed an unreadable or empty settings.json")
			}
			if after, _ := testkit.SnRead(t, p); after != content {
				t.Errorf("file changed: %q", after)
			}
			snManageNoTemps(t, p)
		})
	}
	t.Run("unknown server", func(t *testing.T) {
		c, p, _ := snManageCtx(t)
		testkit.SnWrite(t, p, snMCPSettings)
		if cmdmisc.DmDisableMCP(c, "nope") || cmdmisc.DmEnableMCP(c, "alpha") {
			t.Error("acted on a server that is not there")
		}
		if after, _ := testkit.SnRead(t, p); after != snMCPSettings {
			t.Errorf("file changed: %q", after)
		}
	})
}

// ---- apply-safe: receipts, backup, undo --------------------------------------

func TestSnApplySafeArgs(t *testing.T) {
	str := func(s string) *string { return &s }
	cases := []struct {
		args    []string
		want    advice.AvApplyOpts
		help    bool
		problem string
	}{
		{nil, advice.AvApplyOpts{}, false, ""},
		{[]string{"--json", "--yes"}, advice.AvApplyOpts{Json: true, Yes: true}, false, ""},
		{[]string{"--yes", "--token", "abc"}, advice.AvApplyOpts{Yes: true, Token: str("abc")}, false, ""},
		{[]string{"--token=abc", "--only", "a,b"}, advice.AvApplyOpts{Token: str("abc"), Only: str("a,b")}, false, ""},
		{[]string{"--undo", "r1"}, advice.AvApplyOpts{Undo: str("r1")}, false, ""},
		{[]string{"--li"}, advice.AvApplyOpts{List: true}, false, ""}, // argparse abbreviation
		{[]string{"-h"}, advice.AvApplyOpts{}, true, ""},
		{[]string{"--token"}, advice.AvApplyOpts{}, false, "argument --token: expected one argument"},
		{[]string{"--token", "--yes"}, advice.AvApplyOpts{}, false, "argument --token: expected one argument"},
		{[]string{"--json=1"}, advice.AvApplyOpts{}, false, "argument --json: ignored explicit argument '1'"},
		{[]string{"--bogus"}, advice.AvApplyOpts{}, false, "unrecognized arguments: --bogus"},
		{[]string{"stray"}, advice.AvApplyOpts{}, false, "unrecognized arguments: stray"},
	}
	for _, tc := range cases {
		got, help, problem := advice.AvApplyArgs(tc.args)
		if help != tc.help || problem != tc.problem {
			t.Errorf("%v: help=%v problem=%q, want help=%v problem=%q", tc.args, help, problem, tc.help, tc.problem)
			continue
		}
		if problem == "" && !help {
			eq := func(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
			if got.Json != tc.want.Json || got.Yes != tc.want.Yes || got.List != tc.want.List ||
				!eq(got.Token, tc.want.Token) || !eq(got.Only, tc.want.Only) || !eq(got.Undo, tc.want.Undo) {
				t.Errorf("%v: opts %+v, want %+v", tc.args, got, tc.want)
			}
		}
	}
}

func TestSnApplySafeReceiptsAndBackup(t *testing.T) {
	c, p, snap := snManageCtx(t)
	r := &cmdmisc.AvApplyRun{X: &analytics.AvCtx{C: c}}

	if rows := advice.AvReceipts(r.X); len(rows) != 0 {
		t.Errorf("receipts before any write: %v", rows)
	}
	advice.AppendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: "r1"}, {K: "status", V: "pending"}})
	advice.AppendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: "r1"}, {K: "status", V: "complete"}})
	rows := advice.AvReceipts(r.X)
	if len(rows) != 2 {
		t.Fatalf("receipts: %v", rows)
	}
	if id, _ := pyx.JsonObjGet(rows[1], "status"); id != "complete" {
		t.Errorf("order not kept: %v", rows)
	}
	// a damaged line does not hide the others
	f, err := os.OpenFile(filepath.Join(snap, "apply_safe_receipts.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("{not json\n")
	f.Close()
	if rows := advice.AvReceipts(r.X); len(rows) != 2 {
		t.Errorf("a bad line changed the receipts: %d rows", len(rows))
	}

	// no settings.json: no backup, no directory
	if got := advice.BackupSettings(r); got != "" {
		t.Errorf("backup of a missing file: %q", got)
	}
	testkit.SnWrite(t, p, snMCPSettings)
	first := advice.BackupSettings(r)
	testkit.SnWrite(t, p, `{"changed": true}`)
	second := advice.BackupSettings(r)
	if first == "" || second == "" || first == second {
		t.Fatalf("backups: %q %q", first, second)
	}
	if got, _ := testkit.SnRead(t, first); got != snMCPSettings {
		t.Errorf("first backup is not a copy of the original: %q", got)
	}
	if got, _ := testkit.SnRead(t, second); got != `{"changed": true}` {
		t.Errorf("second backup: %q", got)
	}
	if filepath.Base(second) != "settings.json-1" {
		t.Errorf("second backup name: %s", filepath.Base(second))
	}
}

// disable an MCP server through apply-safe's own path, then undo it from the
// receipt: settings.json comes back byte for byte (the format promise).
func TestSnApplySafeUndoRestoresOriginalBytes(t *testing.T) {
	c, p, _ := snManageCtx(t)
	// tab-indented, no trailing newline: nothing the writer would produce
	original := "{\n\t\"mcpServers\": {\n\t\t\"alpha\": {\"command\": \"node\"}\n\t},\n\t\"keep\": 1\n}"
	testkit.SnWrite(t, p, original)
	r := &cmdmisc.AvApplyRun{X: &analytics.AvCtx{C: c}}

	backup := advice.BackupSettings(r)
	if backup == "" {
		t.Fatal("no backup")
	}
	if !advice.ManageMCP(r, "disable", "alpha") {
		t.Fatalf("disable refused: %s %s", c.Out.String(), c.Err.String())
	}
	if now, _ := testkit.SnRead(t, p); now == original || !strings.Contains(now, analytics.DmDisabledMCPKey) {
		t.Fatalf("settings not changed: %q", now)
	}
	advice.AppendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: "r1"}, {K: "status", V: "complete"}, {K: "backup_path", V: backup},
		{K: "items", V: []any{pyx.JsonObj{{K: "id", V: "unused_mcp:alpha"}, {K: "kind", V: "unused_mcp"}, {K: "ok", V: true}, {K: "undo_action", V: "enable"}}}}})

	res := advice.Undo(r, "r1")
	if ok, _ := pyx.JsonObjGet(res, "ok"); ok != true {
		t.Fatalf("undo failed: %s", pyx.JsonDumps(res, true, true))
	}
	if after, _ := testkit.SnRead(t, p); after != original {
		t.Errorf("settings.json after undo:\n%q\nwant\n%q", after, original)
	}
	snManageNoTemps(t, p)

	// a second undo of the same receipt is refused and changes nothing
	again := advice.Undo(r, "r1")
	if e, _ := pyx.JsonObjGet(again, "error"); e != "This receipt was already undone." {
		t.Errorf("second undo: %s", pyx.JsonDumps(again, true, true))
	}
	if after, _ := testkit.SnRead(t, p); after != original {
		t.Error("second undo touched settings.json")
	}
}

func TestSnApplySafeUndoRefusals(t *testing.T) {
	c, p, snap := snManageCtx(t)
	testkit.SnWrite(t, p, `{"a": 1}`)
	r := &cmdmisc.AvApplyRun{X: &analytics.AvCtx{C: c}}

	if res := advice.Undo(r, "nope"); pyx.JsonDumps(res, true, true) != `{"error": "Receipt not found.", "ok": false}` {
		t.Errorf("unknown receipt: %s", pyx.JsonDumps(res, true, true))
	}

	// a backup outside <snap>/apply-safe-backups is never trusted
	outside := filepath.Join(t.TempDir(), "evil.json")
	testkit.SnWrite(t, outside, `{"hacked": true}`)
	advice.AppendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: "r2"}, {K: "status", V: "complete"}, {K: "backup_path", V: outside}, {K: "items", V: []any{}}})
	res := advice.Undo(r, "r2")
	if e, _ := pyx.JsonObjGet(res, "error"); e != "Settings backup is unavailable." {
		t.Errorf("outside backup: %s", pyx.JsonDumps(res, true, true))
	}
	if after, _ := testkit.SnRead(t, p); after != `{"a": 1}` {
		t.Errorf("settings.json changed: %q", after)
	}
	// and a missing backup inside the directory (when the directory itself is
	// missing the undo hands off instead: settings.SsResolveLoose cannot resolve it)
	if err := os.MkdirAll(filepath.Join(snap, "apply-safe-backups"), 0o755); err != nil {
		t.Fatal(err)
	}
	advice.AppendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: "r3"}, {K: "status", V: "complete"},
		{K: "backup_path", V: filepath.Join(snap, "apply-safe-backups", "settings.json")}, {K: "items", V: []any{}}})
	res = advice.Undo(r, "r3")
	if e, _ := pyx.JsonObjGet(res, "error"); e != "Settings backup is unavailable." {
		t.Errorf("missing backup: %s", pyx.JsonDumps(res, true, true))
	}
}

// advice.RestoreFormat only rewrites the file when it still means what the backup
// meant; a semantic change by someone else is never overwritten.
func TestSnApplySafeRestoreFormat(t *testing.T) {
	c, p, snap := snManageCtx(t)
	r := &cmdmisc.AvApplyRun{X: &analytics.AvCtx{C: c}}
	backup := filepath.Join(snap, "apply-safe-backups", "settings.json")
	testkit.SnWrite(t, backup, "{\"a\":   1,\r\n \"b\": [1,2]}")

	// same meaning, other formatting: the backup's bytes come back
	testkit.SnWrite(t, p, "{\n  \"a\": 1,\n  \"b\": [\n    1,\n    2\n  ]\n}\n")
	if !advice.RestoreFormat(r, backup) {
		t.Fatal("restoreFormat returned false")
	}
	if got, _ := testkit.SnRead(t, p); got != "{\"a\":   1,\r\n \"b\": [1,2]}" {
		t.Errorf("format not restored: %q", got)
	}

	// different meaning: left alone
	testkit.SnWrite(t, p, `{"a": 2}`)
	_ = advice.RestoreFormat(r, backup)
	if got, _ := testkit.SnRead(t, p); got != `{"a": 2}` {
		t.Errorf("a changed file was overwritten: %q", got)
	}
	snManageNoTemps(t, p)
}
