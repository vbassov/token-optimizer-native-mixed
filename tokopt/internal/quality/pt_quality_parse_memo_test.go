package quality

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const ptQMemoFixture = `{"type":"user","timestamp":"2026-12-08T10:00:00Z","cwd":"C:/repo","message":{"role":"user","content":"start"}}
{"type":"assistant","timestamp":"2026-12-08T10:00:02Z","message":{"model":"claude-opus-4-5","content":[{"type":"text","text":"ok"}]}}
{"type":"system","subtype":"compact_boundary","uuid":"b1","timestamp":"2026-12-08T10:01:00Z","compactMetadata":{"trigger":"auto","preTokens":5000}}
{"type":"user","timestamp":"2026-12-08T10:01:05Z","message":{"role":"user","content":"please fix the parser in the repo now, it drops lines and we need it back today"}}
{"type":"assistant","timestamp":"2026-12-08T10:01:09Z","message":{"model":"claude-opus-4-5","stop_reason":"tool_use","usage":{"input_tokens":1200,"cache_read_input_tokens":300,"output_tokens":40},"content":[{"type":"text","text":"I decided to read the file first because the bug is there."},{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"C:/repo/a.go"}},{"type":"tool_use","id":"toolu_2","name":"Write","input":{"file_path":"C:/repo/b.go"}},{"type":"tool_use","id":"toolu_3","name":"Task","input":{"prompt":"look around"}}]}}
{"type":"user","timestamp":"2026-12-08T10:01:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"package a"},{"type":"tool_result","tool_use_id":"toolu_2","content":"error: failed"},{"type":"tool_result","tool_use_id":"toolu_3","content":"done"}]}}
{"type":"system","timestamp":"2026-12-08T10:01:11Z","message":"<system-reminder>keep going</system-reminder>"}
`

func ptQMemoEnv(t testing.TB, env map[string]string) *platform.Env {
	dir := t.TempDir()
	return &platform.Env{Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok }, ClaudeDir: dir,
		CacheDir: filepath.Join(dir, "token-optimizer"), Now: time.Now()}
}

// ptQAssertNoShared fails where a and b share a slice backing array, a map
// or a pointer target: a caller changing its copy must not reach the memo.
func ptQAssertNoShared(t *testing.T, a, b reflect.Value, path string) {
	t.Helper()
	if !a.IsValid() || !b.IsValid() {
		return
	}
	switch a.Kind() {
	case reflect.Pointer:
		if a.IsNil() || b.IsNil() {
			return
		}
		if a.Pointer() == b.Pointer() {
			t.Errorf("%s: pointer shared", path)
		}
		ptQAssertNoShared(t, a.Elem(), b.Elem(), path)
	case reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return
		}
		ptQAssertNoShared(t, a.Elem(), b.Elem(), path)
	case reflect.Slice:
		if a.Len() > 0 && b.Len() > 0 && a.Pointer() == b.Pointer() {
			t.Errorf("%s: slice shared", path)
		}
		for i := 0; i < min(a.Len(), b.Len()); i++ {
			ptQAssertNoShared(t, a.Index(i), b.Index(i), path+"[]")
		}
	case reflect.Map:
		if a.Len() > 0 && a.Pointer() == b.Pointer() {
			t.Errorf("%s: map shared", path)
		}
	case reflect.Struct:
		for i := 0; i < a.NumField(); i++ {
			ptQAssertNoShared(t, a.Field(i), b.Field(i), path+"."+a.Type().Field(i).Name)
		}
	}
}

// The full parse is memoized: a second call returns an equal result that
// shares nothing with the first, changes to a returned value never reach a
// later call, and a transcript that changed is parsed again.
func TestParseMemoReturnsPrivateCopies(t *testing.T) {
	ptQParseMemoReset()
	t.Cleanup(ptQParseMemoReset)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(ptQMemoFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	e := ptQMemoEnv(t, nil)

	first, reason := ParseJSONLForQualityRaw(e, path, nil)
	if first == nil || reason != "" {
		t.Fatalf("parse: %v %q", first, reason)
	}
	if first.QualityCheckpoint == nil || len(first.CompactionEvents) == 0 || len(first.Reads) == 0 ||
		len(first.Writes) == 0 || len(first.ToolResultMeta) == 0 || len(first.SystemReminders) == 0 ||
		len(first.AgentDispatches) == 0 || len(first.Decisions) == 0 || first.ContextTokens == nil ||
		first.Model == nil || first.FirstTS == nil || first.ModelContextWindow == nil {
		t.Fatalf("fixture does not fill every field: %+v", first)
	}
	if len(ptQParseMemo.entries) != 1 {
		t.Fatalf("memo entries = %d, want 1", len(ptQParseMemo.entries))
	}
	want := pyx.Dumps(first.QualityCheckpoint, false, false)

	second, _ := ParseJSONLForQualityRaw(e, path, nil)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("memo hit differs from the parse")
	}
	ptQAssertNoShared(t, reflect.ValueOf(first), reflect.ValueOf(second), "qd")
	ptQAssertNoShared(t, reflect.ValueOf(second), reflect.ValueOf(ptQParseMemo.entries[0].qd), "memo")

	// Change everything a caller could change on the first two results.
	for _, qd := range []*PtQualityData{first, second} {
		qd.Compactions = 99
		qd.Messages[0].TextLen = -1
		qd.Reads[0].Path = "X"
		qd.ToolResultMeta[0][0].V = "changed"
		qd.CompactionEvents[0][0].V = "changed"
		ck := qd.QualityCheckpoint.(pyx.Dict)
		ck[0].V = "changed"
		*qd.Model = "changed"
		qd.Messages = append(qd.Messages, ptQMessage{})
	}
	third, _ := ParseJSONLForQualityRaw(e, path, nil)
	ptQParseMemoReset()
	fresh, _ := ParseJSONLForQualityRaw(e, path, nil)
	if !reflect.DeepEqual(third, fresh) {
		t.Fatal("a caller's change reached the memo")
	}
	if got := pyx.Dumps(third.QualityCheckpoint, false, false); got != want {
		t.Fatalf("checkpoint after changes = %s, want %s", got, want)
	}

	// The transcript grew: parsed again.
	line := `{"type":"user","timestamp":"2026-12-08T10:02:00Z","message":{"role":"user","content":"and one more thing"}}` + "\n"
	if err := os.WriteFile(path, []byte(ptQMemoFixture+line), 0o600); err != nil {
		t.Fatal(err)
	}
	grown, _ := ParseJSONLForQualityRaw(e, path, nil)
	if len(grown.Messages) != len(fresh.Messages)+1 {
		t.Fatalf("grown transcript: %d messages, want %d", len(grown.Messages), len(fresh.Messages)+1)
	}

	// Same size and mtime, other content: parsed again.
	st, _ := os.Stat(path)
	swapped := strings.Replace(ptQMemoFixture+line, "10:02:00Z", "10:03:00Z", 1)
	if err := os.WriteFile(path, []byte(swapped), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	if again, _ := ParseJSONLForQualityRaw(e, path, nil); again == nil || *again.LastTS != *grown.LastTS+60 {
		t.Fatal("same-size rewrite served from the memo")
	}

	// Another environment (TZ, context size) is another entry; only two are kept.
	other := ptQMemoEnv(t, map[string]string{"TOKEN_OPTIMIZER_CONTEXT_SIZE": "500000"})
	if qd, _ := ParseJSONLForQualityRaw(other, path, nil); qd == nil || qd.ModelContextWindow == nil || *qd.ModelContextWindow != 500000 {
		t.Fatalf("context size from the environment not applied: %+v", qd)
	}
	tz := ptQMemoEnv(t, map[string]string{"TZ": "UTC"})
	ParseJSONLForQualityRaw(tz, path, nil)
	if n := len(ptQParseMemo.entries); n != ptQParseMemoKeep {
		t.Fatalf("memo entries = %d, want %d", n, ptQParseMemoKeep)
	}

	// A checkpointed parse is never stored.
	ptQParseMemoReset()
	ParseJSONLForQualityRaw(e, path, fresh.QualityCheckpoint)
	if n := len(ptQParseMemo.entries); n != 0 {
		t.Fatalf("checkpointed parse stored: %d entries", n)
	}
}
