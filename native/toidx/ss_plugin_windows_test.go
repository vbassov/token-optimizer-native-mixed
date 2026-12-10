//go:build windows

package main

import (
	"path/filepath"
	"testing"
	"time"
)

// A user's own UserPromptSubmit hook whose script name contains the verb is
// not our quality-cache hook; only a front-door `hook --root <root>
// user-prompt-submit` line is.
func TestSsQualityCacheHookPresentVerbNeedsFrontDoor(t *testing.T) {
	group := func(cmd string) []any {
		return []any{jsonObj{{"hooks", []any{jsonObj{{"type", "command"}, {"command", cmd}}}}}}
	}
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{"bash ~/.claude/hooks/user-prompt-submit.sh", false},
		{`"C:/p/native/bin/tokopt.exe" hook --root "C:/p" user-prompt-submit; exit 0`, true},
		{"tokopt.exe hook --root C:/p user-prompt-submit", true},
		{"python3 hooks/userpromptsubmit_runner.py", true},
		{"python3 measure.py quality-cache --quiet", true},
	} {
		got, err := ssQualityCacheHookPresent(group(tc.cmd))
		if err != nil || got != tc.want {
			t.Errorf("%q: got %v, %v; want %v", tc.cmd, got, err, tc.want)
		}
	}
}

// The quality_bar block must leave a custom statusLine alone when the only
// UserPromptSubmit hook is the user's own script named like our verb.
func TestSsEHQualityBarKeepsUserStatuslineBesideLookalikeHook(t *testing.T) {
	_, claudeDir := snIsolate(t)
	snap := filepath.Join(t.TempDir(), "snap")
	root := filepath.Join(t.TempDir(), "plugin")
	c := &ssCtx{plan: hookPlan{root: root}, home: claudeDir, snap: snap, now: time.Now(), env: &ptQEnv{
		claudeDir: claudeDir,
		now:       time.Now(),
		lookup: func(k string) (string, bool) {
			if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
				return snap, true
			}
			return "", false
		},
	}}
	settings := filepath.Join(claudeDir, "settings.json")
	const body = `{
  "statusLine": {"type": "command", "command": "bash ~/.claude/my-statusline.sh"},
  "hooks": {
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": "bash ~/.claude/hooks/user-prompt-submit.sh"}]}]
  }
}
`
	snWrite(t, settings, body)
	ssEHQualityBar(c)
	got, _ := snRead(t, settings)
	if got != body {
		t.Fatalf("settings.json changed:\n%s", got)
	}
	if w := c.err.String(); w != "" {
		t.Errorf("unexpected notice: %q", w)
	}
}
