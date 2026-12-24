//go:build windows

package sessionstart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func ssRoutingTestCtx(t *testing.T) (c *settings.SsCtx, target string) {
	t.Helper()
	t.Setenv("PYTEST_CURRENT_TEST", "")
	t.Setenv("TOKEN_OPTIMIZER_ROUTING", "")
	dir := t.TempDir()
	root := filepath.Join(dir, "6.5.0")
	testkit.WriteFile(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"version":"6.5.0"}`)
	c = &settings.SsCtx{Plan: settings.HookPlan{Root: root}, Home: filepath.Join(dir, "claude"),
		Snap: filepath.Join(dir, "snap")}
	return c, filepath.Join(c.Home, "CLAUDE.md")
}

func ssRoutingNoFailure(t *testing.T, c *settings.SsCtx) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(c.Snap, ssRoutingFailure)); err == nil {
		t.Error("the failure marker was written")
	}
	if m := testkit.Glob(t, filepath.Join(c.Home, "*.tmp")); len(m) != 0 {
		t.Errorf("leftover temp files: %v", m)
	}
}

// CLAUDE.md saved by someone else between the plan and the write is planned
// again from what was saved, never overwritten with the old text.
func TestSsRoutingKeepsConcurrentEdit(t *testing.T) {
	t.Cleanup(func() { ssRoutingBeforeWrite = func() {} })
	for _, existed := range []bool{true, false} {
		c, target := ssRoutingTestCtx(t)
		if existed {
			testkit.WriteFile(t, target, "# mine\n")
		}
		p := ssRoutingPlanFor(c)
		testkit.WriteFile(t, target, "# mine\nnew rule\n")
		notices := p.commit(c)
		got, _ := testkit.ReadFile(t, target)
		if !strings.Contains(got, "new rule") || !strings.Contains(got, ssRoutingOpen) {
			t.Errorf("existed=%v: %q", existed, got)
		}
		if len(notices) == 0 || notices[0] != ssRoutingNotice {
			t.Errorf("existed=%v: notices %v", existed, notices)
		}
		ssRoutingNoFailure(t, c)
	}

	// It keeps changing: left for the next session.
	c, target := ssRoutingTestCtx(t)
	testkit.WriteFile(t, target, "# mine\n")
	saves := 0
	ssRoutingBeforeWrite = func() {
		saves++
		testkit.WriteFile(t, target, "# mine\n"+strings.Repeat("more\n", saves))
	}
	p := ssRoutingPlanFor(c)
	p.auditMarker = false
	if notices := p.commit(c); len(notices) != 0 {
		t.Errorf("notices %v", notices)
	}
	if got, _ := testkit.ReadFile(t, target); got != "# mine\nmore\nmore\n" || saves != 2 {
		t.Errorf("after %d saves: %q", saves, got)
	}
	ssRoutingNoFailure(t, c)
}

func TestSsRoutingKeepsLineEndingsAndBOM(t *testing.T) {
	for _, tc := range []struct {
		name, before string
		crlf         bool
	}{
		{"LF with BOM", "\ufeff# mine\nrule\n", false},
		{"CRLF", "# mine\r\nrule\r\n", true},
		{"mostly LF", "a\r\nb\nc\nd\n", false},
		{"new file", "", true},
	} {
		c, target := ssRoutingTestCtx(t)
		if tc.before != "" {
			testkit.WriteFile(t, target, tc.before)
		}
		ssRoutingPlanFor(c).commit(c)
		got, _ := testkit.ReadFile(t, target)
		lines, crlf := strings.Count(got, "\n"), strings.Count(got, "\r\n")
		if !strings.Contains(got, ssRoutingOpen) || (tc.crlf && crlf != lines) || (!tc.crlf && crlf != 0) {
			t.Errorf("%s: %d of %d lines CRLF: %q", tc.name, crlf, lines, got)
		}
		if strings.HasPrefix(tc.before, "\ufeff") != strings.HasPrefix(got, "\ufeff") {
			t.Errorf("%s: BOM changed: %q", tc.name, got)
		}
	}
}

// A block written by a newer version stays; an older one is replaced; the same
// text from any version is not rewritten.
func TestSsRoutingWriterVersion(t *testing.T) {
	c, target := ssRoutingTestCtx(t)
	ssRoutingPlanFor(c).commit(c)
	current, _ := testkit.ReadFile(t, target)
	if !strings.Contains(current, "<!-- writer 6.5.0 -->") {
		t.Fatalf("no writer line: %q", current)
	}
	block := func(writerLine string) string {
		return ssRoutingOpen + "\nother advice\n" + writerLine + ssRoutingClose + "\n"
	}
	for _, tc := range []struct {
		name, before string
		rewritten    bool
	}{
		{"newer writer", block("<!-- writer 6.10.0 -->\n"), false},
		{"older writer", block("<!-- writer 6.4.3 -->\n"), true},
		{"no writer", block(""), true},
		{"same text, older writer", strings.Replace(current, "writer 6.5.0", "writer 6.4.0", 1), false},
		{"same text, newer writer", strings.Replace(current, "writer 6.5.0", "writer 7.0.0", 1), false},
		{"same text, no writer", strings.Replace(current, "<!-- writer 6.5.0 -->\r\n", "", 1), false},
	} {
		testkit.WriteFile(t, target, tc.before)
		p := ssRoutingPlanFor(c)
		p.commit(c)
		got, _ := testkit.ReadFile(t, target)
		if (got != tc.before) != tc.rewritten {
			t.Errorf("%s: rewritten=%v (%s): %q", tc.name, got != tc.before, p.action, got)
		}
	}
}
