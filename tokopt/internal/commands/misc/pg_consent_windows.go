//go:build windows

package cmdmisc

// pg_consent_windows.go: `tokopt consent [--show|--reset|--grant]`, the port of
// measure.py consent (_measure/cli.py): the enterprise data-notice flags in
// config.json, through the shared config-flag helpers (ss_config.go).

import (
	"io"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunConsent(args []string) int {
	sub := "--show"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "--show", "--reset", "--grant":
	default:
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), "Usage: consent [--show|--reset|--grant]\n")
		return 1
	}
	return mcWithContext(func(c *settings.SsCtx, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		switch sub {
		case "--show":
			shown := pyx.PtQTruthy(c.ReadConfigFlag("enterprise_consent_shown", false))
			v5 := pyx.PtQTruthy(c.ReadConfigFlag("v5_welcome_shown", false))
			word := "not yet granted"
			if shown {
				word = "granted"
			}
			line("Enterprise consent: " + word)
			word = "no"
			if v5 {
				word = "yes"
			}
			line("V5 welcome shown: " + word)
			// The hook backfills consent only while the flag is absent; an
			// explicit false (a reset) holds until --grant.
			if c.ReadConfigFlag("enterprise_consent_shown", nil) == nil && v5 {
				line("Note: v5 welcome was shown; consent will be backfilled on next hook invocation")
			}
		case "--reset":
			// Clearing v5_welcome_shown re-shows the notice; showing it is not
			// consent (the hook gate and `v5 welcome` keep an explicit false).
			if !c.WriteConfigFlag("enterprise_consent_shown", false) || !c.WriteConfigFlag("v5_welcome_shown", false) {
				return consentWriteFailed("Consent was not reset")
			}
			line("Consent reset. Data notice will appear on next session start. Hooks stay off until you run '" +
				keepwarm.McCmdText(c.Plan.Root, "measure.py consent --grant") + "'.")
		case "--grant":
			if !c.WriteConfigFlag("enterprise_consent_shown", true) {
				return consentWriteFailed("Consent was not granted")
			}
			line("Consent granted.")
		}
		return 0
	})
}

func consentWriteFailed(what string) int {
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), what+": config.json is busy or not writable. Run it again.\n")
	return 1
}
