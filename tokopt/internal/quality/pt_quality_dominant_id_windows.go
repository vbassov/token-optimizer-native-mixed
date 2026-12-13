//go:build windows

package quality

import (
	"os"
	"strconv"

	"golang.org/x/sys/windows"
)

// ptQDomFileID is the identity of an open transcript: volume serial number
// and file index. A file replaced by a rename (an atomic rewrite) has another
// one, even where its edges kept their bytes.
func ptQDomFileID(f *os.File) (string, bool) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", false
	}
	return strconv.FormatUint(uint64(info.VolumeSerialNumber), 16) + ":" +
		strconv.FormatUint(uint64(info.FileIndexHigh)<<32|uint64(info.FileIndexLow), 16), true
}
