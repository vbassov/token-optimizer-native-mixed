package cmdmisc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// hookEntry is one hook of hooks.json: its event, the line recognisers read
// (platform.HookCommand) and whether it is exec form.
type hookEntry struct {
	event, cmd string
	exec       bool
	raw        pyx.Dict
}

func readHooksJSON(t *testing.T) []hookEntry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(testkit.RepoDir(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := pyx.Loads(string(data))
	if err != nil {
		t.Fatal(err)
	}
	hooks, _ := pyx.DictGetOr(v.(pyx.Dict), "hooks", nil).(pyx.Dict)
	var out []hookEntry
	for _, ev := range hooks {
		for _, g := range ev.V.([]any) {
			for _, h := range pyx.DictGetOr(g.(pyx.Dict), "hooks", nil).([]any) {
				hd := h.(pyx.Dict)
				_, exec := platform.HookExecLine(hd)
				out = append(out, hookEntry{ev.K, platform.HookCommand(hd, "").(string), exec, hd})
			}
		}
	}
	return out
}

// hooks.json names its targets by verb. The passes that decide whether the
// plugin already provides a hook (so setup-smart-compact writes nothing into
// settings.json) and whether a settings.json line duplicates a shipped one
// must read a verb line exactly as they read its old script-path copy, and an
// exec-form line exactly as the shell-form line it replaced.
func TestHookTargetsReadAsTheirScripts(t *testing.T) {
	entries := readHooksJSON(t)
	wrapper := ""
	for _, e := range entries {
		if e.event == "SessionStart" {
			wrapper = e.cmd
		}
	}
	if !strings.Contains(wrapper, `"$X" hook --root "$D" session-start;`) {
		t.Fatalf("SessionStart is not the shell-form wrapper: %s", wrapper)
	}
	seen := map[string]bool{}
	for _, e := range entries {
		m := platform.HookDoorTargetRe().FindStringSubmatch(e.cmd)
		if m == nil {
			t.Fatalf("%s: no target in %s", e.event, e.cmd)
		}
		key, ok := platform.HookTargets[m[2]]
		if !ok {
			t.Errorf("%s: target %q is not a verb", e.event, m[2])
			continue
		}
		seen[m[2]] = true
		legacy := strings.Replace(e.cmd, m[1]+m[2], m[1]+key, 1)
		if got := platform.HookCmdLegacy(e.cmd); got != legacy {
			t.Errorf("legacy of %s = %s", m[2], got)
		}
		if got := platform.HookCmdVerb(legacy); got != e.cmd {
			t.Errorf("verb of %s = %s", key, got)
		}
		if a, b := settings.SsHookCommandIdentity(e.cmd), settings.SsHookCommandIdentity(legacy); a != b {
			t.Errorf("identity %q != old copy's %q", a, b)
		}
		if e.exec {
			// The command is the binary itself, the root its own argument.
			args := pyx.DictGetOr(e.raw, "args", nil).([]any)
			if pyx.DictGetOr(e.raw, "command", nil) != "${CLAUDE_PLUGIN_ROOT}/"+platform.PluginExeRel ||
				len(args) < 4 || args[0] != "hook" || args[1] != "--root" || args[2] != "${CLAUDE_PLUGIN_ROOT}" {
				t.Errorf("%s: exec form does not run the binary as `hook --root <root>`: %s", e.event, e.cmd)
			}
			rest := strings.Join(strings.Fields(e.cmd)[4:], " ")
			shell := strings.Replace(wrapper, `"$D" session-start;`, `"$D" `+rest+`;`, 1)
			if a, b := settings.SsHookCommandIdentity(e.cmd), settings.SsHookCommandIdentity(shell); a != b {
				t.Errorf("exec identity %q != shell-form identity %q", a, b)
			}
			// A script install copies it as that shell-form wrapper (exit 0).
			if got := pyx.DictGetOr(settings.SsHSetScriptEntry(e.raw), "command", nil); got != shell {
				t.Errorf("%s: script-install line %v, want %s", e.event, got, shell)
			}
		}
		switch e.event {
		case "SessionStart", "Stop", "SessionEnd":
			if !mcCompactionRunner(e.cmd, e.event) || !analytics.DbHooksIsRunner(e.cmd, e.event) {
				t.Errorf("%s runner not recognised: %s", e.event, e.cmd)
			}
		}
		// SessionStart runs the bootstrap; Stop and a synchronous PreCompact
		// would act on an exit code 2 (continue the turn, block compaction),
		// which only the shell form's `exit 0` masks.
		blocking := e.event == "SessionStart" || e.event == "Stop" ||
			e.event == "PreCompact" && pyx.DictGetOr(e.raw, "async", false) != true
		if blocking && e.exec {
			t.Errorf("%s must stay shell form: %s", e.event, e.cmd)
		}
	}
	for verb := range platform.HookTargets {
		// refetch-guard is retired: only older hook lines still name it.
		if !seen[verb] && verb != "refetch-guard" {
			t.Errorf("verb %q is not used by hooks.json", verb)
		}
	}
	if platform.HookTargetKey("hooks/stop_runner.py") != "hooks/stop_runner.py" || platform.HookTargetKey("stop") != "hooks/stop_runner.py" {
		t.Error("hookTargetKey")
	}
}
