//go:build windows

package maint

// mt_jsonl_windows.go: `tokopt jsonl-inspect [ID|PATH] [--json]`,
// `tokopt jsonl-trim [ID|PATH] [--apply] [--threshold N]` and
// `tokopt jsonl-dedup [ID|PATH] [--apply]` (cli.py branches of the same names,
// quality_archive.py jsonl_inspect / jsonl_trim / jsonl_dedup with
// _resolve_jsonl_path, _classify_record, _jsonl_record_text_size,
// _extract_user_text, _extract_tool_result_text, _find_session_jsonl_by_id and
// _find_current_session_jsonl).
//
// The transcript is read as Python reads it in text mode (UTF-8 with
// errors="replace", universal newlines), streamed line by line. A lone
// surrogate escape (Claude Code writes one when it cuts tool output inside an
// emoji) reads as its stand-in (json_surrogate.go); where Python would carry
// the surrogate into output, json.dumps and repr() write its \udXXX escape and
// str.encode() fails as it does in Python. --apply keeps Python's file
// effects: a shutil.copy2 backup <file>.<YYYYmmdd-HHMMSS>.bak, the rewrite
// through a temp file in the same directory and os.replace, every line written
// in text mode (so with CRLF on Windows, and invalid bytes as U+FFFD, as
// Python writes them), and for jsonl-trim the .trimmed.jsonl sidecar. Every
// hand-off is decided before the backup; a failure after it prints the
// "[Error] ... failed" lines Python prints (with Go's error text). Input
// Python itself crashes on (a record that is not an object where .get is
// called, an int over 4300 digits, a lone surrogate that is hashed) ends with
// "[Token Optimizer] error: ..." on stderr and exit 1.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- shared ---------------------------------------------------------------------------

// mtNewestTranscript is _find_current_session_jsonl(): the most recently
// modified projects/*/*.jsonl ("" for None). A file that vanishes before its
// stat makes Python's max() raise.
func mtNewestTranscript(claudeDir string) string {
	base := filepath.Join(claudeDir, "projects")
	if !settings.SsStructExists(base) {
		return ""
	}
	best, bestT, have := "", int64(0), false
	for _, d := range analytics.DmSortedNames(base) {
		dir := filepath.Join(base, d)
		if !platform.DmIsDir(dir) {
			continue
		}
		for _, n := range analytics.DmSortedNames(dir) {
			if len(n) < 6 || !strings.EqualFold(n[len(n)-6:], ".jsonl") {
				continue
			}
			p := filepath.Join(dir, n)
			st, err := os.Stat(p)
			if err != nil {
				ledger.McFail("stat of " + p + " failed: " + mtErrText(err))
			}
			if t := st.ModTime().UnixNano(); !have || t > bestT {
				best, bestT, have = p, t, true
			}
		}
	}
	return best
}

// mtResolveJSONL is _resolve_jsonl_path(arg): the path, or the error text.
func mtResolveJSONL(e *platform.Env, arg string) (string, string) {
	if arg != "" && !strings.HasPrefix(arg, "--") {
		p := cmdmisc.MtPathStr(arg)
		if settings.SsStructExists(p) && mtSuffix(PathName(p)) == ".jsonl" {
			return p, ""
		}
		if found := DmFindSession(e.ClaudeDir, arg); found != "" {
			return found, ""
		}
		return "", "Session '" + arg + "' not found."
	}
	if found := mtNewestTranscript(e.ClaudeDir); found != "" {
		return found, ""
	}
	return "", "No active session found. Provide a session ID or path."
}

// mtScanJSONL is the first pass's `with open(...) as f: for idx, line in
// enumerate(f)` inside `try: ... except (PermissionError, OSError) as e`:
// errText is str(e) when opening or reading raised (an error whose Python
// text this port does not know hands off).
func mtScanJSONL(path string, fn func(idx int, text string)) (errText string) {
	err := EachLine(path, func(idx int, text string, _ bool) { fn(idx, text) })
	if err == nil {
		return ""
	}
	s, ok := mtOSErrorText(err, path)
	if !ok {
		pyx.Fail("transcript read raised an error this port does not word")
	}
	return s
}

// mtIntLimitErr is the ValueError json.loads raises for an int over 4300 digits.
const mtIntLimitErr = "Exceeds the limit (4300 digits) for integer string conversion"

// Loads is json.loads(line) for one transcript line: ok=false for a
// JSONDecodeError. A lone surrogate escape reads as its stand-in (m). An int
// over 4300 digits raises ValueError, which no except clause here catches:
// Python crashes, the port ends with that error (exit 1). JSON nested deeper
// than the parser follows, or a file whose stand-ins would be ambiguous,
// hands off.
func Loads(m *pyx.SurMasker, line string) (any, bool) {
	v, err := m.Loads(line)
	if err != pyx.ErrPyJSONUnsure {
		return v, err == nil
	}
	if mtIntTooLong(line) {
		ledger.McFail(mtIntLimitErr + " (json.loads raised ValueError)")
	}
	pyx.Fail("transcript line this port cannot judge (deep nesting, or lone surrogates next to U+F0000-U+F07FF characters)")
	return nil, false
}

// mtIntTooLong: parsing line stops at an int over 4300 digits (the parser's
// wtf8 mode turns exactly that into a decode error, and reads lone surrogates).
func mtIntTooLong(line string) bool {
	p := &pyx.JSONParser{S: []rune(line), Wtf8: true}
	p.Ws()
	_, err := p.Value()
	return err == pyx.ErrPyJSONDecode
}

// NoGet is the AttributeError of v.get(...) on a value that is not a dict.
func NoGet(v any) string {
	return "'" + TypeName(v) + "' object has no attribute 'get'"
}

// mtLen is len(v) for a str, list or dict (TypeError otherwise).
func mtLen(v any) int64 {
	switch x := v.(type) {
	case string:
		return int64(pyx.RuneLen(x))
	case []any:
		return int64(len(x))
	case pyx.Dict:
		return int64(len(x))
	}
	ledger.McFail("object of type '" + TypeName(v) + "' has no len()")
	return 0
}

// mtHashText is hashlib.sha256(s.encode()).hexdigest()[:16]: a lone
// surrogate makes encode() raise UnicodeEncodeError.
func mtHashText(s string, m *pyx.SurMasker) string {
	if m.Leaked(s) {
		pos := 0
		for _, r := range s {
			if r >= pyx.SurMaskLo && r <= pyx.SurMaskHi {
				ledger.McFail("'utf-8' codec can't encode character '\\u" + pyx.HexN(int(0xD800+r-pyx.SurMaskLo), 4) +
					"' in position " + Itoa(int64(pos)) + ": surrogates not allowed")
			}
			pos++
		}
	}
	return mtHash16(s)
}

// mtRecType is record.get("type", ""), with a falsy value read as "" (both
// compare unequal to every type name and classify as "unknown").
func mtRecType(rec pyx.Dict) string {
	v := pyx.DictGetOr(rec, "type", "")
	if s, ok := v.(string); ok {
		return s
	}
	if pyx.PtQTruthy(v) {
		pyx.Fail("record type that is not a str")
	}
	return ""
}

// mtIsStr reports v == s for a JSON value.
func mtIsStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// mtJoinTexts is " ".join(b.get("text", "") if isinstance(b, dict) else str(b) for b in items).
func mtJoinTexts(items []any, m *pyx.SurMasker) string {
	parts := make([]string, len(items))
	for i, b := range items {
		if bo, ok := b.(pyx.Dict); ok {
			v := pyx.DictGetOr(bo, "text", "")
			t, isStr := v.(string)
			if !isStr {
				ledger.McFail("sequence item " + Itoa(int64(i)) + ": expected str instance, " + TypeName(v) + " found")
			}
			parts[i] = t
			continue
		}
		parts[i] = PyStr(b, m)
	}
	return strings.Join(parts, " ")
}

// mtToolResultText is _extract_tool_result_text(block).
func mtToolResultText(block pyx.Dict, m *pyx.SurMasker) string {
	rc := pyx.DictGetOr(block, "content", "")
	if list, ok := rc.([]any); ok {
		return mtJoinTexts(list, m)
	}
	return PyStr(rc, m)
}

// mtUserText is _extract_user_text(record).
func mtUserText(rec pyx.Dict, m *pyx.SurMasker) string {
	switch msg := pyx.DictGetOr(rec, "message", pyx.Dict{}).(type) {
	case pyx.Dict:
		switch c := pyx.DictGetOr(msg, "content", "").(type) {
		case string:
			return c
		case []any:
			return mtJoinTexts(c, m)
		}
	case string:
		return msg
	}
	return ""
}

// mtMsgContent is record["message"]["content"] when message is a dict and
// content a list.
func mtMsgContent(rec pyx.Dict) []any {
	msg, ok := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
	if !ok {
		return nil
	}
	c, _ := pyx.DictGetOr(msg, "content", []any{}).([]any)
	return c
}

// mtClassify is _classify_record(record).
func mtClassify(rec pyx.Dict, t string, m *pyx.SurMasker) string {
	switch t {
	case "system":
		msg := PyStr(pyx.DictGetOr(rec, "message", ""), m)
		if _, has := pyx.DictGet(rec, "compactMetadata"); has || mtIsStr(pyx.DictGetOr(rec, "subtype", nil), "compact_boundary") {
			return "compact_boundary"
		}
		if strings.Contains(msg, "system-reminder") {
			return "system_reminder"
		}
		return "system"
	case "user":
		for _, b := range mtMsgContent(rec) {
			if bo, ok := b.(pyx.Dict); ok && mtIsStr(pyx.DictGetOr(bo, "type", nil), "tool_result") {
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
func mtRecordSize(rec pyx.Dict, t string, m *pyx.SurMasker) int64 {
	var total int64
	switch t {
	case "user":
		total += int64(pyx.RuneLen(mtUserText(rec, m)))
	case "assistant":
		mv := pyx.DictGetOr(rec, "message", pyx.Dict{})
		msg, ok := mv.(pyx.Dict)
		if !ok {
			ledger.McFail(NoGet(mv))
		}
		if content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any); ok {
			for _, b := range content {
				bo, ok := b.(pyx.Dict)
				if !ok {
					continue
				}
				switch {
				case mtIsStr(pyx.DictGetOr(bo, "type", nil), "text"):
					total += mtLen(pyx.DictGetOr(bo, "text", ""))
				case mtIsStr(pyx.DictGetOr(bo, "type", nil), "tool_use"):
					total += int64(pyx.RuneLen(mtUnmaskDumped(pyx.Dumps(pyx.DictGetOr(bo, "input", pyx.Dict{}), true, false), m)))
				}
			}
		}
	case "system":
		total += int64(pyx.RuneLen(PyStr(pyx.DictGetOr(rec, "message", ""), m)))
	}
	if t != "user" {
		for _, b := range mtMsgContent(rec) {
			if bo, ok := b.(pyx.Dict); ok && mtIsStr(pyx.DictGetOr(bo, "type", nil), "tool_result") {
				total += int64(pyx.RuneLen(mtToolResultText(bo, m)))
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
func mtBackupName(e *platform.Env, path string) string {
	return path + "." + platform.MtEnvLocalNaive(e, time.Now()).Format("20060102-150405") + ".bak"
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

func RunJsonlInspect(args []string) int {
	asJSON := settings.ContainsStr(args, "--json")
	target, _ := mtFirstPositional(args)
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		path, msg := mtResolveJSONL(e, target)
		if msg != "" {
			if asJSON {
				line(pyx.Dumps(pyx.Dict{{K: "error", V: msg}}, true, false))
			} else {
				line("[Error] " + msg)
			}
			return 0
		}
		st, err := os.Stat(path)
		if err != nil {
			ledger.McFail("stat of " + path + " failed: " + mtErrText(err)) // filepath.stat() raises
		}
		size := st.Size()
		counts := pyx.Dict{}
		var total, compactions, toolChars, msgChars, remChars int64
		var hashes []string
		var largest []mtLargest // the heap: at most 10, the smallest (chars, idx) replaced
		m := &pyx.SurMasker{}
		readErr := mtScanJSONL(path, func(idx int, text string) {
			v, ok := Loads(m, text)
			if !ok {
				return
			}
			rec, isObj := v.(pyx.Dict)
			if !isObj {
				return
			}
			total++
			t := mtRecType(rec)
			cat := mtClassify(rec, t, m)
			if m.Leaked(cat) {
				pyx.Fail("record type holding a lone surrogate (printed)")
			}
			counts = Inc(counts, cat, 1)
			if cat == "compact_boundary" {
				compactions++
			}
			chars := mtRecordSize(rec, t, m)
			switch cat {
			case "tool_result":
				toolChars += chars
			case "system_reminder":
				remChars += chars
				hashes = append(hashes, mtHashText(PyStr(pyx.DictGetOr(rec, "message", ""), m), m))
			case "user", "assistant", "system":
				msgChars += chars
			}
			entry := mtLargest{chars, int64(idx), cat}
			if len(largest) < 10 {
				largest = append(largest, entry)
				return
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
		})
		if readErr != "" {
			if asJSON {
				line(pyx.Dumps(pyx.Dict{{K: "error", V: readErr}}, true, false))
			} else {
				line("[Error] Cannot read file: " + readErr)
			}
			return 0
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
		dist := pyx.Dict{
			{K: "tool_results", V: mtTokens(toolChars)},
			{K: "messages", V: mtTokens(msgChars)},
			{K: "system_reminders", V: mtTokens(remChars)},
		}
		top := []any{}
		for _, r := range largest {
			top = append(top, pyx.Dict{{K: "index", V: r.idx}, {K: "chars", V: r.chars}, {K: "type", V: r.cat}, {K: "est_tokens", V: mtTokens(r.chars)}})
		}
		if asJSON {
			line(quality.JsonDumpsIndent(pyx.Dict{
				{K: "file", V: path},
				{K: "file_size_bytes", V: size},
				{K: "total_records", V: total},
				{K: "estimated_tokens", V: estTokens},
				{K: "counts_by_type", V: counts},
				{K: "compaction_markers", V: compactions},
				{K: "token_distribution", V: dist},
				{K: "duplicate_system_reminders", V: dups},
				{K: "top_10_largest", V: top},
			}, true))
			return 0
		}
		line("\n  JSONL Session Inspector")
		line("  " + strings.Repeat("=", 50))
		line("  File: " + path)
		line("  Size: " + Comma(size) + " bytes (" + mtF1(float64(size)/1024) + " KB)")
		line("  Records: " + Comma(total))
		line("  Estimated tokens: " + Comma(estTokens))
		line("")
		line("  Record counts by type:")
		byCount := append(pyx.Dict(nil), counts...)
		sort.SliceStable(byCount, func(i, j int) bool { return byCount[i].V.(int64) > byCount[j].V.(int64) })
		for _, kv := range byCount {
			line("    " + cmdmisc.McPadRight(kv.K, 25) + " " + PadL(Comma(kv.V.(int64)), 6))
		}
		line("")
		line("  Token distribution:")
		for _, kv := range dist {
			tokens := kv.V.(int64)
			pct := 0.0
			if estTokens > 0 {
				pct = float64(tokens) / float64(estTokens) * 100
			}
			line("    " + cmdmisc.McPadRight(kv.K, 25) + " " + PadL(Comma(tokens), 8) + " tokens (" + PadL(mtF1(pct), 5) +
				"%)  " + strings.Repeat("#", int(pct/2)))
		}
		line("")
		if compactions > 0 {
			line("  Compaction markers: " + Itoa(compactions))
		}
		if dups > 0 {
			line("  Duplicate system reminders: " + Itoa(dups) + " (waste)")
		}
		line("")
		if len(largest) > 0 {
			line("  Top 10 largest records:")
			line("    " + PadL("Index", 8) + "  " + PadL("Type", 20) + "  " + PadL("Chars", 10) + "  " + PadL("~Tokens", 8))
			line("    " + strings.Repeat("-", 8) + "  " + strings.Repeat("-", 20) + "  " + strings.Repeat("-", 10) + "  " + strings.Repeat("-", 8))
			for _, r := range largest {
				line("    " + PadL(Comma(r.idx), 8) + "  " + PadL(r.cat, 20) + "  " + PadL(Comma(r.chars), 10) + "  " +
					PadL(Comma(mtTokens(r.chars)), 8))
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
func mtTrimBlocks(rec pyx.Dict, threshold int64, m *pyx.SurMasker, fn func(content []any, i int, block pyx.Dict, n int64)) {
	msg, ok := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
	if !ok {
		return
	}
	content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any)
	if !ok {
		return
	}
	for i, b := range content {
		bo, ok := b.(pyx.Dict)
		if !ok || !mtIsStr(pyx.DictGetOr(bo, "type", nil), "tool_result") {
			continue
		}
		if n := int64(pyx.RuneLen(mtToolResultText(bo, m))); n > threshold {
			fn(content, i, bo, n)
		}
	}
}

// mtTrimRowFail ends jsonl-trim at the row of a tool_use_id that is not a
// str: Python has printed the lines before it, then `len(t[1])`,
// `t[1][:20]` or the ">20s" format raises.
func mtTrimRowFail(out *strings.Builder, id any) {
	_, _ = io.WriteString(platform.TextStdout(os.Stdout), out.String())
	out.Reset()
	switch id.(type) {
	case []any:
		ledger.McFail("unsupported format string passed to list.__format__")
	case pyx.Dict:
		ledger.McFail("unsupported format string passed to dict.__format__")
	}
	ledger.McFail("object of type '" + TypeName(id) + "' has no len()")
}

func RunJsonlTrim(args []string) int {
	apply := settings.ContainsStr(args, "--apply")
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		threshold := int64(4000)
		target, hasTarget := "", false
		for i, a := range args {
			switch {
			case a == "--threshold" && i+1 < len(args):
				n, valid, sure := pyx.IntStr(args[i+1])
				if !sure {
					pyx.Fail("--threshold this port does not parse")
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
		m := &pyx.SurMasker{}
		readErr := mtScanJSONL(path, func(idx int, text string) {
			v, ok := Loads(m, text)
			if !ok {
				return
			}
			rec, isObj := v.(pyx.Dict)
			if !isObj {
				ledger.McFail(NoGet(v))
			}
			mtTrimBlocks(rec, threshold, m, func(_ []any, _ int, bo pyx.Dict, n int64) {
				trimmable = append(trimmable, mtTrimmable{int64(idx), pyx.DictGetOr(bo, "tool_use_id", "unknown"), n, mtTokens(n)})
			})
		})
		if readErr != "" {
			line("[Error] Cannot read file: " + readErr)
			return 0
		}
		if len(trimmable) == 0 {
			line("[Token Optimizer] No tool results exceed " + Itoa(threshold) + " chars. Nothing to trim.")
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
			if s, ok := t.id.(string); ok && m.Leaked(s) {
				pyx.Fail("tool_use_id holding a lone surrogate (printed)")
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
		line("  Threshold: " + Comma(threshold) + " chars (~" + Comma(mtTokens(threshold)) + " tokens)")
		line("  Trimmable tool results: " + Itoa(int64(len(trimmable))))
		line("  Total chars to trim: " + Comma(totalChars))
		line("  Estimated token savings: " + Comma(totalTokens))
		line("")
		line("  Top trimmable records:")
		line("    " + PadL("Line", 8) + "  " + PadL("Tool ID", 20) + "  " + PadL("Chars", 10) + "  " + PadL("~Tokens", 8))
		line("    " + strings.Repeat("-", 8) + "  " + strings.Repeat("-", 20) + "  " + strings.Repeat("-", 10) + "  " + strings.Repeat("-", 8))
		for _, t := range top {
			id, ok := t.id.(string)
			if !ok {
				mtTrimRowFail(out, t.id)
			}
			line("    " + PadL(Comma(t.idx), 8) + "  " + PadL(pyx.RuneHead(id, 20), 20) + "  " +
				PadL(Comma(t.chars), 10) + "  " + PadL(Comma(t.tok), 8))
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
		line("  Trimmed " + Itoa(trimmed) + " tool results.")
		line("  Sidecar saved: " + sidecar)
		line("  Estimated tokens recovered: " + Comma(totalTokens))
		line("")
		return 0
	})
}

// mtTrimRewrite is the try block of jsonl_trim's apply: the second pass over a
// fresh read of the file, the sidecar, then os.replace (the sidecar first, so a
// failure on either never leaves a rewritten transcript behind). A pyx.Fail or an
// error Python raises here is an exception `except Exception` catches.
func mtTrimRewrite(path string, tmp *mtTemp, trimLines map[int64]bool, threshold int64, sidecar string) (trimmed int64, err error) {
	var broke keepwarm.McBroken
	var raised bool
	skip := platform.CatchSkip(func() {
		broke, raised = platform.CatchAs[keepwarm.McBroken](func() {
			trimmed, err = mtTrimRewriteRun(path, tmp, trimLines, threshold, sidecar)
		})
	})
	switch {
	case skip != nil:
		return 0, mtErr("exception: " + platform.SkipWhy(skip))
	case raised:
		return 0, mtErr(broke.Why)
	}
	return trimmed, err
}

func mtTrimRewriteRun(path string, tmp *mtTemp, trimLines map[int64]bool, threshold int64, sidecar string) (trimmed int64, err error) {
	var entries []string
	var werr error
	m := &pyx.SurMasker{}
	rerr := EachLine(path, func(idx int, text string, hasNL bool) {
		if werr != nil {
			return
		}
		nl := ""
		if hasNL {
			nl = "\n"
		}
		if !trimLines[int64(idx)] {
			werr = tmp.text(text + nl)
			return
		}
		v, parsed := Loads(m, text) // a ValueError or a hand-off panics: an exception here
		if !parsed {
			werr = tmp.text(text + nl) // JSONDecodeError: the line as read
			return
		}
		rec, isObj := v.(pyx.Dict)
		if !isObj {
			werr = mtErr(NoGet(v))
			return
		}
		msg, isDict := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
		if isDict {
			_, isDict = pyx.DictGetOr(msg, "content", []any{}).([]any)
		}
		if !isDict {
			// message not a dict, or content not a list: the line as read.
			werr = tmp.text(text + nl)
			return
		}
		mtTrimBlocks(rec, threshold, m, func(content []any, i int, bo pyx.Dict, n int64) {
			entries = append(entries, mtUnmaskDumped(pyx.Dumps(pyx.Dict{
				{K: "record_index", V: int64(idx)},
				{K: "tool_use_id", V: pyx.DictGetOr(bo, "tool_use_id", "unknown")},
				{K: "original_chars", V: n},
				{K: "original_content", V: pyx.DictGetOr(bo, "content", "")},
			}, true, false), m)+"\n")
			content[i] = quality.JsonObjSet(bo, "content", "[trimmed - "+Itoa(n)+" chars, "+Itoa(mtTokens(n))+" tokens]")
			trimmed++
		})
		werr = tmp.text(mtUnmaskDumped(pyx.Dumps(rec, true, false), m) + "\n")
	})
	if werr != nil {
		return 0, werr
	}
	if rerr != nil {
		return 0, rerr
	}
	// The sidecar goes first: a failed sidecar write leaves the transcript as it
	// was, and a failed replace puts the sidecar back as it was.
	prior, priorErr := os.ReadFile(sidecar)
	if priorErr != nil && !errors.Is(priorErr, fs.ErrNotExist) {
		// A sidecar that exists but cannot be read now (another process holds
		// it) could not be put back after a failed write: write nothing.
		return 0, priorErr
	}
	restore := func() {
		if priorErr == nil {
			_ = os.WriteFile(sidecar, prior, 0o666)
		} else {
			_ = os.Remove(sidecar)
		}
	}
	if err := os.WriteFile(sidecar, []byte(strings.ReplaceAll(strings.Join(entries, ""), "\n", mtLinesep)), 0o666); err != nil {
		restore()
		return 0, err
	}
	if err := tmp.replace(path); err != nil {
		restore()
		return 0, err
	}
	return trimmed, nil
}

type mtError string

func (e mtError) Error() string { return string(e) }

func mtErr(s string) error { return mtError(s) }

// TypeName is type(v).__name__ for a JSON value.
func TypeName(v any) string {
	switch v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case pyx.Dict:
		return "dict"
	case json.Number:
		if pyx.NumberIsInt(v.(json.Number)) {
			return "int"
		}
	}
	return "float"
}

func mtStderr(s string) {
	_, _ = platform.TextStdout(os.Stderr).Write([]byte(s))
}

// ---- jsonl-dedup ----------------------------------------------------------------------

type mtDup struct {
	idx   int64
	hash  string
	chars int64
}

func RunJsonlDedup(args []string) int {
	apply := settings.ContainsStr(args, "--apply")
	target, _ := mtFirstPositional(args)
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		path, msg := mtResolveJSONL(e, target)
		if msg != "" {
			line("[Error] " + msg)
			return 0
		}
		seen := map[string]int64{}
		var dups []mtDup
		m := &pyx.SurMasker{}
		readErr := mtScanJSONL(path, func(idx int, text string) {
			v, ok := Loads(m, text)
			if !ok {
				return
			}
			rec, isObj := v.(pyx.Dict)
			if !isObj {
				ledger.McFail(NoGet(v))
			}
			if !mtIsStr(pyx.DictGetOr(rec, "type", ""), "system") {
				return
			}
			content := PyStr(pyx.DictGetOr(rec, "message", ""), m)
			if !strings.Contains(content, "system-reminder") {
				return
			}
			h := mtHashText(content, m)
			if _, dup := seen[h]; dup {
				dups = append(dups, mtDup{int64(idx), h, int64(pyx.RuneLen(content))})
			} else {
				seen[h] = int64(idx)
			}
		})
		if readErr != "" {
			line("[Error] Cannot read file: " + readErr)
			return 0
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
		line("  Unique system reminders: " + Itoa(int64(len(seen))))
		line("  Duplicate injections: " + Itoa(int64(len(dups))))
		line("  Estimated waste: " + Comma(wasteChars) + " chars (~" + Comma(wasteTokens) + " tokens)")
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
			line("    Hash " + g.hash + ": first at line " + Itoa(seen[g.hash]) + ", " + Itoa(g.n) +
				" duplicate(s), ~" + Comma(mtTokens(g.waste)) + " wasted tokens")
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
		line("  Removed " + Itoa(removed) + " duplicate system reminders.")
		line("  Estimated tokens recovered: " + Comma(wasteTokens))
		line("")
		return 0
	})
}

// mtDedupRewrite is the try block of jsonl_dedup's apply: a fresh read, every
// line but the duplicates written in text mode, os.replace.
func mtDedupRewrite(path string, tmp *mtTemp, drop map[int64]bool) (int64, error) {
	var removed int64
	var werr error
	rerr := EachLine(path, func(idx int, text string, hasNL bool) {
		if werr != nil {
			return
		}
		if drop[int64(idx)] {
			removed++
			return
		}
		if hasNL {
			text += "\n"
		}
		werr = tmp.text(text)
	})
	if werr != nil {
		return 0, werr
	}
	if rerr != nil {
		return 0, rerr
	}
	return removed, tmp.replace(path)
}
