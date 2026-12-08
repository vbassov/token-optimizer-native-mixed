package main

// pt_recovery.go: recovery_output.is_expand_command (posttool-spec.md slice F):
// is a Bash/PowerShell command this installation's own `measure.py expand`?
// Python looks at the command twice: as the exact printed hint (text match,
// because shlex mangles Windows paths) and as a shlex token list with
// punctuation split off. Both are reproduced; (false, false) = "this port is
// not sure": hand off.

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var (
	ptRuntimePinRe  = regexp.MustCompile(`^--runtime [a-z][a-z0-9-]{0,31} `)
	ptRuntimeNameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	// _PYTHON: re.IGNORECASE, fullmatch (`\d` is any Unicode digit there).
	ptPythonNameRe = regexp.MustCompile(`(?i)^(?:python(?:3(?:\.\p{Nd}+)?)?|py)(?:\.exe)?$`)
)

var ptExpandValueFlags = map[string]bool{"--session": true, "--lines": true, "--start": true, "--chars": true,
	"--match": true, "--context": true, "--skip": true}

// ptExpandWord is re.fullmatch(r'[a-zA-Z0-9_-]+', s).
func ptExpandWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ptExpandTailOK is _expand_tail_ok: <key> then --flag value pairs, with one
// optional trailing ']' on the key or the last value.
func ptExpandTailOK(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	key := strings.TrimSuffix(tokens[0], "]")
	if strings.HasPrefix(key, "-") || !ptExpandWord(key) {
		return false
	}
	rest := append([]string(nil), tokens[1:]...)
	if n := len(rest); n > 0 {
		rest[n-1] = strings.TrimSuffix(rest[n-1], "]")
	}
	for i := 0; i < len(rest); i += 2 {
		flag := rest[i]
		if !ptExpandValueFlags[flag] || i+1 >= len(rest) {
			return false
		}
		value := rest[i+1]
		if flag == "--session" {
			if !ptExpandWord(value) {
				return false
			}
		} else if strings.ContainsAny(value, "$`") {
			return false
		}
	}
	return true
}

// ptRecoveryScriptsDir is Path(<module>.__file__).resolve().parent for a
// module of the plugin's scripts directory.
func ptRecoveryScriptsDir(module string) (string, bool) {
	if ptPluginRoot == "" {
		return "", false
	}
	scripts := filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts")
	if real, ok := ptResolveExisting(filepath.Join(scripts, module)); ok {
		return filepath.Dir(real), true
	}
	// A plugin tree without that module (the replay sandbox holds only some
	// files): the directory itself, as ptExpandCommand resolves it.
	return ptResolveExisting(scripts)
}

// ptMayBeHint: a printed hint is `<interpreter> <measure.py path> `, and every
// form of that path starts with a drive letter (or a UNC prefix), possibly
// after one quote. Anything else cannot match, so the plugin files are not
// looked up for it.
func ptMayBeHint(command string) bool {
	if runtime.GOOS != "windows" {
		return true // POSIX paths start with a slash: not filtered here
	}
	text := pyStrip(command)
	for _, interp := range []string{"python3", "python", "py"} {
		rest, ok := strings.CutPrefix(text, interp+" ")
		if !ok {
			continue
		}
		if strings.HasPrefix(rest, "'") || strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
		}
		if len(rest) >= 2 && rest[1] == ':' && (rest[0] >= 'a' && rest[0] <= 'z' || rest[0] >= 'A' && rest[0] <= 'Z') {
			return true
		}
		if len(rest) >= 2 && (rest[0] == '\\' || rest[0] == '/') && (rest[1] == '\\' || rest[1] == '/') {
			return true
		}
	}
	return false
}

// ptIsPrintedHint is _is_printed_hint.
func ptIsPrintedHint(command string) (hint, sure bool) {
	if !ptMayBeHint(command) {
		return false, true
	}
	dir, ok := ptRecoveryScriptsDir("refetch_fingerprint.py")
	if !ok {
		return false, false
	}
	raw := filepath.Join(dir, "measure.py")
	text := pyStrip(command)
	fwd := strings.ReplaceAll(raw, `\`, "/")
	shown := []string{ptShellPath(raw), raw, fwd}
	if !strings.ContainsAny(fwd, "'\"$`\\") {
		shown = append(shown, "'"+raw+"'", "'"+fwd+"'", `"`+fwd+`"`)
	}
	for _, interp := range []string{"python3", "python", "py"} {
		for _, s := range shown {
			head := interp + " " + s + " "
			if !strings.HasPrefix(text, head) {
				continue
			}
			rest := text[len(head):]
			rest = rest[len(ptRuntimePinRe.FindString(rest)):]
			if !strings.HasPrefix(rest, "expand ") {
				continue
			}
			tail, err := ptShlexPunct(rest[len("expand "):])
			if err != nil {
				continue // ValueError
			}
			if ptExpandTailOK(tail) {
				return true, true
			}
		}
	}
	return false, true
}

// ptWinPathName is str(PureWindowsPath(s).name); ok=false on other platforms.
// In a UNC path the server and share are the drive, never the name.
func ptWinPathName(s string) (string, bool) {
	if runtime.GOOS != "windows" {
		return "", false
	}
	isSep := func(r rune) bool { return r == '\\' || r == '/' }
	rs := []rune(s)
	drive := 0 // leading parts that belong to the drive
	if len(rs) >= 2 && isSep(rs[0]) && isSep(rs[1]) {
		drive = 2
	} else if len(rs) >= 2 && rs[1] == ':' {
		rs = rs[2:]
	}
	name := ""
	for i, part := range strings.FieldsFunc(string(rs), isSep) {
		if i >= drive && part != "." {
			name = part
		}
	}
	return name, true
}

// ptIsMeasureScript is `Path(p).is_absolute() and Path(p).resolve() ==
// Path(recovery_output.__file__).resolve().parent / 'measure.py'`.
func ptIsMeasureScript(p string) (same, sure bool) {
	if runtime.GOOS != "windows" {
		return false, false
	}
	isSep := func(r rune) bool { return r == '\\' || r == '/' }
	rs := []rune(p)
	unc := len(rs) >= 2 && isSep(rs[0]) && isSep(rs[1])
	if !unc {
		if len(rs) < 3 || rs[1] != ':' || !isSep(rs[2]) {
			return false, true // not absolute (no drive + root)
		}
		if !(rs[0] >= 'a' && rs[0] <= 'z' || rs[0] >= 'A' && rs[0] <= 'Z') {
			return false, true // a drive that is not a letter never equals the plugin's
		}
	}
	if strings.ContainsRune(p, 0) || strings.ContainsAny(p, `<>"|*`) || (!unc && strings.ContainsRune(p, '?')) {
		return false, true // resolve() raises or finds nothing
	}
	real, ok := ptResolveExisting(p)
	if !ok {
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			// resolve() keeps a path that does not exist, and an installation's
			// measure.py always exists: no need to look at the plugin files.
			return false, true
		}
		return false, false
	}
	dir, ok := ptRecoveryScriptsDir("recovery_output.py")
	if !ok {
		return false, false
	}
	expected := filepath.Join(dir, "measure.py")
	if _, err := os.Lstat(expected); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// measure.py is gone (cut-over): an existing script is never it.
			return false, true
		}
		return false, false
	}
	// WindowsPath equality compares the lower-cased strings.
	return strings.ToLower(real) == strings.ToLower(expected), true
}

// ptIsExpandCommand is recovery_output.is_expand_command(command).
func ptIsExpandCommand(command string) (isExpand, sure bool) {
	if pyStrLen(command) > 16_384 {
		return false, true
	}
	if is, sure := exIsToidxExpand(command); !sure { // the toidx form (ex_pointer.go)
		return false, false
	} else if is {
		return true, true
	}
	if strings.Contains(command, "expand ") { // a hint's `expand ` is literal text
		hint, ok := ptIsPrintedHint(command)
		if !ok {
			return false, false
		}
		if hint {
			return true, true
		}
	}
	tokens, err := ptShlexPunct(command)
	if err != nil {
		return false, true // ValueError
	}
	if len(tokens) >= 4 && tokens[2] == "--runtime" && ptRuntimeNameRe.MatchString(tokens[3]) {
		tokens = append(append([]string(nil), tokens[:2]...), tokens[4:]...)
	}
	if len(tokens) < 4 || tokens[2] != "expand" {
		return false, true
	}
	name, ok := ptWinPathName(tokens[0])
	if !ok {
		return false, false
	}
	if !ptPythonNameRe.MatchString(name) {
		return false, true
	}
	if !ptExpandTailOK(tokens[3:]) {
		return false, true
	}
	return ptIsMeasureScript(tokens[1])
}
