package settings

// ss_misc2_settings.go: lifecycle._write_settings_atomic(data,
// allow_removing_keys={key}) for one licensed top-level removal (not
// user-initiated: the non-blocking 75 ms lease). ss_settings.go's
// SsWriteSettingsAtomic covers allow_removing_keys=None; this is the same
// flow with the licensed key threaded through the guard, the concurrent
// merge and the re-merge tail:
//
//	_settings_write_guard(data, {key}, dest)     ssMisc2Guard
//	_write_settings_atomic_locked(data, {key})   SsMisc2WriteLocked
//	_merge_concurrent_settings(snap, mine, {key}) ssMisc2Merge
//	_write_settings_atomic(data, {key})          SsMisc2WriteSettingsRemoving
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
		if !SsObjHas(probe, k) {
			probe = append(SsObjCopy(probe), pyx.JsonKV{K: k, V: nil})
		}
	}
	return ssSettingsWriteGuard(probe, dest)
}

// SsMisc2WriteLocked is _write_settings_atomic_locked(data, {allowed}, False, expect).
func SsMisc2WriteLocked(c *SsCtx, data pyx.JsonObj, allowed string, expect *ssFileIdentity) bool {
	return ssMisc2WriteLockedSet(c, data, []string{allowed}, expect)
}

// ssMisc2WriteLockedSet is _write_settings_atomic_locked(data, set(allowed), False, expect).
func ssMisc2WriteLockedSet(c *SsCtx, data pyx.JsonObj, allowed []string, expect *ssFileIdentity) bool {
	c.Settings.identityChanged = false
	c.Settings.OsError = false
	dest := SsResolveLoose(SsSettingsPath(c))
	if ok, why := ssMisc2Guard(data, allowed, dest); !ok {
		c.Settings.LastRefusal = why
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
func ssMisc2Merge(c *SsCtx, snap *SsSettingsSnapshot, mine pyx.JsonObj, allowed []string) pyx.JsonObj {
	if snap == nil || snap.Path != SsResolveLoose(SsSettingsPath(c)) {
		return nil
	}
	base := snap.Base
	for _, kv := range base {
		if !ContainsStr(allowed, kv.K) && !SsObjHas(mine, kv.K) {
			return nil
		}
	}
	freshV, ok := SsReadSettingsChecked(c)
	fresh, isObj := freshV.(pyx.JsonObj)
	if !ok || !isObj || !quality.PtQExists(SsSettingsPath(c)) {
		return nil
	}
	if SsPyEqual(fresh, base) {
		return nil
	}
	merged := SsObjCopy(fresh)
	for _, kv := range mine {
		if bv, in := pyx.JsonObjGet(base, kv.K); in && SsPyEqual(bv, kv.V) {
			continue
		}
		baseEnv, ok1 := pyx.PtQGet(base, "env", nil).(pyx.JsonObj)
		freshEnv, ok2 := pyx.PtQGet(fresh, "env", nil).(pyx.JsonObj)
		val, ok3 := kv.V.(pyx.JsonObj)
		if kv.K == "env" && ok3 && ok1 && ok2 {
			env := SsObjCopy(freshEnv)
			for _, ev := range val {
				if bv, in := pyx.JsonObjGet(baseEnv, ev.K); !in || !SsPyEqual(bv, ev.V) {
					env = quality.JsonObjSet(env, ev.K, ev.V)
				}
			}
			merged = quality.JsonObjSet(merged, "env", env)
		} else {
			merged = quality.JsonObjSet(merged, kv.K, kv.V)
		}
	}
	for _, k := range allowed {
		if !SsObjHas(mine, k) {
			merged = SsObjDel(merged, k)
		}
	}
	return merged
}

// SsMisc2WriteSettingsRemoving is _write_settings_atomic(data,
// allow_removing_keys={allowed}): true iff the write landed.
func SsMisc2WriteSettingsRemoving(c *SsCtx, data pyx.JsonObj, allowed string) bool {
	return SsMisc2WriteRemovingAs(c, data, allowed, false)
}

// SsMisc2WriteRemovingAs adds user_initiated=True (see SsWriteSettingsUser).
func SsMisc2WriteRemovingAs(c *SsCtx, data pyx.JsonObj, allowed string, user bool) bool {
	return SsMisc2WriteRemovingSet(c, data, []string{allowed}, user)
}

// SsMisc2WriteRemovingSet is _write_settings_atomic(data,
// allow_removing_keys=set(allowed), user_initiated=user) (cleanup licenses two keys).
func SsMisc2WriteRemovingSet(c *SsCtx, data pyx.JsonObj, allowed []string, user bool) bool {
	snap := c.Settings.Snapshot
	c.Settings.Snapshot = nil
	c.Settings.LastRefusal = ""
	settings := SsSettingsPath(c)
	wait := 0.075
	if user {
		wait = 2.0
	}
	l := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(settings), ".settings.lease"), wait, !user)
	l.ReclaimReleased = user
	if c.Dl != nil {
		l.Deadline = platform.PtLeaseDeadline(c.Dl.Remaining)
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
			id := SsSettingsFileIdentity(settings)
			identity = &id
		}
		payload := ssMisc2Merge(c, snap, data, allowed)
		if payload == nil {
			payload = data
		}
		if ssMisc2WriteLockedSet(c, payload, allowed, identity) {
			return true
		}
		if !c.Settings.identityChanged {
			exhausted = false
			break
		}
	}
	if exhausted {
		c.Settings.LastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
		return false
	}
	if c.Settings.OsError {
		return false
	}
	refusal := c.Settings.LastRefusal
	refuse := func() bool {
		if refusal != "" {
			ssReportSettingsRefusal(c, refusal)
		}
		return false
	}
	if snap == nil || snap.Path != SsResolveLoose(settings) {
		return refuse()
	}
	for _, kv := range snap.Base {
		if !ContainsStr(allowed, kv.K) && !SsObjHas(data, kv.K) {
			return refuse()
		}
	}
	identity := SsSettingsFileIdentity(settings)
	fresh, ok := SsSettingsReadForWrite(c)
	if !ok {
		return refuse()
	}
	merged := SsObjCopy(fresh)
	for _, kv := range data {
		if bv, in := pyx.JsonObjGet(snap.Base, kv.K); in && SsPyEqual(bv, kv.V) {
			continue
		}
		merged = quality.JsonObjSet(merged, kv.K, kv.V)
	}
	for _, k := range allowed {
		if !SsObjHas(data, k) {
			merged = SsObjDel(merged, k)
		}
	}
	if ssMisc2WriteLockedSet(c, merged, allowed, &identity) {
		return true
	}
	if c.Settings.identityChanged {
		c.Settings.LastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
	}
	return false
}
