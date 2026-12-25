package quality

// pt_quality_ckdirection.go: checkpoint_direction.py (bounded recovery of the
// recent user direction and the checkpoint constraints) plus the task-text
// helpers it reads through (quality_archive._task_user_text and
// _command_task_text).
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ptQDirWindowBytes = 8 * 1024 * 1024
	ptQMaxJSONLChars  = 8 * 1024 * 1024 // transcript_stream.MAX_JSONL_LINE_CHARS
)

var (
	ptQDirPingRe = pyx.LazyPy(`^(?:ok(?:ay)?|yes|yep|no|nope|thanks|thank you|continue|proceed|go on|remove|`+
		`status(?:\s+(?:plz|please))?|/\S+)[.!?\s]*$`, pyx.ReI)
	PtQSlashCommandRe = pyx.LazyPy(`<command-name>\s*/?\s*([A-Za-z0-9:_+.-]+)\s*</command-name>`, 0)

	// measure._HARNESS_TASK_PREFIXES
	PtQHarnessTaskPrefixes = []string{
		"<local-command-caveat>", "<local-command-stdout>",
		"<local-command-stderr>", "<task-notification>",
		"[SYSTEM NOTIFICATION", "[Request interrupted by user",
		"Your response above was cut off mid-stream",
	}
	// Messages of agents and of the app, and shell-mode lines: user rows the
	// user did not write as a request.
	ptQRelayedPrefixes = []string{
		"Another Claude session sent a message", "<agent-message", "<teammate-message", "<bash-input>", "<bash-stdout>", "<bash-stderr>",
		"<ci-monitor-event>", "<side-sessions-event>",
	}
	// measure._LOCAL_SLASH_COMMANDS
	PtQLocalSlashCommands = map[string]bool{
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
func PtQCommandTag(text string, pos int) (name string, end int, ok bool) {
	i := pos
	for i < len(text) {
		r, n := utf8.DecodeRuneInString(text[i:])
		if !pyx.IsPySpace(r) {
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
func installedSkill(e *platform.Env, name string) bool {
	ok, names, nameToDir := ColScanSkills(&store.ColEnv{Env: e})
	if !ok {
		return false
	}
	_, aliased := nameToDir[name]
	return aliased || slices.Contains(names, name)
}

// commandTaskText is quality_archive._command_task_text.
func commandTaskText(e *platform.Env, text string) string {
	fields := map[string]string{}
	pos := 0
	for pos < len(text) {
		if pyx.StripSpace(text[pos:]) == "" {
			break
		}
		name, tagEnd, ok := PtQCommandTag(text, pos)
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
	m := pyx.ReFullmatch(PtQSlashCommandRe(), "<command-name>"+fields["name"]+"</command-name>")
	if m == nil {
		return ""
	}
	name, _, _, _ := pyx.PyreGroup(m, 1)
	lower := strings.ToLower(name) // [A-Za-z0-9:_+.-] only
	if lower == "compact" || lower == "clear" {
		return ""
	}
	args := pyx.StripSpace(fields["args"])
	if args == "" && PtQLocalSlashCommands[lower] && !installedSkill(e, name) {
		return ""
	}
	if args != "" {
		return "/" + name + " " + args
	}
	return "/" + name
}

// taskUserText is quality_archive._task_user_text(record).
func taskUserText(e *platform.Env, rec pyx.Dict) string {
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "isMeta", nil)) || pyx.PtQTruthy(pyx.DictGetOr(rec, "isCompactSummary", nil)) {
		return ""
	}
	message := pyx.DictGetOr(rec, "message", pyx.Dict{})
	content := message
	if m, ok := message.(pyx.Dict); ok {
		content = pyx.DictGetOr(m, "content", nil)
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
			case pyx.Dict:
				if pyx.DictGetOr(blk, "type", nil) == "text" {
					parts = append(parts, pyx.DictGetOr(blk, "text", ""))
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
		text := pyx.StripSpace(part)
		for strings.HasPrefix(text, "<system-reminder>") {
			end := strings.Index(text, "</system-reminder>")
			if end < 0 {
				text = ""
			} else {
				text = pyx.StripSpace(text[end+len("</system-reminder>"):])
			}
		}
		if text == "" {
			continue
		}
		if NotFromUser(text) {
			continue
		}
		if strings.HasPrefix(text, "<command-name>") || strings.HasPrefix(text, "<command-message>") ||
			strings.HasPrefix(text, "<command-args>") {
			text = commandTaskText(e, text)
			if text == "" {
				continue
			}
		}
		texts = append(texts, text)
	}
	return strings.Join(texts, "\n")
}

// NotFromUser says whether a user message was written by the host, the app or
// an agent. What such a text asks for or forbids is no request or rule of the
// user's.
func NotFromUser(text string) bool {
	starts := func(prefix string) bool { return strings.HasPrefix(text, prefix) }
	return slices.ContainsFunc(PtQHarnessTaskPrefixes, starts) || slices.ContainsFunc(ptQRelayedPrefixes, starts)
}

// ptQRedactIngest is credential_patterns.redact_credentials(text) (no custom
// patterns: the callers check redact.CustomInPlay once). ok=false: the
// redactor refused the text, and the caller stores nothing (fail closed).
func ptQRedactIngest(text string) (string, bool) {
	out, ok := redact.Credentials(text, false)
	if !ok {
		redact.Trace("the credential redactor refused a transcript text; no checkpoint is written")
	}
	return out, ok
}

// ptQLineRecord is json.loads(line) on a bytes line, False for a line Python
// skips (ValueError / UnicodeDecodeError). json.loads(bytes) reads a UTF-8
// BOM as utf-8-sig; a line it would read as UTF-16/32 (a NUL in the first two
// bytes, or a UTF-16 BOM) cannot be JSON once the UTF-8 file was cut at a
// newline byte, so it is skipped. The value may be shared through the line
// memo (pt_quality_linememo.go): read it, copy what you keep; store says
// whether a miss is stored.
func ptQLineRecord(line []byte, store bool) (any, bool) {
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
				pyx.Fail("transcript line with an encoded surrogate")
			}
		}
		return nil, false
	}
	return ptQLenientLoadsBytes(line, store) // a line it cannot judge is skipped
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

// ptQMergeConstraints is the newest 8 rules of recent and cached, oldest first.
// A saved line that is no rule takes no place.
func ptQMergeConstraints(recent, cached any) []any {
	asList := func(v any) []any {
		if !pyx.PtQTruthy(v) {
			return nil
		}
		switch x := v.(type) {
		case []any:
			return x
		case pyx.Dict:
			// list(dict) is its keys: never a dict item.
			return make([]any, len(x))
		case string:
			return make([]any, pyx.RuneLen(x))
		}
		pyx.Fail("list() of a non-list constraints value")
		return nil
	}
	items := append(append([]any{}, asList(cached)...), asList(recent)...)
	var result []any
	seen := map[string]bool{}
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(pyx.Dict)
		if !ok {
			continue
		}
		text, ok := pyx.DictGetOr(item, "text", nil).(string)
		if !ok || !IsRule(text) {
			continue
		}
		key := strings.Join(strings.FieldsFunc(pyx.PyLower(text), pyx.IsPySpace), " ")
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
func directionScan(e *platform.Env, path string) (direction []any, constraints []any, ok bool) {
	var recent, cons []any
	seen := map[string]bool{}
	refused := false
	ptQReverseLines(path, func(line []byte) bool {
		if len(line) > ptQMaxJSONLChars || !bytes.Contains(line, []byte(`"user"`)) {
			return true
		}
		v, ok := ptQLineRecord(line, true)
		if !ok {
			return true
		}
		rec, isDict := v.(pyx.Dict)
		if !isDict || pyx.DictGetOr(rec, "type", nil) != "user" || pyx.PtQTruthy(pyx.DictGetOr(rec, "isSidechain", nil)) {
			return true
		}
		raw := taskUserText(e, rec)
		if pyx.StripSpace(raw) == "" {
			return true
		}
		red, redOK := ptQRedactIngest(raw)
		if !redOK {
			refused = true
			return false
		}
		text := pyx.StripSpace(red)
		ident := ptQCopyJSON(pyx.DictGetOr(rec, "uuid", nil)) // rec may be shared (line memo)
		if len(recent) < 3 && pyx.ReFullmatch(ptQDirPingRe(), text) == nil && ptQWordCount(text) >= 2 {
			recent = append(recent, pyx.Dict{{K: "text", V: pyx.RuneHead(text, 400)}, {K: "source", V: pyx.Dict{{K: "kind", V: "user_message"}, {K: "id", V: ident}}}})
		}
		own, held := OwnWords(text)
		sents := ptQSentences(own)
		for i := len(sents) - 1; i >= 0; i-- {
			from, to, isRule := ckRuleCue(sents[i])
			if !isRule || strings.HasSuffix(sents[i], "?") {
				continue
			}
			shift := pyx.RuneLen(heldBack(pyx.RuneHead(sents[i], from), held)) - from
			sentence := heldBack(sents[i], held)
			if !IsRule(sentence) { // pasted
				continue
			}
			start := 0
			if to+shift > RuleMax {
				start = max(0, from+shift-60)
			}
			prefix := ""
			if start != 0 {
				prefix = "… "
			}
			excerpt := CutMarked(strings.Join(strings.Fields(prefix+pyx.RuneSliceFrom(sentence, start)), " "), RuleMax)
			key := ptQNorm(excerpt)
			if !seen[key] && len(cons) < 8 {
				seen[key] = true
				cons = append(cons, pyx.Dict{{K: "text", V: excerpt}, {K: "source", V: pyx.Dict{{K: "kind", V: "user_message"}, {K: "id", V: ident}}}})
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

// previousSidecar is the newest sidecar of this session that has a task_state
// and is at most 512 KB, or an empty dict.
func previousSidecar(dir, sessionID string) pyx.Dict {
	if sessionID == "" || sessionID == "unknown" {
		return pyx.Dict{}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return pyx.Dict{}
	}
	type cand struct {
		path  string
		mtime int64
		size  int64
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
		// One look per sidecar (Python stats it for the sort and again for the
		// size): a plain file's from the listing, a link's through os.Stat.
		info, err := ptQEntryStat(e, filepath.Join(dir, name))
		if err != nil {
			return pyx.Dict{}
		}
		paths = append(paths, cand{filepath.Join(dir, name), info.ModTime().UnixNano(), info.Size(), info.IsDir()})
	}
	sort.SliceStable(paths, func(i, j int) bool { return paths[i].mtime > paths[j].mtime })
	for _, c := range paths {
		if c.size > 512*1024 {
			continue
		}
		if c.isDir {
			return pyx.Dict{} // read_text: IsADirectoryError
		}
		data, err := os.ReadFile(c.path)
		if err != nil || !utf8.Valid(data) {
			return pyx.Dict{}
		}
		v, jerr := pyx.Loads(string(data))
		if jerr != nil {
			if jerr == pyx.ErrPyJSONUnsure {
				pyx.Fail("sidecar JSON this port cannot judge")
			}
			return pyx.Dict{}
		}
		d, isDict := v.(pyx.Dict)
		if !isDict {
			return pyx.Dict{} // AttributeError on .get
		}
		if sid, ok := pyx.DictGetOr(d, "session_id", nil).(string); ok && sid == sessionID {
			if _, ok := pyx.DictGetOr(d, "task_state", nil).(pyx.Dict); ok {
				return d
			}
		}
	}
	return pyx.Dict{}
}
