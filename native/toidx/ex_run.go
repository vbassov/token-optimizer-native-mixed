package main

// ex_run.go: `toidx expand ...`, the entry of the recovery command. The run is
// planned first; whatever this port cannot reproduce goes to
// `measure.py expand` with the same arguments, before anything was printed.
// TOKEN_OPTIMIZER_EXPAND_TRACE=<file> records why (the A/B harness uses it).

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// exFindPluginRoot is the plugin tree the binary lives in
// (<root>/native/bin/toidx.exe, or a build below <root>/native).
func exFindPluginRoot() string {
	isRoot := func(dir string) bool {
		return exExists(filepath.Join(dir, "skills", "token-optimizer", "pricing", "prices.json"))
	}
	if exe, err := os.Executable(); err == nil {
		if real, ok := ptResolveExisting(exe); ok {
			exe = real
		}
		for dir := filepath.Dir(exe); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if isRoot(dir) {
				return dir
			}
		}
	}
	if env := os.Getenv("CLAUDE_PLUGIN_ROOT"); env != "" && isRoot(env) {
		return env
	}
	return ""
}

// exPlan runs the command up to its side effects; why is set when it has to go
// to Python.
func exPlan(args []string) (res *exResult, why string) {
	defer func() {
		if p := recover(); p != nil {
			res, why = nil, fmt.Sprint(p)
		}
	}()
	for _, a := range args {
		if a == "--runtime" || strings.HasPrefix(a, "--runtime=") {
			return nil, "--runtime"
		}
	}
	if !ptLocalHost() {
		return nil, "not a local Claude host"
	}
	args, bad := exFilterContextSize(args)
	if bad != nil {
		return bad, ""
	}
	o, bad := exParseArgs(args)
	if bad != nil {
		return bad, ""
	}
	if o.searchQuery != nil {
		return exSearch(o), ""
	}
	return exArchived(o), ""
}

// exWrite is a text-mode write on Windows: every "\n" becomes "\r\n".
func exWrite(w io.Writer, s string) error {
	if s == "" {
		return nil
	}
	_, err := io.WriteString(w, strings.ReplaceAll(s, "\n", ptTextNewline()))
	return err
}

// exPython is the interpreter of the temporary fallback (gone at cut-over).
func exPython() string {
	found := os.Getenv("TOKEN_OPTIMIZER_PYTHON")
	if found == "" {
		for _, name := range []string{"python", "python3"} {
			p, err := exec.LookPath(name)
			if err == nil && !strings.Contains(strings.ToLower(p), "windowsapps") {
				found = p
				break
			}
		}
	}
	// This binary has no console: python.exe would open one when ours is a pipe.
	if st, err := os.Stdout.Stat(); err == nil && st.Mode()&os.ModeCharDevice == 0 &&
		strings.EqualFold(filepath.Base(found), "python.exe") {
		if twin := filepath.Join(filepath.Dir(found), "pythonw.exe"); exExists(twin) {
			return twin
		}
	}
	return found
}

func exFallback(args []string, why string) int {
	if trace := os.Getenv("TOKEN_OPTIMIZER_EXPAND_TRACE"); trace != "" {
		if f, err := os.OpenFile(trace, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err == nil {
			fmt.Fprintln(f, strings.ReplaceAll(why, "\n", " "))
			f.Close()
		}
	}
	script := filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts", "measure.py")
	python := exPython()
	if ptPluginRoot == "" || python == "" || !exExists(script) {
		fmt.Fprintln(os.Stderr, "[Error] expand cannot read this result without Python: "+why)
		return 1
	}
	cmd := exec.Command(python, append([]string{script, "expand"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Fprintln(os.Stderr, "[Error] expand: "+err.Error())
		return 1
	}
	return 0
}

// exBestEffort runs a bookkeeping write; it never fails the read.
func exBestEffort(f func()) {
	defer func() { _ = recover() }()
	f()
}

func runExpand(args []string) int {
	ptPluginRoot = exFindPluginRoot()
	res, why := exPlan(args)
	if res == nil {
		return exFallback(args, why)
	}
	for _, f := range res.pre {
		exBestEffort(f)
	}
	if err := exWrite(os.Stdout, res.stdout); err != nil {
		return 1
	}
	_ = exWrite(os.Stderr, res.stderr)
	for _, f := range res.post {
		exBestEffort(f)
	}
	return res.code
}
