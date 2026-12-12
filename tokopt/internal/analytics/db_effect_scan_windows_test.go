//go:build windows

package analytics

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// The parallel evidence scan hands over the serial loop's scans, in its
// order, once each; a scan that hands off is raised in its turn, after the
// scans before it and before any after it.
func TestDbEffectScanOrdered(t *testing.T) {
	dir := t.TempDir()
	var paths []string
	for i := range 23 {
		var b strings.Builder
		for k := range i%5 + 1 {
			day := "2026-12-" + strconv.Itoa(10+k%3)
			text := "[Token Optimizer] note " + strings.Repeat("x", 40*(i+1)+k)
			b.WriteString(`{"type":"attachment","timestamp":"` + day + `T10:00:00Z","attachment":{"type":"hook_additional_context","content":["` + text + `"]}}` + "\n")
			b.WriteString(`{"type":"assistant","timestamp":"` + day + `T10:01:00Z","requestId":"req_` + strconv.Itoa(i) + "_" + strconv.Itoa(k) + `"}` + "\n")
		}
		p := filepath.Join(dir, "t"+strconv.Itoa(i)+".jsonl")
		if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	paths = append(paths, filepath.Join(dir, "missing.jsonl"))
	e := &store.ColEnv{T0: time.Now()}

	var got []int
	scans := map[int]*dbEffectScanOut{}
	dbEffectScanOrdered(e, paths, 1e9, func(i int, s *dbEffectScanOut) {
		got = append(got, i)
		scans[i] = s
	})
	if len(got) != len(paths) {
		t.Fatalf("handed over %d of %d", len(got), len(paths))
	}
	for i, p := range paths {
		if got[i] != i {
			t.Fatalf("order %v", got)
		}
		if want := dbEffectScan(p); !reflect.DeepEqual(scans[i], want) {
			t.Fatalf("%s: scan %+v, serial %+v", p, scans[i], want)
		}
	}
	if scans[len(paths)-1] != nil || scans[0] == nil || scans[0].injections == 0 {
		t.Fatalf("missing file %v, first %+v", scans[len(paths)-1], scans[0])
	}

	// A hand-off at index 7 (a NUL-led line): 0..6 handed over, then the panic.
	bad := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(bad, []byte("\x00[Token Optimizer \"attachment\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withBad := append(append(append([]string{}, paths[:7]...), bad), paths[7:]...)
	got = nil
	func() {
		defer func() {
			if _, ok := recover().(pyx.Unsure); !ok {
				t.Fatal("the hand-off was not raised")
			}
		}()
		dbEffectScanOrdered(e, withBad, 1e9, func(i int, _ *dbEffectScanOut) { got = append(got, i) })
	}()
	if !reflect.DeepEqual(got, []int{0, 1, 2, 3, 4, 5, 6}) {
		t.Fatalf("handed over before the hand-off: %v", got)
	}

	// A spent budget scans nothing.
	got = nil
	dbEffectScanOrdered(e, paths, -1, func(i int, _ *dbEffectScanOut) { got = append(got, i) })
	if len(got) != 0 {
		t.Fatalf("spent budget handed over %v", got)
	}
}
