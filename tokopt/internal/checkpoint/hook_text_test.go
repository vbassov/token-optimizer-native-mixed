package checkpoint

import (
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The hooks used to skip these inputs; now they get Python's str.lower() /
// str.casefold() / repr() answers.
func TestHookTextCaseRules(t *testing.T) {
	lower := []struct{ in, want string }{
		{"README.md", "readme.md"},
		{"İSTANBUL notes", "i̇stanbul notes"},          // U+0130 lowers to i + U+0307
		{"ΟΔΥΣΣΕΥΣ", "οδυσσευς"},                       // word-final capital sigma
		{"Fix the ΣΑΣ bug", "fix the σας bug"},         // final inside a sentence
		{"tool \xed\xa0\xbdOK", "tool \xed\xa0\xbdok"}, // invalid bytes kept as they are
		{"Σ\xffΣ", "σ\xffσ"},                           // a bad byte breaks the final-sigma context
		{"newer than CPython 3.12: \U0001E5D0X", "newer than cpython 3.12: \U0001E5D0x"},
	}
	for _, c := range lower {
		if got := pyx.HookLower(c.in); got != c.want {
			t.Errorf("hookLower(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	fold := []struct{ a, b string }{
		{`C:/Users/Straße/repo`, `c:/users/STRASSE/repo`},
		{`D:/Projekte/ÄRGER`, `d:/projekte/ärger`},
		{"C:/Kelvin/\u212A", "c:/kelvin/k"},
	}
	for _, c := range fold {
		if pyx.HookCasefold(c.a) != pyx.HookCasefold(c.b) {
			t.Errorf("casefold(%q) = %q, casefold(%q) = %q: want equal", c.a, pyx.HookCasefold(c.a), c.b, pyx.HookCasefold(c.b))
		}
	}
	for in, want := range map[string]string{"warnıng": "WARNING", "ﬆop": "STOP", "größe": "GRÖSSE", "fatal\xff": "FATAL\xff"} {
		if got := pyx.HookUpper(in); got != want {
			t.Errorf("hookUpper(%q) = %q, want %q", in, got, want)
		}
	}
	if got := pyx.HookCasefold("C:/x\xffY"); got != "c:/x\xffy" {
		t.Errorf("hookCasefold with a bad byte = %q", got)
	}
	if got := pyx.UpsRepr("C:\\tmp\\caf\xe9.txt"); got != `'C:\\tmp\\caf\udce9.txt'` {
		t.Errorf("upsRepr of a surrogateescape path = %s", got)
	}
}
