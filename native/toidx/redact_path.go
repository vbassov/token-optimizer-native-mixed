package main

// redact_path.go: the explicit pattern-file path of
// credential_patterns._resolve_custom_patterns_path,
// Path(os.path.expanduser(os.path.expandvars(raw))), for Windows (ntpath and
// WindowsPath). What it does not follow exactly is a hand-off (rdWhyCustom):
// "~user", a home without USERPROFILE, a variable name whose lookup may
// differ (non-ASCII, "=", NUL), UNC and device paths, ".." components and
// the spellings rdPlainAbsPath refuses. A path pathlib does not call
// absolute fails the load (rdWhyCustomFailed), as in Python.

import (
	"os"
	"runtime"
	"strings"
	"unicode/utf8"
)

// rdExpandPath turns the stripped, unquoted setting into str(path).
func rdExpandPath(raw string) (string, string) {
	if runtime.GOOS != "windows" {
		if strings.ContainsAny(raw, "$%") || strings.HasPrefix(raw, "~") || !rdPlainAbsPath(raw) {
			return "", rdWhyCustom
		}
		return raw, ""
	}
	p, ok := rdNtExpandVars(raw)
	if !ok {
		return "", rdWhyCustom
	}
	if p, ok = rdNtExpandUser(p); !ok {
		return "", rdWhyCustom
	}
	return rdWindowsPathStr(p)
}

// rdNtExpandVars is ntpath.expandvars for a str path: %VAR%, $VAR, ${VAR},
// "%%" and "$$", nothing inside single quotes, unknown variables left as
// written. ok=false when a variable name is one whose lookup this port does
// not reproduce.
func rdNtExpandVars(path string) (string, bool) {
	if !strings.ContainsAny(path, "$%") {
		return path, true
	}
	const varchars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	var res strings.Builder
	index, pathlen := 0, len(path)
	for index < pathlen {
		c := path[index]
		switch {
		case c == '\'': // no expansion within single quotes
			path = path[index+1:]
			pathlen = len(path)
			if j := strings.IndexByte(path, '\''); j >= 0 {
				index = j
				res.WriteByte('\'')
				res.WriteString(path[:index+1])
			} else {
				res.WriteByte('\'')
				res.WriteString(path)
				index = pathlen - 1
			}
		case c == '%':
			if index+1 < pathlen && path[index+1] == '%' {
				res.WriteByte('%')
				index++
				break
			}
			path = path[index+1:]
			pathlen = len(path)
			j := strings.IndexByte(path, '%')
			if j < 0 {
				res.WriteByte('%')
				res.WriteString(path)
				index = pathlen - 1
				break
			}
			index = j
			name := path[:index]
			val, found, sure := rdEnvironGet(name)
			if !sure {
				return "", false
			}
			if !found {
				val = "%" + name + "%"
			}
			res.WriteString(val)
		case c == '$':
			switch {
			case index+1 < pathlen && path[index+1] == '$':
				res.WriteByte('$')
				index++
			case index+1 < pathlen && path[index+1] == '{':
				path = path[index+2:]
				pathlen = len(path)
				j := strings.IndexByte(path, '}')
				if j < 0 {
					res.WriteString("${")
					res.WriteString(path)
					index = pathlen - 1
					break
				}
				index = j
				name := path[:index]
				val, found, sure := rdEnvironGet(name)
				if !sure {
					return "", false
				}
				if !found {
					val = "${" + name + "}"
				}
				res.WriteString(val)
			default:
				index++
				start := index
				for index < pathlen && strings.IndexByte(varchars, path[index]) >= 0 {
					index++
				}
				name := path[start:index]
				val, found, sure := rdEnvironGet(name)
				if !sure {
					return "", false
				}
				if !found {
					val = "$" + name
				}
				res.WriteString(val)
				if index < pathlen {
					index-- // the character after the name is copied next
				}
			}
		default:
			res.WriteByte(c)
		}
		index++
	}
	return res.String(), true
}

// rdEnvironGet is os.environ[name] on Windows (keys compared upper-cased):
// sure=false for names whose lookup may differ from Go's (non-ASCII case
// folding, "=" entries Python leaves out of os.environ, NUL).
func rdEnvironGet(name string) (val string, found, sure bool) {
	if name == "" {
		return "", false, true
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; c >= 0x80 || c == '=' || c == 0 {
			return "", false, false
		}
	}
	val, found = os.LookupEnv(name)
	return val, found, true
}

// rdNtExpandUser is ntpath.expanduser (Python 3.8+) for "~" alone or "~\...":
// USERPROFILE replaces the "~". ok=false for "~user" and for a missing
// USERPROFILE (HOMEDRIVE/HOMEPATH fallback): not followed.
func rdNtExpandUser(path string) (string, bool) {
	if !strings.HasPrefix(path, "~") {
		return path, true
	}
	i := 1
	for i < len(path) && path[i] != '\\' && path[i] != '/' {
		i++
	}
	if i != 1 {
		return "", false
	}
	home, ok := os.LookupEnv("USERPROFILE")
	if !ok {
		return "", false
	}
	return home + path[i:], true
}

// rdWindowsPathStr is str(WindowsPath(p)) when is_absolute() holds: the
// drive, one backslash, and the parts with "" and "." dropped. why is
// rdWhyCustomFailed for a path pathlib does not call absolute.
func rdWindowsPathStr(p string) (string, string) {
	if !utf8.ValidString(p) || strings.ContainsRune(p, 0) {
		return "", rdWhyCustom
	}
	sep := func(b byte) bool { return b == '\\' || b == '/' }
	if len(p) >= 2 && sep(p[0]) && sep(p[1]) {
		return "", rdWhyCustom // UNC and device paths: not followed
	}
	if len(p) < 2 || p[1] != ':' {
		return "", rdWhyCustomFailed // no drive ("x", "\x"): not absolute
	}
	if len(p) < 3 || !sep(p[2]) {
		return "", rdWhyCustomFailed // "C:x": drive-relative, not absolute
	}
	if !(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		return "", rdWhyCustom
	}
	var parts []string
	for _, part := range strings.FieldsFunc(p[3:], func(r rune) bool { return r == '\\' || r == '/' }) {
		switch part {
		case ".":
			continue
		case "..":
			return "", rdWhyCustom // pathlib keeps it; Go's long-path handling may not
		}
		parts = append(parts, part)
	}
	out := p[:2] + `\` + strings.Join(parts, `\`)
	if !rdPlainAbsPath(out) {
		return "", rdWhyCustom
	}
	return out, ""
}
