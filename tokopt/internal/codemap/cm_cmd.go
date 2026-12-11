package codemap

// cm_cmd.go: `tokopt codemap ...`, codemap.py natively: find | show | callers |
// outline | deps | refresh | stats, the same options, answer text, caps, ledger
// rows and exit codes. Lookups fail open: any index problem is one line asking
// the agent to use Grep/Read, exit 0.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	cmMaxOutChars  = 3200
	cmMaxShowLines = 120
)

// cmOut is _Out: a line buffer with a hard character cap.
type cmOut struct {
	lines         []string
	size, dropped int
}

func (o *cmOut) add(line string) bool {
	n := pyx.RuneLen(line)
	if o.size+n+1 > cmMaxOutChars {
		o.dropped++
		return false
	}
	o.lines = append(o.lines, line)
	o.size += n + 1
	return true
}

func (o *cmOut) text(moreHint string) string {
	out := append([]string(nil), o.lines...)
	if o.dropped > 0 {
		out = append(out, "... +"+strconv.Itoa(o.dropped)+" more lines cut at the answer cap"+moreHint)
	}
	return strings.Join(out, "\n")
}

func cmI(n int64) string { return strconv.FormatInt(n, 10) }

func cmLastPart(s string) string { return s[strings.LastIndex(s, ".")+1:] }

func cmFilterDefs(rows []cmDefRow, within string) []cmDefRow {
	if within == "" {
		return rows
	}
	var out []cmDefRow
	for _, r := range rows {
		if strings.Contains(r.path, within) {
			out = append(out, r)
		}
	}
	return out
}

func cmFind(idx *cmIndex, symbol, within string, out *cmOut) ([]string, error) {
	rows, err := idx.findDefs(symbol)
	if err != nil {
		return nil, err
	}
	rows = cmFilterDefs(rows, within)
	if len(rows) == 0 {
		c, err := idx.counts()
		if err != nil {
			return nil, err
		}
		out.add("no definition of '" + symbol + "' in the index (" + cmI(c["files"]) + " files)." +
			" It may be external, dynamic, or in an unsupported language.")
		return nil, nil
	}
	exact := false
	for _, r := range rows {
		exact = exact || r.name == cmLastPart(symbol)
	}
	note := " (partial-name matches)"
	if exact {
		note = ""
	}
	out.add(strconv.Itoa(len(rows)) + " definition(s) of '" + symbol + "'" + note + ":")
	for _, r := range rows {
		out.add(r.path + ":" + cmSpan(r.line, r.end) + "  " + r.kind + " " + r.qual + "  " + r.sig)
	}
	if exact && len(rows) <= 6 {
		return []string{rows[0].path}, nil
	}
	return nil, nil
}

func cmShow(idx *cmIndex, symbol, within string, maxLines int, out *cmOut) ([]string, error) {
	rows, err := idx.findDefs(symbol)
	if err != nil {
		return nil, err
	}
	rows = cmFilterDefs(rows, within)
	var strict []cmDefRow
	for _, r := range rows {
		if r.name == cmLastPart(symbol) || r.qual == symbol {
			strict = append(strict, r)
		}
	}
	if len(strict) > 0 {
		rows = strict
	}
	if len(rows) == 0 {
		out.add("no definition of '" + symbol + "' in the index.")
		return nil, nil
	}
	rows = append([]cmDefRow(nil), rows...)
	key := func(r cmDefRow) int {
		k := 0
		if r.kind == "variable" {
			k = 2
		}
		if r.qual != symbol {
			k++
		}
		return k
	}
	sort.SliceStable(rows, func(i, j int) bool { return key(rows[i]) < key(rows[j]) })
	d := rows[0]
	absPath := filepath.Join(idx.root, filepath.FromSlash(d.path))
	if idx.readonly {
		row, err := idx.fileRow(d.path)
		if err != nil {
			return nil, err
		}
		st, serr := os.Stat(absPath)
		if serr != nil || row == nil || st.ModTime().UnixNano() != cmInt(row[1]) || st.Size() != cmInt(row[2]) {
			out.add(d.path + " changed since indexed, use Read.")
			return nil, nil
		}
	}
	text, rerr := CmReadText(absPath)
	if rerr != nil {
		out.add(d.path + " is no longer readable.")
		return nil, nil
	}
	src := pyx.SplitLines(text)
	end := max(d.line, d.end)
	last := min(end, d.line+int64(maxLines)-1, int64(len(src)))
	out.add(d.path + ":" + cmSpan(d.line, end) + "  " + d.kind + " " + d.qual + "  (lines " + cmI(d.line) + "-" + cmI(last) +
		" of " + strconv.Itoa(len(src)) + "; Edit-ready numbering)")
	for n := d.line; n <= last; n++ {
		num := cmI(n)
		if len(num) < 6 {
			num = strings.Repeat(" ", 6-len(num)) + num
		}
		line := ""
		if n >= 1 {
			line = src[n-1]
		} else if len(src) > 0 {
			line = src[len(src)-1]
		}
		if !out.add(num + "\t" + line) {
			break
		}
	}
	if last < end {
		out.add("... body continues to line " + cmI(end) + ": Read " + d.path + " with offset=" + cmI(last+1) + " for the rest")
	}
	if len(rows) > 1 {
		var others []string
		for _, r := range rows[1:min(4, len(rows))] {
			others = append(others, r.path+":"+cmI(r.line))
		}
		tail := ""
		if len(rows) > 4 {
			tail = " ..."
		}
		out.add("also defined at: " + strings.Join(others, ", ") + tail)
	}
	return []string{d.path}, nil
}

func cmCallers(idx *cmIndex, symbol, within string, out *cmOut) ([]string, error) {
	all, err := idx.callers(symbol)
	if err != nil {
		return nil, err
	}
	type file struct {
		path  string
		sites []cmCallerRow
		sum   int64
	}
	var files []*file
	byPath := map[string]*file{}
	var total int64
	for _, r := range all {
		if within != "" && !strings.Contains(r.path, within) {
			continue
		}
		f := byPath[r.path]
		if f == nil {
			f = &file{path: r.path}
			byPath[r.path] = f
			files = append(files, f)
		}
		f.sites = append(f.sites, r)
		f.sum += r.n
		total += r.n
	}
	if len(files) == 0 {
		out.add("no call sites of '" + symbol + "' found (name-based; dynamic calls are invisible).")
		return nil, nil
	}
	out.add(cmI(total) + " call(s) of '" + cmLastPart(symbol) + "' in " + strconv.Itoa(len(files)) + " file(s)" +
		" (matched by name; same-named symbols are included):")
	sort.SliceStable(files, func(i, j int) bool { return files[i].sum > files[j].sum })
	for _, f := range files {
		var parts []string
		for _, s := range f.sites[:min(8, len(f.sites))] {
			p := s.caller + "@" + cmI(s.line)
			if s.n > 1 {
				p += " x" + cmI(s.n)
			}
			parts = append(parts, p)
		}
		extra := ""
		if len(f.sites) > 8 {
			extra = " +" + strconv.Itoa(len(f.sites)-8)
		}
		out.add(f.path + ": " + strings.Join(parts, ", ") + extra)
	}
	var covered []string
	for _, f := range files[:min(2, len(files))] {
		covered = append(covered, f.path)
	}
	return covered, nil
}

// cmResolveFile is _resolve_file; "" is None.
func cmResolveFile(idx *cmIndex, arg string) (string, error) {
	if rel, ok := idx.relOf(arg); ok && rel != "" {
		row, err := idx.fileRow(rel)
		if err != nil {
			return "", err
		}
		if row != nil {
			return rel, nil
		}
	}
	tail := strings.TrimLeft(strings.ReplaceAll(arg, `\`, "/"), "./")
	row, err := idx.db.QueryRow("SELECT path FROM files WHERE path=? OR path LIKE ? ORDER BY length(path) LIMIT 1", tail, "%/"+tail)
	if err != nil || row == nil {
		return "", err
	}
	return cmStr(row[0]), nil
}

func cmOutlineCmd(idx *cmIndex, arg string, out *cmOut) ([]string, error) {
	rel, err := cmResolveFile(idx, arg)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		out.add(arg + " is not in the index (Python/JS/TS only).")
		return nil, nil
	}
	row, err := idx.fileRow(rel)
	if err != nil {
		return nil, err
	}
	defs, err := idx.outline(rel)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, errors.New("file row vanished")
	}
	note := ""
	if cmInt(row[6]) == 0 {
		note = " (parse failed; outline incomplete)"
	}
	out.add(rel + ": " + cmI(cmInt(row[5])) + " lines, ~" + PrrThousands(cmInt(row[4])) + " tokens to Read in full, " +
		strconv.Itoa(len(defs)) + " definitions" + note)
	for _, d := range defs {
		if d.kind == "variable" {
			continue
		}
		out.add(strings.Repeat("  ", strings.Count(d.qual, ".")) + cmSpan(d.line, d.end) + "  " + d.sig)
	}
	return []string{rel}, nil
}

func cmDeps(idx *cmIndex, arg string, out *cmOut) ([]string, error) {
	rel, err := cmResolveFile(idx, arg)
	if err != nil {
		return nil, err
	}
	if rel == "" {
		out.add(arg + " is not in the index (Python/JS/TS only).")
		return nil, nil
	}
	imports, err := idx.importsOf(rel)
	if err != nil {
		return nil, err
	}
	var internal, external []string
	for _, im := range imports {
		if im.hasTarget {
			internal = append(internal, im.target)
		} else {
			external = append(external, im.module)
		}
	}
	list := func(s []string) string {
		if j := strings.Join(s, ", "); j != "" {
			return j
		}
		return "none"
	}
	out.add(rel + " imports " + strconv.Itoa(len(internal)) + " project file(s): " + list(internal))
	if len(external) > 0 {
		tail := ""
		if len(external) > 30 {
			tail = " ..."
		}
		out.add("external/unresolved: " + strings.Join(external[:min(30, len(external))], ", ") + tail)
	}
	importers, err := idx.importersOf(rel)
	if err != nil {
		return nil, err
	}
	out.add("imported by " + strconv.Itoa(len(importers)) + " file(s): " + list(importers))
	return []string{rel}, nil
}

type cmArgs struct {
	command, arg, root, within string
	maxLines                   int64
	budget                     time.Duration
	quiet, background, help    bool
}

const cmUsage = "usage: codemap.py [-h] [--root ROOT] [--in WITHIN] [--max-lines MAX_LINES]\n" +
	"                  [--budget BUDGET] [--quiet]\n" +
	"                  {find,show,callers,outline,deps,refresh,stats} [arg]\n"

// cmParseArgs reads argv the way codemap.py's argparse does.
func cmParseArgs(argv []string) (*cmArgs, error) {
	a := &cmArgs{maxLines: cmMaxShowLines}
	long := []string{"--help", "--root", "--in", "--max-lines", "--budget", "--quiet", "--background"}
	var positional []string
	noOptions := false
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if !noOptions && s == "--" {
			noOptions = true
			continue
		}
		if !noOptions && s == "-h" {
			a.help = true
			return a, nil
		}
		if noOptions || !strings.HasPrefix(s, "--") {
			if !noOptions && len(s) > 1 && s[0] == '-' {
				return nil, errors.New("unrecognized arguments: " + s)
			}
			positional = append(positional, s)
			continue
		}
		name, value, hasValue := strings.Cut(s, "=")
		var matches []string
		for _, l := range long {
			if l == name {
				matches = []string{l}
				break
			}
			if strings.HasPrefix(l, name) {
				matches = append(matches, l)
			}
		}
		if len(matches) == 0 {
			return nil, errors.New("unrecognized arguments: " + s)
		}
		if len(matches) > 1 {
			return nil, errors.New("ambiguous option: " + name + " could match " + strings.Join(matches, ", "))
		}
		opt := matches[0]
		switch opt {
		case "--help":
			a.help = true
			return a, nil
		case "--quiet":
			a.quiet = true
		case "--background":
			a.background = true
		default:
			if !hasValue {
				if i+1 >= len(argv) || strings.HasPrefix(argv[i+1], "--") {
					return nil, errors.New("argument " + opt + ": expected one argument")
				}
				i++
				value = argv[i]
			}
			switch opt {
			case "--root":
				a.root = value
			case "--in":
				a.within = value
			case "--max-lines":
				n, ok := platform.PyParseIntStr(pyx.StripSpace(value))
				if !ok {
					return nil, errors.New("argument --max-lines: invalid int value: '" + value + "'")
				}
				a.maxLines = n
			case "--budget":
				f, err := strconv.ParseFloat(pyx.StripSpace(value), 64)
				if err != nil {
					return nil, errors.New("argument --budget: invalid float value: '" + value + "'")
				}
				if f > 0 && f < 1e6 {
					a.budget = time.Duration(f * float64(time.Second))
				} else if f <= 0 {
					a.budget = time.Nanosecond // an already spent budget, not the default
				}
			}
		}
		continue
	}
	choices := []string{"find", "show", "callers", "outline", "deps", "refresh", "stats"}
	if len(positional) == 0 {
		return nil, errors.New("the following arguments are required: command")
	}
	a.command = positional[0]
	known := false
	for _, c := range choices {
		known = known || c == a.command
	}
	if !known {
		return nil, errors.New("argument command: invalid choice: '" + a.command + "' (choose from '" + strings.Join(choices, "', '") + "')")
	}
	if len(positional) > 1 {
		a.arg = positional[1]
	}
	if len(positional) > 2 {
		return nil, errors.New("unrecognized arguments: " + strings.Join(positional[2:], " "))
	}
	return a, nil
}

// cmRun is codemap.run(argv): (exit code, text).
func cmRun(a *cmArgs) (int, string, error) {
	if !cmEnabled() {
		return 0, "codemap is turned off (TOKEN_OPTIMIZER_CODEMAP=0). Use Grep/Read.", nil
	}
	switch a.command {
	case "find", "show", "callers", "outline", "deps":
		if pyx.StripSpace(a.arg) == "" {
			what := "symbol"
			if a.command == "outline" || a.command == "deps" {
				what = "file"
			}
			return 2, "usage: codemap.py " + a.command + " <" + what + ">", nil
		}
	}
	start := a.root
	if start == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return 0, "", err
		}
		start = cwd
	}
	idx, err := cmOpenSynced(start, a.budget)
	if err != nil {
		return 0, "", err
	}
	defer idx.close()
	switch a.command {
	case "refresh":
		if a.background {
			_ = os.Remove(cmWithSuffix(idx.dbPath, ".building"))
		}
		c, err := idx.counts()
		if err != nil {
			return 0, "", err
		}
		if a.quiet {
			return 0, "", nil
		}
		return 0, "codemap index: " + cmI(c["files"]) + " files, complete=" + cmPyBool(idx.complete), nil
	case "stats":
		c, err := idx.counts()
		if err != nil {
			return 0, "", err
		}
		failures := cmFailureCount()
		st, err := os.Stat(idx.dbPath)
		if err != nil {
			return 0, "", err
		}
		return 0, "root " + idx.root + "\nfiles " + cmI(c["files"]) + " defs " + cmI(c["defs"]) + " imports " + cmI(c["imports"]) +
			" call-edges " + cmI(c["refs"]) + " complete=" + cmPyBool(idx.complete) + " failures=" + cmI(failures) +
			" db=" + cmI(st.Size()/1024) + "KB", nil
	}
	out := &cmOut{}
	maxLines := a.maxLines
	if maxLines == 0 {
		maxLines = cmMaxShowLines
	}
	n := int(max(5, min(maxLines, 400)))
	symbol := pyx.StripSpace(a.arg)
	var covered []string
	switch a.command {
	case "find":
		covered, err = cmFind(idx, symbol, a.within, out)
	case "show":
		covered, err = cmShow(idx, symbol, a.within, n, out)
	case "callers":
		covered, err = cmCallers(idx, symbol, a.within, out)
	case "outline":
		covered, err = cmOutlineCmd(idx, symbol, out)
	default:
		covered, err = cmDeps(idx, symbol, out)
	}
	if err != nil {
		return 0, "", err
	}
	if idx.readonly && idx.stale {
		out.lines = append(out.lines, "(read-only index may be stale; source files changed or the sweep was incomplete)")
	}
	if idx.capped {
		out.lines = append(out.lines, "(index covers the first "+PrrThousands(cmMaxFiles)+" files)")
	}
	if !idx.complete {
		c, err := idx.counts()
		if err != nil {
			return 0, "", err
		}
		out.lines = append(out.lines, "(index still building: "+cmI(c["files"])+" files so far; rerun or Grep for anything missing)")
	}
	text := out.text(" (narrow with --in <path> or Class.method)")
	if !idx.stale {
		cmLog(idx, a.command, text, covered)
	}
	return 0, text, nil
}

func cmPyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

// cmLog is codemap._log: best-effort.
func cmLog(idx *cmIndex, command, text string, covered []string) {
	defer func() { _ = recover() }()
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return
	}
	var cov []cmCovered
	for _, rel := range covered {
		cov = append(cov, cmCovered{filepath.Join(idx.root, filepath.FromSlash(rel)), idx.fileTokens(rel)})
	}
	cmLogLookup(snap, command, pyx.PtEstimateTokens(text), cov, cmRootHash(idx.root))
	cmResolvePending(snap)
}

// cmWarmIndex starts the detached index build of codemap_hint.warm_index, unless
// one is running (a fresh .building lock).
func cmWarmIndex(root, db string, now time.Time) {
	lock := cmWithSuffix(db, ".building")
	if st, err := os.Stat(lock); err == nil && now.Sub(st.ModTime()).Seconds() < ChLockFreshS {
		return
	}
	if store.MkdirLeafMode(filepath.Dir(lock), 0o777) != nil || os.WriteFile(lock, []byte(strconv.Itoa(os.Getpid())), 0o666) != nil {
		return
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	// Under `go test` the executable is the test binary: starting it would run the
	// whole suite again in the background, which would start another copy.
	if name := strings.ToLower(filepath.Base(self)); strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		return
	}
	cmSpawnDetached([]string{self, "codemap", "refresh", "--root", root, "--budget", "120", "--quiet", "--background"})
}

// CmMain is codemap.main(argv).
func CmMain(argv []string, stdout, stderr io.Writer) (code int) {
	a, err := cmParseArgs(argv)
	if err != nil {
		_, _ = io.WriteString(stderr, cmUsage+"codemap.py: error: "+err.Error()+"\n")
		return 2
	}
	if a.help {
		_, _ = io.WriteString(stdout, cmUsage)
		return 0
	}
	fail := func(message, errCode string) int {
		stage := "lookup"
		if strings.Contains(message, "open/sync") {
			stage = "open/sync"
		}
		cmLogFailure(stage, errCode)
		_, _ = io.WriteString(stdout, "codemap: "+codesum.PrrRuneHead(message, 160)+". Use Grep/Read instead.\n")
		return 0
	}
	defer func() {
		if r := recover(); r != nil {
			code = fail("query failed at lookup (RuntimeError; code unknown)", "unknown")
		}
	}()
	status, text, err := cmRun(a)
	if err != nil {
		errCode := cmSQLiteName(err)
		message := err.Error()
		if !strings.HasPrefix(message, "query failed at ") {
			kind := CmDBClass(err)
			if kind == "" {
				kind = "OSError"
				var ce *cmError
				if errors.As(err, &ce) {
					kind = "CodemapError"
				}
			}
			message = "query failed at lookup (" + kind + "; code " + errCode + ")"
		}
		return fail(message, errCode)
	}
	if text != "" {
		_, _ = io.WriteString(stdout, text+"\n")
	}
	return status
}
