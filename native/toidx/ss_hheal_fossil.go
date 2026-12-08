package main

// ss_hheal_fossil.go: the SessionEnd fossil reconcile of ensure-health
// (lifecycle._reconcile_sessionend_fossils 1537-1651 and its print at 5170,
// _rewrite_collect_fossil_hook 1508, _sessionend_cmd_is_flush /
// _sessionend_cmd_is_collect_fossil 892-911, measure.HOOK_COMMAND) and the
// ownership test it acts through (owned_hooks.py: owner, matches_shape,
// is_install_script, _our_interpreter, _token_views, _install_roots,
// SESSION_END_SHAPES, _map_groups, _plugin_provides_stop_flush,
// apply_fossil_reconcile).
//
// Like Python it acts only when there is real work: an entry that is proven
// ours (shipped template or ledger record) or byte-identical to a command
// setup_hook generated, and that is a collect fossil or a surplus Stop flush.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

var ssHHealFlushRe = mustPy(`\bmeasure\.py['"]?\s+session-end-flush\b`, 0)

// ssHHealRiskyCmd hands off where Python's \b / \w / \s may classify a
// character differently.
func ssHHealRiskyCmd(cmd string) {
	if pyUnicodeRisky(cmd) {
		ptQFail("fossil_command_unicode")
	}
}

// ssHHealIsFlush is _sessionend_cmd_is_flush(cmd).
func ssHHealIsFlush(cmd any) bool {
	s, ok := cmd.(string)
	if !ok || s == "" {
		return false
	}
	ssHHealRiskyCmd(s)
	return pySearch(ssHHealFlushRe, s) != nil
}

// ssHHealIsCollectFossil is _sessionend_cmd_is_collect_fossil(cmd).
func ssHHealIsCollectFossil(cmd any) bool {
	s, ok := cmd.(string)
	if !ok || s == "" || ssHHealIsFlush(s) {
		return false
	}
	return pySearch(ssSessionEndCmdRe, s) != nil
}

// ssHHealHookCommand is measure.HOOK_COMMAND (Windows).
func ssHHealHookCommand(c *ssCtx) string {
	if rpScriptGone(c.plan.root, "measure.py") {
		ptQFail(ssWhyScriptInstall)
	}
	if c.interp == "" || !filepath.IsAbs(c.interp) {
		ptQFail("hook_command_interp_unknown")
	}
	return ssQBarShlexQuote(strings.ReplaceAll(c.interp, `\`, "/")) + " " +
		ssQBarShlexQuote(strings.ReplaceAll(ssMeasurePy(c), `\`, "/")) +
		" session-end-flush --trigger end >/dev/null 2>&1"
}

// ---- owned_hooks -----------------------------------------------------------------------

const ssHHealPlaceholderScript = "${CLAUDE_PLUGIN_ROOT}/skills/token-optimizer/scripts/measure.py"

// ssHHealList2Cmdline is subprocess.list2cmdline(args).
func ssHHealList2Cmdline(args ...string) string {
	var b strings.Builder
	for i, arg := range args {
		if i > 0 {
			b.WriteByte(' ')
		}
		quote := arg == "" || strings.ContainsAny(arg, " \t")
		if quote {
			b.WriteByte('"')
		}
		bs := 0
		for _, r := range arg {
			switch r {
			case '\\':
				bs++
			case '"':
				b.WriteString(strings.Repeat(`\`, bs*2))
				bs = 0
				b.WriteString(`\"`)
			default:
				b.WriteString(strings.Repeat(`\`, bs))
				bs = 0
				b.WriteRune(r)
			}
		}
		b.WriteString(strings.Repeat(`\`, bs))
		if quote {
			b.WriteString(strings.Repeat(`\`, bs))
			b.WriteByte('"')
		}
	}
	return b.String()
}

func ssHHealSh(s string) string { return ssQBarShlexQuote(strings.ReplaceAll(s, `\`, "/")) }

// ssHHealSessionEndShapes is owned_hooks.SESSION_END_SHAPES.
var ssHHealSessionEndShapes = []func(py, mp string) string{
	func(py, mp string) string { return "python3 " + mp + " collect --quiet" },
	func(py, mp string) string { return "python3 '" + mp + "' collect --quiet" },
	func(py, mp string) string {
		return "python3 '" + mp + "' collect --quiet && python3 '" + mp + "' dashboard --quiet"
	},
	func(py, mp string) string {
		return ssHHealList2Cmdline(py, mp, "collect", "--quiet") + " && " +
			ssHHealList2Cmdline(py, mp, "dashboard", "--quiet") + " >NUL 2>&1"
	},
	func(py, mp string) string {
		p, m := ssHHealSh(py), ssHHealSh(mp)
		return p + " " + m + " collect --quiet && " + p + " " + m + " dashboard --quiet >/dev/null 2>&1"
	},
	func(py, mp string) string { return "python3 '" + mp + "' session-end-flush --trigger end" },
	func(py, mp string) string {
		return ssHHealSh(py) + " " + ssHHealSh(mp) + " session-end-flush --trigger end >/dev/null 2>&1"
	},
}

// ssHHealPathParts is _path_parts(path) on Windows (lowered).
func ssHHealPathParts(p string) []string {
	text := ssHHealPyLower(strings.ReplaceAll(p, `\`, "/"))
	var out []string
	for _, s := range strings.Split(text, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func ssHHealPartsEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ssHHealAbsolute is owned_hooks._absolute(text) (code-point indexing).
func ssHHealAbsolute(text string) bool {
	rs := []rune(strings.ReplaceAll(text, `\`, "/"))
	return (len(rs) > 0 && rs[0] == '/') || (len(rs) > 2 && rs[1] == ':' && rs[2] == '/')
}

// ssHHealInstallRoots is owned_hooks._install_roots(facade).
func ssHHealInstallRoots(c *ssCtx) []string {
	roots := []string{c.env.claudeDir, filepath.Join(c.env.claudeDir, "token-optimizer"), ssInstallRoot(c), ssInstallRoot(c)}
	if hj := ssFindPluginHooksJSON(c); hj != "" {
		roots = append(roots, filepath.Dir(filepath.Dir(hj)))
	}
	return roots
}

// ssHHealIsInstallScript is owned_hooks.is_install_script(facade, path).
func ssHHealIsInstallScript(c *ssCtx, path string) bool {
	if path == ssHHealPlaceholderScript {
		return true
	}
	if !ssHHealAbsolute(path) {
		return false
	}
	parts := ssHHealPathParts(path)
	if len(parts) < 4 || !ssHHealPartsEq(parts[len(parts)-4:], []string{"skills", "token-optimizer", "scripts", "measure.py"}) {
		return false
	}
	for _, p := range parts {
		if p == "." || p == ".." {
			return false
		}
	}
	head := parts[:len(parts)-4]
	for _, r := range ssHHealInstallRoots(c) {
		if ssHHealPartsEq(head, ssHHealPathParts(r)) {
			return true
		}
	}
	cache := ssHHealPathParts(filepath.Join(c.env.claudeDir, "plugins", "cache"))
	return len(head) == len(cache)+3 && ssHHealPartsEq(head[:len(cache)], cache) && head[len(head)-2] == "token-optimizer"
}

// ssHHealOurInterpreter is owned_hooks._our_interpreter(token).
func ssHHealOurInterpreter(token string) bool {
	if token == "python3" {
		return true
	}
	if !ssHHealAbsolute(token) {
		return false
	}
	parts := ssHHealPathParts(token)
	name := ""
	if len(parts) > 0 {
		name = ssHHealPyLower(parts[len(parts)-1])
	}
	for _, suf := range []string{".exe", "-dbg", "_d", "w"} {
		name = strings.TrimSuffix(name, suf)
	}
	for _, fam := range []string{"python", "pypy"} {
		if !strings.HasPrefix(name, fam) {
			continue
		}
		v := name[len(fam):]
		if fam == "python" && strings.HasPrefix(v, "w") {
			v = v[1:]
		}
		for _, flag := range []string{"d", "t"} {
			if strings.HasSuffix(v, flag) && len(v) > 1 {
				v = v[:len(v)-1]
			}
		}
		for _, r := range v {
			if r >= 0x80 {
				ptQFail("interp_version_unicode") // str.isdigit beyond ASCII
			}
			if !(r >= '0' && r <= '9') && r != '.' {
				return false
			}
		}
		return !strings.Contains(v, "..") && !strings.HasPrefix(v, ".") && !strings.HasSuffix(v, ".")
	}
	return false
}

// ssHHealShlexNonPosix is shlex.split(command, posix=False).
func ssHHealShlexNonPosix(s string) ([]string, bool) {
	isWS := func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' || r == '\n' }
	var out []string
	rs := []rune(s)
	i := 0
	for {
		for i < len(rs) && isWS(rs[i]) {
			i++
		}
		if i >= len(rs) {
			return out, true
		}
		var tok []rune
		if q := rs[i]; q == '\'' || q == '"' {
			tok = append(tok, q)
			i++
			for {
				if i >= len(rs) {
					return nil, false // No closing quotation
				}
				tok = append(tok, rs[i])
				i++
				if tok[len(tok)-1] == q {
					break
				}
			}
		} else {
			for i < len(rs) && !isWS(rs[i]) {
				tok = append(tok, rs[i])
				i++
			}
		}
		out = append(out, string(tok))
	}
}

// ssHHealTokenViews is owned_hooks._token_views(command).
func ssHHealTokenViews(cmd string) [][]string {
	var views [][]string
	if t, err := ptShlexSplit(cmd); err == nil {
		views = append(views, t)
	}
	if t, ok := ssHHealShlexNonPosix(cmd); ok {
		for i, x := range t {
			if rs := []rune(x); len(rs) > 1 && rs[0] == '"' && rs[len(rs)-1] == '"' {
				t[i] = string(rs[1 : len(rs)-1])
			}
		}
		views = append(views, t)
	}
	return views
}

// ssHHealMatchesShape is owned_hooks.matches_shape(facade, command, shapes).
func ssHHealMatchesShape(c *ssCtx, cmd string, shapes []func(py, mp string) string) bool {
	for _, tokens := range ssHHealTokenViews(cmd) {
		for i, tok := range tokens {
			if !strings.HasSuffix(tok, "measure.py") || !ssHHealIsInstallScript(c, tok) {
				continue
			}
			pys := []string{"python3"}
			if i > 0 && tokens[i-1] != "python3" {
				pys = append(pys, tokens[i-1])
			}
			for _, py := range pys {
				if !ssHHealOurInterpreter(py) {
					continue
				}
				for _, shape := range shapes {
					if shape(py, tok) == cmd {
						return true
					}
				}
			}
		}
	}
	return false
}

// ssHHealOwner is owned_hooks.owner(facade, shapes): one pass, the
// Provenance built on first use.
type ssHHealOwner struct {
	c      *ssCtx
	shapes []func(py, mp string) string
	prov   *ssHHealProv
}

func (o *ssHHealOwner) owns(event string, group, hook any) bool {
	x, ok := ssHHealEntryContext(event, group, hook)
	if !ok {
		return false
	}
	if o.prov == nil {
		o.prov = ssHHealNewProv(o.c, ssResolveLoose(ssSettingsPath(o.c)))
	}
	return o.prov.proof(x.cmd, x) != "" || ssHHealMatchesShape(o.c, x.cmd, o.shapes)
}

// ssHHealMapGroups is owned_hooks._map_groups(hooks, event, fn): fn returns
// (hook, keep) with keep=false a drop; a replaced hook is reported by
// replaced=true. Returns the new hooks and (dropped, replaced).
func ssHHealMapGroups(hooks pyObj, event string, fn func(group, hook pyObj) (any, bool, bool)) (pyObj, int, int) {
	groups, isList := ptQGet(hooks, event, nil).([]any)
	if !isList {
		return hooks, 0, 0
	}
	dropped, replaced := 0, 0
	var newGroups []any
	for _, g := range groups {
		grp, isObj := g.(pyObj)
		var entries []any
		ok := false
		if isObj {
			entries, ok = ptQGet(grp, "hooks", nil).([]any)
		}
		if !ok {
			newGroups = append(newGroups, g)
			continue
		}
		var out []any
		same := true
		for _, h := range entries {
			ho, isHook := h.(pyObj)
			if !isHook {
				out = append(out, h)
				continue
			}
			nh, keep, repl := fn(grp, ho)
			if !keep {
				dropped++
				same = false
				continue
			}
			if repl {
				replaced++
				same = false
			}
			out = append(out, nh)
		}
		switch {
		case same:
			newGroups = append(newGroups, g)
		case len(out) > 0:
			newGroups = append(newGroups, pyObjSet(ssObjCopy(grp), "hooks", out))
		}
	}
	if dropped > 0 || replaced > 0 {
		hooks = ssObjCopy(hooks)
		if len(newGroups) > 0 {
			hooks = pyObjSet(hooks, event, newGroups)
		} else {
			hooks = ssObjDel(hooks, event)
		}
	}
	return hooks, dropped, replaced
}

// ssHHealProvidesStopFlush is owned_hooks._plugin_provides_stop_flush.
func ssHHealProvidesStopFlush(c *ssCtx) bool {
	inst, err := ssPluginInstalled(c)
	if err != nil || !inst {
		return false
	}
	var plugin any = pyObj{}
	if path := ssFindPluginHooksJSON(c); path != "" {
		text, err := ssReadText(path)
		if err != nil {
			return false
		}
		v, ok := ssJSONLoads(text)
		if !ok {
			return false
		}
		plugin = v
	}
	d, isObj := plugin.(pyObj)
	if !isObj {
		return false
	}
	hv := ptQGet(d, "hooks", nil)
	if !ptQTruthy(hv) {
		hv = pyObj{}
	}
	hooks, isObj := hv.(pyObj)
	if !isObj {
		return false
	}
	groups, _ := ptQGet(hooks, "Stop", nil).([]any)
	for _, g := range groups {
		grp, isObj := g.(pyObj)
		if !isObj {
			continue
		}
		entries, _ := ptQGet(grp, "hooks", nil).([]any)
		for _, h := range entries {
			if ho, ok := h.(pyObj); ok && ssHHealIsFlush(ptQGet(ho, "command", "")) {
				return true
			}
		}
	}
	return false
}

type ssHHealFossilResult struct{ rewritten, removed, stopRemoved int }

// ssHHealApplyFossil is owned_hooks.apply_fossil_reconcile(facade, settings,
// result): the new settings and whether anything changed.
func ssHHealApplyFossil(c *ssCtx, settings pyObj, res *ssHHealFossilResult) (pyObj, bool) {
	hooks, isObj := ptQGet(settings, "hooks", nil).(pyObj)
	if !isObj {
		return settings, false
	}
	o := &ssHHealOwner{c: c, shapes: ssHHealSessionEndShapes}
	ours := func(event string, group, hook pyObj, shape func(any) bool) bool {
		return shape(ptQGet(hook, "command", "")) && o.owns(event, group, hook)
	}
	hasCurrent := false
	if groups, ok := ptQGet(hooks, "SessionEnd", nil).([]any); ok {
	scan:
		for _, g := range groups {
			grp, isObj := g.(pyObj)
			if !isObj {
				continue
			}
			entries, _ := ptQGet(grp, "hooks", nil).([]any)
			for _, h := range entries {
				if ho, ok := h.(pyObj); ok && ours("SessionEnd", grp, ho, ssHHealIsFlush) {
					hasCurrent = true
					break scan
				}
			}
		}
	}
	hooks, d1, r1 := ssHHealMapGroups(hooks, "SessionEnd", func(group, hook pyObj) (any, bool, bool) {
		if !ours("SessionEnd", group, hook, ssHHealIsCollectFossil) {
			return hook, true, false
		}
		if hasCurrent {
			res.removed++
			return nil, false, false
		}
		res.rewritten++
		hasCurrent = true
		return ssHHealRewriteFossil(c, hook), true, true
	})
	changed := d1 > 0 || r1 > 0
	provides, seen := ssHHealProvidesStopFlush(c), false
	hooks, stopRemoved, _ := ssHHealMapGroups(hooks, "Stop", func(group, hook pyObj) (any, bool, bool) {
		if ours("Stop", group, hook, ssHHealIsCollectFossil) {
			return nil, false, false
		}
		if ours("Stop", group, hook, ssHHealIsFlush) {
			if provides || seen {
				return nil, false, false
			}
			seen = true
		}
		return hook, true, false
	})
	res.stopRemoved += stopRemoved
	if !changed && stopRemoved == 0 {
		return settings, false
	}
	return pyObjSet(ssObjCopy(settings), "hooks", hooks), true
}

// ssHHealRewriteFossil is _rewrite_collect_fossil_hook(hook).
func ssHHealRewriteFossil(c *ssCtx, hook pyObj) pyObj {
	out := ssObjCopy(hook)
	t := ptQGet(hook, "type", nil)
	if !ptQTruthy(t) {
		t = "command"
	}
	out = pyObjSet(out, "type", t)
	out = pyObjSet(out, "command", ssHHealHookCommand(c))
	if !ssObjHas(out, "async") {
		out = append(out, pyKV{"async", true})
	}
	return out
}

// ssHHealSettingsLease is `with _settings_lock() as acquired` (not
// user-initiated): the 75 ms cohort-throttled lease.
func ssHHealSettingsLease(c *ssCtx) (func(), bool) {
	l := newPtLease(filepath.Join(filepath.Dir(ssSettingsPath(c)), ".settings.lease"), 0.075, true)
	if c.dl != nil {
		l.deadline = ptLeaseDeadline(c.dl.remaining)
	}
	if !l.acquire() {
		return func() {}, false
	}
	return l.release, true
}

// ssHHealFossilBackup is the shutil.copy2 backup (OSError ignored).
func ssHHealFossilBackup(c *ssCtx) {
	dir := filepath.Join(c.env.claudeDir, "_backups", "token-optimizer")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	src := ssSettingsPath(c)
	if !ptQExists(src) {
		return
	}
	dst := filepath.Join(dir, "settings.json.pre-fossil-reconcile-"+time.Now().Format("20060102-150405"))
	b, err := os.ReadFile(src)
	if err != nil {
		return
	}
	st, err := os.Stat(src)
	if err != nil {
		return
	}
	if os.WriteFile(dst, b, 0o666) != nil {
		return
	}
	_ = os.Chmod(dst, st.Mode().Perm())
	_ = os.Chtimes(dst, st.ModTime(), st.ModTime())
}

// ssHHealReconcileFossils is _reconcile_sessionend_fossils() plus the
// SessionStart notice printed from its result.
func ssHHealReconcileFossils(c *ssCtx) {
	res := &ssHHealFossilResult{}
	ssHHealReconcileInto(c, res)
	if removed := res.removed + res.stopRemoved; res.rewritten != 0 || removed != 0 {
		c.Warn("  [Token Optimizer] Reconciled SessionEnd fossil hook(s) (rewritten=" + itoa(res.rewritten) +
			", removed=" + itoa(removed) + "). Restart to apply.\n")
	}
}

func ssHHealReconcileInto(c *ssCtx, res *ssHHealFossilResult) {
	v, ok := ssReadSettingsChecked(c)
	if !ok || !ptQTruthy(v) {
		return
	}
	settings, isObj := v.(pyObj)
	if !isObj {
		return // AttributeError: fail_open
	}
	if _, isObj := ptQGet(settings, "hooks", nil).(pyObj); !isObj {
		return
	}
	if _, changed := ssHHealApplyFossil(c, settings, res); !changed {
		return
	}
	// Everything a write could hand off on is decided before the lease.
	ssHHealHookCommand(c)
	ssHHealSettingsKey(ssSettingsPath(c))
	release, acquired := ssHHealSettingsLease(c)
	if !acquired {
		return // write_skipped: the probe's counters stay (and print)
	}
	defer release()
	ssHHealFossilBackup(c)
	fv, readOK := ssReadSettingsChecked(c)
	*res = ssHHealFossilResult{}
	if !readOK || !ptQTruthy(fv) {
		return
	}
	fresh, isObj := fv.(pyObj)
	if !isObj {
		return
	}
	if _, isObj := ptQGet(fresh, "hooks", nil).(pyObj); !isObj {
		return
	}
	before := ssHHealContextsOf(fresh)
	fresh, changed := ssHHealApplyFossil(c, fresh, res)
	if !changed {
		return
	}
	if !ssWriteSettingsLocked(c, fresh, false, nil) {
		return
	}
	ssHHealRecordWritten(c, before, fresh, []string{ssHHealHookCommand(c)}, "sessionend_fossil_reconcile")
}
