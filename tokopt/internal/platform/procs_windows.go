//go:build windows

// The Windows process table straight from the Win32 API.
package platform

import (
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                      = syscall.NewLazyDLL("kernel32.dll")
	ntdll                         = syscall.NewLazyDLL("ntdll.dll")
	procProcessIdToSessionId      = kernel32.NewProc("ProcessIdToSessionId")
	procQueryFullProcessImageName = kernel32.NewProc("QueryFullProcessImageNameW")
	procNtQueryInformationProcess = ntdll.NewProc("NtQueryInformationProcess")
)

const (
	processQueryLimitedInformation = 0x1000
	processCommandLineInformation  = 60
)

type Proc struct {
	Pid, Ppid uint32
	Name      string // image name with extension, e.g. claude.exe
}

func Snapshot() ([]Proc, error) {
	h, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer syscall.CloseHandle(h)
	var e syscall.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	if err := syscall.Process32First(h, &e); err != nil {
		return nil, err
	}
	var out []Proc
	for {
		name := syscall.UTF16ToString(e.ExeFile[:])
		if e.ProcessID == 0 {
			name = "System Idle Process" // Toolhelp says "[System Process]"; CIM uses this name
		}
		out = append(out, Proc{e.ProcessID, e.ParentProcessID, name})
		if syscall.Process32Next(h, &e) != nil {
			break
		}
	}
	return out, nil
}

func OpenLimited(pid uint32) (syscall.Handle, bool) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, pid)
	return h, err == nil
}

func SessionID(pid uint32) (uint32, bool) {
	var sid uint32
	r, _, _ := procProcessIdToSessionId.Call(uintptr(pid), uintptr(unsafe.Pointer(&sid)))
	return sid, r != 0
}

func StartTimeUTC(h syscall.Handle) string {
	var c, e, k, u syscall.Filetime
	if syscall.GetProcessTimes(h, &c, &e, &k, &u) != nil {
		return ""
	}
	return time.Unix(0, c.Nanoseconds()).UTC().Format("2006-01-02T15:04:05Z")
}

func ImagePath(h syscall.Handle) string {
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

type unicodeString struct {
	Length, MaximumLength uint16
	Buffer                *uint16
}

func CommandLine(h syscall.Handle) string {
	size := uint32(4096)
	for i := 0; i < 4; i++ {
		buf := make([]byte, size)
		var ret uint32
		status, _, _ := procNtQueryInformationProcess.Call(uintptr(h), processCommandLineInformation,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(size), uintptr(unsafe.Pointer(&ret)))
		if status == 0 {
			us := (*unicodeString)(unsafe.Pointer(&buf[0]))
			if us.Buffer == nil || us.Length == 0 {
				return ""
			}
			return syscall.UTF16ToString(unsafe.Slice(us.Buffer, us.Length/2))
		}
		if ret <= size { // not a size problem
			return ""
		}
		size = ret
	}
	return ""
}

func Stem(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}
