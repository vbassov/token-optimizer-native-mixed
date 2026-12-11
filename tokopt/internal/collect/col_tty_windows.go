//go:build windows

package collect

import (
	"os"

	"golang.org/x/sys/windows"
)

// stdinIsTerminal is sys.stdin.isatty(): a console handle. NUL, pipes and
// files (what a detached worker or a hook runner hands over) are not.
func stdinIsTerminal() bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) == nil
}
