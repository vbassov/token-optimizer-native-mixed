//go:build !windows

package main

// computeParentWatch: only the deadline and stdout errors apply here.
func computeParentWatch() func() bool { return nil }
