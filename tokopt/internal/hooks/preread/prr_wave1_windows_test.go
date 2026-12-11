package preread

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
)

func prrW1File(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// A file that is not UTF-8 is read like errors="replace", not handed off.
func TestPtTextReadReplacesInvalidUTF8(t *testing.T) {
	p := prrW1File(t, "a.py", "a\xffb\r\n")
	if got, _, ok := posttool.PtTextRead(p); !ok || got != "a�b\n" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := prrSummarizeFile(p, prrNewRelatedBudget()); !ok {
		t.Fatal("periphery summary of a non-UTF-8 file")
	}
}

// A damaged compaction cursor starts the scan over.
func TestPrrScanCompactionResetsDamagedCursor(t *testing.T) {
	p := prrW1File(t, "t.jsonl", `{"type":"system","subtype":"compact_boundary","uuid":"u1"}`+"\n")
	cursor, found, ok := checkpoint.PrrScanCompaction(`{"paths":{"x":1.5}}`, true, p)
	if !ok || !found || !strings.Contains(cursor, "u:u1") {
		t.Fatalf("got %q %v %v", cursor, found, ok)
	}
}

// The big-file preview plans a read whose call also resets the ledger.
func TestPrrPlanBigAfterReset(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	p := prrW1File(t, "a.log", "x\n")
	job := &checkpoint.PrrJob{Snap: t.TempDir(), Sid: "s1", Reset: &checkpoint.PrrResetPlan{Full: true}}
	if !prrPlanBig(job, &checkpoint.PrrEntry{}, "warn", false, p, 0, 0, 2, nil, nil) || job.Big == nil {
		t.Fatalf("hand-off: %q", codemap.PrrWhy)
	}
}

// A missing file resolves whatever its name; the edit refresh still plans.
func TestPrrResolveMissingAndRefreshGone(t *testing.T) {
	t.Setenv("USERPROFILE", t.TempDir())
	p := filepath.Join(t.TempDir(), "has space é.go")
	if got, ok := posttool.PrrResolveMissing(p); !ok || !strings.HasSuffix(got, `\has space é.go`) {
		t.Fatalf("resolve: %q %v", got, ok)
	}
	if _, ok := posttool.PrrResolveMissing(p + "."); ok {
		t.Fatal("a trailing dot must not be judged")
	}
	if job, ok := posttool.PtRefreshPlan(p); !ok || job == nil {
		t.Fatal("refresh plan of a vanished file")
	}
}

// Paths differing only in case are the same file, as for PureWindowsPath.
func TestPrrPeripheryCaseOnlyDifferenceIsTheTarget(t *testing.T) {
	p := prrW1File(t, "a.py", "x = 1\n")
	eligible, ok := prrPeripheryEligible(p, p, strings.ToUpper(p), p)
	if eligible || !ok {
		t.Fatalf("got %v %v", eligible, ok)
	}
}
