package main

// dm_child.go: the children the daemon starts. A child is `tokopt <child>
// <args>` of this binary (dashboard, collect, v5, api-manage, conversation), so
// a timeout can kill it and a crash cannot take the daemon down.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dmExitHandoff (colExitHandoff) is the exit code of a case this binary does not
// handle.
const dmExitHandoff = 75

// dmExecResult is subprocess.run(..., capture_output=True, text=True).
type dmExecResult struct {
	Code         int
	Stdout       string
	Stderr       string
	Undecodable  bool // output was not UTF-8: Python raises UnicodeDecodeError, nothing catches it
	TimedOut     bool
	StartErr     error // OSError from the spawn
	argv         []string
	timeoutLabel string
}

// dmErrText is str(exc) of the TimeoutExpired / OSError subprocess.run raised.
func (r dmExecResult) errText() string {
	if r.TimedOut {
		return fmt.Sprintf("Command '%s' timed out after %s seconds", dmPyListRepr(r.argv), r.timeoutLabel)
	}
	if r.StartErr != nil {
		var en syscall.Errno
		if errors.As(r.StartErr, &en) {
			return fmt.Sprintf("[WinError %d] %s", uintptr(en), strings.TrimRight(en.Error(), ". \r\n"))
		}
		return r.StartErr.Error()
	}
	return ""
}

// dmExecer starts child processes; tests replace it.
type dmExecer interface {
	// Run is subprocess.run(argv, capture_output=True, text=True, timeout=...).
	Run(argv, env []string, timeout time.Duration) dmExecResult
	// Start is the fire-and-forget Popen of the background refresh: stdin and
	// stdout to NUL, stderr to errf. The returned wait reports whether the child
	// exited within the timeout.
	Start(argv, env []string, errf *os.File) (wait func(timeout time.Duration) bool, err error)
}

type dmOSExec struct{}

func (dmOSExec) Run(argv, env []string, timeout time.Duration) dmExecResult {
	res := dmExecResult{argv: argv, timeoutLabel: strconv.Itoa(int(timeout / time.Second))}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = env
	dmHideWindow(cmd)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.WaitDelay = 2 * time.Second // a grandchild holding the pipes must not hang the handler
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		return res
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
	default:
		res.StartErr = err
		return res
	}
	if !utf8.Valid(so.Bytes()) || !utf8.Valid(se.Bytes()) {
		res.Undecodable = true
		return res
	}
	res.Stdout = dmUniversalNewlines(so.String())
	res.Stderr = dmUniversalNewlines(se.String())
	return res
}

func (dmOSExec) Start(argv, env []string, errf *os.File) (func(time.Duration) bool, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, errf
	dmHideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return func(timeout time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(timeout):
			return false
		}
	}, nil
}

// dmChildArgv is `<this binary> <child> <args...>`.
func dmChildArgv(child string, args ...string) []string {
	exe, err := os.Executable()
	if err != nil {
		exe = "tokopt.exe" // the start fails and is reported
	}
	return append([]string{exe, child}, args...)
}

// runChild runs one child to completion; a case it does not handle is logged.
func (s *dmServer) runChild(env []string, timeout time.Duration, child string, args ...string) dmExecResult {
	res := s.exec.Run(dmChildArgv(child, args...), env, timeout)
	if res.Code == dmExitHandoff {
		s.logRegen("child " + child + " does not handle this: " + pyx.StripSpace(res.Stderr))
	}
	return res
}

// childEnv is {**os.environ, "TOKEN_OPTIMIZER_INTERACTIVE": "1"} (regen
// children); nil means "inherit".
func dmInteractiveEnv() []string {
	return append(os.Environ(), "TOKEN_OPTIMIZER_INTERACTIVE=1")
}

// ---- paths -------------------------------------------------------------------

func dmRealpath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func dmIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func dmIsDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func dmIsLink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

func containsStr(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}
