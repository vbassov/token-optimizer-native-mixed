//go:build windows

package cmdmisc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// `cleanup --confirm` on settings.json: every hook we shipped goes, the user's
// hooks that only look like ours stay, and a backup is taken first. Only the
// settings step runs: the daemon step would reach the real scheduled task.
// Cases from tests/test_hook_ownership.py (CLEANUP_USERS and the starter set).
func TestPgCleanupRemovesOursAndKeepsLookalikes(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	root := filepath.Join(dir, "plugin")
	snap := filepath.Join(dir, "snap")
	for _, d := range []string{filepath.Join(root, quality.RpScriptsDirRel), snap} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}

	hook := func(cmd string) any { return pyx.JsonObj{{K: "type", V: "command"}, {K: "command", V: cmd}} }
	var users []any
	for _, cmd := range []string{
		"curl -fsS http://localhost:8080/ensure-health", "mytool ensure-health --all",
		"kubectl get pods # quality-cache warm", "/usr/local/bin/session-end-flush",
		"bash launcher.sh read_cache.py --clear-compacted --quiet",
	} {
		users = append(users, hook(cmd))
	}

	var events []string
	before, want := map[string][]any{}, map[string][]any{}
	add := func(event string, group, kept any) {
		if _, seen := before[event]; !seen {
			events = append(events, event)
		}
		before[event] = append(before[event], group)
		if kept != nil {
			want[event] = append(want[event], kept)
		}
	}

	userGroup := pyx.JsonObj{{K: "hooks", V: users}}
	add("SessionEnd", userGroup, userGroup)
	mp := filepath.ToSlash(filepath.Join(dir, "token-optimizer", quality.RpScriptsDirRel, "measure.py"))
	mixed := append([]any{hook("python3 '" + mp + "' quality-cache --quiet")}, users...)
	add("UserPromptSubmit", pyx.JsonObj{{K: "hooks", V: mixed}}, userGroup)

	starter, ok := settingspkg.SsHHealParseContexts(rpStarterHookContextsSrc, "STARTER_HOOK_CONTEXTS")
	if !ok || len(starter) < 40 {
		t.Fatalf("starter contexts: ok=%v n=%d", ok, len(starter))
	}
	for _, x := range starter {
		group := func(matcher, cmd string) pyx.JsonObj {
			g := pyx.JsonObj{{K: "hooks", V: []any{pyx.JsonObj{{K: "type", V: x.Typ}, {K: "command", V: cmd}}}}}
			if matcher != "" {
				g = append(pyx.JsonObj{{K: "matcher", V: matcher}}, g...)
			}
			return g
		}
		moved := "Other"
		if x.Matcher == moved {
			moved = "Else"
		}
		tweaked := group(x.Matcher, strings.NewReplacer(".claude/token-optimizer", ".claude/mytool",
			"$MEASURE_PY", "$MY_PY").Replace(x.Cmd))
		add(x.Event, group(x.Matcher, x.Cmd), nil)
		add(x.Event, group(moved, x.Cmd), group(moved, x.Cmd))
		add(x.Event, tweaked, tweaked)
	}

	object := func(m map[string][]any) pyx.JsonObj {
		o := pyx.JsonObj{}
		for _, ev := range events {
			if len(m[ev]) > 0 {
				o = append(o, pyx.JsonKV{K: ev, V: m[ev]})
			}
		}
		return o
	}
	status := pyx.JsonObj{{K: "type", V: "command"}, {K: "command", V: "node my-statusline.js"}}
	settings := pyx.JsonObj{{K: "env", V: pyx.JsonObj{{K: "MINE", V: "1"}}}, {K: "statusLine", V: status}, {K: "hooks", V: object(before)}}
	path := filepath.Join(dir, "settings.json")
	original := quality.JsonDumpsIndent(settings, false)
	if err := os.WriteFile(path, []byte(original), 0o666); err != nil {
		t.Fatal(err)
	}

	c := &settingspkg.SsCtx{Plan: settingspkg.HookPlan{Root: root}, Home: dir, Snap: snap, Env: &platform.Env{
		ClaudeDir: dir,
		Now:       time.Now(),
		Lookup:    func(string) (string, bool) { return "", false },
	}}
	pgCleanupSettings(c, newPgCleanupOwner(c), false)

	v, ok := settingspkg.SsReadSettingsChecked(c)
	got, isObj := v.(pyx.JsonObj)
	if !ok || !isObj {
		t.Fatalf("settings unreadable after cleanup: %s", c.Out.String())
	}
	expected := pyx.JsonObj{{K: "env", V: pyx.JsonObj{{K: "MINE", V: "1"}}}, {K: "statusLine", V: status}, {K: "hooks", V: object(want)}}
	if g, w := pyx.JsonDumps(got, false, true), pyx.JsonDumps(expected, false, true); g != w {
		t.Errorf("settings after cleanup:\n got  %s\n want %s\n output: %s", g, w, c.Out.String())
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "_backups", "token-optimizer", "*", "settings.json"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	if b, err := os.ReadFile(backups[0]); err != nil || string(b) != original {
		t.Errorf("backup differs from the original (%v)", err)
	}
}
