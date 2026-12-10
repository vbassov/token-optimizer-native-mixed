package main

// ss_misc2_settings.go: lifecycle._write_settings_atomic(data,
// allow_removing_keys={key}) for one licensed top-level removal (not
// user-initiated: the non-blocking 75 ms lease). ss_settings.go's
// ssWriteSettingsAtomic covers allow_removing_keys=None; this is the same
// flow with the licensed key threaded through the guard, the concurrent
// merge and the re-merge tail:
//
//	_settings_write_guard(data, {key}, dest)     ssMisc2Guard
//	_write_settings_atomic_locked(data, {key})   ssMisc2WriteLocked
//	_merge_concurrent_settings(snap, mine, {key}) ssMisc2Merge
//	_write_settings_atomic(data, {key})          ssMisc2WriteSettingsRemoving
//
// The key is never "env" nor "env.X" (the subagent-cache undo removes
// subagentPromptCacheTtl), so the env sub-map rules are those of None.

import (
	"os"
	"path/filepath"
	"strings"
)

// ssMisc2Guard is _settings_write_guard(data, allowed, dest): the plain
// guard with the licensed keys counted as kept (it only changes which on-disk
// keys count as dropped).
func ssMisc2Guard(data jsonObj, allowed []string, dest string) (bool, string) {
	probe := data
	for _, k := range allowed {
		if !ssObjHas(probe, k) {
			probe = append(ssObjCopy(probe), jsonKV{k, nil})
		}
	}
	return ssSettingsWriteGuard(probe, dest)
}

// ssMisc2WriteLocked is _write_settings_atomic_locked(data, {allowed}, False, expect).
func ssMisc2WriteLocked(c *ssCtx, data jsonObj, allowed string, expect *ssFileIdentity) bool {
	return ssMisc2WriteLockedSet(c, data, []string{allowed}, expect)
}

// ssMisc2WriteLockedSet is _write_settings_atomic_locked(data, set(allowed), False, expect).
func ssMisc2WriteLockedSet(c *ssCtx, data jsonObj, allowed []string, expect *ssFileIdentity) bool {
	ssSettingsState.identityChanged = false
	ssSettingsState.osError = false
	dest := ssResolveLoose(ssSettingsPath(c))
	if ok, why := ssMisc2Guard(data, allowed, dest); !ok {
		ssSettingsState.lastRefusal = why
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".settings-*.json")
	if err != nil {
		ssNoteSettingsOSError(err)
		return false
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = os.Remove(name)
		}
	}()
	eol := ssExistingLineEnding(dest)
	_, werr := tmp.WriteString(strings.ReplaceAll(jsonDumpsIndent(data, false), "\n", eol) + eol)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		if werr == nil {
			werr = cerr
		}
		ssNoteSettingsOSError(werr)
		return false
	}
	if !ssReplaceSettings(name, dest, expect) {
		return false
	}
	done = true
	return true
}

// ssMisc2Merge is _merge_concurrent_settings(snap, mine, set(allowed)) (nil: None).
func ssMisc2Merge(c *ssCtx, snap *ssSettingsSnapshot, mine jsonObj, allowed []string) jsonObj {
	if snap == nil || snap.path != ssResolveLoose(ssSettingsPath(c)) {
		return nil
	}
	base := snap.base
	for _, kv := range base {
		if !containsStr(allowed, kv.k) && !ssObjHas(mine, kv.k) {
			return nil
		}
	}
	freshV, ok := ssReadSettingsChecked(c)
	fresh, isObj := freshV.(jsonObj)
	if !ok || !isObj || !ptQExists(ssSettingsPath(c)) {
		return nil
	}
	if ssPyEqual(fresh, base) {
		return nil
	}
	merged := ssObjCopy(fresh)
	for _, kv := range mine {
		if bv, in := jsonObjGet(base, kv.k); in && ssPyEqual(bv, kv.v) {
			continue
		}
		baseEnv, ok1 := ptQGet(base, "env", nil).(jsonObj)
		freshEnv, ok2 := ptQGet(fresh, "env", nil).(jsonObj)
		val, ok3 := kv.v.(jsonObj)
		if kv.k == "env" && ok3 && ok1 && ok2 {
			env := ssObjCopy(freshEnv)
			for _, ev := range val {
				if bv, in := jsonObjGet(baseEnv, ev.k); !in || !ssPyEqual(bv, ev.v) {
					env = jsonObjSet(env, ev.k, ev.v)
				}
			}
			merged = jsonObjSet(merged, "env", env)
		} else {
			merged = jsonObjSet(merged, kv.k, kv.v)
		}
	}
	for _, k := range allowed {
		if !ssObjHas(mine, k) {
			merged = ssObjDel(merged, k)
		}
	}
	return merged
}

// ssMisc2WriteSettingsRemoving is _write_settings_atomic(data,
// allow_removing_keys={allowed}): true iff the write landed.
func ssMisc2WriteSettingsRemoving(c *ssCtx, data jsonObj, allowed string) bool {
	return ssMisc2WriteRemovingAs(c, data, allowed, false)
}

// ssMisc2WriteRemovingAs adds user_initiated=True (see ssWriteSettingsUser).
func ssMisc2WriteRemovingAs(c *ssCtx, data jsonObj, allowed string, user bool) bool {
	return ssMisc2WriteRemovingSet(c, data, []string{allowed}, user)
}

// ssMisc2WriteRemovingSet is _write_settings_atomic(data,
// allow_removing_keys=set(allowed), user_initiated=user) (cleanup licenses two keys).
func ssMisc2WriteRemovingSet(c *ssCtx, data jsonObj, allowed []string, user bool) bool {
	snap := ssSettingsState.snapshot
	ssSettingsState.snapshot = nil
	ssSettingsState.lastRefusal = ""
	settings := ssSettingsPath(c)
	wait := 0.075
	if user {
		wait = 2.0
	}
	l := newPtLease(filepath.Join(filepath.Dir(settings), ".settings.lease"), wait, !user)
	l.reclaimReleased = user
	if c.dl != nil {
		l.deadline = ptLeaseDeadline(c.dl.remaining)
	}
	if !l.acquire() {
		ssLogSettingsLeaseDenied(c)
		return false
	}
	defer l.release()
	exhausted := true
	for attempt := 0; attempt < 2; attempt++ { // _SETTINGS_WRITE_TRIES
		var identity *ssFileIdentity
		if snap != nil {
			id := ssSettingsFileIdentity(settings)
			identity = &id
		}
		payload := ssMisc2Merge(c, snap, data, allowed)
		if payload == nil {
			payload = data
		}
		if ssMisc2WriteLockedSet(c, payload, allowed, identity) {
			return true
		}
		if !ssSettingsState.identityChanged {
			exhausted = false
			break
		}
	}
	if exhausted {
		ssSettingsState.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
		return false
	}
	if ssSettingsState.osError {
		return false
	}
	refusal := ssSettingsState.lastRefusal
	refuse := func() bool {
		if refusal != "" {
			ssReportSettingsRefusal(c, refusal)
		}
		return false
	}
	if snap == nil || snap.path != ssResolveLoose(settings) {
		return refuse()
	}
	for _, kv := range snap.base {
		if !containsStr(allowed, kv.k) && !ssObjHas(data, kv.k) {
			return refuse()
		}
	}
	identity := ssSettingsFileIdentity(settings)
	fresh, ok := ssSettingsReadForWrite(c)
	if !ok {
		return refuse()
	}
	merged := ssObjCopy(fresh)
	for _, kv := range data {
		if bv, in := jsonObjGet(snap.base, kv.k); in && ssPyEqual(bv, kv.v) {
			continue
		}
		merged = jsonObjSet(merged, kv.k, kv.v)
	}
	for _, k := range allowed {
		if !ssObjHas(data, k) {
			merged = ssObjDel(merged, k)
		}
	}
	if ssMisc2WriteLockedSet(c, merged, allowed, &identity) {
		return true
	}
	if ssSettingsState.identityChanged {
		ssSettingsState.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
	}
	return false
}
