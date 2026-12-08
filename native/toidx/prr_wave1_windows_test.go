package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if got, _, ok := ptTextRead(p); !ok || got != "a�b\n" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := prrSummarizeFile(p); !ok {
		t.Fatal("periphery summary of a non-UTF-8 file")
	}
}

// A damaged compaction cursor starts the scan over.
func TestPrrScanCompactionResetsDamagedCursor(t *testing.T) {
	p := prrW1File(t, "t.jsonl", `{"type":"system","subtype":"compact_boundary","uuid":"u1"}`+"\n")
	cursor, found, ok := prrScanCompaction(`{"paths":{"x":1.5}}`, true, p)
	if !ok || !found || !strings.Contains(cursor, "u:u1") {
		t.Fatalf("got %q %v %v", cursor, found, ok)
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
