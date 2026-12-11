package quality

// pt_quality_ckextract.go: continuity._extract_session_state and its helpers
// (_iter_tail_lines, _tool_result_text, _tool_call_target,
// _first_task_user_message).
//
// The state is built as the same generic tree Python builds (pyx.JsonObj / []any,
// tuples as two- or three-element lists): compact_capture runs
// redact_credentials_deep over it before rendering and serialising, and both
// of those read the redacted tree.
//
// Anything Python would crash on (an Edit whose input is not a dict, a
// non-str path, text that is not a str) hands off: the caller then runs the
// Python checkpoint, which raises the same way it always did.

import (
	"bufio"
	"io"
	"os"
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
func ptQParseLine(line []byte) (any, bool) {
	v, err := (&pyx.SurMasker{}).Loads(pyx.CmDecodeUTF8Replace(line))
	return v, err == nil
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
			case pyx.JsonObj:
				if t, ok := pyx.PtQGet(blk, "text", nil).(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	if !pyx.PtQTruthy(content) {
		return ""
	}
	return pyx.PtQStr(content)
}

// ptQToolCallTarget is continuity._tool_call_target(name, inp).
func ptQToolCallTarget(inp any) string {
	d, ok := inp.(pyx.JsonObj)
	if !ok {
		return ""
	}
	if p := PtQOr(PtQOr(pyx.PtQGet(d, "file_path", nil), pyx.PtQGet(d, "path", nil)), ""); pyx.PtQTruthy(p) {
		return pyx.PtQStr(p)
	}
	if c := PtQOr(PtQOr(pyx.PtQGet(d, "command", nil), pyx.PtQGet(d, "cmd", nil)), ""); pyx.PtQTruthy(c) {
		return pyx.PtQStr(c)
	}
	return ""
}

// firstTaskUserMessage is continuity._first_task_user_message: the first
// user task text and its source id (id nil when missing).
func firstTaskUserMessage(e *platform.Env, path string) (text string, id any, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<16)
	total := 0
	for idx := 0; ; idx++ {
		if idx >= 400 || total > 8*1024*1024 {
			return "", nil, false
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
				pyx.PtQFail("transcript line over 64 MiB")
			}
		}
		if len(line) == 0 {
			return "", nil, false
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
		rec, isDict := v.(pyx.JsonObj)
		if !isDict || pyx.PtQGet(rec, "type", nil) != "user" || pyx.PtQTruthy(pyx.PtQGet(rec, "isSidechain", nil)) {
			continue
		}
		t := pyx.StripSpace(taskUserText(e, rec))
		if t == "" {
			continue
		}
		var mid any
		if m, ok := pyx.PtQGet(rec, "message", nil).(pyx.JsonObj); ok {
			mid = pyx.PtQGet(m, "id", nil)
		}
		return t, PtQOr(pyx.PtQGet(rec, "uuid", nil), mid), true
	}
}

func ptQSplitSentenceBreaks(s string) []string { return pyx.ReSplit(ptQSentenceBreakRe(), s) }

// ptQNeedStr is a value Python would pass to redact_credentials / slice as a
// str: anything else crashes there, so it hands off.
func ptQNeedStr(v any, what string) string {
	s, ok := v.(string)
	if !ok {
		pyx.PtQFail("non-str " + what)
	}
	return s
}

// ptQExtractSessionState is continuity._extract_session_state(path) with the
// default tail of 500 records. ok=false is Python's None.
func extractSessionState(e *platform.Env, path string) (state pyx.JsonObj, ok bool) {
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
		seenFiles     = map[string]bool{}
		recentErrors  []string
		fileCount     int64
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
		record, isDict := rv.(pyx.JsonObj)
		if !isDict || pyx.PtQTruthy(pyx.PtQGet(record, "isSidechain", nil)) {
			continue
		}
		recType := pyx.PtQGet(record, "type", nil)

		if recType == "user" {
			text := redact(taskUserText(e, record))
			if pyx.StripSpace(text) != "" {
				lastUser = pyx.StripSpace(text)
				userTexts = append(userTexts, ptQTextSrc{lastUser, pyx.PtQGet(record, "uuid", nil)})
				if len(userTexts) > 80 {
					userTexts = userTexts[1:]
				}
			}
			if msg, isObj := pyx.PtQGet(record, "message", pyx.JsonObj{}).(pyx.JsonObj); isObj {
				if content, isList := pyx.PtQGet(msg, "content", nil).([]any); isList {
					for _, b := range content {
						blk, isBlk := b.(pyx.JsonObj)
						if !isBlk || pyx.PtQGet(blk, "type", nil) != "tool_result" {
							continue
						}
						id := pyx.PtQStr(PtQOr(pyx.PtQGet(blk, "tool_use_id", nil), ""))
						toolResults = append(toolResults, ptQToolResultObs{
							toolUseID: id,
							isError:   pyx.PtQTruthy(pyx.PtQGet(blk, "is_error", nil)),
							text:      ptQResultExcerpt(redact(ptQToolResultTextOf(pyx.PtQGet(blk, "content", nil)))),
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
			msg, isObj := pyx.PtQGet(record, "message", pyx.JsonObj{}).(pyx.JsonObj)
			if !isObj {
				msg = pyx.JsonObj{}
			}
			assistantText := ""
			if content, isList := pyx.PtQGet(msg, "content", []any{}).([]any); isList {
				for _, b := range content {
					block, isBlk := b.(pyx.JsonObj)
					if !isBlk {
						continue
					}
					switch pyx.PtQGet(block, "type", nil) {
					case "text":
						txt := redact(ptQNeedStr(pyx.PtQGet(block, "text", ""), "assistant text"))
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
						toolName := pyx.PtQGet(block, "name", "")
						inp := pyx.PtQGet(block, "input", pyx.JsonObj{})
						if tuid := pyx.PtQGet(block, "id", nil); pyx.PtQTruthy(tuid) {
							toolCalls = append(toolCalls, ptQToolCall{
								id:     pyx.PtQStr(tuid),
								name:   pyx.PtQStr(PtQOr(toolName, "")),
								target: pyx.RuneHead(redact(ptQToolCallTarget(inp)), 200),
							})
							if len(toolCalls) > 200 {
								toolCalls = toolCalls[1:]
							}
						}
						isFileTool := toolName == "Edit" || toolName == "Write" || toolName == "Read"
						isAgentTool := toolName == "Task" || toolName == "Agent"
						if (isFileTool && fileCount < maxFiles) || isAgentTool || toolName == "TodoWrite" {
							if _, isDict := inp.(pyx.JsonObj); !isDict {
								pyx.PtQFail("tool_use input that is not a dict (AttributeError in Python)")
							}
						}
						in, _ := inp.(pyx.JsonObj)
						if isFileTool && fileCount < maxFiles {
							pathV := pyx.PtQGet(in, "file_path", "")
							if pyx.PtQTruthy(pathV) {
								pth := ptQNeedStr(pathV, "tool file_path (unhashable or non-str)")
								if !seenFiles[pth] {
									seenFiles[pth] = true
									action := "modified"
									if toolName == "Read" {
										action = "read"
									}
									lineRange := ""
									if off := pyx.PtQGet(in, "offset", nil); pyx.PtQTruthy(off) {
										lineRange = "line " + pyx.PtQStr(off)
										if lim := pyx.PtQGet(in, "limit", nil); pyx.PtQTruthy(lim) {
											offN, okO := pyx.PtQNumOf(off)
											limN, okL := pyx.PtQNumOf(lim)
											if !okO || !okL {
												pyx.PtQFail("offset + limit of non-numbers")
											}
											lineRange += "-" + pyx.AddN(offN, limN).Str()
										}
									}
									if action == "modified" {
										activeFiles = append(activeFiles, []any{pth, action, lineRange})
										fileCount++
									} else {
										recentReads = append(recentReads, pth)
									}
									if strings.Contains(pth, "/docs/plans/") && strings.HasSuffix(pth, ".md") {
										activePlan = pth
									}
								}
							}
						}
						if isAgentTool {
							var agentType any
							if v, has := pyx.JsonObjGet(in, "subagent_type"); has {
								agentType = v
							} else if v, has := pyx.JsonObjGet(in, "description"); has {
								agentType = v
							} else {
								agentType = "unknown"
							}
							desc := pyx.RuneHead(redact(ptQNeedStr(pyx.PtQGet(in, "description", ""), "agent description")), 100)
							agentState = append(agentState, []any{agentType, desc})
						}
						if toolName == "TodoWrite" {
							if tl, isList := pyx.PtQGet(in, "todos", []any{}).([]any); isList {
								todos = []any{}
								todoList = nil
								for _, t := range tl {
									td, isTD := t.(pyx.JsonObj)
									if !isTD {
										continue
									}
									c := pyx.RuneHead(redact(ptQNeedStr(pyx.PtQGet(td, "content", ""), "todo content")), 120)
									st := pyx.PtQGet(td, "status", "")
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
				assistTexts = append(assistTexts, ptQTextSrc{lastAssistant, pyx.PtQGet(record, "uuid", nil)})
				if len(assistTexts) > 60 {
					assistTexts = assistTexts[1:]
				}
			}

			lower := pyx.PtQPyLower(assistantText)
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

	var objective pyx.JsonObj
	if objText, objID, found := firstTaskUserMessage(e, path); found {
		objective = pyx.JsonObj{{K: "text", V: redact(objText)}, {K: "source", V: pyx.JsonObj{{K: "kind", V: "user_message"}, {K: "id", V: objID}}}}
	}
	direction, constraints, dirOK := directionScan(e, path)
	refused = refused || !dirOK

	var changed []ptQChanged
	for _, f := range activeFiles {
		fl := f.([]any)
		if fl[1] == "modified" {
			changed = append(changed, ptQChanged{fl[0].(string), "modified"})
		}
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
	return pyx.JsonObj{
		{K: "active_files", V: tail(activeFiles, maxFiles)},
		{K: "recent_reads", V: tail(recentReads, maxFiles)},
		{K: "decisions", V: tail(decisions, 10)},
		{K: "open_questions", V: tail(openQuestions, 5)},
		{K: "agent_state", V: tail(agentState, 10)},
		{K: "error_context", V: tail(errorContext, 5)},
		{K: "todos", V: todos},
		{K: "active_plan", V: activePlan},
		{K: "current_step", V: pyx.JsonObj{{K: "last_user", V: pyx.RuneHead(lastUser, 4000)}, {K: "last_assistant", V: pyx.RuneHead(lastAssistant, 500)}}},
		{K: "task_state", V: taskState},
	}, true
}

func ptQListOrEmpty(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}
