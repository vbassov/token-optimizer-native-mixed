package posttool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func losslessHome(t *testing.T) string {
	t.Helper()
	home, _ := testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = filepath.Join(home, "plugin")
	testkit.WriteFile(t, platform.PluginExe(platform.PluginRoot), "") // the binary a pointer names
	return os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")
}

// bashShown is the stdout the model sees for a successful Bash call.
func bashShown(t *testing.T, command, stdout string) string {
	t.Helper()
	job, ok := ptBashPlan(map[string]any{"session_id": "sess-1", "tool_name": "Bash", "tool_use_id": "toolu_b",
		"tool_input": map[string]any{"command": command}, "tool_response": map[string]any{"stdout": stdout, "stderr": ""}})
	if !ok {
		t.Fatal("handed off")
	}
	out := job.run(&quality.PtRun{Snap: os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")})
	if out == "" {
		return stdout
	}
	var env struct {
		H struct {
			U struct {
				Stdout string `json:"stdout"`
			} `json:"updatedToolOutput"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatal(err)
	}
	return env.H.U.Stdout
}

func numbered(format string, n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, format+"\n", i+1)
	}
	return b.String()
}

func TestReviewDiffsPassWhole(t *testing.T) {
	losslessHome(t)
	t.Setenv("TOKEN_OPTIMIZER_LARGE_OUTPUT", "1")
	patch := "diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,300 +1,300 @@\n" + numbered("+added line %d of the change", 300)
	for command, out := range map[string]string{
		"git diff":                      patch,
		"git show HEAD":                 "commit 1\n\n    msg\n\n" + patch,
		"git diff --color=always":       "\x1b[1mdiff --git a/x.go b/x.go\x1b[m\n" + numbered("\x1b[32m+line %d\x1b[m", 300),
		"git log -p -3":                 "commit 1\n\n    msg\n\n" + patch,
		"npm run build && git diff":     "build ok\n" + patch,
		"git diff --name-only main":     numbered("src/dir/file%d.go", 200),
		"git diff | cat":                patch,
		"diff -r a b":                   numbered("< old line %d", 300),
		"gh pr diff 12":                 patch,
		"git --no-pager diff --stat -p": " x.go | 300 +++\n" + patch,
	} {
		if got := bashShown(t, command, out); got != out {
			t.Errorf("%s was shortened to %d of %d characters", command, len(got), len(out))
		}
	}
}

func TestUnknownOutputKeepsEveryDistinctLine(t *testing.T) {
	losslessHome(t)
	prose := numbered("row %d holds the answer to a different question", 200)
	if got := bashShown(t, "stat notes", prose); got != prose {
		t.Error("distinct lines of an unknown command were cut")
	}
	vis := VisRegex()
	folded := ptFoldRuns(vis, "first\n"+strings.Repeat("waiting for the server\n", 200)+"last")
	if want := "first\nwaiting for the server\n[repeat previous line 199 more times]\nlast"; folded != want {
		t.Errorf("folded = %q", folded)
	}
}

func TestBuildOutputKeepsDistinctLinesAndResult(t *testing.T) {
	losslessHome(t)
	steps := numbered("  CC      drivers/net/file%d.o", 300)
	out := numbered("Downloading part%d", 150) + numbered("setup %d", 25) + steps + "note: the odd line in the middle\n" + steps + numbered("teardown %d", 25) + "result: image is 4 MB\n"
	got := bashShown(t, "make -j8", out)
	if got == out {
		t.Fatal("the build steps were not shortened")
	}
	for _, want := range []string{"note: the odd line in the middle", "result: image is 4 MB", "build steps left out", "Full result archived"} {
		if !strings.Contains(got, want) {
			t.Errorf("the shortened build lacks %q", want)
		}
	}
	issues := numbered("#%d open question about the release", 200)
	if got := bashShown(t, "make issues", issues); got != issues {
		t.Error("numbered lines of a script were taken for BuildKit progress")
	}
}
