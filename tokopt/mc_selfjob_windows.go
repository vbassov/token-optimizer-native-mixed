//go:build windows

package main

// mc_selfjob_windows.go: the detached cache jobs SessionStart starts as this
// binary.

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mcSelfJob is the argv of a detached `tokopt <args>` job.
func mcSelfJob(c *settings.SsCtx, args ...string) []string {
	self, err := os.Executable()
	if err != nil {
		pyx.PtQFail("tokopt path for a detached job")
	}
	// Under `go test` the executable is the test binary: starting it would run
	// the whole suite again in the background.
	if name := strings.ToLower(filepath.Base(self)); strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		pyx.PtQFail("detached job from a test binary")
	}
	argv := append([]string{self}, args...)
	return append(argv, "--plugin-root", c.Plan.Root)
}

// mcLogged records a command that could not handle its case: a detached job has
// nowhere else to say it.
func mcLogged(command string, code int) int {
	if code == keepwarm.DmExitHandoff {
		platform.RgRecordHandOff("selfjob", command+": "+pyx.AvWhy, time.Now())
	}
	return code
}
