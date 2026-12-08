//go:build !windows

package main

import (
	"fmt"
	"os"
)

// runProcs is Windows-only: elsewhere daemon.py uses ps, which is fast.
func runProcs(args []string) int {
	fmt.Fprintln(os.Stderr, "tokopt procs: Windows only")
	return 2
}
