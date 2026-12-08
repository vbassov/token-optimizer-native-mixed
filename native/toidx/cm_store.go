package main

// cm_store.go: codemap_index.CodeIndex: the per-project SQLite index (open,
// sync, store, queries, the read-only fallback). Same file name, schema, rows
// and meta keys as the Python module, so either implementation can read what
// the other wrote.

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
)

const (
	cmSchemaVersion = "2"
	cmMaxFiles      = 6000
	cmMaxDBBytes    = 96 * 1024 * 1024
	cmBuildBudget   = 8 * time.Second
	cmSweepBudget   = 2 * time.Second
)

const cmSchema = `
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS files (
    fid INTEGER PRIMARY KEY, path TEXT UNIQUE, mtime_ns INTEGER, size INTEGER,
    lang TEXT, tokens INTEGER, lines INTEGER, parse_ok INTEGER
);
CREATE TABLE IF NOT EXISTS defs (
    name TEXT, qual TEXT, kind TEXT, fid INTEGER, line INTEGER, end_line INTEGER, sig TEXT
);
CREATE TABLE IF NOT EXISTS imports (fid INTEGER, module TEXT, target TEXT);
CREATE TABLE IF NOT EXISTS refs (fid INTEGER, line INTEGER, caller TEXT, callee TEXT, n INTEGER);
CREATE INDEX IF NOT EXISTS defs_name ON defs(name);
CREATE INDEX IF NOT EXISTS defs_fid ON defs(fid);
CREATE INDEX IF NOT EXISTS refs_callee ON refs(callee);
CREATE INDEX IF NOT EXISTS refs_fid ON refs(fid);
CREATE INDEX IF NOT EXISTS imports_fid ON imports(fid);
CREATE INDEX IF NOT EXISTS imports_target ON imports(target);
`

var errCmIncomplete = errors.New("incomplete sweep")
var errCmCapped = errors.New("capped sweep")

// cmIndex is CodeIndex.
type cmIndex struct {
	root     string
	db       *pyDB
	dbPath   string
	complete bool
	capped   bool
	readonly bool
	stale    bool
}

// cmDecodeUTF8Replace is bytes.decode("utf-8", errors="replace") (one U+FFFD per
// maximal ill-formed subpart, as CPython does).
func cmDecodeUTF8Replace(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			out.WriteByte(c)
			i++
			continue
		}
		var need int
		lo, hi := byte(0x80), byte(0xBF)
		switch {
		case c >= 0xC2 && c <= 0xDF:
			need = 1
		case c == 0xE0:
			need, lo = 2, 0xA0
		case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
			need = 2
		case c == 0xED:
			need, hi = 2, 0x9F
		case c == 0xF0:
			need, lo = 3, 0x90
		case c >= 0xF1 && c <= 0xF3:
			need = 3
		case c == 0xF4:
			need, hi = 3, 0x8F
		default:
			out.WriteString("�")
			i++
			continue
		}
		j := i + 1
		ok := true
		for k := 0; k < need; k++ {
			if j >= len(b) {
				ok = false
				break
			}
			l, h := byte(0x80), byte(0xBF)
			if k == 0 {
				l, h = lo, hi
			}
			if b[j] < l || b[j] > h {
				ok = false
				break
			}
			j++
		}
		if ok {
			out.Write(b[i:j])
		} else {
			out.WriteString("�")
		}
		i = j
	}
	return out.String()
}

// cmReadText is Path.read_text(encoding="utf-8", errors="replace"): universal newlines.
func cmReadText(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := cmDecodeUTF8Replace(b)
	if strings.Contains(s, "\r") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
	}
	return s, nil
}

func cmDBClass(err error) string {
	var pe *pyDBError
	if errors.As(err, &pe) {
		return pe.class
	}
	return ""
}

// cmSQLiteName is the sqlite_errorname Python reports for an error.
func cmSQLiteName(err error) string {
	var se *sqlite3.Error
	if !errors.As(err, &se) {
		return "unknown"
	}
	switch se.Code() {
	case sqlite3.BUSY:
		return "SQLITE_BUSY"
	case sqlite3.LOCKED:
		return "SQLITE_LOCKED"
	case sqlite3.READONLY:
		return "SQLITE_READONLY"
	case sqlite3.IOERR:
		return "SQLITE_IOERR"
	case sqlite3.CORRUPT:
		return "SQLITE_CORRUPT"
	case sqlite3.CANTOPEN:
		return "SQLITE_CANTOPEN"
	case sqlite3.FULL:
		return "SQLITE_FULL"
	case sqlite3.NOTADB:
		return "SQLITE_NOTADB"
	case sqlite3.ERROR:
		return "SQLITE_ERROR"
	case sqlite3.CONSTRAINT:
		return "SQLITE_CONSTRAINT"
	}
	return "unknown"
}

func cmDiscardIndexFile(db string) {
	if filepath.Ext(db) != ".db" || filepath.Base(filepath.Dir(db)) != "codemap" {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(db + suffix)
	}
}

// cmOpen is CodeIndex.open(root).
func cmOpen(root string, dbPath string) (*cmIndex, error) {
	if dbPath == "" {
		p, err := cmIndexPath(root)
		if err != nil {
			return nil, cmErrorf("index dir unavailable: " + err.Error())
		}
		dbPath = p
	}
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o777); err != nil {
		return nil, cmErrorf("index dir unavailable: " + err.Error())
	}
	for attempt := 1; attempt <= 2; attempt++ {
		idx, err := cmOpenOnce(root, dbPath)
		if err == nil {
			return idx, nil
		}
		class := cmDBClass(err)
		if attempt == 1 && class == "DatabaseError" {
			cmDiscardIndexFile(dbPath) // a corrupt index is only a cache: rebuild it once
			continue
		}
		return nil, cmErrorf("index open failed: " + err.Error())
	}
	return nil, cmErrorf("index open failed")
}

func cmOpenOnce(root, dbPath string) (*cmIndex, error) {
	db, err := pyConnect(dbPath, 3*time.Second, false)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*cmIndex, error) {
		db.close()
		return nil, err
	}
	if _, err := db.exec("PRAGMA busy_timeout=3000"); err != nil {
		return fail(err)
	}
	if _, err := db.query("PRAGMA journal_mode=WAL"); err != nil {
		return fail(err)
	}
	if _, err := db.exec("CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT)"); err != nil {
		return fail(err)
	}
	row, err := db.queryRow("SELECT v FROM meta WHERE k='schema'")
	if err != nil {
		return fail(err)
	}
	if row == nil || row[0] != cmSchemaVersion {
		for _, t := range []string{"files", "defs", "imports", "refs"} {
			if _, err := db.exec("DROP TABLE IF EXISTS " + t); err != nil {
				return fail(err)
			}
		}
		if err := db.script(cmSchema); err != nil {
			return fail(err)
		}
		if _, err := db.exec("INSERT OR REPLACE INTO meta VALUES('schema', ?)", cmSchemaVersion); err != nil {
			return fail(err)
		}
		if _, err := db.exec("INSERT OR REPLACE INTO meta VALUES('root', ?)", root); err != nil {
			return fail(err)
		}
		if err := db.commit(); err != nil {
			return fail(err)
		}
	}
	return &cmIndex{root: root, db: db, dbPath: dbPath}, nil
}

func (x *cmIndex) close() {
	if x != nil && x.db != nil {
		x.db.close()
	}
}

func (x *cmIndex) drop(rel string) error {
	row, err := x.db.queryRow("SELECT fid FROM files WHERE path=?", rel)
	if err != nil || row == nil {
		return err
	}
	fid := row[0]
	for _, t := range []string{"defs", "imports", "refs"} {
		if _, err := x.db.exec("DELETE FROM "+t+" WHERE fid=?", fid); err != nil {
			return err
		}
	}
	_, err = x.db.exec("DELETE FROM files WHERE fid=?", fid)
	return err
}

// store is CodeIndex._store.
func (x *cmIndex) store(rel string, mtimeNS, size int64, f *cmFacts) error {
	if err := x.drop(rel); err != nil {
		return err
	}
	parseOK := 0
	if f.parseOK {
		parseOK = 1
	}
	if _, err := x.db.exec("INSERT INTO files (path, mtime_ns, size, lang, tokens, lines, parse_ok) VALUES (?,?,?,?,?,?,?)",
		rel, mtimeNS, size, smLanguage(rel), ptTokensFromBytes(size), int64(f.lines), int64(parseOK)); err != nil {
		return err
	}
	row, err := x.db.queryRow("SELECT last_insert_rowid()")
	if err != nil || row == nil {
		return err
	}
	fid := row[0]
	for _, d := range f.defs {
		if _, err := x.db.exec("INSERT INTO defs VALUES (?,?,?,?,?,?,?)", d.name, d.qual, d.kind, fid, int64(d.line), int64(d.end),
			prrRuneHead(d.sig, 240)); err != nil {
			return err
		}
	}
	for _, im := range f.imports {
		var target any
		if im.hasTgt {
			target = im.target
		}
		if _, err := x.db.exec("INSERT INTO imports VALUES (?,?,?)", fid, prrRuneHead(im.module, 200), target); err != nil {
			return err
		}
	}
	type grp struct {
		caller, callee string
		line, n        int
	}
	var order []*grp
	idx := map[[2]string]*grp{}
	for _, r := range f.refs {
		if pyStrLen(r.callee) < 2 {
			continue
		}
		k := [2]string{r.caller, r.callee}
		if g := idx[k]; g != nil {
			g.n++
		} else {
			g = &grp{r.caller, r.callee, r.line, 1}
			idx[k] = g
			order = append(order, g)
		}
	}
	for _, g := range order {
		if _, err := x.db.exec("INSERT INTO refs VALUES (?,?,?,?,?)", fid, int64(g.line), g.caller, g.callee, int64(g.n)); err != nil {
			return err
		}
	}
	return nil
}

func cmSuffixIsPython(p string) bool {
	s, _ := prrSuffix(p)
	return s == ".py"
}

// indexFile is CodeIndex.index_file.
func (x *cmIndex) indexFile(path string, st os.FileInfo) bool {
	rel, ok := cmRel(x.root, path)
	if !ok {
		return false
	}
	if st == nil {
		var err error
		if st, err = os.Stat(path); err != nil {
			_ = x.drop(rel)
			return false
		}
	}
	limit := int64(prrMaxJSBytes)
	if cmSuffixIsPython(path) {
		limit = prrMaxASTBytes
	}
	var facts *cmFacts
	if st.Size() > limit {
		facts = &cmFacts{parseOK: false}
	} else {
		src, err := cmReadText(path)
		if err != nil {
			_ = x.drop(rel)
			return false
		}
		facts = cmParseFile(path, x.root, src)
	}
	if err := x.store(rel, st.ModTime().UnixNano(), st.Size(), facts); err != nil {
		panic(cmPanic{err})
	}
	return true
}

// cmPanic carries a database error out of the store helpers (they run inside
// cmGuard, which turns it back into an error).
type cmPanic struct{ err error }

// cmGuard runs f and returns the database error it panicked with.
func cmGuard(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			if p, ok := r.(cmPanic); ok {
				err = p.err
				return
			}
			panic(r)
		}
	}()
	f()
	return nil
}

// refreshFile is CodeIndex.refresh_file.
func (x *cmIndex) refreshFile(path string) (bool, error) {
	p := cmResolve(path)
	rel, ok := cmRel(x.root, p)
	suffix, _ := prrSuffix(p)
	if !ok || !(suffix == ".py" || isJSSuffix(suffix)) {
		return false, nil
	}
	st, err := os.Stat(p)
	if err != nil {
		if err := x.drop(rel); err != nil {
			return false, err
		}
		return false, x.db.commit()
	}
	row, err := x.db.queryRow("SELECT mtime_ns, size FROM files WHERE path=?", rel)
	if err != nil {
		return false, err
	}
	if row == nil || row[0] != st.ModTime().UnixNano() || row[1] != st.Size() {
		if err := cmGuard(func() { x.indexFile(p, st) }); err != nil {
			return false, err
		}
		if err := x.db.commit(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// cmWalkSources is _iter_source_files + the loop body of its callers: fn gets
// every supported file in os.walk order; returning false stops the walk (a
// break in the Python for loop). The error is errCmIncomplete / errCmCapped
// where the generator raises them.
func cmWalkSources(root string, deadline time.Time, fn func(path string) bool) error {
	count := 0
	var walk func(dir string) (stop bool, err error)
	walk = func(dir string) (bool, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, nil // os.walk ignores an unreadable directory
		}
		var dirs, files []string
		linkDirs := map[string]bool{}
		for _, e := range entries {
			isDir := e.IsDir()
			if !isDir && e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				if st, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && st.IsDir() {
					isDir = true
					if e.Type()&os.ModeSymlink != 0 {
						linkDirs[e.Name()] = true
					}
				}
			}
			if isDir {
				dirs = append(dirs, e.Name())
			} else {
				files = append(files, e.Name())
			}
		}
		var keep []string
		for _, d := range dirs {
			if !chSkipDirs[d] && !strings.HasPrefix(d, ".") {
				keep = append(keep, d)
			}
		}
		sort.Strings(keep)
		sort.Strings(files)
		for _, fn2 := range files {
			suffix, ok := prrSuffix(fn2)
			if !ok || !(suffix == ".py" || isJSSuffix(suffix)) {
				continue
			}
			if strings.HasSuffix(fn2, ".min.js") || strings.HasSuffix(fn2, ".bundle.js") || strings.HasSuffix(fn2, ".d.ts") {
				continue
			}
			count++
			if time.Now().After(deadline) {
				return true, errCmIncomplete
			}
			if count > cmMaxFiles {
				return true, errCmCapped
			}
			if !fn(filepath.Join(dir, fn2)) {
				return true, nil
			}
		}
		for _, d := range keep {
			if linkDirs[d] {
				continue
			}
			stop, err := walk(filepath.Join(dir, d))
			if stop || err != nil {
				return stop, err
			}
		}
		return false, nil
	}
	_, err := walk(root)
	return err
}

type cmSyncStats struct{ parsed, unchanged, removed int }

// sync is CodeIndex.sync(budget).
func (x *cmIndex) sync(budget time.Duration) (cmSyncStats, error) {
	start := time.Now()
	var stats cmSyncStats
	row, err := x.db.queryRow("SELECT v FROM meta WHERE k='complete'")
	if err != nil {
		return stats, err
	}
	first := row == nil || row[0] != "1"
	if budget <= 0 {
		budget = cmSweepBudget
		if first {
			budget = cmBuildBudget
		}
	}
	deadline := start.Add(budget)
	type fp struct{ mtime, size int64 }
	known := map[string]fp{}
	rows, err := x.db.query("SELECT path, mtime_ns, size FROM files")
	if err != nil {
		return stats, err
	}
	for _, r := range rows {
		p, _ := r[0].(string)
		m, _ := r[1].(int64)
		s, _ := r[2].(int64)
		known[p] = fp{m, s}
	}
	seen := map[string]bool{}
	timedOut := false
	x.capped = false
	var innerErr error
	walkErr := cmWalkSources(x.root, deadline, func(p string) bool {
		rel, ok := cmRel(x.root, p)
		if !ok {
			return true
		}
		seen[rel] = true
		st, err := os.Stat(p)
		if err != nil {
			return true
		}
		if k, has := known[rel]; has && k == (fp{st.ModTime().UnixNano(), st.Size()}) {
			stats.unchanged++
			return true
		}
		if time.Now().After(deadline) {
			timedOut = true
			return false
		}
		if err := cmGuard(func() { x.indexFile(p, st) }); err != nil {
			innerErr = err
			return false
		}
		stats.parsed++
		if stats.parsed%200 == 0 {
			if err := x.db.commit(); err != nil {
				innerErr = err
				return false
			}
			if fi, err := os.Stat(x.dbPath); err == nil && fi.Size() > cmMaxDBBytes {
				timedOut = true
				return false
			}
		}
		return true
	})
	if innerErr != nil {
		return stats, innerErr
	}
	switch walkErr {
	case errCmIncomplete:
		timedOut = true
	case errCmCapped:
		x.capped = true
	case nil:
		if !timedOut && time.Now().After(deadline) {
			timedOut = true // the for-else clause (the loop ended without a break)
		}
	}
	if !timedOut {
		for rel := range known {
			if !seen[rel] {
				if err := x.drop(rel); err != nil {
					return stats, cmErrorf("index sync failed: " + err.Error())
				}
				stats.removed++
			}
		}
	}
	x.complete = !timedOut
	setMeta := func(k, v string) error {
		_, err := x.db.exec("INSERT OR REPLACE INTO meta VALUES('"+k+"', ?)", v)
		return err
	}
	cappedV, completeV := "0", "0"
	if x.capped && !timedOut {
		cappedV = "1"
	}
	if x.complete {
		completeV = "1"
	}
	for _, kv := range [][2]string{{"capped", cappedV}, {"complete", completeV}} {
		if err := setMeta(kv[0], kv[1]); err != nil {
			return stats, cmErrorf("index sync failed: " + err.Error())
		}
	}
	if err := x.db.commit(); err != nil {
		return stats, cmErrorf("index sync failed: " + err.Error())
	}
	return stats, nil
}

// ---- reads ----

const (
	cmDefCols = "d.name, d.qual, d.kind, f.path, d.line, d.end_line, d.sig"
	cmDefFrom = "FROM defs d JOIN files f ON f.fid=d.fid"
)

// cmDefRow is one (name, qual, kind, path, line, end_line, sig) row.
type cmDefRow struct {
	name, qual, kind, path string
	line, end              int64
	sig                    string
}

func cmStr(v any) string {
	s, _ := v.(string)
	return s
}

func cmInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return int64(x)
	}
	return 0
}

func cmDefRows(rows [][]any) []cmDefRow {
	out := make([]cmDefRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, cmDefRow{cmStr(r[0]), cmStr(r[1]), cmStr(r[2]), cmStr(r[3]), cmInt(r[4]), cmInt(r[5]), cmStr(r[6])})
	}
	return out
}

// fileRow is file_row(rel): path, mtime_ns, size, lang, tokens, lines, parse_ok.
func (x *cmIndex) fileRow(rel string) ([]any, error) {
	return x.db.queryRow("SELECT path, mtime_ns, size, lang, tokens, lines, parse_ok FROM files WHERE path=?", rel)
}

// findDefs is find_defs(symbol, limit=40).
func (x *cmIndex) findDefs(symbol string) ([]cmDefRow, error) {
	const limit = 40
	if strings.Contains(symbol, ".") {
		rows, err := x.db.query("SELECT "+cmDefCols+" "+cmDefFrom+" WHERE d.qual=? OR d.qual LIKE ? ORDER BY f.path, d.line LIMIT ?",
			symbol, "%."+symbol, int64(limit))
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			return cmDefRows(rows), nil
		}
		symbol = symbol[strings.LastIndex(symbol, ".")+1:]
	}
	rows, err := x.db.query("SELECT "+cmDefCols+" "+cmDefFrom+" WHERE d.name=? ORDER BY d.kind='variable', f.path, d.line LIMIT ?",
		symbol, int64(limit))
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 {
		return cmDefRows(rows), nil
	}
	esc := strings.ReplaceAll(symbol, `\`, "")
	esc = strings.ReplaceAll(esc, "%", `\%`)
	esc = strings.ReplaceAll(esc, "_", `\_`)
	rows, err = x.db.query("SELECT "+cmDefCols+" "+cmDefFrom+" WHERE d.name LIKE ? ESCAPE '\\' AND d.kind!='variable' "+
		"ORDER BY length(d.name), f.path, d.line LIMIT ?", "%"+esc+"%", int64(min(limit, 15)))
	if err != nil {
		return nil, err
	}
	return cmDefRows(rows), nil
}

type cmCallerRow struct {
	path   string
	line   int64
	caller string
	n      int64
}

// callers is callers(symbol, limit=300).
func (x *cmIndex) callers(symbol string) ([]cmCallerRow, error) {
	name := symbol[strings.LastIndex(symbol, ".")+1:]
	rows, err := x.db.query("SELECT f.path, r.line, r.caller, r.n FROM refs r JOIN files f ON f.fid=r.fid "+
		"WHERE r.callee=? ORDER BY f.path, r.line LIMIT ?", name, int64(300))
	if err != nil {
		return nil, err
	}
	out := make([]cmCallerRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, cmCallerRow{cmStr(r[0]), cmInt(r[1]), cmStr(r[2]), cmInt(r[3])})
	}
	return out, nil
}

type cmOutlineRow struct {
	name, qual, kind string
	line, end        int64
	sig              string
}

// outline is outline(rel).
func (x *cmIndex) outline(rel string) ([]cmOutlineRow, error) {
	rows, err := x.db.query("SELECT d.name, d.qual, d.kind, d.line, d.end_line, d.sig FROM defs d "+
		"JOIN files f ON f.fid=d.fid WHERE f.path=? ORDER BY d.line", rel)
	if err != nil {
		return nil, err
	}
	out := make([]cmOutlineRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, cmOutlineRow{cmStr(r[0]), cmStr(r[1]), cmStr(r[2]), cmInt(r[3]), cmInt(r[4]), cmStr(r[5])})
	}
	return out, nil
}

type cmImportRow struct {
	module, target string
	hasTarget      bool
}

// importsOf is imports_of(rel).
func (x *cmIndex) importsOf(rel string) ([]cmImportRow, error) {
	rows, err := x.db.query("SELECT i.module, i.target FROM imports i JOIN files f ON f.fid=i.fid WHERE f.path=?", rel)
	if err != nil {
		return nil, err
	}
	out := make([]cmImportRow, 0, len(rows))
	for _, r := range rows {
		t, has := r[1].(string)
		out = append(out, cmImportRow{cmStr(r[0]), t, has && t != ""})
	}
	return out, nil
}

// importersOf is importers_of(rel, limit=60).
func (x *cmIndex) importersOf(rel string) ([]string, error) {
	stem := strings.TrimSuffix(filepath.Base(rel), func() string { s, _ := prrSuffix(rel); return s }())
	if stem == "__init__" || stem == "index" {
		if p := filepath.Base(filepath.Dir(rel)); p != "." && p != "" {
			stem = p
		}
	}
	rows, err := x.db.query("SELECT DISTINCT f.path FROM imports i JOIN files f ON f.fid=i.fid "+
		"WHERE f.path!=? AND (i.target=? OR (i.target IS NULL AND (i.module=? OR i.module LIKE ? OR i.module LIKE ?))) "+
		"ORDER BY f.path LIMIT ?", rel, rel, stem, "%."+stem, "%/"+stem, int64(60))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, cmStr(r[0]))
	}
	return out, nil
}

// fileTokens is file_tokens(rel).
func (x *cmIndex) fileTokens(rel string) int64 {
	row, err := x.db.queryRow("SELECT tokens FROM files WHERE path=?", rel)
	if err != nil || row == nil {
		return 0
	}
	return cmInt(row[0])
}

// counts is counts().
func (x *cmIndex) counts() (map[string]int64, error) {
	out := map[string]int64{}
	for _, t := range []string{"files", "defs", "imports", "refs"} {
		row, err := x.db.queryRow("SELECT COUNT(*) FROM " + t)
		if err != nil || row == nil {
			return nil, err
		}
		out[t] = cmInt(row[0])
	}
	return out, nil
}

// relOf is rel(path): a relative path is taken from the current directory.
func (x *cmIndex) relOf(path string) (string, bool) {
	if !filepath.IsAbs(path) {
		if cwd, err := os.Getwd(); err == nil {
			path = filepath.Join(cwd, path)
		}
	}
	return cmRel(x.root, path)
}

// ---- open_synced ----

// cmFileURI is the SQLite URI of a Windows path. Not "file:///C:/...": the
// ncruces VFS hands "/C:/..." to Windows, which refuses it.
func cmFileURI(p string, extra string) string {
	s := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(p))
	if strings.HasPrefix(s, "//") { // UNC: an empty authority, then the path
		s = "//" + s
	}
	return "file:" + s + extra
}

// cmOpenSynced is open_synced(start, budget_s).
func cmOpenSynced(start string, budget time.Duration) (*cmIndex, error) {
	root, err := cmFindProjectRoot(start)
	if err != nil {
		return nil, cmErrorf("query failed at open/sync (SQLite unavailable; data dir codemap)")
	}
	dbPath, perr := cmIndexPath(root)
	if perr != nil {
		return nil, cmErrorf("query failed at open/sync (SQLite unavailable; data dir codemap)")
	}
	idx, werr := cmOpen(root, "")
	if werr == nil {
		if _, serr := idx.sync(budget); serr == nil {
			return idx, nil
		} else {
			werr = serr
		}
		idx.close()
	}
	return cmOpenReadOnly(root, dbPath, werr)
}

func cmOpenReadOnly(root, dbPath string, writeErr error) (*cmIndex, error) {
	dataDir := filepath.Base(filepath.Dir(dbPath))
	failure := func(readErr error) error {
		if _, isCm := readErr.(*cmError); isCm {
			return readErr
		}
		cause := writeErr
		if cmDBClass(readErr) != "" {
			cause = readErr
		}
		return &cmError{msg: "query failed at open/sync (SQLite " + cmSQLiteName(cause) + "; data dir " + dataDir + ")", cause: cause}
	}
	abs := cmResolve(dbPath)
	open := func(extra string) (*pyDB, error) {
		c, err := sqlite3.OpenFlags(cmFileURI(abs, extra), sqlite3.OPEN_READONLY|sqlite3.OPEN_URI)
		if err != nil {
			return nil, pyErr(err)
		}
		if err := c.BusyTimeout(3 * time.Second); err != nil {
			c.Close()
			return nil, pyErr(err)
		}
		return &pyDB{c: c}, nil
	}
	immutable := false
	db, err := open("?mode=ro")
	if err == nil {
		_, err = db.queryRow("SELECT v FROM meta WHERE k='schema'")
		if err != nil {
			db.close()
		}
	}
	if err != nil {
		db, err = open("?mode=ro&immutable=1")
		if err != nil {
			return nil, failure(err)
		}
		immutable = true
	}
	idx := &cmIndex{root: root, db: db, dbPath: dbPath, readonly: true, stale: immutable}
	fail := func(e error) (*cmIndex, error) {
		idx.close()
		return nil, failure(e)
	}
	ver, err := db.queryRow("SELECT v FROM meta WHERE k='schema'")
	if err != nil {
		return fail(err)
	}
	if ver == nil || ver[0] != cmSchemaVersion {
		return fail(cmErrorf("read-only index schema mismatch"))
	}
	row, err := db.queryRow("SELECT v FROM meta WHERE k='complete'")
	if err != nil {
		return fail(err)
	}
	idx.complete = row != nil && row[0] == "1"
	cappedRow, err := db.queryRow("SELECT v FROM meta WHERE k='capped'")
	if err != nil {
		return fail(err)
	}
	idx.capped = cappedRow != nil && cappedRow[0] == "1"
	type fp struct{ mtime, size int64 }
	known := map[string]fp{}
	rows, err := db.query("SELECT path, mtime_ns, size FROM files")
	if err != nil {
		return fail(err)
	}
	for _, r := range rows {
		known[cmStr(r[0])] = fp{cmInt(r[1]), cmInt(r[2])}
	}
	seen := map[string]bool{}
	walkErr := cmWalkSources(root, time.Now().Add(cmSweepBudget), func(p string) bool {
		rel, ok := cmRel(root, p)
		if !ok {
			return true
		}
		seen[rel] = true
		st, err := os.Stat(p)
		if err != nil {
			idx.stale = true
			return true
		}
		if k, has := known[rel]; !has || k != (fp{st.ModTime().UnixNano(), st.Size()}) {
			idx.stale = true
		}
		return true
	})
	switch walkErr {
	case errCmCapped:
		if !idx.capped {
			idx.stale = true
		}
	case errCmIncomplete:
		idx.stale = true
	}
	same := len(seen) == len(known)
	if same {
		for k := range known {
			if !seen[k] {
				same = false
				break
			}
		}
	}
	idx.stale = idx.stale || !same
	return idx, nil
}
