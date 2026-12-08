//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// computeParentWatch returns a check "the parent process has exited", or nil
// when the parent cannot be watched (already gone at start, no access, or its
// id now names a younger process).
func computeParentWatch() func() bool {
	ppid := os.Getppid()
	if ppid <= 0 {
		return nil
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(ppid))
	if err != nil {
		return nil
	}
	var pc, pe, pk, pu, mc, me, mk, mu windows.Filetime
	if windows.GetProcessTimes(h, &pc, &pe, &pk, &pu) != nil ||
		windows.GetProcessTimes(windows.CurrentProcess(), &mc, &me, &mk, &mu) != nil ||
		pc.Nanoseconds() > mc.Nanoseconds() { // the id was reused: not our parent
		windows.CloseHandle(h)
		return nil
	}
	return func() bool {
		ev, err := windows.WaitForSingleObject(h, 0)
		return err == nil && ev == windows.WAIT_OBJECT_0
	}
}
