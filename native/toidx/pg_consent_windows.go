//go:build windows

package main

// pg_consent_windows.go: `toidx consent [--show|--reset|--grant]`, the port of
// measure.py consent (_measure/cli.py): the enterprise data-notice flags in
// config.json, through the shared config-flag helpers (ss_config.go).

import (
	"io"
	"os"
	"strings"
)

func runConsent(args []string) int {
	sub := "--show"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "--show", "--reset", "--grant":
	default:
		_, _ = io.WriteString(ptTextStdout(os.Stderr), "Usage: consent [--show|--reset|--grant]\n")
		return 1
	}
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		switch sub {
		case "--show":
			shown := ptQTruthy(c.readConfigFlag("enterprise_consent_shown", false))
			v5 := ptQTruthy(c.readConfigFlag("v5_welcome_shown", false))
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
			if !shown && v5 {
				line("Note: v5 welcome was shown; consent will be backfilled on next hook invocation")
			}
		case "--reset":
			// v5_welcome_shown is cleared too: the hook backfill reads it as
			// implied consent, and clearing it re-shows the data notice.
			c.writeConfigFlag("enterprise_consent_shown", false)
			c.writeConfigFlag("v5_welcome_shown", false)
			line("Consent reset. Data notice will appear on next session start.")
		case "--grant":
			c.writeConfigFlag("enterprise_consent_shown", true)
			line("Consent granted.")
		}
		return 0
	})
}
