package settings

import (
	"io/fs"
	"os"
)

// PtReadDirUnsorted lists a directory in os.scandir order.
func PtReadDirUnsorted(dir string) ([]fs.DirEntry, error) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.ReadDir(-1)
}
