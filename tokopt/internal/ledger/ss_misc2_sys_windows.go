//go:build windows

package ledger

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsMisc2Exec is the seam tests replace: err != nil is the OSError or
// TimeoutExpired the Python callers catch.
var SsMisc2Exec = ssMisc2WinExec

// ssMisc2WinExec starts argv (argv[0] already resolved) with
// CREATE_NO_WINDOW, the given environment and the hook's cwd, captures
// stdout and stderr, and kills it after timeout.
func ssMisc2WinExec(argv, env []string, timeout time.Duration) (keepwarm.SsMisc2Result, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	// Python's communicate() would wait for a grandchild that keeps the pipes
	// open; the watchdog ends the hook anyway, so stop waiting a little early.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return keepwarm.SsMisc2Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if err != nil && !errors.As(err, &ee) && !errors.Is(err, exec.ErrWaitDelay) {
			return keepwarm.SsMisc2Result{}, err
		}
		rc := 0
		if cmd.ProcessState != nil {
			rc = cmd.ProcessState.ExitCode()
		}
		return keepwarm.SsMisc2Result{Stdout: so.Bytes(), Stderr: se.Bytes(), Rc: rc}, nil
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
		return keepwarm.SsMisc2Result{}, keepwarm.ErrSsMisc2Timeout
	}
}

// SsMisc2Text is one captured pipe as text=True returns it on Windows: the
// decoded text, or ok=false (None) when the reader thread's UTF-8 decode
// raised; the thread's traceback goes to stderr.
func SsMisc2Text(c *settings.SsCtx, b []byte) (string, bool) {
	if utf8.Valid(b) {
		return strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\r", "\n"), true
	}
	c.Warn("Exception in thread (_readerthread):\nUnicodeDecodeError: 'utf-8' codec can't decode the child's output\n")
	return "", false
}

// ssMisc2ResolveRuntimeBin is daemon._resolve_runtime_bin(name): shutil.which,
// then the common install locations, else the bare name.
func ssMisc2ResolveRuntimeBin(c *settings.SsCtx, name string) string {
	if p, ok := keepwarm.SsMisc2WhichPath(c, name); ok {
		return p
	}
	home, _ := c.Env.Getenv("USERPROFILE")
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
		own := filepath.Join(c.Env.ClaudeDir, "local", name)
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
