package posttool

import (
	"os"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func ptNoteJob(toolUseID string) *ptCompressJob {
	return &ptCompressJob{helped: true, candidate: "short pointer text", cleaned: strings.Repeat("noisy build line\n", 200),
		key: "0123456789abcdef", sid: "main-1", pattern: "git", toolUseID: toolUseID, hookSID: "main-1"}
}

// A compressed Bash output leaves a "bash_compress" note under the hook's
// session_id, with the archive key `tokopt expand` takes.
func TestBashCompressWritesToolNote(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	stdout := strings.Repeat("noisy build line\n", 200)
	out := ptNoteJob("toolu_bash1").run(&quality.PtRun{Snap: snap}, stdout, "", "", "main-1")
	if out == "" {
		t.Fatal("the compression did not land")
	}
	b, err := os.ReadFile(quality.ToolNotesPath(snap, "main-1"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"tool_use_id":"toolu_bash1"`, `"kind":"bash_compress"`, `"original":"0123456789abcdef"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("note %q lacks %s", s, want)
		}
	}
}

func TestBashCompressWithoutToolUseIDWritesNoNote(t *testing.T) {
	testkit.Isolate(t, &platform.PluginRoot)
	snap := os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
	stdout := strings.Repeat("noisy build line\n", 200)
	ptNoteJob("").run(&quality.PtRun{Snap: snap}, stdout, "", "", "main-1")
	if _, err := os.Stat(quality.ToolNotesPath(snap, "main-1")); err == nil {
		t.Fatal("a note was written without a tool_use_id")
	}
}
