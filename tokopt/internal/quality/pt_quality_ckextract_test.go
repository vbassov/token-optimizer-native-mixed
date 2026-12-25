package quality

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ckState writes the rows as a transcript and extracts its session state.
func ckState(t *testing.T, rows ...string) pyx.Dict {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, ok := extractSessionState(ptQMemoEnv(t, nil), path, nil)
	if !ok {
		t.Fatal("extractSessionState: not ok")
	}
	return state
}

var ckCalls int

// ckCall is an assistant row with one tool call.
func ckCall(tool, input string) string {
	ckCalls++
	return `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"c` + strconv.Itoa(ckCalls) +
		`","name":"` + tool + `","input":` + input + `}]}}`
}

func ckList(t *testing.T, state pyx.Dict, key string) string {
	t.Helper()
	var out []string
	for _, v := range ptQOrList(pyx.DictGetOr(state, key, nil)) {
		if row, isRow := v.([]any); isRow {
			v = row[0]
		}
		out = append(out, v.(string))
	}
	return strings.Join(out, " ")
}

// Every tool that changes a file lists it as modified, whether or not the
// file was read first; a file that was only read stays under the reads.
func TestCheckpointListsEditedFiles(t *testing.T) {
	state := ckState(t,
		ckCall("Read", `{"file_path":"C:\\r\\edit.go"}`),
		ckCall("Read", `{"file_path":"C:\\r\\only.go"}`),
		ckCall("Edit", `{"file_path":"c:/r/edit.go"}`),
		ckCall("Write", `{"file_path":"w.go"}`),
		ckCall("MultiEdit", `{"file_path":"m.go","edits":[]}`),
		ckCall("NotebookEdit", `{"notebook_path":"n.ipynb"}`),
		ckCall("Read", `{"file_path":"w.go"}`),
	)
	if got := ckList(t, state, "active_files"); got != "c:/r/edit.go w.go m.go n.ipynb" {
		t.Errorf("modified = %s", got)
	}
	if got := ckList(t, state, "recent_reads"); got != `C:\r\only.go` {
		t.Errorf("reads = %s", got)
	}
}

// Past the cap of 10 files the latest edits stay, and a file edited again
// counts as the latest.
func TestCheckpointKeepsLatestEdits(t *testing.T) {
	var rows []string
	for i := range 12 {
		rows = append(rows, ckCall("Edit", `{"file_path":"f`+strconv.Itoa(i)+`"}`))
	}
	rows = append(rows, ckCall("Edit", `{"file_path":"f0"}`))
	if got := ckList(t, ckState(t, rows...), "active_files"); got != "f3 f4 f5 f6 f7 f8 f9 f10 f11 f0" {
		t.Errorf("modified = %s", got)
	}
}

func ckRulesOf(t *testing.T, v any) string {
	t.Helper()
	var out []string
	for _, r := range ptQOrList(v) {
		out = append(out, pyx.DictGetOr(r.(pyx.Dict), "text", nil).(string))
	}
	return strings.Join(out, "\n")
}

// A task or an edit counts however long ago it was, and a finished or deleted
// task does not come back.
func TestCheckpointCoversTheWholeSession(t *testing.T) {
	result := func(id, text string) string {
		line, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": text}}}})
		return string(line)
	}
	create := func(n, subject string) []string {
		row := ckCall("TaskCreate", `{"subject":"`+subject+`"}`)
		return []string{row, result("c"+pyx.Itoa64(int64(ckCalls)), "Task #"+n+" created successfully: "+subject)}
	}
	filler := strings.Split(strings.TrimSpace(strings.Repeat(`{"type":"assistant","message":{"content":[{"type":"text","text":"Working."}]}}`+"\n", 600)), "\n")
	var early []string
	early = append(early, ckCall("Edit", `{"file_path":"old.go"}`))
	for i, s := range []string{"stays open", "is deleted", "is finished", "is finished early"} {
		early = append(early, create(pyx.Itoa64(int64(i+1)), s)...)
	}
	early = append(early, ckCall("TaskUpdate", `{"taskId":"4","status":"completed"}`),
		`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"tool_use","id":"side","name":"Edit","input":{"file_path":"side.go"}}]}}`)
	late := []string{ckCall("TaskUpdate", `{"taskId":"2","status":"deleted"}`), ckCall("TaskUpdate", `{"taskId":"3","status":"completed"}`),
		ckCall("Edit", `{"file_path":"new.go"}`)}

	path := filepath.Join(t.TempDir(), "s.jsonl")
	e := ptQMemoEnv(t, nil)
	save := func(rows []string, prev pyx.Dict) pyx.Dict {
		t.Helper()
		if err := os.WriteFile(path, []byte(strings.Join(rows, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		state, ok := extractSessionState(e, path, prev)
		if !ok {
			t.Fatal("extractSessionState: not ok")
		}
		return state
	}
	// sidecar is what the next checkpoint reads back from disk.
	sidecar := func(state pyx.Dict) pyx.Dict {
		var files []any
		for _, f := range ptQOrList(pyx.DictGetOr(state, "active_files", nil)) {
			files = append(files, pyx.Dict{{K: "path", V: f.([]any)[0]}})
		}
		v, err := pyx.Loads(pyx.Dumps(pyx.Dict{{K: "modified_files", V: files}, {K: "history", V: pyx.DictGetOr(state, "history", nil)}}, false, false))
		if err != nil {
			t.Fatal(err)
		}
		return v.(pyx.Dict)
	}
	check := func(name string, state pyx.Dict, wantTasks, wantFiles string) {
		t.Helper()
		var tasks []string
		for _, r := range ptQOrList(pyx.DictGetOr(state, "todos", nil)) {
			tasks = append(tasks, r.([]any)[0].(string)+": "+r.([]any)[1].(string))
		}
		if got := strings.Join(tasks, ", "); got != wantTasks {
			t.Errorf("%s: tasks = %s", name, got)
		}
		if got := ckList(t, state, "active_files"); got != wantFiles {
			t.Errorf("%s: files = %s", name, got)
		}
	}
	const openTasks = "stays open: pending, is deleted: pending, is finished: pending, is finished early: completed"
	const lastTasks = "stays open: pending, is finished: completed, is finished early: completed"
	middle := append(append([]string{}, early...), filler...)
	all := append(append(append([]string{}, middle...), late...), filler...)

	check("no earlier checkpoint", save(all, nil), lastTasks, "old.go new.go")
	first := save(middle, nil)
	check("first checkpoint", first, openTasks, "old.go")
	second := save(all, sidecar(first))
	check("second checkpoint", second, lastTasks, "old.go new.go")
	check("nothing new", save(all, sidecar(second)), lastTasks, "old.go new.go")
	check("a sidecar without a history", save(all, pyx.Dict{{K: "modified_files", V: []any{pyx.Dict{{K: "path", V: "old.go"}}}}}),
		lastTasks, "old.go new.go")
	check("another transcript", save(append([]string{ckCall("Edit", `{"file_path":"x.go"}`)}, filler...), sidecar(second)), "", "old.go new.go x.go")

	// The call from an earlier checkpoint gets its id in this one.
	half := append([]string{}, early[:2]...)
	pending := save(half, nil)
	check("id not known yet", pending, "stays open: pending", "old.go")
	check("id known later", save(append(append([]string{}, early[:3]...), ckCall("TaskUpdate", `{"taskId":"1","status":"completed"}`)), sidecar(pending)),
		"stays open: completed", "old.go")
}

// Of more failures than fit, the latest stay.
func TestDeadEndsKeepTheLatest(t *testing.T) {
	var rows []string
	for i := range 12 {
		rows = append(rows, ckCall("Bash", `{"command":"try `+pyx.Itoa64(int64(i))+`"}`),
			`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"c`+pyx.Itoa64(int64(ckCalls))+`","is_error":true,"content":"no"}]}}`)
	}
	task, _ := pyx.DictGetOr(ckState(t, rows...), "task_state", nil).(pyx.Dict)
	got := strings.ReplaceAll(ckRulesOf(t, pyx.DictGetOr(task, "dead_ends", nil)), "failed: Bash try ", "")
	if got != "4\n5\n6\n7\n8\n9\n10\n11" {
		t.Errorf("dead ends = %q", got)
	}
}
