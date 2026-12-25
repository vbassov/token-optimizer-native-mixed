package quality

import (
	"slices"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ckTasks is a session's task list as its transcript shows it: the last
// TodoWrite snapshot, or the tasks TaskCreate and TaskUpdate made. The texts
// are redacted.
type ckTasks struct {
	todos []ptQTodo
	tasks []ckTask
}

type ckTask struct {
	id   string // the host's id; "" until the result of the TaskCreate call names it
	call string // that call's id
	ptQTodo
}

var ckTaskCreatedRe = pyx.LazyRe(`Task #(\S+) created`)

const ckTaskTextMax = 120

// call records one task tool call.
func (l *ckTasks) call(tool any, in pyx.Dict, callID string, redact func(string) string) {
	text := func(d pyx.Dict, key string) string {
		s, _ := pyx.DictGetOr(d, key, nil).(string)
		return pyx.RuneHead(redact(s), ckTaskTextMax)
	}
	switch tool {
	case "TodoWrite":
		list, isList := pyx.DictGetOr(in, "todos", []any{}).([]any)
		if !isList {
			return
		}
		l.todos = nil
		for _, t := range list {
			if d, isDict := t.(pyx.Dict); isDict {
				l.todos = append(l.todos, ptQTodo{text(d, "content"), ptQCopyJSON(pyx.DictGetOr(d, "status", ""))})
			}
		}
	case "TaskCreate":
		subject := text(in, "subject")
		if subject == "" {
			subject = text(in, "description")
		}
		// A last line that had no end yet is read twice.
		known := callID != "" && slices.ContainsFunc(l.tasks, func(t ckTask) bool { return t.call == callID })
		if subject != "" && !known {
			l.tasks = append(l.tasks, ckTask{call: callID, ptQTodo: ptQTodo{subject, "pending"}})
		}
	case "TaskUpdate":
		raw := pyx.DictGetOr(in, "taskId", nil)
		if !pyx.PtQTruthy(raw) {
			return
		}
		id := pyx.Str(raw)
		status, _ := pyx.DictGetOr(in, "status", nil).(string)
		i := slices.IndexFunc(l.tasks, func(t ckTask) bool { return t.id == id })
		if status == "deleted" {
			if i >= 0 {
				l.tasks = slices.Delete(l.tasks, i, i+1)
			}
			return
		}
		if i < 0 { // created before the part of the transcript that was read
			i = len(l.tasks)
			name := pyx.RuneHead(redact("task #"+id), 40)
			l.tasks = append(l.tasks, ckTask{id: id, ptQTodo: ptQTodo{name + " (created earlier, see the task list)", "pending"}})
		}
		if subject := text(in, "subject"); subject != "" {
			l.tasks[i].content = subject
		}
		if status != "" {
			l.tasks[i].status = status
		}
	}
}

// result reads the id the host gave a new task; a failed call made none.
func (l *ckTasks) result(callID string, isError bool, text string) {
	i := slices.IndexFunc(l.tasks, func(t ckTask) bool { return t.id == "" && t.call == callID && callID != "" })
	if i < 0 {
		return
	}
	if isError {
		l.tasks = slices.Delete(l.tasks, i, i+1)
	} else if m := ckTaskCreatedRe().FindStringSubmatch(text); m != nil {
		l.tasks[i].id = m[1]
		// A list the host started over gives the number to another task.
		l.tasks = slices.DeleteFunc(l.tasks, func(t ckTask) bool { return t.id == m[1] && t.call != callID })
	}
}

func (l *ckTasks) items() []ptQTodo {
	out := slices.Clone(l.todos)
	for _, t := range l.tasks {
		out = append(out, t.ptQTodo)
	}
	return out
}

// TaskDone reports a status (lower case) that ends a task.
func TaskDone(status string) bool {
	return status == "completed" || status == "done" || status == "complete"
}
