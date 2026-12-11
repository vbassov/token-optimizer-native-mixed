package settings

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// ssTestCtx is a SessionStart context whose Claude dir, snapshot dir (config,
// heal ledger) and plugin root are temp dirs. It returns the context and its
// settings.json path.
func ssTestCtx(t *testing.T, root string) (*SsCtx, string) {
	t.Helper()
	_, claudeDir := testkit.SnIsolate(t, &platform.PtPluginRoot)
	snap := filepath.Join(t.TempDir(), "snap")
	c := &SsCtx{Plan: HookPlan{Root: root}, Home: claudeDir, Snap: snap, Now: time.Now(), Env: &platform.Env{
		ClaudeDir: claudeDir,
		Now:       time.Now(),
		Lookup: func(k string) (string, bool) {
			if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
				return snap, true
			}
			return "", false
		},
	}}
	return c, filepath.Join(claudeDir, "settings.json")
}

// A user's own UserPromptSubmit hook whose script name contains the verb is
// not our quality-cache hook; only a front-door `hook --root <root>
// user-prompt-submit` line is.
func TestSsQualityCacheHookPresentVerbNeedsFrontDoor(t *testing.T) {
	group := func(cmd string) []any {
		return []any{pyx.JsonObj{{K: "hooks", V: []any{pyx.JsonObj{{K: "type", V: "command"}, {K: "command", V: cmd}}}}}}
	}
	for _, tc := range []struct {
		cmd  string
		want bool
	}{
		{"bash ~/.claude/hooks/user-prompt-submit.sh", false},
		{`"C:/p/` + platform.PluginExeRel + `" hook --root "C:/p" user-prompt-submit; exit 0`, true},
		{`"C:/p/` + platform.LegacyExeRel + `" hook --root "C:/p" user-prompt-submit; exit 0`, true},
		{"tokopt.exe hook --root C:/p user-prompt-submit", true},
		{"python3 hooks/userpromptsubmit_runner.py", true},
		{"python3 measure.py quality-cache --quiet", true},
	} {
		got, err := SsQualityCacheHookPresent(group(tc.cmd))
		if err != nil || got != tc.want {
			t.Errorf("%q: got %v, %v; want %v", tc.cmd, got, err, tc.want)
		}
	}
}

// The quality_bar block must leave a custom statusLine alone when the only
// UserPromptSubmit hook is the user's own script named like our verb.
func TestSsEHQualityBarKeepsUserStatuslineBesideLookalikeHook(t *testing.T) {
	c, settings := ssTestCtx(t, filepath.Join(t.TempDir(), "plugin"))
	const body = `{
  "statusLine": {"type": "command", "command": "bash ~/.claude/my-statusline.sh"},
  "hooks": {
    "UserPromptSubmit": [{"hooks": [{"type": "command", "command": "bash ~/.claude/hooks/user-prompt-submit.sh"}]}]
  }
}
`
	testkit.SnWrite(t, settings, body)
	SsEHQualityBar(c)
	got, _ := testkit.SnRead(t, settings)
	if got != body {
		t.Fatalf("settings.json changed:\n%s", got)
	}
	if w := c.Err.String(); w != "" {
		t.Errorf("unexpected notice: %q", w)
	}
}
