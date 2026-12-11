//go:build windows

package main

// mc_setup_windows.go: the setup commands run by hand: "daemon-consent",
// "check-hook" and "setup-quality-bar". The engines are the SessionStart ports.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mcHint is _hint(text): the command line spelled for this install.
func mcHint(c *ssCtx, s string) string {
	return strings.ReplaceAll(s, "python3 measure.py", ptShellPath(rpBinPath(c.plan.root)))
}

// mcPastWrite runs a step that follows a settings write: a value this port
// cannot judge skips the step, because handing off would be too late.
func mcPastWrite(step func()) { _ = platform.CatchSkip(step) }

// mcSettingsForWrite is _read_settings_for_write(allow_missing=True).
func mcSettingsForWrite(c *ssCtx) (pyx.JsonObj, bool) {
	path := ssSettingsPath(c)
	if quality.PtQExists(path) {
		return ssSettingsReadForWrite(c)
	}
	c.settings.snapshot = &ssSettingsSnapshot{path: ssResolveLoose(path), base: pyx.JsonObj{}}
	return pyx.JsonObj{}, true
}

// ---- daemon-consent -----------------------------------------------------------

func runDaemonConsent(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(pyx.PtQUnsure)
			if !is {
				panic(r)
			}
			code = avNoPort(u.Why) // only --get reads JSON: nothing is written
		}
	}()
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return avNoPort("a snapshot directory that does not resolve")
	}
	out := ptTextStdout(os.Stdout)
	line := func(s string) { _, _ = io.WriteString(out, s+"\n") }
	path := filepath.Join(snap, "daemon-consent.json")
	if containsStr(args, "--get") {
		f := platform.PtQReadJSON(path, false)
		switch f.State {
		case platform.JsonFileOK:
			if o, isObj := f.V.(pyx.JsonObj); isObj {
				line(pyx.JsonDumps(o, true, false))
				return 0
			}
		case platform.JsonFileBadUTF8:
			_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: daemon-consent.json is not UTF-8\n")
			return 1
		}
		line("{}")
		return 0
	}
	for i, a := range args {
		if a != "--set" {
			continue
		}
		if i+1 >= len(args) {
			line("[Error] --set requires yes|no|unset")
			return 1
		}
		value := pyx.PtQLower(pyx.StripSpace(args[i+1]))
		var consent bool
		switch value {
		case "yes", "y", "true", "1":
			consent = true
		case "no", "n", "false", "0":
		case "unset":
			if st, err := os.Lstat(path); err == nil && !st.IsDir() { // unlink() never removes a directory
				_ = os.Remove(path)
			}
			line("consent cleared")
			return 0
		default:
			line("[Error] --set requires yes|no|unset, got " + pyx.ReprStr(value))
			return 1
		}
		record := pyx.JsonDumps(pyx.JsonObj{{K: "prompted", V: true}, {K: "consent", V: consent},
			{K: "ts", V: pyx.PtPyNowISO(time.Now())}, {K: "platform", V: "Windows"}}, true, false)
		err := os.MkdirAll(snap, 0o777)
		if err == nil {
			err = platform.WriteStringAtomic(path, record+"\r\n", 0o666) // write_text: text mode
		}
		if err != nil {
			line("[Error] Could not write consent file: " + err.Error())
			return 1
		}
		line(record)
		return 0
	}
	line("Usage: " + ptShellPath(rpBinPath(dbcore.ExFindPluginRoot())) + " daemon-consent --get | --set yes|no|unset")
	return 1
}

// ---- setup-quality-bar --------------------------------------------------------

func runSetupQualityBar(args []string) int {
	dry := containsStr(args, "--dry-run")
	uninstall := containsStr(args, "--uninstall")
	status := containsStr(args, "--status")
	return mcWithContext(func(c *ssCtx, out *strings.Builder) int {
		code := mcQualityBar(c, out, dry, uninstall, status)
		mcFlushWarnings(c)
		return code
	})
}

func mcQualityBar(c *ssCtx, out *strings.Builder, dry, uninstall, status bool) int {
	line := func(s string) { out.WriteString(s + "\n") }
	var settings pyx.JsonObj
	if status { // _read_settings_json: anything unreadable is {}
		v, _ := ssReadSettingsChecked(c)
		settings, _ = v.(pyx.JsonObj)
	} else {
		var ok bool
		if settings, ok = mcSettingsForWrite(c); !ok {
			c.Warn("[Token Optimizer] settings.json is unreadable, malformed, or " +
				"missing right now; skipping quality bar setup rather than " +
				"risk overwriting it.\n")
			return 0
		}
	}
	cur, err := ssQBarInstalled(c, settings)
	if err != nil {
		pyx.PtQFail("quality bar state that raises")
	}

	switch {
	case status:
		word := map[bool]string{true: "installed", false: "not installed"}
		line("\n  Quality Bar Status")
		line("  " + strings.Repeat("=", 40))
		line("    Status line:  " + word[cur.statusline])
		line("    Cache hook:   " + word[cur.hook])
		if cur.statusline && cur.hook {
			line("\n  Quality Bar is fully active.")
		} else {
			var missing []string
			if !cur.statusline {
				missing = append(missing, "status line")
			}
			if !cur.hook {
				missing = append(missing, "cache hook")
			}
			line("\n  Missing: " + strings.Join(missing, ", "))
			line(mcHint(c, "  Run: python3 measure.py setup-quality-bar"))
		}
		line("")
	case uninstall:
		mcQualityBarRemove(c, line, settings, dry)
	default:
		return mcQualityBarInstall(c, line, settings, cur, dry)
	}
	return 0
}

// mcQualityBarRemove is the --uninstall branch.
func mcQualityBarRemove(c *ssCtx, line func(string), settings pyx.JsonObj, dry bool) {
	hooks := pyx.JsonObj{}
	if v, has := pyx.JsonObjGet(settings, "hooks"); has {
		h, isObj := v.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("hooks that is not a dict")
		}
		hooks = ssObjCopy(h)
	}
	removed := 0
	if v, has := pyx.JsonObjGet(hooks, "UserPromptSubmit"); has {
		groups, isList := v.([]any)
		if !isList {
			pyx.PtQFail("UserPromptSubmit that is not a list")
		}
		kept := []any{}
		for _, g := range groups {
			group, isObj := g.(pyx.JsonObj)
			list, isHooks := pyx.PtQGet(group, "hooks", []any{}).([]any)
			if !isObj || !isHooks {
				pyx.PtQFail("hook group of an unusual shape")
			}
			left := []any{}
			for _, h := range list {
				hook, isObj := h.(pyx.JsonObj)
				cmd, isStr := pyx.PtQGet(hook, "command", "").(string)
				if !isObj || !isStr {
					pyx.PtQFail("hook entry of an unusual shape")
				}
				if !strings.Contains(cmd, "quality-cache") {
					left = append(left, hook)
				}
			}
			if len(left) > 0 {
				kept = append(kept, quality.JsonObjSet(ssObjCopy(group), "hooks", left))
			} else {
				removed++
			}
		}
		if len(kept) > 0 {
			hooks = quality.JsonObjSet(hooks, "UserPromptSubmit", kept)
		} else {
			hooks = ssObjDel(hooks, "UserPromptSubmit")
		}
	}
	mine := ssObjCopy(settings)
	sl, isObj := pyx.PtQGet(settings, "statusLine", pyx.JsonObj{}).(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("statusLine that is not a dict")
	}
	if ssStatuslineCmdIsOurs(pyx.PtQGet(sl, "command", "")) {
		mine = ssObjDel(mine, "statusLine")
		removed++
	}
	n := pyx.Itoa64(int64(removed))
	if dry {
		line("\n  [Dry run] Would remove " + n + " quality bar component(s)")
		line("  Run without --dry-run to apply.\n")
		return
	}
	mine = quality.JsonObjSet(mine, "hooks", hooks)
	hint := mcHint(c, "  To re-enable later, run: python3 measure.py setup-quality-bar")
	if !ssMisc2WriteRemovingAs(c, mine, "statusLine", true) {
		c.Warn("[Error] settings.json write was refused; Quality Bar was not removed.\n")
		return
	}
	mcPastWrite(func() { c.writeConfigFlag("quality_bar_disabled", true) })
	line("[Token Optimizer] Quality bar removed. " + n + " component(s) removed.")
	line("  Opt-out is sticky: SessionStart will not auto-restore.")
	line(hint)
}

const mcQualityBarSnippet = "You already have a custom status line configured.\n" +
	"  To integrate quality scoring, add this to your status line script:\n\n" +
	"    // Read context quality score\n" +
	"    const qFile = path.join(%BASE%, 'token-optimizer', 'quality-cache.json');\n" +
	"    let qScore = '';\n" +
	"    if (fs.existsSync(qFile)) {\n" +
	"      try {\n" +
	"        const q = JSON.parse(fs.readFileSync(qFile, 'utf8'));\n" +
	"        const s = q.score;\n" +
	"        if (s < 50) qScore = ' | \\x1b[31mContextQ:' + s + '\\x1b[0m';\n" +
	"        else if (s < 70) qScore = ' | \\x1b[33mContextQ:' + s + '\\x1b[0m';\n" +
	"        else qScore = ' | \\x1b[2mContextQ:' + s + '\\x1b[0m';\n" +
	"      } catch (e) {}\n" +
	"    }\n" +
	"    // Append qScore to your output\n"

// mcRuntimeBase is how the snippet names the runtime directory.
func mcRuntimeBase(c *ssCtx) string {
	if home, _ := platform.UserHome(); home != "" {
		rel, err := filepath.Rel(home, c.env.ClaudeDir)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "os.homedir(), '" + filepath.ToSlash(rel) + "'"
		}
	}
	return pyx.JsonDumps(filepath.ToSlash(c.env.ClaudeDir), true, false)
}

func mcQualityBarInstall(c *ssCtx, line func(string), settings pyx.JsonObj, cur ssQBarState, dry bool) int {
	p, err := ssQBarPlanInstall(c, settings, cur, false)
	if err != nil {
		pyx.PtQFail("quality bar setup that raises")
	}
	var installed, skipped []string
	switch {
	case p.isPlugin && cur.hook:
		skipped = append(skipped, "cache hook (plugin hooks.json; settings.json entry is redundant)")
	case p.isPlugin:
		skipped = append(skipped, "cache hook (plugin hooks.json)")
	case cur.hook:
		skipped = append(skipped, "cache hook")
	default:
		skipped = append(skipped, "cache hook ("+ssWhyScriptInstall+")")
	}
	switch {
	case cur.statusline:
		skipped = append(skipped, "status line")
	case p.warned:
		skipped = append(skipped, "status line (custom detected)")
	default:
		installed = append(installed, "status line")
	}
	warning := ""
	if p.warned {
		warning = strings.Replace(mcQualityBarSnippet, "%BASE%", mcRuntimeBase(c), 1)
	}

	if dry {
		line("\n  [Dry run] Quality Bar preview")
		line("  " + strings.Repeat("=", 40))
		if len(installed) > 0 {
			line("  Would install: " + strings.Join(installed, ", "))
		}
		if len(skipped) > 0 {
			line("  Already installed / skipped: " + strings.Join(skipped, ", "))
		}
		if p.warned {
			line("")
			line("  Note: " + warning)
		}
		line("\n  Run without --dry-run to apply.\n")
		return 0
	}
	if len(installed) == 0 && !p.warned {
		if ssQBarClearDisabled(c) != nil {
			pyx.PtQFail("config.json that does not decode")
		}
		line("[Token Optimizer] Quality bar already fully installed.")
		return 0
	}
	if len(installed) > 0 {
		hint := mcHint(c, "\n  To remove: python3 measure.py setup-quality-bar --uninstall")
		if !ssWriteSettingsUser(c, p.mine) {
			c.Warn("[Error] settings.json write was refused; Quality Bar was not installed.\n")
			return 0
		}
		mcPastWrite(func() { _ = ssQBarClearDisabled(c) })
		line("[Token Optimizer] Quality Bar installed.")
		line("  Components: " + strings.Join(installed, ", "))
		if len(skipped) > 0 {
			line("  Already had: " + strings.Join(skipped, ", "))
		}
		line("\n  What you'll see:")
		line("    Status line:  model | effort | project ████ 43% | ContextQ:74")
		line("    Quality updates every ~2 minutes during active sessions")
		line("    Colors: green (85%+), dim (70-84%), yellow (50-69%), red (<50%)")
		line(hint)
	}
	if p.warned {
		line("")
		line("  " + warning)
		if containsStr(installed, "cache hook") {
			line("  The cache hook is installed. Quality data will be written to:")
			line("    " + filepath.Join(c.env.CacheDir, "quality-cache.json"))
		}
	}
	return 0
}
