package testkit

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// Hold locks every byte of path the way another program would, so it can be
// opened but not read, until release or the end of the test. (A handle that
// shares with nobody does not keep readers out on every machine: GitHub's
// runners open the file anyway.)
func Hold(t *testing.T, path string) (release func()) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0,
		^uint32(0), ^uint32(0)>>1, new(windows.Overlapped)); err != nil {
		f.Close()
		t.Fatal(err)
	}
	release = func() { _ = f.Close() }
	t.Cleanup(release)
	return release
}
