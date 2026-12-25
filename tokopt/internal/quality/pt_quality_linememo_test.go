package quality

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Odd JSON shapes that reach the readers' results: a dict uuid, a dict
// subagent_type, a dict todo status, a dict agent model and timestamp.
const ptQLineMemoFixture = `{"type":"user","uuid":{"u":1},"timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"Please always run the tests before you commit. Fix the parser."}}
{"type":"assistant","uuid":"a1","timestamp":"2026-12-08T10:00:02Z","message":{"model":"claude-opus-4-5","usage":{"input_tokens":10},"content":[{"type":"text","text":"I decided to fix it because it fails."},{"type":"tool_use","id":"t1","name":"Task","input":{"subagent_type":{"k":["v"]},"description":"look","model":{"m":1}}},{"type":"tool_use","id":"t2","name":"TodoWrite","input":{"todos":[{"content":"fix","status":{"s":[1]}}]}},{"type":"tool_use","id":"t3","name":"Edit","input":{"file_path":"C:/r/a.go"}}]}}
{"type":"user","uuid":"u2","timestamp":{"t":[2]},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"done \ud83d"}]}}
{"type":"user","uuid":["u",3],"timestamp":"2026-12-08T10:00:09Z","message":{"role":"user","content":"Never push without asking. Now make the reader faster please."}}
`

// The line memo hands every reader the value a fresh decode gives, and a
// reader changing its result never reaches the memo or the next reader.
func TestLineMemoSharedValuesStayPrivate(t *testing.T) {
	ptQLineMemoReset()
	t.Cleanup(func() { ptQParseMemoOff.Store(false); ptQLineMemoReset() })
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(ptQLineMemoFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	e := ptQMemoEnv(t, nil)
	run := func() (string, string, string) {
		state, ok := extractSessionState(e, path, nil)
		if !ok {
			t.Fatal("extractSessionState: not ok")
		}
		dir, cons, ok := directionScan(e, path)
		if !ok {
			t.Fatal("directionScan: not ok")
		}
		tel := statusTelemetryRaw(e, path, nil)
		return pyx.Dumps(state, false, false), pyx.Dumps([]any{dir, cons}, false, false), pyx.Dumps(tel, false, false)
	}
	ptQParseMemoOff.Store(true) // no memo: the reference
	s0, d0, t0 := run()
	ptQParseMemoOff.Store(false)
	s1, d1, t1 := run() // fills the memo
	if len(ptQLineMemo.m) == 0 {
		t.Fatal("the tail readers stored nothing")
	}
	// Change every container the results hold.
	var scribble func(v any)
	scribble = func(v any) {
		switch x := v.(type) {
		case pyx.Dict:
			for i := range x {
				scribble(x[i].V)
				x[i].V = "changed"
			}
		case []any:
			for i := range x {
				scribble(x[i])
				x[i] = "changed"
			}
		}
	}
	state, _ := extractSessionState(e, path, nil)
	dir, cons, _ := directionScan(e, path)
	tel := statusTelemetryRaw(e, path, nil)
	scribble(state)
	scribble(dir)
	scribble(cons)
	scribble(tel)
	s2, d2, t2 := run()
	for _, c := range []struct{ name, ref, a, b string }{{"state", s0, s1, s2}, {"direction", d0, d1, d2}, {"telemetry", t0, t1, t2}} {
		if c.a != c.ref || c.b != c.ref {
			t.Errorf("%s differs:\n ref %s\n hit %s\n after changes %s", c.name, c.ref, c.a, c.b)
		}
	}
}
