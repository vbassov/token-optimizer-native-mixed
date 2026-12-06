//go:build windows

package main

import (
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// fdProbePython is the launcher's proof of life: the candidate itself must run
// a one-line program and print "ok" (a dead Store alias prints a banner and
// exits 0). Bounded at 3 s, no console window.
func fdProbePython(path string) bool {
	cmd := exec.Command(path, "-c", "import sys; sys.stdout.write('ok' if sys.version_info[0] >= 3 else '')")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := cmd.Output()
		done <- result{out, err}
	}()
	select {
	case r := <-done:
		return r.err == nil && strings.TrimSpace(string(r.out)) == "ok"
	case <-time.After(3 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return false
	}
}
