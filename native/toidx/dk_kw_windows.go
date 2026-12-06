//go:build windows

package main

// dk_kw_windows.go: `toidx keepwarm-decide`, the port of `measure.py
// keepwarm-decide` (poc_commands -> keepwarm_auto.main). args are the words
// after the command. Subcommands: set on|off, reset-headless-proof, status
// [--json], headless (keepwarm_safety.desktop_headless_main:
// dk_kw_headless_windows.go) and the decide itself (argparse flags; policy in
// dk_kw_policy_windows.go). A Python exception that reaches poc_commands is
// printed as "Token Optimizer: keepwarm-decide failed (<class>)." with exit 1.
//
// Exit 75 (dmExitHandoff) before anything is printed or written: `watch` (the
// POSIX terminal watcher), --context-size, argparse input this port does not
// parse exactly (abbreviations, unknown options, -h, missing or malformed
// values: argparse exits 2), invalid UTF-8 on the headless stdin, and the
// value shapes named at the ptQFail calls.

import (
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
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

var dkKwNegNumRe = regexp.MustCompile(`^-\d+$|^-\d*\.\d+$`)

// dkKwParseArgs is _parse_args(args) for the inputs argparse accepts the
// same way: exact long option names, `--opt value` / `--opt=value`, a value
// that does not look like an option. Anything else hands off.
func dkKwParseArgs(args []string) dkKwValues {
	var v dkKwValues
	seen := map[string]bool{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") || a == "--" {
			ptQFail("argparse: a positional, short or -- argument")
		}
		name, val, hasVal := strings.Cut(a, "=")
		switch name {
		case "--json":
			if hasVal {
				ptQFail("argparse: --json with a value")
			}
			v.asJSON = true
			continue
		case "--session", "--context-tokens", "--idle-seconds", "--model", "--lifetime", "--five-hour-pct", "--week-pct":
		default:
			ptQFail("argparse: an option this port does not match exactly")
		}
		if !hasVal {
			if i+1 >= len(args) {
				ptQFail("argparse: an option without its value")
			}
			i++
			val = args[i]
			if strings.HasPrefix(val, "-") && !dkKwNegNumRe.MatchString(val) {
				ptQFail("argparse: a value that looks like an option")
			}
		}
		seen[name] = true
		switch name {
		case "--session":
			v.session = val
		case "--model":
			v.model = val
		case "--context-tokens", "--lifetime":
			n, valid, sure := pyIntStr(val)
			if !valid || !sure {
				ptQFail("argparse: an int value this port does not convert")
			}
			if name == "--lifetime" {
				v.lifetime = n
			} else {
				v.ctx = n
			}
		default:
			f, valid, sure := pyParseFloatStr(val)
			if !valid || !sure {
				ptQFail("argparse: a float value this port does not convert")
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
			ptQFail("argparse: a required option is missing")
		}
	}
	return v
}

func runKeepwarmDecide(args []string) (code int) {
	if containsStr(args, "--context-size") || (len(args) == 3 && args[0] == "watch") {
		return dmExitHandoff
	}
	printed := false
	defer func() {
		if r := recover(); r != nil {
			if x, ok := r.(dkModExc); ok && !printed {
				// poc_commands.run: `except Exception` prints the class and exits 1.
				_, _ = io.WriteString(ptTextStdout(os.Stdout), "Token Optimizer: keepwarm-decide failed ("+x.class+").\n")
				code = 1
				return
			}
			code = dmExitHandoff // every hand-off panic, and anything unexpected
		}
	}()
	e, ok := newColEnvLive(time.Now())
	if !ok {
		return dmExitHandoff
	}
	ptPluginRoot = exFindPluginRoot() // pricing/prices.json
	c := &dkModCtx{e: e, snap: e.SnapDir}
	out, code := c.kwMain(args)
	printed = true
	_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	return code
}

// kwMain is keepwarm_auto.main(facade, args): the text to print and the code.
func (c *dkModCtx) kwMain(args []string) (string, int) {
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
			return pyDumps(h, true, false) + "\n", 0
		}
		return dkKwStatusText(h), 0
	case len(args) > 0 && args[0] == "headless":
		return c.kwHeadlessMain(args[1:]), 0
	}
	v := dkKwParseArgs(args)
	res := c.kwDecide(dkKwIn{sid: v.session, ctx: v.ctx, idle: v.idle, model: v.model, lifetime: v.lifetime,
		five: v.five, week: v.week, now: ptNow()})
	if v.asJSON {
		return pyDumps(res, true, false) + "\n", 0
	}
	return ptQGet(res, "action", "").(string) + ": " + ptQGet(res, "reason", "").(string) + "\n", 0
}

// dkKwStatusText is the `status` text of keepwarm_auto.main.
func dkKwStatusText(h pyObj) string {
	str := func(v any) string {
		if s, ok := v.(string); ok {
			return s
		}
		return ptQStr(v)
	}
	var b strings.Builder
	hs, has := pyObjGet(h, "headless_state")
	if !has {
		hs = "unknown"
	}
	b.WriteString("Automatic keep-warm is " + str(ptQGet(h, "state", nil)) + " in session and " + str(hs) + " headless.\n")
	if dkModStrIs(ptQGet(h, "headless_reason", nil), "headless-proof") {
		b.WriteString(dkKwHeadlessStop + "\n")
		b.WriteString("Run measure.py keepwarm-decide reset-headless-proof to clear the installation stop.\n")
	}
	b.WriteString("Last 7 days: " + str(ptQGet(h, "pings_7d", nil)) + " pings, " + str(ptQGet(h, "proof_failed_7d", nil)) +
		" failed proofs.\n")
	if net, ok := ptQGet(h, "net_usd_7d", nil).(float64); ok {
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
func (c *dkModCtx) kwSetFlag(on bool) {
	_ = c.e.readConfigFlag("keepwarm_auto", false)
	(&ssCtx{env: c.e.ptQEnv}).writeConfigFlag("keepwarm_auto", on)
	if c.e.readConfigFlag("keepwarm_auto", nil) != on {
		dkModRaise("OSError") // Keep-warm preference could not be saved
	}
}

// kwResetHeadlessProof is keepwarm_safety.reset_headless_proof(facade) ("" = None).
func (c *dkModCtx) kwResetHeadlessProof() string {
	w := c.writerLock()
	defer w.close()
	if !w.ok {
		return "ledger-locked"
	}
	reason := c.kwLatchReason()
	if reason == "headless-proof" {
		if err := os.Remove(c.kwLatchPath()); err != nil && !os.IsNotExist(err) {
			return "accounting-unavailable"
		}
		return ""
	}
	return reason
}
