//go:build windows

package codemap

import (
	"os/exec"
	"syscall"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// cmSpawnDetached is spawn_utils.spawn_detached with DEVNULL streams (exec's
// nil streams), so a hook's stdout pipe is never held open by the child.
func cmSpawnDetached(argv []string) bool {
	flags := uint32(quality.PtQDetachedProcess | quality.PtQNewProcessGroup | quality.PtQBreakawayFromJob | quality.PtQCreateNoWindow)
	for _, fl := range []uint32{flags, flags &^ quality.PtQBreakawayFromJob} {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: fl}
		if cmd.Start() == nil {
			_ = cmd.Process.Release()
			return true
		}
	}
	return false
}
