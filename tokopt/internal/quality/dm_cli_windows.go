//go:build windows

package quality

import (
	"os"
	"testing"
)

// DmReviveArgv is the detached `daemon-revive` child of the SessionStart and
// mid-session pulses: this binary (nil under `go test`: a test binary must never
// start itself).
func DmReviveArgv(root string) []string {
	exe, err := os.Executable()
	if err != nil || testing.Testing() {
		return nil
	}
	return []string{exe, "daemon-revive", "--plugin-root", root}
}
