package main

// pt_quality_ckdirection.go: checkpoint_direction.py (bounded recovery of the
// recent user direction and the checkpoint constraints) plus the task-text
// helpers it reads through (quality_archive._task_user_text and
// _command_task_text), slice B4f of posttool-spec.md section 13.
//
// A bare built-in slash command is a task only when a skill of that name is
// installed (installedSkill scans the skill directories).

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	ptQDirWindowBytes = 8 * 1024 * 1024
	ptQMaxJSONLChars  = 8 * 1024 * 1024 // transcript_stream.MAX_JSONL_LINE_CHARS
)

var (
	ptQDirRuleRe = lazyPy(`(?:\b(?:never|always|must|don['’]t|do not|only|cap)\b|^no\s+(?!no\b)\w+)`, reI)
	ptQDirPingRe = lazyPy(`^(?:ok(?:ay)?|yes|yep|no|nope|thanks|thank you|continue|proceed|go on|remove|`+
		`status(?:\s+(?:plz|please))?|/\S+)[.!?\s]*$`, reI)
	ptQSlashCommandRe = lazyPy(`<command-name>\s*/?\s*([A-Za-z0-9:_+.-]+)\s*</command-name>`, 0)

	// measure._HARNESS_TASK_PREFIXES
	ptQHarnessTaskPrefixes = []string{
		"<local-command-caveat>", "<local-command-stdout>",
		"<local-command-stderr>", "<task-notification>",
		"[SYSTEM NOTIFICATION", "[Request interrupted by user",
		"Your response above was cut off mid-stream",
	}
	// measure._LOCAL_SLASH_COMMANDS
	ptQLocalSlashCommands = map[string]bool{
		"add-dir": true, "agents": true, "bug": true, "config": true, "context": true, "continue": true,
		"cost": true, "doctor": true, "exit": true, "export": true, "fast": true, "feedback": true,
		"help": true, "hooks": true, "ide": true, "init": true, "login": true, "logout": true,
		"mcp": true, "memory": true, "model": true, "output-style": true, "permissions": true,
		"privacy-settings": true, "quit": true, "release-notes": true, "resume": true, "rewind": true,
		"settings": true, "stats": true, "status": true, "statusline": true, "terminal-setup": true,
		"theme": true, "upgrade": true, "usage": true, "vim": true,
	}
)

// ptQCommandTagLen matches _COMMAND_TASK_TAG_RE (`\s*<command-(name|message|args)>`)
// at byte offset pos: the tag name and the byte offset right after it.
func ptQCommandTag(text string, pos int) (name string, end int, ok bool) {
	i := pos
	for i < len(text) {
		r, n := utf8.DecodeRuneInString(text[i:])
		if !isPySpace(r) {
			break
		}
		i += n
	}
	const open = "<command-"
	if !strings.HasPrefix(text[i:], open) {
		return "", 0, false
	}
	i += len(open)
	for _, nm := range []string{"name", "message", "args"} {
		if strings.HasPrefix(text[i:], nm+">") {
			return nm, i + len(nm) + 1, true
		}
	}
	return "", 0, false
}

// installedSkill is "_resolve_installed_skill(name) is not None" for a name
// without ":" (the built-in command names).
func (e *ptQEnv) installedSkill(name string) bool {
	ok, names, nameToDir := colScanSkills(&colEnv{ptQEnv: e})
	if !ok {
		return false
	}
	_, aliased := nameToDir[name]
	return aliased || slices.Contains(names, name)
}

// commandTaskText is quality_archive._command_task_text.
func (e *ptQEnv) commandTaskText(text string) string {
	fields := map[string]string{}
	pos := 0
	for pos < len(text) {
		if stripSpace(text[pos:]) == "" {
			break
		}
		name, tagEnd, ok := ptQCommandTag(text, pos)
		if !ok {
			return ""
		}
		if _, dup := fields[name]; dup {
			return ""
		}
		closeTag := "</command-" + name + ">"
		rel := strings.Index(text[tagEnd:], closeTag)
		if rel < 0 {
			return ""
		}
		end := tagEnd + rel
		fields[name] = text[tagEnd:end]
		pos = end + len(closeTag)
	}
	m := reFullmatch(ptQSlashCommandRe(), "<command-name>"+fields["name"]+"</command-name>")
	if m == nil {
		return ""
	}
	name, _, _, _ := pyreGroup(m, 1)
	lower := strings.ToLower(name) // [A-Za-z0-9:_+.-] only
	if lower == "compact" || lower == "clear" {
		return ""
	}
	args := stripSpace(fields["args"])
	if args == "" && ptQLocalSlashCommands[lower] && !e.installedSkill(name) {
		return ""
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// taskUserText is quality_archive._task_user_text(record).
func (e *ptQEnv) taskUserText(rec jsonObj) string {
	if ptQTruthy(ptQGet(rec, "isMeta", nil)) || ptQTruthy(ptQGet(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := ptQGet(rec, "message", jsonObj{})
	content := message
	if m, ok := message.(jsonObj); ok {
		content = ptQGet(m, "content", nil)
	}
	var parts []any
	switch c := content.(type) {
	case string:
		parts = []any{c}
	case []any:
		for _, b := range c {
			switch blk := b.(type) {
			case string:
				parts = append(parts, blk)
			case jsonObj:
				if ptQGet(blk, "type", nil) == "text" {
					parts = append(parts, ptQGet(blk, "text", ""))
				}
			}
		}
	default:
		return ""
	}
	var texts []string
	for _, p := range parts {
		part, ok := p.(string)
		if !ok {
			continue
		}
		text := stripSpace(part)
		for strings.HasPrefix(text, "<system-reminder>") {
			end := strings.Index(text, "</system-reminder>")
			if end < 0 {
				text = ""
			} else {
				text = stripSpace(text[end+len("</system-reminder>"):])
			}
		}
		if text == "" {
			continue
		}
		harness := false
		for _, pre := range ptQHarnessTaskPrefixes {
			if strings.HasPrefix(text, pre) {
				harness = true
				break
			}
		}
		if harness {
			continue
		}
		if strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<command-message>") ||
			strings.HasPrefix(text, "<command-args>") {
			text = e.commandTaskText(text)
			if text == "" {
				continue
			}
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n")
}

// ptQRedactIngest is credential_patterns.redact_credentials(text) (no custom
// patterns: the callers check customRedactionInPlay once). ok=false: the
// redactor refused the text, and the caller stores nothing (fail closed).
func ptQRedactIngest(text string) (string, bool) {
	out, ok := redactCredentials(text, false)
	if !ok {
		rdTrace("the credential redactor refused a transcript text; no checkpoint is written")
	}
	return out, ok
}

// ptQLineRecord is json.loads(line) on a bytes line, False for a line Python
// skips (ValueError / UnicodeDecodeError). json.loads(bytes) reads a UTF-8
// BOM as utf-8-sig; a line it would read as UTF-16/32 (a NUL in the first two
// bytes, or a UTF-16 BOM) cannot be JSON once the UTF-8 file was cut at a
// newline byte, so it is skipped.
func ptQLineRecord(line []byte) (any, bool) {
	line = bytes.TrimPrefix(line, []byte{0xEF, 0xBB, 0xBF})
	if len(line) >= 2 && (line[0] == 0 || line[1] == 0) ||
		bytes.HasPrefix(line, []byte{0xFF, 0xFE}) || bytes.HasPrefix(line, []byte{0xFE, 0xFF}) {
		return nil, false
	}
	if !utf8.Valid(line) {
		// json.loads(bytes) decodes with surrogatepass: an encoded surrogate
		// (ED A0..BF xx) parses in Python; anything else is a UnicodeDecodeError.
		for i := 0; i+1 < len(line); i++ {
			if line[i] == 0xED && line[i+1] >= 0xA0 {
				ptQFail("transcript line with an encoded surrogate")
			}
		}
		return nil, false
	}
	v, err := (&surMasker{}).loads(string(line)) // a line it cannot judge is skipped
	return v, err == nil
}

// ptQReverseLines is checkpoint_direction._reverse_lines: complete JSONL
// records of the last 8 MiB, newest first; fn returns false to stop. A line
// cut by the window floor is dropped unless the window starts at the file
// start. ok=false is an OSError.
func ptQReverseLines(path string, fn func(line []byte) bool) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	end := st.Size()
	floor := max(0, end-ptQDirWindowBytes)
	buf := make([]byte, end-floor)
	if n, err := f.ReadAt(buf, floor); err != nil && !(err == io.EOF && n == len(buf)) {
		return false
	}
	pieces := bytes.Split(buf, []byte{'\n'})
	for i := len(pieces) - 1; i >= 1; i-- {
		if len(pieces[i]) > 0 && !fn(pieces[i]) {
			return true
		}
	}
	if floor == 0 && len(pieces[0]) > 0 {
		fn(pieces[0])
	}
	return true
}

// ptQMergeConstraints is checkpoint_direction.merge_constraints(recent, cached).
func ptQMergeConstraints(recent, cached any) []any {
	asList := func(v any) []any {
		if !ptQTruthy(v) {
			return nil
		}
		switch x := v.(type) {
		case []any:
			return x
		case jsonObj:
			// list(dict) is its keys: never a dict item.
			return make([]any, len(x))
		case string:
			return make([]any, runeLen(x))
		}
		ptQFail("list() of a non-list constraints value")
		return nil
	}
	items := append(append([]any{}, asList(cached)...), asList(recent)...)
	var result []any
	seen := map[string]bool{}
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(jsonObj)
		if !ok {
			continue
		}
		text, ok := ptQGet(item, "text", nil).(string)
		if !ok {
			continue
		}
		key := strings.Join(strings.FieldsFunc(ptQPyLower(text), isPySpace), " ")
		if key != "" && !seen[key] {
			seen[key] = true
			result = append(result, item)
			if len(result) == 8 {
				break
			}
		}
	}
	for i, j := 0, len(result)-1; i < j; i, j = i+1, j-1 {
		result[i], result[j] = result[j], result[i]
	}
	return result
}

// directionScan is checkpoint_direction.scan(...): the (up to 3) recent
// user directions and the (up to 8) constraints, both oldest first. ok=false
// is an OSError before the first line (Python still returns what it had
// collected, so a read error mid-way is not distinguishable here: the whole
// file is read at once). ok=false: the redactor refused a message (nothing
// may be stored).
func (e *ptQEnv) directionScan(path string) (direction []any, constraints []any, ok bool) {
	var recent, cons []any
	seen := map[string]bool{}
	refused := false
	ptQReverseLines(path, func(line []byte) bool {
		if len(line) > ptQMaxJSONLChars || !bytes.Contains(line, []byte(`"user"`)) {
			return true
		}
		v, ok := ptQLineRecord(line)
		if !ok {
			return true
		}
		rec, isDict := v.(jsonObj)
		if !isDict || ptQGet(rec, "type", nil) != "user" || ptQTruthy(ptQGet(rec, "isSidechain", nil)) {
			return true
		}
		raw := e.taskUserText(rec)
		if stripSpace(raw) == "" {
			return true
		}
		red, redOK := ptQRedactIngest(raw)
		if !redOK {
			refused = true
			return false
		}
		text := stripSpace(red)
		ident := ptQGet(rec, "uuid", nil)
		if len(recent) < 3 && reFullmatch(ptQDirPingRe(), text) == nil && ptQWordCount(text) >= 2 {
			recent = append(recent, jsonObj{{"text", runeHead(text, 400)}, {"source", jsonObj{{"kind", "user_message"}, {"id", ident}}}})
		}
		sents := ptQSentences(text)
		for i := len(sents) - 1; i >= 0; i-- {
			sentence := sents[i]
			cue := reSearch(ptQDirRuleRe(), sentence)
			if cue == nil || strings.HasSuffix(strings.TrimRightFunc(sentence, isPySpace), "?") {
				continue
			}
			start := 0
			if cue.Index+cue.Length > 300 {
				start = max(0, cue.Index-60)
			}
			prefix := ""
			if start != 0 {
				prefix = "… "
			}
			excerpt := ptQClip(prefix+runeSliceFrom(sentence, start), 300)
			key := ptQNorm(excerpt)
			if !seen[key] && len(cons) < 8 {
				seen[key] = true
				cons = append(cons, jsonObj{{"text", excerpt}, {"source", jsonObj{{"kind", "user_message"}, {"id", ident}}}})
			}
		}
		return !(len(recent) == 3 && len(cons) == 8)
	})
	if refused {
		return nil, nil, false
	}
	rev := func(l []any) []any {
		out := make([]any, len(l))
		for i, v := range l {
			out[len(l)-1-i] = v
		}
		return out
	}
	return rev(recent), ptQMergeConstraints(rev(cons), nil), true
}

// ptQPreviousTaskState is checkpoint_direction.previous_state(directory, sid):
// the task_state of the newest bounded sidecar of this session, or an empty
// dict.
func ptQPreviousTaskState(dir, sessionID string) jsonObj {
	if sessionID == "" || sessionID == "unknown" {
		return jsonObj{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return jsonObj{}
	}
	type cand struct {
		path  string
		mtime int64
		isDir bool
	}
	var paths []cand
	prefix := strings.ToLower(sessionID + "-")
	for _, e := range entries {
		name := e.Name()
		// pathlib glob is case-insensitive on Windows.
		low := strings.ToLower(name)
		if !strings.HasPrefix(low, prefix) || !strings.HasSuffix(low, ".json") || len(low) < len(prefix)+len(".json") {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			return jsonObj{}
		}
		paths = append(paths, cand{filepath.Join(dir, name), info.ModTime().UnixNano(), info.IsDir()})
	}
	sort.SliceStable(paths, func(i, j int) bool { return paths[i].mtime > paths[j].mtime })
	for _, c := range paths {
		info, err := os.Stat(c.path)
		if err != nil {
			return jsonObj{}
		}
		if info.Size() > 512*1024 {
			continue
		}
		if c.isDir {
			return jsonObj{} // read_text: IsADirectoryError
		}
		data, err := os.ReadFile(c.path)
		if err != nil || !utf8.Valid(data) {
			return jsonObj{}
		}
		v, jerr := jsonLoads(string(data))
		if jerr != nil {
			if jerr == errPyJSONUnsure {
				ptQFail("sidecar JSON this port cannot judge")
			}
			return jsonObj{}
		}
		d, isDict := v.(jsonObj)
		if !isDict {
			return jsonObj{} // AttributeError on .get
		}
		if sid, ok := ptQGet(d, "session_id", nil).(string); ok && sid == sessionID {
			if ts, ok := ptQGet(d, "task_state", nil).(jsonObj); ok {
				return ts
			}
		}
	}
	return jsonObj{}
}
