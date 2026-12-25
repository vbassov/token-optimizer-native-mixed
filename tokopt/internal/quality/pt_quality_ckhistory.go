package quality

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ckHistory is the task list and the edited files of a whole session. The rest
// of a checkpoint describes the last records of the transcript; a task or an
// edit counts however long ago it was. Each checkpoint saves the history with
// the transcript offset it covers, and the next one goes on from there.
type ckHistory struct {
	tasks  ckTasks
	files  []any // [path, "modified", ""], latest last
	offset int64 // the end of the last complete line read
}

// ckHistoryMax bounds the read of one checkpoint: hooks wait for it.
const ckHistoryMax = 700 * time.Millisecond

var ckHistoryTools = [][]byte{[]byte(`"Edit"`), []byte(`"Write"`), []byte(`"MultiEdit"`), []byte(`"NotebookEdit"`),
	[]byte(`"TaskCreate"`), []byte(`"TaskUpdate"`), []byte(`"TodoWrite"`)}

// ckHistoryOf is the history a checkpoint's sidecar saved (empty without one).
func ckHistoryOf(sidecar pyx.Dict) *ckHistory {
	h := &ckHistory{}
	for _, f := range ptQOrList(pyx.DictGetOr(sidecar, "modified_files", nil)) {
		if d, isDict := f.(pyx.Dict); isDict {
			path, _ := pyx.DictGetOr(d, "path", nil).(string)
			h.files, _ = noteFile(h.files, nil, path, true)
		}
	}
	saved, _ := pyx.DictGetOr(sidecar, "history", nil).(pyx.Dict)
	offset, isInt := ptQBigOf(pyx.DictGetOr(saved, "offset", nil))
	if !isInt || !offset.IsInt64() || offset.Sign() <= 0 {
		return h
	}
	h.offset = offset.Int64()
	for _, t := range ptQOrList(pyx.DictGetOr(saved, "tasks", nil)) {
		d, _ := t.(pyx.Dict)
		str := func(key string) string {
			s, _ := pyx.DictGetOr(d, key, nil).(string)
			return s
		}
		todo := ptQTodo{str("text"), pyx.DictGetOr(d, "status", nil)}
		if todo.content == "" {
			continue
		}
		if str("id") == "" && str("call") == "" {
			h.tasks.todos = append(h.tasks.todos, todo)
		} else {
			h.tasks.tasks = append(h.tasks.tasks, ckTask{id: str("id"), call: str("call"), ptQTodo: todo})
		}
	}
	return h
}

// value is what the sidecar saves; nil when the transcript was not read.
func (h *ckHistory) value() any {
	if h.offset == 0 {
		return nil
	}
	tasks := []any{}
	for _, t := range h.tasks.todos {
		tasks = append(tasks, pyx.Dict{{K: "text", V: t.content}, {K: "status", V: t.status}})
	}
	for _, t := range h.tasks.tasks {
		tasks = append(tasks, pyx.Dict{{K: "id", V: t.id}, {K: "call", V: t.call}, {K: "text", V: t.content}, {K: "status", V: t.status}})
	}
	return pyx.Dict{{K: "offset", V: h.offset}, {K: "tasks", V: tasks}}
}

// record applies the task and edit calls of one transcript record, and the
// results that name new tasks.
func (h *ckHistory) record(rec pyx.Dict, redact func(string) string) {
	if pyx.PtQTruthy(pyx.DictGetOr(rec, "isSidechain", nil)) {
		return
	}
	msg, _ := pyx.DictGetOr(rec, "message", nil).(pyx.Dict)
	content, _ := pyx.DictGetOr(msg, "content", nil).([]any)
	for _, b := range content {
		block, isDict := b.(pyx.Dict)
		if !isDict {
			continue
		}
		str := func(d pyx.Dict, key string) string {
			s, _ := pyx.DictGetOr(d, key, nil).(string)
			return s
		}
		switch pyx.DictGetOr(block, "type", nil) {
		case "tool_result":
			h.tasks.result(str(block, "tool_use_id"), pyx.PtQTruthy(pyx.DictGetOr(block, "is_error", nil)),
				ptQToolResultTextOf(pyx.DictGetOr(block, "content", nil)))
		case "tool_use":
			in, _ := pyx.DictGetOr(block, "input", nil).(pyx.Dict)
			switch name := str(block, "name"); name {
			case "Edit", "Write", "MultiEdit", "NotebookEdit":
				path := str(in, "file_path")
				if path == "" {
					path = str(in, "notebook_path")
				}
				h.files, _ = noteFile(h.files, nil, path, true)
			default:
				h.tasks.call(name, in, str(block, "id"), redact)
			}
		}
	}
}

// matters says whether a line can hold something record uses, without
// decoding it.
func (h *ckHistory) matters(line []byte) bool {
	if bytes.Contains(line, []byte(`"tool_use"`)) {
		for _, tool := range ckHistoryTools {
			if bytes.Contains(line, tool) {
				return true
			}
		}
	}
	for _, t := range h.tasks.tasks {
		if t.id == "" && t.call != "" && bytes.Contains(line, []byte(t.call)) {
			return true
		}
	}
	return false
}

// scan reads the transcript from the saved offset to its end. false: it could
// not, or not in time. The task list is then empty, because a task finished in
// the part not read would come back as open; the known files stay.
func (h *ckHistory) scan(path string, redact func(string) string, until time.Time) bool {
	fail := func() bool {
		h.tasks, h.offset = ckTasks{}, 0
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return fail()
	}
	defer f.Close()
	if h.offset > 0 {
		before := make([]byte, 1)
		if _, err := f.ReadAt(before, h.offset-1); err != nil || before[0] != '\n' {
			fail() // another file than the one it was saved for
		}
	}
	if _, err := f.Seek(h.offset, io.SeekStart); err != nil {
		return fail()
	}
	r := bufio.NewReaderSize(f, 1<<20)
	var line []byte
	for {
		if time.Now().After(until) {
			return fail()
		}
		line = line[:0]
		part, err := r.ReadSlice('\n')
		for ; err == bufio.ErrBufferFull; part, err = r.ReadSlice('\n') {
			line = append(line, part...)
		}
		if len(line) > 0 {
			part = append(line, part...)
			line = part
		}
		if err != nil && err != io.EOF {
			return fail()
		}
		if len(part) <= ptQMaxJSONLChars && h.matters(part) {
			if v, isJSON := ptQLineRecord(part, false); isJSON {
				if rec, isDict := v.(pyx.Dict); isDict {
					h.record(rec, redact)
				}
			}
		}
		if err == io.EOF {
			return true // a last line without its end is read again next time
		}
		h.offset += int64(len(part))
	}
}
