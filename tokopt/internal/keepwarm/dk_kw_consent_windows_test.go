package keepwarm

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// keepwarm-disable ends every automatic paid request, and never says so when
// the setting could not be saved.
func TestKeepwarmDisable(t *testing.T) {
	k := newSnKw(t, nil)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", k.snap)
	run := func() (code int, out string) {
		out, _ = testkit.Capture(t, func() { code = RunKeepwarmConsent("keepwarm-disable", nil) })
		return code, out
	}

	k.config(t, "{broken")
	if code, out := run(); code != 1 || strings.Contains(out, "No pings will fire") {
		t.Errorf("not saved: exit %d, %q", code, out)
	}
	k.config(t, `{"keepwarm_auto": true}`)
	if !k.dk.KwEnabled() {
		t.Fatal("the control is not on")
	}
	if code, out := run(); code != 0 || !strings.Contains(out, "No pings will fire") {
		t.Fatalf("exit %d, %q", code, out)
	}
	if k.dk.KwEnabled() || k.dk.KwHeadlessDisabled() == "" {
		t.Errorf("still on after keepwarm-disable: %s", testkit.MustRead(t, filepath.Join(k.snap, "config", "config.json")))
	}
}
