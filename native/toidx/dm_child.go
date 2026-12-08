package main

// dm_child.go: the children the daemon starts (generated dashboard-server.py:
// `subprocess.run/Popen([sys.executable, measure.py, <child>, ...])`).
//
// A child is one of dashboard, collect, v5, api-manage, conversation. The plan
// for a child is, in order:
//   1. the Go command registered in dmNativeChildren for it (the package that
//      ports the child registers it from an init(); `toidx <sub> <args>` is run
//      as a child process of this binary, so a timeout can kill it and a crash
//      cannot take the daemon down), unless TOKEN_OPTIMIZER_DAEMON_FORCE_PYTHON=1;
//   2. the TEMPORARY fallback: `<python> <measure.py> <child> <args>`, with
//      measure.py found like _resolve_measure_py() does.
// Every entry still falling back is listed in native/daemon-spec.md with its
// owning package; the cut-over deletes this fallback.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// dmNativeChildren maps a child name to the toidx subcommand that replaces it
// (same arguments, same stdout and exit code as `measure.py <child> ...`, or
// dmExitHandoff with nothing printed).
var dmNativeChildren = map[string]string{
	"collect":      "collect",      // C1, col_main.go
	"dashboard":    "dashboard",    // C2, dsh_cli_windows.go
	"v5":           "v5",           // dm_v5_windows.go
	"api-manage":   "api-manage",   // dm_manage_windows.go
	"conversation": "conversation", // dm_conversation_windows.go
}

// dmExitHandoff (colExitHandoff) is a Go command asking for the Python one.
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

// dmChildPlan is how one child will run.
type dmChildPlan struct {
	argv   []string
	python bool   // the temporary Python fallback
	target string // measure.py, when python
}

// planChild is the argv for `measure.py <child> <args...>` or its Go command.
func (s *dmServer) planChild(child string, args ...string) dmChildPlan {
	if sub, ok := s.native[child]; ok {
		if exe, err := os.Executable(); err == nil {
			return dmChildPlan{argv: append([]string{exe, sub}, args...)}
		}
	}
	return s.pythonPlan(child, args...)
}

// pythonPlan is the temporary fallback: `<python> <measure.py> <child> <args>`.
func (s *dmServer) pythonPlan(child string, args ...string) dmChildPlan {
	target := s.resolveMeasurePy()
	return dmChildPlan{argv: append([]string{s.cfg.Python, target, child}, args...), python: true, target: target}
}

// runChild runs one child to completion. A Go command that hands off is
// replaced by the Python one (each gets the full timeout).
func (s *dmServer) runChild(env []string, timeout time.Duration, child string, args ...string) dmExecResult {
	plan := s.planChild(child, args...)
	if !plan.python {
		res := s.exec.Run(plan.argv, env, timeout)
		if res.TimedOut || res.StartErr != nil || res.Code != dmExitHandoff {
			return res
		}
		plan = s.pythonPlan(child, args...)
	}
	return s.exec.Run(plan.argv, dmPythonEnv(env), timeout)
}

// dmPythonEnv makes a Python child write UTF-8, which Run decodes. The script
// reads its children with the ANSI code page they write by default, so it never
// failed on non-ASCII output; without this the daemon would drop the request.
func dmPythonEnv(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	return append(slices.Clip(env), "PYTHONIOENCODING=utf-8")
}

// childEnv is {**os.environ, "TOKEN_OPTIMIZER_INTERACTIVE": "1"} (regen
// children); nil means "inherit".
func dmInteractiveEnv() []string {
	return append(os.Environ(), "TOKEN_OPTIMIZER_INTERACTIVE=1")
}

// ---- _resolve_measure_py() ---------------------------------------------------

const dmMeasureResolveTTL = 300.0

type dmMeasureCache struct {
	mu   sync.Mutex
	path string
	when float64
}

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

// dmVersionParts is the leading numeric run of each dot-chunk of a directory
// name, stopping at the first chunk without digits.
func dmVersionParts(name string) []int {
	var parts []int
	for _, chunk := range strings.Split(name, ".") {
		n := 0
		for n < len(chunk) && chunk[n] >= '0' && chunk[n] <= '9' {
			n++
		}
		if n == 0 {
			break
		}
		v, err := strconv.Atoi(chunk[:n])
		if err != nil {
			v = int(^uint(0) >> 1)
		}
		parts = append(parts, v)
	}
	return parts
}

// dmVersionGreater is tuple comparison a > b.
func dmVersionGreater(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return len(a) > len(b)
}

func dmUnderDir(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+string(os.PathSeparator))
}

// resolveMeasurePy is _resolve_measure_py(): the NEWEST installed measure.py,
// found at call time, inside the identity this daemon was generated from.
func (s *dmServer) resolveMeasurePy() string {
	now := s.clock()
	s.measure.mu.Lock()
	cached, when := s.measure.path, s.measure.when
	s.measure.mu.Unlock()
	if cached != "" && now-when < dmMeasureResolveTTL && dmIsFile(cached) {
		return cached
	}
	store := func(p string) {
		s.measure.mu.Lock()
		s.measure.path, s.measure.when = p, now
		s.measure.mu.Unlock()
	}
	fallback := s.cfg.MeasureFallback

	// The served install's own marketplace clone, when the dashboard lives in
	// <plugins>/data/...
	dashDir := dmRealpath(filepath.Dir(s.cfg.Dashboard))
	parts := strings.Split(dashDir, string(os.PathSeparator))
	dataIdx := -1
	for i := 1; i < len(parts); i++ {
		if parts[i-1] == "plugins" && parts[i] == "data" {
			dataIdx = i
			break
		}
	}
	if dataIdx >= 1 {
		pluginsRoot := strings.Join(parts[:dataIdx], string(os.PathSeparator))
		marketplacesRoot := dmRealpath(filepath.Join(pluginsRoot, "marketplaces"))
		var identities []string
		if s.cfg.Marketplace != "" {
			identities = append(identities, s.cfg.Marketplace)
		}
		if entries, err := os.ReadDir(marketplacesRoot); err == nil {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			sortStrings(names)
			for _, e := range names {
				if strings.Contains(e, "token-optimizer") && !containsStr(identities, e) {
					identities = append(identities, e)
				}
			}
		}
		for _, ident := range identities {
			cand := filepath.Join(marketplacesRoot, ident, "skills", "token-optimizer", "scripts", "measure.py")
			real := dmRealpath(cand)
			if dmIsFile(cand) && !dmIsLink(cand) && dmUnderDir(real, marketplacesRoot) {
				store(real)
				return real
			}
		}
	}

	// .../<identity>/token-optimizer/<version>/skills/token-optimizer/scripts/measure.py
	abs, err := filepath.Abs(fallback)
	if err != nil {
		abs = fallback
	}
	versionDir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(abs))))
	container := filepath.Dir(versionDir)
	suffix, err := filepath.Rel(versionDir, abs)
	if err != nil {
		suffix = filepath.Join("skills", "token-optimizer", "scripts", "measure.py")
	}
	var bestPath string
	var bestVer []int
	entries, _ := os.ReadDir(container)
	containerReal := dmRealpath(container)
	for _, e := range entries {
		candDir := filepath.Join(container, e.Name())
		if dmIsLink(candDir) || !dmIsDir(candDir) {
			continue
		}
		ver := dmVersionParts(e.Name())
		if len(ver) == 0 {
			continue
		}
		cand := filepath.Join(candDir, suffix)
		if !dmIsFile(cand) || dmIsLink(cand) {
			continue
		}
		if !dmUnderDir(dmRealpath(cand), containerReal) {
			continue
		}
		if bestVer == nil || dmVersionGreater(ver, bestVer) {
			bestVer, bestPath = ver, cand
		}
	}
	if bestPath != "" {
		store(bestPath)
		return bestPath
	}
	if dmIsFile(fallback) {
		return fallback
	}
	s.logRegen("resolve failed: no installed measure.py under " + container)
	return fallback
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

// dmFindPython is the interpreter for the temporary fallback when the task did
// not pass --python: TOKEN_OPTIMIZER_PYTHON, then python.exe on PATH that is
// not a Microsoft Store alias.
func dmFindPython() string {
	if v := pyStrip(os.Getenv("TOKEN_OPTIMIZER_PYTHON")); v != "" {
		return v
	}
	for _, name := range []string{"python", "python3"} {
		p, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if strings.Contains(strings.ToLower(strings.ReplaceAll(p, "/", `\`)), `\windowsapps\`) {
			continue
		}
		return p
	}
	return "python"
}
