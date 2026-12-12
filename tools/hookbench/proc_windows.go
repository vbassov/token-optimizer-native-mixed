package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procSetProcessAffinityMask     = kernel32.NewProc("SetProcessAffinityMask")
	procSetPriorityClass           = kernel32.NewProc("SetPriorityClass")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
)

const (
	aboveNormalPriorityClass       = 0x00008000
	processQueryLimitedInformation = 0x1000
	processTerminate               = 0x0001
)

// pinSelf pins hookbench (and so every hook it starts) to the CPUs in mask
// and raises its priority. On the i5-12450H, 0xFF are the P-cores.
func pinSelf(mask string) error {
	self, _ := syscall.GetCurrentProcess()
	if mask != "" {
		m, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(mask), "0x"), 16, 64)
		if err != nil {
			return fmt.Errorf("affinity %q: %w", mask, err)
		}
		if r, _, err := procSetProcessAffinityMask.Call(uintptr(self), uintptr(m)); r == 0 {
			return fmt.Errorf("SetProcessAffinityMask: %w", err)
		}
	}
	procSetPriorityClass.Call(uintptr(self), aboveNormalPriorityClass)
	return nil
}

// killWorkers stops the background workers that earlier hooks detached
// (recommendations refresh, subagent-cache scan, collect ...): they would take
// CPU from the next run and write into state being swapped. Only tokopt
// processes whose image lies under one of the bench roots are touched.
func killWorkers(sides []*Side) int {
	snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer syscall.CloseHandle(snap)
	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	killed := 0
	self := uint32(os.Getpid())
	for err = syscall.Process32First(snap, &pe); err == nil; err = syscall.Process32Next(snap, &pe) {
		name := strings.ToLower(syscall.UTF16ToString(pe.ExeFile[:]))
		if pe.ProcessID == self || !strings.HasPrefix(name, "tokopt") {
			continue
		}
		h, err := syscall.OpenProcess(processQueryLimitedInformation|processTerminate, false, pe.ProcessID)
		if err != nil {
			continue
		}
		img := imagePath(h)
		for _, s := range sides {
			if img != "" && strings.HasPrefix(strings.ToLower(img), strings.ToLower(s.Root)+`\`) {
				if syscall.TerminateProcess(h, 1) == nil {
					syscall.WaitForSingleObject(h, 5000)
					killed++
				}
				break
			}
		}
		syscall.CloseHandle(h)
	}
	return killed
}

func imagePath(h syscall.Handle) string {
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageNameW.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:n])
}

// Sample is one timed run.
type Sample struct {
	WallMS float64 `json:"wall_ms"`
	CPUMS  float64 `json:"cpu_ms"`
	Exit   int     `json:"exit"`
}

// runHook starts one hook of side s with the payload on stdin and waits for
// that process only (not for workers it detaches).
func runHook(cfg *Config, s *Side, hook string, profileFile string) (Sample, error) {
	def := hookDefs[hook]
	stdin, err := os.Open(filepath.Join(cfg.Stdin, def.payload+".json"))
	if err != nil {
		return Sample{}, err
	}
	defer stdin.Close()
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return Sample{}, err
	}
	defer null.Close()
	args := append([]string{"hook", "--root", s.Root}, def.args...)
	cmd := exec.Command(s.Exe, args...)
	cmd.Dir = cfg.Work
	cmd.Env = hookEnv(cfg, s, profileFile)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, null, null
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: aboveNormalPriorityClass}
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		return Sample{}, err
	}
	err = cmd.Wait()
	wall := time.Since(t0)
	st := cmd.ProcessState
	if st == nil {
		return Sample{}, err
	}
	return Sample{
		WallMS: float64(wall.Microseconds()) / 1000,
		CPUMS:  float64((st.UserTime() + st.SystemTime()).Microseconds()) / 1000,
		Exit:   st.ExitCode(),
	}, nil
}

// hookEnv is the environment of a hook: the parent's, minus what would make
// tokopt think it runs inside an editor or Claude Code, with the home and
// plugin dirs pointed at the sandbox and at side s.
func hookEnv(cfg *Config, s *Side, profileFile string) []string {
	drop := func(k string) bool {
		u := strings.ToUpper(k)
		return strings.HasPrefix(u, "VSCODE_") || strings.HasPrefix(u, "CLAUDE_CODE_") || u == "CLAUDECODE" ||
			u == "TERM_PROGRAM" || strings.HasPrefix(u, "TOKEN_OPTIMIZER_") || strings.HasPrefix(u, "CLAUDE_PLUGIN_") ||
			u == "CLAUDE_CONFIG_DIR" || u == "USERPROFILE" || u == "HOME" || u == "HOMEDRIVE" || u == "HOMEPATH" ||
			u == "LOCALAPPDATA" || u == "APPDATA"
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "" || !drop(k) {
			env = append(env, kv)
		}
	}
	h := cfg.Home
	env = append(env,
		"USERPROFILE="+h, "HOME="+h, "HOMEDRIVE="+filepath.VolumeName(h), "HOMEPATH="+strings.TrimPrefix(h, filepath.VolumeName(h)),
		"CLAUDE_CONFIG_DIR="+filepath.Join(h, ".claude"),
		"CLAUDE_PLUGIN_ROOT="+s.Root,
		"CLAUDE_PLUGIN_DATA="+s.DataDir, "TOKEN_OPTIMIZER_PLUGIN_DATA="+s.DataDir,
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR="+filepath.Join(s.DataDir, "data"),
		"LOCALAPPDATA="+filepath.Join(h, "AppData", "Local"), "APPDATA="+filepath.Join(h, "AppData", "Roaming"),
		"TOKEN_OPTIMIZER_NATIVE_DOWNLOAD=0", "TOKEN_OPTIMIZER_NATIVE_FLUSH=0",
	)
	if profileFile != "" {
		env = append(env, "TOKEN_OPTIMIZER_HOOK_CPUPROFILE="+profileFile)
	}
	return env
}
