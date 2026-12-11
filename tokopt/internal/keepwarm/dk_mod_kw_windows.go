//go:build windows

package keepwarm

// dk_mod_kw_windows.go: the keep-warm helpers mod-action books with:
// keepwarm_rearm.writer_lock / state_lock / verify_spend (the OS lock plus
// hook_runtime.LeaseLock with may_reclaim_active), keepwarm_auto.read_ledger,
// cache_policy._keepwarm_load_ledger_rows / load_keepwarm_records /
// _valid_keepwarm_record / _keepwarm_last_usage (keepwarm_safety.usage_lines)
// / _keepwarm_ttl_kind / _keepwarm_prefix_proxy / _keepwarm_ping_cost_est /
// _keepwarm_pause_key, keepwarm_safety._pending_attempt,
// keepwarm_auto.proof_ok and mod_action_booking._append / _compatible.

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dkModTailBytes = 65536 // keepwarm_safety.usage_lines' byte suffix
	dkModTailLines = 400   // measure._KEEPWARM_TAIL_LINES
)

func (c *DkModCtx) LedgerPath() string  { return filepath.Join(c.Snap, "keepwarm_ledger.jsonl") }
func (c *DkModCtx) SidecarPath() string { return filepath.Join(c.Snap, "keepwarm_pauses_v2.jsonl") }

// ---- locks ---------------------------------------------------------------------

// DkModOSLock is keepwarm_rearm.os_lock(path, timeout): the locked file, nil
// when busy or unusable (both falsy for every caller here).
func DkModOSLock(path string, timeout float64) *os.File {
	f, _ := dkModOSLockState(path, timeout)
	return f
}

// dkModOSLockState is os_lock with its two falsy values told apart: unusable
// is true for None (unusable storage), false for False (busy).
func dkModOSLockState(path string, timeout float64) (f *os.File, unusable bool) {
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return nil, true
	}
	if _, err := os.Lstat(path); err == nil {
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			return nil, true
		}
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, true
	}
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, true
	}
	deadline := time.Now().Add(time.Duration(timeout * float64(time.Second)))
	for {
		if SsWinLockByte0(f) {
			return f, false
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dkModWriter is the writer_lock(facade, 2.0) context.
type dkModWriter struct {
	osf   *os.File
	lease *platform.PtLease
	Ok    bool // the yielded value is truthy (the lease)
	none  bool // the yielded value is None (unusable storage), not False (busy)
}

func (c *DkModCtx) WriterLock() *dkModWriter {
	w := &dkModWriter{}
	path := filepath.Join(c.Snap, ".keepwarm_state.lock")
	until := time.Now().Add(2 * time.Second)
	if w.osf, w.none = dkModOSLockState(path, 2.0); w.osf == nil {
		return w
	}
	// Already behind the OS lock on .keepwarm_state.lock: a plain lease.
	l := platform.NewPtLease(path+".lease", max(0, time.Until(until).Seconds()), false)
	l.ReclaimReleased = true
	w.lease = l
	ok, storage := dkModLeaseAcquire(l)
	if !ok {
		w.none = storage
		return w
	}
	displaced, err := dkModDisplaced(l)
	w.Ok = err == nil && !displaced
	w.none = err != nil
	return w
}

// close leaves the lease, then the OS lock.
func (w *dkModWriter) Close() {
	if w.lease != nil {
		w.lease.Release()
	}
	if w.osf != nil {
		_ = w.osf.Close()
	}
}

// verifySpend is keepwarm_rearm.verify_spend(lease).
func (w *dkModWriter) VerifySpend() {
	a, err := os.Stat(w.lease.Path)
	if err != nil {
		DkModRaiseOS(err, true)
	}
	b, err := os.Stat(w.lease.Owner)
	if err != nil {
		DkModRaiseOS(err, true)
	}
	if !os.SameFile(a, b) {
		DkModRaise("OSError")
	}
}

// stateLock is facade._keepwarm_lock() in the CLI (no runner deadline).
func (c *DkModCtx) StateLock() *os.File {
	return DkModOSLock(filepath.Join(c.Snap, ".keepwarm-pauses-v2.lock"), 0.075)
}

// dkModLeaseAcquire is LeaseLock.acquire() with may_reclaim_active; storage
// is lease.storage_error when it fails.
func dkModLeaseAcquire(l *platform.PtLease) (ok, storage bool) {
	if os.MkdirAll(filepath.Dir(l.Path), 0o777) != nil {
		return false, true
	}
	stop := time.Now().Add(time.Duration(l.AcquireTimeout * float64(time.Second)))
	for {
		switch l.TryCreate() {
		case 1:
			return true, false
		case -1:
			return false, true
		}
		if dkModReclaim(l) {
			if r := l.TryCreate(); r != 0 {
				return r == 1, r == -1
			}
		}
		if !time.Now().Before(stop) {
			return false, false
		}
		time.Sleep(min(time.Until(stop), time.Duration((0.004+mrand.Float64()*0.008)*float64(time.Second))))
	}
}

// dkModReclaim is LeaseLock._reclaim_if_expired with
// may_reclaim_active=lambda owner: not _legacy_writer_alive(owner): a lease
// still held is taken at once unless a legacy writer may still own it.
func dkModReclaim(l *platform.PtLease) bool {
	owner := l.ReadOwner()
	if owner == nil {
		before, err := os.Lstat(l.Path)
		if err != nil {
			return false
		}
		if platform.PtNow() <= float64(before.ModTime().UnixNano())/1e9+0.25 {
			return false
		}
		raw, err := os.ReadFile(l.Path)
		if err != nil {
			return false
		}
		after, err := os.Lstat(l.Path)
		if err != nil || !os.SameFile(before, after) || int64(len(raw)) != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return false
		}
		gen := "malformed:" + platform.PtStatGeneration(l.Path, before)
		return l.ReclaimPath(gen, func(claim string) bool {
			st, err := os.Lstat(claim)
			if err != nil || st.Size() != before.Size() || !st.ModTime().Equal(before.ModTime()) {
				return false
			}
			b, err := os.ReadFile(claim)
			return err == nil && string(b) == string(raw)
		})
	}
	now := platform.PtNow()
	if owner.Created > now+0.25 {
		return false
	}
	if owner.Released {
		samePid := false
		if n, ok := owner.Pid.(json.Number); ok && string(n) == strconv.Itoa(os.Getpid()) {
			samePid = true
		}
		if !samePid && now <= owner.Reuse && !l.ReclaimReleased {
			return false
		}
	} else if owner.Expires != math.MaxFloat64 && dkModPidAlive(owner.Pid) {
		return false // _legacy_writer_alive(owner)
	}
	return l.ReclaimPath("owner:"+owner.Nonce, func(claim string) bool {
		raw, err := os.ReadFile(claim)
		if err != nil {
			return false
		}
		m, ok := platform.PtParsePayload(raw)
		if !ok {
			return false
		}
		n, _ := m["nonce"].(string)
		return n == owner.Nonce
	})
}

// dkModPidAlive is `type(pid) is int and 0 < pid < 2**31 and not owner_is_gone(pid)`.
func dkModPidAlive(pid any) bool {
	n, ok := pid.(json.Number)
	if !ok || !pyx.NumberIsInt(n) {
		return false
	}
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v <= 0 || v >= 1<<31 {
		return false
	}
	return !SsWinOwnerIsGone(v)
}

// dkModLegacyAlive is keepwarm_rearm._legacy_writer_alive(owner) for a raw
// candidate dict.
func dkModLegacyAlive(o pyx.JsonObj) bool {
	if DkModEq(pyx.PtQGet(o, "expires_wall", nil), math.MaxFloat64) || pyx.PtQTruthy(pyx.PtQGet(o, "released", nil)) {
		return false
	}
	return dkModPidAlive(pyx.PtQGet(o, "pid", nil))
}

// dkModDisplaced is keepwarm_rearm._displaced_legacy_writer(lease); err is
// the OSError that makes the lock unavailable (None).
func dkModDisplaced(l *platform.PtLease) (bool, error) {
	dir := filepath.Dir(l.Path)
	prefix := "." + filepath.Base(l.Path) + ".candidate-"
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, en := range ents {
		name := en.Name()
		if !strings.HasPrefix(name, prefix) || name == prefix+l.Nonce || !en.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, err
		}
		if !utf8.Valid(raw) {
			continue // UnicodeDecodeError is a ValueError
		}
		v, jerr := pyx.JsonLoads(DkModUniversal(string(raw)))
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("lease candidate JSON this port cannot judge")
		}
		if o, isD := v.(pyx.JsonObj); jerr == nil && isD && dkModLegacyAlive(o) {
			return true, nil
		}
	}
	return false, nil
}

// ---- ledger and sidecar ------------------------------------------------------------

// dkModRows parses JSON lines; strict is read_ledger(strict=True) (ok=false
// where it raises), else blank, broken and non-dict lines are skipped.
// keepLine filters / rewrites a line first (load_keepwarm_records strips it).
func dkModRows(data []byte, strict bool, what string) ([]pyx.JsonObj, bool) {
	if !utf8.Valid(data) {
		if strict {
			return nil, false // UnicodeDecodeError
		}
		data = []byte(pyx.CmDecodeUTF8Replace(data)) // errors='replace'
	}
	var rows []pyx.JsonObj
	for _, line := range DkModTextLines(string(data)) {
		if pyx.StripSpace(line) == "" {
			continue
		}
		// quality.ColTSLoads: a huge int is a ValueError (skipped, or raised when strict).
		v, err := quality.ColTSLoads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail(what + " JSON nested deeper than this port reads")
		}
		if err == nil && quality.ColTSHasSurrogate(v) {
			pyx.PtQFail("a lone surrogate escape in the " + what)
		}
		o, isD := v.(pyx.JsonObj)
		if err != nil || !isD {
			if strict {
				return nil, false
			}
			continue
		}
		rows = append(rows, o)
	}
	return rows, true
}

// loadLedgerRows is facade._keepwarm_load_ledger_rows().
func (c *DkModCtx) LoadLedgerRows() []pyx.JsonObj {
	data, err := os.ReadFile(c.LedgerPath())
	if err != nil {
		return nil
	}
	rows, _ := dkModRows(data, false, "keep-warm ledger")
	return rows
}

// readLedgerStrict is keepwarm_auto.read_ledger(path) with accounting_error:
// a reason when it raises. Python's open/read errors carry no winerror, so
// every failure is "accounting-unavailable".
func (c *DkModCtx) ReadLedgerStrict() ([]pyx.JsonObj, string) {
	path := c.LedgerPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !platform.IsSymlink(path) {
			return nil, ""
		}
		return nil, "accounting-unavailable"
	}
	rows, ok := dkModRows(data, true, "keep-warm ledger")
	if !ok {
		return nil, "accounting-unavailable"
	}
	return rows, ""
}

// loadArms is facade.load_keepwarm_records().
func (c *DkModCtx) LoadArms() []pyx.JsonObj {
	data, err := os.ReadFile(c.SidecarPath())
	if err != nil {
		return nil
	}
	var out []pyx.JsonObj
	for _, line := range DkModTextLines(pyx.CmDecodeUTF8Replace(data)) { // errors='replace'
		s := pyx.StripSpace(line)
		if s == "" {
			continue
		}
		v, err := quality.ColTSLoads(s) // a huge int is the ValueError the loop skips
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("keep-warm sidecar JSON nested deeper than this port reads")
		}
		if err == nil && quality.ColTSHasSurrogate(v) {
			pyx.PtQFail("a lone surrogate escape in the keep-warm sidecar")
		}
		if err == nil && dkModValidArm(v) {
			out = append(out, v.(pyx.JsonObj))
		}
	}
	return out
}

// dkModValidArm is cache_policy._valid_keepwarm_record(rec).
func dkModValidArm(v any) bool {
	o, ok := v.(pyx.JsonObj)
	if !ok {
		return false
	}
	if sid, ok := pyx.PtQGet(o, "session_id", nil).(string); !ok || sid == "" || !pyx.PtQTruthy(pyx.PtQGet(o, "transcript_path", nil)) {
		return false
	}
	if _, has := pyx.JsonObjGet(o, "ts"); !has {
		return false
	}
	for _, k := range []string{"ts", "last_turn_ts", "transcript_mtime"} {
		x, has := pyx.JsonObjGet(o, k)
		if !has {
			continue
		}
		f, st := pyx.FloatAny(x)
		if st != pyx.FloatOK || !DkModFinite64(f) {
			return false
		}
	}
	return true
}

// DkModAppend is mod_action_booking._append(path, row): the file is opened
// (created) before json.dumps(allow_nan=False) can raise.
func DkModAppend(path string, row pyx.JsonObj) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		DkModRaiseOS(err, true)
	}
	defer f.Close()
	if !dkModFinite(row) {
		DkModRaise("ValueError")
	}
	var b strings.Builder
	codemap.CmDumpsCompact(&b, row)
	b.WriteString("\r\n")
	if _, err := f.WriteString(b.String()); err != nil {
		DkModRaiseOS(err, true)
	}
}

// DkModCompatible is mod_action_booking._compatible(rows, sid).
func DkModCompatible(rows []pyx.JsonObj, sid string) bool {
	for _, r := range rows {
		if !DkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) || !DkModStrIs(pyx.PtQGet(r, "action", nil), "warm") {
			return false
		}
	}
	return true
}

// DkModByAction is [r for r in rows if r.get('action_id') == ident].
func DkModByAction(rows []pyx.JsonObj, ident string) []pyx.JsonObj {
	var out []pyx.JsonObj
	for _, r := range rows {
		if DkModStrIs(pyx.PtQGet(r, "action_id", nil), ident) {
			out = append(out, r)
		}
	}
	return out
}

// DkModAnyStatus is any(r.get('status') == status for r in rows).
func DkModAnyStatus(rows []pyx.JsonObj, status string) bool {
	for _, r := range rows {
		if DkModStrIs(pyx.PtQGet(r, "status", nil), status) {
			return true
		}
	}
	return false
}

// DkModPendingAttempt is keepwarm_safety._pending_attempt(rows, sid, now).
func DkModPendingAttempt(rows []pyx.JsonObj, sid string, now float64) bool {
	pending := map[string]bool{}
	for _, r := range rows {
		if !DkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) {
			continue
		}
		aid := pyx.PtQGet(r, "action_id", nil)
		if !pyx.PtQTruthy(aid) || !DkModStrIs(pyx.PtQGet(r, "status", nil), "firing") {
			continue
		}
		tv, has := pyx.JsonObjGet(r, "ts")
		if !has {
			DkModRaise("KeyError")
		}
		if ts := DkModFloat(tv); now-600 < ts && ts <= now {
			switch x := aid.(type) {
			case string:
				pending[x] = true
			case []any, pyx.JsonObj:
				DkModRaise("TypeError") // unhashable
			default:
				pyx.PtQFail("non-str action_id in the pending set")
			}
		}
	}
	finished := map[string]bool{}
	for _, r := range rows {
		if !DkModStrIs(pyx.PtQGet(r, "session_id", nil), sid) {
			continue
		}
		switch st, _ := pyx.PtQGet(r, "status", nil).(string); st {
		case "ok", "error", "timeout", "cancelled", "unproved":
		default:
			continue
		}
		switch x := pyx.PtQGet(r, "action_id", nil).(type) {
		case string:
			finished[x] = true
		case []any, pyx.JsonObj:
			DkModRaise("TypeError")
		}
	}
	for k := range pending {
		if !finished[k] {
			return true
		}
	}
	return false
}

// DkModProofOK is keepwarm_auto.proof_ok(usage, context_tokens).
func DkModProofOK(usage pyx.JsonObj, ctxV any) bool {
	n, ok := ctxV.(json.Number)
	if !ok || !pyx.NumberIsInt(n) {
		return false
	}
	ctx, ok := new(big.Int).SetString(string(n), 10)
	if !ok || ctx.Sign() <= 0 {
		return false
	}
	read, okR := DkModPyInt(pyx.PtQGet(usage, "cache_read_input_tokens", nil))
	write, okW := DkModPyInt(pyx.PtQGet(usage, "cache_creation_input_tokens", nil))
	if !okR || !okW || write < 0 {
		return false
	}
	mul := func(k int64, x *big.Int) *big.Int { return new(big.Int).Mul(big.NewInt(k), x) }
	return mul(100, big.NewInt(read)).Cmp(mul(90, ctx)) >= 0 && mul(100, big.NewInt(write)).Cmp(mul(5, ctx)) <= 0
}

// DkModPauseKey is facade._keepwarm_pause_key(sid, ts): "%s|%.0f".
func DkModPauseKey(sid string, ts any) string {
	f := 0.0
	if pyx.PtQTruthy(ts) {
		if v, st := pyx.FloatAny(ts); st == pyx.FloatOK {
			f = v
		}
	}
	var s string
	switch {
	case math.IsNaN(f):
		s = "nan"
	case math.IsInf(f, 1):
		s = "inf"
	case math.IsInf(f, -1):
		s = "-inf"
	default:
		s = strconv.FormatFloat(f, 'f', 0, 64)
	}
	return sid + "|" + s
}

// ---- transcript usage ------------------------------------------------------------

// dkModSplitLines is bytes.splitlines() ("\n", "\r", "\r\n").
func dkModSplitLines(b []byte) [][]byte {
	var out [][]byte
	for i, n := 0, len(b); i < n; {
		j := i
		for j < n && b[j] != '\n' && b[j] != '\r' {
			j++
		}
		out = append(out, b[i:j])
		switch {
		case j+1 < n && b[j] == '\r' && b[j+1] == '\n':
			j += 2
		case j < n:
			j++
		}
		i = j
	}
	return out
}

// lastUsage is facade._keepwarm_last_usage(path): (usage, model, timestamp).
func (c *DkModCtx) LastUsage(path string) (pyx.JsonObj, any, any, bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, false
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		_ = f.Close()
		return nil, nil, nil, false
	}
	start := max(0, size-dkModTailBytes)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, nil, nil, false
	}
	buf := make([]byte, dkModTailBytes)
	n, err := io.ReadFull(f, buf)
	_ = f.Close()
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, nil, nil, false
	}
	lines := dkModSplitLines(buf[:n])
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	tail := lines
	if len(tail) > dkModTailLines {
		tail = tail[len(tail)-dkModTailLines:]
	}
	for i := len(tail) - 1; i >= 0; i-- {
		// line.decode('utf-8', errors='replace')
		if u, m, ts, ok := dkModUsageOf(pyx.CmDecodeUTF8Replace(tail[i])); ok {
			return u, m, ts, true
		}
	}
	if start > 0 && len(lines) < dkModTailLines {
		data, err := os.ReadFile(path) // _keepwarm_read_tail(path): every line
		if err != nil {
			return nil, nil, nil, false
		}
		// open(errors="replace"): the whole text decodes before the
		// newline translation, as the incremental decoder does.
		all := DkModTextLines(pyx.CmDecodeUTF8Replace(data))
		for i := len(all) - 1; i >= 0; i-- {
			if u, m, ts, ok := dkModUsageOf(all[i]); ok {
				return u, m, ts, true
			}
		}
	}
	return nil, nil, nil, false
}

// dkModUsageOf is one step of _keepwarm_last_usage's loop.
func dkModUsageOf(line string) (pyx.JsonObj, any, any, bool) {
	// quality.ColTSLoads: a huge int is the ValueError the loop skips.
	v, err := quality.ColTSLoads(line)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("transcript JSON nested deeper than this port reads")
	}
	rec, isD := v.(pyx.JsonObj)
	if err != nil || !isD {
		return nil, nil, nil, false
	}
	if !DkModStrIs(pyx.PtQGet(rec, "type", nil), "assistant") || pyx.PtQTruthy(pyx.PtQGet(rec, "isSidechain", nil)) ||
		pyx.PtQTruthy(pyx.PtQGet(rec, "agentId", nil)) || pyx.PtQTruthy(pyx.PtQGet(rec, "teamName", nil)) {
		return nil, nil, nil, false
	}
	msg, isD := pyx.PtQGet(rec, "message", pyx.JsonObj{}).(pyx.JsonObj)
	if !isD || DkModStrIs(pyx.PtQGet(msg, "model", nil), "<synthetic>") {
		return nil, nil, nil, false
	}
	u, isD := pyx.PtQGet(msg, "usage", pyx.JsonObj{}).(pyx.JsonObj)
	if !isD || len(u) == 0 {
		return nil, nil, nil, false
	}
	model := DkModOr(pyx.PtQGet(msg, "model", nil), pyx.PtQGet(rec, "model", nil))
	ts := DkModOr(pyx.PtQGet(rec, "timestamp", nil), pyx.PtQGet(rec, "ts", nil))
	if quality.ColTSHasSurrogate(u) || quality.ColTSHasSurrogate(model) || quality.ColTSHasSurrogate(ts) {
		pyx.PtQFail("a lone surrogate escape in the transcript's last usage, model or time")
	}
	return u, model, ts, true
}

// DkModTTL is facade._keepwarm_ttl_kind(usage).
func DkModTTL(u pyx.JsonObj) string {
	cc, _ := pyx.PtQGet(u, "cache_creation", nil).(pyx.JsonObj)
	count := func(k string) int64 {
		return DkModIntOf(DkModOr(DkModOr(pyx.PtQGet(cc, k, int64(0)), pyx.PtQGet(u, k, int64(0))), int64(0)))
	}
	h := count("ephemeral_1h_input_tokens")
	m := count("ephemeral_5m_input_tokens")
	switch {
	case h > m:
		return "1h"
	case m > h:
		return "5m"
	}
	return "unknown"
}

// dkModPrefix is facade._keepwarm_prefix_proxy(usage).
func dkModPrefix(u pyx.JsonObj) int64 {
	cu, ok := quality.PtQContextUsage(u).(pyx.JsonObj)
	if !ok {
		return 0
	}
	return quality.PtQContextTokenCount(cu) - pyx.PtQSafeInt(pyx.PtQGet(cu, "input_tokens", nil))
}

// pingCostEst is facade._keepwarm_ping_cost_est(prefix, model): the
// anthropic tier's rates, the model normalized or "sonnet".
func (c *DkModCtx) PingCostEst(prefix int64, model string) float64 {
	cards := c.AllPrices()["anthropic"].Models
	key := "sonnet"
	if model != "" {
		if n, ok := prices.ColNormalizeModelName(model); ok {
			if _, in := cards[n]; in {
				key = n
			}
		}
	}
	readRate := cards[key]["cache_read"] / 1_000_000
	inputRate := cards[key]["input"] / 1_000_000
	p := float64(max(0, prefix))
	return float64(float64(p*readRate)*1.05) + float64(1000*inputRate)
}
