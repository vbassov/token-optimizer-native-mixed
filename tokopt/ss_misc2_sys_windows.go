//go:build windows

package main

// ss_misc2_sys_windows.go: the Windows primitives behind the ported VS Code
// extension check and the subagent-cache version floor:
//
//	subprocess.run(argv, capture_output=True, text=True, timeout=t,
//	               creationflags=CREATE_NO_WINDOW)   ssMisc2Exec (seam)
//	shutil.which(name) -> path                         ssMisc2WhichPath
//	daemon._resolve_runtime_bin(name)                  ssMisc2ResolveRuntimeBin
//
// The text decoding is left to the callers: on Windows, Popen.communicate
// decodes each pipe in a reader thread, and a UnicodeDecodeError there kills
// the thread, so that stream comes back as None (the thread's traceback goes
// to stderr).

import (
	"bytes"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssMisc2Result is a finished subprocess.run: the raw pipe bytes and the
// return code.
type ssMisc2Result struct {
	stdout, stderr []byte
	rc             int
}

// errSsMisc2Timeout is subprocess.TimeoutExpired (the child was killed).
var errSsMisc2Timeout = errors.New("subprocess timed out")

// ssMisc2Exec is the seam tests replace: err != nil is the OSError or
// TimeoutExpired the Python callers catch.
var ssMisc2Exec = ssMisc2WinExec

// ssMisc2WinExec starts argv (argv[0] already resolved) with
// CREATE_NO_WINDOW, the given environment and the hook's cwd, captures
// stdout and stderr, and kills it after timeout.
func ssMisc2WinExec(argv, env []string, timeout time.Duration) (ssMisc2Result, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	// Python's communicate() would wait for a grandchild that keeps the pipes
	// open; the watchdog ends the hook anyway, so stop waiting a little early.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return ssMisc2Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) && !errors.Is(err, exec.ErrWaitDelay) {
			return ssMisc2Result{}, err
		}
		rc := 0
		if cmd.ProcessState != nil {
			rc = cmd.ProcessState.ExitCode()
		}
		return ssMisc2Result{stdout: so.Bytes(), stderr: se.Bytes(), rc: rc}, nil
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return ssMisc2Result{}, errSsMisc2Timeout
	}
}

// ssMisc2Text is one captured pipe as text=True returns it on Windows: the
// decoded text, or ok=false (None) when the reader thread's UTF-8 decode
// raised; the thread's traceback goes to stderr.
func ssMisc2Text(c *ssCtx, b []byte) (string, bool) {
	if utf8.Valid(b) {
		return strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\r", "\n"), true
	}
	c.Warn("Exception in thread (_readerthread):\nUnicodeDecodeError: 'utf-8' codec can't decode the child's output\n")
	return "", false
}

// ssMisc2WhichPath is shutil.which(name) on Windows for a bare name: the
// first PATHEXT candidate in ".", then PATH (the same search as ssWinWhich),
// joined like os.path.join.
func ssMisc2WhichPath(c *ssCtx, name string) (string, bool) {
	exts := ssWinPathExt(c)
	lname := strings.ToLower(name)
	var files []string
	for _, e := range exts {
		if strings.HasSuffix(lname, strings.ToLower(e)) {
			files = []string{name}
			break
		}
	}
	if files == nil {
		for _, e := range exts {
			files = append(files, name+e)
		}
	}
	dirs := ssWinPathDirs(c)
	if ssWinNeedCwd(c) {
		dirs = append([]string{"."}, dirs...)
	}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		for _, f := range files {
			p := ssMisc2NtJoin(d, f)
			if ssWinIsFile(p) {
				return p, true
			}
		}
	}
	return "", false
}

// ssMisc2NtJoin is ntpath.join(dir, name) for a relative name.
func ssMisc2NtJoin(dir, name string) string {
	if strings.HasSuffix(dir, `\`) || strings.HasSuffix(dir, "/") || (len(dir) == 2 && dir[1] == ':') {
		return dir + name
	}
	return dir + `\` + name
}

// ssMisc2ResolveRuntimeBin is daemon._resolve_runtime_bin(name): shutil.which,
// then the common install locations, else the bare name.
func ssMisc2ResolveRuntimeBin(c *ssCtx, name string) string {
	if p, ok := ssMisc2WhichPath(c, name); ok {
		return p
	}
	home, _ := c.env.Getenv("USERPROFILE")
	if home == "" {
		pyx.PtQFail("Path.home() without USERPROFILE") // HOMEDRIVE/HOMEPATH or RuntimeError
	}
	cands := []string{
		filepath.Join(home, ".local", "bin", name),
		filepath.Join(home, ".claude", "local", name),
		filepath.Join(`\opt\homebrew\bin`, name),
		filepath.Join(`\usr\local\bin`, name),
		filepath.Join(home, ".bun", "bin", name),
	}
	if name == "claude" {
		own := filepath.Join(c.env.ClaudeDir, "local", name)
		in := false
		for _, p := range cands {
			if strings.EqualFold(filepath.Clean(p), filepath.Clean(own)) { // PureWindowsPath ==
				in = true
			}
		}
		if !in {
			cands = append(cands[:2], append([]string{own}, cands[2:]...)...)
		}
	}
	for _, p := range cands {
		if platform.IsFileFollow(p) { // os.access(X_OK) is True for any existing file on Windows
			return p
		}
	}
	return name
}

// ssMisc2CreateProcessPath is how CreateProcess finds argv[0] when Popen
// passes no application name: a path as given (when it is a file), a bare
// name through ssMiscSearchExe. ok=false is FileNotFoundError.
func ssMisc2CreateProcessPath(c *ssCtx, prog string) (string, bool) {
	if strings.ContainsAny(prog, `\/:`) {
		if ssWinIsFile(prog) {
			return prog, true
		}
		if filepath.Ext(prog) == "" && ssWinIsFile(prog+".exe") {
			return prog + ".exe", true
		}
		return "", false
	}
	return ssMiscSearchExe(c, prog)
}
