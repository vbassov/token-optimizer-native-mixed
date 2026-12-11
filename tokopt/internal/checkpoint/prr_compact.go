package checkpoint

// prr_compact.go: read_cache._scan_for_compaction with the boundary bookkeeping
// (compact_markers.compact_boundary_id / should_invalidate_for_id) and the
// context reset handle_read performs when it finds one (read_cache.py
// 1481-1497):
//
//   - a subagent (agent_id set) clears only its read ledger
//     (SessionStore.clear_file_entries);
//   - the main session runs reset_context_state (read ledger, delta-read
//     baselines, command outputs, repeat streaks, served hints, first-read
//     markers, epoch + 1 in one transaction) and stamps
//     <snap>/tool-archive/<sid>/context_reset_at (mark_context_reset).
//
// After the reset the read is judged against an empty ledger, which is what
// the plan does with the view (see PrrPlanReset).

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	prrCompactMaxPaths = 32       // _COMPACT_SCAN_MAX_PATHS
	prrCompactMaxSeen  = 256      // _COMPACT_SCAN_MAX_SEEN
	prrCompactScanCap  = 64 << 20 // one call's share of the scan; the cursor resumes there next time
)

type prrPathOff struct {
	path string
	off  int64
}

type prrCMMark struct {
	path string
	w    [3]int64
}

// prrCompactCursor is _load_compact_cursor: ({path: offset}, [ids], {path: [c, u, t]}).
type prrCompactCursor struct {
	paths []prrPathOff
	seen  []string
	cm    []prrCMMark
}

// prrCursorInt is max-less int(v) inside a try/except (TypeError, ValueError):
// status 0 = a plain int, 1 = skipped (TypeError), 2 = not followed (a float,
// a bool or a str, whose int() this port does not reproduce).
func prrCursorInt(v any) (int64, int) {
	switch x := v.(type) {
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return 0, 2
		}
		n, err := strconv.ParseInt(pyx.IntRepr(x), 10, 64)
		if err != nil {
			return 0, 2
		}
		return n, 0
	case bool, string:
		return 0, 2
	}
	return 0, 1 // None, list, dict: TypeError
}

func prrLoadCompactCursor(raw any, have bool) (c prrCompactCursor, ok bool) {
	s, isStr := raw.(string)
	if !have || !isStr || s == "" {
		return c, true
	}
	v, err := pyx.JsonLoads(s)
	if err == pyx.ErrPyJSONUnsure {
		return c, false
	}
	cur, isObj := v.(pyx.JsonObj)
	if err != nil || !isObj {
		return c, true
	}
	pv, _ := pyx.JsonObjGet(cur, "paths")
	if po, isMap := pv.(pyx.JsonObj); isMap {
		dup := map[string]bool{}
		for _, kv := range po {
			if dup[kv.K] {
				return c, false // a repeated key keeps its first position in Python's dict
			}
			dup[kv.K] = true
			n, st := prrCursorInt(kv.V)
			switch st {
			case 2:
				return c, false
			case 1:
				continue
			}
			c.paths = append(c.paths, prrPathOff{kv.K, max(0, n)})
		}
	} else if _, legacy := pyx.JsonObjGet(cur, "path"); legacy {
		return c, false // the pre-map single-slot shape
	}
	sv, _ := pyx.JsonObjGet(cur, "seen")
	if sl, isList := sv.([]any); isList {
		for _, x := range sl {
			if s, isStr := x.(string); isStr {
				c.seen = append(c.seen, s)
			}
		}
	} else if pyx.TruthyAny(sv) {
		return c, false // iterating a non-list
	}
	cv, _ := pyx.JsonObjGet(cur, "cm")
	if co, isMap := cv.(pyx.JsonObj); isMap {
	entries:
		for _, kv := range co {
			l, isList := kv.V.([]any)
			if !isList || len(l) != 3 {
				continue
			}
			var w [3]int64
			for i, x := range l {
				n, st := prrCursorInt(x)
				switch st {
				case 2:
					return c, false
				case 1:
					continue entries
				}
				w[i] = max(0, n)
			}
			replaced := false
			for i := range c.cm {
				if c.cm[i].path == kv.K {
					c.cm[i].w, replaced = w, true
				}
			}
			if !replaced {
				c.cm = append(c.cm, prrCMMark{kv.K, w})
			}
		}
	}
	return c, true
}

func (c *prrCompactCursor) offset(path string) int64 {
	for _, p := range c.paths {
		if p.path == path {
			return p.off
		}
	}
	return 0
}

func (c *prrCompactCursor) watermark(path string) [3]int64 {
	for _, m := range c.cm {
		if m.path == path {
			return m.w
		}
	}
	return [3]int64{}
}

// prrCompactBoundaryID is compact_markers.compact_boundary_id(line, where): ""
// when the line is no boundary; sure=false when a step is not reproduced.
func prrCompactBoundaryID(line []byte, where string) (id string, sure bool) {
	if !ptHasCompactMarker(line) {
		return "", true
	}
	if !BytesValidUTF8(line) {
		return "", false // errors="replace" decoding not followed
	}
	v, err := pyx.JsonLoads(string(line))
	if err == pyx.ErrPyJSONUnsure {
		return "", false
	}
	if err != nil {
		return "", true
	}
	row, isObj := v.(pyx.JsonObj)
	if !isObj {
		return "", true
	}
	typ, _ := pyx.JsonObjGet(row, "type")
	sub, _ := pyx.JsonObjGet(row, "subtype")
	ics, _ := pyx.JsonObjGet(row, "isCompactSummary")
	if typ == "system" && (sub == "compact_boundary" || sub == "microcompact_boundary") || ics == true {
		uv, _ := pyx.JsonObjGet(row, "uuid")
		if us, isStr := uv.(string); isStr && us != "" {
			return "u:" + codesum.PrrRuneHead(us, 80), true
		}
		buf := append(append([]byte(where), 0), bytes.Trim(line, " \t\n\r\v\f")...)
		sum := sha1.Sum(buf)
		return "h:" + hex.EncodeToString(sum[:])[:20], true
	}
	// context_management_totals
	msg, _ := pyx.JsonObjGet(row, "message")
	mo, isObj := msg.(pyx.JsonObj)
	if !isObj {
		return "", true
	}
	cmv, _ := pyx.JsonObjGet(mo, "context_management")
	cm, isObj := cmv.(pyx.JsonObj)
	if !isObj {
		return "", true
	}
	cut, _ := pyx.JsonObjGet(cm, "client_cut_tool_uses")
	c, ok := ptNonnegInt(cut)
	if !ok {
		return "", false
	}
	var uses, tokens int64
	if edits, has := pyx.JsonObjGet(cm, "applied_edits"); has {
		if list, isList := edits.([]any); isList {
			for _, e := range list {
				eo, isObj := e.(pyx.JsonObj)
				if !isObj {
					continue
				}
				t, _ := pyx.JsonObjGet(eo, "type")
				ts, isStr := t.(string)
				if !isStr && pyx.TruthyAny(t) {
					return "", false // str() of a non-str type
				}
				if !strings.HasPrefix(ts, "clear_tool_uses") {
					continue
				}
				u, _ := pyx.JsonObjGet(eo, "cleared_tool_uses")
				k, _ := pyx.JsonObjGet(eo, "cleared_input_tokens")
				un, ok1 := ptNonnegInt(u)
				kn, ok2 := ptNonnegInt(k)
				if !ok1 || !ok2 {
					return "", false
				}
				uses += un
				tokens += kn
			}
		}
	}
	if c > 0 || uses > 0 || tokens > 0 {
		return "cm:" + strconv.FormatInt(c, 10) + ":" + strconv.FormatInt(uses, 10) + ":" + strconv.FormatInt(tokens, 10), true
	}
	return "", true
}

// prrShouldInvalidate is compact_markers.should_invalidate_for_id.
func prrShouldInvalidate(bid string, seen []string, newIDs *[]string, wm *[3]int64) bool {
	if strings.HasPrefix(bid, "cm:") {
		parts := strings.Split(bid, ":")
		if len(parts) != 4 {
			return false
		}
		var v [3]int64
		for i := 0; i < 3; i++ {
			n, err := strconv.ParseInt(parts[i+1], 10, 64)
			if err != nil {
				return false
			}
			v[i] = n
		}
		if v[0] > wm[0] || v[1] > wm[1] || v[2] > wm[2] {
			for i := range wm {
				wm[i] = max(wm[i], v[i])
			}
			return true
		}
		return false
	}
	for _, s := range seen {
		if s == bid {
			return false
		}
	}
	for _, s := range *newIDs {
		if s == bid {
			return false
		}
	}
	*newIDs = append(*newIDs, bid)
	*wm = [3]int64{}
	return true
}

// PrrScanCompaction plans _scan_for_compaction(store, transcript): the cursor
// JSON to store ("" = unchanged) and whether a boundary not acted on before
// appeared. ok=false hands the read off.
func PrrScanCompaction(rawCursor any, haveCursor bool, transcript string) (cursor string, found, ok bool) {
	st, err := os.Stat(transcript)
	if err != nil || !st.Mode().IsRegular() {
		return "", false, true
	}
	size := st.Size()
	cur, ok := prrLoadCompactCursor(rawCursor, haveCursor)
	if !ok {
		cur = prrCompactCursor{} // a damaged cursor starts over
	}
	offset := cur.offset(transcript)
	if offset > size {
		offset = 0 // rewritten / truncated transcript: rescan
	}
	if offset == size {
		return "", false, true
	}
	f, err := os.Open(transcript)
	if err != nil {
		return "", false, true // OSError: False
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return "", false, true
	}
	data, err := io.ReadAll(io.LimitReader(f, min(size-offset, prrCompactScanCap)))
	if err != nil {
		return "", false, true
	}
	var newIDs []string
	wm := cur.watermark(transcript)
	origWM := wm
	pos := offset
	if cut := bytes.LastIndexByte(data, '\n'); cut >= 0 {
		complete := data[:cut+1]
		if ptHasCompactMarker(complete) {
			lineAt := offset
			for _, line := range bytes.Split(complete, []byte("\n")) {
				if len(line) > 0 {
					id, sure := prrCompactBoundaryID(line, transcript+"@"+strconv.FormatInt(lineAt, 10))
					if !sure {
						return "", false, false
					}
					if id != "" && prrShouldInvalidate(id, cur.seen, &newIDs, &wm) {
						found = true
					}
				}
				lineAt += int64(len(line)) + 1
			}
		}
		pos += int64(len(complete))
	}
	if pos == offset && len(newIDs) == 0 && wm == origWM {
		return "", found, true
	}
	// paths.pop(path); paths[path] = pos: the most recent last, the oldest drop first.
	var paths []prrPathOff
	for _, p := range cur.paths {
		if p.path != transcript {
			paths = append(paths, p)
		}
	}
	paths = append(paths, prrPathOff{transcript, pos})
	cm := cur.cm
	if wm != ([3]int64{}) {
		set := false
		for i := range cm {
			if cm[i].path == transcript {
				cm[i].w, set = wm, true
			}
		}
		if !set {
			cm = append(cm, prrCMMark{transcript, wm})
		}
	} else {
		var kept []prrCMMark
		for _, m := range cm {
			if m.path != transcript {
				kept = append(kept, m)
			}
		}
		cm = kept
	}
	for len(paths) > prrCompactMaxPaths {
		ev := paths[0].path
		paths = paths[1:]
		var kept []prrCMMark
		for _, m := range cm {
			if m.path != ev {
				kept = append(kept, m)
			}
		}
		cm = kept
	}
	seen := append(append([]string(nil), cur.seen...), newIDs...)
	if len(seen) > prrCompactMaxSeen {
		seen = seen[len(seen)-prrCompactMaxSeen:]
	}
	po := pyx.JsonObj{}
	for _, p := range paths {
		po = append(po, pyx.JsonKV{K: p.path, V: p.off})
	}
	sl := make([]any, len(seen))
	for i, s := range seen {
		sl[i] = s
	}
	payload := pyx.JsonObj{{K: "v", V: int64(2)}, {K: "paths", V: po}, {K: "seen", V: sl}}
	if len(cm) > 0 {
		co := pyx.JsonObj{}
		for _, m := range cm {
			co = append(co, pyx.JsonKV{K: m.path, V: []any{m.w[0], m.w[1], m.w[2]}})
		}
		payload = append(payload, pyx.JsonKV{K: "cm", V: co})
	}
	return pyx.JsonDumps(payload, true, false), found, true
}

// ---- the reset -------------------------------------------------------------------

// PrrResetPlan is the reset a found boundary triggers.
type PrrResetPlan struct {
	Full bool // reset_context_state + mark_context_reset (else clear_file_entries)
}

// PrrPlanReset records the reset and moves the view to what the store holds
// after it: no ledger row, the next epoch, and (full) no cached content.
func PrrPlanReset(job *PrrJob, view *PrrView, in map[string]any) {
	full := !pyx.PyTruthy(in["agent_id"])
	job.Reset = &PrrResetPlan{Full: full}
	view.Entry = nil
	if full {
		view.Cached = nil
	}
	view.Epoch++ // bump_reset_epoch: '1' when absent, else CAST(value) + 1
}

// run executes the reset in one transaction (conn.__exit__ commits or rolls
// back); false = the store refused it.
func (r *PrrResetPlan) Run(db *platform.SqlDB, snap, sid string) bool {
	stmts := []string{"DELETE FROM file_reads"}
	if r.Full {
		stmts = append(stmts, "DELETE FROM cached_content", "DELETE FROM command_outputs", "DELETE FROM command_run_streaks",
			"DELETE FROM hint_serves",
			"DELETE FROM session_meta WHERE key GLOB 'shadow_fr:*' OR key GLOB 'active_fr:*'")
	}
	stmts = append(stmts, "INSERT INTO session_meta (key, value) VALUES ('reset_epoch', '1') "+
		"ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)")
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			_ = db.Rollback()
			return false
		}
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return false
	}
	if r.Full {
		prrMarkContextReset(snap, sid)
	}
	return true
}

// prrMarkContextReset is session_store.mark_context_reset(session_id): an
// archive-less id is not possible here (the plan only accepts [A-Za-z0-9_-]+).
func prrMarkContextReset(snap, sid string) {
	marker := filepath.Join(snap, "tool-archive", sid, "context_reset_at")
	fail := func(why string) {
		fmt.Fprintln(os.Stderr, "[Session Store] Context reset marker not updated: "+why)
	}
	if err := store.MkdirLeafMode(filepath.Dir(marker), 0o700); err != nil {
		fail(err.Error())
		return
	}
	root := filepath.Join(snap, "session-store")
	if err := store.MkdirLeafMode(root, 0o700); err != nil {
		fail(err.Error())
		return
	}
	stripe := sha256.Sum256([]byte(marker))[0] & 15
	held, release := platform.PrrExclusive(filepath.Join(root, fmt.Sprintf(".context-reset-guard-%x", stripe)), 2*time.Second)
	if !held {
		fail("lock busy")
		return
	}
	defer release()
	prrCleanResetTmp(filepath.Dir(marker))
	now := platform.PtNow()
	if raw, err := os.ReadFile(marker); err == nil && BytesValidUTF8(raw) {
		if prev, err := strconv.ParseFloat(pyx.StripSpace(string(raw)), 64); err == nil && !math.IsNaN(prev) && !math.IsInf(prev, 0) {
			now = max(now, prev)
		}
	}
	// The temp keeps the .context-reset-<pid>-<hex>.tmp name prrCleanResetTmp sweeps.
	tmpName := func() string {
		return filepath.Join(filepath.Dir(marker), ".context-reset-"+strconv.Itoa(os.Getpid())+"-"+store.PtUUID4Hex()+".tmp")
	}
	if err := platform.WriteFileAtomicVia(marker, tmpName, []byte(pyx.Repr(now)), 0o600, platform.PtSyncStrict); err != nil {
		fail(err.Error())
	}
}

// prrCleanResetTmp is context_reset_marker._clean: a day-old temporary file of
// a dead writer is removed (10 ms budget).
func prrCleanResetTmp(dir string) {
	const prefix = ".context-reset-"
	deadline := time.Now().Add(10 * time.Millisecond)
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	entries, _ := d.ReadDir(-1)
	for _, e := range entries {
		if !time.Now().Before(deadline) {
			return
		}
		name := e.Name()
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		parts := strings.Split(name[len(prefix):len(name)-4], "-")
		if len(parts) != 2 || parts[0] == "" || len(parts[1]) != 32 {
			continue
		}
		pid, perr := strconv.ParseInt(parts[0], 10, 64)
		if perr != nil || strings.TrimLeft(parts[0], "0123456789") != "" {
			continue
		}
		if strings.Trim(parts[1], "0123456789abcdef") != "" {
			continue
		}
		fi, err := os.Lstat(filepath.Join(dir, name))
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if float64(fi.ModTime().UnixNano())/1e9 < platform.PtNow()-86400 && platform.PrrOwnerIsGone(pid) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}
