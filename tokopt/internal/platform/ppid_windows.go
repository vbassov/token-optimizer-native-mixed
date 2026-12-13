//go:build windows

package platform

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ParentPID is os.Getppid() without its cost: on Windows os.Getppid takes a
// snapshot of every process on the machine (CreateToolhelp32Snapshot) to find
// its own entry, about 7 ms. NtQueryInformationProcess reads the same field
// (InheritedFromUniqueProcessId, which the snapshot's th32ParentProcessID
// reports) of this process directly. os.Getppid when the call fails.
func ParentPID() int {
	var pbi windows.PROCESS_BASIC_INFORMATION
	n := uint32(unsafe.Sizeof(pbi))
	if windows.NtQueryInformationProcess(windows.CurrentProcess(), windows.ProcessBasicInformation,
		unsafe.Pointer(&pbi), n, &n) == nil {
		return int(pbi.InheritedFromUniqueProcessId)
	}
	return os.Getppid()
}
