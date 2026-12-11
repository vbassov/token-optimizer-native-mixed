//go:build windows

package keepwarm

// mc_kwtick_state_windows.go: the pause bookkeeping of `tokopt keepwarm-tick`:
// cache_policy.load_keepwarm_records / classify_keepwarm_record /
// compact_keepwarm_sidecar, keepwarm_rearm.recover_pending / _import_legacy /
// _publish_stop / _commit_arm / latest_terminal_arms and keepwarm_safety.
// session_ended / terminal_turn / owner_alive (always False on Windows:
// process_info needs ps).
//
// Python exceptions are dbcore.DkModExc panics, caught where Python catches them.
// A value this port cannot judge is a pyx.PtQUnsure panic; the callers in
// mc_kwtick_windows.go turn it into the safe branch (see there).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- records ----------------------------------------------------------------------

// loadRecords is load_keepwarm_records(path, strict=strict): the valid arm
// records; a missing file is []; another OSError raises when strict, else [].
// The file is read with errors='replace'; a huge int is the ValueError the
// loop skips; a record with a lone surrogate escape hands off.
func (k *McKwt) LoadRecords(path string, strict bool) []pyx.JsonObj {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if strict {
			DkModRaiseOS(err, true)
		}
		return nil
	}
	var out []pyx.JsonObj
	for _, line := range DkModTextLines(pyx.CmDecodeUTF8Replace(data)) {
		s := pyx.StripSpace(line)
		if s == "" {
			continue
		}
		v, jerr := quality.ColTSLoads(s)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("keep-warm records JSON nested deeper than this port reads")
		}
		if jerr == nil && quality.ColTSHasSurrogate(v) {
			pyx.PtQFail("a lone surrogate escape in the keep-warm records")
		}
		if jerr == nil && dkModValidArm(v) {
			out = append(out, v.(pyx.JsonObj))
		}
	}
	return out
}

// mcKwtKeyed is a dict keyed by (session_id, ts): first position, last value.
type mcKwtKeyed struct {
	Keys []string
	Vals map[string]pyx.JsonObj
}

func McKwtByPause(records []pyx.JsonObj) *mcKwtKeyed {
	m := &mcKwtKeyed{Vals: map[string]pyx.JsonObj{}}
	for _, r := range records {
		key := DkKwKey(dkKwTuple{pyx.PtQGet(r, "session_id", nil), pyx.PtQGet(r, "ts", nil)})
		if _, seen := m.Vals[key]; !seen {
			m.Keys = append(m.Keys, key)
		}
		m.Vals[key] = r
	}
	return m
}

// mcKwtArm is one entry of latest_terminal_arms(facade).
type mcKwtArm struct {
	sid string
	rec pyx.JsonObj
}

// latestTerminalArms is keepwarm_rearm.latest_terminal_arms(facade): the
// latest owned record per session, in first-seen session order.
func (k *McKwt) latestTerminalArms() []mcKwtArm {
	var out []mcKwtArm
	index := map[string]int{}
	for _, r := range k.LoadRecords(k.Dk.SidecarPath(), false) {
		sid := pyx.PtQGet(r, "session_id", nil).(string) // a valid record's session_id is a str
		if !pyx.PtQTruthy(pyx.PtQGet(r, "owner", nil)) {
			continue
		}
		i, seen := index[sid]
		if !seen {
			index[sid] = len(out)
			out = append(out, mcKwtArm{sid, r})
			continue
		}
		if DkModFloat(DkKwGet(r, "ts")) >= DkModFloat(DkKwGet(out[i].rec, "ts")) {
			out[i].rec = r
		}
	}
	return out
}

// ---- classify_keepwarm_record -----------------------------------------------------

// mcKwtPath is Path(v) for the file calls: TypeError for a non-str; a NUL
// stays in (every file call then fails, as Python's ValueError does where
// these callers catch it).
func mcKwtPath(v any) string {
	s, ok := v.(string)
	if !ok {
		DkModRaise("TypeError")
	}
	if strings.ContainsRune(s, 0) {
		return s
	}
	return DkModPathOf(s).Str
}

// classify is cache_policy.classify_keepwarm_record(rec, now) on Windows.
func (k *McKwt) classify(rec pyx.JsonObj, now float64) string {
	armTS := 0.0
	if v := pyx.PtQGet(rec, "ts", int64(0)); pyx.PtQTruthy(v) {
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
			armTS = f
		}
	}
	if armTS != 0 && float64(now-armTS) > mcKwtMaxAge {
		return "resumed"
	}
	tp := pyx.PtQGet(rec, "transcript_path", nil)
	if !pyx.PtQTruthy(tp) {
		return "gone"
	}
	p := mcKwtPath(tp)
	st, err := os.Stat(p)
	if err != nil {
		return "gone"
	}
	curMtime, curSize := dkModMtime(st), st.Size()
	armedMtime := 0.0
	if v := pyx.PtQGet(rec, "transcript_mtime", int64(0)); pyx.PtQTruthy(v) {
		if f, st := pyx.FloatAny(v); st == pyx.FloatOK {
			armedMtime = f
		}
	}
	owner := pyx.PtQGet(rec, "owner", nil)
	modReceipt := owner == nil && pyx.PtQTruthy(pyx.PtQGet(rec, "pings_fired", nil)) &&
		(pyx.PtQTruthy(pyx.PtQGet(rec, "manual_action_id", nil)) || pyx.PtQTruthy(pyx.PtQGet(rec, "auto_warm", nil)))
	ended, unknown := k.sessionEnded(pyx.PtQGet(rec, "session_id", nil), armTS)
	if unknown {
		return "unavailable"
	}
	// owner_alive(owner) is False on Windows: process_info() returns None.
	if ended || !modReceipt {
		return "gone"
	}
	if want, has := pyx.JsonObjGet(rec, "terminal_turn"); has {
		turn := mcKwtTerminalTurn(p)
		if turn == nil {
			return "unavailable"
		}
		if DkModEq(turn, want) {
			return "still_paused"
		}
		return "resumed"
	}
	var armedSize int64
	if McKwtCatch(func() { armedSize = DkModIntOf(DkKwGet(rec, "byte_size")) }, func(c string) bool {
		return c == "KeyError" || c == "TypeError" || c == "ValueError"
	}) {
		return "gone"
	}
	if curSize != armedSize || curMtime != armedMtime {
		return "resumed"
	}
	return "still_paused"
}

// sessionEnded is keepwarm_safety.session_ended(SNAPSHOT_DIR, sid, armed_at):
// unknown is its None.
func (k *McKwt) sessionEnded(sid, armedAt any) (ended, unknown bool) {
	sum := sha256.Sum256([]byte(quality.PtQPyStr(sid)))
	digest := hex.EncodeToString(sum[:])
	name := "kw2-ended-" + digest
	markers := []string{filepath.Join(k.Snap, name), filepath.Join(k.Snap, "keepwarm-ended-"+digest)}
	pending := filepath.Join(k.Snap, "kw2-ends")
	ents, err := os.ReadDir(pending)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, true
	}
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), name+".") {
			markers = append(markers, filepath.Join(pending, en.Name()))
		}
	}
	for _, m := range markers {
		if platform.IsSymlink(m) {
			return false, true
		}
		data, err := os.ReadFile(m)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, true
		}
		if !utf8.Valid(data) {
			return false, true // UnicodeDecodeError
		}
		stamp, valid, sure := pyx.ParseFloatStr(DkModUniversal(string(data)))
		if !sure {
			pyx.PtQFail("an end marker float() this port does not judge")
		}
		if !valid || !DkModFinite64(stamp) {
			return false, true
		}
		armed, st := pyx.FloatAny(armedAt)
		if st != pyx.FloatOK {
			return false, true
		}
		if stamp >= armed {
			return true, false
		}
	}
	return false, false
}

// mcKwtTerminalTurn is keepwarm_safety.terminal_turn(path): the last
// conversation row's identity from a 1 MiB suffix, nil for None.
func mcKwtTerminalTurn(p string) pyx.JsonObj {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	end, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil
	}
	start := max(0, end-1024*1024)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	buf := make([]byte, end-start)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil
	}
	suffix := buf[:n]
	if n == 0 || suffix[n-1] != '\n' || int64(n) != end-start {
		return nil
	}
	lines := bytes.Split(suffix[:n-1], []byte{'\n'})
	if start > 0 {
		lines = lines[1:]
	}
	pos := end
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		rowEnd := pos
		pos -= int64(len(line)) + 1
		if len(bytes.Trim(line, " \t\n\r\x0b\x0c")) == 0 {
			continue
		}
		v, ok := McKwtLoadsBytes(line)
		if !ok {
			return nil // ValueError
		}
		row, isD := v.(pyx.JsonObj)
		if !isD {
			continue
		}
		if DkModStrIs(pyx.PtQGet(row, "subtype", nil), "compact_boundary") || pyx.PtQTruthy(pyx.PtQGet(row, "isCompactSummary", nil)) {
			return nil
		}
		if t := pyx.PtQGet(row, "type", nil); DkModStrIs(t, "user") || DkModStrIs(t, "assistant") {
			digest := sha256.Sum256(line)
			return pyx.JsonObj{{K: "end", V: rowEnd}, {K: "digest", V: hex.EncodeToString(digest[:])},
				{K: "timestamp", V: DkModOr(pyx.PtQGet(row, "timestamp", nil), pyx.PtQGet(row, "ts", nil))}}
		}
	}
	return nil
}

// McKwtLoadsBytes is json.loads(b) for bytes: ok=false where it raises a
// ValueError. UTF-16/32 input and surrogate escapes ('surrogatepass') hand off.
func McKwtLoadsBytes(b []byte) (any, bool) {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		b = b[3:] // utf-8-sig
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}), bytes.HasPrefix(b, []byte{0xFF, 0xFE}),
		bytes.HasPrefix(b, []byte{0, 0, 0xFE, 0xFF}),
		len(b) >= 4 && (b[0] == 0 || b[1] == 0), len(b) == 2 && (b[0] == 0 || b[1] == 0):
		pyx.PtQFail("JSON bytes in UTF-16 or UTF-32")
	}
	if !utf8.Valid(b) {
		for i := 0; i+1 < len(b); i++ {
			if b[i] == 0xED && b[i+1] >= 0xA0 && b[i+1] <= 0xBF {
				pyx.PtQFail("JSON bytes with a surrogate escape")
			}
		}
		return nil, false
	}
	v, err := pyx.JsonLoads(string(b))
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("JSON this port cannot judge")
	}
	if err != nil {
		return nil, false
	}
	return v, true
}

// ---- recover_pending --------------------------------------------------------------

// recoverPending is keepwarm_rearm.recover_pending(facade, now). A Stop file
// or a legacy import this port cannot judge waits for the next tick.
func (k *McKwt) recoverPending(now float64) {
	lock := k.Dk.StateLock()
	if lock == nil {
		return
	}
	defer lock.Close()
	if exc, _ := mcKwtRun(func() { k.importLegacy(now) }); exc != "" && !dkKwOSFamily(exc) {
		DkModRaise(exc) // only OSError is caught around _import_legacy
	}
	for _, path := range mcKwtGlob(k.Snap, "kw2-stop-") {
		exc, _ := mcKwtRun(func() {
			if platform.IsSymlink(path) {
				return
			}
			data, err := os.ReadFile(path)
			if err != nil {
				DkModRaiseOS(err, true)
			}
			row, ok := McKwtLoadsBytes(data)
			if !ok {
				DkModRaise("ValueError")
			}
			if dkModValidArm(row) {
				k.publishStop(row.(pyx.JsonObj), path, now)
			}
		})
		if exc != "" && !DkKwCaught(exc) {
			DkModRaise(exc) // except (OSError, KeyError, ValueError, TypeError): continue
		}
	}
}

// mcKwtGlob is SNAPSHOT_DIR.glob(prefix + '*') on Windows: case-insensitive,
// in the directory's (NTFS, upper-cased) name order; [] when unreadable.
func mcKwtGlob(dir, prefix string) []string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, en := range ents {
		if strings.HasPrefix(strings.ToLower(en.Name()), prefix) {
			names = append(names, en.Name())
		}
	}
	McKwtNTFSOrder(names)
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = filepath.Join(dir, n)
	}
	return out
}

// McKwtNTFSOrder sorts names as an NTFS directory lists them (upper-cased).
func McKwtNTFSOrder(names []string) {
	sort.SliceStable(names, func(i, j int) bool { return strings.ToUpper(names[i]) < strings.ToUpper(names[j]) })
}

// publishStop is keepwarm_rearm._publish_stop(facade, record, path, now).
func (k *McKwt) publishStop(record pyx.JsonObj, path string, now float64) {
	if float64(now-dkKwArith(DkKwGet(record, "ts"))) <= mcKwtMaxAge {
		turn := mcKwtTerminalTurn(mcKwtPath(DkKwGet(record, "transcript_path")))
		ended, unknown := k.sessionEnded(DkKwGet(record, "session_id"), DkKwGet(record, "ts"))
		if unknown || (!ended && turn == nil) {
			return // retry an unreadable marker or an incomplete transcript
		}
		if !ended && DkModEq(turn, DkKwGet(record, "terminal_turn")) {
			k.commitArm(record)
		}
	}
	_ = os.Remove(path) // unlink(missing_ok=True); OSError: pass
}

// commitArm is keepwarm_rearm._commit_arm(facade, record).
func (k *McKwt) commitArm(record pyx.JsonObj) {
	arms := k.LoadRecords(k.Dk.SidecarPath(), true)
	for i := len(arms) - 1; i >= 0; i-- {
		existing := arms[i]
		if !DkModEq(pyx.PtQGet(existing, "session_id", nil), DkKwGet(record, "session_id")) ||
			!DkModEq(pyx.PtQGet(existing, "owner", nil), pyx.PtQGet(record, "owner", nil)) {
			continue
		}
		if dkKwSamePause(existing, record) {
			_, recHas := pyx.JsonObjGet(record, "terminal_turn")
			_, exHas := pyx.JsonObjGet(existing, "terminal_turn")
			if !recHas || exHas {
				return
			}
			record = DkModSet(append(pyx.JsonObj(nil), existing...), "terminal_turn", DkKwGet(record, "terminal_turn"))
			break
		}
	}
	DkModAppend(k.Dk.SidecarPath(), record)
}

// importLegacy is keepwarm_rearm._import_legacy(facade, now).
func (k *McKwt) importLegacy(now float64) {
	marker := filepath.Join(k.Snap, ".kw2-imported")
	var previous any = pyx.JsonObj{}
	if !platform.IsSymlink(marker) {
		data, err := os.ReadFile(marker)
		switch {
		case err != nil && errors.Is(err, fs.ErrNotExist):
		case err != nil:
			DkModRaiseOS(err, true)
		default:
			if v, ok := McKwtLoadsBytes(data); ok {
				previous = v
			}
		}
	}
	ents, err := os.ReadDir(k.Snap)
	if err != nil {
		DkModRaiseOS(err, true)
	}
	byName := map[string]fs.DirEntry{}
	var names []string
	for _, en := range ents {
		n := en.Name()
		if (n == "keepwarm_state.jsonl" || strings.HasPrefix(n, "keepwarm-pending-stop-")) && en.Type().IsRegular() {
			names = append(names, n)
			byName[n] = en
		}
	}
	McKwtNTFSOrder(names)
	var stamps pyx.JsonObj
	for _, n := range names {
		info, err := byName[n].Info()
		if err != nil {
			DkModRaiseOS(err, true)
		}
		attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok {
			pyx.PtQFail("directory entry without Windows file data")
		}
		// DirEntry.stat() on Windows: st_ino is 0, st_ctime is the creation time.
		stamps = append(stamps, pyx.JsonKV{K: n, V: []any{int64(0), info.Size(), attr.LastWriteTime.Nanoseconds(),
			attr.CreationTime.Nanoseconds()}})
	}
	if DkModEq(stamps, previous) {
		return
	}
	imported := map[string]bool{}
	for _, r := range k.LoadRecords(k.Dk.SidecarPath(), true) {
		imported[DkKwKey(dkKwTuple{DkKwGet(r, "session_id"), DkKwGet(r, "ts")})] = true
	}
	prev, prevIsDict := previous.(pyx.JsonObj)
	for _, kv := range stamps {
		if prevIsDict && DkModEq(kv.V, pyx.PtQGet(prev, kv.K, nil)) {
			continue
		}
		rows := McKwtByPause(k.LoadRecords(filepath.Join(k.Snap, kv.K), true))
		for _, key := range rows.Keys {
			row := rows.Vals[key]
			if !imported[key] && float64(now-DkModFloat(DkKwGet(row, "ts"))) <= mcKwtMaxAge {
				DkModAppend(k.Dk.SidecarPath(), row)
				imported[key] = true
			}
		}
	}
	if !StAtomicWrite(marker, quality.JsonDumpsIndent(stamps, true)+"\n") {
		DkModRaise("OSError")
	}
}

// ---- compact_keepwarm_sidecar -------------------------------------------------------

// compactSidecar is cache_policy.compact_keepwarm_sidecar(now=now): only
// still_paused / unavailable records stay. A record this port cannot
// classify leaves the file as it is this tick.
func (k *McKwt) compactSidecar(now float64) {
	path := k.Dk.SidecarPath()
	lock := k.Dk.StateLock()
	if lock == nil {
		return
	}
	defer lock.Close()
	var records []pyx.JsonObj
	if McKwtCatch(func() { records = k.LoadRecords(path, true) }, dkKwOSFamily) {
		return
	}
	latest := McKwtByPause(records)
	var kept []pyx.JsonObj
	for _, key := range latest.Keys {
		rec := latest.Vals[key]
		switch k.classify(rec, now) {
		case "still_paused", "unavailable":
			kept = append(kept, rec)
		}
	}
	if _, err := os.Stat(path); err != nil && len(kept) == 0 {
		return
	}
	var b strings.Builder
	for _, r := range kept {
		b.WriteString(pyx.JsonDumps(r, true, false) + "\n")
	}
	StAtomicWrite(path, b.String()) // OSError: (0, 0)
}
