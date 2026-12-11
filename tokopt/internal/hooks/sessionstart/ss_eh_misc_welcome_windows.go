//go:build windows

package sessionstart

// ss_eh_misc_welcome_windows.go: lifecycle._show_v5_welcome() as the
// ensure-health v5_welcome block prints it (redirect_stdout to stderr, so it
// only reaches the diagnostics log), with _get_v5_feature_status() over
// measure.V5_FEATURES (keep-warm is skipped on Windows).

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsV5WelcomeText is the text _show_v5_welcome prints.
func SsV5WelcomeText(c *settings.SsCtx) string {
	rule := "  " + strings.Repeat("=", 68)
	lines := []string{"", rule, "  Token Optimizer v5: Active Compression", rule, "",
		"  Hi! Token Optimizer just got smarter. It can now actively reduce",
		"  the tokens your sessions use -- not just measure them.", "",
		"  Here's what's new. You can turn any of these on or off anytime",
		"  from the dashboard (token-dashboard) or with the command:",
		"    measure.py v5 enable <feature>",
		"    measure.py v5 disable <feature>", ""}
	for _, f := range analytics.SsV5Features {
		_, envSet := quality.ResolveFeatureEnv(c.Env, f.EnvVar)
		mark := "[OFF]"
		if analytics.DmV5Enabled(c, f) {
			mark = "[ON]"
		}
		rec := ""
		if f.Recommended && !envSet {
			rec = " (recommended)"
		}
		lines = append(lines, "  "+mark+" "+f.Label+rec, "       What it does: "+f.What, "       Risk: "+f.Risk, "")
	}
	lines = append(lines, "  "+strings.Repeat("-", 68),
		"  DEFAULTS (what's on right now):",
		"    - Quality Nudges      ON  (harmless, just warnings)",
		"    - Loop Detection      ON  (harmless, just warnings)",
		"    - Delta Mode          ON  (smart re-reads, big savings)",
		"    - Bash Compression    ON  (lossy, disable: TOKEN_OPTIMIZER_BASH_COMPRESS=0)",
		"    - Structure Map        ON  (soft-block and measured; stop measuring: TOKEN_OPTIMIZER_STRUCTURE_MAP=0)",
		"",
		"  Want to change these? Three ways:",
		"    1. Dashboard:  token-dashboard  (visit the Manage tab)",
		"    2. CLI:        measure.py v5 enable|disable <feature>",
		"    3. Env var:    TOKEN_OPTIMIZER_<NAME>=0 in your shell",
		"",
		"  Full docs: measure.py v5 info <feature>",
		"  The data Token Optimizer collects stays on your machine.",
		"",
		"DATA NOTICE",
		"Token Optimizer stores the following data locally on your machine:",
		"  - Session metrics and trends (trends.db)",
		"  - Checkpoint snapshots with truncated conversation context",
		"  - Quality score cache",
		"  - Tool output archives (auto-deleted after 24h)",
		"  - Per-session file read cache (kept until read-cache-clear removes it)",
		"",
		"No telemetry. Network use: installs and updates download the plugin and its tokopt binary from GitHub;",
		"an open dashboard asks GitHub for the repository's star count; the fleet dashboard loads Google Fonts.",
		"Run 'measure.py consent --show' to check consent status.",
		"Run 'measure.py purge --confirm' to delete all Token Optimizer data.",
		"")
	return keepwarm.McCmdText(c.Plan.Root, strings.Join(lines, "\n")+"\n")
}
