//go:build windows

package main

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
)

// ucRun runs a command with the buffered context; a value a reused port cannot
// judge hands off with nothing printed.
func ucRun(fn func(c *ssCtx) int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			code = dmExitHandoff
		}
	}()
	c, ok := dmManageContext()
	if !ok {
		return dmExitHandoff
	}
	c.stderr = nil
	code = fn(c)
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	return code
}

// ---- cohorts ---------------------------------------------------------------------------

func runCohorts(args []string) int {
	return ucRun(func(c *ssCtx) int { return ucCohorts(c, args) })
}

func ucCohorts(c *ssCtx, args []string) int {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "promote":
		cleared := ucPromote(c, args[1:])
		if cleared > 0 {
			c.Print("  Re-promoted " + dbPlanItoa(cleared) + " cohort(s); eligible first reads may use target outlines.")
		} else {
			c.Print("  No matching demoted cohorts to promote.")
		}
	case "evaluate":
		ptQEvaluateTripwire(c.snap, func() float64 { return 30 }, containsStr(args, "--force"))
		c.Print(pyDumpsIndent(rpCohortTripwireState(c.snap), true))
	default:
		state := rpCohortTripwireState(c.snap)
		if containsStr(args, "--json") {
			c.Print(pyDumpsIndent(state, true))
			return 0
		}
		c.Print("\n  First-read cohort tripwire")
		c.Print("  " + strings.Repeat("=", 50))
		c.Print("  No active first-read cohort data yet.") // the state carries no cohort rows
		if demoted, _ := ptQGet(state, "demoted", nil).([]any); len(demoted) > 0 {
			names := make([]string, len(demoted))
			for i, v := range demoted {
				pair := v.([]any)
				names[i] = pair[0].(string) + ":" + pair[1].(string)
			}
			c.Print("\n  Demoted -> measure-only: " + strings.Join(names, ", "))
			c.Print("  Re-promote: measure.py cohorts promote <lang:band>")
		}
		c.Print("")
	}
	return 0
}

// ucPromote is trends.cohorts_promote.
func ucPromote(c *ssCtx, cohorts []string) (cleared int64) {
	d, corrupt, ok := ptQTripwireSidecarRead(c.snap)
	if !ok {
		ptQFail("tripwire sidecar this port cannot judge")
	}
	if corrupt {
		d = pyObj{}
	}
	demoted := ptQDemoted(d)
	promoted, _ := ptQGet(d, "promoted_at", nil).(pyObj)
	promoted = append(pyObj{}, promoted...)
	now := ptNow()
	for _, arg := range cohorts {
		lang, band, found := strings.Cut(arg, ":")
		if !found {
			c.Warn("  [warn] ignoring malformed cohort arg '" + arg + "' (expected lang:band, e.g. python:64-256KB)\n")
			continue
		}
		cohort := [2]string{pyStrip(lang), pyStrip(band)}
		for i := range demoted {
			if demoted[i] != cohort {
				continue
			}
			demoted = append(demoted[:i], demoted[i+1:]...)
			cleared++
			promoted = pyObjSet(promoted, cohort[0]+"|"+cohort[1], now)
			promoted = pyObjSet(promoted, "target_skeleton_v1|"+cohort[0]+"|"+cohort[1], now)
			break
		}
	}
	if cleared > 0 {
		ptQWriteTripwire(c.snap, demoted, promoted)
	}
	return cleared
}

// ---- pricing-tier ------------------------------------------------------------------------

func runPricingTier(args []string) int {
	return ucRun(func(c *ssCtx) int {
		tiers := dbPricingTierLabels()
		if len(args) > 0 {
			label, known := pyObjGet(tiers, args[0])
			if !known {
				var keys []string
				for _, kv := range tiers {
					keys = append(keys, kv.k)
				}
				c.Print("[Error] Unknown tier '" + args[0] + "'. Available: " + strings.Join(keys, ", "))
				return 1
			}
			c.writeConfigFlag("pricing_tier", args[0])
			c.Print("[Token Optimizer] Pricing tier set to: " + label.(string))
			return 0
		}
		current, _ := c.readConfigFlag("pricing_tier", "anthropic").(string)
		if _, known := pyObjGet(tiers, current); !known {
			current = "anthropic"
		}
		label, _ := pyObjGet(tiers, current)
		c.Print("\n  Current pricing tier: " + label.(string))
		c.Print("\n  Available tiers:")
		for _, kv := range tiers {
			marker := ""
			if kv.k == current {
				marker = " (active)"
			}
			c.Print("    " + kv.k + strings.Repeat(" ", max(0, 20-len(kv.k))) + " " + kv.v.(string) + marker)
		}
		c.Print("\n  Set with: measure.py pricing-tier <tier-name>")
		c.Print("")
		return 0
	})
}

// ---- set-baseline ------------------------------------------------------------------------

func runSetBaseline(args []string) int {
	return ucRun(func(c *ssCtx) int { ucSetBaseline(c, args); return 0 })
}

func ucSetBaseline(c *ssCtx, args []string) {
	opus, has := 0.0, false
	for i, a := range args {
		if a != "--opus" || i+1 >= len(args) {
			continue
		}
		v, valid, sure := pyParseFloatStr(args[i+1])
		if !sure {
			ptQFail("--opus value this port cannot judge")
		}
		opus, has = v, valid
	}
	path := filepath.Join(c.snap, "pretool_baseline.json")
	if !has || !(0 < opus && opus <= 1) {
		c.Print("  Usage: set-baseline --opus <0..1>   (e.g. --opus 0.95 for 95% Opus pre-TO)")
		raw, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(raw) {
			return
		}
		v, err := pyJSONLoads(string(raw))
		cur, isObj := v.(pyObj)
		if err != nil || !isObj {
			return
		}
		if share, st := pyFloatAny(ptQGet(cur, "opus_share", int64(0))); st == pyFloatOK {
			c.Print("  Current baseline: " + dbDetectFixed(share*100, 0) + "% Opus")
		}
		return
	}
	body := pyDumps(pyObj{{"opus_share", pyRoundN(pyFl(opus), 4).value()}}, true, false) + "\r\n" // text-mode write
	err := os.MkdirAll(c.snap, 0o777)
	if err == nil {
		err = os.WriteFile(path, []byte(body), 0o666)
	}
	if err != nil {
		c.Print("  [Error] Could not write baseline: " + err.Error())
		return
	}
	c.Print("  [Token Optimizer] Pre-TO baseline set: " + dbDetectFixed(opus*100, 0) + "% Opus.")
	c.Print("  'Your transformation' now prices the before-era at this mix.")
	shown := path
	if home, err := os.UserHomeDir(); err == nil {
		if rest, found := strings.CutPrefix(path, home+`\`); found {
			shown = `~\` + rest
		}
	}
	c.Print("  Saved to " + shown)
}

// ---- skill and mcp -----------------------------------------------------------------------

func runSkill(args []string) int {
	return ucRun(func(c *ssCtx) int {
		if len(args) < 2 {
			c.Print("  Usage: measure.py skill archive|restore SKILL_NAME")
			return 0
		}
		action, name := args[0], args[1]
		if action != "archive" && action != "restore" {
			c.Print("  Unknown skill action: " + action + ". Use 'archive' or 'restore'.")
			return 1
		}
		if !dmSkillName(name) {
			c.Print("  [!] Invalid skill name: " + name)
			return 1
		}
		if action == "archive" {
			return ucArchiveSkill(c, name)
		}
		return ucRestoreSkill(c, name)
	})
}

func ucArchiveSkill(c *ssCtx, name string) int {
	skills := filepath.Join(c.env.claudeDir, "skills")
	archive := "skills-archived-" + ssMiscNow().Format("20060102")
	if !dmLexists(filepath.Join(skills, name)) {
		c.Print("  Skill '" + name + "' not found in " + skills)
		return 1
	}
	if dmLexists(filepath.Join(c.env.claudeDir, "_backups", archive, name)) {
		c.Print("  Skill '" + name + "' already archived. Remove it first.")
		return 1
	}
	if !dmArchiveSkill(c, name) {
		c.Print("  [!] Failed to archive '" + name + "'")
		return 1
	}
	c.Print("  Archived: " + name + " -> " + archive + "/")
	return 0
}

func ucRestoreSkill(c *ssCtx, name string) int {
	// The same pick as dmRestoreSkill: the last archive folder holding the name.
	backups := filepath.Join(c.env.claudeDir, "_backups")
	dirs, from := dmSortedNames(backups), ""
	for i := len(dirs) - 1; i >= 0 && from == ""; i-- {
		ad := filepath.Join(backups, dirs[i])
		if dmIsDir(ad) && dmArchivePrefix(dirs[i]) && dmLexists(filepath.Join(ad, name)) {
			from = dirs[i]
		}
	}
	if from == "" {
		c.Print("  Skill '" + name + "' not found in any archive directory.")
		return 1
	}
	if dmLexists(filepath.Join(c.env.claudeDir, "skills", name)) {
		c.Print("  Skill '" + name + "' already exists in skills/. Remove it first.")
		return 1
	}
	if !dmRestoreSkill(c, name) {
		c.Print("  [!] Failed to restore '" + name + "'")
		return 1
	}
	c.Print("  Restored: " + name + " from " + from + "/")
	return 0
}

func runMCPCommand(args []string) int {
	return ucRun(func(c *ssCtx) int {
		if len(args) < 2 {
			c.Print("  Usage: measure.py mcp disable|enable SERVER_NAME")
			return 0
		}
		action, name := args[0], args[1]
		from, op, done := "mcpServers", dmDisableMCP, "Disabled"
		switch action {
		case "disable":
		case "enable":
			from, op, done = dmDisabledMCPKey, dmEnableMCP, "Enabled"
		default:
			c.Print("  Unknown mcp action: " + action + ". Use 'disable' or 'enable'.")
			return 1
		}
		settings, ok := dmMCPSettings(c)
		if !ok {
			c.Print("  settings.json not found, empty, or unreadable")
			return 1
		}
		if _, has := pyObjGet(dmServers(settings, from), name); !has {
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
