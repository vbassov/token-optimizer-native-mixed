//go:build windows

package cmdmisc

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// MtPure splits p the way PureWindowsPath does for the spellings this port
// follows (UNC `\\server\share` drives, no device paths, no ':' past a
// drive).
func MtPure(p string) (drive, root string, parts []string) {
	s := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(s, `\\`) {
		d, rest, ok := keepwarm.MtUNCDrive(s)
		if !ok {
			pyx.PtQFail("device path or incomplete UNC path")
		}
		drive, root, s = d, `\`, rest
	} else if len(s) >= 2 && s[1] == ':' {
		c := s[0]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			pyx.PtQFail("drive that is not a letter")
		}
		drive, s = s[:2], s[2:]
	}
	if strings.Contains(s, ":") {
		pyx.PtQFail("':' inside a path")
	}
	if strings.HasPrefix(s, `\`) {
		root, s = `\`, strings.TrimLeft(s, `\`)
	}
	for _, part := range strings.Split(s, `\`) {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	return
}

func MtJoinPure(drive, root string, parts []string) string {
	s := drive + root + strings.Join(parts, `\`)
	if s == "" {
		return "."
	}
	return s
}

// MtPathStr is str(Path(p)).
func MtPathStr(p string) string {
	d, r, parts := MtPure(p)
	return MtJoinPure(d, r, parts)
}
