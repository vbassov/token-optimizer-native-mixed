package cmdmisc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// hooks.json names its targets by verb. The passes that decide whether the
// plugin already provides a hook (so setup-smart-compact writes nothing into
// settings.json) and whether a settings.json line duplicates a shipped one
// must read a verb line exactly as they read its old script-path copy.
func TestHookTargetsReadAsTheirScripts(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(testkit.RepoDir(t), "hooks", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for event, groups := range doc.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				m := platform.HookDoorTargetRe().FindStringSubmatch(h.Command)
				if m == nil {
					t.Fatalf("%s: no target in %s", event, h.Command)
				}
				key, ok := platform.HookTargets[m[2]]
				if !ok {
					t.Errorf("%s: target %q is not a verb", event, m[2])
					continue
				}
				seen[m[2]] = true
				legacy := strings.Replace(h.Command, `"$D" `+m[2], `"$D" `+key, 1)
				if got := platform.HookCmdLegacy(h.Command); got != legacy {
					t.Errorf("legacy of %s = %s", m[2], got)
				}
				if got := platform.HookCmdVerb(legacy); got != h.Command {
					t.Errorf("verb of %s = %s", key, got)
				}
				if a, b := settings.SsHookCommandIdentity(h.Command), settings.SsHookCommandIdentity(legacy); a != b {
					t.Errorf("identity %q != old copy's %q", a, b)
				}
				switch event {
				case "SessionStart", "Stop", "SessionEnd":
					if !mcCompactionRunner(h.Command, event) || !analytics.DbHooksIsRunner(h.Command, event) {
						t.Errorf("%s runner not recognised: %s", event, h.Command)
					}
				}
			}
		}
	}
	for verb := range platform.HookTargets {
		if !seen[verb] {
			t.Errorf("verb %q is not used by hooks.json", verb)
		}
	}
	if platform.HookTargetKey("hooks/stop_runner.py") != "hooks/stop_runner.py" || platform.HookTargetKey("stop") != "hooks/stop_runner.py" {
		t.Error("hookTargetKey")
	}
}
