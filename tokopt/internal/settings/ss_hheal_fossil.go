package settings

// ss_hheal_fossil.go: the SessionEnd fossil reconcile of ensure-health
// (lifecycle._reconcile_sessionend_fossils 1537-1651 and its print at 5170,
// _sessionend_cmd_is_flush / _sessionend_cmd_is_collect_fossil 892-911) and
// the ownership test it acts through (owned_hooks.py: owner, matches_shape,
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ssHHealFlushRe = pyx.LazyPy(`\bmeasure\.py['"]?\s+session-end-flush\b`, 0)

// ssHHealRiskyCmd hands off where Python's \b / \w / \s may classify a
// character differently.
func ssHHealRiskyCmd(cmd string) {
	if pyx.HookTextUnsure(cmd) {
		pyx.PtQFail("fossil_command_unicode")
	}
}

// ssHHealIsFlush is _sessionend_cmd_is_flush(cmd).
func ssHHealIsFlush(cmd any) bool {
	s, ok := cmd.(string)
	if !ok || s == "" {
		return false
	}
	ssHHealRiskyCmd(s)
	return pyx.ReSearch(ssHHealFlushRe(), s) != nil
}

// ssHHealIsCollectFossil is _sessionend_cmd_is_collect_fossil(cmd).
func ssHHealIsCollectFossil(cmd any) bool {
	s, ok := cmd.(string)
	if !ok || s == "" || ssHHealIsFlush(s) {
		return false
	}
	return pyx.ReSearch(SsSessionEndCmdRe(), s) != nil
}

// ---- owned_hooks -----------------------------------------------------------------------

const ssHHealPlaceholderScript = "${CLAUDE_PLUGIN_ROOT}/skills/token-optimizer/scripts/measure.py"

// SsHHealList2Cmdline is subprocess.list2cmdline(args).
func SsHHealList2Cmdline(args ...string) string {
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

func SsHHealSh(s string) string { return ssQBarShlexQuote(strings.ReplaceAll(s, `\`, "/")) }

// SsHHealSessionEndShapes is owned_hooks.SESSION_END_SHAPES.
var SsHHealSessionEndShapes = []func(py, mp string) string{
	func(py, mp string) string { return "python3 " + mp + " collect --quiet" },
	func(py, mp string) string { return "python3 '" + mp + "' collect --quiet" },
	func(py, mp string) string {
		return "python3 '" + mp + "' collect --quiet && python3 '" + mp + "' dashboard --quiet"
	},
	func(py, mp string) string {
		return SsHHealList2Cmdline(py, mp, "collect", "--quiet") + " && " +
			SsHHealList2Cmdline(py, mp, "dashboard", "--quiet") + " >NUL 2>&1"
	},
	func(py, mp string) string {
		p, m := SsHHealSh(py), SsHHealSh(mp)
		return p + " " + m + " collect --quiet && " + p + " " + m + " dashboard --quiet >/dev/null 2>&1"
	},
	func(py, mp string) string { return "python3 '" + mp + "' session-end-flush --trigger end" },
	func(py, mp string) string {
		return SsHHealSh(py) + " " + SsHHealSh(mp) + " session-end-flush --trigger end >/dev/null 2>&1"
	},
}

// ssHHealPathParts is _path_parts(path) on Windows (lowered).
func ssHHealPathParts(p string) []string {
	text := SsHHealPyLower(strings.ReplaceAll(p, `\`, "/"))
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

// SsHHealInstallRoots is owned_hooks._install_roots(facade).
func SsHHealInstallRoots(c *SsCtx) []string {
	roots := []string{c.Env.ClaudeDir, filepath.Join(c.Env.ClaudeDir, "token-optimizer"), ssInstallRoot(c), ssInstallRoot(c)}
	if hj := ssFindPluginHooksJSON(c); hj != "" {
		roots = append(roots, filepath.Dir(filepath.Dir(hj)))
	}
	return roots
}

// ssHHealIsInstallScript is owned_hooks.is_install_script(facade, path).
func ssHHealIsInstallScript(c *SsCtx, path string) bool {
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
	for _, r := range SsHHealInstallRoots(c) {
		if ssHHealPartsEq(head, ssHHealPathParts(r)) {
			return true
		}
	}
	cache := ssHHealPathParts(filepath.Join(c.Env.ClaudeDir, "plugins", "cache"))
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
		name = SsHHealPyLower(parts[len(parts)-1])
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
				pyx.PtQFail("interp_version_unicode") // str.isdigit beyond ASCII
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
	if t, err := PtShlexSplit(cmd); err == nil {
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
func ssHHealMatchesShape(c *SsCtx, cmd string, shapes []func(py, mp string) string) bool {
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

// SsHHealOwner is owned_hooks.owner(facade, shapes): one pass, the
// Provenance built on first use.
type SsHHealOwner struct {
	C      *SsCtx
	Shapes []func(py, mp string) string
	prov   *ssHHealProv
}

func (o *SsHHealOwner) Owns(event string, group, hook any) bool {
	x, ok := SsHHealEntryContext(event, group, hook)
	if !ok {
		return false
	}
	if o.prov == nil {
		o.prov = SsHHealNewProv(o.C, SsResolveLoose(SsSettingsPath(o.C)))
	}
	return o.prov.proof(x.Cmd, x) != "" || ssHHealMatchesShape(o.C, x.Cmd, o.Shapes)
}

// SsHHealMapGroups is owned_hooks._map_groups(hooks, event, fn): fn returns
// (hook, keep) with keep=false a drop; a replaced hook is reported by
// replaced=true. Returns the new hooks and (dropped, replaced).
func SsHHealMapGroups(hooks pyx.JsonObj, event string, fn func(group, hook pyx.JsonObj) (any, bool, bool)) (pyx.JsonObj, int, int) {
	groups, isList := pyx.PtQGet(hooks, event, nil).([]any)
	if !isList {
		return hooks, 0, 0
	}
	dropped, replaced := 0, 0
	var newGroups []any
	for _, g := range groups {
		grp, isObj := g.(pyx.JsonObj)
		var entries []any
		ok := false
		if isObj {
			entries, ok = pyx.PtQGet(grp, "hooks", nil).([]any)
		}
		if !ok {
			newGroups = append(newGroups, g)
			continue
		}
		var out []any
		same := true
		for _, h := range entries {
			ho, isHook := h.(pyx.JsonObj)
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
			newGroups = append(newGroups, quality.JsonObjSet(SsObjCopy(grp), "hooks", out))
		}
	}
	if dropped > 0 || replaced > 0 {
		hooks = SsObjCopy(hooks)
		if len(newGroups) > 0 {
			hooks = quality.JsonObjSet(hooks, event, newGroups)
		} else {
			hooks = SsObjDel(hooks, event)
		}
	}
	return hooks, dropped, replaced
}

// ssHHealProvidesStopFlush is owned_hooks._plugin_provides_stop_flush.
func ssHHealProvidesStopFlush(c *SsCtx) bool {
	inst, err := SsPluginInstalled(c)
	if err != nil || !inst {
		return false
	}
	var plugin any = pyx.JsonObj{}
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
	d, isObj := plugin.(pyx.JsonObj)
	if !isObj {
		return false
	}
	hv := pyx.PtQGet(d, "hooks", nil)
	if !pyx.PtQTruthy(hv) {
		hv = pyx.JsonObj{}
	}
	hooks, isObj := hv.(pyx.JsonObj)
	if !isObj {
		return false
	}
	groups, _ := pyx.PtQGet(hooks, "Stop", nil).([]any)
	for _, g := range groups {
		grp, isObj := g.(pyx.JsonObj)
		if !isObj {
			continue
		}
		entries, _ := pyx.PtQGet(grp, "hooks", nil).([]any)
		for _, h := range entries {
			if ho, ok := h.(pyx.JsonObj); ok && ssHHealIsFlush(pyx.PtQGet(ho, "command", "")) {
				return true
			}
		}
	}
	return false
}

type SsHHealFossilResult struct{ Removed, stopRemoved int }

// SsHHealApplyFossil is owned_hooks.apply_fossil_reconcile(facade, settings,
// result): the new settings and whether anything changed. Unlike Python it
// only removes: script installs are dropped, so no hook is rewritten.
func SsHHealApplyFossil(c *SsCtx, settings pyx.JsonObj, res *SsHHealFossilResult) (pyx.JsonObj, bool) {
	hooks, isObj := pyx.PtQGet(settings, "hooks", nil).(pyx.JsonObj)
	if !isObj {
		return settings, false
	}
	o := &SsHHealOwner{C: c, Shapes: SsHHealSessionEndShapes}
	ours := func(event string, group, hook pyx.JsonObj, shape func(any) bool) bool {
		return shape(pyx.PtQGet(hook, "command", "")) && o.Owns(event, group, hook)
	}
	hooks, dropped, _ := SsHHealMapGroups(hooks, "SessionEnd", func(group, hook pyx.JsonObj) (any, bool, bool) {
		if !ours("SessionEnd", group, hook, ssHHealIsCollectFossil) {
			return hook, true, false
		}
		res.Removed++
		return nil, false, false
	})
	provides, seen := ssHHealProvidesStopFlush(c), false
	hooks, stopRemoved, _ := SsHHealMapGroups(hooks, "Stop", func(group, hook pyx.JsonObj) (any, bool, bool) {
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
	if dropped == 0 && stopRemoved == 0 {
		return settings, false
	}
	return quality.JsonObjSet(SsObjCopy(settings), "hooks", hooks), true
}

// ssHHealSettingsLease is `with _settings_lock() as acquired` (not
// user-initiated): the 75 ms cohort-throttled lease.
func ssHHealSettingsLease(c *SsCtx) (func(), bool) {
	l := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(SsSettingsPath(c)), ".settings.lease"), 0.075, true)
	if c.Dl != nil {
		l.Deadline = platform.PtLeaseDeadline(c.Dl.Remaining)
	}
	if !l.Acquire() {
		return func() {}, false
	}
	return l.Release, true
}

// ssHHealFossilBackup is the shutil.copy2 backup (OSError ignored).
func ssHHealFossilBackup(c *SsCtx) {
	dir := filepath.Join(c.Env.ClaudeDir, "_backups", "token-optimizer")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	src := SsSettingsPath(c)
	if !quality.PtQExists(src) {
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
func ssHHealReconcileFossils(c *SsCtx) {
	res := &SsHHealFossilResult{}
	ssHHealReconcileInto(c, res)
	if removed := res.Removed + res.stopRemoved; removed != 0 {
		c.Warn("  [Token Optimizer] Removed SessionEnd fossil hook(s) (removed=" + pyx.Itoa(removed) +
			"). Restart to apply.\n")
	}
}

func ssHHealReconcileInto(c *SsCtx, res *SsHHealFossilResult) {
	v, ok := SsReadSettingsChecked(c)
	if !ok || !pyx.PtQTruthy(v) {
		return
	}
	settings, isObj := v.(pyx.JsonObj)
	if !isObj {
		return // AttributeError: fail_open
	}
	if _, isObj := pyx.PtQGet(settings, "hooks", nil).(pyx.JsonObj); !isObj {
		return
	}
	if _, changed := SsHHealApplyFossil(c, settings, res); !changed {
		return
	}
	// Everything a write could hand off on is decided before the lease.
	ssHHealSettingsKey(SsSettingsPath(c))
	release, acquired := ssHHealSettingsLease(c)
	if !acquired {
		return // write_skipped: the probe's counters stay (and print)
	}
	defer release()
	ssHHealFossilBackup(c)
	fv, readOK := SsReadSettingsChecked(c)
	*res = SsHHealFossilResult{}
	if !readOK || !pyx.PtQTruthy(fv) {
		return
	}
	fresh, isObj := fv.(pyx.JsonObj)
	if !isObj {
		return
	}
	if _, isObj := pyx.PtQGet(fresh, "hooks", nil).(pyx.JsonObj); !isObj {
		return
	}
	if fresh, changed := SsHHealApplyFossil(c, fresh, res); changed {
		SsWriteSettingsLocked(c, fresh, false, nil)
	}
}
