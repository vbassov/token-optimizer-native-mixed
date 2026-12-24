package settings

// ss_settings.go: the settings.json read/write primitives the SessionStart
// blocks share (lifecycle.py):
//
//	_read_settings_json_checked (2476)   SsReadSettingsChecked
//	_read_settings_for_write    (2508)   SsSettingsReadForWrite (records the snapshot)
//	_settings_write_guard       (952)    ssSettingsWriteGuard
//	_write_settings_atomic_locked (1125) SsWriteSettingsLocked
//	_merge_concurrent_settings  (1226)   ssMergeConcurrentSettings
//	_write_settings_atomic      (1282)   SsWriteSettingsAtomic
//	_settings_file_identity, _existing_line_ending, _log_settings_lease_denied,
//	_report_settings_write_refusal
//
// Every caller in this port passes allow_removing_keys=None, so the licensed
// removal paths (an empty allowed set) are the only ones reproduced.
// _SETTINGS_WRITE_READ_STATE is thread-local in Python; a hook process runs
// one SessionStart, so it is package state here.
//
// SsPyEqual is Python's == for decoded JSON values.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- Python equality -----------------------------------------------------------

// ssPyNum is a JSON number (or bool) as Python compares it.
func ssPyNum(v any) (isInt bool, i *big.Int, f float64, ok bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return true, big.NewInt(1), 0, true
		}
		return true, big.NewInt(0), 0, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			z, good := new(big.Int).SetString(string(x), 10)
			if !good {
				pyx.Fail("json_int_unparsed")
			}
			return true, z, 0, true
		}
		return false, nil, pyx.FloatOf(x), true
	case float64:
		return false, nil, x, true
	}
	return false, nil, 0, false
}

// SsPyEqual is a == b for values pyx.Loads produces (dict order ignored,
// 1 == 1.0 == True). A NaN compared by value hands off (Python's identity
// shortcut inside containers decides there).
func SsPyEqual(a, b any) bool {
	ai, aI, aF, aNum := ssPyNum(a)
	bi, bI, bF, bNum := ssPyNum(b)
	if aNum || bNum {
		if !aNum || !bNum {
			return false
		}
		if (!ai && math.IsNaN(aF)) || (!bi && math.IsNaN(bF)) {
			pyx.Fail("nan_equality")
		}
		switch {
		case ai && bi:
			return aI.Cmp(bI) == 0
		case !ai && !bi:
			return aF == bF
		case ai:
			return ssIntEqFloat(aI, bF)
		default:
			return ssIntEqFloat(bI, aF)
		}
	}
	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !SsPyEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case pyx.Dict:
		y, ok := b.(pyx.Dict)
		if !ok || len(x) != len(y) {
			return false
		}
		for _, kv := range x {
			v, ok := pyx.DictGet(y, kv.K)
			if !ok || !SsPyEqual(kv.V, v) {
				return false
			}
		}
		return true
	}
	pyx.Fail("equality_of_unexpected_type")
	return false
}

func ssIntEqFloat(i *big.Int, f float64) bool {
	if math.IsInf(f, 0) || f != math.Trunc(f) {
		return false
	}
	bf := new(big.Float).SetInt(i)
	return bf.Cmp(big.NewFloat(f)) == 0
}

// SsObjCopy is dict(o): a shallow copy (quality.JsonObjSet changes its argument).
func SsObjCopy(o pyx.Dict) pyx.Dict {
	return append(pyx.Dict{}, o...)
}

// SsDeepCopy is copy.deepcopy for parsed JSON (objects and lists; scalars are immutable).
func SsDeepCopy(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		out := make(pyx.Dict, len(x))
		for i, kv := range x {
			out[i] = pyx.DictItem{K: kv.K, V: SsDeepCopy(kv.V)}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = SsDeepCopy(e)
		}
		return out
	}
	return v
}

func SsObjHas(o pyx.Dict, k string) bool {
	_, ok := pyx.DictGet(o, k)
	return ok
}

// SsObjDel is d.pop(k, None) on a copy.
func SsObjDel(o pyx.Dict, k string) pyx.Dict {
	out := pyx.Dict{}
	for _, kv := range o {
		if kv.K != k {
			out = append(out, kv)
		}
	}
	return out
}

// ---- paths ----------------------------------------------------------------------

// SsSettingsPath is measure.SETTINGS_PATH (CLAUDE_DIR/settings.json).
func SsSettingsPath(c *SsCtx) string {
	return filepath.Join(c.Env.ClaudeDir, "settings.json")
}

// SsResolveLoose is str(Path(p).resolve(strict=False)) for an existing path
// or a missing leaf under an existing directory.
func SsResolveLoose(p string) string {
	if quality.PtQExists(p) {
		r, ok := platform.ResolveExisting(p)
		if !ok {
			pyx.Fail("path_resolve")
		}
		return r
	}
	dir, ok := platform.ResolveExisting(filepath.Dir(p))
	if !ok {
		pyx.Fail("path_resolve_missing_parent")
	}
	return filepath.Join(dir, filepath.Base(p))
}

// SsIsRegular is _is_regular_file (stat follows symlinks).
func SsIsRegular(p string) bool { return platform.IsFileFollow(p) }

// ---- reads ----------------------------------------------------------------------

// SsReadSettingsChecked is _read_settings_json_checked: (data, ok). A missing
// file is ({}, true); anything unreadable or malformed is ({}, false).
func SsReadSettingsChecked(c *SsCtx) (any, bool) {
	f := platform.ReadJSONOrSkip(SsSettingsPath(c), true)
	switch f.State {
	case platform.JSONFileMissing:
		return pyx.Dict{}, true
	case platform.JsonFileOK:
		return f.V, true
	}
	return pyx.Dict{}, false
}

// SsSettingsSnapshot is the (resolved path, copy) a read for write records.
type SsSettingsSnapshot struct {
	Path string
	Base pyx.Dict
}

// ssSettingsRW is what one run's settings.json read hands to its next write,
// and what that write reports back. It lives on the run's SsCtx (c.settings),
// never in a package variable: a read and the write that merges against it
// must share the context.
//
//   - snapshot: set by SsSettingsReadForWrite, consumed (cleared) by the next
//     ssWriteSettings* / ssMisc2WriteRemoving* call.
//   - lastRefusal: why the last write refused ("" = wrote or not yet tried).
//   - identityChanged: the last locked write lost a race with another saver.
//   - osError: the last locked write failed on an OS error.
type ssSettingsRW struct {
	Snapshot        *SsSettingsSnapshot
	LastRefusal     string
	identityChanged bool
	OsError         bool
}

// SsSettingsReadForWrite is _read_settings_for_write() (allow_missing=False):
// the dict and true, recording the (resolved path, copy) snapshot the write
// merges against in c.settings; ({}, false) for a missing, unreadable or
// non-dict file.
func SsSettingsReadForWrite(c *SsCtx) (pyx.Dict, bool) {
	data, ok := SsReadSettingsChecked(c)
	if !ok {
		return pyx.Dict{}, false
	}
	d, isObj := data.(pyx.Dict)
	if !isObj {
		return pyx.Dict{}, false
	}
	p := SsSettingsPath(c)
	if !quality.PtQExists(p) {
		return pyx.Dict{}, false
	}
	// A deep copy (copy.deepcopy): a caller that edits a nested object in place must still differ from the base,
	// or the three-way merge would see no change of its own and keep the file's version.
	c.Settings.Snapshot = &SsSettingsSnapshot{Path: SsResolveLoose(p), Base: SsDeepCopy(d).(pyx.Dict)}
	return d, true
}

// ---- identity, line ending, refusals ---------------------------------------------

type ssFileIdentity struct {
	present bool
	fi      os.FileInfo
}

// SsSettingsFileIdentity is _settings_file_identity(path).
func SsSettingsFileIdentity(p string) ssFileIdentity {
	st, err := os.Stat(p)
	if err != nil {
		return ssFileIdentity{}
	}
	return ssFileIdentity{present: true, fi: st}
}

func (a ssFileIdentity) equal(b ssFileIdentity) bool {
	if !a.present || !b.present {
		return a.present == b.present
	}
	return a.fi.ModTime().UnixNano() == b.fi.ModTime().UnixNano() && a.fi.Size() == b.fi.Size() && os.SameFile(a.fi, b.fi)
}

// ssExistingLineEnding is _existing_line_ending.
func ssExistingLineEnding(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return "\n"
	}
	defer f.Close()
	buf := make([]byte, 1_048_576)
	n, _ := io.ReadFull(f, buf)
	raw := string(buf[:n])
	crlf := strings.Count(raw, "\r\n")
	if crlf > strings.Count(raw, "\n")-crlf {
		return "\r\n"
	}
	return "\n"
}

const ssSettingsChangedRefusal = "settings.json changed while Token Optimizer was writing it (another " +
	"program saved it twice in a row); nothing was written, your latest edit is kept"

// ssReportSettingsRefusal is _report_settings_write_refusal (stderr).
func ssReportSettingsRefusal(c *SsCtx, why string) {
	c.Warn("  [Token Optimizer] REFUSED settings.json write: " + why + ".\n" +
		"  Nothing was written; your settings.json is untouched. This guard " +
		"exists because a write like this silently erased user settings. " +
		"If the removal was intended, the caller must declare it " +
		"via allow_removing_keys.\n")
}

// ssLogSettingsLeaseDenied is _log_settings_lease_denied: one line in
// DAEMON_LOG_DIR/settings-lease-denials.log (text mode, capped at 1 MiB).
func ssLogSettingsLeaseDenied(c *SsCtx) {
	c.Settings.LastRefusal = "lease denied (another writer holds the settings lock)"
	dir := filepath.Join(c.Snap, "logs")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return
	}
	p := filepath.Join(dir, "settings-lease-denials.log")
	SsCapAppendLog(p, 1<<20)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(time.Now().Format("2006-01-02T15:04:05") + " lease denied\r\n")
	_ = f.Close()
}

// SsCapAppendLog is cache_policy._cap_append_log: a log past maxBytes is
// rotated to .1 (pt_logrotate.go) instead of having its tail rewritten in place.
func SsCapAppendLog(p string, maxBytes int64) {
	platform.RotateLog(p, maxBytes+1) // past maxBytes, as before
}

// ---- the guard and the locked write -------------------------------------------------

// ssSettingsWriteGuard is _settings_write_guard(data, None, dest).
func ssSettingsWriteGuard(data pyx.Dict, dest string) (bool, string) {
	if _, err := os.Lstat(dest); err == nil && !SsIsRegular(dest) {
		return false, "settings.json on disk is not a regular file; cannot prove this write is non-destructive"
	}
	f := platform.ReadJSONOrSkip(dest, true)
	switch f.State {
	case platform.JSONFileMissing:
		return true, "no settings.json on disk; nothing to preserve"
	case platform.JsonFileBadUTF8, platform.JsonFileBadJSON:
		return false, "settings.json on disk is malformed; cannot prove this write is non-destructive"
	case platform.JsonFileReadError, platform.JsonFileNotRegular:
		return false, "settings.json on disk is unreadable (PermissionError); cannot prove this write is non-destructive"
	}
	if st, err := os.Stat(dest); err == nil && st.Mode().Perm()&0o222 == 0 {
		return false, "settings.json has no write bits set -- it was made " +
			"read-only on purpose; refusing to replace a file " +
			"the user froze"
	}
	cur, ok := f.V.(pyx.Dict)
	if !ok {
		return false, "settings.json on disk is not a JSON object; refusing to overwrite"
	}
	var dropped []string
	for _, kv := range cur {
		if !SsObjHas(data, kv.K) {
			dropped = append(dropped, kv.K)
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		return false, "would DROP top-level key(s): " + strings.Join(ssUniq(dropped), ", ")
	}
	curEnv, ok1 := pyx.DictGetOr(cur, "env", nil).(pyx.Dict)
	outEnv, ok2 := pyx.DictGetOr(data, "env", nil).(pyx.Dict)
	if ok1 && ok2 {
		var nested []string
		for _, kv := range curEnv {
			if !SsObjHas(outEnv, kv.K) {
				nested = append(nested, "env."+kv.K)
			}
		}
		if len(nested) > 0 {
			sort.Strings(nested)
			return false, "would DROP env var(s): " + strings.Join(ssUniq(nested), ", ")
		}
	}
	return true, "ok"
}

func ssUniq(sorted []string) []string {
	var out []string
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// SsWriteSettingsLocked is _write_settings_atomic_locked(data, None, report,
// expect): the settings lease must be held.
func SsWriteSettingsLocked(c *SsCtx, data pyx.Dict, report bool, expect *ssFileIdentity) bool {
	c.Settings.identityChanged = false
	c.Settings.OsError = false
	dest := SsResolveLoose(SsSettingsPath(c))
	if ok, why := ssSettingsWriteGuard(data, dest); !ok {
		c.Settings.LastRefusal = why
		if report {
			ssReportSettingsRefusal(c, why)
		}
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

// ssReplaceSettings renames tmp over dest while dest still has the identity
// expect (nil: the identity it has now), checked again before every retry so
// a busy settings.json that Claude Code rewrites meanwhile keeps its new
// content. A changed identity sets identityChanged; other failures are noted.
func ssReplaceSettings(c *SsCtx, tmp, dest string, expect *ssFileIdentity) bool {
	want := expect
	if want == nil {
		id := SsSettingsFileIdentity(dest)
		want = &id
	}
	err := platform.ReplaceFileIf(tmp, dest, func() bool { return SsSettingsFileIdentity(dest).equal(*want) })
	if errors.Is(err, platform.ErrReplaceTargetChanged) {
		c.Settings.identityChanged = true
		return false
	}
	if err != nil {
		ssNoteSettingsOSError(c, err)
		return false
	}
	return true
}

func ssNoteSettingsOSError(c *SsCtx, err error) {
	hint := ""
	if errors.Is(err, fs.ErrPermission) {
		hint = "; another program may have it open"
	}
	c.Settings.LastRefusal = "could not write settings.json (" + err.Error() + ")" + hint
	c.Settings.OsError = true
}

// ssMergeConcurrentSettings is _merge_concurrent_settings(snapshot, mine, None).
func ssMergeConcurrentSettings(c *SsCtx, snap *SsSettingsSnapshot, mine pyx.Dict) pyx.Dict {
	if snap == nil {
		return nil
	}
	if snap.Path != SsResolveLoose(SsSettingsPath(c)) {
		return nil
	}
	base := snap.Base
	for _, kv := range base {
		if !SsObjHas(mine, kv.K) {
			return nil
		}
	}
	freshV, ok := SsReadSettingsChecked(c)
	fresh, isObj := freshV.(pyx.Dict)
	if !ok || !isObj || !quality.PtQExists(SsSettingsPath(c)) {
		return nil
	}
	if SsPyEqual(fresh, base) {
		return nil
	}
	return ssMergeMine(base, fresh, mine)
}

// ssMergedMaps are the top-level maps merged entry by entry: two writers
// adding or editing different entries both keep theirs. _disabledMcpServers is
// where a server leaving mcpServers goes, so it is one of them.
var ssMergedMaps = []string{"env", "mcpServers", "_disabledMcpServers"}

// ssMergeEntry reads o[key] as a map to merge (absent: empty); ok=false: it
// is something else.
func ssMergeEntry(o pyx.Dict, key string) (pyx.Dict, bool) {
	v, has := pyx.DictGet(o, key)
	if !has {
		return pyx.Dict{}, true
	}
	d, ok := v.(pyx.Dict)
	return d, ok
}

// ssMergeMine applies what mine changed against base on top of fresh: the
// changed top-level values, and in ssMergedMaps only the entries added,
// changed or deleted.
func ssMergeMine(base, fresh, mine pyx.Dict) pyx.Dict {
	merged := SsObjCopy(fresh)
	for _, kv := range mine {
		if bv, in := pyx.DictGet(base, kv.K); in && SsPyEqual(bv, kv.V) {
			continue
		}
		val, ok := kv.V.(pyx.Dict)
		was, okB := ssMergeEntry(base, kv.K)
		now, okF := ssMergeEntry(fresh, kv.K)
		if !ContainsStr(ssMergedMaps, kv.K) || !ok || !okB || !okF {
			merged = quality.JsonObjSet(merged, kv.K, kv.V)
			continue
		}
		out := SsObjCopy(now)
		for _, ev := range val {
			if bv, in := pyx.DictGet(was, ev.K); !in || !SsPyEqual(bv, ev.V) {
				out = quality.JsonObjSet(out, ev.K, ev.V)
			}
		}
		for _, ev := range was {
			if !SsObjHas(val, ev.K) {
				out = SsObjDel(out, ev.K)
			}
		}
		merged = quality.JsonObjSet(merged, kv.K, out)
	}
	return merged
}

// ssMergeRemoved drops the licensed key mine removed; of a merged map, only
// the entries base had, so one another writer added survives.
func ssMergeRemoved(merged, base pyx.Dict, key string) pyx.Dict {
	was, okB := ssMergeEntry(base, key)
	now, okN := ssMergeEntry(merged, key)
	if ContainsStr(ssMergedMaps, key) && okB && okN {
		left := SsObjCopy(now)
		for _, ev := range was {
			left = SsObjDel(left, ev.K)
		}
		if len(left) > 0 {
			return quality.JsonObjSet(merged, key, left)
		}
	}
	return SsObjDel(merged, key)
}

// SsWriteSettingsAtomic is _write_settings_atomic(data) (no licensed removals,
// not user-initiated): the 75 ms cohort-throttled lease, two merge tries
// against concurrent saves, then the refusal / re-merge tail.
func SsWriteSettingsAtomic(c *SsCtx, data pyx.Dict) bool {
	return ssWriteSettingsAs(c, data, false)
}

// SsWriteSettingsUser is _write_settings_atomic(data, user_initiated=True): a
// command the user typed waits up to 2 s, skips the cohort throttle and takes
// over a released lease.
func SsWriteSettingsUser(c *SsCtx, data pyx.Dict) bool {
	return ssWriteSettingsAs(c, data, true)
}

func ssWriteSettingsAs(c *SsCtx, data pyx.Dict, user bool) bool {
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
		l.Deadline = platform.LeaseDeadline(c.Dl.Remaining)
	}
	if !l.Acquire() {
		ssLogSettingsLeaseDenied(c)
		return false
	}
	defer l.Release()
	exhausted := true
	for attempt := 0; attempt < 2; attempt++ {
		var identity *ssFileIdentity
		if snap != nil {
			id := SsSettingsFileIdentity(settings)
			identity = &id
		}
		payload := ssMergeConcurrentSettings(c, snap, data)
		if payload == nil {
			payload = data
		}
		if SsWriteSettingsLocked(c, payload, false, identity) {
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
	if snap == nil {
		return refuse()
	}
	if snap.Path != SsResolveLoose(settings) {
		return refuse()
	}
	for _, kv := range snap.Base {
		if !SsObjHas(data, kv.K) {
			return refuse()
		}
	}
	identity := SsSettingsFileIdentity(settings)
	fresh, ok := SsSettingsReadForWrite(c)
	if !ok {
		return refuse()
	}
	merged := ssMergeMine(snap.Base, fresh, data)
	if SsWriteSettingsLocked(c, merged, false, &identity) {
		return true
	}
	if c.Settings.identityChanged {
		c.Settings.LastRefusal = ssSettingsChangedRefusal
		ssReportSettingsRefusal(c, ssSettingsChangedRefusal)
	}
	return false
}
