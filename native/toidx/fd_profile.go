package main

// fd_profile.go: TOKEN_OPTIMIZER_HOOK_CPUPROFILE=<file> writes a pprof CPU
// profile of one hook run (as TOKEN_OPTIMIZER_DASHBOARD_CPUPROFILE does for a
// dashboard build). "{pid}" in the name is replaced by the process id, so
// hooks that run at the same time do not overwrite each other's profile. A
// hook that ends through its deadline (os.Exit) writes no profile.

import (
	"os"
	"runtime/pprof"
	"strconv"
	"strings"
)

// fdStartProfile starts the profile when the variable is set; the returned
// func stops it and closes the file. Any failure profiles nothing.
func fdStartProfile() func() {
	p := os.Getenv("TOKEN_OPTIMIZER_HOOK_CPUPROFILE")
	if p == "" {
		return func() {}
	}
	p = strings.ReplaceAll(p, "{pid}", strconv.Itoa(os.Getpid()))
	f, err := os.Create(p)
	if err != nil {
		return func() {}
	}
	if pprof.StartCPUProfile(f) != nil {
		_ = f.Close()
		return func() {}
	}
	return func() {
		pprof.StopCPUProfile()
		_ = f.Close()
	}
}
