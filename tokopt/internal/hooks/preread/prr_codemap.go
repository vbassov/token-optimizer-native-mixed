package preread

// prr_codemap.go: _codemap("note_read", file_path) (read_cache.py 1463), i.e.
// codemap_reread.note_read -> codemap_ledger.note_read. A code-map lookup that
// answered a question writes <snap>/codemap/pending.json (the files it covered
// and a follow-up window); a Read of a covered file inside the window means the
// lookup did not replace that read, and is recorded in trends.db:
//
//	INSERT INTO codemap_reads VALUES (event_id, path, now)
//	UPDATE codemap_events SET reads_after = reads_after + 1 WHERE id = event_id
//
// A pending file whose window closed is deleted by the next Read of anything.
// Everything is best-effort: any error is swallowed (codemap_reread.note_read
// wraps the call in try/except Exception). A locked trends.db queues the rows
// in the trends spool (store.TrendsWriteOrSpool) instead of waiting it out.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// prrPlanCodemap plans note_read for a file; (nil, true) when it does nothing.
// ok=false hands the read off (a pending file this port cannot read as Python does).
func prrPlanCodemap(snap, filePath string) (*checkpoint.PrrCodemapNote, bool) {
	pending := filepath.Join(snap, "codemap", "pending.json")
	st, err := os.Stat(pending)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, true // the fast path: no lookup is pending
		}
		return nil, true // read_text raises OSError, which _read_pending turns into {}
	}
	if st.IsDir() {
		return nil, true // PermissionError: {}
	}
	if st.Size() > 16<<20 {
		return nil, false
	}
	raw, err := os.ReadFile(pending)
	if err != nil {
		return nil, true // OSError: {}
	}
	if !checkpoint.BytesValidUTF8(raw) {
		return nil, true // UnicodeDecodeError is a ValueError: {}
	}
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, false // a BOM: json.loads refuses it, not followed here
	}
	v, jerr := pyx.Loads(string(raw))
	if jerr == pyx.ErrPyJSONUnsure {
		return nil, false
	}
	data, isObj := v.(pyx.Dict)
	if jerr != nil || !isObj || len(data) == 0 {
		return nil, true // {} (a non-object counts as {} too)
	}
	// paths = data.get("paths") or {}; .get on anything but a dict raises: swallowed
	pv, _ := pyx.DictGet(data, "paths")
	var paths pyx.Dict
	if pyx.TruthyAny(pv) {
		po, isMap := pv.(pyx.Dict)
		if !isMap {
			return nil, true
		}
		paths = po
	}
	var ids any
	for _, kv := range paths { // dict: the last duplicate key wins
		if kv.K == filePath {
			ids = kv.V
		}
	}
	// float(data.get("until") or 0) < now
	uv, _ := pyx.DictGet(data, "until")
	until := 0.0
	if pyx.TruthyAny(uv) {
		switch x := uv.(type) {
		case bool:
			until = 1
		case json.Number:
			f, perr := strconv.ParseFloat(string(x), 64)
			if perr != nil {
				if pyx.NumberIsInt(x) {
					return nil, true // float(huge int): OverflowError, swallowed
				}
				f = math.Inf(1)
				if len(x) > 0 && x[0] == '-' {
					f = math.Inf(-1)
				}
			}
			until = f
		case string:
			return nil, false // float(str)
		default:
			return nil, true // TypeError, swallowed
		}
	}
	if until < platform.Now() {
		return &checkpoint.PrrCodemapNote{Pending: pending, Expired: true}, true
	}
	if !pyx.TruthyAny(ids) {
		return nil, true
	}
	list, isList := ids.([]any)
	if !isList {
		return nil, false // iterating a str / dict: not followed
	}
	n := &checkpoint.PrrCodemapNote{Path: filePath}
	for _, x := range list {
		num, isNum := x.(json.Number)
		if !isNum || !pyx.NumberIsInt(num) {
			return nil, false // int(eid) of a non-int
		}
		id, perr := strconv.ParseInt(pyx.IntRepr(num), 10, 64)
		if perr != nil {
			return nil, false
		}
		n.Ids = append(n.Ids, id)
	}
	return n, true
}

// run performs the note; every failure is swallowed.
func prrCodemapNoteRun(n *checkpoint.PrrCodemapNote, snap string) {
	if n == nil {
		return
	}
	if n.Expired {
		_ = os.Remove(n.Pending)
		return
	}
	if len(n.Ids) == 0 {
		return
	}
	if err := store.MkdirLeafMode(snap, 0o777); err != nil {
		return
	}
	// The hook's 0.75 s deadline would kill a long busy wait: wait
	// TrendsHookBusy and queue the rows for collect while trends.db stays
	// locked. Each row bumps its event's reads_after in the same savepoint.
	now := platform.Now()
	rows := make([]*store.TrendsRow, 0, len(n.Ids))
	for _, id := range n.Ids {
		rows = append(rows, &store.TrendsRow{Table: "codemap_reads", Cols: []string{"event_id", "path", "ts_epoch"},
			Vals: []any{id, n.Path, now}, Then: "codemap_reads_after"})
	}
	store.TrendsWriteOrSpool(filepath.Join(snap, "trends.db"), rows...)
}
