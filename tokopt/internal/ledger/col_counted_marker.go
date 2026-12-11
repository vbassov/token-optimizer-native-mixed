package ledger

// col_counted_marker.go (P5a): the pre-ledger marker backfill and the
// drain's full counted pass. Ports of savings._counted_marker_backfill
// (837-1000), savings._counted_backfill_all (1009-1011) and
// upgrade_drain_control.py: commit_marker_cursor and counted_backfill_all
// (258-287).

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type colCtdMarkStats struct {
	files, rows int
	done        bool
}

// ColCountedMarkerBackfill is _counted_marker_backfill(conn, max_files,
// deadline_seconds, quiet): it returns stats["done"]. maxFiles is a count,
// ColMarkerDefault (120) or ColMarkerUnlimited (None); deadlineSeconds <= 0
// is None. The Python default deadline is colCountedPassDeadline (6.0).
func ColCountedMarkerBackfill(e *store.ColEnv, maxFiles int, deadlineSeconds float64) (done bool) {
	st := &colCtdMarkStats{}
	colCtdGuard(func() { colCtdMarkerPass(e, e.DB, maxFiles, deadlineSeconds, st) })
	return st.done
}

// ColCountedBackfillAll is _counted_backfill_all(conn, quiet)
// (upgrade_drain_control.counted_backfill_all): (stats["pending_sessions"],
// stats["marker_backfill_done"]).
//
// Python ends with _counted_rollup_rows(_counted_stored_rows(conn)) into
// stats["pricing_coverage"], a pure read nobody on this path uses; it is left
// out (it only matters when it raises, on malformed stored rows).
func ColCountedBackfillAll(e *store.ColEnv) (pendingSessions int, markerDone bool) {
	db := e.DB
	pendingSessions = ColCountedUpdate(e, 1_000_000_000, 0)
	cursor := func() (string, bool) {
		row, err := db.QueryRow("SELECT value FROM token_optimizer_meta WHERE key=?", colCtdMetaMarkerCursor)
		if err != nil {
			if store.ColDBErr(err) == nil {
				panic(err)
			}
			return "\x00none", true // None (sqlite3.Error)
		}
		if row == nil {
			return "s:", true // ""
		}
		switch x := row[0].(type) {
		case string:
			return "s:" + x, true
		case nil:
			return "\x00none", true
		}
		return "", false
	}
	first, ok := cursor()
	if !ok {
		store.ColFail("counted_marker_cursor_type")
	}
	seen := map[string]bool{first: true}
	for i := 0; i < 1000; i++ {
		st := &colCtdMarkStats{}
		colCtdGuard(func() { colCtdMarkerPass(e, db, 500, 0, st) })
		markerDone = st.done
		if markerDone || st.files == 0 {
			break
		}
		cur, ok := cursor()
		if !ok {
			store.ColFail("counted_marker_cursor_type")
		}
		if seen[cur] {
			break
		}
		seen[cur] = true
	}
	return pendingSessions, markerDone
}

// colCtdCommitMarkerCursor is upgrade_drain_control.commit_marker_cursor(conn, key, cursor).
func colCtdCommitMarkerCursor(db *platform.SqlDB, cursor string) {
	colCtdExec(db, "INSERT INTO token_optimizer_meta (key, value) VALUES (?, ?) "+
		"ON CONFLICT(key) DO UPDATE SET value=excluded.value "+
		"WHERE token_optimizer_meta.value < excluded.value", colCtdMetaMarkerCursor, cursor)
	colCtdCommit(db)
}

func colCtdMarkerPass(e *store.ColEnv, db *platform.SqlDB, maxFiles int, deadline float64, st *colCtdMarkStats) {
	if maxFiles == ColMarkerDefault {
		maxFiles = ColCtdMarkerFilesPerPass
	}
	colCtdReprice(db)
	colCtdCommit(db)
	list, stored := ColCtdStoredRows(db)
	var mk []ColCtdRow
	oldBySession := map[string][]ColCtdRow{}
	for _, r := range list {
		if r["source"] != "mk" {
			continue
		}
		mk = append(mk, r)
		if s, ok := r["session_uuid"].(string); ok {
			oldBySession[s] = append(oldBySession[s], r)
		}
	}
	retry := 0
	for _, old := range mk {
		detail := ColCtdRowDetail(old)
		key, ok := old["event_key"].(string)
		if !ok {
			store.ColFail("counted_row_key_type")
		}
		var fst os.FileInfo
		if p, ok := ColCtdSessionPath(e, db, old["session_uuid"]); ok {
			if s, err := os.Stat(p); err == nil {
				fst = s
			}
		}
		switch {
		case fst == nil:
			colCtdMarkIncomplete(db, key, detail, nil)
		case ColCtdJSONEqStr(ColCtdGet(detail, "version"), ColCtdPricingVersion) &&
			!store.ColTruthy(ColCtdGet(detail, "refresh_incomplete")) &&
			quality.ColCtdEqDB(old["transcript_mtime"], keepwarm.ColStatMtime(fst)) &&
			ColCtdJSONEqInt(ColCtdGet(detail, "file_size"), fst.Size()):
			continue
		case !ColCtdJSONEqStr(ColCtdGet(detail, "attempted_version"), ColCtdPricingVersion) ||
			!colCtdJSONEqPair(ColCtdGet(detail, "attempted_source"), fst.ModTime().UnixNano(), fst.Size()):
			retry++
		}
	}
	colCtdExec(db, "CREATE TABLE IF NOT EXISTS token_optimizer_meta (key TEXT PRIMARY KEY, value TEXT)")
	row := colCtdQueryRow(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", ColCtdMetaMarkerDone)
	doneFlag := row != nil && row[0] == "1"
	if doneFlag && retry == 0 {
		colCtdCommit(db)
		st.done = true
		return
	}
	if doneFlag {
		colCtdExec(db, "DELETE FROM token_optimizer_meta WHERE key IN (?, ?)", ColCtdMetaMarkerDone, colCtdMetaMarkerCursor)
	}
	row = colCtdQueryRow(db, "SELECT value FROM token_optimizer_meta WHERE key = ?", colCtdMetaMarkerCursor)
	cursor, cursorStr := "", true
	if row != nil {
		switch x := row[0].(type) {
		case string:
			cursor = x
		case nil, []byte:
			cursorStr = false // `sp <= cursor` raises TypeError
		default:
			store.ColFail("counted_marker_cursor_type")
		}
	}
	base := filepath.Join(e.ClaudeDir, "projects")
	var paths []string
	if colCtdExists(base) {
		paths = colCtdGlobLevel(colCtdGlobLevel([]string{base}, colCtdAny, true), ColGlobJSONL, false)
		sort.Strings(paths)
	}
	eraLocal := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC).Unix()
	eraUTC, ok := ColCtdLocalToUTC(eraLocal)
	if !ok {
		store.ColFail("counted_era_localtime")
	}
	eraEpoch := float64(eraUTC)
	started := Monotonic(e)
	tables := ColCtdTables(e)
	processed := false
	last, lastSet := cursor, cursorStr
	for _, sp := range paths {
		// The full drain records its progress after every file; the other
		// passes do it after a file that wrote, so the write lock is not held
		// while the next transcript is walked.
		if processed && (e.Drain == "full" || db.InTransaction()) {
			colCtdCommitMarkerCursor(db, last)
			processed = false
		}
		if !cursorStr {
			ColCtdRaise()
		}
		if sp <= cursor {
			continue
		}
		if maxFiles != ColMarkerUnlimited && st.files >= maxFiles {
			break
		}
		if deadline > 0 && Monotonic(e)-started > deadline {
			break
		}
		last, lastSet = sp, true
		st.files++
		processed = true
		colCtdMarkerFile(db, sp, oldBySession, stored, eraEpoch, tables, st)
	}
	if len(paths) == 0 || (lastSet && last == paths[len(paths)-1]) {
		colCtdExec(db, "INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES (?, '1')", ColCtdMetaMarkerDone)
		st.done = true
	} else {
		colCtdCommitMarkerCursor(db, last)
	}
	colCtdCommit(db)
	if !e.Quiet && st.rows > 0 {
		ColEnvPrint(e, fmt.Sprintf("[Token Optimizer] counted-cumulative marker backfill: %d file(s), %d marker row(s).",
			st.files, st.rows))
	}
}

// colCtdMarkerFile is the body of the marker backfill's per-file loop.
func colCtdMarkerFile(db *platform.SqlDB, sp string, oldBySession map[string][]ColCtdRow, stored map[string]ColCtdRow,
	eraEpoch float64, tables dbcore.UpsPriceTables, st *colCtdMarkStats) {
	sid := platform.PathStem(sp)
	oldRows := oldBySession[sid]
	markAll := func(proof *ColCtdProof) {
		for _, old := range oldRows {
			colCtdMarkIncomplete(db, old["event_key"].(string), ColCtdRowDetail(old), proof)
		}
	}
	stat := func() os.FileInfo { // path.stat() outside any try: an OSError ends the pass
		s, err := os.Stat(sp)
		if err != nil {
			ColCtdRaise()
		}
		return s
	}
	var proof *ColCtdProof
	pst, err := os.Stat(sp)
	if err == nil {
		if keepwarm.ColStatMtime(pst) >= eraEpoch && len(oldRows) == 0 {
			return
		}
		var sizes []any
		for _, r := range oldRows {
			sizes = append(sizes, colCtdGetDef(ColCtdRowDetail(r), "file_size", int64(0)))
		}
		proof, err = ColCtdFileProof(sp, sizes)
	}
	if err != nil {
		var attempted *ColCtdProof
		if s, err := os.Stat(sp); err == nil {
			attempted = &ColCtdProof{mtimeNS: s.ModTime().UnixNano(), size: s.Size()}
		}
		markAll(attempted)
		return
	}
	d := ColCtdWalk(sp, false)
	if !d.markersOK {
		store.ColFail("counted_marker_size") // int("") raises in Python's walk, or a size too long to port
	}
	turns, compacts, markers := d.Turns, d.Compacts, d.markers
	if len(turns) == 0 || len(markers) == 0 {
		markAll(proof)
		return
	}
	if s := stat(); s.ModTime().UnixNano() != proof.mtimeNS {
		markAll(proof)
		return
	}
	if s := stat(); s.Size() != proof.size {
		markAll(proof)
		return
	}
	continuousSession := true
	for _, old := range oldRows {
		detail := ColCtdRowDetail(old)
		var continuous bool
		if size := ColCtdGet(detail, "file_size"); size != nil {
			continuous = colCtdPrefixMatches(proof, size, ColCtdGet(detail, "file_sha256"))
		} else {
			continuous = old["transcript_mtime"] == nil || quality.ColCtdEqDB(old["transcript_mtime"], keepwarm.ColStatMtime(stat()))
			continuous = colCtdMarkerIdentity(old, turns, compacts, markers, tables, continuous)
		}
		if !continuous {
			continuousSession = false
		}
	}
	if !continuousSession {
		markAll(proof)
		return
	}
	if ColCtdISO(turns[0].Us)[:7] >= ColCtdEraStart[:7] {
		return
	}
	for i, m := range markers {
		tok := int64(colCtdMarkerMedianTokens)
		basis := "estimated_marker"
		if m.hasTok && m.tok != 0 {
			tok, basis = m.tok, "sized_marker"
		}
		ev := turns[0].Us
		if m.hasTS {
			ev = m.us
		}
		score := ColCtdScoreDetail(turns, compacts, ev, tok, tables, false)
		key := "mk:" + sid + ":" + strconv.Itoa(i)
		old := stored[key]
		if colCtdStoreScore(db, key, "mk", sid, ColCtdISO(ev), tok, score, keepwarm.ColStatMtime(stat()), proof, old,
			basis, false, nil, true) {
			st.rows++
		}
	}
}

// colCtdMarkerIdentity is the try block that re-derives an old marker row
// without a digest: (ValueError, IndexError, TypeError) -> False.
func colCtdMarkerIdentity(old ColCtdRow, turns []ColCtdTurn, compacts []int64, markers []colCtdMarker,
	tables dbcore.UpsPriceTables, continuous bool) bool {
	key := old["event_key"].(string)
	i := strings.LastIndex(key, ":")
	if i < 0 {
		return false // IndexError
	}
	index, valid, sure := pyx.IntStr(key[i+1:])
	if !sure {
		store.ColFail("counted_marker_index")
	}
	if !valid {
		return false
	}
	if index < 0 {
		index += int64(len(markers))
	}
	if index < 0 || index >= int64(len(markers)) {
		return false
	}
	m := markers[index]
	ev := turns[0].Us
	if m.hasTS {
		ev = m.us
	}
	tok := int64(colCtdMarkerMedianTokens)
	if m.hasTok && m.tok != 0 {
		tok = m.tok
	}
	prev := ColCtdScoreDetail(turns, compacts, ev, tok, tables, false)
	return continuous && quality.ColCtdEqDB(old["event_ts"], ColCtdISO(ev)) && quality.ColCtdEqDB(old["tokens"], tok) &&
		prev.Observed && quality.ColCtdEqDB(old["reread_tokens"], prev.rereadTokens) &&
		quality.ColCtdEqDB(old["turns_counted"], prev.turnsCounted)
}
