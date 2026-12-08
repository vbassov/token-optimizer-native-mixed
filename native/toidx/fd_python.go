package main

// fd_python.go: the interpreter the front door hands a hook to while some
// handlers still fall back to their Python original (package B of
// native/PYTHON-REMOVAL-INVENTORY.md; the cut-over package deletes this file
// with the last hand-off).
//
// The front door no longer NEEDS Python: with none found it answers what it
// can natively and a hand-off that finds no interpreter simply does not run
// (the hook exits 0, like a hook whose Python is missing always did).
//
// Order: the record of an earlier lookup (~/.cache/token-optimizer/native-hook/
// python-<key>.txt, keyed by PATH and TOKEN_OPTIMIZER_PYTHON, the format
// hooks/run.py used to write), TOKEN_OPTIMIZER_PYTHON, then PATH, restricted
// to the install locations hooks/python-launcher.sh trusts (_is_safe_prefix,
// Windows part). WindowsApps entries need proof of life: a Store alias that is
// not installed prints a banner and exits 0.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// fdSafePython matches the lower-cased, slash-normalized Windows locations of
// python-launcher.sh's _is_safe_prefix.
var fdSafePython = regexp.MustCompile(`^[a-z]:/(` +
	`program files/python[23][0-9]+/.+|` +
	`program files \(x86\)/python[23][0-9]+/.+|` +
	`python3[0-9]+/.+|` +
	`users/[^/]+/appdata/local/programs/python/.+|` +
	`users/[^/]+/appdata/local/mise/shims/.+|` +
	`users/[^/]+/\.pyenv/pyenv-win/shims/.+|` +
	`users/[^/]+/(miniconda3|anaconda3|miniforge3|mambaforge)/.+|` +
	`programdata/(miniconda3|anaconda3)/.+|` +
	`users/[^/]+/scoop/apps/python[0-9]*/.+|` +
	`users/[^/]+/appdata/roaming/uv/python/.+|` +
	`windows/(py|pyw)\.exe)$`)

func fdPathKey(p string) string {
	return strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
}

func fdIsWindowsApps(p string) bool { return strings.Contains(fdPathKey(p), "/windowsapps/") }

// fdSafeInterpreter is python-launcher.sh's _is_safe_prefix for Windows paths
// (no ".." component, an allow-listed install location or WindowsApps).
func fdSafeInterpreter(p string) bool {
	key := fdPathKey(p)
	for _, part := range strings.Split(key, "/") {
		if part == ".." {
			return false
		}
	}
	return fdSafePython.MatchString(key) || (len(key) > 2 && key[1] == ':' && fdIsWindowsApps(p))
}

func fdRegularFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular() && st.Size() > 0
}

// fdRecordKey is the key run.py used: sha256("v1\0" PATH "\0" TOKEN_OPTIMIZER_PYTHON)[:24].
func fdRecordKey() string {
	sum := sha256.Sum256([]byte("v1\x00" + os.Getenv("PATH") + "\x00" + os.Getenv("TOKEN_OPTIMIZER_PYTHON")))
	return hex.EncodeToString(sum[:])[:24]
}

// fdGUITwin swaps python.exe for its GUI-subsystem twin when stdout is not a
// console (no console window per hook), and back when it is one.
func fdGUITwin(interp string) string {
	dir, base := filepath.Split(interp)
	switch strings.ToLower(base) {
	case "python.exe", "python3.exe":
		if !stdoutIsConsole() && !fdIsWindowsApps(interp) {
			if twin := filepath.Join(dir, "pythonw.exe"); fdRegularFile(twin) {
				return twin
			}
		}
	case "pythonw.exe", "pyw.exe":
		if stdoutIsConsole() {
			if twin := filepath.Join(dir, "python.exe"); fdRegularFile(twin) {
				return twin
			}
			return ""
		}
	}
	return interp
}

// fdRecordedPython is the recorded interpreter in the form a hook runs.
func fdRecordedPython() (string, bool) {
	line, ok := fdRecordLine()
	if !ok {
		return "", false
	}
	interp := fdGUITwin(line)
	return interp, interp != ""
}

// fdRecordLine reads the record for this PATH and TOKEN_OPTIMIZER_PYTHON.
func fdRecordLine() (string, bool) {
	p, ok := hookRecordPath()
	if !ok {
		return "", false
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 4096 || !privateFile(p, st) {
		return "", false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "v1" || !filepath.IsAbs(lines[1]) || !fdRegularFile(lines[1]) {
		return "", false
	}
	return lines[1], true
}

func fdWritePythonRecord(interp string) {
	p, ok := hookRecordPath()
	if !ok || os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	content := []byte("v1\n" + interp + "\n")
	if old, err := os.ReadFile(p); err == nil && string(old) == string(content) {
		return
	}
	tmp := p + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if os.WriteFile(tmp, content, 0o600) != nil {
		return
	}
	if os.Rename(tmp, p) != nil {
		_ = os.Remove(tmp)
	}
}

// fdPython returns the interpreter for a hand-off ("" = none found).
func fdPython() (string, bool) {
	if interp, ok := fdRecordedPython(); ok {
		return interp, true
	}
	found := fdSearchPython()
	if found == "" {
		return "", false
	}
	interp := fdGUITwin(found)
	return interp, interp != ""
}

// fdConsolePython is the sys.executable of a measure.py command a user types
// ("" = none found). The setup commands write it into settings.json, so it is
// never swapped for pythonw.exe, however stdout is connected.
func fdConsolePython() string {
	found, ok := fdRecordLine()
	if !ok {
		found = fdSearchPython()
	}
	dir, base := filepath.Split(found)
	if strings.EqualFold(base, "pythonw.exe") {
		if twin := filepath.Join(dir, "python.exe"); fdRegularFile(twin) {
			return twin
		}
	}
	return found
}

// fdSearchPython looks the interpreter up and records what it found.
func fdSearchPython() string {
	found := ""
	if ov := os.Getenv("TOKEN_OPTIMIZER_PYTHON"); ov != "" && filepath.IsAbs(ov) && fdRegularFile(ov) && fdProbePython(ov) {
		found = ov // an explicit user choice: outside the allow-list, but it must run
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if found != "" {
			break
		}
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		for _, name := range []string{"python3.exe", "python.exe"} {
			cand := filepath.Join(dir, name)
			if !fdRegularFile(cand) || !fdSafeInterpreter(cand) {
				continue
			}
			if fdIsWindowsApps(cand) && !fdProbePython(cand) {
				continue
			}
			found = cand
			break
		}
	}
	if found != "" {
		fdWritePythonRecord(found)
	}
	return found
}
