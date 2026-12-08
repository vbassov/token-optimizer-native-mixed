//go:build windows

package main

// mc_selfjob_windows.go: the detached cache jobs SessionStart starts as this
// binary. No runner waits for them, so a hand-off (exit 75) would drop the job:
// with --python-fallback the command runs the Python one itself, which inherits
// the lock token in the environment.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const mcPyFallbackFlag = "--python-fallback"

// mcSelfJob is the argv of a detached `toidx <args>` job.
func mcSelfJob(c *ssCtx, args ...string) []string {
	self, err := os.Executable()
	if err != nil {
		ptQFail("tokopt path for a detached job")
	}
	// Under `go test` the executable is the test binary: starting it would run
	// the whole suite again in the background.
	if name := strings.ToLower(filepath.Base(self)); strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		ptQFail("detached job from a test binary")
	}
	argv := append([]string{self}, args...)
	return append(argv, "--plugin-root", c.plan.root, "--python", c.interp, mcPyFallbackFlag)
}

// mcOrPython runs a command and, for a detached job, its Python original when
// the port hands off.
func mcOrPython(command string, args []string, run func([]string) int) int {
	i := slices.Index(args, mcPyFallbackFlag)
	if i < 0 {
		return run(args)
	}
	args = slices.Delete(slices.Clone(args), i, i+1)
	code := run(args)
	if code != dmExitHandoff {
		return code
	}
	root, python, rest := dmCLIFlags(args)
	c, ok := dmCLIContext(root, python)
	if !ok || c.interp == "" {
		return code
	}
	c.interp = stDetachedPython(c.interp)
	return dmPythonCLI(c, append([]string{command}, rest...))
}
