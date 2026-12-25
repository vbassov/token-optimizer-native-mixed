package checkpoint

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

const (
	ckSidA = "aaaaaaaa-1111-4222-8333-000000000001"
	ckSidB = "bbbbbbbb-1111-4222-8333-000000000002"
	ckSidN = "cccccccc-1111-4222-8333-000000000003"
)

// ckContext is a SessionStart context in an empty home.
func ckContext(t *testing.T) *settings.SsCtx {
	t.Helper()
	home, claude := testkit.Isolate(t, &platform.PluginRoot)
	t.Setenv("CLAUDE_PROJECT_DIR", "")
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		t.Fatal("no environment")
	}
	return &settings.SsCtx{In: map[string]any{}, Now: e.Now, Home: claude, Snap: filepath.Join(home, "snap"), Env: e}
}

// ckCapture saves a session's transcript rows and its checkpoint, and returns
// the checkpoint's path. Each row is a role and a content value.
func ckCapture(t *testing.T, e *platform.Env, sid, cwd string, rows ...[2]any) string {
	t.Helper()
	var b strings.Builder
	at := time.Now().Add(-time.Hour)
	for i, r := range rows {
		line, err := json.Marshal(map[string]any{"type": r[0], "uuid": sid[:4] + "-" + pyx.Itoa64(int64(i)), "cwd": cwd,
			"timestamp": at.Add(time.Duration(i) * time.Second).UTC().Format("2006-01-02T15:04:05.000Z"),
			"message":   map[string]any{"role": r[0], "content": r[1]}})
		if err != nil {
			t.Fatal(err)
		}
		b.Write(append(line, '\n'))
	}
	path := filepath.Join(e.ClaudeDir, "projects", "C--proj", sid+".jsonl")
	testkit.WriteFile(t, path, b.String())
	cp := quality.CompactCapture(e, quality.PtQCaptureArgs{Transcript: path, SessionID: sid, Trigger: "auto", ParseCold: true}, false)
	if cp == "" {
		t.Fatal("no checkpoint captured")
	}
	return cp
}

func ckUse(id, tool string, input map[string]any) [2]any {
	return [2]any{"assistant", []any{map[string]any{"type": "tool_use", "id": id, "name": tool, "input": input}}}
}

// A session start says nothing and flags only a checkpoint of its own
// project: reading a file of this project from another one is not enough.
func TestSessionStartKeepsToItsProject(t *testing.T) {
	c := ckContext(t)
	here, other := t.TempDir(), t.TempDir()
	c.Env.Cwd = here
	c.In = map[string]any{"session_id": ckSidN, "source": "startup"}
	flag := filepath.Join(c.Env.CacheDir, "resumable-"+ckSidN+".json")

	ckCapture(t, c.Env, ckSidA, other, [2]any{"user", "Fix the parser of the other project"},
		ckUse("a1", "Read", map[string]any{"file_path": filepath.Join(here, "shared.go")}))
	ssNewSessionStep(c)
	if _, found := testkit.ReadFile(t, flag); found {
		t.Error("another project's checkpoint was flagged")
	}
	if got := SsProjectPointer(c); got != "" {
		t.Errorf("continue-last named another project's checkpoint: %s", got)
	}

	own := ckCapture(t, c.Env, ckSidB, here, [2]any{"user", "Fix the lexer here"})
	ssNewSessionStep(c)
	if got := pyx.DictGetOr(testkit.Parse(t, testkit.MustRead(t, flag)), "checkpoint", nil); filepath.Base(got.(string)) != filepath.Base(own) {
		t.Errorf("flagged %v, want %s", got, own)
	}
	if got := SsProjectPointer(c); !strings.Contains(got, filepath.Base(own)) {
		t.Errorf("continue-last = %q, want %s", got, own)
	}
	if got := c.Out.String(); got != "" {
		t.Errorf("the session start printed %q", got)
	}
}

// Checkpoints saved without a launch directory are placed by their edits, and
// by their reads only when nothing was edited.
func TestInProject(t *testing.T) {
	mod := func(p string) []any { return []any{pyx.Dict{{K: "path", V: p}}} }
	for _, c := range []struct {
		name string
		side pyx.Dict
		want bool
	}{
		{"no sidecar", nil, false},
		{"edit here", pyx.Dict{{K: "modified_files", V: mod(`C:\Work\App\a.go`)}}, true},
		{"edit elsewhere, read here", pyx.Dict{{K: "modified_files", V: mod(`C:\work\other\a.go`)}, {K: "recent_reads", V: []any{`C:\work\app\b.go`}}}, false},
		{"only a read here", pyx.Dict{{K: "recent_reads", V: []any{"c:/work/app/b.go"}}}, true},
		{"sibling with the same prefix", pyx.Dict{{K: "modified_files", V: mod(`C:\work\app2\a.go`)}}, false},
		{"launched here", pyx.Dict{{K: "project_cwd", V: `C:\work\app\`}}, true},
		{"launched elsewhere", pyx.Dict{{K: "project_cwd", V: `C:\work\other`}, {K: "modified_files", V: mod(`C:\work\app\a.go`)}}, false},
		{"launched above, edited here", pyx.Dict{{K: "project_cwd", V: `C:\work`}, {K: "modified_files", V: mod(`C:\work\app\a.go`)}}, true},
		{"launched above, edited elsewhere", pyx.Dict{{K: "project_cwd", V: `C:\work`}, {K: "modified_files", V: mod(`C:\work\other\a.go`)}}, false},
	} {
		if got := UpsInProject(c.side, `C:\work\app`); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
