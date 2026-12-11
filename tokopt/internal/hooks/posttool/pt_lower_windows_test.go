package posttool

import (
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// A µ, Å or π must not stop the gates, the failure detector, intel or the
// glob matching.
func TestPtCaseGuardLetsMicroSignThrough(t *testing.T) {
	const s = "took 12 µs in Å, π"
	if r, handOff := ptReadOnlyErrorGate("grep -r x src", s, s, nil, false); r != "compress" || handOff {
		t.Fatalf("read-only gate: %q %v", r, handOff)
	}
	if hit, ok := ptLooksLikeFailure(ptThrashRegex(), "", "error: "+s, nil, false, false); !hit || !ok {
		t.Fatalf("failure detection: %v %v", hit, ok)
	}
	if hit, ok := PtFnmatch("mcp__µ__get", "mcp__*"); !hit || !ok {
		t.Fatalf("fnmatch: %v %v", hit, ok)
	}
	if ptIsDestructive("ls Å") {
		t.Fatal("ls with a non-ASCII argument is not destructive")
	}
}

// `cat ~/file` expands like os.path.expanduser; ~user stays unjudged.
func TestPtResolveBashPathTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	p, found, ok := platform.PtResolveBashPath("~/notes/a.txt", `C:\work`)
	if want := filepath.Join(home, "notes", "a.txt"); p != want || !found || !ok {
		t.Fatalf("got %q %v %v, want %q", p, found, ok, want)
	}
	if _, _, ok := platform.PtResolveBashPath("~other/a.txt", `C:\work`); ok {
		t.Fatal("~user must not be judged")
	}
}
