//go:build windows

package analytics

import (
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Every emulated exception the apply lanes' `except Exception` catches must
// satisfy avCaught. When it did not (the package split exported AvClass but
// left the interface's method unexported), AvCatch caught nothing: a missing
// optional table in trends.db ended `apply-safe` with a hand-off instead of a
// skipped plan item, before apply-safe writes the user's settings.
var (
	_ avCaught = AvExc{}
	_ avCaught = dbcore.RunwayExc{}
	_ avCaught = dbcore.SvStoryExc{}
	_ avCaught = dbcore.SsStructRaise{}
)

func TestAvCatchCatchesEmulatedExceptions(t *testing.T) {
	for _, c := range []struct {
		name  string
		raise func()
		want  string
	}{
		{"AvRaise", func() { AvRaise("OperationalError") }, "OperationalError"},
		{"RunwayExc", func() { panic(dbcore.RunwayExc{What: "x"}) }, "Exception"},
		{"SvStoryExc", func() { panic(dbcore.SvStoryExc{What: "x"}) }, "Exception"},
		{"SsStructRaise", func() { panic(dbcore.SsStructRaise{What: "KeyError: k"}) }, "KeyError"},
		{"returns", func() {}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := AvCatch(c.raise); got != c.want {
				t.Fatalf("AvCatch = %q, want %q", got, c.want)
			}
		})
	}
}

// A hand-off is not an exception: it goes on up through AvCatch.
func TestAvCatchLetsHandOffsThrough(t *testing.T) {
	saved := pyx.AvWhy
	defer func() {
		pyx.AvWhy = saved
		if _, ok := recover().(pyx.Unsure); !ok {
			t.Fatal("pyx.Fail did not reach the caller")
		}
	}()
	AvCatch(func() { pyx.Fail("hand-off") })
	t.Fatal("AvCatch returned after pyx.Fail")
}
