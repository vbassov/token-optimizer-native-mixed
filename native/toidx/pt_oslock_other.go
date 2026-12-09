//go:build !windows

package main

import "time"

// ptOSLock: the fork is Windows-only; elsewhere the lock file is never usable,
// so a caller keeps only its legacy guard.
type ptOSLock struct{}

func ptOSLockTake(path string, wait time.Duration) (l *ptOSLock, busy bool) { return nil, false }

func (l *ptOSLock) release() {}
