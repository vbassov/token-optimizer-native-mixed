//go:build windows

package main

// dm_v5_windows.go: `toidx v5 enable|disable <feature> [--json]`, the toggle of
// cli.py "v5" (lifecycle._set_v5_feature, _is_v5_feature_enabled) over the
// registry in ss_eh_misc_welcome_windows.go. The other v5 subcommands (status,
// welcome, info) exit 75: still Python.

import (
	"io"
	"os"
	"strings"
	"time"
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
			return strings.ToLower(pyStrip(x)) == tv, true
		case []any, pyObj:
			return false, true
		}
	}
	return ptQInterpretFlag(v)
}

// dmV5Enabled is _is_v5_feature_enabled(name): env, then config, then default.
func dmV5Enabled(c *ssCtx, f ssV5Feature) bool {
	if v, set := c.env.resolveFeatureEnv(f.envVar); set {
		if r, ok := dmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	if v := c.readConfigFlag(f.configKey, nil); v != nil {
		if r, ok := dmV5Interpret(v, f.envTruthy); ok {
			return r
		}
	}
	return f.def
}

func runV5(args []string) (code int) {
	if len(args) == 0 || args[0] != "enable" && args[0] != "disable" {
		return dmExitHandoff
	}
	e, ok := ptQualityEnvLive(time.Now())
	if !ok {
		return dmExitHandoff
	}
	c := &ssCtx{env: e, home: e.claudeDir}
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			code = dmExitHandoff
		}
	}()
	code = dmV5Toggle(c, args)
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	return code
}

func dmV5Toggle(c *ssCtx, args []string) int {
	sub := args[0]
	if len(args) < 2 {
		c.Print("[Error] Usage: measure.py v5 " + sub + " <feature_name>")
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
	asJSON := containsStr(args, "--json")
	if feat == nil && name != dmV5Keepwarm {
		c.Print("[Error] Unknown feature '" + name + "'")
		c.Print("  Available: " + dmV5Names())
		return 1
	}
	if feat == nil { // keepwarm is paused: it cannot be set
		if asJSON {
			c.Print(pyDumps(pyObj{{"ok", false}}, true, false))
		} else {
			c.Print("[Error] Failed to update " + name)
		}
		return 1
	}
	enabled := sub == "enable"
	c.writeConfigFlag(feat.configKey, enabled)
	if asJSON {
		features := pyObj{}
		for _, f := range ssV5Features {
			features = append(features, pyKV{f.name, pyObj{{"enabled", dmV5Enabled(c, f)}}})
		}
		c.Print(pyDumps(pyObj{{"ok", true}, {"v5_features", features}}, true, false))
		return 0
	}
	state := "DISABLED"
	if enabled {
		state = "ENABLED"
	}
	c.Print("  " + state + ": " + feat.label)
	c.Print("  Stored in: " + c.env.configPath())
	if enabled && feat.risk != "" && feat.risk != "None." {
		c.Print("\n  Note: " + feat.risk)
	}
	c.Print("")
	return 0
}
