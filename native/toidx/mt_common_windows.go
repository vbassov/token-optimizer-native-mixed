//go:build windows

package main

// mt_common_windows.go: helpers shared by the ports of the measure.py commands
// that skill markdown runs by hand (mt_jsonl_windows.go, mt_attention_windows.go,
// mt_memory_windows.go, mt_gitctx_windows.go, mt_readcache_windows.go,
// mt_selfcheck_windows.go): Python str formatting, PureWindowsPath spelling,
// text-mode reads and writes, shutil.copy2 and the temp-file + os.replace write.
//
// What this port cannot reproduce exactly calls ptQFail before the command's
// first write; the entry points turn that into exit 75 with nothing printed.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// mtLinesep is os.linesep: Python's text-mode writes turn every "\n" into it.
const mtLinesep = "\r\n"

// mtCharsPerToken is measure.CHARS_PER_TOKEN.
const mtCharsPerToken = 4.0

// mtTokens is int(n / CHARS_PER_TOKEN).
func mtTokens(n int64) int64 { return pyTruncInt(float64(n) / mtCharsPerToken) }

// ---- regular expressions ------------------------------------------------------------

var mtReCache sync.Map // flags + "\x00" + pattern -> *regexp2.Regexp

// mtRe is re.compile(pattern, flags), compiled on first use: a pattern the
// translation layer refuses hands off instead of failing at start-up.
func mtRe(pattern string, flags int) *regexp2.Regexp {
	key := strconv.Itoa(flags) + "\x00" + pattern
	if v, ok := mtReCache.Load(key); ok {
		return v.(*regexp2.Regexp)
	}
	re, err := pyCompile(pattern, flags)
	if err != nil {
		ptQFail("regex translation: " + pattern)
	}
	mtReCache.Store(key, re)
	return re
}

// mtSearch is bool(re.search(s)).
func mtSearch(re *regexp2.Regexp, s string) bool {
	if pyUnicodeRisky(s) {
		ptQFail("regex subject with characters newer than the Unicode tables")
	}
	m, err := pyreFindAt(re, []rune(s), 0)
	if err != nil {
		ptQFail("regex search failed")
	}
	return m != nil
}

// mtMatch is bool(re.match(s)).
func mtMatch(re *regexp2.Regexp, s string) bool {
	if pyUnicodeRisky(s) {
		ptQFail("regex subject with characters newer than the Unicode tables")
	}
	m, err := pyreMatchAt(re, []rune(s), 0)
	if err != nil {
		ptQFail("regex match failed")
	}
	return m != nil
}

// mtFindAll is re.finditer(s).
func mtFindAll(re *regexp2.Regexp, s string) []*regexp2.Match {
	if pyUnicodeRisky(s) {
		ptQFail("regex subject with characters newer than the Unicode tables")
	}
	ms, err := pyreFindAllRunes(re, []rune(s))
	if err != nil {
		ptQFail("regex finditer failed")
	}
	return ms
}

// ---- str ------------------------------------------------------------------------------

// mtLower is str.lower(): exact for ASCII and for the characters whose full
// lowercase mapping is the simple one (U+0130 and the final-sigma rule are not).
func mtLower(s string) string {
	if ptQASCII(s) {
		return strings.ToLower(s)
	}
	if pyUnicodeRisky(s) || strings.ContainsRune(s, 0x130) || strings.ContainsRune(s, 0x3A3) {
		ptQFail("str.lower() this port does not reproduce")
	}
	return strings.ToLower(s)
}

// mtPadL is format(s, ">w"): right-aligned in w code points.
func mtPadL(s string, w int) string {
	if n := w - pyStrLen(s); n > 0 {
		return strings.Repeat(" ", n) + s
	}
	return s
}

func mtItoa(n int64) string { return strconv.FormatInt(n, 10) }

// mtComma is format(n, ",").
func mtComma(n int64) string { return ptThousands(int(n)) }

// mtF1 is format(f, ".1f").
func mtF1(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }

// mtPlural is "s" if n != 1 else "".
func mtPlural(n int64) string {
	if n != 1 {
		return "s"
	}
	return ""
}

// mtInc is d[k] = d.get(k, 0) + by on an insertion-ordered dict of ints.
func mtInc(o pyObj, k string, by int64) pyObj {
	for i := range o {
		if o[i].k == k {
			o[i].v = o[i].v.(int64) + by
			return o
		}
	}
	return append(o, pyKV{k, by})
}

// mtPyInt is int(v) for the value of `int(x or 0)` (a falsy value is 0).
func mtPyInt(v any) int64 {
	if !ptQTruthy(v) {
		return 0
	}
	switch x := v.(type) {
	case bool:
		return 1
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return pyTruncInt(x)
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("int outside int64")
			}
			return n
		}
		return pyTruncInt(pyFloatOf(x))
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure || !valid {
			ptQFail("int() of a str this port does not judge or that raises")
		}
		return n
	}
	ptQFail("int() of an unexpected type")
	return 0
}

// mtStrList is a []string as a JSON list.
func mtStrList(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// mtFirstPositional is the first argument that does not start with "--".
func mtFirstPositional(args []string) (string, bool) {
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			return a, true
		}
	}
	return "", false
}

// ---- PureWindowsPath --------------------------------------------------------------------

// mtPure splits p the way PureWindowsPath does for the spellings this port
// follows (no UNC or device paths, no ':' past a drive letter).
func mtPure(p string) (drive, root string, parts []string) {
	s := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(s, `\\`) {
		ptQFail("UNC or device path")
	}
	if len(s) >= 2 && s[1] == ':' {
		c := s[0]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			ptQFail("drive that is not a letter")
		}
		drive, s = s[:2], s[2:]
	}
	if strings.Contains(s, ":") {
		ptQFail("':' inside a path")
	}
	if strings.HasPrefix(s, `\`) {
		root, s = `\`, strings.TrimLeft(s, `\`)
	}
	for _, part := range strings.Split(s, `\`) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return
}

func mtJoinPure(drive, root string, parts []string) string {
	s := drive + root + strings.Join(parts, `\`)
	if s == "" {
		return "."
	}
	return s
}

// mtPathStr is str(Path(p)).
func mtPathStr(p string) string {
	d, r, parts := mtPure(p)
	return mtJoinPure(d, r, parts)
}

// mtPathName is Path(p).name.
func mtPathName(p string) string {
	_, _, parts := mtPure(p)
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

// mtPathParent is str(Path(p).parent).
func mtPathParent(p string) string {
	d, r, parts := mtPure(p)
	if len(parts) == 0 {
		return mtJoinPure(d, r, nil)
	}
	return mtJoinPure(d, r, parts[:len(parts)-1])
}

// mtJoin is str(Path(a) / b) for a relative b.
func mtJoin(a, b string) string {
	if d, r, _ := mtPure(b); d != "" || r != "" {
		ptQFail("joining an absolute path")
	}
	return mtPathStr(a + `\` + b)
}

// mtSuffix is PurePath.suffix of a name. A name ending in "." is refused: its
// suffix changed between CPython versions.
func mtSuffix(name string) string {
	if strings.HasSuffix(name, ".") {
		ptQFail("name ending in a dot")
	}
	i := strings.LastIndex(name, ".")
	if i > 0 && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// mtStem is PurePath.stem of a name.
func mtStem(name string) string {
	return strings.TrimSuffix(name, mtSuffix(name))
}

// mtHome is str(Path.home()).
func mtHome() string {
	h := pyHome()
	if h == "" {
		ptQFail("Path.home() without USERPROFILE")
	}
	return mtPathStr(h)
}

// mtExpandUser is str(Path(p).expanduser()).
func mtExpandUser(p string) string {
	d, r, parts := mtPure(p)
	if d != "" || r != "" || len(parts) == 0 || !strings.HasPrefix(parts[0], "~") {
		return mtJoinPure(d, r, parts)
	}
	if parts[0] != "~" {
		ptQFail("~user expansion")
	}
	return mtPathStr(mtHome() + `\` + strings.Join(parts[1:], `\`))
}

// mtExists is Path(p).exists().
func mtExists(p string) bool { return ssStructExists(mtPathStr(p)) }

// ---- text files -------------------------------------------------------------------------

// mtLine is one line of a text-mode read: its text without the newline, and
// whether a newline ended it.
type mtLine struct {
	text string
	nl   bool
}

// mtSplitLines splits decoded text the way iterating a text-mode file does
// (universal newlines: "\r\n", "\r" and "\n" each end a line).
func mtSplitLines(s string) []mtLine {
	var out []mtLine
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\n':
			out = append(out, mtLine{s[start:i], true})
			start = i + 1
		case '\r':
			out = append(out, mtLine{s[start:i], true})
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, mtLine{s[start:], false})
	}
	return out
}

// mtDecodeStrict is the bytes as errors="replace" decodes them, for bytes
// that need no replacement: anything else hands off.
func mtDecodeStrict(raw []byte) string {
	if !utf8.Valid(raw) {
		ptQFail("text that is not UTF-8 (errors=\"replace\" not reproduced)")
	}
	return string(raw)
}

// mtDecodeIgnore is raw.decode("utf-8", errors="ignore"): every byte outside a
// valid sequence is dropped, however CPython groups them.
func mtDecodeIgnore(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	var b strings.Builder
	for len(raw) > 0 {
		r, n := utf8.DecodeRune(raw)
		if !(r == utf8.RuneError && n == 1) {
			b.Write(raw[:n])
		}
		raw = raw[n:]
	}
	return b.String()
}

// mtReadText is Path(p).read_text(encoding="utf-8", errors="replace").
func mtReadText(p string) (string, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return ssDmnUniversalNewlines(mtDecodeStrict(raw)), nil
}

// mtUnlink is Path.unlink(): a directory is an error, never removed.
func mtUnlink(p string) error {
	st, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return &fs.PathError{Op: "unlink", Path: p, Err: syscall.ERROR_ACCESS_DENIED}
	}
	return os.Remove(p)
}

// mtCopy2 is shutil.copy2(src, dst): the bytes, then the times and the
// read-only bit.
func mtCopy2(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		return &fs.PathError{Op: "copy", Path: src, Err: syscall.ERROR_ACCESS_DENIED}
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	atime := st.ModTime()
	if d, ok := st.Sys().(*syscall.Win32FileAttributeData); ok {
		atime = time.Unix(0, d.LastAccessTime.Nanoseconds())
	}
	if err := os.Chtimes(dst, atime, st.ModTime()); err != nil {
		return err
	}
	return os.Chmod(dst, st.Mode().Perm())
}

// mtBackup is the shutil.copy2 backup every rewriting command takes first. A
// failure removes what it wrote and hands off: nothing has been written then,
// and Python reports its own error text.
func mtBackup(src, dst string) {
	if err := mtCopy2(src, dst); err != nil {
		_ = os.Remove(dst)
		ptQFail("backup copy failed")
	}
}

// mtTempWrite is tempfile.mkstemp(suffix, dir) + os.fdopen(fd, "w",
// encoding="utf-8") + fill + os.replace(tmp, target). A failure removes the
// temp file and returns the error (the original is untouched then).
type mtTemp struct {
	f    *os.File
	w    *bufio.Writer
	path string
}

func mtTempCreate(dir, suffix string) (*mtTemp, error) {
	f, err := os.CreateTemp(dir, "tmp*"+suffix)
	if err != nil {
		return nil, err
	}
	return &mtTemp{f: f, w: bufio.NewWriterSize(f, 1<<20), path: f.Name()}, nil
}

// text writes s in text mode ("\n" becomes os.linesep).
func (t *mtTemp) text(s string) error {
	_, err := t.w.WriteString(strings.ReplaceAll(s, "\n", mtLinesep))
	return err
}

// raw writes s as it is.
func (t *mtTemp) raw(s string) error {
	_, err := t.w.WriteString(s)
	return err
}

// replace flushes, closes and moves the temp file over target; on failure
// the temp file is removed.
func (t *mtTemp) replace(target string) error {
	err := t.w.Flush()
	if cerr := t.f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(t.path, target)
	}
	if err != nil {
		_ = os.Remove(t.path)
	}
	return err
}

// discard closes and removes the temp file.
func (t *mtTemp) discard() {
	_ = t.f.Close()
	_ = os.Remove(t.path)
}

// mtErrText is the text of an error for the "[Error] ... failed: {e}" lines
// (Python's OSError text is not reproduced after the first write).
func mtErrText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error() + ": '" + pe.Path + "'"
	}
	return err.Error()
}

// ---- hints ------------------------------------------------------------------------------

// mtMeasureHint is dashboard._hint(text) on Windows: "python3 measure.py"
// becomes _measure_cli(), `python "<resolved measure.py>"`.
func mtMeasureHint(text string) string {
	if strings.Contains(text, "TOKEN_OPTIMIZER_RUNTIME=") {
		ptQFail("runtime-prefixed hint")
	}
	if ptPluginRoot == "" {
		ptQFail("measure.py path unknown")
	}
	p, ok := ptResolveExisting(filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts", "measure.py"))
	if !ok {
		ptQFail("measure.py path unresolved")
	}
	return strings.ReplaceAll(text, "python3 measure.py", "python "+ptShellPath(p))
}
