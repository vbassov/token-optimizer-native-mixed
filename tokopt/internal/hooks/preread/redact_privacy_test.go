package preread

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// Ported from upstream tests/test_path_privacy.py (302555b5). Secrets are
// assembled at runtime, as upstream does (push protection scans test files).

var (
	ppAWS     = "AKIA" + "Q7ZK3M9XW2PL5RTV"
	ppGH      = "ghp_" + "a1B2c3D4e5F6g7H8i9J0k1L2m3N4o5P6q7R8"
	ppURLPW   = "hunter2" + "pwQ9"
	ppSecrets = []string{ppAWS, ppGH, ppURLPW}
	ppPaths   = []string{"/Users/a/" + ppAWS + "/x.py", "/Users/a/" + ppGH + "/x.py", "/srv/https://bob:" + ppURLPW + "@host.io/x.py"}
	ppNormal  = "/Users/alex/proj/skills/password_reset/app.py"
)

func ppClean(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range ppSecrets {
		if strings.Contains(text, s) {
			t.Errorf("%s: credential leaked: %q", what, text)
		}
	}
}

func TestSafePathHidesCredentials(t *testing.T) {
	rdIsolateHome(t)
	for _, p := range ppPaths {
		got := redact.RdSafePath(p)
		ppClean(t, "safe_path", got)
		if got == redact.RdPathWithheld {
			t.Errorf("safe_path(%q) withheld; want a redacted copy", p)
		}
	}
	if got := redact.RdSafePath(ppNormal); got != ppNormal {
		t.Errorf("a normal path changed: %q", got)
	}
	shown := redact.RdShownList(ppPaths)
	if len(shown) != len(ppPaths) {
		t.Fatalf("shown_list kept %d of %d", len(shown), len(ppPaths))
	}
	for _, s := range shown {
		ppClean(t, "shown_list", s)
	}
	if got := redact.RdShownList(nil); got == nil || len(got) != 0 {
		t.Errorf("shown_list(nil) = %#v, want an empty list", got)
	}
}

func TestSafePathWithoutARedactorIsWithheld(t *testing.T) {
	rdIsolateHome(t)
	// A relative custom pattern path is a failed load: the redactor refuses.
	t.Setenv(redact.RdCustomEnv, "relative-patterns.json")
	if _, ok := redact.RdRedacted("/a/b.py"); ok {
		t.Fatal("redacted() succeeded with a failed custom pattern load")
	}
	if got := redact.RdSafePath("/a/b.py"); got != redact.RdPathWithheld {
		t.Errorf("safe_path = %q, want %q", got, redact.RdPathWithheld)
	}
	if got := redact.RdSafePath(ppPaths[1]); got != redact.RdPathWithheld {
		t.Errorf("safe_path = %q, want %q", got, redact.RdPathWithheld)
	}
}

// Ported from upstream tests/test_path_privacy_read_hint.py (4263a8eb,
// a62a5515): a hidden path is never offered as a Read argument, and a
// visible one is one quoted string whatever it holds.
func TestReadHintNeverOffersAHiddenPath(t *testing.T) {
	rdIsolateHome(t)
	for _, p := range []string{`C:\x\` + ppAWS + `\app.log`, `C:\x\` + ppGH + ".log"} {
		hint := redact.RdReadHint(p, 400)
		ppClean(t, "read_hint", hint)
		if strings.Contains(hint, "file_path=") || !strings.Contains(hint, "call Read on this file with offset=400, limit=200") {
			t.Errorf("hidden path hint: %q", hint)
		}
	}
	if got := redact.RdShownPlace(`C:\x\` + ppGH + ".map"); got != "this file" {
		t.Errorf("shown_place of a hidden name = %q", got)
	}
	if got := redact.RdShownPlace(`C:\x\app.js.map`); got != "app.js.map" {
		t.Errorf("shown_place = %q", got)
	}
	arg := regexp.MustCompile(`file_path=("(?:[^"\\]|\\.)*")`)
	for _, name := range []string{`say "hi".txt`, `C:\Users\dev\notes.txt`, "two\nlines.txt", `back\"quote.txt`} {
		hint := redact.RdReadHint(name, 400)
		args := arg.FindAllStringSubmatch(hint, -1)
		if len(args) != 2 || !strings.Contains(hint, "offset=400, limit=200") || strings.Count(hint, "\n") != 1 {
			t.Errorf("hint for %q: %q", name, hint)
			continue
		}
		for _, a := range args {
			var got string
			if err := json.Unmarshal([]byte(a[1]), &got); err != nil || got != name {
				t.Errorf("hint for %q quotes %s (%v)", name, a[1], err)
			}
		}
	}
}
