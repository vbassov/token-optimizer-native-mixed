package quality

import (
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
	state, ok := extractSessionState(ptQMemoEnv(t, nil), path)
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
