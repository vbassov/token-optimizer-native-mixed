package main

// ss_hset.go: the script-install branch of run_ensure_health's 24h hook heal
// (lifecycle.py, the `else:` of `if _is_plugin_installed()` in the hook-heal
// block) and the merge it runs:
//
//	quality_archive._running_under_hook        ssHSetRunningUnderHook
//	quality_archive._settings_has_any_to_hooks ssHSetHasAnyTOHooks
//	quality_archive._should_skip_self_heal_hooks ssHSetShouldSkip
//	lifecycle._cloud_kit_owns_hooks            ssHSetCloudKitOwnsHooks
//	lifecycle.setup_all_hooks(dry_run=False, verbose=False) ssHSetSetupAllHooks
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
)

// ssHSetStdinIsTTY is sys.stdin.isatty() (a seam for the tests). A stdin
// that cannot be probed counts as "not a tty", which is also what Python's
// except branch decides (the bounded hook path).
var ssHSetStdinIsTTY = func() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice != 0
}

// ssHSetCloudKitMarker is measure._CLOUD_KIT_RUNNER_MARKER.
const ssHSetCloudKitMarker = "/token-optimizer-cloud-run.sh"

// ssHSetTOMarkers are the "any trace of us" needles of _settings_has_any_to_hooks.
var ssHSetTOMarkers = [...]string{"measure.py", "read_cache.py", "token-optimizer", "token_optimizer",
	"sessionstart_runner.py", "stop_runner.py", "userpromptsubmit_runner.py", "posttooluse_runner.py"}

// ssHSetNulRe is the legacy cmd.exe null redirect _windows_hook_command_is_stale looks for.
var ssHSetNulRe = lazyPy(`>\s*NUL\b`, 0)

// ssHSetHookHealScript is the script-install branch of the 24h hook heal:
// the double-registration guard, then setup_all_hooks and its notice. now is
// the block's int(time.time()).
func ssHSetHookHealScript(c *ssCtx, now int64) {
	stamp := func() {
		c.writeConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(now, 10)))
	}
	if skip, confident := ssHSetShouldSkip(c); skip {
		if confident {
			stamp()
		}
		c.Warn("  [Token Optimizer] Hooks from another layer; skipping heal.\n")
		return
	}
	r := ssHSetSetupAllHooks(c)
	if r.added > 0 {
		c.Warn("  [Token Optimizer] Self-healed " + itoa(r.added) + " missing hook(s) in settings.json. Restart to activate.\n")
	} else if !r.failed {
		stamp()
	}
}

// ---- the double-registration guard ------------------------------------------------

func ssHSetEnvOn(v string) bool {
	switch ssPyLower(stripSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// ssHSetRunningUnderHook is _running_under_hook() in the SessionStart runner,
// whose sys.argv is ["sessionstart_runner"]: neither "--hook" nor "--user" is
// ever on it, so only the two env markers and stdin decide.
func ssHSetRunningUnderHook(c *ssCtx) bool {
	if v, ok := c.env.env("TOKEN_OPTIMIZER_INTERACTIVE"); ok && ssHSetEnvOn(v) {
		return false
	}
	if v, ok := c.env.env("TOKEN_OPTIMIZER_HOOK"); ok && ssHSetEnvOn(v) {
		return true
	}
	return !ssHSetStdinIsTTY()
}

// ssHSetIter is `for x in v` over a decoded JSON value: a list's items, a
// dict's keys, a str's characters; ok=false where iteration raises TypeError.
func ssHSetIter(v any) ([]any, bool) {
	switch x := v.(type) {
	case []any:
		return x, true
	case jsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.k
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
			if ssPyLowerContains(x, m) {
				return true
			}
		}
		return false
	case nil, bool, json.Number, float64:
		return false
	}
	ptQFail("hook_heal_command_repr")
	return false
}

// ssHSetHasAnyTOHooks is _settings_has_any_to_hooks: every exception inside
// it (a shape that does not iterate or has no .get) is False, but only once
// the walk reaches it: a match earlier in the file wins.
func ssHSetHasAnyTOHooks(c *ssCtx) bool {
	current, _ := ssSettingsReadForWrite(c)
	if len(current) == 0 {
		return false
	}
	hooks, ok := ptQGet(current, "hooks", jsonObj{}).(jsonObj)
	if !ok {
		return false // .items() on a non-dict
	}
	for _, ev := range hooks {
		groups, ok := ssHSetIter(ev.v)
		if !ok {
			return false
		}
		for _, g := range groups {
			grp, ok := g.(jsonObj)
			if !ok {
				return false
			}
			hs, ok := ssHSetIter(ptQGet(grp, "hooks", []any{}))
			if !ok {
				return false
			}
			for _, h := range hs {
				ho, ok := h.(jsonObj)
				if !ok {
					return false
				}
				if ssHSetCmdIsOurs(ptQGet(ho, "command", "")) {
					return true
				}
			}
		}
	}
	return false
}

// ssHSetShouldSkip is _should_skip_self_heal_hooks: (should_skip, confident).
func ssHSetShouldSkip(c *ssCtx) (bool, bool) {
	if !ssHSetRunningUnderHook(c) {
		return false, true
	}
	if ssHSetHasAnyTOHooks(c) {
		return false, true
	}
	if _, ok := ssSettingsReadForWrite(c); !ok {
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
	case jsonObj:
		for _, kv := range x {
			if strings.Contains(kv.k, needle) || ssHSetReprHas(kv.v, needle) {
				return true
			}
		}
	}
	return false
}

// ssHSetCloudKitOwnsHooks is _cloud_kit_owns_hooks (its blanket except: False).
func ssHSetCloudKitOwnsHooks(c *ssCtx) bool {
	if v, ok := c.env.env("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION"); ok && v != "" {
		return true
	}
	current, _ := ssSettingsReadForWrite(c)
	hv := ptQGet(current, "hooks", nil)
	if !ptQTruthy(hv) {
		return false
	}
	hooks, ok := hv.(jsonObj)
	if !ok {
		return false
	}
	for _, ev := range hooks {
		groups, isList := ev.v.([]any)
		if !isList {
			continue
		}
		for _, g := range groups {
			grp, isObj := g.(jsonObj)
			if !isObj {
				continue
			}
			inner := ptQGet(grp, "hooks", nil)
			if !ptQTruthy(inner) {
				continue
			}
			hs, ok := ssHSetIter(inner)
			if !ok {
				return false // a truthy number / True is not iterable: caught
			}
			for _, h := range hs {
				if ho, isObj := h.(jsonObj); isObj && ssHSetReprHas(ptQGet(ho, "command", ""), ssHSetCloudKitMarker) {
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
	added  int
	failed bool
}

// ssHSetHook is one hook dict of current_hooks: shared by the group that
// holds it and the identity index, so an in-place replace is seen by both.
type ssHSetHook struct{ obj jsonObj }

// ssHSetGroup is one handler group of an event setup_all_hooks touches.
type ssHSetGroup struct {
	obj     jsonObj // the group's keys in order ("hooks" is rebuilt from hooks)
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

func ssHSetConvertGroup(grp jsonObj) *ssHSetGroup {
	g := &ssHSetGroup{obj: ssObjCopy(grp)}
	switch m := ptQGet(grp, "matcher", "").(type) {
	case string:
		g.matcher = m
	case []any, jsonObj:
		ssHSetRaiseNow() // existing_ids.setdefault: unhashable
	default:
		ptQFail("hook_heal_matcher_non_str")
	}
	hv, has := jsonObjGet(grp, "hooks")
	if !has {
		return g
	}
	switch x := hv.(type) {
	case []any:
		g.listed = true
		for _, h := range x {
			ho, ok := h.(jsonObj)
			if !ok {
				ssHSetRaiseNow() // h.get on a non-dict
			}
			g.hooks = append(g.hooks, &ssHSetHook{obj: ssObjCopy(ho)})
		}
		return g
	case string:
		if x == "" {
			g.raw = true
			return g
		}
	case jsonObj:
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
			grp, ok := g.(jsonObj)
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
	case jsonObj:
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
		out = append(out, jsonObjSet(ssObjCopy(g.obj), "hooks", hs))
	}
	return out
}

// ssHSetHooksDict is dict(current.get("hooks", {})).
func ssHSetHooksDict(current jsonObj) jsonObj {
	hv, has := jsonObjGet(current, "hooks")
	if !has {
		return jsonObj{}
	}
	switch x := hv.(type) {
	case jsonObj:
		return ssObjCopy(x)
	case []any:
		if len(x) == 0 {
			return jsonObj{}
		}
		ptQFail("hook_heal_hooks_pairs") // dict() of a list of pairs
	case string:
		if x == "" {
			return jsonObj{}
		}
	}
	ssHSetRaiseNow() // TypeError / ValueError
	return nil
}

// ssHSetSetupAllHooks is setup_all_hooks(dry_run=False, verbose=False).
func ssHSetSetupAllHooks(c *ssCtx) ssHSetResult {
	var res ssHSetResult
	if _, raised := catchAs[ssHSetRaise](func() { res = ssHSetSetupAllHooksRaw(c) }); raised {
		return ssHSetResult{failed: true}
	}
	return res
}

func ssHSetSetupAllHooksRaw(c *ssCtx) (res ssHSetResult) {
	failed := ssHSetResult{failed: true}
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
	ph, isObj := pv.(jsonObj)
	if !isObj {
		return failed
	}
	dv := ptQGet(ph, "hooks", jsonObj{})
	if !ptQTruthy(dv) {
		return ssHSetResult{}
	}
	desired, isObj := dv.(jsonObj)
	if !isObj {
		return failed // .items() on a list / str
	}

	sp := ssSettingsPath(c)
	current, ok := ssSettingsReadForWrite(c)
	if !ok {
		current = jsonObj{}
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
		if !ssObjHas(curHooks, dev.k) {
			curHooks = append(curHooks, jsonKV{dev.k, []any{}})
		}
		ev := ssHSetConvertEvent(ptQGet(curHooks, dev.k, nil))
		events[dev.k] = ev
		index := map[string]map[string]*ssHSetHook{} // matcher -> identity -> (last) hook
		for _, g := range ev.groups {
			if index[g.matcher] == nil {
				index[g.matcher] = map[string]*ssHSetHook{}
			}
			for _, h := range g.hooks {
				if id := ssIdentityOf(ptQGet(h.obj, "command", "")); id != "" {
					index[g.matcher][id] = h
				}
			}
		}
		dgroups, ok := ssHSetIter(dev.v)
		if !ok {
			ssHSetRaiseNow()
		}
		for _, dg := range dgroups {
			grp, isObj := dg.(jsonObj)
			if !isObj {
				ssHSetRaiseNow()
			}
			matcher, isStr := ptQGet(grp, "matcher", "").(string)
			if !isStr {
				ptQFail("hook_heal_plugin_matcher_non_str")
			}
			hl, isList := ptQGet(grp, "hooks", []any{}).([]any)
			if !isList {
				ptQFail("hook_heal_plugin_hooks_not_list")
			}
			for _, h := range hl {
				ho, isObj := h.(jsonObj)
				if !isObj {
					ssHSetRaiseNow()
				}
				tv := ptQGet(ho, "command", "")
				resolved := tv
				if ptQTruthy(tv) {
					s, isStr := tv.(string)
					if !isStr {
						ssHSetRaiseNow() // .replace on a non-str
					}
					resolved = ssResolveHookCommand(s, root)
				}
				ident := ssIdentityOf(resolved)
				if eh := index[matcher][ident]; ident != "" && eh != nil {
					existing, isStr := ptQGet(eh.obj, "command", "").(string)
					if !isStr {
						ptQFail("hook_heal_existing_command_non_str")
					}
					rs := resolved.(string)
					if hookTextUnsure(existing) {
						ptQFail("hook_heal_command_unicode")
					}
					// a front-door verb line names its root, as a script path did
					hasPath := strings.Contains(existing, ".py") || strings.Contains(rs, ".py") ||
						strings.Contains(existing, "hook --root ") || strings.Contains(rs, "hook --root ")
					winStale := existing != rs && reSearch(ssHSetNulRe(), existing) != nil
					guardStale := strings.Contains(rs, "[ -r ") && !strings.Contains(existing, "[ -r ")
					rootIn := strings.Contains(strings.ReplaceAll(existing, `\`, "/"), rootSlash)
					// a 6.0.x line runs the binary from its former folder (legacy.go)
					legacyDir := "/" + legacyBinDirRel + "/"
					layoutStale := strings.Contains(strings.ReplaceAll(existing, `\`, "/"), legacyDir) &&
						!strings.Contains(strings.ReplaceAll(rs, `\`, "/"), legacyDir)
					if (!hasPath || rootIn) && !winStale && !guardStale && !layoutStale {
						continue // [skip] already present
					}
					// [replace] stale path updated: command, then every other field of the template.
					eh.obj = jsonObjSet(ssObjCopy(eh.obj), "command", resolved)
					written = append(written, resolved)
					for _, kv := range ho {
						if kv.k != "command" {
							eh.obj = jsonObjSet(eh.obj, kv.k, kv.v)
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
					target = &ssHSetGroup{obj: jsonObj{{"hooks", []any{}}}, matcher: matcher, listed: true}
					if matcher != "" {
						target.obj = append(target.obj, jsonKV{"matcher", matcher})
					}
					ev.groups = append(ev.groups, target)
				}
				nh := &ssHSetHook{obj: jsonObjSet(ssObjCopy(ho), "command", resolved)}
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

	newHooks := make(jsonObj, 0, len(curHooks))
	for _, kv := range curHooks {
		if ev, ok := events[kv.k]; ok {
			newHooks = append(newHooks, jsonKV{kv.k, ev.build()})
		} else {
			newHooks = append(newHooks, kv)
		}
	}
	newSettings := jsonObjSet(ssObjCopy(current), "hooks", newHooks)

	// What could hand off inside the provenance record is decided before the
	// settings write, so a hand-off never follows a landed write.
	rec := ssHSetPrepareRecord(c)
	if !ssWriteSettingsAtomic(c, newSettings) {
		return ssHSetResult{failed: true} // "write refused" (the refusal notice is printed inside)
	}
	ssHSetRecordWritten(c, rec, before, newSettings, written)
	c.writeConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(ssHSetNow(), 10)))
	return ssHSetResult{added: added}
}
