package main

// Watchdog of "toidx compute". The only caller (native_compute._run) waits
// 900 s, then kills the process and drops its output; a caller that is
// itself killed (a hook or regen timeout) leaves the process behind with
// nobody to kill it or read what it prints. So the process stops by itself
// once nothing can use its output any more:
//
//   - past computeDeadline (after the caller's own timeout, so a caller that
//     still waits always times out first, as before);
//   - when the parent process is gone (compute_watch_windows.go);
//   - when a write to stdout fails (the reading end is closed).
//
// None of these changes a result anyone receives.

import (
	"fmt"
	"os"
	"time"
)

const (
	computeDeadline  = 960 * time.Second // native_compute._run: timeout=900
	computeWatchTick = 2 * time.Second
)

func startComputeWatchdog() {
	start := time.Now()
	parentGone := computeParentWatch()
	go func() {
		for {
			time.Sleep(computeWatchTick)
			if time.Since(start) > computeDeadline {
				computeAbort("deadline")
			}
			if parentGone != nil && parentGone() {
				computeAbort("parent gone")
			}
		}
	}()
}

// computeAbort ends the process: a non-zero exit, which the caller reads as
// "no results" (what its timeout gives too).
func computeAbort(why string) {
	fmt.Fprintln(os.Stderr, "tokopt compute: stopped:", why)
	os.Exit(1)
}
