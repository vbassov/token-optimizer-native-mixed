package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func ptLogLines(t *testing.T, paths ...string) []string {
	t.Helper()
	var out []string
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, ln := range strings.Split(string(data), "\n") {
			if ln != "" {
				out = append(out, ln)
			}
		}
	}
	return out
}

// A log rotates to .1 once it reaches its cap; the older .1 goes; every line
// written since the last-but-one rotation is in one of the two files, whole.
func TestPtAppendLogRotates(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.jsonl")
	line := strings.Repeat("a", 91) // 100 bytes with the counter and the newline
	for i := range 25 {
		if err := PtAppendLog(p, []byte(fmt.Sprintf("%s%08d\n", line, i)), 0o600, 1000); err != nil {
			t.Fatal(err)
		}
	}
	// 25 lines of 100 B with a 1000 B cap: rotations before lines 10 and 20.
	cur, old := ptLogLines(t, p), ptLogLines(t, p+".1")
	if len(cur) != 5 || len(old) != 10 {
		t.Fatalf("current %d lines, .1 %d lines; want 5 and 10", len(cur), len(old))
	}
	for i, ln := range append(old, cur...) {
		if want := fmt.Sprintf("%s%08d", line, 10+i); ln != want {
			t.Fatalf("line %d = %q, want %q", i, ln, want)
		}
	}
	if PtRotateLog(p, 0) || PtRotateLog(p, 1<<20) {
		t.Error("rotated with no cap, or under the cap")
	}
	if PtRotateLog(filepath.Join(t.TempDir(), "missing"), 1) {
		t.Error("rotated a missing file")
	}
}

// Writers appending while the log rotates lose no line: each is in the log or
// in .1, once and whole.
func TestPtAppendLogConcurrentNoLoss(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.jsonl")
	const writers, each = 4, 50
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				// 1400 bytes in all, a 1000-byte cap: one rotation, and no line
				// may fail to open or land.
				if err := PtAppendLog(p, []byte(fmt.Sprintf("w%d-%03d\n", w, i)), 0o600, 1000); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	seen := map[string]int{}
	for _, ln := range ptLogLines(t, p, p+".1") {
		seen[ln]++
	}
	for w := range writers {
		for i := range each {
			if k := fmt.Sprintf("w%d-%03d", w, i); seen[k] != 1 {
				t.Errorf("%s seen %d times", k, seen[k])
			}
		}
	}
}

// A log another program holds open without sharing delete is not rotated
// then, and the append still lands.
func TestPtAppendLogHeldOpen(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.log")
	if err := os.WriteFile(p, []byte(strings.Repeat("x", 100)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p) // Go's os.Open does not share delete on Windows
	if err != nil {
		t.Fatal(err)
	}
	if err := PtAppendLog(p, []byte("y\n"), 0o600, 10); err != nil {
		t.Fatal(err)
	}
	f.Close()
	lines := ptLogLines(t, p, p+".1")
	if len(lines) != 2 || lines[len(lines)-1] != "y" {
		t.Errorf("lines %q", lines)
	}
}
