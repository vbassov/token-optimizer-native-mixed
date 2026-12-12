package settings

// ss_hset.go: the script-install branch of run_ensure_health's 24h hook heal
// (lifecycle.py, the `else:` of `if _is_plugin_installed()` in the hook-heal
// block) and the merge it runs:
//
//	quality_archive._running_under_hook        ssHSetRunningUnderHook
//	quality_archive._settings_has_any_to_hooks ssHSetHasAnyTOHooks
//	quality_archive._should_skip_self_heal_hooks ssHSetShouldSkip
//	lifecycle._cloud_kit_owns_hooks            ssHSetCloudKitOwnsHooks
//	lifecycle.setup_all_hooks(dry_run=False, verbose=False) SsHSetSetupAllHooks
//	lifecycle._windows_hook_command_is_stale   (inline, ssHSetNulRe)
//
// _find_plugin_hooks_json, _resolve_hook_command and _hook_command_identity
// are ssFindPluginHooksJSON / ssResolveHookCommand / ssIdentityOf
// (ss_settings_hooks.go); the settings read/write is ss_settings.go; the
// provenance record (hook_provenance.contexts_of / record_written) is
// ss_hset_ledger.go. verbose and dry_run are False on this path: nothing is
// printed by setup_all_hooks itself.
//
// Python's setup_all_hooks writes nothing before its final settings write, so
// an exception anywhere before it (AttributeError / TypeError / ValueError on
// an odd settings or hooks.json shape) and an "error" return both end the
// block with no output and no throttle stamp: both are `failed` here.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SsHSetStdinIsTTY is sys.stdin.isatty() (a seam for the tests). A stdin
// that cannot be probed counts as "not a tty", which is also what Python's
// except branch decides (the bounded hook path).
var SsHSetStdinIsTTY = func() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// ssHSetExecPrefix is how platform.HookExecLine spells the start of an
// exec-form hooks.json entry that runs our binary as `hook --root <root>`.
const ssHSetExecPrefix = `"${CLAUDE_PLUGIN_ROOT}/` + platform.PluginExeRel + `" hook --root "${CLAUDE_PLUGIN_ROOT}" `

// SsHSetScriptEntry is the hooks.json entry h as setup_all_hooks copies it
// into settings.json, root not yet resolved. A shell-form entry is h itself.
// An exec-form entry ("command" plus "args") becomes one shell line without
// "args", so settings.json keeps the one form every pass over it reads and no
// placeholder is left in "args". For our `hook --root <root> <rest>` entries
// that line is the shell-form wrapper the other hooks use (every hook up to
// 6.1.0, byte for byte): it ends in `exit 0`, so a Go runtime fatal error
// (exit 2) cannot block a PreToolUse or UserPromptSubmit, and it keeps the
// bootstrap and the newest-sibling fallback when the root is gone. Any other
// exec-form entry is copied as its HookExecLine.
func SsHSetScriptEntry(h pyx.Dict) pyx.Dict {
	line, ok := platform.HookExecLine(h)
	if !ok {
		return h
	}
	if rest, found := strings.CutPrefix(line, ssHSetExecPrefix); found && rest != "" {
		line = `D="${CLAUDE_PLUGIN_ROOT}"; [ -r "$D/hooks/tokopt-launch.sh" ] || { ` + ssCurrentResolver +
			`; D="${D%/}"; }; X="$D/` + platform.PluginExeRel + `"; if [ -x "$X" ]; then "$X" hook --root "$D" ` + rest +
			`; elif [ -r "$D/hooks/tokopt-launch.sh" ]; then bash "$D/hooks/tokopt-launch.sh" "$D"; fi; exit 0`
	}
	return quality.JsonObjSet(SsObjDel(h, "args"), "command", line)
}

// ssHSetCloudKitMarker is measure._CLOUD_KIT_RUNNER_MARKER.
const ssHSetCloudKitMarker = "/token-optimizer-cloud-run.sh"

// ssHSetTOMarkers are the "any trace of us" needles of _settings_has_any_to_hooks.
var ssHSetTOMarkers = [...]string{"measure.py", "read_cache.py", "token-optimizer", "token_optimizer",
	"sessionstart_runner.py", "stop_runner.py", "userpromptsubmit_runner.py", "posttooluse_runner.py"}

// ssHSetNulRe is the legacy cmd.exe null redirect _windows_hook_command_is_stale looks for.
var ssHSetNulRe = pyx.LazyPy(`>\s*NUL\b`, 0)

// ssHSetHookHealScript is the script-install branch of the 24h hook heal:
// the double-registration guard, then setup_all_hooks and its notice. now is
// the block's int(time.time()).
func ssHSetHookHealScript(c *SsCtx, now int64) {
	stamp := func() {
		c.WriteConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(now, 10)))
	}
	if skip, confident := ssHSetShouldSkip(c); skip {
		if confident {
			stamp()
		}
		c.Warn("  [Token Optimizer] Hooks from another layer; skipping heal.\n")
		return
	}
	r := SsHSetSetupAllHooks(c)
	if r.Added > 0 {
		c.Warn("  [Token Optimizer] Self-healed " + pyx.Itoa(r.Added) + " missing hook(s) in settings.json. Restart to activate.\n")
	} else if !r.Failed {
		stamp()
	}
}

// ---- the double-registration guard ------------------------------------------------

func SsHSetEnvOn(v string) bool {
	switch SsPyLower(pyx.StripSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ssHSetRunningUnderHook is _running_under_hook() in the SessionStart runner,
// whose sys.argv is ["sessionstart_runner"]: neither "--hook" nor "--user" is
// ever on it, so only the two env markers and stdin decide.
func ssHSetRunningUnderHook(c *SsCtx) bool {
	if v, ok := c.Env.Getenv("TOKEN_OPTIMIZER_INTERACTIVE"); ok && SsHSetEnvOn(v) {
		return false
	}
	if v, ok := c.Env.Getenv("TOKEN_OPTIMIZER_HOOK"); ok && SsHSetEnvOn(v) {
		return true
	}
	return !SsHSetStdinIsTTY()
}

// ssHSetIter is `for x in v` over a decoded JSON value: a list's items, a
// dict's keys, a str's characters; ok=false where iteration raises TypeError.
func ssHSetIter(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case pyx.Dict:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out, true
	case string:
		out := make([]any, 0, len(x))
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, true
	}
	return nil, false
}

// ssHSetCmdIsOurs is the marker test on str(h.get("command", "")).lower().
// str() of None, a bool or a number spells no marker; the repr of a list or
// dict is not ported (hand-off).
func ssHSetCmdIsOurs(v any) bool {
	switch x := v.(type) {
	case string:
		for _, m := range ssHSetTOMarkers {
			if SsPyLowerContains(x, m) {
				return true
			}
		}
		return false
	case nil, bool, json.Number, float64:
		return false
	}
	pyx.Fail("hook_heal_command_repr")
	return false
}

// ssHSetHasAnyTOHooks is _settings_has_any_to_hooks: every exception inside
// it (a shape that does not iterate or has no .get) is False, but only once
// the walk reaches it: a match earlier in the file wins.
func ssHSetHasAnyTOHooks(c *SsCtx) bool {
	current, _ := SsSettingsReadForWrite(c)
	if len(current) == 0 {
		return false
	}
	hooks, ok := pyx.DictGetOr(current, "hooks", pyx.Dict{}).(pyx.Dict)
	if !ok {
		return false // .items() on a non-dict
	}
	for _, ev := range hooks {
		groups, ok := ssHSetIter(ev.V)
		if !ok {
			return false
		}
		for _, g := range groups {
			grp, ok := g.(pyx.Dict)
			if !ok {
				return false
			}
			hs, ok := ssHSetIter(pyx.DictGetOr(grp, "hooks", []any{}))
			if !ok {
				return false
			}
			for _, h := range hs {
				ho, ok := h.(pyx.Dict)
				if !ok {
					return false
				}
				if ssHSetCmdIsOurs(pyx.DictGetOr(ho, "command", "")) {
					return true
				}
			}
		}
	}
	return false
}

// ssHSetShouldSkip is _should_skip_self_heal_hooks: (should_skip, confident).
func ssHSetShouldSkip(c *SsCtx) (bool, bool) {
	if !ssHSetRunningUnderHook(c) {
		return false, true
	}
	if ssHSetHasAnyTOHooks(c) {
		return false, true
	}
	if _, ok := SsSettingsReadForWrite(c); !ok {
		return true, false
	}
	return true, true
}

// ---- cloud kit ------------------------------------------------------------------------

// ssHSetReprHas is `needle in str(v)` for a decoded JSON value and a needle
// of printable ASCII without quotes or backslashes: repr escapes only add a
// backslash or a quote, so the needle is in the repr exactly when it is in one
// of the strings (keys or values) inside it.
func ssHSetReprHas(v any, needle string) bool {
	switch x := v.(type) {
	case string:
		return strings.Contains(x, needle)
	case []any:
		for _, e := range x {
			if ssHSetReprHas(e, needle) {
				return true
			}
		}
	case pyx.Dict:
		for _, kv := range x {
			if strings.Contains(kv.K, needle) || ssHSetReprHas(kv.V, needle) {
				return true
			}
		}
	}
	return false
}

// ssHSetCloudKitOwnsHooks is _cloud_kit_owns_hooks (its blanket except: False).
func ssHSetCloudKitOwnsHooks(c *SsCtx) bool {
	if v, ok := c.Env.Getenv("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION"); ok && v != "" {
		return true
	}
	current, _ := SsSettingsReadForWrite(c)
	hv := pyx.DictGetOr(current, "hooks", nil)
	if !pyx.PtQTruthy(hv) {
		return false
	}
	hooks, ok := hv.(pyx.Dict)
	if !ok {
		return false
	}
	for _, ev := range hooks {
		groups, isList := ev.V.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(pyx.Dict)
			if !isObj {
				continue
			}
			inner := pyx.DictGetOr(grp, "hooks", nil)
			if !pyx.PtQTruthy(inner) {
				continue
			}
			hs, ok := ssHSetIter(inner)
			if !ok {
				return false // a truthy number / True is not iterable: caught
			}
			for _, h := range hs {
				if ho, isObj := h.(pyx.Dict); isObj && ssHSetReprHas(pyx.DictGetOr(ho, "command", ""), ssHSetCloudKitMarker) {
					return true
				}
			}
		}
	}
	return false
}

// ---- setup_all_hooks -------------------------------------------------------------------

// ssHSetRaise is a Python exception escaping setup_all_hooks (caught by the
// ensure-health block's blanket except).
type ssHSetRaise struct{}

func ssHSetRaiseNow() { panic(ssHSetRaise{}) }

// ssHSetResult is what the block reads of setup_all_hooks' dict: "added" and
// whether "error" is set (or an exception escaped).
type ssHSetResult struct {
	Added  int
	Failed bool
}

// ssHSetHook is one hook dict of current_hooks: shared by the group that
// holds it and the identity index, so an in-place replace is seen by both.
type ssHSetHook struct{ obj pyx.Dict }

// ssHSetGroup is one handler group of an event setup_all_hooks touches.
type ssHSetGroup struct {
	obj     pyx.Dict // the group's keys in order ("hooks" is rebuilt from hooks)
	matcher string
	hooks   []*ssHSetHook
	listed  bool // "hooks" holds a list (or setdefault made one)
	raw     bool // "hooks" is an empty str / dict: kept as is, an append raises
}

// ssHSetEvent is current_hooks[event] for an event of the plugin's hooks.json.
type ssHSetEvent struct {
	list   bool // false: an empty str / dict kept as is (an append raises)
	raw    any
	groups []*ssHSetGroup
}

func ssHSetConvertGroup(grp pyx.Dict) *ssHSetGroup {
	g := &ssHSetGroup{obj: SsObjCopy(grp)}
	switch m := pyx.DictGetOr(grp, "matcher", "").(type) {
	case string:
		g.matcher = m
	case []any, pyx.Dict:
		ssHSetRaiseNow() // existing_ids.setdefault: unhashable
	default:
		pyx.Fail("hook_heal_matcher_non_str")
	}
	hv, has := pyx.DictGet(grp, "hooks")
	if !has {
		return g
	}
	switch x := hv.(type) {
	case []any:
		g.listed = true
		for _, h := range x {
			ho, ok := h.(pyx.Dict)
			if !ok {
				ssHSetRaiseNow() // h.get on a non-dict
			}
			g.hooks = append(g.hooks, &ssHSetHook{obj: SsObjCopy(ho)})
		}
		return g
	case string:
		if x == "" {
			g.raw = true
			return g
		}
	case pyx.Dict:
		if len(x) == 0 {
			g.raw = true
			return g
		}
	}
	ssHSetRaiseNow() // characters / keys have no .get; None, numbers do not iterate
	return nil
}

func ssHSetConvertEvent(v any) *ssHSetEvent {
	switch x := v.(type) {
	case []any:
		ev := &ssHSetEvent{list: true}
		for _, g := range x {
			grp, ok := g.(pyx.Dict)
			if !ok {
				ssHSetRaiseNow()
			}
			ev.groups = append(ev.groups, ssHSetConvertGroup(grp))
		}
		return ev
	case string:
		if x == "" {
			return &ssHSetEvent{raw: v}
		}
	case pyx.Dict:
		if len(x) == 0 {
			return &ssHSetEvent{raw: v}
		}
	}
	ssHSetRaiseNow()
	return nil
}

func (ev *ssHSetEvent) build() any {
	if !ev.list {
		return ev.raw
	}
	out := make([]any, 0, len(ev.groups))
	for _, g := range ev.groups {
		if g.raw || (!g.listed && len(g.hooks) == 0) {
			out = append(out, g.obj)
			continue
		}
		hs := make([]any, 0, len(g.hooks))
		for _, h := range g.hooks {
			hs = append(hs, h.obj)
		}
		out = append(out, quality.JsonObjSet(SsObjCopy(g.obj), "hooks", hs))
	}
	return out
}

// ssHSetHooksDict is dict(current.get("hooks", {})).
func ssHSetHooksDict(current pyx.Dict) pyx.Dict {
	hv, has := pyx.DictGet(current, "hooks")
	if !has {
		return pyx.Dict{}
	}
	switch x := hv.(type) {
	case pyx.Dict:
		return SsObjCopy(x)
	case []any:
		if len(x) == 0 {
			return pyx.Dict{}
		}
		pyx.Fail("hook_heal_hooks_pairs") // dict() of a list of pairs
	case string:
		if x == "" {
			return pyx.Dict{}
		}
	}
	ssHSetRaiseNow() // TypeError / ValueError
	return nil
}

// SsHSetSetupAllHooks is setup_all_hooks(dry_run=False, verbose=False).
func SsHSetSetupAllHooks(c *SsCtx) ssHSetResult {
	var res ssHSetResult
	if _, raised := platform.CatchAs[ssHSetRaise](func() { res = ssHSetSetupAllHooksRaw(c) }); raised {
		return ssHSetResult{Failed: true}
	}
	return res
}

func ssHSetSetupAllHooksRaw(c *SsCtx) (res ssHSetResult) {
	failed := ssHSetResult{Failed: true}
	if ssHSetCloudKitOwnsHooks(c) {
		return ssHSetResult{} // reason "cloud_kit", no error
	}
	hj := ssFindPluginHooksJSON(c)
	if hj == "" {
		return failed
	}
	root := filepath.Dir(filepath.Dir(hj))
	// SEC-001 (Windows): a UNC root, then the shell metacharacters.
	if strings.HasPrefix(root, `\\`) || strings.HasPrefix(root, "//") ||
		strings.ContainsAny(root, "'\"`$;&|<>\n\r\x00") {
		return failed
	}
	text, err := ssReadText(hj)
	if err != nil {
		return failed // OSError: "error"; UnicodeDecodeError escapes: the same nothing
	}
	pv, ok := ssJSONLoads(text)
	if !ok {
		return failed
	}
	ph, isObj := pv.(pyx.Dict)
	if !isObj {
		return failed
	}
	dv := pyx.DictGetOr(ph, "hooks", pyx.Dict{})
	if !pyx.PtQTruthy(dv) {
		return ssHSetResult{}
	}
	desired, isObj := dv.(pyx.Dict)
	if !isObj {
		return failed // .items() on a list / str
	}

	sp := SsSettingsPath(c)
	current, ok := SsSettingsReadForWrite(c)
	if !ok {
		current = pyx.Dict{}
	}
	if len(current) == 0 {
		if st, err := os.Stat(sp); err == nil && st.Size() > 0 {
			return failed // "parsed empty (possible concurrent write)"
		}
	}
	before := ssHSetContextsOf(current)
	curHooks := ssHSetHooksDict(current)

	rootSlash := strings.ReplaceAll(root, `\`, "/")
	events := map[string]*ssHSetEvent{}
	added := 0
	var written []any
	for _, dev := range desired {
		if !SsObjHas(curHooks, dev.K) {
			curHooks = append(curHooks, pyx.DictItem{K: dev.K, V: []any{}})
		}
		ev := ssHSetConvertEvent(pyx.DictGetOr(curHooks, dev.K, nil))
		events[dev.K] = ev
		index := map[string]map[string]*ssHSetHook{} // matcher -> identity -> (last) hook
		for _, g := range ev.groups {
			if index[g.matcher] == nil {
				index[g.matcher] = map[string]*ssHSetHook{}
			}
			for _, h := range g.hooks {
				if id := ssIdentityOf(pyx.DictGetOr(h.obj, "command", "")); id != "" {
					index[g.matcher][id] = h
				}
			}
		}
		dgroups, ok := ssHSetIter(dev.V)
		if !ok {
			ssHSetRaiseNow()
		}
		for _, dg := range dgroups {
			grp, isObj := dg.(pyx.Dict)
			if !isObj {
				ssHSetRaiseNow()
			}
			matcher, isStr := pyx.DictGetOr(grp, "matcher", "").(string)
			if !isStr {
				pyx.Fail("hook_heal_plugin_matcher_non_str")
			}
			hl, isList := pyx.DictGetOr(grp, "hooks", []any{}).([]any)
			if !isList {
				pyx.Fail("hook_heal_plugin_hooks_not_list")
			}
			for _, h := range hl {
				ho, isObj := h.(pyx.Dict)
				if !isObj {
					ssHSetRaiseNow()
				}
				ho = SsHSetScriptEntry(ho)
				tv := pyx.DictGetOr(ho, "command", "")
				resolved := tv
				if pyx.PtQTruthy(tv) {
					s, isStr := tv.(string)
					if !isStr {
						ssHSetRaiseNow() // .replace on a non-str
					}
					resolved = ssResolveHookCommand(s, root)
				}
				ident := ssIdentityOf(resolved)
				if eh := index[matcher][ident]; ident != "" && eh != nil {
					existing, isStr := pyx.DictGetOr(eh.obj, "command", "").(string)
					if !isStr {
						pyx.Fail("hook_heal_existing_command_non_str")
					}
					rs := resolved.(string)
					if pyx.HookTextUnsure(existing) {
						pyx.Fail("hook_heal_command_unicode")
					}
					// a front-door verb line names its root, as a script path did
					hasPath := strings.Contains(existing, ".py") || strings.Contains(rs, ".py") ||
						strings.Contains(existing, "hook --root ") || strings.Contains(rs, "hook --root ")
					winStale := existing != rs && pyx.ReSearch(ssHSetNulRe(), existing) != nil
					guardStale := strings.Contains(rs, "[ -r ") && !strings.Contains(existing, "[ -r ")
					rootIn := strings.Contains(strings.ReplaceAll(existing, `\`, "/"), rootSlash)
					// a 6.0.x line runs the binary from its former folder (legacy.go)
					legacyDir := "/" + platform.LegacyBinDirRel + "/"
					layoutStale := strings.Contains(strings.ReplaceAll(existing, `\`, "/"), legacyDir) &&
						!strings.Contains(strings.ReplaceAll(rs, `\`, "/"), legacyDir)
					if (!hasPath || rootIn) && !winStale && !guardStale && !layoutStale {
						continue // [skip] already present
					}
					// [replace] stale path updated: command, then every other field of the template.
					eh.obj = quality.JsonObjSet(SsObjCopy(eh.obj), "command", resolved)
					written = append(written, resolved)
					for _, kv := range ho {
						if kv.K != "command" {
							eh.obj = quality.JsonObjSet(eh.obj, kv.K, kv.V)
						}
					}
					added++
					continue
				}
				// [add] into the first group with this matcher, or a new one.
				if !ev.list {
					ssHSetRaiseNow() // .append on the empty str / dict
				}
				var target *ssHSetGroup
				for _, g := range ev.groups {
					if g.matcher == matcher {
						target = g
						break
					}
				}
				if target == nil {
					target = &ssHSetGroup{obj: pyx.Dict{{K: "hooks", V: []any{}}}, matcher: matcher, listed: true}
					if matcher != "" {
						target.obj = append(target.obj, pyx.DictItem{K: "matcher", V: matcher})
					}
					ev.groups = append(ev.groups, target)
				}
				nh := &ssHSetHook{obj: quality.JsonObjSet(SsObjCopy(ho), "command", resolved)}
				written = append(written, resolved)
				if target.raw {
					ssHSetRaiseNow() // setdefault returned the str / dict: no .append
				}
				target.hooks = append(target.hooks, nh)
				target.listed = true
				if index[matcher] == nil {
					index[matcher] = map[string]*ssHSetHook{}
				}
				index[matcher][ident] = nh
				added++
			}
		}
	}
	if added == 0 {
		return ssHSetResult{}
	}

	newHooks := make(pyx.Dict, 0, len(curHooks))
	for _, kv := range curHooks {
		if ev, ok := events[kv.K]; ok {
			newHooks = append(newHooks, pyx.DictItem{K: kv.K, V: ev.build()})
		} else {
			newHooks = append(newHooks, kv)
		}
	}
	newSettings := quality.JsonObjSet(SsObjCopy(current), "hooks", newHooks)

	// What could hand off inside the provenance record is decided before the
	// settings write, so a hand-off never follows a landed write.
	rec := ssHSetPrepareRecord(c)
	if !SsWriteSettingsAtomic(c, newSettings) {
		return ssHSetResult{Failed: true} // "write refused" (the refusal notice is printed inside)
	}
	ssHSetRecordWritten(c, rec, before, newSettings, written)
	c.WriteConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(ssHSetNow(), 10)))
	return ssHSetResult{Added: added}
}
