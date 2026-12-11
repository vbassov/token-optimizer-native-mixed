//go:build windows

package main

// dk_kw_consent_windows.go: the keep-warm consent commands of measure.py
// (cli.py branches over cache_policy.keepwarm_enable / keepwarm_disable /
// keepwarm_consent_status / keepwarm_mark_asked):
//
//	keepwarm-enable          the release safety pause message, exit 1
//	keepwarm-disable         v5_keepwarm = false, exit 0
//	keepwarm-consent-status  {"billing_mode", "consent", "should_ask": false}
//	keepwarm-consent-asked   unasked -> asked; the state unless --quiet
//
// args are the words after the command. Exit 75 before anything is printed
// or written for the value shapes named at the pyx.PtQFail calls.

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func runKeepwarmConsent(cmd string, args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = avNoPort(mcPanicWhy(r)) // every hand-off panic, and anything unexpected
		}
	}()
	var out string
	switch cmd {
	case "keepwarm-enable":
		out, code = "[Token Optimizer] Keep-warm: paused while we prove it is safe and saves you money\n", 1
	case "keepwarm-disable", "keepwarm-consent-status", "keepwarm-consent-asked":
		e, ok := newColEnvLive(time.Now())
		if !ok {
			return avNoPort(mcEnvWhy())
		}
		c := &dkModCtx{e: e, snap: e.SnapDir}
		switch cmd {
		case "keepwarm-disable":
			(&ssCtx{env: e.Env}).writeConfigFlag("v5_keepwarm", false)
			out = "[Token Optimizer] Keep-warm disabled. No pings will fire and you won't be asked again. " +
				"Re-run keepwarm-enable any time to opt back in.\n"
		case "keepwarm-consent-status":
			mode := c.kwBillingMode()
			out = pyx.JsonDumps(pyx.JsonObj{{K: "billing_mode", V: mode}, {K: "consent", V: c.kwConsent()}, {K: "should_ask", V: false}}, true, false) + "\n"
		default:
			state := c.kwConsent()
			if state == "unasked" {
				(&ssCtx{env: e.Env}).writeConfigFlag("keepwarm_consent", "asked")
				state = "asked"
			}
			if !containsStr(args, "--quiet") {
				out = "[Token Optimizer] keep-warm consent state: " + state + "\n"
			}
		}
	default:
		return avNoPort("an unknown keep-warm consent command")
	}
	_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	return code
}
