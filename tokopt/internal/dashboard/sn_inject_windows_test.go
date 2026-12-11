//go:build windows

package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
)

const (
	snRoutingOpen  = "<!-- TOKEN_OPTIMIZER:MODEL_ROUTING -->"
	snRoutingClose = "<!-- /TOKEN_OPTIMIZER:MODEL_ROUTING -->"
)

// snLeftoverTmp fails when inject/remove left a "<stem>.<pid>.tmp" behind.
func snLeftoverTmp(t *testing.T, dir string) {
	t.Helper()
	if m := snGlob(t, filepath.Join(dir, "*.tmp")); len(m) != 0 {
		t.Errorf("leftover temp files: %v", m)
	}
}

func TestSnInjectBlockCreatesAndInsertsWithoutTouchingUserText(t *testing.T) {
	dir := t.TempDir()

	t.Run("new file", func(t *testing.T) {
		p := filepath.Join(dir, "new", "CLAUDE.md")
		snWrite(t, filepath.Join(dir, "new", "keep"), "") // the directory
		action, _ := cmdmisc.AvInjectBlock(p, "MODEL_ROUTING", "use haiku", false)
		if action != "inserted" {
			t.Errorf("action %q", action)
		}
		got, ok := snRead(t, p)
		if !ok || !strings.Contains(got, snRoutingOpen+"\r\nuse haiku\r\n") || !strings.Contains(got, snRoutingClose) {
			t.Errorf("new file: %q", got)
		}
	})

	t.Run("existing user text is kept above the block", func(t *testing.T) {
		p := filepath.Join(dir, "CLAUDE.md")
		user := "# My rules\n\nAlways be kind.\n\n\n"
		snWrite(t, p, user)
		action, diff := cmdmisc.AvInjectBlock(p, "MODEL_ROUTING", "use haiku", false)
		if action != "inserted" || !strings.HasPrefix(diff, "+++ ") {
			t.Errorf("action %q diff %q", action, diff)
		}
		got, _ := snRead(t, p)
		lines := strings.Join(snLines(got), "\n")
		if !strings.HasPrefix(lines, "# My rules\n\nAlways be kind.\n\n"+snRoutingOpen+"\nuse haiku\n") {
			t.Errorf("user text or placement changed: %q", got)
		}
		if strings.Count(got, snRoutingOpen) != 1 || strings.Count(got, snRoutingClose) != 1 {
			t.Errorf("block count: %q", got)
		}
		snLeftoverTmp(t, dir)
	})

	t.Run("dry run writes nothing", func(t *testing.T) {
		p := filepath.Join(dir, "dry.md")
		snWrite(t, p, "hello\n")
		action, _ := cmdmisc.AvInjectBlock(p, "COACH", "tip", true)
		if action != "inserted" {
			t.Errorf("action %q", action)
		}
		if got, _ := snRead(t, p); got != "hello\n" {
			t.Errorf("dry run changed the file: %q", got)
		}
		missing := filepath.Join(dir, "missing.md")
		cmdmisc.AvInjectBlock(missing, "COACH", "tip", true)
		if _, err := os.Stat(missing); !os.IsNotExist(err) {
			t.Error("dry run created a file")
		}
	})
}

func TestSnInjectBlockReplaceIsIdempotentAndScoped(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "CLAUDE.md")
	coach := "<!-- TOKEN_OPTIMIZER:COACH -->\ncoach text\n<!-- /TOKEN_OPTIMIZER:COACH -->"
	snWrite(t, p, "intro\n\n"+snRoutingOpen+"\nold routing\n"+snRoutingClose+"\n\n"+coach+"\n\noutro\n")

	action, diff := cmdmisc.AvInjectBlock(p, "MODEL_ROUTING", "new routing", false)
	if action != "replaced" || !strings.Contains(diff, "--- ") || !strings.Contains(diff, "old routing") {
		t.Errorf("action %q diff %q", action, diff)
	}
	got, _ := snRead(t, p)
	flat := strings.Join(snLines(got), "\n")
	if strings.Contains(flat, "old routing") || !strings.Contains(flat, "new routing") {
		t.Errorf("block not replaced: %q", got)
	}
	for _, keep := range []string{"intro\n\n" + snRoutingOpen, coach, "outro"} {
		if !strings.Contains(flat, keep) {
			t.Errorf("lost %q in %q", keep, got)
		}
	}
	if strings.Count(flat, snRoutingOpen) != 1 {
		t.Errorf("routing block duplicated: %q", got)
	}

	// the same content again: no second block, user text intact (the
	// timestamp line has minute resolution, so "unchanged" or "replaced")
	action, _ = cmdmisc.AvInjectBlock(p, "MODEL_ROUTING", "new routing", false)
	if action != "unchanged" && action != "replaced" {
		t.Errorf("second action %q", action)
	}
	again, _ := snRead(t, p)
	if strings.Count(again, snRoutingOpen) != 1 || !strings.Contains(again, "outro") || !strings.Contains(again, coach[:20]) {
		t.Errorf("second pass damaged the file: %q", again)
	}
	snLeftoverTmp(t, dir)
}

func TestSnRemoveBlock(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "CLAUDE.md")
	coach := "<!-- TOKEN_OPTIMIZER:COACH -->\ncoach\n<!-- /TOKEN_OPTIMIZER:COACH -->"
	snWrite(t, p, "intro\n\n\n"+snRoutingOpen+"\nrouting\n"+snRoutingClose+"\n\n\n\n"+coach+"\n\noutro\n")

	if !cmdmisc.McRemoveBlock(p, "MODEL_ROUTING") {
		t.Fatal("block not found")
	}
	got, _ := snRead(t, p)
	flat := strings.Join(snLines(got), "\n")
	if strings.Contains(flat, "MODEL_ROUTING") || strings.Contains(flat, "routing\n") {
		t.Errorf("block still there: %q", got)
	}
	if !strings.Contains(flat, "intro") || !strings.Contains(flat, "outro") || !strings.Contains(flat, coach) {
		t.Errorf("user text or the other block lost: %q", got)
	}
	if strings.Contains(strings.ReplaceAll(got, "\r\n", "\n"), "\n\n\n") {
		t.Errorf("blank-line runs not collapsed: %q", got)
	}

	// nothing to remove: false and the bytes are untouched
	before, _ := snRead(t, p)
	if cmdmisc.McRemoveBlock(p, "MODEL_ROUTING") {
		t.Error("removed a block twice")
	}
	if after, _ := snRead(t, p); after != before {
		t.Error("file rewritten although there was no block")
	}
	if cmdmisc.McRemoveBlock(filepath.Join(dir, "absent.md"), "COACH") {
		t.Error("removed a block from a file that does not exist")
	}
	snLeftoverTmp(t, dir)
}

// Removal reads every candidate file before it writes the first one.
func TestSnRemoveBlocksAcrossCandidates(t *testing.T) {
	c, _, _ := snSettingsCtx(t)
	cwd := t.TempDir()
	c.Env.Cwd = cwd
	a := filepath.Join(cwd, "CLAUDE.md")
	b := filepath.Join(cwd, ".claude", "CLAUDE.md")
	g := filepath.Join(c.Env.ClaudeDir, "CLAUDE.md")
	block := "<!-- TOKEN_OPTIMIZER:COACH -->\nx\n<!-- /TOKEN_OPTIMIZER:COACH -->"
	snWrite(t, a, "A\n"+block+"\n")
	snWrite(t, b, "B only\n")
	snWrite(t, g, "G\n"+block+"\n")
	var out strings.Builder
	if failed := cmdmisc.McRemoveBlocks(c, &out, "COACH"); failed {
		t.Fatal("removal failed")
	}
	for _, p := range []string{a, g} {
		if got, _ := snRead(t, p); strings.Contains(got, "TOKEN_OPTIMIZER") {
			t.Errorf("%s still has the block: %q", p, got)
		}
	}
	if got, _ := snRead(t, b); got != "B only\n" {
		t.Errorf("a file without the block was rewritten: %q", got)
	}
	if strings.Count(out.String(), "Removed COACH block from") != 2 {
		t.Errorf("report: %q", out.String())
	}
}
