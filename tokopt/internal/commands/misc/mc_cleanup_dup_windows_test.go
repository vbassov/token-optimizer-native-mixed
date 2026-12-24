package cmdmisc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// plugin-cleanup archives only a copy that repeats the plugin's skill; a
// customised one stays, with the reason.
func TestMcPluginCleanupKeepsCustomisedCopy(t *testing.T) {
	_, claude := testkit.Isolate(t, &platform.PluginRoot)
	plugin := filepath.Join(claude, "plugins", "cache", "m", "p", "1.0.0")
	skills := filepath.Join(claude, "skills")
	for name, body := range map[string]string{"same": "body\r\n", "custom": "mine\n"} {
		testkit.WriteFile(t, filepath.Join(plugin, "skills", name, "SKILL.md"), "body\n")
		testkit.WriteFile(t, filepath.Join(skills, name, "SKILL.md"), body)
	}
	testkit.WriteFile(t, filepath.Join(claude, "plugins", "installed_plugins.json"),
		`{"plugins": {"p@m": [{"installPath": "`+filepath.ToSlash(plugin)+`"}]}}`)
	c := &settings.SsCtx{Home: claude, Snap: filepath.Join(claude, "snap"), Now: time.Now(),
		Env: &platform.Env{ClaudeDir: claude, Now: time.Now(), Lookup: func(string) (string, bool) { return "", false }}}

	var out []string
	mcPluginCleanup(c, func(s string) { out = append(out, s) }, false)
	said := strings.Join(out, "\n")

	if _, err := os.Stat(filepath.Join(skills, "custom", "SKILL.md")); err != nil {
		t.Errorf("the customised copy was moved: %s", said)
	}
	if _, err := os.Stat(filepath.Join(skills, "same")); !os.IsNotExist(err) {
		t.Errorf("the identical copy was not archived: %s", said)
	}
	if !strings.Contains(said, "[skip] custom: SKILL.md differs from the plugin's copy, keeping it") {
		t.Errorf("no reason given: %s", said)
	}
}
