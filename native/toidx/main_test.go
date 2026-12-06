package main

import (
	"os"
	"strings"
	"testing"
)

// TestMain stops the test binary from running itself again. Code under test
// starts os.Executable() as a detached child ("codemap refresh ...", the flush
// worker); in a test that is this binary, which ignores the arguments and runs
// the whole suite, each copy spawning more (hundreds of processes, 10 GB).
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		os.Exit(0)
	}
	os.Exit(m.Run())
}
