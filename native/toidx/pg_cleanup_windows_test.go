//go:build windows

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	for _, d := range []string{filepath.Join(root, rpScriptsDirRel), snap} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}

	hook := func(cmd string) any { return jsonObj{{"type", "command"}, {"command", cmd}} }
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

	userGroup := jsonObj{{"hooks", users}}
	add("SessionEnd", userGroup, userGroup)
	mp := filepath.ToSlash(filepath.Join(dir, "token-optimizer", rpScriptsDirRel, "measure.py"))
	mixed := append([]any{hook("python3 '" + mp + "' quality-cache --quiet")}, users...)
	add("UserPromptSubmit", jsonObj{{"hooks", mixed}}, userGroup)

	starter, ok := ssHHealParseContexts(rpStarterHookContextsSrc, "STARTER_HOOK_CONTEXTS")
	if !ok || len(starter) < 40 {
		t.Fatalf("starter contexts: ok=%v n=%d", ok, len(starter))
	}
	for _, x := range starter {
		group := func(matcher, cmd string) jsonObj {
			g := jsonObj{{"hooks", []any{jsonObj{{"type", x.typ}, {"command", cmd}}}}}
			if matcher != "" {
				g = append(jsonObj{{"matcher", matcher}}, g...)
			}
			return g
		}
		moved := "Other"
		if x.matcher == moved {
			moved = "Else"
		}
		tweaked := group(x.matcher, strings.NewReplacer(".claude/token-optimizer", ".claude/mytool",
			"$MEASURE_PY", "$MY_PY").Replace(x.cmd))
		add(x.event, group(x.matcher, x.cmd), nil)
		add(x.event, group(moved, x.cmd), group(moved, x.cmd))
		add(x.event, tweaked, tweaked)
	}

	object := func(m map[string][]any) jsonObj {
		o := jsonObj{}
		for _, ev := range events {
			if len(m[ev]) > 0 {
				o = append(o, jsonKV{ev, m[ev]})
			}
		}
		return o
	}
	status := jsonObj{{"type", "command"}, {"command", "node my-statusline.js"}}
	settings := jsonObj{{"env", jsonObj{{"MINE", "1"}}}, {"statusLine", status}, {"hooks", object(before)}}
	path := filepath.Join(dir, "settings.json")
	original := jsonDumpsIndent(settings, false)
	if err := os.WriteFile(path, []byte(original), 0o666); err != nil {
		t.Fatal(err)
	}

	c := &ssCtx{plan: hookPlan{root: root}, home: dir, snap: snap, env: &ptQEnv{
		claudeDir: dir,
		now:       time.Now(),
		lookup:    func(string) (string, bool) { return "", false },
	}}
	pgCleanupSettings(c, newPgCleanupOwner(c), false)

	v, ok := ssReadSettingsChecked(c)
	got, isObj := v.(jsonObj)
	if !ok || !isObj {
		t.Fatalf("settings unreadable after cleanup: %s", c.out.String())
	}
	expected := jsonObj{{"env", jsonObj{{"MINE", "1"}}}, {"statusLine", status}, {"hooks", object(want)}}
	if g, w := jsonDumps(got, false, true), jsonDumps(expected, false, true); g != w {
		t.Errorf("settings after cleanup:\n got  %s\n want %s\n output: %s", g, w, c.out.String())
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "_backups", "token-optimizer", "*", "settings.json"))
	if len(backups) != 1 {
		t.Fatalf("backups = %v", backups)
	}
	if b, err := os.ReadFile(backups[0]); err != nil || string(b) != original {
		t.Errorf("backup differs from the original (%v)", err)
	}
}
