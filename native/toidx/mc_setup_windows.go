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
)

// mcHint is _hint(text): the command line spelled for this install.
func mcHint(c *ssCtx, s string) string {
	return strings.ReplaceAll(s, "python3 measure.py", ssDmnMeasureCLI(c))
}

// mcPastWrite runs a step that follows a settings write: a value this port
// cannot judge skips the step, because handing off would be too late.
func mcPastWrite(step func()) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ptQUnsure); !ok {
				panic(r)
			}
		}
	}()
	step()
}

// mcSettingsForWrite is _read_settings_for_write(allow_missing=True).
func mcSettingsForWrite(c *ssCtx) (pyObj, bool) {
	path := ssSettingsPath(c)
	if ptQExists(path) {
		return ssSettingsReadForWrite(c)
	}
	ssSettingsState.snapshot = &ssSettingsSnapshot{path: ssResolveLoose(path), base: pyObj{}}
	return pyObj{}, true
}

// ---- daemon-consent -----------------------------------------------------------

func runDaemonConsent(args []string) (code int) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			code = avNoPort(u.why) // only --get reads JSON: nothing is written
		}
	}()
	snap, ok := ptSnapshotDir()
	if !ok {
		return avNoPort("a snapshot directory that does not resolve")
	}
	out := ptTextStdout(os.Stdout)
	line := func(s string) { _, _ = io.WriteString(out, s+"\n") }
	path := filepath.Join(snap, "daemon-consent.json")
	if containsStr(args, "--get") {
		f := ptQReadJSON(path, false)
		switch f.state {
		case ptQFileOK:
			if o, isObj := f.v.(pyObj); isObj {
				line(pyDumps(o, true, false))
				return 0
			}
		case ptQFileBadUTF8: // not caught: Python tracebacks (UnicodeDecodeError)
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
		value := ptQLower(pyStrip(args[i+1]))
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
			line("[Error] --set requires yes|no|unset, got " + pyReprStr(value))
			return 1
		}
		record := pyDumps(pyObj{{"prompted", true}, {"consent", consent},
			{"ts", ptPyNowISO(time.Now())}, {"platform", "Windows"}}, true, false)
		tmp := filepath.Join(snap, "daemon-consent.json.tmp")
		err := os.MkdirAll(snap, 0o777)
		if err == nil {
			err = os.WriteFile(tmp, []byte(record+"\r\n"), 0o666) // write_text: text mode
		}
		if err == nil {
			err = os.Rename(tmp, path)
		}
		if err != nil {
			line("[Error] Could not write consent file: " + err.Error())
			return 1
		}
		line(record)
		return 0
	}
	line(mcCmdText(exFindPluginRoot(), "Usage: measure.py daemon-consent --get | --set yes|no|unset"))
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
	var settings pyObj
	if status { // _read_settings_json: anything unreadable is {}
		v, _ := ssReadSettingsChecked(c)
		settings, _ = v.(pyObj)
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
		ptQFail("quality bar state that raises")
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
func mcQualityBarRemove(c *ssCtx, line func(string), settings pyObj, dry bool) {
	hooks := pyObj{}
	if v, has := pyObjGet(settings, "hooks"); has {
		h, isObj := v.(pyObj)
		if !isObj {
			ptQFail("hooks that is not a dict")
		}
		hooks = ssObjCopy(h)
	}
	removed := 0
	if v, has := pyObjGet(hooks, "UserPromptSubmit"); has {
		groups, isList := v.([]any)
		if !isList {
			ptQFail("UserPromptSubmit that is not a list")
		}
		kept := []any{}
		for _, g := range groups {
			group, isObj := g.(pyObj)
			list, isHooks := ptQGet(group, "hooks", []any{}).([]any)
			if !isObj || !isHooks {
				ptQFail("hook group of an unusual shape")
			}
			left := []any{}
			for _, h := range list {
				hook, isObj := h.(pyObj)
				cmd, isStr := ptQGet(hook, "command", "").(string)
				if !isObj || !isStr {
					ptQFail("hook entry of an unusual shape")
				}
				if !strings.Contains(cmd, "quality-cache") {
					left = append(left, hook)
				}
			}
			if len(left) > 0 {
				kept = append(kept, pyObjSet(ssObjCopy(group), "hooks", left))
			} else {
				removed++
			}
		}
		if len(kept) > 0 {
			hooks = pyObjSet(hooks, "UserPromptSubmit", kept)
		} else {
			hooks = ssObjDel(hooks, "UserPromptSubmit")
		}
	}
	mine := ssObjCopy(settings)
	sl, isObj := ptQGet(settings, "statusLine", pyObj{}).(pyObj)
	if !isObj {
		ptQFail("statusLine that is not a dict")
	}
	if ssStatuslineCmdIsOurs(ptQGet(sl, "command", "")) {
		mine = ssObjDel(mine, "statusLine")
		removed++
	}
	n := itoa64(int64(removed))
	if dry {
		line("\n  [Dry run] Would remove " + n + " quality bar component(s)")
		line("  Run without --dry-run to apply.\n")
		return
	}
	mine = pyObjSet(mine, "hooks", hooks)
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
	if home := pyHome(); home != "" {
		rel, err := filepath.Rel(home, c.env.claudeDir)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "os.homedir(), '" + filepath.ToSlash(rel) + "'"
		}
	}
	return pyDumps(filepath.ToSlash(c.env.claudeDir), true, false)
}

func mcQualityBarInstall(c *ssCtx, line func(string), settings pyObj, cur ssQBarState, dry bool) int {
	p, err := ssQBarPlanInstall(c, settings, cur, false)
	if err != nil {
		ptQFail("quality bar setup that raises")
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
		installed = append(installed, "cache hook")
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
			ptQFail("config.json that does not decode")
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
		if p.installedHook {
			mcPastWrite(func() { ssQBarRecordWritten(c, p.rec) })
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
			line("    " + filepath.Join(c.env.cacheDir, "quality-cache.json"))
		}
	}
	return 0
}
