package settings

// ss_settings_hooks.go: the hook and statusLine passes over settings.json that
// ensure-health runs (lifecycle.py unless noted):
//
//	_hook_command_identity (1900), _find_plugin_hooks_json (1849),
//	_resolve_hook_command (1858), _cleanup_duplicate_plugin_hooks_from_settings (2025)
//	_reconcile_sessionend_fossils (1532) probe        -> hand-off when there is work
//	_fix_stale_settings_paths (2872)                   -> hand-off when a root is rewritten
//	_stable_marketplace_script_path (2810), _get_statusline_path (2846)
//	_migrate_statusline_to_stable_path (2959), _statusline_js_in_command (3024),
//	_statusline_cmd_is_ours (3036), _heal_dangling_statusline (3068)
//	_fix_malformed_hook_commands (3212) = hook_heal.heal_settings with
//	hook_provenance.Provenance (ledger, verdicts, finish)  -> hand-off on any write

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2/v2"
)

// ---- hook identity --------------------------------------------------------------

var (
	ssResolverRe   = pyx.LazyPy(`D="\$\(ls -d [^()]*\)"`, 0)
	ssPyNameRe     = pyx.LazyPy(`([\w.-]+\.py)`, 0)
	ssDoorRe       = pyx.LazyPy(`(?:\$X" hook --root "\$D"|(?:/hooks/python-launcher\.sh"|\$L") "[^"]*/hooks/run\.py") +([^;]*)`, 0)
	ssCosmeticFlag = map[string]bool{"--quiet": true, "-q": true, "--warn": true, "--verbose": true, "-v": true}
	ssShellNoise   = map[string]bool{"2>/dev/null": true, "||": true, "true": true, "&&": true, "|": true,
		"sort": true, "tail": true, "-V": true, "-1": true, "-n": true, "head": true}
	ssNonPyLead = map[string]bool{"test": true, "-f": true, "&&": true, "||": true, "true": true,
		"python3": true, "python": true, "bash": true, "-c": true}
)

func ssRuneHead(s string, n int) string { return pyx.RuneSlice(s, 0, n) }

// ssWinPathName is PureWindowsPath(s).name for a token ending in ".py".
func ssWinPathName(s string) string {
	if strings.HasPrefix(s, `\\`) || strings.HasPrefix(s, "//") || strings.HasPrefix(s, `\/`) || strings.HasPrefix(s, `/\`) {
		// UNC: \\server\share is the anchor and has no name of its own.
		parts := strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' })
		if len(parts) < 3 {
			return ""
		}
		return parts[len(parts)-1]
	}
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= 'a' && s[0] <= 'z')) {
		s = s[2:]
	}
	return s[strings.LastIndexAny(s, `/\`)+1:]
}

func ssIdentityJoin(script, subcmd, mode string) string {
	switch {
	case subcmd != "" && mode != "":
		return script + ":" + subcmd + ":" + mode
	case subcmd != "":
		return script + ":" + subcmd
	case mode != "":
		return script + ":" + mode
	}
	return script
}

// SsHookCommandIdentity is _hook_command_identity(cmd) for a str.
func SsHookCommandIdentity(cmd string) string {
	if cmd == "" {
		return ""
	}
	if pyx.HookTextUnsure(cmd) {
		pyx.Fail("hook_identity_unicode")
	}
	// A hooks.json verb has the identity of the script it replaced, so an old
	// settings.json copy and the current line are still one hook.
	cmd = platform.HookCmdLegacy(cmd)
	if strings.Contains(cmd, `D="$(ls -d `) {
		cmd = pyx.ReSub(ssResolverRe(), cmd, func(*regexp2.Match) string { return `D=""` }, 0)
	}
	// A hooks.json command names its handler after the front door (tokopt hook,
	// or run.py in older releases); the shell text around it is not identity.
	if m := pyx.ReSearch(ssDoorRe(), cmd); m != nil {
		cmd, _, _, _ = pyx.PyreGroup(m, 1)
	}
	if strings.Contains(cmd, "$(") || strings.Contains(cmd, "`") {
		if m := pyx.ReSearch(ssPyNameRe(), cmd); m != nil {
			script, _, _, _ := pyx.PyreGroup(m, 1)
			rs := []rune(cmd)
			cut := -1
			for i, r := range rs {
				if r == ')' || r == '`' {
					cut = i
				}
			}
			after := ""
			if cut >= 0 && cut+1 < len(rs) {
				after = string(rs[cut+1:])
			}
			var clean []string
			for _, t := range pyx.SplitSpace(after) {
				if !ssCosmeticFlag[t] && !ssShellNoise[t] && !strings.HasPrefix(t, "2>") {
					clean = append(clean, t)
				}
			}
			subcmd, mode := "", ""
			for _, t := range clean {
				if !strings.HasPrefix(t, "-") {
					subcmd = t
					break
				}
			}
			for _, t := range clean {
				if strings.HasPrefix(t, "-") && !ssCosmeticFlag[t] {
					mode = t
					break
				}
			}
			return ssIdentityJoin(script, subcmd, mode)
		}
	}
	tokens, err := PtShlexSplit(cmd)
	if err != nil {
		return ssRuneHead(cmd, 80)
	}
	for len(tokens) > 0 {
		t := tokens[len(tokens)-1]
		if t != "||" && t != "true" && t != "&&" {
			break
		}
		tokens = tokens[:len(tokens)-1]
	}
	pyIdx := -1
	for i, t := range tokens {
		if strings.HasSuffix(t, ".py") {
			pyIdx = i
		}
	}
	if pyIdx < 0 {
		for i, t := range tokens {
			if ssNonPyLead[t] {
				continue
			}
			next := ""
			if i+1 < len(tokens) {
				next = tokens[i+1]
			}
			if t == "echo" && next != "" {
				first := ""
				if f := pyx.SplitSpace(next); len(f) > 0 {
					first = f[0]
				}
				return "echo:" + ssRuneHead(first, 20)
			}
			return t + ":" + ssRuneHead(next, 20)
		}
		return ssRuneHead(cmd, 80)
	}
	script := ssWinPathName(tokens[pyIdx])
	tail := tokens[pyIdx+1:]
	if len(tail) == 0 {
		return script
	}
	subcmd, mode := "", ""
	for _, t := range tail {
		if !strings.HasPrefix(t, "-") {
			subcmd = t
			break
		}
	}
	for _, t := range tail {
		if strings.HasPrefix(t, "-") && !ssCosmeticFlag[t] {
			mode = t
			break
		}
	}
	return ssIdentityJoin(script, subcmd, mode)
}

// ssIdentityOf is _hook_command_identity(h.get("command", "")) for any value.
func ssIdentityOf(v any) string {
	if !pyx.PtQTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		pyx.Fail("hook_identity_non_str_command")
	}
	return SsHookCommandIdentity(s)
}

// ---- plugin hooks.json -------------------------------------------------------------

// ssFindPluginHooksJSON is _find_plugin_hooks_json ("" = None): RUNTIME_DIR
// (= CLAUDE_DIR on a local host) /token-optimizer/hooks/hooks.json, then
// <resolved measure.py>.parents[3]/hooks/hooks.json.
func ssFindPluginHooksJSON(c *SsCtx) string {
	for _, p := range []string{
		filepath.Join(c.Env.ClaudeDir, "token-optimizer", "hooks", "hooks.json"),
		filepath.Join(ssInstallRoot(c), "hooks", "hooks.json"),
	} {
		if quality.PtQExists(p) {
			return p
		}
	}
	return ""
}

// ssInstallRoot is Path(measure.__file__).resolve().parents[3].
func ssInstallRoot(c *SsCtx) string {
	p := SsMeasurePy(c)
	for i := 0; i < 4; i++ {
		p = filepath.Dir(p)
	}
	return p
}

// ssResolveHookCommand is _resolve_hook_command(t, root) on Windows.
func ssResolveHookCommand(t, root string) string {
	if t == "" {
		return t
	}
	root = strings.ReplaceAll(root, `\`, "/")
	t = strings.ReplaceAll(t, "${CLAUDE_PLUGIN_ROOT}", root)
	return strings.ReplaceAll(t, "$CLAUDE_PLUGIN_ROOT", root)
}

// ssPyExc is an exception that escapes to an ensure-health block's handler.
type ssPyExc struct{ msg string }

func (e ssPyExc) Error() string { return e.msg }

func ssNoAttr(v any, attr string) error {
	return ssPyExc{"'" + ssPyTypeName(v) + "' object has no attribute '" + attr + "'"}
}

// ssIterHooks is `for h in group.get("hooks", [])`: dict entries only (a str
// or dict yields no dict); a value that is not iterable raises.
func ssIterHooks(v any) ([]any, error) {
	switch x := v.(type) {
	case []any:
		return x, nil
	case string, pyx.Dict:
		return nil, nil
	}
	return nil, ssPyExc{"'" + ssPyTypeName(v) + "' object is not iterable"}
}

func ssDupKey(event, matcher, ident string) string {
	return event + "\x00" + matcher + "\x00" + ident
}

// ssCleanupDuplicatePluginHooks is
// _cleanup_duplicate_plugin_hooks_from_settings(dry_run=False): the number
// removed, or the exception that escapes it.
func ssCleanupDuplicatePluginHooks(c *SsCtx) (int, error) {
	installed, err := SsPluginInstalled(c)
	if err != nil {
		return 0, err
	}
	if !installed {
		return 0, nil
	}
	hj := ssFindPluginHooksJSON(c)
	if hj == "" {
		return 0, nil
	}
	text, err := ssReadText(hj)
	if err == errSsTextDecode {
		return 0, ssPyExc{"'utf-8' codec can't decode hooks.json"}
	}
	if err != nil {
		return 0, nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return 0, nil
	}
	ph, isObj := v.(pyx.Dict)
	if !isObj {
		return 0, ssNoAttr(v, "get")
	}
	desired := pyx.DictGetOr(ph, "hooks", pyx.Dict{})
	if !pyx.PtQTruthy(desired) {
		return 0, nil
	}
	dd, isObj := desired.(pyx.Dict)
	if !isObj {
		return 0, ssNoAttr(desired, "items")
	}
	ids := map[string]bool{}
	for _, ev := range dd {
		groups, isList := ev.V.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyx.Dict)
			if !isObj {
				continue
			}
			matcher, isStr := pyx.DictGetOr(grp, "matcher", "").(string)
			if !isStr {
				pyx.Fail("plugin_hook_matcher_non_str")
			}
			hs, err := ssIterHooks(pyx.DictGetOr(grp, "hooks", []any{}))
			if err != nil {
				return 0, err
			}
			for _, h := range hs {
				ho, isObj := h.(pyx.Dict)
				if !isObj {
					continue
				}
				if id := ssIdentityOf(platform.HookCommand(ho, "")); id != "" {
					ids[ssDupKey(ev.K, matcher, id)] = true
				}
			}
		}
	}
	if len(ids) == 0 {
		return 0, nil
	}
	current, ok := SsSettingsReadForWrite(c)
	if !ok {
		current = pyx.Dict{}
	}
	ch := pyx.DictGetOr(current, "hooks", nil)
	if !pyx.PtQTruthy(ch) {
		return 0, nil
	}
	chd, isObj := ch.(pyx.Dict)
	if !isObj {
		return 0, ssNoAttr(ch, "items")
	}
	removed := 0
	newHooks := pyx.Dict{}
	for _, ev := range chd {
		groups, isList := ev.V.([]any)
		if !isList {
			newHooks = append(newHooks, ev)
			continue
		}
		var newGroups []any
		for _, g := range groups {
			grp, isObj := g.(pyx.Dict)
			if !isObj {
				newGroups = append(newGroups, g)
				continue
			}
			mv := pyx.DictGetOr(grp, "matcher", "")
			matcher, isStr := mv.(string)
			list, isList := pyx.DictGetOr(grp, "hooks", []any{}).([]any)
			if !isList {
				newGroups = append(newGroups, g)
				continue
			}
			kept := make([]any, 0, len(list))
			for _, h := range list {
				ho, isObj := h.(pyx.Dict)
				if !isObj {
					kept = append(kept, h)
					continue
				}
				id := ssIdentityOf(pyx.DictGetOr(ho, "command", ""))
				if id != "" {
					// Python hashes (event, matcher, identity) only for a hook that has an identity.
					switch mv.(type) {
					case []any, pyx.Dict:
						return 0, ssPyExc{"unhashable type: '" + ssPyTypeName(mv) + "'"}
					}
				}
				if id != "" && isStr && ids[ssDupKey(ev.K, matcher, id)] {
					removed++
					continue
				}
				kept = append(kept, h)
			}
			if len(kept) > 0 {
				newGroups = append(newGroups, quality.JsonObjSet(SsObjCopy(grp), "hooks", kept))
			}
		}
		if len(newGroups) > 0 {
			newHooks = append(newHooks, pyx.DictItem{K: ev.K, V: newGroups})
		}
	}
	if removed == 0 {
		return 0, nil
	}
	if !SsWriteSettingsAtomic(c, quality.JsonObjSet(SsObjCopy(current), "hooks", newHooks)) {
		return 0, nil
	}
	return removed, nil
}

// ---- SessionEnd fossil probe -----------------------------------------------------------

var SsSessionEndCmdRe = pyx.LazyPy(`\bmeasure\.py['"]?\s+(?:collect|session-end-flush)(?![\w-])`, 0)

// ssFossilProbe is _reconcile_sessionend_fossils() and its SessionStart
// notice (ss_hheal_fossil.go): it acts only on proven fossil work.
func ssFossilProbe(c *SsCtx) { ssHHealReconcileFossils(c) }

// ---- stale plugin paths ----------------------------------------------------------------

var ssStaleRootRe = pyx.LazyPy(`((?:[A-Za-z]:)?/[^"'\\]+/plugins/cache/[^/]+/token-optimizer/[^/]+)`, 0)

// ssFixStaleSettingsPaths is _fix_stale_settings_paths (Windows branch); the
// rewrite, its write and hook_provenance.record_rewrites are in
// ss_hheal_malformed.go.
func ssFixStaleSettingsPaths(c *SsCtx) int {
	if !SsIsRunningFromPluginCache(c) {
		return 0
	}
	settings, ok := SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return 0
	}
	text := pyx.Dumps(settings, true, false)
	current := strings.ReplaceAll(ssInstallRoot(c), `\`, "/")
	norm := strings.ReplaceAll(text, `\\`, "/")
	if !strings.Contains(norm, "/plugins/cache/") || !strings.Contains(norm, "token-optimizer") {
		return 0
	}
	return ssHHealStaleRewrite(c, settings, text, norm, current)
}

// ---- statusLine ----------------------------------------------------------------------------

var (
	ssStatuslineJSRe   = pyx.LazyPy(`(['"])([^'"]*statusline\.js)\1|([^\s'"]*statusline\.js)`, 0)
	ssStatuslineSplit  = pyx.LazyPy(`[\\/]`, 0)
	ssStatuslineMigrRe = pyx.LazyPy(`(?:[A-Za-z]:)?/[^"'\\]+/plugins/cache/[^/]+/token-optimizer/[^"'\\]*statusline\.js`, 0)
)

// SsStatuslineJSInCommand is _statusline_js_in_command: rune offsets.
func SsStatuslineJSInCommand(cmd string) (start, end int, path string, ok bool) {
	if pyx.HookTextUnsure(cmd) {
		pyx.Fail("statusline_cmd_unicode")
	}
	m := pyx.ReSearch(ssStatuslineJSRe(), cmd)
	if m == nil {
		return 0, 0, "", false
	}
	if s, a, b, ok := pyx.PyreGroup(m, 2); ok {
		return a, b, s, true
	}
	s, a, b, _ := pyx.PyreGroup(m, 3)
	return a, b, s, true
}

// SsStatuslineCmdIsOurs is _statusline_cmd_is_ours.
func SsStatuslineCmdIsOurs(v any) bool {
	cmd, ok := v.(string)
	if !ok || !strings.Contains(cmd, "statusline.js") || !strings.Contains(cmd, "token-optimizer") {
		return false
	}
	_, _, p, found := SsStatuslineJSInCommand(cmd)
	if !found {
		return true
	}
	var parts []string
	for _, s := range pyx.ReSplit(ssStatuslineSplit(), SsPyLower(p)) {
		if s != "" {
			parts = append(parts, s)
		}
	}
	n := len(parts)
	if n < 2 || parts[n-1] != "statusline.js" {
		return false
	}
	if parts[n-2] == "token-optimizer" {
		return true
	}
	return n >= 3 && parts[n-2] == "scripts" && parts[n-3] == "token-optimizer"
}

// ssIsRelativeTo is PureWindowsPath.is_relative_to (case-insensitive parts).
func ssIsRelativeTo(p, base string) bool {
	lp, lb := strings.ToLower(p), strings.TrimRight(strings.ToLower(base), `\`)
	return lp == lb || strings.HasPrefix(lp, lb+`\`)
}

// ssStableMarketplaceScriptPath is _stable_marketplace_script_path ("" = None).
func ssStableMarketplaceScriptPath(c *SsCtx, name string) string {
	parts := strings.Split(SsMeasurePy(c), `\`)
	idx := -1
	for i, p := range parts {
		if p == "cache" && i > 0 {
			idx = i
		}
	}
	if idx < 0 || idx+1 >= len(parts) {
		return ""
	}
	market := parts[idx+1]
	baseRaw := filepath.Join(c.Env.ClaudeDir, "plugins", "marketplaces")
	if !quality.PtQExists(baseRaw) {
		return "" // the strict resolve of a candidate under it raises
	}
	base := SsResolveLoose(baseRaw)
	cand := filepath.Join(base, market, "skills", "token-optimizer", "scripts", name)
	if !quality.PtQExists(cand) {
		return ""
	}
	resolved, ok := platform.ResolveExisting(cand)
	if !ok {
		pyx.Fail("stable_script_resolve")
	}
	if !platform.IsFileFollow(resolved) || !ssIsRelativeTo(resolved, base) {
		return ""
	}
	return resolved
}

// SsGetStatuslinePath is _get_statusline_path.
func SsGetStatuslinePath(c *SsCtx) string {
	if SsIsRunningFromPluginCache(c) {
		if s := ssStableMarketplaceScriptPath(c, "statusline.js"); s != "" {
			return s
		}
	}
	return filepath.Join(filepath.Dir(SsMeasurePy(c)), "statusline.js")
}

// ssMigrateStatuslineToStable is _migrate_statusline_to_stable_path: (did
// it write, the exception that escapes it).
func ssMigrateStatuslineToStable(c *SsCtx) (bool, error) {
	if !SsIsRunningFromPluginCache(c) {
		return false, nil
	}
	stable := ssStableMarketplaceScriptPath(c, "statusline.js")
	if stable == "" {
		return false, nil
	}
	settings, ok := SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return false, nil
	}
	slv := pyx.DictGetOr(settings, "statusLine", nil)
	if !pyx.PtQTruthy(slv) {
		slv = pyx.Dict{}
	}
	sl, isObj := slv.(pyx.Dict)
	if !isObj {
		return false, ssNoAttr(slv, "get")
	}
	cv := pyx.DictGetOr(sl, "command", "")
	cmd, isStr := cv.(string)
	if !isStr {
		switch cv.(type) {
		case []any, pyx.Dict, nil:
			return false, nil // falsy, or `in` on a container: no match
		}
		if !pyx.PtQTruthy(cv) {
			return false, nil
		}
		return false, ssPyExc{"argument of type '" + ssPyTypeName(cv) + "' is not iterable"}
	}
	if cmd == "" || !strings.Contains(cmd, "statusline.js") || !strings.Contains(cmd, "token-optimizer") {
		return false, nil
	}
	if pyx.HookTextUnsure(cmd) {
		pyx.Fail("statusline_cmd_unicode")
	}
	m := pyx.ReSearch(ssStatuslineMigrRe(), strings.ReplaceAll(cmd, `\`, "/"))
	if m == nil {
		return false, nil
	}
	rs := []rune(cmd)
	old := string(rs[m.RuneIndex : m.RuneIndex+m.RuneLength])
	if old == stable {
		return false, nil
	}
	var newCmd string
	if strings.Contains(cmd, `\`) {
		newCmd = string(rs[:m.RuneIndex]) + stable + string(rs[m.RuneIndex+m.RuneLength:])
	} else {
		newCmd = strings.ReplaceAll(cmd, old, stable)
	}
	if newCmd == cmd {
		return false, nil
	}
	ns := quality.JsonObjSet(SsObjCopy(settings), "statusLine", quality.JsonObjSet(SsObjCopy(sl), "command", newCmd))
	return SsWriteSettingsAtomic(c, ns), nil
}

// ssExpandUser is os.path.expanduser on Windows: p unchanged when it cannot
// be expanded.
func ssExpandUser(c *SsCtx, p string) string {
	if h, ok := platform.ExpandUserEnv(p, c.Env.Getenv); ok {
		return h
	}
	return p
}

// ssNormAbs is os.path.normcase(os.path.abspath(p)).
func ssNormAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		pyx.Fail("abspath")
	}
	return strings.ReplaceAll(SsPyLower(a), "/", `\`)
}

// ssHealDanglingStatusline is _heal_dangling_statusline (every exception is
// swallowed there: false).
func ssHealDanglingStatusline(c *SsCtx) bool {
	if c.Lean {
		return false
	}
	settings, ok := SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return false
	}
	sl, isObj := pyx.DictGetOr(settings, "statusLine", nil).(pyx.Dict)
	if !isObj {
		return false
	}
	cv := pyx.DictGetOr(sl, "command", nil)
	if !SsStatuslineCmdIsOurs(cv) {
		return false
	}
	cmd := cv.(string)
	start, end, old, found := SsStatuslineJSInCommand(cmd)
	if !found {
		return false
	}
	ours := SsGetStatuslinePath(c)
	if ours == "" || !platform.IsFileFollow(ours) {
		return false
	}
	if strings.ContainsRune(old, 0) {
		return false // abspath raises ValueError: swallowed
	}
	if ssNormAbs(old) == ssNormAbs(ours) {
		return false
	}
	if platform.IsFileFollow(ssExpandUser(c, old)) {
		return false
	}
	rs := []rune(cmd)
	newCmd := string(rs[:start]) + ours + string(rs[end:])
	prevQuote := start > 0 && (rs[start-1] == '\'' || rs[start-1] == '"')
	if !prevQuote && strings.IndexFunc(ours, pyx.IsPySpace) >= 0 {
		newCmd = string(rs[:start]) + "'" + ours + "'" + string(rs[end:])
	}
	ns := quality.JsonObjSet(SsObjCopy(settings), "statusLine", quality.JsonObjSet(SsObjCopy(sl), "command", newCmd))
	return SsWriteSettingsAtomic(c, ns)
}

// ---- malformed hook commands (hook_heal + hook_provenance) -----------------------------

const (
	ssCurrentResolver  = `D="$(ls -d "${D%[!0-9A-Za-z._+-]*}"/*/ 2>/dev/null | grep -E "/[0-9]+[.][0-9]+[.][0-9]+/$" | sort -V | tail -n1)"`
	ssPreviousResolver = `D="$(ls -d "${D%[/\\]*}"/*/ 2>/dev/null | grep -E "/[0-9]+[.][0-9]+[.][0-9]+/$" | sort -V | tail -n1)"`
)

var ssTOScriptNames = []string{"measure.py", "read_cache.py", "bash_hook.py", "archive_result.py", "context_intel.py"}

// ssLooksMalformed is hook_provenance.looks_malformed(command, darwin=False).
func ssLooksMalformed(cmd string) bool {
	resolver := ssPreviousResolver
	if strings.Contains(cmd, ssCurrentResolver) {
		resolver = ssCurrentResolver
	}
	probe := strings.Replace(cmd, resolver, `D=""`, 1)
	return strings.Contains(probe, "$(") || strings.Contains(probe, "`")
}

func SsSha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// ssProvLedger is what Provenance.__init__ takes from load_ledger.
type ssProvLedger struct {
	status   string // ok, missing, unreadable, corrupt
	recorded map[string]bool
	seeded   bool
	reported map[string]bool
}

func SsRecordsOK(v any) bool {
	d, ok := v.(pyx.Dict)
	if !ok {
		return false
	}
	for _, kv := range d {
		entries, ok := kv.V.(pyx.Dict)
		if !ok {
			return false
		}
		for _, e := range entries {
			if _, ok := e.V.(pyx.Dict); !ok {
				return false
			}
		}
	}
	return true
}

// ssLoadLedger is hook_provenance.load_ledger plus the per-key views.
func ssLoadLedger(path, key string) ssProvLedger {
	out := ssProvLedger{recorded: map[string]bool{}, reported: map[string]bool{}}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			out.status = "missing"
		} else {
			out.status = "unreadable"
		}
		return out
	}
	if !st.Mode().IsRegular() {
		out.status = "unreadable"
		return out
	}
	f := platform.ReadJSONOrSkip(path, false)
	switch f.State {
	case platform.JsonFileReadError, platform.JsonFileNotRegular, platform.JSONFileMissing:
		out.status = "unreadable"
		return out
	case platform.JsonFileBadUTF8, platform.JsonFileBadJSON:
		out.status = "corrupt"
		return out
	}
	data, isObj := f.V.(pyx.Dict)
	if isObj {
		if n, ok := pyx.DictGetOr(data, "version", nil).(json.Number); ok && pyx.NumberIsInt(n) && pyx.IntRepr(n) != "1" {
			out.status = "unreadable"
			return out
		}
	}
	valid := isObj && SsPyEqual(pyx.DictGetOr(data, "version", nil), json.Number("1")) &&
		SsRecordsOK(pyx.DictGetOr(data, "files", nil)) && SsRecordsOK(pyx.DictGetOr(data, "contexts", pyx.Dict{}))
	if valid {
		_, ok1 := pyx.DictGetOr(data, "contexts_seeded", pyx.Dict{}).(pyx.Dict)
		_, ok2 := pyx.DictGetOr(data, "seeded", pyx.Dict{}).(pyx.Dict)
		rep, ok3 := pyx.DictGetOr(data, "reported", pyx.Dict{}).(pyx.Dict)
		valid = ok1 && ok2 && ok3
		if valid {
			for _, kv := range rep {
				list, ok := kv.V.([]any)
				if !ok {
					valid = false
					break
				}
				for _, d := range list {
					if _, ok := d.(string); !ok {
						valid = false
					}
				}
			}
		}
	}
	if !valid {
		out.status = "corrupt"
		return out
	}
	out.status = "ok"
	if recs, ok := pyx.DictGetOr(pyx.DictGetOr(data, "contexts", pyx.Dict{}).(pyx.Dict), key, pyx.Dict{}).(pyx.Dict); ok {
		for _, kv := range recs {
			out.recorded[kv.K] = true
		}
	}
	_, out.seeded = pyx.DictGet(pyx.DictGetOr(data, "contexts_seeded", pyx.Dict{}).(pyx.Dict), key)
	if list, ok := pyx.DictGetOr(pyx.DictGetOr(data, "reported", pyx.Dict{}).(pyx.Dict), key, []any{}).([]any); ok {
		for _, d := range list {
			out.reported[d.(string)] = true
		}
	}
	return out
}

// SsLedgerHasPending is hook_provenance.has_pending.
func SsLedgerHasPending(ledger string) bool {
	ents, err := os.ReadDir(ledger + ".pending")
	if err != nil {
		return false
	}
	for _, e := range ents {
		n := e.Name()
		if len(n) != 64 || strings.Trim(n, "0123456789abcdef") != "" {
			continue
		}
		if e.Type().IsRegular() {
			return true
		}
	}
	return false
}

// ssLiveHookCommands is hook_provenance._hook_commands(hooks_json).
func ssLiveHookCommands(hj string) []string {
	text, err := ssReadText(hj)
	if err != nil {
		return nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return nil
	}
	d, _ := v.(pyx.Dict)
	hooks, _ := pyx.DictGetOr(d, "hooks", nil).(pyx.Dict)
	var out []string
	for _, ev := range hooks {
		groups, _ := ev.V.([]any)
		for _, g := range groups {
			grp, ok := g.(pyx.Dict)
			if !ok {
				continue
			}
			hv := pyx.DictGetOr(grp, "hooks", nil)
			if !pyx.PtQTruthy(hv) {
				continue
			}
			list, ok := hv.([]any)
			if !ok {
				if _, isStr := hv.(string); isStr {
					continue
				}
				if _, isObj := hv.(pyx.Dict); isObj {
					continue
				}
				pyx.Fail("plugin_hooks_not_iterable")
			}
			for _, h := range list {
				ho, ok := h.(pyx.Dict)
				if !ok {
					continue
				}
				// an exec-form entry as setup_all_hooks copies it (ss_hset.go),
				// and as the bare line it spells
				if s, ok := pyx.DictGetOr(SsHSetScriptEntry(ho), "command", nil).(string); ok && s != "" {
					out = append(out, s)
				}
				if s, ok := platform.HookExecLine(ho); ok && s != "" {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

// ssFixMalformedHookCommands is _fix_malformed_hook_commands
// (hook_heal.heal_settings, ported in ss_hheal_malformed.go).
func ssFixMalformedHookCommands(c *SsCtx) int { return ssHHealFixMalformed(c) }
