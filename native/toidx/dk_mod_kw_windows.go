//go:build windows

package main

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
)

const (
	dkModTailBytes = 65536 // keepwarm_safety.usage_lines' byte suffix
	dkModTailLines = 400   // measure._KEEPWARM_TAIL_LINES
)

func (c *dkModCtx) ledgerPath() string  { return filepath.Join(c.snap, "keepwarm_ledger.jsonl") }
func (c *dkModCtx) sidecarPath() string { return filepath.Join(c.snap, "keepwarm_pauses_v2.jsonl") }

// ---- locks ---------------------------------------------------------------------

// dkModOSLock is keepwarm_rearm.os_lock(path, timeout): the locked file, nil
// when busy or unusable (both falsy for every caller here).
func dkModOSLock(path string, timeout float64) *os.File {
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
		if ssWinLockByte0(f) {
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
	lease *ptLease
	ok    bool // the yielded value is truthy (the lease)
	none  bool // the yielded value is None (unusable storage), not False (busy)
}

func (c *dkModCtx) writerLock() *dkModWriter {
	w := &dkModWriter{}
	path := filepath.Join(c.snap, ".keepwarm_state.lock")
	until := time.Now().Add(2 * time.Second)
	if w.osf, w.none = dkModOSLockState(path, 2.0); w.osf == nil {
		return w
	}
	// Already behind the OS lock on .keepwarm_state.lock: a plain lease.
	l := newPtLease(path+".lease", max(0, time.Until(until).Seconds()), false)
	l.reclaimReleased = true
	w.lease = l
	ok, storage := dkModLeaseAcquire(l)
	if !ok {
		w.none = storage
		return w
	}
	displaced, err := dkModDisplaced(l)
	w.ok = err == nil && !displaced
	w.none = err != nil
	return w
}

// close leaves the lease, then the OS lock.
func (w *dkModWriter) close() {
	if w.lease != nil {
		w.lease.release()
	}
	if w.osf != nil {
		_ = w.osf.Close()
	}
}

// verifySpend is keepwarm_rearm.verify_spend(lease).
func (w *dkModWriter) verifySpend() {
	a, err := os.Stat(w.lease.path)
	if err != nil {
		dkModRaiseOS(err, true)
	}
	b, err := os.Stat(w.lease.owner)
	if err != nil {
		dkModRaiseOS(err, true)
	}
	if !os.SameFile(a, b) {
		dkModRaise("OSError")
	}
}

// stateLock is facade._keepwarm_lock() in the CLI (no runner deadline).
func (c *dkModCtx) stateLock() *os.File {
	return dkModOSLock(filepath.Join(c.snap, ".keepwarm-pauses-v2.lock"), 0.075)
}

// dkModLeaseAcquire is LeaseLock.acquire() with may_reclaim_active; storage
// is lease.storage_error when it fails.
func dkModLeaseAcquire(l *ptLease) (ok, storage bool) {
	if os.MkdirAll(filepath.Dir(l.path), 0o777) != nil {
		return false, true
	}
	stop := time.Now().Add(time.Duration(l.acquireTimeout * float64(time.Second)))
	for {
		switch l.tryCreate() {
		case 1:
			return true, false
		case -1:
			return false, true
		}
		if dkModReclaim(l) {
			if r := l.tryCreate(); r != 0 {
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
func dkModReclaim(l *ptLease) bool {
	owner := l.readOwner()
	if owner == nil {
		before, err := os.Lstat(l.path)
		if err != nil {
			return false
		}
		if ptNow() <= float64(before.ModTime().UnixNano())/1e9+0.25 {
			return false
		}
		raw, err := os.ReadFile(l.path)
		if err != nil {
			return false
		}
		after, err := os.Lstat(l.path)
		if err != nil || !os.SameFile(before, after) || int64(len(raw)) != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return false
		}
		gen := "malformed:" + ptStatGeneration(l.path, before)
		return l.reclaimPath(gen, func(claim string) bool {
			st, err := os.Lstat(claim)
			if err != nil || st.Size() != before.Size() || !st.ModTime().Equal(before.ModTime()) {
				return false
			}
			b, err := os.ReadFile(claim)
			return err == nil && string(b) == string(raw)
		})
	}
	now := ptNow()
	if owner.created > now+0.25 {
		return false
	}
	if owner.released {
		samePid := false
		if n, ok := owner.pid.(json.Number); ok && string(n) == strconv.Itoa(os.Getpid()) {
			samePid = true
		}
		if !samePid && now <= owner.reuse && !l.reclaimReleased {
			return false
		}
	} else if owner.expires != math.MaxFloat64 && dkModPidAlive(owner.pid) {
		return false // _legacy_writer_alive(owner)
	}
	return l.reclaimPath("owner:"+owner.nonce, func(claim string) bool {
		raw, err := os.ReadFile(claim)
		if err != nil {
			return false
		}
		m, ok := ptParsePayload(raw)
		if !ok {
			return false
		}
		n, _ := m["nonce"].(string)
		return n == owner.nonce
	})
}

// dkModPidAlive is `type(pid) is int and 0 < pid < 2**31 and not owner_is_gone(pid)`.
func dkModPidAlive(pid any) bool {
	n, ok := pid.(json.Number)
	if !ok || !pyNumberIsInt(n) {
		return false
	}
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil || v <= 0 || v >= 1<<31 {
		return false
	}
	return !ssWinOwnerIsGone(v)
}

// dkModLegacyAlive is keepwarm_rearm._legacy_writer_alive(owner) for a raw
// candidate dict.
func dkModLegacyAlive(o jsonObj) bool {
	if dkModEq(ptQGet(o, "expires_wall", nil), math.MaxFloat64) || ptQTruthy(ptQGet(o, "released", nil)) {
		return false
	}
	return dkModPidAlive(ptQGet(o, "pid", nil))
}

// dkModDisplaced is keepwarm_rearm._displaced_legacy_writer(lease); err is
// the OSError that makes the lock unavailable (None).
func dkModDisplaced(l *ptLease) (bool, error) {
	dir := filepath.Dir(l.path)
	prefix := "." + filepath.Base(l.path) + ".candidate-"
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, en := range ents {
		name := en.Name()
		if !strings.HasPrefix(name, prefix) || name == prefix+l.nonce || !en.Type().IsRegular() {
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
		v, jerr := jsonLoads(dkModUniversal(string(raw)))
		if jerr == errPyJSONUnsure {
			ptQFail("lease candidate JSON this port cannot judge")
		}
		if o, isD := v.(jsonObj); jerr == nil && isD && dkModLegacyAlive(o) {
			return true, nil
		}
	}
	return false, nil
}

// ---- ledger and sidecar ------------------------------------------------------------

// dkModRows parses JSON lines; strict is read_ledger(strict=True) (ok=false
// where it raises), else blank, broken and non-dict lines are skipped.
// keepLine filters / rewrites a line first (load_keepwarm_records strips it).
func dkModRows(data []byte, strict bool, what string) ([]jsonObj, bool) {
	if !utf8.Valid(data) {
		if strict {
			return nil, false // UnicodeDecodeError
		}
		data = []byte(cmDecodeUTF8Replace(data)) // errors='replace'
	}
	var rows []jsonObj
	for _, line := range dkModTextLines(string(data)) {
		if stripSpace(line) == "" {
			continue
		}
		// colTSLoads: a huge int is a ValueError (skipped, or raised when strict).
		v, err := colTSLoads(line)
		if err == errPyJSONUnsure {
			ptQFail(what + " JSON nested deeper than this port reads")
		}
		if err == nil && colTSHasSurrogate(v) {
			ptQFail("a lone surrogate escape in the " + what)
		}
		o, isD := v.(jsonObj)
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
func (c *dkModCtx) loadLedgerRows() []jsonObj {
	data, err := os.ReadFile(c.ledgerPath())
	if err != nil {
		return nil
	}
	rows, _ := dkModRows(data, false, "keep-warm ledger")
	return rows
}

// readLedgerStrict is keepwarm_auto.read_ledger(path) with accounting_error:
// a reason when it raises. Python's open/read errors carry no winerror, so
// every failure is "accounting-unavailable".
func (c *dkModCtx) readLedgerStrict() ([]jsonObj, string) {
	path := c.ledgerPath()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !isSymlink(path) {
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
func (c *dkModCtx) loadArms() []jsonObj {
	data, err := os.ReadFile(c.sidecarPath())
	if err != nil {
		return nil
	}
	var out []jsonObj
	for _, line := range dkModTextLines(cmDecodeUTF8Replace(data)) { // errors='replace'
		s := stripSpace(line)
		if s == "" {
			continue
		}
		v, err := colTSLoads(s) // a huge int is the ValueError the loop skips
		if err == errPyJSONUnsure {
			ptQFail("keep-warm sidecar JSON nested deeper than this port reads")
		}
		if err == nil && colTSHasSurrogate(v) {
			ptQFail("a lone surrogate escape in the keep-warm sidecar")
		}
		if err == nil && dkModValidArm(v) {
			out = append(out, v.(jsonObj))
		}
	}
	return out
}

// dkModValidArm is cache_policy._valid_keepwarm_record(rec).
func dkModValidArm(v any) bool {
	o, ok := v.(jsonObj)
	if !ok {
		return false
	}
	if sid, ok := ptQGet(o, "session_id", nil).(string); !ok || sid == "" || !ptQTruthy(ptQGet(o, "transcript_path", nil)) {
		return false
	}
	if _, has := jsonObjGet(o, "ts"); !has {
		return false
	}
	for _, k := range []string{"ts", "last_turn_ts", "transcript_mtime"} {
		x, has := jsonObjGet(o, k)
		if !has {
			continue
		}
		f, st := pyFloatAny(x)
		if st != pyFloatOK || !dkModFinite64(f) {
			return false
		}
	}
	return true
}

// dkModAppend is mod_action_booking._append(path, row): the file is opened
// (created) before json.dumps(allow_nan=False) can raise.
func dkModAppend(path string, row jsonObj) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		dkModRaiseOS(err, true)
	}
	defer f.Close()
	if !dkModFinite(row) {
		dkModRaise("ValueError")
	}
	var b strings.Builder
	cmDumpsCompact(&b, row)
	b.WriteString("\r\n")
	if _, err := f.WriteString(b.String()); err != nil {
		dkModRaiseOS(err, true)
	}
}

// dkModCompatible is mod_action_booking._compatible(rows, sid).
func dkModCompatible(rows []jsonObj, sid string) bool {
	for _, r := range rows {
		if !dkModStrIs(ptQGet(r, "session_id", nil), sid) || !dkModStrIs(ptQGet(r, "action", nil), "warm") {
			return false
		}
	}
	return true
}

// dkModByAction is [r for r in rows if r.get('action_id') == ident].
func dkModByAction(rows []jsonObj, ident string) []jsonObj {
	var out []jsonObj
	for _, r := range rows {
		if dkModStrIs(ptQGet(r, "action_id", nil), ident) {
			out = append(out, r)
		}
	}
	return out
}

// dkModAnyStatus is any(r.get('status') == status for r in rows).
func dkModAnyStatus(rows []jsonObj, status string) bool {
	for _, r := range rows {
		if dkModStrIs(ptQGet(r, "status", nil), status) {
			return true
		}
	}
	return false
}

// dkModPendingAttempt is keepwarm_safety._pending_attempt(rows, sid, now).
func dkModPendingAttempt(rows []jsonObj, sid string, now float64) bool {
	pending := map[string]bool{}
	for _, r := range rows {
		if !dkModStrIs(ptQGet(r, "session_id", nil), sid) {
			continue
		}
		aid := ptQGet(r, "action_id", nil)
		if !ptQTruthy(aid) || !dkModStrIs(ptQGet(r, "status", nil), "firing") {
			continue
		}
		tv, has := jsonObjGet(r, "ts")
		if !has {
			dkModRaise("KeyError")
		}
		if ts := dkModFloat(tv); now-600 < ts && ts <= now {
			switch x := aid.(type) {
			case string:
				pending[x] = true
			case []any, jsonObj:
				dkModRaise("TypeError") // unhashable
			default:
				ptQFail("non-str action_id in the pending set")
			}
		}
	}
	finished := map[string]bool{}
	for _, r := range rows {
		if !dkModStrIs(ptQGet(r, "session_id", nil), sid) {
			continue
		}
		switch st, _ := ptQGet(r, "status", nil).(string); st {
		case "ok", "error", "timeout", "cancelled", "unproved":
		default:
			continue
		}
		switch x := ptQGet(r, "action_id", nil).(type) {
		case string:
			finished[x] = true
		case []any, jsonObj:
			dkModRaise("TypeError")
		}
	}
	for k := range pending {
		if !finished[k] {
			return true
		}
	}
	return false
}

// dkModProofOK is keepwarm_auto.proof_ok(usage, context_tokens).
func dkModProofOK(usage jsonObj, ctxV any) bool {
	n, ok := ctxV.(json.Number)
	if !ok || !pyNumberIsInt(n) {
		return false
	}
	ctx, ok := new(big.Int).SetString(string(n), 10)
	if !ok || ctx.Sign() <= 0 {
		return false
	}
	read, okR := dkModPyInt(ptQGet(usage, "cache_read_input_tokens", nil))
	write, okW := dkModPyInt(ptQGet(usage, "cache_creation_input_tokens", nil))
	if !okR || !okW || write < 0 {
		return false
	}
	mul := func(k int64, x *big.Int) *big.Int { return new(big.Int).Mul(big.NewInt(k), x) }
	return mul(100, big.NewInt(read)).Cmp(mul(90, ctx)) >= 0 && mul(100, big.NewInt(write)).Cmp(mul(5, ctx)) <= 0
}

// dkModPauseKey is facade._keepwarm_pause_key(sid, ts): "%s|%.0f".
func dkModPauseKey(sid string, ts any) string {
	f := 0.0
	if ptQTruthy(ts) {
		if v, st := pyFloatAny(ts); st == pyFloatOK {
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
func (c *dkModCtx) lastUsage(path string) (jsonObj, any, any, bool) {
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
		if u, m, ts, ok := dkModUsageOf(cmDecodeUTF8Replace(tail[i])); ok {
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
		all := dkModTextLines(cmDecodeUTF8Replace(data))
		for i := len(all) - 1; i >= 0; i-- {
			if u, m, ts, ok := dkModUsageOf(all[i]); ok {
				return u, m, ts, true
			}
		}
	}
	return nil, nil, nil, false
}

// dkModUsageOf is one step of _keepwarm_last_usage's loop.
func dkModUsageOf(line string) (jsonObj, any, any, bool) {
	// colTSLoads: a huge int is the ValueError the loop skips.
	v, err := colTSLoads(line)
	if err == errPyJSONUnsure {
		ptQFail("transcript JSON nested deeper than this port reads")
	}
	rec, isD := v.(jsonObj)
	if err != nil || !isD {
		return nil, nil, nil, false
	}
	if !dkModStrIs(ptQGet(rec, "type", nil), "assistant") || ptQTruthy(ptQGet(rec, "isSidechain", nil)) ||
		ptQTruthy(ptQGet(rec, "agentId", nil)) || ptQTruthy(ptQGet(rec, "teamName", nil)) {
		return nil, nil, nil, false
	}
	msg, isD := ptQGet(rec, "message", jsonObj{}).(jsonObj)
	if !isD || dkModStrIs(ptQGet(msg, "model", nil), "<synthetic>") {
		return nil, nil, nil, false
	}
	u, isD := ptQGet(msg, "usage", jsonObj{}).(jsonObj)
	if !isD || len(u) == 0 {
		return nil, nil, nil, false
	}
	model := dkModOr(ptQGet(msg, "model", nil), ptQGet(rec, "model", nil))
	ts := dkModOr(ptQGet(rec, "timestamp", nil), ptQGet(rec, "ts", nil))
	if colTSHasSurrogate(u) || colTSHasSurrogate(model) || colTSHasSurrogate(ts) {
		ptQFail("a lone surrogate escape in the transcript's last usage, model or time")
	}
	return u, model, ts, true
}

// dkModTTL is facade._keepwarm_ttl_kind(usage).
func dkModTTL(u jsonObj) string {
	cc, _ := ptQGet(u, "cache_creation", nil).(jsonObj)
	count := func(k string) int64 {
		return dkModIntOf(dkModOr(dkModOr(ptQGet(cc, k, int64(0)), ptQGet(u, k, int64(0))), int64(0)))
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
func dkModPrefix(u jsonObj) int64 {
	cu, ok := ptQContextUsage(u).(jsonObj)
	if !ok {
		return 0
	}
	return ptQContextTokenCount(cu) - ptQSafeInt(ptQGet(cu, "input_tokens", nil))
}

// pingCostEst is facade._keepwarm_ping_cost_est(prefix, model): the
// anthropic tier's rates, the model normalized or "sonnet".
func (c *dkModCtx) pingCostEst(prefix int64, model string) float64 {
	cards := c.allPrices()["anthropic"].models
	key := "sonnet"
	if model != "" {
		if n, ok := colNormalizeModelName(model); ok {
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
