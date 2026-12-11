//go:build windows

package hookmisc

import (
	"os"
)

// SsMiscSpawnFlags is subprocess.Popen(argv, creationflags=flags, cwd,
// env, stdout=stderr=out (nil: DEVNULL), stdin DEVNULL): the child pid.
var SsMiscSpawnFlags = ssWinSpawnFlags

func SsMiscMtime(st os.FileInfo) float64 { return float64(st.ModTime().UnixNano()) / 1e9 }
