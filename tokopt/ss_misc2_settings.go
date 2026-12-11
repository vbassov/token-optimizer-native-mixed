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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssMisc2Guard is _settings_write_guard(data, allowed, dest): the plain
// guard with the licensed keys counted as kept (it only changes which on-disk
// keys count as dropped).
func ssMisc2Guard(data pyx.JsonObj, allowed []string, dest string) (bool, string) {
	probe := data
	for _, k := range allowed {
		if !ssObjHas(probe, k) {
			probe = append(ssObjCopy(probe), pyx.JsonKV{K: k, V: nil})
		}
	}
	return ssSettingsWriteGuard(probe, dest)
}

// ssMisc2WriteLocked is _write_settings_atomic_locked(data, {allowed}, False, expect).
func ssMisc2WriteLocked(c *ssCtx, data pyx.JsonObj, allowed string, expect *ssFileIdentity) bool {
	return ssMisc2WriteLockedSet(c, data, []string{allowed}, expect)
}

// ssMisc2WriteLockedSet is _write_settings_atomic_locked(data, set(allowed), False, expect).
func ssMisc2WriteLockedSet(c *ssCtx, data pyx.JsonObj, allowed []string, expect *ssFileIdentity) bool {
	c.settings.identityChanged = false
	c.settings.osError = false
	dest := ssResolveLoose(ssSettingsPath(c))
	if ok, why := ssMisc2Guard(data, allowed, dest); !ok {
		c.settings.lastRefusal = why
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".settings-*.json")
	if err != nil {
		ssNoteSettingsOSError(c, err)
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
	_, werr := tmp.WriteString(strings.ReplaceAll(quality.JsonDumpsIndent(data, false), "\n", eol) + eol)
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		if werr == nil {
			werr = cerr
		}
		ssNoteSettingsOSError(c, werr)
		return false
	}
	if !ssReplaceSettings(c, name, dest, expect) {
		return false
	}
	done = true
	return true
}

// ssMisc2Merge is _merge_concurrent_settings(snap, mine, set(allowed)) (nil: None).
func ssMisc2Merge(c *ssCtx, snap *ssSettingsSnapshot, mine pyx.JsonObj, allowed []string) pyx.JsonObj {
	if snap == nil || snap.path != ssResolveLoose(ssSettingsPath(c)) {
		return nil
	}
	base := snap.base
	for _, kv := range base {
		if !containsStr(allowed, kv.K) && !ssObjHas(mine, kv.K) {
			return nil
		}
	}
	freshV, ok := ssReadSettingsChecked(c)
	fresh, isObj := freshV.(pyx.JsonObj)
	if !ok || !isObj || !quality.PtQExists(ssSettingsPath(c)) {
		return nil
	}
	if ssPyEqual(fresh, base) {
		return nil
	}
	merged := ssObjCopy(fresh)
	for _, kv := range mine {
		if bv, in := pyx.JsonObjGet(base, kv.K); in && ssPyEqual(bv, kv.V) {
			continue
		}
		baseEnv, ok1 := pyx.PtQGet(base, "env", nil).(pyx.JsonObj)
		freshEnv, ok2 := pyx.PtQGet(fresh, "env", nil).(pyx.JsonObj)
		val, ok3 := kv.V.(pyx.JsonObj)
		if kv.K == "env" && ok3 && ok1 && ok2 {
			env := ssObjCopy(freshEnv)
			for _, ev := range val {
				if bv, in := pyx.JsonObjGet(baseEnv, ev.K); !in || !ssPyEqual(bv, ev.V) {
					env = quality.JsonObjSet(env, ev.K, ev.V)
				}
			}
			merged = quality.JsonObjSet(merged, "env", env)
		} else {
			merged = quality.JsonObjSet(merged, kv.K, kv.V)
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
func ssMisc2WriteSettingsRemoving(c *ssCtx, data pyx.JsonObj, allowed string) bool {
	return ssMisc2WriteRemovingAs(c, data, allowed, false)
}

// ssMisc2WriteRemovingAs adds user_initiated=True (see ssWriteSettingsUser).
func ssMisc2WriteRemovingAs(c *ssCtx, data pyx.JsonObj, allowed string, user bool) bool {
	return ssMisc2WriteRemovingSet(c, data, []string{allowed}, user)
}

// ssMisc2WriteRemovingSet is _write_settings_atomic(data,
// allow_removing_keys=set(allowed), user_initiated=user) (cleanup licenses two keys).
func ssMisc2WriteRemovingSet(c *ssCtx, data pyx.JsonObj, allowed []string, user bool) bool {
	snap := c.settings.snapshot
	c.settings.snapshot = nil
	c.settings.lastRefusal = ""
	settings := ssSettingsPath(c)
	wait := 0.075
	if user {
		wait = 2.0
	}
	l := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(settings), ".settings.lease"), wait, !user)
	l.ReclaimReleased = user
	if c.dl != nil {
		l.Deadline = platform.PtLeaseDeadline(c.dl.Remaining)
	}
	if !l.Acquire() {
		ssLogSettingsLeaseDenied(c)
		return false
	}
	defer l.Release()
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
		if !c.settings.identityChanged {
			exhausted = false
			break
		}
	}
	if exhausted {
		c.settings.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
		return false
	}
	if c.settings.osError {
		return false
	}
	refusal := c.settings.lastRefusal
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
		if !containsStr(allowed, kv.K) && !ssObjHas(data, kv.K) {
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
		if bv, in := pyx.JsonObjGet(snap.base, kv.K); in && ssPyEqual(bv, kv.V) {
			continue
		}
		merged = quality.JsonObjSet(merged, kv.K, kv.V)
	}
	for _, k := range allowed {
		if !ssObjHas(data, k) {
			merged = ssObjDel(merged, k)
		}
	}
	if ssMisc2WriteLockedSet(c, merged, allowed, &identity) {
		return true
	}
	if c.settings.identityChanged {
		c.settings.lastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
	}
	return false
}
