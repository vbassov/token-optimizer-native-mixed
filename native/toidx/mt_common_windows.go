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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
	"golang.org/x/text/unicode/rangetable"
)

// mtLinesep is os.linesep: Python's text-mode writes turn every "\n" into it.
const mtLinesep = "\r\n"

// mtCharsPerToken is measure.CHARS_PER_TOKEN.
const mtCharsPerToken = 4.0

// mtTokens is int(n / CHARS_PER_TOKEN).
func mtTokens(n int64) int64 { return pyTruncInt(float64(n) / mtCharsPerToken) }

// ---- regular expressions ------------------------------------------------------------

var mtReCache sync.Map // flags + "\x00" + pattern -> *regexp2.Regexp

// mtReClassy maps each regexp mtRe compiled to whether its result can depend
// on how a character is classified (\w, \d, \b and their negations, or a
// non-ASCII pattern).
var mtReClassy sync.Map // *regexp2.Regexp -> bool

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
	mtReClassy.Store(re, mtPatternClassy(pattern))
	mtReCache.Store(key, re)
	return re
}

// mtPatternClassy reports whether a match of pattern can depend on the
// letter / digit classification of the subject's characters: a \w \W \b \B
// \d \D escape, or any non-ASCII character in the pattern (a literal or a
// range whose case folding could reach a new character). ASCII literals,
// ".", "\s" and ASCII sets match the same characters under every Unicode
// version: no character added after Unicode 13.0 is white space or folds to
// ASCII.
func mtPatternClassy(p string) bool {
	if !ptQASCII(p) {
		return true
	}
	for i := 0; i+1 < len(p); i++ {
		if p[i] != '\\' {
			continue
		}
		switch p[i+1] {
		case 'w', 'W', 'b', 'B', 'd', 'D':
			return true
		}
		i++
	}
	return false
}

// mtUni13 is the set of code points assigned in Unicode 13.0, the oldest
// table a supported CPython (3.9+) ships: every CPython knows these the way
// Go's tables do.
var mtUni13 = rangetable.Assigned("13.0.0")

// mtNewerThanPython reports whether r is a non-ASCII character a supported
// CPython may not know yet (assigned after Unicode 13.0, or unassigned).
func mtNewerThanPython(r rune) bool {
	return r >= 0x80 && (mtUni13 == nil || !unicode.Is(mtUni13, r))
}

// mtRegexSubjectRisky reports whether matching re against s may differ from
// CPython's: invalid UTF-8, or, for a pattern whose result depends on
// character classification, a letter or number newer than Unicode 13.0
// (Go's tables call it \w, an older CPython calls it unassigned).
func mtRegexSubjectRisky(re *regexp2.Regexp, s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	if v, ok := mtReClassy.Load(re); ok && !v.(bool) {
		return false
	}
	for _, r := range s {
		if r >= 0x80 && (unicode.IsLetter(r) || unicode.IsNumber(r)) && mtNewerThanPython(r) {
			return true
		}
	}
	return false
}

// mtSearch is bool(re.search(s)).
func mtSearch(re *regexp2.Regexp, s string) bool {
	if mtRegexSubjectRisky(re, s) {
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
	if mtRegexSubjectRisky(re, s) {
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
	if mtRegexSubjectRisky(re, s) {
		ptQFail("regex subject with characters newer than the Unicode tables")
	}
	ms, err := pyreFindAllRunes(re, []rune(s))
	if err != nil {
		ptQFail("regex finditer failed")
	}
	return ms
}

// ---- str ------------------------------------------------------------------------------

// mtLower is str.lower(): the full lowercase mapping, which is the simple one
// except U+0130 (i + U+0307) and U+03A3 under CPython's final-sigma rule. A
// character with a lowercase mapping that is newer than Unicode 13.0 hands
// off (an older CPython leaves it as it is), as does a newer character next
// to a capital sigma (its cased / case-ignorable property is unknown there).
func mtLower(s string) string {
	if ptQASCII(s) {
		return strings.ToLower(s)
	}
	if !utf8.ValidString(s) {
		ptQFail("str.lower() of text that is not UTF-8")
	}
	rs := []rune(s)
	for _, r := range rs {
		if unicode.ToLower(r) != r && mtNewerThanPython(r) {
			ptQFail("str.lower() of a character newer than Unicode 13.0")
		}
	}
	var b strings.Builder
	b.Grow(len(s))
	for i, r := range rs {
		switch r {
		case 0x130:
			b.WriteString("i̇")
		case 0x3A3:
			if mtFinalSigma(rs, i) {
				b.WriteRune(0x3C2)
			} else {
				b.WriteRune(0x3C3)
			}
		default:
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// mtFinalSigma is CPython's handle_capital_sigma: the sigma at i is final when
// a cased character precedes it and none follows, case-ignorable characters
// skipped on both sides.
func mtFinalSigma(rs []rune, i int) bool {
	casedAt := func(j, step int) bool {
		for ; j >= 0 && j < len(rs); j += step {
			if mtNewerThanPython(rs[j]) {
				ptQFail("final-sigma context with a character newer than Unicode 13.0")
			}
			if !mtCaseIgnorable(rs[j]) {
				return unicode.In(rs[j], unicode.Lu, unicode.Ll, unicode.Lt,
					unicode.Other_Uppercase, unicode.Other_Lowercase)
			}
		}
		return false
	}
	return casedAt(i-1, -1) && !casedAt(i+1, 1)
}

// mtCaseIgnorable is Unicode's Case_Ignorable property: Mn, Me, Cf, Lm, Sk
// and the Word_Break MidLetter, MidNumLet and Single_Quote characters.
func mtCaseIgnorable(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) ||
		strings.ContainsRune("'.:··՟״‘’․‧︓﹒﹕＇．：", r)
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

// mtPyInt is int(v) for the value of `int(x or 0)` (a falsy value is 0). A
// str int() rejects raises ValueError in Python (mcFail).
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
		if !sure {
			ptQFail("int() of a str this port does not judge")
		}
		if !valid {
			mcFail("invalid literal for int() with base 10: " + upsRepr(x)) // ValueError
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

// mtUNCDrive splits the drive of a UNC path off s (separators already "\",
// s starts with `\\`) as ntpath.splitroot and PureWindowsPath do:
// `\\server\share`, whose root is always "\". ok=false for a device path
// (`\\?\`, `\\.\`), a missing server or share, or a ':' in either.
func mtUNCDrive(s string) (drive, rest string, ok bool) {
	body := s[2:]
	i := strings.IndexByte(body, '\\')
	if i <= 0 {
		return "", "", false
	}
	server := body[:i]
	if strings.Contains("?.", server) { // PureWindowsPath: drv_parts[2] not in '?.'
		return "", "", false
	}
	share := body[i+1:]
	if j := strings.IndexByte(share, '\\'); j >= 0 {
		share = share[:j]
	}
	if share == "" || strings.Contains(server+share, ":") {
		return "", "", false
	}
	drive = s[:2+i+1+len(share)]
	return drive, s[len(drive):], true
}

// mtPure splits p the way PureWindowsPath does for the spellings this port
// follows (UNC `\\server\share` drives, no device paths, no ':' past a
// drive).
func mtPure(p string) (drive, root string, parts []string) {
	s := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(s, `\\`) {
		d, rest, ok := mtUNCDrive(s)
		if !ok {
			ptQFail("device path or incomplete UNC path")
		}
		drive, root, s = d, `\`, rest
	} else if len(s) >= 2 && s[1] == ':' {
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

// mtResolvePath is str(Path(p).resolve()) (ntpath.realpath, strict=False) for
// a path that is absolute, relative to cwd or rooted on cwd's drive: the
// final path of the longest existing prefix, with the parts that do not exist
// appended as spelled (_getfinalpathname_nonstrict). ok=false for what this
// port does not follow (UNC paths or results, a path relative to another
// drive's current directory, a prefix that exists but does not resolve). A
// path relative to the current drive (`C:x` with cwd on C:) joins cwd as
// ntpath.join does, keeping the argument's spelling of the drive.
func mtResolvePath(p, cwd string) (string, bool) {
	d, r, parts := mtPure(p)
	if strings.HasPrefix(d, `\\`) {
		return "", false
	}
	switch {
	case d != "" && r != "":
	case cwd != "" && (d == "" || r == ""):
		cd, cr, cparts := mtPure(cwd)
		if cd == "" || cr == "" || strings.HasPrefix(cd, `\\`) {
			return "", false
		}
		switch {
		case d != "": // drive-relative
			if !strings.EqualFold(d, cd) {
				return "", false
			}
			parts = append(append([]string(nil), cparts...), parts...)
		case r != "":
			d = cd // rooted on the current drive
		default:
			d, parts = cd, append(append([]string(nil), cparts...), parts...)
		}
		r = `\`
	default:
		return "", false
	}
	// normpath: "." and ".." are folded lexically, as Windows also does.
	var clean []string
	for _, part := range parts {
		if part == ".." {
			if len(clean) > 0 {
				clean = clean[:len(clean)-1]
			}
			continue
		}
		clean = append(clean, part)
	}
	for k := len(clean); k >= 0; k-- {
		prefix := mtJoinPure(d, r, clean[:k])
		if real, ok := ptResolveExisting(prefix); ok {
			if k == len(clean) {
				return real, true
			}
			if !strings.HasSuffix(real, `\`) {
				real += `\`
			}
			return real + strings.Join(clean[k:], `\`), true
		}
		if _, err := os.Lstat(prefix); err == nil {
			return "", false
		}
	}
	return mtJoinPure(d, r, clean), true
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

// mtDecodeReplace is raw.decode("utf-8", errors="replace"): one U+FFFD per
// maximal ill-formed subpart, as CPython replaces them.
func mtDecodeReplace(raw []byte) string { return cmDecodeUTF8Replace(raw) }

// mtEachLine iterates p as a file opened with encoding="utf-8",
// errors="replace" in text mode: universal newlines ("\r\n", "\r" and "\n"
// each end a line). Lines are decoded one by one: a line break byte is never
// part of an ill-formed sequence, so this is the decoding of the whole file,
// without holding it in memory. fn gets the 0-based index, the text without
// its newline and whether a newline ended it. err is what opening or reading
// raised.
func mtEachLine(p string, fn func(idx int, text string, nl bool)) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.IsDir() {
		return &fs.PathError{Op: "open", Path: p, Err: syscall.ERROR_ACCESS_DENIED}
	}
	r := bufio.NewReaderSize(f, 1<<20)
	idx := 0
	for {
		chunk, rerr := r.ReadBytes('\n')
		start := 0
		for i := 0; i < len(chunk); i++ {
			switch chunk[i] {
			case '\n':
				fn(idx, mtDecodeReplace(chunk[start:i]), true)
				idx++
				start = i + 1
			case '\r':
				fn(idx, mtDecodeReplace(chunk[start:i]), true)
				idx++
				if i+1 < len(chunk) && chunk[i+1] == '\n' {
					i++
				}
				start = i + 1
			}
		}
		if start < len(chunk) {
			fn(idx, mtDecodeReplace(chunk[start:]), false)
			idx++
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
}

// mtOSErrorText is str(e) of the OSError open() or a read raises, for the
// errors whose Python text this port knows (errno 2 and 13, which Windows'
// access-denied and sharing-violation errors map to); ok=false otherwise.
func mtOSErrorText(err error, path string) (string, bool) {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return "", false
	}
	switch errno {
	case syscall.ERROR_FILE_NOT_FOUND, syscall.ERROR_PATH_NOT_FOUND:
		return "[Errno 2] No such file or directory: " + upsRepr(path), true
	case syscall.ERROR_ACCESS_DENIED, syscall.Errno(32): // ERROR_SHARING_VIOLATION
		return "[Errno 13] Permission denied: " + upsRepr(path), true
	}
	return "", false
}

// ---- str() and repr() of JSON values ---------------------------------------------------

// mtPyStr is str(v) for a decoded JSON value: a str itself, repr() for a
// container, Python's spelling for the scalars. m (nil-safe) is the file's
// surrogate masker: a stand-in it made is a lone surrogate, which repr()
// writes as \udXXX.
func mtPyStr(v any, m *surMasker) string {
	switch v.(type) {
	case pyObj, []any:
		return mtRepr(v, m)
	}
	return upsFmtAny(v)
}

// mtRepr is repr(v) for a decoded JSON value.
func mtRepr(v any, m *surMasker) string {
	switch x := v.(type) {
	case string:
		return mtReprStr(x, m)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = mtRepr(e, m)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = mtReprStr(kv.k, m) + ": " + mtRepr(kv.v, m)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return dbDetectRepr(v)
}

// mtReprStr is repr(s): upsRepr, with each stand-in of a lone surrogate
// written as the escape Python writes for the surrogate.
func mtReprStr(s string, m *surMasker) string {
	if !m.leaked(s) {
		return upsRepr(s)
	}
	q := "'"
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = `"`
	}
	var b strings.Builder
	b.WriteString(q)
	for _, r := range s {
		switch {
		case r >= surMaskLo && r <= surMaskHi:
			b.WriteString(`\u` + hexN(int(0xD800+r-surMaskLo), 4))
		case string(r) == q:
			b.WriteString(`\` + q)
		case r == '\'' || r == '"':
			b.WriteRune(r)
		default:
			// One character as upsRepr spells it (no quote involved).
			one := upsRepr(string(r))
			b.WriteString(one[1 : len(one)-1])
		}
	}
	b.WriteString(q)
	return b.String()
}

// mtUnmaskDumped is json.dumps output (ensure_ascii) with each stand-in of a
// lone surrogate, which pyDumps escapes as a surrogate pair, written back as
// the single \udXXX escape Python writes for the surrogate.
func mtUnmaskDumped(s string, m *surMasker) string {
	if m == nil || !m.masked || !strings.Contains(s, `\udb8`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if s[i+1] == 'u' && escapedSurMaskAt(s, i) {
			hi, _ := surHex4(s, i+2)
			lo, _ := surHex4(s, i+8)
			u := 0xD800 + utf16.DecodeRune(hi, lo) - surMaskLo
			b.WriteString(`\u` + hexN(int(u), 4))
			i += 11
			continue
		}
		b.WriteByte(s[i])
		b.WriteByte(s[i+1])
		i++
	}
	return b.String()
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
	return ssDmnUniversalNewlines(mtDecodeReplace(raw)), nil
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
// becomes _measure_cli(), `python "<resolved measure.py>"`. Without a plugin
// root there is no measure.py to name: the toidx binary takes its place.
func mtMeasureHint(text string) string {
	if strings.Contains(text, "TOKEN_OPTIMIZER_RUNTIME=") {
		ptQFail("runtime-prefixed hint")
	}
	if ptPluginRoot == "" {
		return strings.ReplaceAll(text, "python3 measure.py", ptShellPath(rpToidxPath("")))
	}
	cli, ok := rpMeasureCLI(ptPluginRoot) // the toidx binary once measure.py is gone
	if !ok {
		ptQFail("measure.py path unresolved")
	}
	return strings.ReplaceAll(text, "python3 measure.py", cli)
}
