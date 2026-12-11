//go:build windows

package keepwarm

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// MtUNCDrive splits the drive of a UNC path off s (separators already "\",
// s starts with `\\`) as ntpath.splitroot and PureWindowsPath do:
// `\\server\share`, whose root is always "\". ok=false for a device path
// (`\\?\`, `\\.\`), a missing server or share, or a ':' in either.
func MtUNCDrive(s string) (drive, rest string, ok bool) {
	body := s[2:]
	i := strings.IndexByte(body, '\\')
	if i <= 0 {
		return "", "", false
	}
	server := body[:i]
	if strings.Contains("?.", server) { // PureWindowsPath: drv_parts[2] not in '?.'
		return "", "", false
	}
	share := body[i+1:]
	if j := strings.IndexByte(share, '\\'); j >= 0 {
		share = share[:j]
	}
	if share == "" || strings.Contains(server+share, ":") {
		return "", "", false
	}
	drive = s[:2+i+1+len(share)]
	return drive, s[len(drive):], true
}

// MtDecodeReplace is raw.decode("utf-8", errors="replace"): one U+FFFD per
// maximal ill-formed subpart, as CPython replaces them.
func MtDecodeReplace(raw []byte) string { return pyx.CmDecodeUTF8Replace(raw) }
