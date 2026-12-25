package quality

// pt_quality_ckextract.go: continuity._extract_session_state and its helpers
// (_iter_tail_lines, _tool_result_text, _tool_call_target,
// _first_task_user_message).
//
// The state is built as the same generic tree Python builds (pyx.Dict / []any,
// tuples as two- or three-element lists): compact_capture runs
// redact_credentials_deep over it before rendering and serialising, and both
// of those read the redacted tree.
//
// Anything Python would crash on (an Edit whose input is not a dict, a
// non-str path, text that is not a str) hands off: the caller then runs the
// Python checkpoint, which raises the same way it always did.

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	ptQQuestionRe        = pyx.LazyPy(`\?|TODO|FIXME|HACK|XXX`, pyx.ReI)
	ptQTodoFixmeRe       = pyx.LazyPy(`\bTODO\b|\bFIXME\b`, pyx.ReI)
	ptQSentenceBreakRe   = pyx.LazyPy(`[.!?\n]`, 0)
	ptQExtractDecisionRe = pyx.LazyPy(`\b(chose|decided|because|instead of|went with|going with|switched to|`+
		`prefer|better to|should use|will use|picking|opting for|let's use|`+
		`using .+ over|settled on|sticking with)\b`, pyx.ReI)
)

// PtQUniversalLines splits b like io.StringIO(newline=None).readlines():
// "\r\n" and a lone "\r" end a line like "\n"; every line but a final partial
// one keeps its terminator (normalised to "\n").
func PtQUniversalLines(b []byte) [][]byte {
	var out [][]byte
	if bytes.IndexByte(b, '\r') < 0 {
		// Only "\n" ends a line: the lines are pieces of b (capped, so an
		// append to one never reaches the next).
		for len(b) > 0 {
			n := bytes.IndexByte(b, '\n') + 1
			if n == 0 {
				n = len(b)
			}
			out = append(out, b[:n:n])
			b = b[n:]
		}
		return out
	}
	var cur []byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch c {
		case '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			cur = append(cur, '\n')
			out = append(out, cur)
			cur = nil
		case '\n':
			cur = append(cur, '\n')
			out = append(out, cur)
			cur = nil
		default:
			cur = append(cur, c)
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// ptQParseLine is json.loads(line) for a str line: ok=false for a
// JSONDecodeError, or a line the JSON port cannot judge (skipped). Lone
// surrogate escapes read as stand-ins. The file is read with errors="replace".
// The value may be shared through the line memo (pt_quality_linememo.go):
// read it, copy what you keep.
func ptQParseLine(line []byte) (any, bool) {
	if utf8.Valid(line) {
		return ptQLenientLoadsBytes(line, true)
	}
	return ptQLenientLoads(pyx.CmDecodeUTF8Replace(line), true)
}

// ptQLineChars is len(line) of a line read with errors="replace".
func ptQLineChars(line []byte) int {
	if utf8.Valid(line) {
		return utf8.RuneCount(line)
	}
	return utf8.RuneCountInString(pyx.CmDecodeUTF8Replace(line))
}

// ptQTailRecords is the records of _iter_tail_lines(path, n) as
// _extract_session_state consumes them: the last n valid records (deque
// maxlen=n) of the suffix window. ok=false is an OSError.
func ptQTailRecords(path string, n int) (recs []any, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, false
	}
	size := st.Size()
	if size > ptQLargeBytes {
		return ptQIndexedTail(path, n)
	}
	pos := size
	var buf []byte
	grow := int64(1 << 20)
	for {
		start := max(0, pos-grow)
		chunk := make([]byte, pos-start)
		if m, err := f.ReadAt(chunk, start); err != nil && !(err == io.EOF && m == len(chunk)) {
			return nil, false
		}
		buf = append(chunk, buf...)
		pos = start
		grow *= 2
		lines := PtQUniversalLines(buf)
		candidates := lines
		if pos != 0 {
			if len(lines) > 0 {
				candidates = lines[1:]
			}
		}
		valid := 0
		var parsed []any
		for _, line := range candidates {
			if ptQLineChars(line) > ptQMaxJSONLChars {
				continue
			}
			v, isJSON := ptQParseLine(line)
			if !isJSON {
				continue
			}
			valid++
			parsed = append(parsed, v)
		}
		if pos == 0 || valid >= n {
			// deque(maxlen=n): a non-dict value still takes a slot, the
			// extractor skips it with its isinstance check.
			if len(parsed) > n {
				parsed = parsed[len(parsed)-n:]
			}
			return parsed, true
		}
	}
}

// ptQIndexedTail is transcript_stream.tail_lines(path, n) as
// _extract_session_state consumes it: the valid records among the last n
// lines of the transcript index (a file over LARGE_BYTES is never read
// directly). ok=false is an OSError.
func ptQIndexedTail(path string, n int) (recs []any, ok bool) {
	defer store.ColAsSkip("transcript index: ")
	src, err := ColTSOpenIndexed(path)
	if err != nil {
		return nil, false
	}
	defer src.Close()
	br := bufio.NewReaderSize(src, 1<<20)
	var lines [][]byte
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			lines = append(lines, line)
			if len(lines) > n {
				lines = lines[1:]
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, false
		}
	}
	for _, line := range lines {
		if ptQLineChars(line) > ptQMaxJSONLChars {
			continue
		}
		if v, isJSON := ptQParseLine(line); isJSON {
			recs = append(recs, v)
		}
	}
	return recs, true
}

// ptQToolResultTextOf is continuity._tool_result_text(content).
func ptQToolResultTextOf(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, b := range c {
			switch blk := b.(type) {
			case string:
				parts = append(parts, blk)
			case pyx.Dict:
				if t, ok := pyx.DictGetOr(blk, "text", nil).(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	if !pyx.PtQTruthy(content) {
		return ""
	}
	return pyx.Str(content)
}

// ptQToolCallTarget is continuity._tool_call_target(name, inp).
func ptQToolCallTarget(inp any) string {
	d, ok := inp.(pyx.Dict)
	if !ok {
		return ""
	}
	for _, key := range []string{"file_path", "notebook_path", "path"} {
		if p := pyx.DictGetOr(d, key, nil); pyx.PtQTruthy(p) {
			return pyx.Str(p)
		}
	}
	if c := PtQOr(PtQOr(pyx.DictGetOr(d, "command", nil), pyx.DictGetOr(d, "cmd", nil)), ""); pyx.PtQTruthy(c) {
		return pyx.Str(c)
	}
	return ""
}

// firstTaskUserMessage is continuity._first_task_user_message: the first
// user task text, its source id (nil when missing) and the directory the host
// recorded with it, which is where the session was launched (a later record
// follows the shell's cd).
func firstTaskUserMessage(e *platform.Env, path string) (text string, id any, cwd string, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, "", false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	total := 0
	for idx := 0; ; idx++ {
		if idx >= 400 || total > 8*1024*1024 {
			return "", nil, "", false
		}
		var line []byte
		for {
			c, err := r.ReadByte()
			if err != nil {
				break
			}
			if c == '\r' {
				if nb, err := r.Peek(1); err == nil && nb[0] == '\n' {
					_, _ = r.ReadByte()
				}
				line = append(line, '\n')
				break
			}
			line = append(line, c)
			if c == '\n' {
				break
			}
			if len(line) > 64*1024*1024 {
				pyx.Fail("transcript line over 64 MiB")
			}
		}
		if len(line) == 0 {
			return "", nil, "", false
		}
		n := ptQLineChars(line)
		total += n
		if n > ptQMaxJSONLChars {
			continue
		}
		v, isJSON := ptQParseLine(line)
		if !isJSON {
			continue
		}
		rec, isDict := v.(pyx.Dict)
		if !isDict || pyx.DictGetOr(rec, "type", nil) != "user" || pyx.PtQTruthy(pyx.DictGetOr(rec, "isSidechain", nil)) {
			continue
		}
		t := pyx.StripSpace(taskUserText(e, rec))
		if t == "" {
			continue
		}
		var mid any
		if m, ok := pyx.DictGetOr(rec, "message", nil).(pyx.Dict); ok {
			mid = pyx.DictGetOr(m, "id", nil)
		}
		cwd, _ = pyx.DictGetOr(rec, "cwd", nil).(string)
		return t, ptQCopyJSON(PtQOr(pyx.DictGetOr(rec, "uuid", nil), mid)), cwd, true // rec may be shared (line memo)
	}
}

func ptQSplitSentenceBreaks(s string) []string { return pyx.ReSplit(ptQSentenceBreakRe(), s) }

// ptQNeedStr is a value Python would pass to redact_credentials / slice as a
// str: anything else crashes there, so it hands off.
func ptQNeedStr(v any, what string) string {
	s, ok := v.(string)
	if !ok {
		pyx.Fail("non-str " + what)
	}
	return s
}

// noteFile records one touch of a file, newest last. An edit outranks every
// read of the same file, before or after it: the file is then in active only.
func noteFile(active, reads []any, path string, edit bool) (activeOut, readsOut []any) {
	if path == "" {
		return active, reads
	}
	key := func(p string) string { return strings.ToLower(strings.ReplaceAll(p, `\`, "/")) }
	want := key(path)
	inActive := slices.IndexFunc(active, func(f any) bool { return key(f.([]any)[0].(string)) == want })
	inReads := slices.IndexFunc(reads, func(r any) bool { return key(r.(string)) == want })
	switch {
	case edit:
		if inActive >= 0 {
			active = slices.Delete(active, inActive, inActive+1)
		}
		if inReads >= 0 {
			reads = slices.Delete(reads, inReads, inReads+1)
		}
		active = append(active, []any{path, "modified", ""})
	case inActive < 0 && inReads < 0:
		reads = append(reads, path)
	}
	return active, reads
}

// ptQExtractSessionState is continuity._extract_session_state(path) with the
// default tail of 500 records. ok=false is Python's None.
func extractSessionState(e *platform.Env, path string) (state pyx.Dict, ok bool) {
	const tailLines = 500
	maxFiles := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_FILES", 10)
	refused := false
	redact := func(s string) string {
		out, ok := ptQRedactIngest(s)
		refused = refused || !ok
		return out
	}

	records, readOK := ptQTailRecords(path, tailLines)
	if !readOK || len(records) == 0 {
		return nil, false
	}

	var (
		activeFiles   []any // [path, action, range]
		recentReads   []any
		decisions     []any
		openQuestions []any
		agentState    []any // [type, desc]
		errorContext  []any // [err, fix]
		todos         []any // [content, status]
		todoList      []ptQTodo
		activePlan    any
		lastUser      string
		lastAssistant string
		userTexts     []ptQTextSrc
		assistTexts   []ptQTextSrc
		toolCalls     []ptQToolCall
		toolResults   []ptQToolResultObs
		recentErrors  []string
	)
	hasStr := func(l []any, s string) bool {
		for _, v := range l {
			if x, isStr := v.(string); isStr && x == s {
				return true
			}
		}
		return false
	}

	for _, rv := range records {
		record, isDict := rv.(pyx.Dict)
		if !isDict || pyx.PtQTruthy(pyx.DictGetOr(record, "isSidechain", nil)) {
			continue
		}
		recType := pyx.DictGetOr(record, "type", nil)

		if recType == "user" {
			text := redact(taskUserText(e, record))
			if pyx.StripSpace(text) != "" {
				lastUser = pyx.StripSpace(text)
				userTexts = append(userTexts, ptQTextSrc{lastUser, ptQCopyJSON(pyx.DictGetOr(record, "uuid", nil))})
				if len(userTexts) > 80 {
					userTexts = userTexts[1:]
				}
			}
			if msg, isObj := pyx.DictGetOr(record, "message", pyx.Dict{}).(pyx.Dict); isObj {
				if content, isList := pyx.DictGetOr(msg, "content", nil).([]any); isList {
					for _, b := range content {
						blk, isBlk := b.(pyx.Dict)
						if !isBlk || pyx.DictGetOr(blk, "type", nil) != "tool_result" {
							continue
						}
						id := pyx.Str(PtQOr(pyx.DictGetOr(blk, "tool_use_id", nil), ""))
						toolResults = append(toolResults, ptQToolResultObs{
							toolUseID: id,
							isError:   pyx.PtQTruthy(pyx.DictGetOr(blk, "is_error", nil)),
							text:      ptQResultExcerpt(redact(ptQToolResultTextOf(pyx.DictGetOr(blk, "content", nil)))),
						})
						if len(toolResults) > 200 {
							toolResults = toolResults[1:]
						}
					}
				}
			}
			if pyx.ReSearch(ptQQuestionRe(), text) != nil {
				snippet := pyx.StripSpace(pyx.RuneHead(text, 200))
				if snippet != "" && !hasStr(openQuestions, snippet) {
					openQuestions = append(openQuestions, snippet)
				}
			}
		}

		if recType == "assistant" {
			msg, isObj := pyx.DictGetOr(record, "message", pyx.Dict{}).(pyx.Dict)
			if !isObj {
				msg = pyx.Dict{}
			}
			assistantText := ""
			if content, isList := pyx.DictGetOr(msg, "content", []any{}).([]any); isList {
				for _, b := range content {
					block, isBlk := b.(pyx.Dict)
					if !isBlk {
						continue
					}
					switch pyx.DictGetOr(block, "type", nil) {
					case "text":
						txt := redact(ptQNeedStr(pyx.DictGetOr(block, "text", ""), "assistant text"))
						assistantText += txt + " "
						if pyx.ReSearch(ptQExtractDecisionRe(), txt) != nil {
							for _, sentence := range ptQSplitSentenceBreaks(txt) {
								if pyx.ReSearch(ptQExtractDecisionRe(), sentence) != nil {
									snippet := pyx.RuneHead(pyx.StripSpace(sentence), 200)
									if snippet != "" && !hasStr(decisions, snippet) {
										decisions = append(decisions, snippet)
									}
									break
								}
							}
						}
						if pyx.ReSearch(ptQQuestionRe(), txt) != nil {
							for _, sentence := range ptQSplitSentenceBreaks(txt) {
								s := pyx.StripSpace(sentence)
								if s != "" && (strings.Contains(s, "?") || pyx.ReSearch(ptQTodoFixmeRe(), s) != nil) {
									if c := pyx.RuneHead(s, 200); !hasStr(openQuestions, c) {
										openQuestions = append(openQuestions, c)
									}
									break
								}
							}
						}
					case "tool_use":
						toolName := pyx.DictGetOr(block, "name", "")
						inp := pyx.DictGetOr(block, "input", pyx.Dict{})
						if tuid := pyx.DictGetOr(block, "id", nil); pyx.PtQTruthy(tuid) {
							toolCalls = append(toolCalls, ptQToolCall{
								id:     pyx.Str(tuid),
								name:   pyx.Str(PtQOr(toolName, "")),
								target: pyx.RuneHead(redact(ptQToolCallTarget(inp)), 200),
							})
							if len(toolCalls) > 200 {
								toolCalls = toolCalls[1:]
							}
						}
						isAgentTool := toolName == "Task" || toolName == "Agent"
						if isAgentTool || toolName == "TodoWrite" {
							if _, isDict := inp.(pyx.Dict); !isDict {
								pyx.Fail("tool_use input that is not a dict (AttributeError in Python)")
							}
						}
						in, _ := inp.(pyx.Dict)
						switch toolName {
						case "Read", "Edit", "Write", "MultiEdit", "NotebookEdit":
							pth, _ := pyx.DictGetOr(in, "file_path", nil).(string)
							if pth == "" {
								pth, _ = pyx.DictGetOr(in, "notebook_path", nil).(string)
							}
							activeFiles, recentReads = noteFile(activeFiles, recentReads, pth, toolName != "Read")
							if strings.Contains(pth, "/docs/plans/") && strings.HasSuffix(pth, ".md") {
								activePlan = pth
							}
						}
						if isAgentTool {
							var agentType any
							if v, has := pyx.DictGet(in, "subagent_type"); has {
								agentType = v
							} else if v, has := pyx.DictGet(in, "description"); has {
								agentType = v
							} else {
								agentType = "unknown"
							}
							desc := pyx.RuneHead(redact(ptQNeedStr(pyx.DictGetOr(in, "description", ""), "agent description")), 100)
							agentState = append(agentState, []any{ptQCopyJSON(agentType), desc})
						}
						if toolName == "TodoWrite" {
							if tl, isList := pyx.DictGetOr(in, "todos", []any{}).([]any); isList {
								todos = []any{}
								todoList = nil
								for _, t := range tl {
									td, isTD := t.(pyx.Dict)
									if !isTD {
										continue
									}
									c := pyx.RuneHead(redact(ptQNeedStr(pyx.DictGetOr(td, "content", ""), "todo content")), 120)
									st := ptQCopyJSON(pyx.DictGetOr(td, "status", ""))
									todos = append(todos, []any{c, st})
									todoList = append(todoList, ptQTodo{c, st})
								}
							}
						}
					}
				}
			}

			if pyx.StripSpace(assistantText) != "" {
				lastAssistant = pyx.StripSpace(assistantText)
				assistTexts = append(assistTexts, ptQTextSrc{lastAssistant, ptQCopyJSON(pyx.DictGetOr(record, "uuid", nil))})
				if len(assistTexts) > 60 {
					assistTexts = assistTexts[1:]
				}
			}

			lower := pyx.PyLower(assistantText)
			if strings.Contains(lower, "error") || strings.Contains(lower, "failed") {
				recentErrors = append(recentErrors, pyx.StripSpace(pyx.RuneHead(assistantText, 300)))
			} else if len(recentErrors) > 0 {
				if strings.Contains(lower, "fix") || strings.Contains(lower, "instead") || strings.Contains(lower, "switched") {
					errorContext = append(errorContext, []any{pyx.RuneHead(recentErrors[len(recentErrors)-1], 200),
						pyx.StripSpace(pyx.RuneHead(assistantText, 200))})
					recentErrors = nil
				}
			}
		}
	}

	var objective pyx.Dict
	objText, objID, launchCwd, found := firstTaskUserMessage(e, path)
	if found {
		objective = pyx.Dict{{K: "text", V: redact(objText)}, {K: "source", V: pyx.Dict{{K: "kind", V: "user_message"}, {K: "id", V: objID}}}}
	}
	direction, constraints, dirOK := directionScan(e, path)
	refused = refused || !dirOK

	var changed []ptQChanged
	for _, f := range activeFiles[pyx.SliceTailStart(len(activeFiles), ptQMaxChanged):] {
		changed = append(changed, ptQChanged{f.([]any)[0].(string), "modified"})
	}
	taskState := ptQBuildTaskState(userTexts, assistTexts, toolCalls, toolResults, todoList, changed, objective)
	taskState = JsonObjSet(taskState, "current_direction", ptQListOrEmpty(direction))
	taskState = JsonObjSet(taskState, "user_constraints", ptQListOrEmpty(constraints))

	tail := func(l []any, n int64) []any {
		out := l[pyx.SliceTailStart(len(l), n):]
		if out == nil {
			return []any{}
		}
		return out
	}
	if todos == nil {
		todos = []any{}
	}
	if refused {
		return nil, false // the redactor refused a text: nothing is stored (fail closed)
	}
	return pyx.Dict{
		{K: "active_files", V: tail(activeFiles, maxFiles)},
		{K: "recent_reads", V: tail(recentReads, maxFiles)},
		{K: "decisions", V: tail(decisions, 10)},
		{K: "open_questions", V: tail(openQuestions, 5)},
		{K: "agent_state", V: tail(agentState, 10)},
		{K: "error_context", V: tail(errorContext, 5)},
		{K: "todos", V: todos},
		{K: "active_plan", V: activePlan},
		{K: "project_cwd", V: launchCwd},
		{K: "current_step", V: pyx.Dict{{K: "last_user", V: pyx.RuneHead(lastUser, 4000)}, {K: "last_assistant", V: pyx.RuneHead(lastAssistant, 500)}}},
		{K: "task_state", V: taskState},
	}, true
}

func ptQListOrEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}
