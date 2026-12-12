package cmdmisc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// The hooks name the binary, need no interpreter, and are recognised again by
// status and uninstall.
func TestHwCompactCommandsWithoutPython(t *testing.T) {
	root := t.TempDir()
	commands := analytics.McOurCompactCommands(root)
	if len(commands) != len(mcCompactEvents) {
		t.Fatalf("got %d commands", len(commands))
	}
	for _, cmd := range commands {
		if strings.Contains(cmd, "python") || strings.Contains(cmd, "measure.py") {
			t.Errorf("command names Python: %q", cmd)
		}
		if !analytics.McIsOurCompact(root, cmd) || !analytics.McIsOurCompact(root, cmd+" --new-session-only") {
			t.Errorf("command not recognised: %q", cmd)
		}
	}
	if analytics.McIsOurCompact(root, "echo compact-restore") {
		t.Error("a user's command is claimed")
	}
}

// A line written by 6.0.x (the binary in platform.LegacyBinDirRel, under its current or
// former name) is still ours to remove, whether or not that binary is still on
// disk; the same line pointing into another folder is not.
func TestHwCompactRecognisesFormerLayoutAndName(t *testing.T) {
	root := t.TempDir()
	for _, exe := range []string{platform.PluginExe(root), platform.LegacyPluginExe(root)} {
		if err := os.MkdirAll(filepath.Dir(exe), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe, nil, 0o666); err != nil {
			t.Fatal(err)
		}
	}
	realRoot, ok := platform.ResolveExisting(root)
	if !ok {
		t.Fatal("temp root does not resolve")
	}
	current := analytics.McOurCompactCommands(root)
	if !strings.Contains(current[0], "/"+platform.PluginExeRel) {
		t.Fatalf("current line does not run %s: %q", platform.PluginExeRel, current[0])
	}
	check := func(when string) {
		t.Helper()
		for i, cmd := range analytics.McCompactCommandsFor(filepath.Join(realRoot, filepath.FromSlash(platform.LegacyExeRel))) {
			if cmd == current[i] {
				t.Fatalf("the two layouts write the same line: %q", cmd)
			}
			for _, old := range []string{cmd, strings.ReplaceAll(cmd, "/tokopt.exe", "/"+platform.LegacyBinName+".exe")} {
				if !analytics.McIsOurCompact(root, old) || !analytics.McIsOurCompact(root, old+" --new-session-only") {
					t.Errorf("%s: former line not recognised: %q", when, old)
				}
				other := strings.ReplaceAll(old, "/"+platform.LegacyBinDirRel+"/", "/other/"+platform.LegacyBinDirRel+"/")
				if analytics.McIsOurCompact(root, other) {
					t.Errorf("%s: another folder's line is claimed: %q", when, other)
				}
			}
		}
	}
	check("former binary present")
	if err := os.Remove(platform.LegacyPluginExe(root)); err != nil {
		t.Fatal(err)
	}
	check("former binary gone")
}

// A SessionEnd line left by a script install is removed, never rewritten; the
// user's own line stays.
func TestHwFossilIsRemovedNotRewritten(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "plugin")
	snap := filepath.Join(dir, "snap")
	for _, d := range []string{filepath.Join(root, quality.RpScriptsDirRel), snap} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
	}
	mp := filepath.ToSlash(filepath.Join(dir, "token-optimizer", quality.RpScriptsDirRel, "measure.py"))
	data, err := json.Marshal(map[string]any{"hooks": map[string]any{"SessionEnd": []any{
		map[string]any{"hooks": []any{
			map[string]any{"type": "command", "command": "python3 " + mp + " collect --quiet"},
			map[string]any{"type": "command", "command": "echo mine"},
		}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), data, 0o666); err != nil {
		t.Fatal(err)
	}
	c := &settingspkg.SsCtx{Plan: settingspkg.HookPlan{Root: root}, Home: dir, Snap: snap, Env: &platform.Env{
		ClaudeDir: dir,
		Now:       time.Now(),
		Lookup:    func(string) (string, bool) { return "", false },
	}}

	v, _ := settingspkg.SsReadSettingsChecked(c)
	settings, _ := v.(pyx.Dict)
	res := &settingspkg.SsHHealFossilResult{}
	out, changed := settingspkg.SsHHealApplyFossil(c, settings, res)
	got := pyx.Dumps(out, true, false)
	if !changed || res.Removed != 1 {
		t.Fatalf("changed=%v removed=%d", changed, res.Removed)
	}
	if strings.Contains(got, "measure.py") || !strings.Contains(got, "echo mine") {
		t.Errorf("settings = %s", got)
	}
}

// Every command hooks.json ships must be provably ours without the Python
// module, or the healer would leave copies of it in settings.json. An
// exec-form line counts both as the line it spells and as the wrapper
// setup_all_hooks copies (settings.SsHSetScriptEntry).
func TestHwShippedContextsCoverHooksJSON(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(testkit.RepoDir(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyx.Loads(string(data))
	if err != nil {
		t.Fatal(err)
	}
	parsed, ok := settingspkg.SsHHealParseContexts(settingspkg.RpShippedHookContextsSrc, "SHIPPED_HOOK_CONTEXTS")
	if !ok {
		t.Fatal("embedded templates do not parse")
	}
	have := map[settingspkg.SsHHealCtx]bool{}
	for _, x := range settingspkg.SsHHealRenamed(parsed) {
		have[x] = true
	}
	for _, ev := range pyx.DictGetOr(v.(pyx.Dict), "hooks", nil).(pyx.Dict) {
		for _, g := range ev.V.([]any) {
			matcher, _ := pyx.DictGetOr(g.(pyx.Dict), "matcher", "").(string)
			for _, h := range pyx.DictGetOr(g.(pyx.Dict), "hooks", nil).([]any) {
				typ, _ := pyx.DictGetOr(h.(pyx.Dict), "type", "").(string)
				cmd := platform.HookCommand(h.(pyx.Dict), "").(string)
				script := pyx.DictGetOr(settingspkg.SsHSetScriptEntry(h.(pyx.Dict)), "command", "").(string)
				for _, c := range []string{cmd, script} {
					if !have[settingspkg.SsHHealCtx{Event: ev.K, Matcher: matcher, Typ: typ, Cmd: c}] {
						t.Errorf("%s %q not shipped: %s", ev.K, matcher, c)
					}
				}
			}
		}
	}
}
