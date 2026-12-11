package cmdmisc

// ex_expand.go: `measure.py expand` (cli.py:2075, quality_archive.expand_archived
// and its helpers) for `tokopt expand`: argument parsing, --list, the archive
// lookup (with the cross-runtime fallback), the full read and the bounded
// windows. Everything is planned first (stdout, stderr, exit code, the side
// effects that follow); a step this port cannot reproduce panics with
// pyx.PtQFail and the caller hands the whole command to Python before anything
// was written or printed.

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// exPyIntOf is int(v) for a JSON value; ok=false is Python's ValueError /
// TypeError / OverflowError.
func exPyIntOf(v any) (*big.Int, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return big.NewInt(1), true
		}
		return big.NewInt(0), true
	case string:
		return ExPyInt(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, ok := new(big.Int).SetString(string(x), 10)
			return n, ok
		}
		f := pyx.FloatOf(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		n, _ := new(big.Float).SetFloat64(math.Trunc(f)).Int(nil)
		return n, true
	case float64: // NaN / Infinity literals
		return nil, false
	}
	return nil, false
}

// exResult is one planned `expand` run.
type exResult struct {
	stdout, stderr string
	code           int
	pre, post      []func() // side effects before / after stdout is written
}

func (r *exResult) print(s string)  { r.stdout += s + "\n" }
func (r *exResult) eprint(s string) { r.stderr += s + "\n" }

func (r *exResult) fail(stderr bool, msg string) *exResult {
	if stderr {
		r.eprint(msg)
	} else {
		r.print(msg)
	}
	r.code = 1
	return r
}

type exOptions struct {
	listAll     bool
	searchQuery *string
	sid         *string
	toolID      *string
	flags       map[string]string
}

var exValueFlags = map[string]bool{"--session": true, "--search": true, "--grep": true, "--lines": true,
	"--start": true, "--chars": true, "--match": true, "--context": true, "--skip": true}

// exFilterContextSize is the global --context-size N filter of cli.main.
func exFilterContextSize(args []string) ([]string, *exResult) {
	var out []string
	for i := 0; i < len(args); {
		if args[i] == "--context-size" && i+1 < len(args) {
			if _, ok := ExPyInt(args[i+1]); !ok {
				return nil, (&exResult{}).fail(false, "[Error] Invalid --context-size value: "+args[i+1])
			}
			i += 2
			continue
		}
		out = append(out, args[i])
		i++
	}
	return out, nil
}

// exParseArgs is the argument loop of the cli.py branch; args exclude "expand".
func exParseArgs(args []string) (*exOptions, *exResult) {
	o := &exOptions{flags: map[string]string{}}
	for _, a := range args {
		if a == "--list" {
			o.listAll = true
		}
	}
	for i := 0; i < len(args); {
		a := args[i]
		switch {
		case exValueFlags[a]:
			if i+1 >= len(args) {
				return nil, (&exResult{}).fail(false, "[Error] "+a+" requires a value")
			}
			val := args[i+1]
			i += 2
			switch a {
			case "--session":
				v := val
				o.sid = &v
			case "--search", "--grep":
				v := val
				o.searchQuery = &v
			default:
				o.flags[a[2:]] = val
			}
		case a == "--list":
			i++
		case strings.HasPrefix(a, "-"):
			return nil, (&exResult{}).fail(false, "[Error] Unknown expand option: "+a)
		case o.toolID == nil && o.searchQuery == nil:
			v := a
			o.toolID = &v
			i++
		default:
			return nil, (&exResult{}).fail(false, "[Error] Unexpected expand argument: "+a)
		}
	}
	return o, nil
}

// exArchiveRoots is [snapshot_dir / "tool-archive" for each candidate], deduplicated.
func exArchiveRoots() []string {
	cands, ok := posttool.PtSnapshotCandidates()
	if !ok {
		pyx.PtQFail("snapshot_dir_candidates")
	}
	var roots []string
	for _, c := range cands {
		root := filepath.Join(c, "tool-archive")
		dup := false
		for _, r := range roots {
			if platform.SamePath(r, root) {
				dup = true
			}
		}
		if !dup {
			roots = append(roots, root)
		}
	}
	return roots
}

// exCrossRuntimeRoots is _cross_runtime_archive_roots: the tool-archive dirs
// under the Claude home that the active candidates do not already cover.
func exCrossRuntimeRoots(exclude []string) []string {
	home, ok := platform.ClaudeHome()
	if !ok {
		pyx.PtQFail("claude_home")
	}
	var snaps []string
	base := filepath.Join(home, "plugins", "data")
	if platform.IsDirFollow(base) && !platform.IsSymlink(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			pyx.PtQFail("glob")
		}
		sort.Slice(matches, func(i, j int) bool { return filepath.Base(matches[i]) < filepath.Base(matches[j]) })
		for _, m := range matches {
			if platform.IsSafeSubdir(m, base) {
				snaps = append(snaps, filepath.Join(m, "data"))
			}
		}
	}
	snaps = append(snaps, filepath.Join(home, "_backups", "token-optimizer"))
	seen := append([]string(nil), exclude...)
	var roots []string
	for _, s := range snaps {
		root := filepath.Join(s, "tool-archive")
		dup := false
		for _, r := range seen {
			if platform.SamePath(r, root) {
				dup = true
			}
		}
		if !dup {
			seen = append(seen, root)
			roots = append(roots, root)
		}
	}
	return roots
}

// exMayCrossRuntimes is _expand_may_cross_runtimes.
func exMayCrossRuntimes() bool {
	return pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_RUNTIME")) == "" && pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")) == ""
}

// exIterDir is sorted-by-OS-order iterdir(): NTFS lists names in upper-case
// order. Errors hand off (Python would raise).
func exIterDir(dir string) []os.DirEntry {
	ents, err := os.ReadDir(dir)
	if err != nil {
		pyx.PtQFail("iterdir")
	}
	sort.SliceStable(ents, func(i, j int) bool {
		a, b := strings.ToUpper(ents[i].Name()), strings.ToUpper(ents[j].Name())
		if a != b {
			return a < b
		}
		return ents[i].Name() < ents[j].Name()
	})
	return ents
}

// exFindEntry is _find_archive_entry: the first <root>/<session>/<id>.json.
func exFindEntry(roots []string, id, sessionID string, strict bool) string {
	for _, root := range roots {
		var dirs []string
		if sessionID != "" {
			sid := pyx.PtSanitizeSessionID(sessionID)
			if sid == "unknown" {
				continue
			}
			dirs = []string{filepath.Join(root, sid)}
		} else if platform.IsDirFollow(root) && !platform.IsSymlink(root) {
			for _, e := range exIterDir(root) {
				p := filepath.Join(root, e.Name())
				if platform.IsDirFollow(p) && !platform.IsSymlink(p) {
					dirs = append(dirs, p)
				}
			}
		} else {
			continue
		}
		for _, sd := range dirs {
			entry := filepath.Join(sd, id+".json")
			if !dbcore.ExExists(entry) {
				continue
			}
			if strict {
				if platform.IsSymlink(root) || platform.IsSymlink(sd) || platform.IsSymlink(entry) || !platform.IsFileFollow(entry) {
					continue
				}
				real, err1 := platform.ResolveStrict(entry)
				base, err2 := platform.ResolveStrict(root)
				if err1 != nil || err2 != nil || !platform.IsRelativeTo(real, base) {
					continue
				}
			}
			return entry
		}
	}
	return ""
}

// exStr is str(v) for the manifest values this port prints.
func exStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	}
	return pyx.PtQStr(v)
}

// exPyLines is text.splitlines-free universal-newline line splitting of a
// text-mode read: "\r\n", "\r" and "\n" all end a line.
func exUniversalLines(data string) []string {
	data = strings.ReplaceAll(data, "\r\n", "\n")
	data = strings.ReplaceAll(data, "\r", "\n")
	if data == "" {
		return nil
	}
	lines := strings.Split(data, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// exManifest is the entries of <session>/manifest.jsonl (json.loads per
// stripped line, bad lines skipped).
func exManifest(path string) []pyx.JsonObj {
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		pyx.PtQFail("manifest read")
	}
	var out []pyx.JsonObj
	for _, line := range exUniversalLines(string(data)) {
		line = pyx.StripSpace(line)
		if line == "" {
			continue
		}
		v, err := pyx.JsonLoads(line)
		if err != nil {
			if errors.Is(err, pyx.ErrPyJSONUnsure) {
				pyx.PtQFail("manifest JSON this port cannot judge")
			}
			continue
		}
		o, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("manifest line that is not an object")
		}
		out = append(out, o)
	}
	return out
}

func exPad(s string, width int, right bool) string {
	n := utf8.RuneCountInString(s)
	if n >= width {
		return s
	}
	if right {
		return strings.Repeat(" ", width-n) + s
	}
	return s + strings.Repeat(" ", width-n)
}

// exList is expand_archived(list_all=True).
func exList(r *exResult, o *exOptions) *exResult {
	roots := exArchiveRoots()
	any := false
	for _, root := range roots {
		if platform.IsDirFollow(root) {
			any = true
		}
	}
	if !any {
		r.print("[Tool Archive] No archived results found.")
		return r
	}
	type sdir struct{ name, path string }
	var dirs []sdir
	for _, root := range roots {
		if platform.IsDirFollow(root) && !platform.IsSymlink(root) {
			for _, e := range exIterDir(root) {
				dirs = append(dirs, sdir{e.Name(), filepath.Join(root, e.Name())})
			}
		}
	}
	// sorted(archive_root.iterdir()): WindowsPath compares case-folded.
	sort.SliceStable(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].name) < strings.ToLower(dirs[j].name) })
	if o.sid != nil && *o.sid != "" {
		want := pyx.PtSanitizeSessionID(*o.sid)
		var keep []sdir
		for _, d := range dirs {
			if d.name == want {
				keep = append(keep, d)
			}
		}
		dirs = keep
	}
	total := 0
	for _, d := range dirs {
		if platform.IsSymlink(d.path) || !platform.IsDirFollow(d.path) {
			continue
		}
		mp := filepath.Join(d.path, "manifest.jsonl")
		if !dbcore.ExExists(mp) {
			continue
		}
		manifest := exManifest(mp)
		if len(manifest) == 0 {
			continue
		}
		r.print("\n  Session: " + d.name + " (" + strconv.Itoa(len(manifest)) + " archived)")
		for _, e := range manifest {
			ts := "?"
			if v, ok := pyx.JsonObjGet(e, "timestamp"); ok {
				s, isStr := v.(string)
				if !isStr {
					pyx.PtQFail("manifest timestamp that is not a str")
				}
				ts = s
			}
			if strings.Contains(ts, "T") {
				parts := strings.Split(ts, "T")
				ts = parts[0] + " " + pyx.RuneHead(parts[1], 8)
			}
			name := "?"
			if v, ok := pyx.JsonObjGet(e, "tool_name"); ok {
				s, isStr := v.(string)
				if !isStr {
					pyx.PtQFail("manifest tool_name that is not a str")
				}
				name = s
			}
			chars := "?"
			if v, ok := pyx.JsonObjGet(e, "chars"); ok {
				switch v.(type) {
				case string, json.Number:
					chars = exStr(v)
				default:
					pyx.PtQFail("manifest chars that does not format") // format(None/list, '>8') raises
				}
			}
			id := "?"
			if v, ok := pyx.JsonObjGet(e, "tool_use_id"); ok {
				id = exStr(v)
			}
			r.print("    " + exPad(name, 30, false) + " " + exPad(chars, 8, true) + " chars  " + id + "  " + ts)
			total++
		}
	}
	if total == 0 {
		r.print("[Tool Archive] No archived results found.")
	} else {
		r.print("\n  Total: " + strconv.Itoa(total) + " archived results")
	}
	r.print("")
	return r
}

// exArchived is expand_archived for a tool id (and --list through exList).
func exArchived(o *exOptions) *exResult {
	r := &exResult{}
	if o.listAll {
		return exList(r, o)
	}
	if o.toolID == nil || *o.toolID == "" {
		return r.fail(true, "[Error] No tool_use_id provided. Use: expand TOOL_USE_ID, expand --search QUERY, or expand --list")
	}
	id := strings.TrimSuffix(*o.toolID, "]")
	if !posttool.PtExpandWord(id) {
		return r.fail(true, "[Error] Invalid tool_use_id format.")
	}
	session := ""
	if o.sid != nil {
		session = *o.sid
	}
	roots := exArchiveRoots()
	entry := exFindEntry(roots, id, session, false)
	if entry == "" && exMayCrossRuntimes() {
		fallback := exCrossRuntimeRoots(roots)
		entry = exFindEntry(fallback, id, session, true)
		anyDir := false
		for _, root := range roots {
			if platform.IsDirFollow(root) {
				anyDir = true
			}
		}
		if entry == "" && !anyDir {
			for _, f := range fallback {
				if platform.IsDirFollow(f) {
					roots = append(roots, f)
				}
			}
		}
	}
	if entry == "" {
		anyDir := false
		for _, root := range roots {
			if platform.IsDirFollow(root) {
				anyDir = true
			}
		}
		if !anyDir {
			return r.fail(true, "[Error] No archive directory found. No results have been archived yet.")
		}
		r.eprint("[Error] Tool result not found: " + id)
		if session == "" {
			r.eprint("  Tip: Use 'expand --list' to see all archived results.")
		}
		r.code = 1
		return r
	}
	sdName := filepath.Base(filepath.Dir(entry))
	raw, err := os.ReadFile(entry)
	if err != nil || !utf8.Valid(raw) {
		pyx.PtQFail("archive entry read") // Python prints the OSError/decode text
	}
	v, err := pyx.JsonLoads(string(raw))
	if err != nil {
		pyx.PtQFail("archive entry JSON") // JSONDecodeError text, or a value this port cannot judge
	}
	data, ok := v.(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("archive entry is not an object")
	}
	respV := pyx.PtQGet(data, "response", "")
	if !pyx.PtQTruthy(respV) {
		return r.fail(true, "[Error] Archived entry found but response is empty: "+entry)
	}
	response, isStr := respV.(string)
	if !isStr {
		pyx.PtQFail("archive response that is not a str")
	}
	toolName := ""
	if tv := pyx.PtQGet(data, "tool_name", nil); pyx.PtQTruthy(tv) {
		s, isStr := tv.(string)
		if !isStr {
			pyx.PtQFail("archive tool_name that is not a str")
		}
		toolName = s
	}
	spec, err := exSpecFromFlags(o.flags)
	if err != nil {
		var se exSpecError
		if errors.As(err, &se) {
			return r.fail(true, "[Error] "+se.msg)
		}
		pyx.PtQFail("spec")
	}
	text := exNewText(response)
	if spec == nil {
		r.pre = append(r.pre, exPlanDebit(sdName, id, text, toolName, nil, false)...)
		r.stdout = response
		if toolName == "Bash" {
			if tr, present := pyx.JsonObjGet(data, "truncated"); present && tr == false {
				if post := exPlanFullFetch(sdName, id, response); post != nil {
					r.post = append(r.post, post)
				}
			}
		}
		return r
	}
	out, ranges, err := exBounded(data, text, response, id, sdName, spec)
	if err != nil {
		var se exSpecError
		if errors.As(err, &se) {
			return r.fail(true, "[Error] "+se.msg)
		}
		pyx.PtQFail("bounded")
	}
	r.pre = append(r.pre, exPlanDebit(sdName, id, text, toolName, ranges, true)...)
	r.stdout = out
	return r
}

// exWindowCommand is _expand_window_command: a runnable expand command for one
// window, the entry's own session pinned. Without a plugin root there is no
// measure.py to name: the running tokopt binary serves the command.
func exWindowCommand(id, sdName, args string) string {
	base, ok := posttool.ExPointerCommand(id)
	if !ok {
		if platform.PtPluginRoot != "" {
			pyx.PtQFail("plugin scripts directory unresolved for the expand command")
		}
		base = settings.PtShellPath(settings.RpBinPath("")) + " expand " + id
	}
	cmd := base + " --session " + settings.PtShellPath(sdName)
	if args != "" {
		cmd += " " + args
	}
	return cmd
}

// exHeader is _expand_hit_header.
func exHeader(data pyx.JsonObj, id, sdName, response string, totalLines int) string {
	str := func(key string) string {
		v := pyx.PtQGet(data, key, nil)
		if !pyx.PtQTruthy(v) {
			return "?"
		}
		s, ok := v.(string)
		if !ok {
			pyx.PtQFail("archive field that is not a str: " + key)
		}
		return s
	}
	truncated := "no"
	if pyx.PtQTruthy(pyx.PtQGet(data, "truncated", nil)) {
		truncated = "yes"
	}
	bits := []string{
		"expand " + id,
		"session=" + sdName,
		"tool=" + str("tool_name"),
		"origin=" + str("archived_from"),
		"captured=" + str("timestamp"),
		"sha256:" + analytics.PtSHA256Hex(response)[:16],
		"total=" + strconv.Itoa(utf8.RuneCountInString(response)) + " chars / " + strconv.Itoa(totalLines) + " lines",
		"stored_truncated=" + truncated,
	}
	if original := pyx.PtQGet(data, "original_chars", nil); pyx.PtQTruthy(original) {
		n, ok := exPyIntOf(original)
		if !ok {
			pyx.PtQFail("int(original_chars) raises")
		}
		if n.Cmp(big.NewInt(int64(utf8.RuneCountInString(response)))) != 0 {
			bits = append(bits, "original="+exStr(original)+" chars")
		}
	}
	var src []string
	seen := map[string]bool{}
	for _, kl := range [][2]string{{"file_path", "file"}, {"source_file_path", "file"}, {"command_or_path", "cmd"}} {
		v := pyx.PtQGet(data, kl[0], nil)
		if !pyx.PtQTruthy(v) || seen[kl[1]] {
			continue
		}
		s, ok := v.(string)
		if !ok {
			pyx.PtQFail("archive source field that is not a str")
		}
		seen[kl[1]] = true
		src = append(src, kl[1]+"="+pyx.RuneHead(s, 80))
	}
	if len(src) > 0 {
		bits = append(bits, "src="+strings.Join(src, ","))
	}
	return "[" + strings.Join(bits, " | ") + "]"
}

// exBounded is _expand_bounded: the printable window text and the char ranges
// of the response it contains.
func exBounded(data pyx.JsonObj, t *exText, response, id, sdName string, spec *exReadSpec) (string, [][2]int, error) {
	totalChars := len(t.runes)
	var windows []exWindow
	groupTotal := 0
	switch spec.kind {
	case "chars":
		w, err := t.charWindow(spec.start, spec.chars)
		if err != nil {
			return "", nil, err
		}
		windows = []exWindow{w}
	case "lines":
		w, err := t.lineWindow(spec.lines)
		if err != nil {
			return "", nil, err
		}
		windows = []exWindow{w}
	default:
		windows, groupTotal = t.matchWindows(spec.pattern, spec.context, spec.skip, exMaxMatchWindows)
	}
	ranges := make([][2]int, 0, len(windows))
	for _, w := range windows {
		ranges = append(ranges, [2]int{w.start, w.end})
	}
	if spec.kind == "match" && len(windows) == 0 {
		var detail string
		if groupTotal == 0 {
			detail = "[no matches for /" + spec.pattern + "/ in " + strconv.Itoa(totalChars) + " chars]"
		} else {
			detail = "[--skip " + strconv.FormatInt(spec.skip, 10) + " is past the last match group (" + strconv.Itoa(groupTotal) + " total)]"
		}
		header := exHeader(data, id, sdName, response, t.nLines())
		return header + "\n" + detail + "\n[full: " + exWindowCommand(id, sdName, "") + "]\n", ranges, nil
	}
	header := exHeader(data, id, sdName, response, windows[0].totalLines)
	full := exWindowCommand(id, sdName, "")
	if spec.kind == "match" {
		out := []string{header}
		shown := int(spec.skip) + len(windows)
		for _, w := range windows {
			nav := "[match " + strconv.Itoa(w.groupIndex) + "/" + strconv.Itoa(groupTotal) +
				" | chars " + strconv.Itoa(w.start) + ":" + strconv.Itoa(w.end) + " of " + strconv.Itoa(totalChars) +
				" | lines " + strconv.Itoa(w.lineStart) + ":" + strconv.Itoa(w.lineEnd) + " of " + strconv.Itoa(w.totalLines)
			if w.clipped {
				nav += " | clipped=yes"
			}
			var ml []string
			for i, n := range w.matchedLines {
				if i >= 12 {
					break
				}
				ml = append(ml, strconv.Itoa(n))
			}
			matched := strings.Join(ml, ",")
			if len(w.matchedLines) > 12 {
				matched += ",..."
			}
			nav += " | matched lines: " + matched + "]"
			out = append(out, nav, w.text)
			var exact string
			if w.clipped {
				exact = "--start " + strconv.Itoa(w.start) + " --chars " + strconv.Itoa(w.end-w.start)
			} else {
				exact = "--lines " + strconv.Itoa(w.lineStart) + ":" + strconv.Itoa(w.lineEnd)
			}
			out = append(out, "[exact: "+exWindowCommand(id, sdName, exact)+"]")
		}
		if shown < groupTotal {
			out = append(out, "["+strconv.Itoa(groupTotal-shown)+" more match group(s) not shown — narrow --match or re-run with --skip "+strconv.Itoa(shown)+"]")
		} else if spec.skip != 0 {
			out = append(out, "[first "+strconv.FormatInt(spec.skip, 10)+" match group(s) skipped by --skip]")
		}
		out = append(out, "[full: "+full+"]")
		return strings.Join(out, "\n") + "\n", ranges, nil
	}
	w := windows[0]
	nav := []string{"window chars " + strconv.Itoa(w.start) + ":" + strconv.Itoa(w.end) + " of " + strconv.Itoa(totalChars),
		"lines " + strconv.Itoa(w.lineStart) + ":" + strconv.Itoa(w.lineEnd) + " of " + strconv.Itoa(w.totalLines)}
	if spec.kind == "chars" {
		length := w.end - w.start
		if w.hasPrev {
			ps := max(0, w.start-length)
			nav = append(nav, "prev: "+exWindowCommand(id, sdName, "--start "+strconv.Itoa(ps)+" --chars "+strconv.Itoa(w.start-ps)))
		}
		if w.hasNext {
			nav = append(nav, "next: "+exWindowCommand(id, sdName, "--start "+strconv.Itoa(w.end)+" --chars "+strconv.Itoa(length)))
		}
	} else {
		count := w.lineEnd - w.lineStart + 1
		if w.hasPrev {
			nav = append(nav, "prev: "+exWindowCommand(id, sdName,
				"--lines "+strconv.Itoa(max(1, w.lineStart-count))+":"+strconv.Itoa(w.lineStart-1)))
		}
		if w.hasNext {
			nav = append(nav, "next: "+exWindowCommand(id, sdName,
				"--lines "+strconv.Itoa(w.lineEnd+1)+":"+strconv.Itoa(min(w.totalLines, w.lineEnd+count))))
		}
	}
	nav = append(nav, "full: "+full)
	footer := "[" + strings.Join(nav, " | ") + "]"
	body := w.text
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return header + "\n" + body + footer + "\n", ranges, nil
}
