//go:build windows

package keepwarm

// dk_kw_windows.go: `tokopt keepwarm-decide`, the port of `measure.py
// keepwarm-decide` (poc_commands -> keepwarm_auto.main). args are the words
// after the command. Subcommands: set on|off, reset-headless-proof, status
// [--json], headless (keepwarm_safety.desktop_headless_main:
// dk_kw_headless_windows.go) and the decide itself (argparse flags; policy in
// dk_kw_policy_windows.go). A Python exception that reaches poc_commands is
// printed as "Token Optimizer: keepwarm-decide failed (<class>)." with exit 1.
//
// `watch SID FD` is the Windows form of the terminal watcher (kwWatch).
//
// Exit 75 (DmExitHandoff) before anything is printed or written: a `watch`
// fd above 2, argparse input this port does not parse exactly (abbreviations, unknown options, -h, missing or malformed
// values: argparse exits 2), invalid UTF-8 on the headless stdin, and the
// value shapes named at the pyx.PtQFail calls.

import (
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

// dkKwValues is the argparse namespace of keepwarm_auto._parse_args.
type dkKwValues struct {
	session    string
	ctx        int64
	idle       float64
	model      string
	lifetime   int64
	five, week any // float64 or nil
	asJSON     bool
}

var dkKwNegNumRe = pyx.LazyRe(`^-\d+$|^-\d*\.\d+$`)

// dkKwParseArgs is _parse_args(args) for the inputs argparse accepts the
// same way: exact long option names, `--opt value` / `--opt=value`, a value
// that does not look like an option. Anything else hands off.
func dkKwParseArgs(args []string) dkKwValues {
	var v dkKwValues
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || a == "--" {
			pyx.PtQFail("argparse: a positional, short or -- argument")
		}
		name, val, hasVal := strings.Cut(a, "=")
		switch name {
		case "--json":
			if hasVal {
				pyx.PtQFail("argparse: --json with a value")
			}
			v.asJSON = true
			continue
		case "--session", "--context-tokens", "--idle-seconds", "--model", "--lifetime", "--five-hour-pct", "--week-pct":
		default:
			pyx.PtQFail("argparse: an option this port does not match exactly")
		}
		if !hasVal {
			if i+1 >= len(args) {
				pyx.PtQFail("argparse: an option without its value")
			}
			i++
			val = args[i]
			if strings.HasPrefix(val, "-") && !dkKwNegNumRe().MatchString(val) {
				pyx.PtQFail("argparse: a value that looks like an option")
			}
		}
		seen[name] = true
		switch name {
		case "--session":
			v.session = val
		case "--model":
			v.model = val
		case "--context-tokens", "--lifetime":
			n, valid, sure := pyx.IntStr(val)
			if !valid || !sure {
				pyx.PtQFail("argparse: an int value this port does not convert")
			}
			if name == "--lifetime" {
				v.lifetime = n
			} else {
				v.ctx = n
			}
		default:
			f, valid, sure := pyx.ParseFloatStr(val)
			if !valid || !sure {
				pyx.PtQFail("argparse: a float value this port does not convert")
			}
			switch name {
			case "--idle-seconds":
				v.idle = f
			case "--five-hour-pct":
				v.five = f
			default:
				v.week = f
			}
		}
	}
	for _, req := range []string{"--session", "--context-tokens", "--idle-seconds", "--model", "--lifetime"} {
		if !seen[req] {
			pyx.PtQFail("argparse: a required option is missing")
		}
	}
	return v
}

func RunKeepwarmDecide(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = AvNoPort(McPanicWhy(r)) // every hand-off panic, and anything unexpected
		}
	}()
	e, ok := NewColEnvLive(time.Now())
	if !ok {
		return AvNoPort(McEnvWhy())
	}
	c := &DkModCtx{E: e, Snap: e.SnapDir}
	var out string
	if class := DkModTry(func() { out, code = c.kwMain(args) }); class != "" {
		// poc_commands.run: `except Exception` prints the class and exits 1.
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), "Token Optimizer: keepwarm-decide failed ("+class+").\n")
		return 1
	}
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), out)
	return code
}

// kwMain is keepwarm_auto.main(facade, args): the text to print and the code.
func (c *DkModCtx) kwMain(args []string) (string, int) {
	switch {
	case len(args) == 2 && args[0] == "set" && (args[1] == "on" || args[1] == "off"):
		on := args[1] == "on"
		c.kwSetFlag(on)
		if on {
			return "In-session automatic keep-warm is on.\n", 0
		}
		return "Automatic keep-warm is off in session and headless.\n", 0
	case len(args) == 1 && args[0] == "reset-headless-proof":
		if reason := c.kwResetHeadlessProof(); reason != "" {
			return "Headless keep-warm proof reset failed (" + reason + ").\n", 1
		}
		return "Headless keep-warm proof stop cleared.\n", 0
	case (len(args) == 1 || len(args) == 2 && args[1] == "--json") && args[0] == "status":
		h := c.kwHealth()
		if len(args) == 2 {
			return pyx.JsonDumps(h, true, false) + "\n", 0
		}
		return dkKwStatusText(h), 0
	case len(args) == 3 && args[0] == "watch":
		return "", c.kwWatch(args[1], args[2])
	case len(args) > 0 && args[0] == "headless":
		return c.kwHeadlessMain(args[1:]), 0
	}
	v := dkKwParseArgs(args)
	res := c.KwDecide(DkKwIn{Sid: v.session, Ctx: v.ctx, Idle: v.idle, Model: v.model, Lifetime: v.lifetime,
		Five: v.five, Week: v.week, Now: platform.PtNow()})
	if v.asJSON {
		return pyx.JsonDumps(res, true, false) + "\n", 0
	}
	return pyx.PtQGet(res, "action", "").(string) + ": " + pyx.PtQGet(res, "reason", "").(string) + "\n", 0
}

// kwWatch is keepwarm_safety.watch_terminal(facade, sid, int(fdArg)) on
// Windows, where it never sleeps: owner_alive() is always False there (no
// ps), so _watch_delay returns None on its first call and the watcher
// returns 0. The fd is checked by os.fstat and closed in `finally`; Python
// holds 0-2 open, and any other fd it may hold is not known here.
func (c *DkModCtx) kwWatch(sid, fdArg string) int {
	n, valid, sure := pyx.IntStr(fdArg)
	if !sure && !pyx.PtQASCII(pyx.StripSpace(fdArg)) {
		pyx.PtQFail("a watch fd with non-ASCII characters (int() reads Unicode digits)")
	}
	if !valid {
		DkModRaise("ValueError")
	}
	fdErr := "" // what os.fstat(fd) / os.close(fd) raise; "" for an open fd
	switch {
	case !sure || n > math.MaxInt32 || n < math.MinInt32:
		fdErr = "OverflowError" // beyond a C int
	case n < 0:
		fdErr = "OSError" // EBADF
	case n <= 2:
		h, err := windows.GetStdHandle([]uint32{windows.STD_INPUT_HANDLE, windows.STD_OUTPUT_HANDLE,
			windows.STD_ERROR_HANDLE}[n])
		if err != nil || h == 0 || h == windows.InvalidHandle {
			pyx.PtQFail("a watch fd whose standard handle is missing (the C runtime's fd state is not known)")
		}
	default:
		pyx.PtQFail("a watch fd above 2 (whether Python holds it open is not known)")
	}
	if !dkKwValidArg(sid) {
		if fdErr != "" {
			DkModRaise(fdErr) // raised by os.close in `finally`
		}
		return 1
	}
	if fdErr != "" {
		DkModRaise(fdErr) // os.fstat(fd)
	}
	var record pyx.JsonObj
	for _, arm := range (&McKwt{Dk: c, Snap: c.Snap}).latestTerminalArms() {
		if arm.sid == sid {
			record = arm.rec
		}
	}
	disabled := c.KwHeadlessDisabled()
	if (disabled != "" && disabled != "headless-busy") || record == nil {
		return 0
	}
	sidV, has := pyx.JsonObjGet(record, "session_id")
	if !has {
		DkModRaise("KeyError")
	}
	ts, has := pyx.JsonObjGet(record, "ts")
	if !has {
		DkModRaise("KeyError")
	}
	s, _ := sidV.(string) // a valid record's session_id is a str
	c.kwEndedSince(s, ts) // session_ended(): its value does not matter here
	return 0              // owner_alive() is False: None, and os.name != 'posix'
}

// dkKwStatusText is the `status` text of keepwarm_auto.main.
func dkKwStatusText(h pyx.JsonObj) string {
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		return pyx.PtQStr(v)
	}
	var b strings.Builder
	hs, has := pyx.JsonObjGet(h, "headless_state")
	if !has {
		hs = "unknown"
	}
	b.WriteString("Automatic keep-warm is " + str(pyx.PtQGet(h, "state", nil)) + " in session and " + str(hs) + " headless.\n")
	if DkModStrIs(pyx.PtQGet(h, "headless_reason", nil), "headless-proof") {
		b.WriteString(DkKwHeadlessStop + "\n")
		b.WriteString(McCmdText(platform.PtPluginRoot, "Run measure.py keepwarm-decide reset-headless-proof to clear the installation stop.\n"))
	}
	b.WriteString("Last 7 days: " + str(pyx.PtQGet(h, "pings_7d", nil)) + " pings, " + str(pyx.PtQGet(h, "proof_failed_7d", nil)) +
		" failed proofs.\n")
	if net, ok := pyx.PtQGet(h, "net_usd_7d", nil).(float64); ok {
		b.WriteString("Estimated net at API rates: $" + dkKwFixed2(net) + ".\n")
	} else {
		b.WriteString("Estimated net is unavailable.\n")
	}
	return b.String()
}

// dkKwFixed2 is format(f, ".2f").
func dkKwFixed2(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}

// kwSetFlag is keepwarm_auto._set_flag(facade, enabled).
func (c *DkModCtx) kwSetFlag(on bool) {
	_ = quality.ReadConfigFlag(c.E.Env, "keepwarm_auto", false)
	(&settings.SsCtx{Env: c.E.Env}).WriteConfigFlag("keepwarm_auto", on)
	if quality.ReadConfigFlag(c.E.Env, "keepwarm_auto", nil) != on {
		DkModRaise("OSError") // Keep-warm preference could not be saved
	}
}

// kwResetHeadlessProof is keepwarm_safety.reset_headless_proof(facade) ("" = None).
func (c *DkModCtx) kwResetHeadlessProof() string {
	w := c.WriterLock()
	defer w.Close()
	if !w.Ok {
		return "ledger-locked"
	}
	reason := c.kwLatchReason()
	if reason == "headless-proof" {
		if err := os.Remove(c.KwLatchPath()); err != nil && !os.IsNotExist(err) {
			return "accounting-unavailable"
		}
		return ""
	}
	return reason
}
