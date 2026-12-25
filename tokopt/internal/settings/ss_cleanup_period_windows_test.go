package settings

// cleanupPeriodDays is written to the user's settings.json once: a user who
// removes or changes it afterwards keeps it that way.

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func TestCleanupPeriodIsSetOnce(t *testing.T) {
	const mine = `{"model": "opus", "permissions": {"allow": ["Bash(ls)"]}}`
	for name, tc := range map[string]struct {
		settings string // before the first session of this version
		config   string // config.json ("": none)
		want     string // what the first session leaves in settings.json
	}{
		"new install":               {settings: mine, want: `99999`},
		"set by an older version":   {settings: `{"model": "opus", "cleanupPeriodDays": 99999}`, want: `99999`},
		"the user's own number":     {settings: `{"model": "opus", "cleanupPeriodDays": 14}`, want: `14`},
		"config.json is unreadable": {settings: mine, config: `{"daemon_disabled": tr`},
	} {
		t.Run(name, func(t *testing.T) {
			c, settings, snap := snSettingsCtx(t)
			c.Env.Lookup = func(k string) (string, bool) {
				if k == "TOKEN_OPTIMIZER_SNAPSHOT_DIR" {
					return snap, true
				}
				return "", false
			}
			if tc.config != "" {
				testkit.WriteFile(t, quality.ConfigPath(c.Env), tc.config)
			}
			testkit.WriteFile(t, settings, tc.settings)
			ssEHCleanupPeriod(c)
			got := testkit.MustRead(t, settings)
			if tc.want == "" && got != tc.settings {
				t.Fatalf("settings.json changed: %s", got)
			}
			if tc.want != "" && !strings.Contains(got, `"cleanupPeriodDays": `+tc.want) {
				t.Fatalf("after the first session: %s", got)
			}
			testkit.WriteFile(t, settings, mine) // the user removes it
			for range 2 {
				ssEHCleanupPeriod(c)
			}
			if got := testkit.MustRead(t, settings); got != mine {
				t.Errorf("after the user removed it: %s", got)
			}
		})
	}
}
