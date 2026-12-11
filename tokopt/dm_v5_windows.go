//go:build windows

package main

// dm_v5_windows.go: `tokopt v5 [status|enable|disable|welcome|info] [feature]
// [--json]`, cli.py "v5" (lifecycle._get_v5_feature_status, _set_v5_feature,
// _is_v5_feature_enabled, _show_v5_welcome) over the registry in
// ss_eh_misc_welcome_windows.go and dm_manage_windows.go.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dmV5Keepwarm is the one registry entry ssV5Features leaves out: it cannot be
// set, and it is not listed in the status on Windows.
const dmV5Keepwarm = "keepwarm"

func dmV5Names() string {
	names := []string{dmV5Keepwarm}
	for _, f := range ssV5Features {
		names = append(names, f.name)
	}
	return strings.Join(names, ", ")
}

// dmV5Interpret is plugin_env.interpret_flag_value(v, env_truthy_value=tv):
// (value, decisive). A tri-state word flag is always decisive.
func dmV5Interpret(v any, tv string) (bool, bool) {
	if tv != "" {
		switch x := v.(type) {
		case string:
			return strings.ToLower(pyx.StripSpace(x)) == tv, true
		case []any, pyx.JsonObj:
			return false, true
		}
	}
	return quality.PtQInterpretFlag(v)
}

// dmV5Enabled is _is_v5_feature_enabled(name): env, then config, then default.
func dmV5Enabled(c *settings.SsCtx, f ssV5Feature) bool {
	if v, set := quality.ResolveFeatureEnv(c.Env, f.envVar); set {
		if r, ok := dmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	if v := c.ReadConfigFlag(f.configKey, nil); v != nil {
		if r, ok := dmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	return f.def
}

func runV5(args []string) (code int) {
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		return keepwarm.DmExitHandoff
	}
	// The root decides which program the printed command lines name (keepwarm.McCmdText).
	c := &settings.SsCtx{Env: e, Home: e.ClaudeDir, Plan: settings.HookPlan{Root: dbcore.ExFindPluginRoot()}}
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(pyx.PtQUnsure); !is {
				panic(r)
			}
			code = keepwarm.DmExitHandoff
		}
	}()
	code = dmV5Run(c, args)
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String())
	return code
}

func dmV5Run(c *settings.SsCtx, args []string) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "status":
		dmV5PrintStatus(c, settings.ContainsStr(args, "--json"))
	case "enable", "disable":
		return dmV5Toggle(c, args)
	case "welcome":
		c.Print(strings.TrimSuffix(ssV5WelcomeText(c), "\n"))
		if c.ReadConfigFlag("enterprise_consent_shown", nil) != false { // a `consent --reset` holds until --grant
			c.WriteConfigFlag("enterprise_consent_shown", true)
		}
	case "info":
		return dmV5Info(c, args)
	default:
		c.Print("[Error] Unknown v5 subcommand '" + sub + "'")
		c.Print(keepwarm.McCmdText(c.Plan.Root, "  Usage: measure.py v5 [status|enable|disable|welcome|info] [feature]"))
		return 1
	}
	return 0
}

func dmV5PrintStatus(c *settings.SsCtx, asJSON bool) {
	status := dmV5Status(c)
	if asJSON {
		c.Print(quality.JsonDumpsIndent(status, true))
		return
	}
	c.Print("\n  Token Optimizer v5: Active Compression Features")
	c.Print("  " + strings.Repeat("=", 60))
	for _, kv := range status {
		info := kv.V.(pyx.JsonObj)
		get := func(k string) any { v, _ := pyx.JsonObjGet(info, k); return v }
		mark, rec, src := "[off]", " ", ""
		if get("enabled") == true {
			mark = "[ON] "
		}
		if get("recommended") == true {
			rec = "*"
		}
		if s := get("source").(string); s != "default" {
			src = "(" + s + ")"
		}
		c.Print(fmt.Sprintf("  %s %s %-35s  %s", mark, rec, get("label").(string), src))
		c.Print("         " + get("what").(string))
		if risk := get("risk").(string); risk != "None." {
			c.Print("         Risk: " + risk[:min(len(risk), 90)] + "...") // registry text is ASCII
		}
		c.Print("")
	}
	c.Print("  * = recommended to keep enabled")
	c.Print(keepwarm.McCmdText(c.Plan.Root, "\n  Toggle: measure.py v5 enable|disable <feature_name>"))
	c.Print("  Features: " + dmV5Names())
	c.Print("")
}

// dmV5Info is `v5 info <feature>`.
func dmV5Info(c *settings.SsCtx, args []string) int {
	if len(args) < 2 {
		c.Print(keepwarm.McCmdText(c.Plan.Root, "[Error] Usage: measure.py v5 info <feature_name>"))
		return 1
	}
	name := args[1]
	var label, what, how, risk string
	var enabled, found bool
	if name == dmV5Keepwarm {
		label, what, how, risk = "Keep-warm", "Paused while we prove it is safe and saves you money.",
			"Automatic warm-ups do not run in this release.", "A ping uses plan limits or API credits."
		enabled, found = dmV5KeepwarmEnabled(c), true
	}
	for _, f := range ssV5Features {
		if f.name == name {
			label, what, how, risk = f.label, f.what, dmV5Extra[f.name].how, f.risk
			enabled, found = dmV5Enabled(c, f), true
		}
	}
	if !found {
		c.Print("[Error] Unknown feature '" + name + "'")
		return 1
	}
	state, toggle := "off", "enable"
	if enabled {
		state, toggle = "ON", "disable"
	}
	c.Print("\n  " + label + "  [" + state + "]")
	c.Print("  " + strings.Repeat("=", 60))
	c.Print("  What it does:")
	c.Print("    " + what)
	c.Print("\n  How it works:")
	c.Print("    " + how)
	c.Print("\n  Risk level:")
	c.Print("    " + risk)
	c.Print(keepwarm.McCmdText(c.Plan.Root, "\n  Toggle: measure.py v5 ") + toggle + " " + name)
	c.Print("")
	return 0
}

// dmV5KeepwarmEnabled is _is_v5_feature_enabled("keepwarm"), which adds the
// declined-consent rule.
func dmV5KeepwarmEnabled(c *settings.SsCtx) bool {
	if v, set := quality.ResolveFeatureEnv(c.Env, "TOKEN_OPTIMIZER_KEEPWARM"); set {
		if r, ok := dmV5Interpret(v, ""); ok {
			return r
		}
	}
	v := c.ReadConfigFlag("v5_keepwarm", nil)
	if v == nil {
		return c.ReadConfigFlag("keepwarm_consent", "unasked") != "declined"
	}
	if r, ok := dmV5Interpret(v, ""); ok {
		return r
	}
	return true
}

func dmV5Toggle(c *settings.SsCtx, args []string) int {
	sub := args[0]
	if len(args) < 2 {
		c.Print(keepwarm.McCmdText(c.Plan.Root, "[Error] Usage: measure.py v5 ") + sub + " <feature_name>")
		c.Print("  Available: " + dmV5Names())
		return 1
	}
	name := args[1]
	var feat *ssV5Feature
	for i := range ssV5Features {
		if ssV5Features[i].name == name {
			feat = &ssV5Features[i]
		}
	}
	asJSON := settings.ContainsStr(args, "--json")
	if feat == nil && name != dmV5Keepwarm {
		c.Print("[Error] Unknown feature '" + name + "'")
		c.Print("  Available: " + dmV5Names())
		return 1
	}
	if feat == nil { // keepwarm is paused: it cannot be set
		if asJSON {
			c.Print(pyx.JsonDumps(pyx.JsonObj{{K: "ok", V: false}}, true, false))
		} else {
			c.Print("[Error] Failed to update " + name)
		}
		return 1
	}
	enabled := sub == "enable"
	c.WriteConfigFlag(feat.configKey, enabled)
	if asJSON {
		features := pyx.JsonObj{}
		for _, f := range ssV5Features {
			features = append(features, pyx.JsonKV{K: f.name, V: pyx.JsonObj{{K: "enabled", V: dmV5Enabled(c, f)}}})
		}
		c.Print(pyx.JsonDumps(pyx.JsonObj{{K: "ok", V: true}, {K: "v5_features", V: features}}, true, false))
		return 0
	}
	state := "DISABLED"
	if enabled {
		state = "ENABLED"
	}
	c.Print("  " + state + ": " + feat.label)
	c.Print("  Stored in: " + quality.ConfigPath(c.Env))
	if enabled && feat.risk != "" && feat.risk != "None." {
		c.Print("\n  Note: " + feat.risk)
	}
	c.Print("")
	return 0
}
