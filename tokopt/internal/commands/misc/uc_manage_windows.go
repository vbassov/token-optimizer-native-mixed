//go:build windows

package cmdmisc

// uc_manage_windows.go: the settings commands a person types: `cohorts
// [status|evaluate|promote]`, `pricing-tier [tier]`, `set-baseline --opus N`,
// `skill archive|restore NAME` and `mcp disable|enable NAME`. The file moves and
// settings writes are the Manage tab's (dm_manage_windows.go); this adds the
// CLI's messages and exit codes.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ucRun runs a command with the buffered context; a value a reused port cannot
// judge hands off with nothing printed.
func ucRun(fn func(c *settings.SsCtx) int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(pyx.PtQUnsure); !is {
				panic(r)
			}
			code = keepwarm.DmExitHandoff
		}
	}()
	c, ok := DmManageContext()
	if !ok {
		return keepwarm.DmExitHandoff
	}
	c.Stderr = nil
	code = fn(c)
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String())
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), c.Err.String())
	return code
}

// ---- cohorts ---------------------------------------------------------------------------

func RunCohorts(args []string) int {
	return ucRun(func(c *settings.SsCtx) int { return ucCohorts(c, args) })
}

func ucCohorts(c *settings.SsCtx, args []string) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "promote":
		cleared := ucPromote(c, args[1:])
		if cleared > 0 {
			c.Print("  Re-promoted " + analytics.DbPlanItoa(cleared) + " cohort(s); eligible first reads may use target outlines.")
		} else {
			c.Print("  No matching demoted cohorts to promote.")
		}
	case "evaluate":
		quality.PtQEvaluateTripwire(c.Snap, func() float64 { return 30 }, settings.ContainsStr(args, "--force"))
		c.Print(quality.JsonDumpsIndent(RpCohortTripwireState(c.Snap), true))
	default:
		state := RpCohortTripwireState(c.Snap)
		if settings.ContainsStr(args, "--json") {
			c.Print(quality.JsonDumpsIndent(state, true))
			return 0
		}
		c.Print("\n  First-read cohort tripwire")
		c.Print("  " + strings.Repeat("=", 50))
		c.Print("  No active first-read cohort data yet.") // the state carries no cohort rows
		if demoted, _ := pyx.PtQGet(state, "demoted", nil).([]any); len(demoted) > 0 {
			names := make([]string, len(demoted))
			for i, v := range demoted {
				pair := v.([]any)
				names[i] = pair[0].(string) + ":" + pair[1].(string)
			}
			c.Print("\n  Demoted -> measure-only: " + strings.Join(names, ", "))
			c.Print(keepwarm.McCmdText(c.Plan.Root, "  Re-promote: measure.py cohorts promote <lang:band>"))
		}
		c.Print("")
	}
	return 0
}

// ucPromote is trends.cohorts_promote.
func ucPromote(c *settings.SsCtx, cohorts []string) (cleared int64) {
	d, corrupt, ok := quality.PtQTripwireSidecarRead(c.Snap)
	if !ok {
		pyx.PtQFail("tripwire sidecar this port cannot judge")
	}
	if corrupt {
		d = pyx.JsonObj{}
	}
	demoted := quality.PtQDemoted(d)
	promoted, _ := pyx.PtQGet(d, "promoted_at", nil).(pyx.JsonObj)
	promoted = append(pyx.JsonObj{}, promoted...)
	now := platform.PtNow()
	for _, arg := range cohorts {
		lang, band, found := strings.Cut(arg, ":")
		if !found {
			c.Warn("  [warn] ignoring malformed cohort arg '" + arg + "' (expected lang:band, e.g. python:64-256KB)\n")
			continue
		}
		cohort := [2]string{pyx.StripSpace(lang), pyx.StripSpace(band)}
		for i := range demoted {
			if demoted[i] != cohort {
				continue
			}
			demoted = append(demoted[:i], demoted[i+1:]...)
			cleared++
			promoted = quality.JsonObjSet(promoted, cohort[0]+"|"+cohort[1], now)
			promoted = quality.JsonObjSet(promoted, "target_skeleton_v1|"+cohort[0]+"|"+cohort[1], now)
			break
		}
	}
	if cleared > 0 {
		quality.PtQWriteTripwire(c.Snap, demoted, promoted)
	}
	return cleared
}

// ---- pricing-tier ------------------------------------------------------------------------

func RunPricingTier(args []string) int {
	return ucRun(func(c *settings.SsCtx) int {
		tiers := dbcore.DbPricingTierLabels()
		if len(args) > 0 {
			label, known := pyx.JsonObjGet(tiers, args[0])
			if !known {
				var keys []string
				for _, kv := range tiers {
					keys = append(keys, kv.K)
				}
				c.Print("[Error] Unknown tier '" + args[0] + "'. Available: " + strings.Join(keys, ", "))
				return 1
			}
			c.WriteConfigFlag("pricing_tier", args[0])
			c.Print("[Token Optimizer] Pricing tier set to: " + label.(string))
			return 0
		}
		current := quality.PricingTier(c.Env) // _load_pricing_tier(): always a known tier
		label, _ := pyx.JsonObjGet(tiers, current)
		c.Print("\n  Current pricing tier: " + label.(string))
		c.Print("\n  Available tiers:")
		for _, kv := range tiers {
			marker := ""
			if kv.K == current {
				marker = " (active)"
			}
			c.Print("    " + kv.K + strings.Repeat(" ", max(0, 20-len(kv.K))) + " " + kv.V.(string) + marker)
		}
		c.Print(keepwarm.McCmdText(c.Plan.Root, "\n  Set with: measure.py pricing-tier <tier-name>"))
		c.Print("")
		return 0
	})
}

// ---- set-baseline ------------------------------------------------------------------------

func RunSetBaseline(args []string) int {
	return ucRun(func(c *settings.SsCtx) int { ucSetBaseline(c, args); return 0 })
}

func ucSetBaseline(c *settings.SsCtx, args []string) {
	opus, has := 0.0, false
	for i, a := range args {
		if a != "--opus" || i+1 >= len(args) {
			continue
		}
		v, valid, sure := pyx.ParseFloatStr(args[i+1])
		if !sure {
			pyx.PtQFail("--opus value this port cannot judge")
		}
		opus, has = v, valid
	}
	path := filepath.Join(c.Snap, "pretool_baseline.json")
	if !has || !(0 < opus && opus <= 1) {
		c.Print("  Usage: set-baseline --opus <0..1>   (e.g. --opus 0.95 for 95% Opus pre-TO)")
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) {
			return
		}
		v, err := pyx.JsonLoads(string(raw))
		cur, isObj := v.(pyx.JsonObj)
		if err != nil || !isObj {
			return
		}
		if share, st := pyx.FloatAny(pyx.PtQGet(cur, "opus_share", int64(0))); st == pyx.FloatOK {
			c.Print("  Current baseline: " + analytics.DbDetectFixed(share*100, 0) + "% Opus")
		}
		return
	}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "opus_share", V: pyx.RoundN(pyx.Fl(opus), 4).Value()}}, true, false) + "\r\n" // text-mode write
	err := os.MkdirAll(c.Snap, 0o777)
	if err == nil {
		err = os.WriteFile(path, []byte(body), 0o666)
	}
	if err != nil {
		c.Print("  [Error] Could not write baseline: " + err.Error())
		return
	}
	c.Print("  [Token Optimizer] Pre-TO baseline set: " + analytics.DbDetectFixed(opus*100, 0) + "% Opus.")
	c.Print("  'Your transformation' now prices the before-era at this mix.")
	shown := path
	if home, ok := platform.UserHome(); ok {
		if rest, found := strings.CutPrefix(path, home+`\`); found {
			shown = `~\` + rest
		}
	}
	c.Print("  Saved to " + shown)
}

// ---- skill and mcp -----------------------------------------------------------------------

func RunSkill(args []string) int {
	return ucRun(func(c *settings.SsCtx) int {
		if len(args) < 2 {
			c.Print(keepwarm.McCmdText(c.Plan.Root, "  Usage: measure.py skill archive|restore SKILL_NAME"))
			return 0
		}
		action, name := args[0], args[1]
		if action != "archive" && action != "restore" {
			c.Print("  Unknown skill action: " + action + ". Use 'archive' or 'restore'.")
			return 1
		}
		if !DmSkillName(name) {
			c.Print("  [!] Invalid skill name: " + name)
			return 1
		}
		// _manage_skill: the lock comes first, so a skipped run prints nothing.
		run := &AvApplyRun{X: &analytics.AvCtx{C: c}}
		ok := false
		if exc := analytics.AvCatch(func() { ok = run.ManageSkill(action, name) }); exc != "" {
			c.Warn("[Token Optimizer] error: " + exc + "\n")
		}
		if !ok {
			return 1
		}
		return 0
	})
}

func RunMCPCommand(args []string) int {
	return ucRun(func(c *settings.SsCtx) int {
		if len(args) < 2 {
			c.Print(keepwarm.McCmdText(c.Plan.Root, "  Usage: measure.py mcp disable|enable SERVER_NAME"))
			return 0
		}
		action, name := args[0], args[1]
		from, op, done := "mcpServers", DmDisableMCP, "Disabled"
		switch action {
		case "disable":
		case "enable":
			from, op, done = analytics.DmDisabledMCPKey, DmEnableMCP, "Enabled"
		default:
			c.Print("  Unknown mcp action: " + action + ". Use 'disable' or 'enable'.")
			return 1
		}
		settings, ok := dmMCPSettings(c)
		if !ok {
			c.Print("  settings.json not found, empty, or unreadable")
			return 1
		}
		if _, has := pyx.JsonObjGet(analytics.DmServers(settings, from), name); !has {
			word := "active"
			if action == "enable" {
				word = "disabled"
			}
			c.Print("  MCP server '" + name + "' not found in " + word + " servers.")
			return 1
		}
		if !op(c, name) {
			c.Warn("  Could not " + action + " MCP server '" + name + "'; settings.json was not changed.\n")
			return 1
		}
		c.Print("  " + done + " MCP server: " + name)
		return 0
	})
}
