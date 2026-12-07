//go:build windows

package main

// mt_jsonl_windows.go: `toidx jsonl-inspect [ID|PATH] [--json]`,
// `toidx jsonl-trim [ID|PATH] [--apply] [--threshold N]` and
// `toidx jsonl-dedup [ID|PATH] [--apply]` (cli.py branches of the same names,
// quality_archive.py jsonl_inspect / jsonl_trim / jsonl_dedup with
// _resolve_jsonl_path, _classify_record, _jsonl_record_text_size,
// _extract_user_text, _extract_tool_result_text, _find_session_jsonl_by_id and
// _find_current_session_jsonl).
//
// The transcript is read as Python reads it in text mode (UTF-8, universal
// newlines); a file that is not UTF-8 hands off (errors="replace" is not
// reproduced). --apply keeps Python's file effects: a shutil.copy2 backup
// <file>.<YYYYmmdd-HHMMSS>.bak, the rewrite through a temp file in the same
// directory and os.replace, every line written in text mode (so with CRLF on
// Windows, as Python writes it), and for jsonl-trim the .trimmed.jsonl sidecar.
// Every hand-off is decided before the backup; a failure after it prints the
// "[Error] ... failed" lines Python prints (with Go's error text).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ---- shared ---------------------------------------------------------------------------

// mtNewestTranscript is _find_current_session_jsonl(): the most recently
// modified projects/*/*.jsonl ("" for None).
func mtNewestTranscript(claudeDir string) string {
	base := filepath.Join(claudeDir, "projects")
	if !ssStructExists(base) {
		return ""
	}
	best, bestT, have := "", int64(0), false
	for _, d := range dmSortedNames(base) {
		dir := filepath.Join(base, d)
		if !dmIsDir(dir) {
			continue
		}
		for _, n := range dmSortedNames(dir) {
			if len(n) < 6 || !strings.EqualFold(n[len(n)-6:], ".jsonl") {
				continue
			}
			p := filepath.Join(dir, n)
			st, err := os.Stat(p)
			if err != nil {
				ptQFail("stat of a transcript raised")
			}
			if t := st.ModTime().UnixNano(); !have || t > bestT {
				best, bestT, have = p, t, true
			}
		}
	}
	return best
}

// mtResolveJSONL is _resolve_jsonl_path(arg): the path, or the error text.
func mtResolveJSONL(e *ptQEnv, arg string) (string, string) {
	if arg != "" && !strings.HasPrefix(arg, "--") {
		p := mtPathStr(arg)
		if ssStructExists(p) && mtSuffix(mtPathName(p)) == ".jsonl" {
			return p, ""
		}
		if found := dmFindSession(e.claudeDir, arg); found != "" {
			return found, ""
		}
		return "", "Session '" + arg + "' not found."
	}
	if found := mtNewestTranscript(e.claudeDir); found != "" {
		return found, ""
	}
	return "", "No active session found. Provide a session ID or path."
}

// mtReadJSONLLines reads the transcript for a scan that must not guess; a
// read error hands off (Python's "[Error] Cannot read file: {e}" text is not
// reproduced).
func mtReadJSONLLines(path string) []mtLine {
	raw, err := os.ReadFile(path)
	if err != nil {
		ptQFail("transcript read raised")
	}
	return mtSplitLines(mtDecodeStrict(raw))
}

// mtLoads is json.loads(line): ok=false for a JSONDecodeError.
func mtLoads(line string) (any, bool) {
	v, err := pyJSONLoads(line)
	if err == errPyJSONUnsure {
		ptQFail("JSON line this port cannot judge")
	}
	return v, err == nil
}

// mtRecType is record.get("type", ""), with a falsy value read as "" (both
// compare unequal to every type name and classify as "unknown").
func mtRecType(rec pyObj) string {
	v := ptQGet(rec, "type", "")
	if s, ok := v.(string); ok {
		return s
	}
	if ptQTruthy(v) {
		ptQFail("record type that is not a str")
	}
	return ""
}

// mtIsStr reports v == s for a JSON value.
func mtIsStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// mtJoinTexts is " ".join(b.get("text", "") if isinstance(b, dict) else str(b) for b in items).
func mtJoinTexts(items []any) string {
	parts := make([]string, len(items))
	for i, b := range items {
		if bo, ok := b.(pyObj); ok {
			t, isStr := ptQGet(bo, "text", "").(string)
			if !isStr {
				ptQFail("str.join of a non-str text") // TypeError
			}
			parts[i] = t
			continue
		}
		parts[i] = upsPyStr(b)
	}
	return strings.Join(parts, " ")
}

// mtToolResultText is _extract_tool_result_text(block).
func mtToolResultText(block pyObj) string {
	rc := ptQGet(block, "content", "")
	if list, ok := rc.([]any); ok {
		return mtJoinTexts(list)
	}
	return upsPyStr(rc)
}

// mtUserText is _extract_user_text(record).
func mtUserText(rec pyObj) string {
	switch msg := ptQGet(rec, "message", pyObj{}).(type) {
	case pyObj:
		switch c := ptQGet(msg, "content", "").(type) {
		case string:
			return c
		case []any:
			return mtJoinTexts(c)
		}
	case string:
		return msg
	}
	return ""
}

// mtMsgContent is record["message"]["content"] when message is a dict and
// content a list.
func mtMsgContent(rec pyObj) []any {
	msg, ok := ptQGet(rec, "message", pyObj{}).(pyObj)
	if !ok {
		return nil
	}
	c, _ := ptQGet(msg, "content", []any{}).([]any)
	return c
}

// mtClassify is _classify_record(record).
func mtClassify(rec pyObj, t string) string {
	switch t {
	case "system":
		msg := upsPyStr(ptQGet(rec, "message", ""))
		if _, has := pyObjGet(rec, "compactMetadata"); has || mtIsStr(ptQGet(rec, "subtype", nil), "compact_boundary") {
			return "compact_boundary"
		}
		if strings.Contains(msg, "system-reminder") {
			return "system_reminder"
		}
		return "system"
	case "user":
		for _, b := range mtMsgContent(rec) {
			if bo, ok := b.(pyObj); ok && mtIsStr(ptQGet(bo, "type", nil), "tool_result") {
				return "tool_result"
			}
		}
		return "user"
	case "assistant":
		return "assistant"
	case "":
		return "unknown"
	}
	return t
}

// mtRecordSize is _jsonl_record_text_size(record).
func mtRecordSize(rec pyObj, t string) int64 {
	var total int64
	switch t {
	case "user":
		total += int64(pyStrLen(mtUserText(rec)))
	case "assistant":
		msg, ok := ptQGet(rec, "message", pyObj{}).(pyObj)
		if !ok {
			ptQFail("assistant message that is not a dict") // msg.get: AttributeError
		}
		if content, ok := ptQGet(msg, "content", []any{}).([]any); ok {
			for _, b := range content {
				bo, ok := b.(pyObj)
				if !ok {
					continue
				}
				switch {
				case mtIsStr(ptQGet(bo, "type", nil), "text"):
					total += ptQLen(ptQGet(bo, "text", ""))
				case mtIsStr(ptQGet(bo, "type", nil), "tool_use"):
					total += int64(pyStrLen(pyDumps(ptQGet(bo, "input", pyObj{}), true, false)))
				}
			}
		}
	case "system":
		total += int64(pyStrLen(upsPyStr(ptQGet(rec, "message", ""))))
	}
	if t != "user" {
		for _, b := range mtMsgContent(rec) {
			if bo, ok := b.(pyObj); ok && mtIsStr(ptQGet(bo, "type", nil), "tool_result") {
				total += int64(pyStrLen(mtToolResultText(bo)))
			}
		}
	}
	return total
}

func mtHash16(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

// mtBackupName is str(filepath) + f".{datetime.now():%Y%m%d-%H%M%S}.bak".
func mtBackupName(e *ptQEnv, path string) string {
	return path + "." + e.localNaive(time.Now()).Format("20060102-150405") + ".bak"
}

// ---- jsonl-inspect --------------------------------------------------------------------

type mtLargest struct {
	chars int64
	idx   int64
	cat   string
}

func mtLargestLess(a, b mtLargest) bool {
	return a.chars < b.chars || a.chars == b.chars && a.idx < b.idx
}

func runJsonlInspect(args []string) int {
	asJSON := containsStr(args, "--json")
	target, _ := mtFirstPositional(args)
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		path, msg := mtResolveJSONL(e, target)
		if msg != "" {
			if asJSON {
				line(pyDumps(pyObj{{"error", msg}}, true, false))
			} else {
				line("[Error] " + msg)
			}
			return 0
		}
		st, err := os.Stat(path)
		if err != nil {
			ptQFail("stat of the transcript raised")
		}
		size := st.Size()
		counts := pyObj{}
		var total, compactions, toolChars, msgChars, remChars int64
		var hashes []string
		var largest []mtLargest // the heap: at most 10, the smallest (chars, idx) replaced
		for idx, ln := range mtReadJSONLLines(path) {
			v, ok := mtLoads(ln.text)
			if !ok {
				continue
			}
			rec, isObj := v.(pyObj)
			if !isObj {
				continue
			}
			total++
			t := mtRecType(rec)
			cat := mtClassify(rec, t)
			counts = mtInc(counts, cat, 1)
			if cat == "compact_boundary" {
				compactions++
			}
			chars := mtRecordSize(rec, t)
			switch cat {
			case "tool_result":
				toolChars += chars
			case "system_reminder":
				remChars += chars
				hashes = append(hashes, mtHash16(upsPyStr(ptQGet(rec, "message", ""))))
			case "user", "assistant", "system":
				msgChars += chars
			}
			entry := mtLargest{chars, int64(idx), cat}
			if len(largest) < 10 {
				largest = append(largest, entry)
				continue
			}
			lo := 0
			for i := range largest {
				if mtLargestLess(largest[i], largest[lo]) {
					lo = i
				}
			}
			if chars > largest[lo].chars {
				largest[lo] = entry
			}
		}
		sort.Slice(largest, func(i, j int) bool { return mtLargestLess(largest[j], largest[i]) })
		estTokens := mtTokens(toolChars + msgChars + remChars)
		seen := map[string]bool{}
		var dups int64
		for _, h := range hashes {
			if seen[h] {
				dups++
			}
			seen[h] = true
		}
		dist := pyObj{
			{"tool_results", mtTokens(toolChars)},
			{"messages", mtTokens(msgChars)},
			{"system_reminders", mtTokens(remChars)},
		}
		top := []any{}
		for _, r := range largest {
			top = append(top, pyObj{{"index", r.idx}, {"chars", r.chars}, {"type", r.cat}, {"est_tokens", mtTokens(r.chars)}})
		}
		if asJSON {
			line(pyDumpsIndent(pyObj{
				{"file", path},
				{"file_size_bytes", size},
				{"total_records", total},
				{"estimated_tokens", estTokens},
				{"counts_by_type", counts},
				{"compaction_markers", compactions},
				{"token_distribution", dist},
				{"duplicate_system_reminders", dups},
				{"top_10_largest", top},
			}, true))
			return 0
		}
		line("\n  JSONL Session Inspector")
		line("  " + strings.Repeat("=", 50))
		line("  File: " + path)
		line("  Size: " + mtComma(size) + " bytes (" + mtF1(float64(size)/1024) + " KB)")
		line("  Records: " + mtComma(total))
		line("  Estimated tokens: " + mtComma(estTokens))
		line("")
		line("  Record counts by type:")
		byCount := append(pyObj(nil), counts...)
		sort.SliceStable(byCount, func(i, j int) bool { return byCount[i].v.(int64) > byCount[j].v.(int64) })
		for _, kv := range byCount {
			line("    " + mcPadRight(kv.k, 25) + " " + mtPadL(mtComma(kv.v.(int64)), 6))
		}
		line("")
		line("  Token distribution:")
		for _, kv := range dist {
			tokens := kv.v.(int64)
			pct := 0.0
			if estTokens > 0 {
				pct = float64(tokens) / float64(estTokens) * 100
			}
			line("    " + mcPadRight(kv.k, 25) + " " + mtPadL(mtComma(tokens), 8) + " tokens (" + mtPadL(mtF1(pct), 5) +
				"%)  " + strings.Repeat("#", int(pct/2)))
		}
		line("")
		if compactions > 0 {
			line("  Compaction markers: " + mtItoa(compactions))
		}
		if dups > 0 {
			line("  Duplicate system reminders: " + mtItoa(dups) + " (waste)")
		}
		line("")
		if len(largest) > 0 {
			line("  Top 10 largest records:")
			line("    " + mtPadL("Index", 8) + "  " + mtPadL("Type", 20) + "  " + mtPadL("Chars", 10) + "  " + mtPadL("~Tokens", 8))
			line("    " + strings.Repeat("-", 8) + "  " + strings.Repeat("-", 20) + "  " + strings.Repeat("-", 10) + "  " + strings.Repeat("-", 8))
			for _, r := range largest {
				line("    " + mtPadL(mtComma(r.idx), 8) + "  " + mtPadL(r.cat, 20) + "  " + mtPadL(mtComma(r.chars), 10) + "  " +
					mtPadL(mtComma(mtTokens(r.chars)), 8))
			}
		}
		line("")
		return 0
	})
}

// ---- jsonl-trim -----------------------------------------------------------------------

type mtTrimmable struct {
	idx   int64
	id    any
	chars int64
	tok   int64
}

// mtTrimBlocks walks the tool_result blocks of one record over the threshold
// (the loop body both passes of jsonl_trim share). fn gets the content list,
// the block's index in it, the block and its text length.
func mtTrimBlocks(rec pyObj, threshold int64, fn func(content []any, i int, block pyObj, n int64)) {
	msg, ok := ptQGet(rec, "message", pyObj{}).(pyObj)
	if !ok {
		return
	}
	content, ok := ptQGet(msg, "content", []any{}).([]any)
	if !ok {
		return
	}
	for i, b := range content {
		bo, ok := b.(pyObj)
		if !ok || !mtIsStr(ptQGet(bo, "type", nil), "tool_result") {
			continue
		}
		if n := int64(pyStrLen(mtToolResultText(bo))); n > threshold {
			fn(content, i, bo, n)
		}
	}
}

func runJsonlTrim(args []string) int {
	apply := containsStr(args, "--apply")
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		threshold := int64(4000)
		target, hasTarget := "", false
		for i, a := range args {
			switch {
			case a == "--threshold" && i+1 < len(args):
				n, valid, sure := pyIntStr(args[i+1])
				if !sure {
					ptQFail("--threshold this port does not parse")
				}
				if !valid {
					line("[Error] Invalid --threshold value: " + args[i+1])
					return 1
				}
				threshold = n
			case strings.HasPrefix(a, "--"):
			case !hasTarget:
				// cli.py does not skip the --threshold value: it can become the target.
				target, hasTarget = a, true
			}
		}
		path, msg := mtResolveJSONL(e, target)
		if msg != "" {
			line("[Error] " + msg)
			return 0
		}
		var trimmable []mtTrimmable
		for idx, ln := range mtReadJSONLLines(path) {
			v, ok := mtLoads(ln.text)
			if !ok {
				continue
			}
			rec, isObj := v.(pyObj)
			if !isObj {
				ptQFail("record that is not a dict") // record.get: AttributeError
			}
			mtTrimBlocks(rec, threshold, func(_ []any, _ int, bo pyObj, n int64) {
				trimmable = append(trimmable, mtTrimmable{int64(idx), ptQGet(bo, "tool_use_id", "unknown"), n, mtTokens(n)})
			})
		}
		if len(trimmable) == 0 {
			line("[Token Optimizer] No tool results exceed " + mtItoa(threshold) + " chars. Nothing to trim.")
			return 0
		}
		var totalChars int64
		for _, t := range trimmable {
			totalChars += t.chars
		}
		totalTokens := mtTokens(totalChars)
		top := append([]mtTrimmable(nil), trimmable...)
		sort.SliceStable(top, func(i, j int) bool { return top[i].chars > top[j].chars })
		top = top[:min(5, len(top))]
		for _, t := range top {
			if _, ok := t.id.(string); !ok {
				ptQFail("tool_use_id that is not a str") // format(id, ">20s"): TypeError
			}
		}
		var backup string
		if apply {
			backup = mtBackupName(e, path) // decided (TZ check) before anything is printed
		}

		mode := "(APPLYING)"
		if !apply {
			mode = "(DRY RUN)"
		}
		line("\n  JSONL Trim " + mode)
		line("  " + strings.Repeat("=", 50))
		line("  File: " + path)
		line("  Threshold: " + mtComma(threshold) + " chars (~" + mtComma(mtTokens(threshold)) + " tokens)")
		line("  Trimmable tool results: " + mtItoa(int64(len(trimmable))))
		line("  Total chars to trim: " + mtComma(totalChars))
		line("  Estimated token savings: " + mtComma(totalTokens))
		line("")
		line("  Top trimmable records:")
		line("    " + mtPadL("Line", 8) + "  " + mtPadL("Tool ID", 20) + "  " + mtPadL("Chars", 10) + "  " + mtPadL("~Tokens", 8))
		line("    " + strings.Repeat("-", 8) + "  " + strings.Repeat("-", 20) + "  " + strings.Repeat("-", 10) + "  " + strings.Repeat("-", 8))
		for _, t := range top {
			line("    " + mtPadL(mtComma(t.idx), 8) + "  " + mtPadL(pyHead(t.id.(string), 20), 20) + "  " +
				mtPadL(mtComma(t.chars), 10) + "  " + mtPadL(mtComma(t.tok), 8))
		}
		line("")
		if !apply {
			line("  This is a dry run. Use --apply to trim.")
			line("")
			return 0
		}

		// The first write: past it nothing hands off.
		mtBackup(path, backup)
		line("  Backup saved: " + backup)
		sidecar := strings.ReplaceAll(path, ".jsonl", ".trimmed.jsonl")
		trimLines := map[int64]bool{}
		for _, t := range trimmable {
			trimLines[t.idx] = true
		}
		tmp, err := mtTempCreate(filepath.Dir(path), ".jsonl")
		if err != nil {
			// mkstemp sits outside the try: the exception ends the command.
			mtStderr(mtErrText(err) + "\n")
			return 1
		}
		trimmed, err := mtTrimRewrite(path, tmp, trimLines, threshold, sidecar)
		if err != nil {
			tmp.discard()
			line("[Error] Trim failed: " + mtErrText(err))
			line("  Original file is unchanged (backup at " + backup + ")")
			return 0
		}
		line("  Trimmed " + mtItoa(trimmed) + " tool results.")
		line("  Sidecar saved: " + sidecar)
		line("  Estimated tokens recovered: " + mtComma(totalTokens))
		line("")
		return 0
	})
}

// mtTrimRewrite is the try block of jsonl_trim's apply: the second pass over a
// fresh read of the file, os.replace, then the sidecar. A ptQFail here is an
// exception Python's `except Exception` catches.
func mtTrimRewrite(path string, tmp *mtTemp, trimLines map[int64]bool, threshold int64, sidecar string) (trimmed int64, err error) {
	defer func() {
		if r := recover(); r != nil {
			u, is := r.(ptQUnsure)
			if !is {
				panic(r)
			}
			err = mtErr("exception: " + u.why)
		}
	}()
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := string(raw)
	if !utf8Valid(raw) {
		text = strings.ToValidUTF8(text, "�")
	}
	var entries []string
	for idx, ln := range mtSplitLines(text) {
		nl := ""
		if ln.nl {
			nl = "\n"
		}
		if !trimLines[int64(idx)] {
			if err := tmp.text(ln.text + nl); err != nil {
				return 0, err
			}
			continue
		}
		v, perr := pyJSONLoads(ln.text)
		if perr != nil {
			if err := tmp.text(ln.text + nl); err != nil {
				return 0, err
			}
			continue
		}
		rec, isObj := v.(pyObj)
		if !isObj {
			return 0, mtErr("'" + mtTypeName(v) + "' object has no attribute 'get'")
		}
		msg, ok := ptQGet(rec, "message", pyObj{}).(pyObj)
		if ok {
			_, ok = ptQGet(msg, "content", []any{}).([]any)
		}
		if !ok {
			// message not a dict, or content not a list: the line as read.
			if err := tmp.text(ln.text + nl); err != nil {
				return 0, err
			}
			continue
		}
		mtTrimBlocks(rec, threshold, func(content []any, i int, bo pyObj, n int64) {
			entries = append(entries, pyDumps(pyObj{
				{"record_index", int64(idx)},
				{"tool_use_id", ptQGet(bo, "tool_use_id", "unknown")},
				{"original_chars", n},
				{"original_content", ptQGet(bo, "content", "")},
			}, true, false)+"\n")
			content[i] = pyObjSet(bo, "content", "[trimmed - "+mtItoa(n)+" chars, "+mtItoa(mtTokens(n))+" tokens]")
			trimmed++
		})
		if err := tmp.text(pyDumps(rec, true, false) + "\n"); err != nil {
			return 0, err
		}
	}
	if err := tmp.replace(path); err != nil {
		return 0, err
	}
	if err := os.WriteFile(sidecar, []byte(strings.ReplaceAll(strings.Join(entries, ""), "\n", mtLinesep)), 0o666); err != nil {
		return 0, err
	}
	return trimmed, nil
}

type mtError string

func (e mtError) Error() string { return string(e) }

func mtErr(s string) error { return mtError(s) }

// mtTypeName is type(v).__name__ for a JSON value.
func mtTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case pyObj:
		return "dict"
	case json.Number:
		if pyNumberIsInt(v.(json.Number)) {
			return "int"
		}
	}
	return "float"
}

func mtStderr(s string) {
	_, _ = ptTextStdout(os.Stderr).Write([]byte(s))
}

// ---- jsonl-dedup ----------------------------------------------------------------------

type mtDup struct {
	idx   int64
	hash  string
	chars int64
}

func runJsonlDedup(args []string) int {
	apply := containsStr(args, "--apply")
	target, _ := mtFirstPositional(args)
	return mcRun(func(e *ptQEnv, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		path, msg := mtResolveJSONL(e, target)
		if msg != "" {
			line("[Error] " + msg)
			return 0
		}
		lines := mtReadJSONLLines(path)
		seen := map[string]int64{}
		var dups []mtDup
		for idx, ln := range lines {
			v, ok := mtLoads(ln.text)
			if !ok {
				continue
			}
			rec, isObj := v.(pyObj)
			if !isObj {
				ptQFail("record that is not a dict") // record.get: AttributeError
			}
			if !mtIsStr(ptQGet(rec, "type", ""), "system") {
				continue
			}
			content := upsPyStr(ptQGet(rec, "message", ""))
			if !strings.Contains(content, "system-reminder") {
				continue
			}
			h := mtHash16(content)
			if _, dup := seen[h]; dup {
				dups = append(dups, mtDup{int64(idx), h, int64(pyStrLen(content))})
			} else {
				seen[h] = int64(idx)
			}
		}
		var wasteChars int64
		for _, d := range dups {
			wasteChars += d.chars
		}
		wasteTokens := mtTokens(wasteChars)
		var backup string
		if apply && len(dups) > 0 {
			backup = mtBackupName(e, path)
		}

		mode := "(APPLYING)"
		if !apply {
			mode = "(DRY RUN)"
		}
		line("\n  JSONL Dedup " + mode)
		line("  " + strings.Repeat("=", 50))
		line("  File: " + path)
		line("  Unique system reminders: " + mtItoa(int64(len(seen))))
		line("  Duplicate injections: " + mtItoa(int64(len(dups))))
		line("  Estimated waste: " + mtComma(wasteChars) + " chars (~" + mtComma(wasteTokens) + " tokens)")
		line("")
		if len(dups) == 0 {
			line("  No duplicate system reminders found. File is clean.")
			line("")
			return 0
		}
		type group struct {
			hash  string
			n     int64
			waste int64
		}
		var groups []*group
		byHash := map[string]*group{}
		for _, d := range dups {
			g := byHash[d.hash]
			if g == nil {
				g = &group{hash: d.hash}
				byHash[d.hash] = g
				groups = append(groups, g)
			}
			g.n++
			g.waste += d.chars
		}
		sort.SliceStable(groups, func(i, j int) bool { return groups[i].waste > groups[j].waste })
		line("  Duplicate groups:")
		for _, g := range groups {
			line("    Hash " + g.hash + ": first at line " + mtItoa(seen[g.hash]) + ", " + mtItoa(g.n) +
				" duplicate(s), ~" + mtComma(mtTokens(g.waste)) + " wasted tokens")
		}
		line("")
		if !apply {
			line("  This is a dry run. Use --apply to remove duplicates.")
			line("")
			return 0
		}

		// The first write: past it nothing hands off.
		mtBackup(path, backup)
		line("  Backup saved: " + backup)
		drop := map[int64]bool{}
		for _, d := range dups {
			drop[d.idx] = true
		}
		tmp, err := mtTempCreate(filepath.Dir(path), ".jsonl")
		if err != nil {
			mtStderr(mtErrText(err) + "\n")
			return 1
		}
		removed, err := mtDedupRewrite(path, tmp, drop)
		if err != nil {
			tmp.discard()
			line("[Error] Dedup failed: " + mtErrText(err))
			line("  Original file is unchanged (backup at " + backup + ")")
			return 0
		}
		line("  Removed " + mtItoa(removed) + " duplicate system reminders.")
		line("  Estimated tokens recovered: " + mtComma(wasteTokens))
		line("")
		return 0
	})
}

// mtDedupRewrite is the try block of jsonl_dedup's apply: a fresh read, every
// line but the duplicates written in text mode, os.replace.
func mtDedupRewrite(path string, tmp *mtTemp, drop map[int64]bool) (int64, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	text := string(raw)
	if !utf8Valid(raw) {
		text = strings.ToValidUTF8(text, "�")
	}
	var removed int64
	for idx, ln := range mtSplitLines(text) {
		if drop[int64(idx)] {
			removed++
			continue
		}
		nl := ""
		if ln.nl {
			nl = "\n"
		}
		if err := tmp.text(ln.text + nl); err != nil {
			return 0, err
		}
	}
	return removed, tmp.replace(path)
}
