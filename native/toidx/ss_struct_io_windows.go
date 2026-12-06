//go:build windows

package main

// ss_struct_io_windows.go: the Python file, path and value semantics the
// structural-ledger tick and the pristine baseline capture rely on
// (ss_struct_*_windows.go): text-mode reads (utf-8 with errors="replace" or
// strict, universal newlines, read(n) in code points), pathlib spellings,
// WindowsPath sort order and equality, Path.resolve(), int() of a JSON value,
// and the hash/equality keys of the values Python puts in sets and dicts.
//
// A Python exception that a caller's `except Exception` swallows is modelled
// as a panic(ssStructRaise{}) recovered by ssStructCatch; whatever this port
// cannot reproduce exactly is ptQFail (the hook goes to Python).

import (
	"encoding/json"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ssStructRaise is a Python exception that escapes to a swallowing except.
type ssStructRaise struct{ what string }

func ssStructRaiseNow(what string) { panic(ssStructRaise{what}) }

// ssStructCatch runs fn; raised reports an ssStructRaise (other panics,
// ptQFail included, go on up).
func ssStructCatch(fn func()) (raised bool) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(ssStructRaise); !ok {
				panic(r)
			}
			raised = true
		}
	}()
	fn()
	return false
}

// ---- text files ------------------------------------------------------------------------

// ssStructDecode is bytes.decode("utf-8", errors="replace") (CPython replaces
// each maximal invalid subpart with one U+FFFD). firstBad is the offset at
// which the strict decoder would detect the first error (len(b) for a
// truncated sequence at the end; -1 when the bytes are valid).
func ssStructDecode(b []byte) (s string, firstBad int) {
	if utf8.Valid(b) {
		return string(b), -1
	}
	firstBad = -1
	var out strings.Builder
	out.Grow(len(b) + 8)
	n := len(b)
	for i := 0; i < n; {
		b0 := b[i]
		if b0 < 0x80 {
			out.WriteByte(b0)
			i++
			continue
		}
		need, lo, hi := 0, 0x80, 0xBF
		switch {
		case b0 >= 0xC2 && b0 <= 0xDF:
			need = 2
		case b0 == 0xE0:
			need, lo = 3, 0xA0
		case b0 == 0xED:
			need, hi = 3, 0x9F
		case b0 >= 0xE1 && b0 <= 0xEF:
			need = 3
		case b0 == 0xF0:
			need, lo = 4, 0x90
		case b0 >= 0xF1 && b0 <= 0xF3:
			need = 4
		case b0 == 0xF4:
			need, hi = 4, 0x8F
		}
		if need == 0 {
			if firstBad < 0 {
				firstBad = i
			}
			out.WriteRune(utf8.RuneError)
			i++
			continue
		}
		j := i + 1
		for k := 1; k < need; k++ {
			if j >= n {
				break
			}
			l, h := 0x80, 0xBF
			if k == 1 {
				l, h = lo, hi
			}
			if c := int(b[j]); c < l || c > h {
				break
			}
			j++
		}
		if j-i == need {
			r, _ := utf8.DecodeRune(b[i:j])
			out.WriteRune(r)
		} else {
			if firstBad < 0 {
				firstBad = j // where the bad continuation (or the end) is seen
			}
			out.WriteRune(utf8.RuneError)
		}
		i = j
	}
	return out.String(), firstBad
}

// ssStructNewlines is universal-newline translation of decoded text.
func ssStructNewlines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// ssStructReadText is open(p, encoding="utf-8", errors="replace").read():
// ok=false where open/read raise OSError.
func ssStructReadText(p string) (string, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	s, _ := ssStructDecode(data)
	return ssStructNewlines(s), true
}

// ssStructReadStrictHead is open(p, encoding="utf-8").read(n): ok=false
// where it raises OSError or UnicodeDecodeError. TextIOWrapper decodes 8192
// byte chunks: an invalid byte inside the first chunk raises even past the
// n-th character; one past it raises only when more chunks are needed.
func ssStructReadStrictHead(p string, n int) (string, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	s, bad := ssStructDecode(data)
	if bad < 0 {
		return pyHead(ssStructNewlines(s), n), true
	}
	if bad < 8192 || len(data) <= 8192 {
		return "", false
	}
	// The error lies beyond the first chunk: fine when the first chunk
	// already yields more than n characters (one spare for a held "\r").
	cut := 8192
	for cut > 8192-4 && cut > 0 && data[cut]&0xC0 == 0x80 {
		cut--
	}
	head, _ := ssStructDecode(data[:cut])
	head = ssStructNewlines(head)
	if utf8.RuneCountInString(head) > n {
		return pyHead(head, n), true
	}
	ptQFail("strict read past an invalid UTF-8 chunk")
	return "", false
}

// ssStructCountLines is sum(1 for _ in open(p, errors="replace")).
func ssStructCountLines(p string) int64 {
	s, ok := ssStructReadText(p)
	if !ok || s == "" {
		return 0
	}
	n := int64(strings.Count(s, "\n"))
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// ssStructTokensFromFile is runtime.estimate_tokens_from_file:
// int(len(text) / 4.0), 0 on OSError.
func ssStructTokensFromFile(p string) int64 {
	s, ok := ssStructReadText(p)
	if !ok {
		return 0
	}
	return int64(utf8.RuneCountInString(s) / 4)
}

// ssStructTokensFromFrontmatter is runtime.estimate_tokens_from_frontmatter
// (CHARS_PER_TOKEN 4.0, SKILL_WRAPPER_OVERHEAD 0, TOKENS_PER_SKILL_APPROX 100).
func ssStructTokensFromFrontmatter(p string) int64 {
	s, ok := ssStructReadText(p)
	if !ok {
		return 100
	}
	s = strings.TrimLeft(s, string(rune(0xFEFF)))
	if fm, ok := ssStructFrontmatter(s); ok {
		return max(int64(utf8.RuneCountInString(fm)/4), 50)
	}
	return 100
}

// ssStructFrontmatter is `content.startswith("---")` + content[3:end] with
// end = content.find("---", 3) > 0.
func ssStructFrontmatter(s string) (string, bool) {
	if !strings.HasPrefix(s, "---") {
		return "", false
	}
	end := strings.Index(s[3:], "---")
	if end < 0 {
		return "", false
	}
	return s[3 : 3+end], true
}

// ---- stat ----------------------------------------------------------------------------------

func ssStructExists(p string) bool { _, err := os.Stat(p); return err == nil }

func ssStructIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func ssStructIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func ssStructIsLink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// ssStructMtime is os.stat(p).st_mtime as CPython computes it on Windows.
func ssStructMtime(st os.FileInfo) float64 {
	ns := st.ModTime().UnixNano()
	sec := ns / 1e9
	rem := ns % 1e9
	if rem < 0 {
		sec--
		rem += 1e9
	}
	return float64(sec) + float64(rem)*1e-9
}

// ssStructListDir is os.listdir / Path.iterdir (scandir order); ok=false on OSError.
func ssStructListDir(dir string) ([]string, bool) {
	entries, err := ptReadDirUnsorted(dir)
	if err != nil {
		return nil, false
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name()
	}
	return out, true
}

// ---- strings -------------------------------------------------------------------------------

// ssStructLower is str.lower() (Final_Sigma and U+0130 are not reproduced:
// such strings hand off).
func ssStructLower(s string) string {
	if ptQASCII(s) {
		return strings.ToLower(s)
	}
	if strings.ContainsRune(s, 0x130) || strings.ContainsRune(s, 0x3A3) {
		ptQFail("str.lower() of a string with U+0130 or a capital sigma")
	}
	return strings.ToLower(s)
}

// ssStructSortNames is sorted(dir.iterdir()) for children of one directory
// (WindowsPath order: the case-folded names; equal ones keep scandir order).
func ssStructSortNames(names []string) []string {
	keys := make([]string, len(names))
	for i, n := range names {
		keys[i] = ssStructLower(n)
	}
	idx := make([]int, len(names))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return keys[idx[a]] < keys[idx[b]] })
	out := make([]string, len(names))
	for i, j := range idx {
		out[i] = names[j]
	}
	return out
}

// ssStructSortRel sorts relative paths (sep "\") like sorted() of
// WindowsPaths under one root: parts compared case-folded, list order.
func ssStructSortRel(rels []string) {
	key := func(s string) []string { return strings.Split(ssStructLower(s), `\`) }
	sort.SliceStable(rels, func(a, b int) bool {
		ka, kb := key(rels[a]), key(rels[b])
		for i := 0; i < len(ka) && i < len(kb); i++ {
			if ka[i] != kb[i] {
				return ka[i] < kb[i]
			}
		}
		return len(ka) < len(kb)
	})
}

// ssStructSuffix is PurePath.suffix of a name.
func ssStructSuffix(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// ssStructGlobMD: the name matches pathlib's case-insensitive "*.md".
func ssStructGlobMD(name string) bool {
	return len(name) >= 3 && strings.EqualFold(name[len(name)-3:], ".md")
}

// ---- paths ---------------------------------------------------------------------------------

// ssStructPathlib is str(Path(raw)) on Windows: "/" read as "\", repeated
// separators and "." parts dropped, no trailing separator, ".." kept.
func ssStructPathlib(raw string) string {
	s := strings.ReplaceAll(raw, "/", `\`)
	vol := filepath.VolumeName(s)
	rest := s[len(vol):]
	root := strings.HasPrefix(rest, `\`)
	var parts []string
	for _, p := range strings.Split(rest, `\`) {
		if p != "" && p != "." {
			parts = append(parts, p)
		}
	}
	out := vol
	if root || strings.HasPrefix(vol, `\\`) {
		out += `\`
	}
	out += strings.Join(parts, `\`)
	if out == "" {
		return "."
	}
	return out
}

// ssStructPureParents is list(PureWindowsPath(text).parents) as strings.
func ssStructPureParents(text string) []string {
	p := ssStructPathlib(text)
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	anchor := vol
	if strings.HasPrefix(rest, `\`) || strings.HasPrefix(vol, `\\`) {
		anchor += `\`
		rest = strings.TrimPrefix(rest, `\`)
	}
	var parts []string
	if rest != "" && rest != "." {
		parts = strings.Split(rest, `\`)
	}
	var out []string
	for k := len(parts) - 1; k >= 0; k-- {
		s := anchor + strings.Join(parts[:k], `\`)
		if s == "" {
			s = "."
		}
		out = append(out, s)
	}
	return out
}

// ssStructDirname / ssStructBasename are os.path.dirname / basename (ntpath).
func ssStructSplit(p string) (string, string) {
	vol := filepath.VolumeName(p)
	rest := p[len(vol):]
	i := len(rest)
	for i > 0 && rest[i-1] != '\\' && rest[i-1] != '/' {
		i--
	}
	head, tail := rest[:i], rest[i:]
	trimmed := strings.TrimRight(head, `\/`)
	if trimmed == "" {
		trimmed = head
	}
	return vol + trimmed, tail
}

func ssStructDirname(p string) string  { d, _ := ssStructSplit(p); return d }
func ssStructBasename(p string) string { _, b := ssStructSplit(p); return b }

// ssStructNtJoin is os.path.join(a, *parts) for relative parts.
func ssStructNtJoin(a string, parts ...string) string {
	out := a
	for _, b := range parts {
		if strings.HasPrefix(b, `\`) || strings.HasPrefix(b, "/") || filepath.VolumeName(b) != "" {
			ptQFail("os.path.join with an absolute part")
		}
		if out == "" || strings.HasSuffix(out, `\`) || strings.HasSuffix(out, "/") || (len(out) == 2 && out[1] == ':') {
			out += b
		} else {
			out += `\` + b
		}
	}
	return out
}

// ssStructResolve is str(Path(p).resolve()) (ntpath.realpath, strict=False):
// GetFinalPathNameByHandle of the deepest existing ancestor, the missing
// tail appended as written.
func ssStructResolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	if strings.HasPrefix(abs, `\\`) {
		ptQFail("Path.resolve() of a UNC path")
	}
	tail := ""
	dir := abs
	for {
		if real, ok := ptResolveExisting(dir); ok {
			if tail == "" {
				return real
			}
			return ssStructNtJoin(real, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		base := filepath.Base(dir)
		if tail == "" {
			tail = base
		} else {
			tail = base + `\` + tail
		}
		dir = parent
	}
}

// ssStructPathKey is the WindowsPath equality key of a path string.
func ssStructPathKey(p string) string { return ssStructLower(ssStructPathlib(p)) }

// ssStructSamePath is runtime._same_path(a, b).
func ssStructSamePath(a, b string) bool {
	norm := func(p string) string {
		if x, err := filepath.Abs(p); err == nil {
			p = x
		}
		return ssStructLower(filepath.Clean(p))
	}
	if norm(a) == norm(b) {
		return true
	}
	if ssStructLower(ssStructResolve(a)) == ssStructLower(ssStructResolve(b)) {
		return true
	}
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
}

// ---- JSON files ----------------------------------------------------------------------------

// ssStructJSON is open(path, encoding="utf-8") + json.load on a path:
// state is a ptQFile* constant; exc names the exception class.
type ssStructJSON struct {
	state int
	v     any
	exc   string
}

func ssStructLoadJSON(path string) ssStructJSON {
	st, err := os.Stat(path)
	if err != nil {
		return ssStructJSON{state: ptQFileMissing}
	}
	if !st.Mode().IsRegular() {
		return ssStructJSON{state: ptQFileNotRegular}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsPermission(err) {
			return ssStructJSON{state: ptQFileReadError, exc: "PermissionError"}
		}
		return ssStructJSON{state: ptQFileReadError, exc: "OSError"}
	}
	if !utf8.Valid(data) {
		return ssStructJSON{state: ptQFileBadUTF8, exc: "UnicodeDecodeError"}
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		if err == errPyJSONDecode {
			return ssStructJSON{state: ptQFileBadJSON, exc: "JSONDecodeError"}
		}
		ptQFail("JSON this port cannot judge")
	}
	return ssStructJSON{state: ptQFileOK, v: v}
}

// ssStructReadJSONL is structural_ledger._read_jsonl: rows; the
// UnicodeDecodeError it lets escape raises.
func ssStructReadJSONL(path string) []any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	if !utf8.Valid(data) {
		ssStructRaiseNow("UnicodeDecodeError")
	}
	var rows []any
	for _, line := range pySplitlinesUniversal(string(data)) {
		line = pyStrip(line)
		if line == "" {
			continue
		}
		v, err := pyJSONLoads(line)
		if err == errPyJSONUnsure {
			ptQFail("structural ledger line this port cannot judge")
		}
		if err != nil {
			continue
		}
		rows = append(rows, v)
	}
	return rows
}

// ---- values ----------------------------------------------------------------------------------

// ssStructGet is d.get(k) of a row that must be a dict (AttributeError raises).
func ssStructGet(row any, k string) any {
	d, ok := row.(pyObj)
	if !ok {
		ssStructRaiseNow("AttributeError")
	}
	v, _ := pyObjGet(d, k)
	return v
}

// ssStructItem is d[k] (KeyError raises).
func ssStructItem(d pyObj, k string) any {
	v, ok := pyObjGet(d, k)
	if !ok {
		ssStructRaiseNow("KeyError")
	}
	return v
}

// ssStructInt is int(v) for a JSON value (TypeError/ValueError/OverflowError raise).
func ssStructInt(v any) int64 {
	switch x := v.(type) {
	case bool:
		if x {
			return 1
		}
		return 0
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			ssStructRaiseNow("ValueError")
		}
		return pyTruncInt(x)
	case json.Number:
		if pyNumberIsInt(x) {
			n, err := strconv.ParseInt(string(x), 10, 64)
			if err != nil {
				ptQFail("int outside int64")
			}
			return n
		}
		return ssStructInt(pyFloatOf(x))
	case string:
		n, valid, sure := pyIntStr(x)
		if !sure {
			ptQFail("int() of a str this port cannot judge")
		}
		if !valid {
			ssStructRaiseNow("ValueError")
		}
		return n
	}
	ssStructRaiseNow("TypeError")
	return 0
}

// ssStructFloorDiv is a // b for b > 0.
func ssStructFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && (a < 0) {
		q--
	}
	return q
}

// ssStructKey is the hash/equality key of a value used as a dict key or set
// member: equal Python values get equal keys (1 == 1.0 == True); a list or
// dict is unhashable (TypeError raises).
func ssStructKey(v any) string {
	switch x := v.(type) {
	case nil:
		return "N"
	case string:
		return "s" + x
	case bool:
		if x {
			return "n1"
		}
		return "n0"
	case int64:
		return "n" + strconv.FormatInt(x, 10)
	case int:
		return "n" + strconv.Itoa(x)
	case float64:
		return ssStructFloatKey(x)
	case json.Number:
		if pyNumberIsInt(x) {
			return "n" + pyIntRepr(x)
		}
		return ssStructFloatKey(pyFloatOf(x))
	case []any, pyObj:
		ssStructRaiseNow("TypeError: unhashable")
	}
	ptQFail("hash of an unexpected type")
	return ""
}

func ssStructFloatKey(f float64) string {
	if math.IsNaN(f) {
		ptQFail("NaN as a key")
	}
	if math.IsInf(f, 0) {
		return "f" + pyFloatStr(f)
	}
	if f == math.Trunc(f) {
		z, _ := new(big.Float).SetFloat64(f).Int(nil)
		return "n" + z.String()
	}
	return "f" + pyRepr(f)
}
