//go:build windows

package keepwarm

// dk_kw_consent_windows.go: the keep-warm consent commands of measure.py
// (cli.py branches over cache_policy.keepwarm_enable / keepwarm_disable /
// keepwarm_consent_status / keepwarm_mark_asked):
//
//	keepwarm-enable          the release safety pause message, exit 1
//	keepwarm-disable         v5_keepwarm and keepwarm_auto = false, exit 0; 1 when not saved
//	keepwarm-consent-status  {"billing_mode", "consent", "should_ask": false}
//	keepwarm-consent-asked   unasked -> asked; the state unless --quiet
//
// args are the words after the command. Exit 75 before anything is printed
// or written for the value shapes named at the pyx.Fail calls.

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunKeepwarmConsent(cmd string, args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = AvNoPort(McPanicWhy(r)) // every hand-off panic, and anything unexpected
		}
	}()
	var out string
	switch cmd {
	case "keepwarm-enable":
		out, code = "[Token Optimizer] Keep-warm: paused while we prove it is safe and saves you money\n", 1
	case "keepwarm-disable", "keepwarm-consent-status", "keepwarm-consent-asked":
		e, ok := NewColEnvLive(time.Now())
		if !ok {
			return AvNoPort(McEnvWhy())
		}
		c := &DkModCtx{E: e, Snap: e.SnapDir}
		switch cmd {
		case "keepwarm-disable":
			// v5_keepwarm stops the headless warm-ups, keepwarm_auto the ones in the session.
			sc := &settings.SsCtx{Env: e.Env}
			declined := sc.WriteConfigFlag("v5_keepwarm", false)
			if !sc.WriteConfigFlag("keepwarm_auto", false) || !declined {
				out, code = "[Error] Keep-warm was not turned off: "+settings.ConfigNotWritten+"\n", 1
				break
			}
			out = "[Token Optimizer] Keep-warm disabled. No pings will fire and you won't be asked again.\n"
		case "keepwarm-consent-status":
			mode := c.KwBillingMode()
			out = pyx.Dumps(pyx.Dict{{K: "billing_mode", V: mode}, {K: "consent", V: c.KwConsent()}, {K: "should_ask", V: false}}, true, false) + "\n"
		default:
			state := c.KwConsent()
			if state == "unasked" {
				(&settings.SsCtx{Env: e.Env}).WriteConfigFlag("keepwarm_consent", "asked")
				state = "asked"
			}
			if !settings.ContainsStr(args, "--quiet") {
				out = "[Token Optimizer] keep-warm consent state: " + state + "\n"
			}
		}
	default:
		return AvNoPort("an unknown keep-warm consent command")
	}
	_, _ = io.WriteString(platform.TextStdout(os.Stdout), out)
	return code
}
