package collect

// col_tail_fixture.go: compression_fixture_void.collect (compression_fixture_void.py:
// 23-141, with _first_ts and candidates) and, on an upgrade drain
// (TOKEN_OPTIMIZER_UPGRADE_DRAIN == "1"), compression_scan_checkpoint.FixtureScan
// (compression_scan_checkpoint.py). Transcripts are listed in pathlib glob
// order (directory order, case-insensitive patterns) and their Bash calls come
// from the counted walk (counted_subagents.index_results).

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const colFVMatchUS = 900 * 1_000_000 // MATCH_SECONDS

type colFVRow struct {
	id   any
	when int64 // naive UTC, microseconds
	cmd  string
}

type colFVFile struct {
	path string
	side bool
}

type colFVCall struct {
	cmd string
	us  int64
}

// colTBFixtureVoid is compression_fixture_void.collect(conn, _counted_event_utc,
// CLAUDE_DIR / "projects", deadline_seconds) (-1 = None).
func colTBFixtureVoid(e *store.ColEnv, db *platform.SqlDB, deadline float64) pyx.JsonObj {
	started := ledger.Monotonic(e)
	colTBExec(db, "CREATE TABLE IF NOT EXISTS compression_fixture_verdicts (event_id INTEGER PRIMARY KEY, verdict TEXT NOT NULL)")
	cand := ColTBQuery(db, "SELECT c.id, c.timestamp, c.command_pattern FROM compression_events c "+
		"WHERE c.feature GLOB 'bash_compress*' AND COALESCE(c.session_id,'')='' AND COALESCE(c.session_uuid,'')='' "+
		"AND c.model='unknown' AND COALESCE(c.command_pattern,'')!='' AND c.original_tokens > c.compressed_tokens "+
		"AND NOT EXISTS (SELECT 1 FROM compression_fixture_verdicts v WHERE v.event_id=c.id) ORDER BY c.timestamp")
	var rows []colFVRow
	for _, r := range cand {
		when, ok := ledger.ColCtdEventUTC(r[1])
		if !ok {
			continue
		}
		cmd, isStr := r[2].(string)
		if !isStr {
			store.ColFail("fixture_void_command_type")
		}
		rows = append(rows, colFVRow{r[0], when, cmd})
	}
	counts := map[string]int{}
	pending := 0
	out := func() pyx.JsonObj {
		return pyx.JsonObj{{K: "candidates", V: len(rows)}, {K: "fixture", V: counts["fixture"]}, {K: "located", V: counts["located"]},
			{K: "uncovered", V: counts["uncovered"]}, {K: "pending", V: pending}}
	}
	projects := filepath.Join(e.ClaudeDir, "projects")
	if len(rows) == 0 || !quality.ColIsDir(projects) {
		return out()
	}
	low, high := rows[0].when, rows[0].when
	commands := map[string]bool{}
	for _, r := range rows {
		low, high = min(low, r.when), max(high, r.when)
		commands[r.cmd] = true
	}
	low, high = low-colFVMatchUS, high+colFVMatchUS
	var ck *colFVCheckpoint
	if v, _ := e.LookupEnv("TOKEN_OPTIMIZER_UPGRADE_DRAIN"); v == "1" {
		ck = colFVNewCheckpoint(db, commands)
	}
	type span struct{ first, last int64 }
	var spans []span
	calls := map[string][]int64{}
	files := colFVFiles(projects)
	for _, f := range files {
		if deadline >= 0 && ledger.Monotonic(e)-started >= deadline {
			pending = len(rows)
			return out()
		}
		st, err := os.Stat(f.path)
		if err != nil {
			if ck != nil {
				pending = len(rows)
				return out()
			}
			continue
		}
		last := colFVMtimeUS(st)
		if ck != nil && last < low {
			ck.proofs = append(ck.proofs, colFVProof{f.path, st.Size(), st.ModTime().UnixNano()})
		} else if ck != nil && !ck.track(f.path, st) {
			pending = len(rows)
			return out()
		}
		if last < low {
			continue
		}
		first, ok := colFVFirstTS(f.path)
		if !ok || first > high {
			continue
		}
		if !f.side {
			spans = append(spans, span{first, last})
		}
		var found []colFVCall
		if ck != nil {
			found, ok = ck.calls(f, st, commands)
			if !ok {
				pending = len(rows)
				return out()
			}
		} else {
			found = colFVIndexCalls(f, commands)
		}
		for _, c := range found {
			calls[c.cmd] = append(calls[c.cmd], c.us)
		}
	}
	if ck != nil && (!ck.stable() || !colFVSameFiles(files, colFVFiles(projects))) {
		pending = len(rows)
		return out()
	}
	for _, r := range rows {
		verdict := "uncovered"
		for _, dt := range calls[r.cmd] {
			if d := dt - r.when; d <= colFVMatchUS && d >= -colFVMatchUS {
				verdict = "located"
				break
			}
		}
		if verdict != "located" {
			for _, s := range spans {
				if s.first <= r.when && r.when <= s.last {
					verdict = "fixture"
					break
				}
			}
		}
		colTBExec(db, "INSERT OR IGNORE INTO compression_fixture_verdicts VALUES (?,?)", r.id, verdict)
		counts[verdict]++
	}
	colTBCommit(db)
	return out()
}

// colFVIndexCalls is the index_results loop: (stored command, dt) of each
// Bash call whose stored command is a candidate's.
func colFVIndexCalls(f colFVFile, commands map[string]bool) []colFVCall {
	var found []colFVCall
	for _, r := range ledger.ColCtdWalk(f.path, f.side).Results {
		if !r.NameStr || r.Name != "Bash" || !r.HasCmd || r.Cmd == "" {
			continue
		}
		if stored := ledger.ColCtdStoredCommand(r.Cmd); commands[stored] {
			found = append(found, colFVCall{stored, r.Us})
		}
	}
	return found
}

// colFVMtimeUS is datetime.fromtimestamp(st_mtime, timezone.utc) as naive
// microseconds (the float rounded half-even to the microsecond).
func colFVMtimeUS(st os.FileInfo) int64 {
	ip, fp := math.Modf(keepwarm.ColStatMtime(st))
	us := math.RoundToEven(fp * 1e6)
	if us >= 1e6 {
		us -= 1e6
		ip++
	} else if us < 0 {
		us += 1e6
		ip--
	}
	return int64(ip)*1_000_000 + int64(us)
}

// strptime(s, "%Y-%m-%dT%H:%M:%S") with _strptime's patterns (IGNORECASE).
var colFVStrptimeRX = pyx.LazyRe(`^([0-9]{4})-(1[0-2]|0[1-9]|[1-9])-(3[01]|[12][0-9]|0[1-9]|[1-9]| [1-9])[Tt]` +
	`(2[0-3]|[0-1][0-9]|[0-9]):([0-5][0-9]|[0-9]):(6[0-1]|[0-5][0-9]|[0-9])$`)

// ColFVStrptime parses str(stamp)[:19]; ok=false is the ValueError / TypeError.
func ColFVStrptime(stamp any) (int64, bool) {
	s, isStr := stamp.(string)
	if !isStr {
		return 0, false // str() of None / a number / a container is never such a date
	}
	s = ColTailRunePrefix(s, 19)
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			store.ColFail("fixture_void_first_ts_unicode") // \d matches Unicode digits
		}
	}
	m := colFVStrptimeRX().FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	n := make([]int, 7)
	for i := 1; i <= 6; i++ {
		n[i], _ = strconv.Atoi(strings.TrimSpace(m[i]))
	}
	if n[1] < 1 || n[6] > 59 {
		return 0, false // datetime() rejects year 0 and seconds 60, 61
	}
	t := time.Date(n[1], time.Month(n[2]), n[3], n[4], n[5], n[6], 0, time.UTC)
	if t.Day() != n[3] {
		return 0, false
	}
	return t.UnixMicro(), true
}

// colFVFirstTS is _first_ts(path): the first parseable "timestamp" of the
// first 50 lines (text mode, universal newlines, errors="replace").
func colFVFirstTS(path string) (int64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<16)
	var sm pyx.SurMasker // only a timestamp is read
	for n := 0; n < 50; n++ {
		var buf []byte
		end := false
		for {
			b, err := br.ReadByte()
			if err != nil {
				if err != io.EOF {
					return 0, false // OSError
				}
				end = true
				break
			}
			if b == '\n' {
				break
			}
			if b == '\r' {
				if nb, err := br.Peek(1); err == nil && nb[0] == '\n' {
					_, _ = br.ReadByte()
				}
				break
			}
			buf = append(buf, b)
		}
		if end && len(buf) == 0 {
			return 0, false
		}
		v, jerr := sm.Loads(pyx.CmDecodeUTF8Replace(buf))
		if jerr != nil {
			if errorsIsUnsureJSON(jerr) {
				store.ColFail("fixture_void_first_ts_json")
			}
		} else {
			var stamp any
			if o, ok := v.(pyx.JsonObj); ok {
				stamp = ColGet(o, "timestamp")
			}
			if us, ok := ColFVStrptime(stamp); ok {
				return us, true
			}
		}
		if end {
			return 0, false
		}
	}
	return 0, false
}

func errorsIsUnsureJSON(err error) bool { return errors.Is(err, pyx.ErrPyJSONUnsure) }

// colFVFiles is [(p, False) for p in projects.glob("*/*.jsonl")] +
// [(p, True) for p in projects.glob("*/*/subagents/agent-*.jsonl")].
func colFVFiles(projects string) []colFVFile {
	var main, side []colFVFile
	for _, d1 := range colFVDirs(projects) {
		for _, name := range colFVNames(d1) {
			if ln := strings.ToLower(name); strings.HasSuffix(ln, ".jsonl") {
				main = append(main, colFVFile{filepath.Join(d1, name), false})
			}
		}
	}
	for _, d1 := range colFVDirs(projects) {
		for _, d2 := range colFVDirs(d1) {
			sub := filepath.Join(d2, "subagents")
			if !platform.IsDirFollow(sub) {
				continue
			}
			for _, name := range colFVNames(sub) {
				ln := strings.ToLower(name)
				if strings.HasPrefix(ln, "agent-") && strings.HasSuffix(ln, ".jsonl") && len(ln) >= len("agent-.jsonl") {
					side = append(side, colFVFile{filepath.Join(sub, name), true})
				}
			}
		}
	}
	return append(main, side...)
}

// colFVNames lists a folder in directory order (os.scandir); none on an error.
func colFVNames(dir string) []string {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	entries, _ := d.ReadDir(-1)
	names := make([]string, 0, len(entries))
	for _, en := range entries {
		names = append(names, en.Name())
	}
	return names
}

// colFVDirs is the folders of colFVNames (entry.is_dir(), symlinks followed).
func colFVDirs(dir string) []string {
	var out []string
	for _, name := range colFVNames(dir) {
		if p := filepath.Join(dir, name); platform.IsDirFollow(p) {
			out = append(out, p)
		}
	}
	return out
}

// colFVSameFiles is set(files) == set(current) (WindowsPath equality ignores case).
func colFVSameFiles(a, b []colFVFile) bool {
	set := func(l []colFVFile) map[string]bool {
		m := map[string]bool{}
		for _, f := range l {
			m[strings.ToLower(f.path)+"|"+strconv.FormatBool(f.side)] = true
		}
		return m
	}
	x, y := set(a), set(b)
	if len(x) != len(y) {
		return false
	}
	for k := range x {
		if !y[k] {
			return false
		}
	}
	return true
}

// ---- compression_scan_checkpoint.FixtureScan -------------------------------------------

type colFVProof struct {
	path        string
	size, mtime int64
}

type colFVCheckpoint struct {
	db         *platform.SqlDB
	generation string
	proofs     []colFVProof
	digests    map[string]string
}

func colFVNewCheckpoint(db *platform.SqlDB, commands map[string]bool) *colFVCheckpoint {
	keys := make([]string, 0, len(commands))
	for k := range commands {
		keys = append(keys, k)
	}
	sort.Strings(keys) // code point order, as sorted() on str
	list := make([]any, len(keys))
	for i, k := range keys {
		list[i] = k
	}
	colTBExec(db, "CREATE TABLE IF NOT EXISTS compression_fixture_scan_progress "+
		"(path TEXT PRIMARY KEY, size INTEGER, mtime_ns INTEGER, sidechain INTEGER, generation TEXT, calls TEXT)")
	return &colFVCheckpoint{db: db, generation: ledger.ColCtdSHA(pyx.JsonDumps(list, true, false)), digests: map[string]string{}}
}

// colFVDigest is _digest(path, size): ok=false is its OSError.
func colFVDigest(path string, size int64) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	h := sha256.New()
	if n, err := io.CopyN(h, f, size); err != nil || n != size {
		return "", false // "transcript truncated during hashing" or a read error
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// track is FixtureScan.track: ok=false is the OSError the caller turns into pending.
func (c *colFVCheckpoint) track(path string, before os.FileInfo) bool {
	digest, ok := colFVDigest(path, before.Size())
	if !ok {
		return false
	}
	after, err := os.Stat(path)
	if err != nil || after.Size() != before.Size() || after.ModTime().UnixNano() != before.ModTime().UnixNano() {
		return false
	}
	c.digests[path] = digest
	c.proofs = append(c.proofs, colFVProof{path, before.Size(), before.ModTime().UnixNano()})
	return true
}

// calls is FixtureScan.calls: ok=false is None (or the caught OSError / ValueError).
func (c *colFVCheckpoint) calls(f colFVFile, before os.FileInfo, commands map[string]bool) ([]colFVCall, bool) {
	size, mtime := before.Size(), before.ModTime().UnixNano()
	side := 0
	if f.side {
		side = 1
	}
	gen := c.generation + ":" + c.digests[f.path]
	row := ColTBQuery(c.db, "SELECT calls FROM compression_fixture_scan_progress WHERE path=? AND size=? AND mtime_ns=? AND sidechain=? AND generation=?",
		f.path, size, mtime, side, gen)
	if len(row) > 0 {
		text, isStr := row[0][0].(string)
		if !isStr {
			store.ColFail("fixture_scan_calls_type")
		}
		v, err := pyx.JsonLoads(text)
		if err != nil {
			if errorsIsUnsureJSON(err) {
				store.ColFail("fixture_scan_calls_json")
			}
			return nil, false // ValueError
		}
		list, isList := v.([]any)
		if !isList {
			store.ColFail("fixture_scan_calls_shape") // unpacking raises TypeError / ValueError
		}
		var out []colFVCall
		for _, item := range list {
			pair, ok := item.([]any)
			if !ok || len(pair) != 2 {
				store.ColFail("fixture_scan_calls_shape")
			}
			cmd, ok1 := pair[0].(string)
			stamp, ok2 := pair[1].(string)
			if !ok1 || !ok2 {
				store.ColFail("fixture_scan_calls_shape")
			}
			d, ok := ledger.ColTailISO(stamp)
			if !ok {
				return nil, false // ValueError
			}
			if d.Aware {
				store.ColFail("fixture_scan_calls_aware")
			}
			out = append(out, colFVCall{cmd, d.WallUS})
		}
		return out, true
	}
	found := colFVIndexCalls(f, commands)
	after, err := os.Stat(f.path)
	if err != nil {
		return nil, false
	}
	if after.Size() != size || after.ModTime().UnixNano() != mtime {
		return nil, false
	}
	if digest, ok := colFVDigest(f.path, size); !ok || digest != c.digests[f.path] {
		return nil, false
	}
	payload := make([]any, len(found))
	for i, x := range found {
		payload[i] = []any{x.cmd, ledger.ColCtdISO(x.us)}
	}
	colTBExec(c.db, "INSERT OR REPLACE INTO compression_fixture_scan_progress VALUES (?,?,?,?,?,?)",
		f.path, size, mtime, side, gen, pyx.JsonDumps(payload, true, false))
	colTBCommit(c.db)
	return found, true
}

// stable is FixtureScan.stable().
func (c *colFVCheckpoint) stable() bool {
	for _, p := range c.proofs {
		st, err := os.Stat(p.path)
		if err != nil || st.Size() != p.size || st.ModTime().UnixNano() != p.mtime {
			return false
		}
		if want, ok := c.digests[p.path]; ok {
			if got, ok := colFVDigest(p.path, p.size); !ok || got != want {
				return false
			}
		}
	}
	return true
}
