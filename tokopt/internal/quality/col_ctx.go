package quality

// col_ctx.go (P2): the `tokopt compute` context built natively, in place of
// native_compute._write_ctx (native_compute.py:111-193): rate cards per model
// string (col_ctx_price.go), the installed skills sessions._resolve_installed_skill
// reads (the skills half of audit.measure_components, audit.py:762-860, with
// runtime._skill_scan_dirs / _project_claude_dir, runtime.py:766-806), and the
// UTC-offset table of native_compute._tz_table built from Go's time.Local
// (Windows: GetTimeZoneInformation, the current rule for every year, as the
// C runtime's localtime does), or from the C runtime's own reading of TZ when
// that is set (colTZWall, mt_crttz_windows.go).
//
// One context per process (collect is one process): cards are added for the
// model strings computeSession asks for, and computeCtx.prepare re-run.

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// colSkillScanDirs is runtime._skill_scan_dirs().
func colSkillScanDirs(e *store.ColEnv) []string {
	dirs := []string{filepath.Join(e.ClaudeDir, "skills")}
	if e.Cwd == "" {
		return dirs
	}
	proj := filepath.Join(e.Cwd, ".claude")
	lst, lerr := os.Lstat(proj)
	if !ColIsDir(proj) || lerr != nil || lst.Mode()&os.ModeSymlink != 0 {
		return dirs
	}
	if !ColSamePath(ColResolve(proj), ColResolve(e.ClaudeDir)) {
		dirs = append(dirs, filepath.Join(proj, "skills"))
	}
	return dirs
}

// ColResolve is Path.resolve() (strict=False).
func ColResolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// ColScanSkills is measure_components()["skills"] names / name_to_dir.
// ok=false is a scan that raises (an unlistable skills dir): Python's
// _resolve_installed_skill then resolves nothing.
func ColScanSkills(e *store.ColEnv) (ok bool, names []string, nameToDir map[string]string) {
	nameToDir = map[string]string{}
	seen := map[string]bool{}
	for _, sdir := range colSkillScanDirs(e) {
		if _, err := os.Stat(sdir); err != nil {
			continue
		}
		ents, err := ColListDir(sdir)
		if err != nil {
			return false, []string{}, map[string]string{}
		}
		// sorted(iterdir()): WindowsPath order compares lowered parts.
		sort.SliceStable(ents, func(a, b int) bool {
			return strings.ToLower(ents[a].Name()) < strings.ToLower(ents[b].Name())
		})
		for _, it := range ents {
			item := filepath.Join(sdir, it.Name())
			skillMD := filepath.Join(item, "SKILL.md")
			if !ColIsDir(item) {
				continue
			}
			if _, err := os.Stat(skillMD); err != nil {
				continue
			}
			if !seen[it.Name()] {
				seen[it.Name()] = true
				names = append(names, it.Name())
			}
			content, readable := colReadTextPrefix(skillMD, 4000)
			if !readable || !strings.HasPrefix(content, "---") {
				continue
			}
			end := strings.Index(content[3:], "---")
			if end < 0 {
				continue
			}
			for _, line := range strings.Split(content[3:3+end], "\n") {
				stripped := pyx.StripSpace(line)
				if !strings.HasPrefix(stripped, "name:") {
					continue
				}
				fm := strings.Trim(strings.Trim(pyx.StripSpace(stripped[5:]), `"`), "'")
				if fm != "" && fm != it.Name() {
					nameToDir[fm] = it.Name()
				}
			}
		}
	}
	sort.Strings(names)
	if names == nil {
		names = []string{}
	}
	return true, names, nameToDir
}

// colReadTextPrefix is open(p, encoding="utf-8").read(n) (universal
// newlines): readable=false when Python raises OSError or
// UnicodeDecodeError. TextIOWrapper decodes 8192-byte chunks until it holds
// n characters, so only bytes in those chunks can raise.
func colReadTextPrefix(p string, n int) (string, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var buf []byte
	chunk := make([]byte, 8192)
	good := 0 // bytes of buf that decode (a trailing partial sequence waits)
	for {
		k, err := io.ReadFull(f, chunk)
		eof := k == 0
		buf = append(buf, chunk[:k]...)
		for good < len(buf) {
			r, size := utf8.DecodeRune(buf[good:])
			if r == utf8.RuneError && size <= 1 {
				if !eof && !utf8.FullRune(buf[good:]) {
					break // incomplete at the chunk end: decoded with the next chunk
				}
				return "", false
			}
			good += size
		}
		if eof {
			if good < len(buf) {
				return "", false
			}
			break
		}
		text := ColUniversalNewlines(string(buf[:good]))
		if strings.HasSuffix(text, "\n") && strings.HasSuffix(string(buf[:good]), "\r") {
			text = text[:len(text)-1] // a trailing "\r" waits for a possible "\n"
		}
		if utf8.RuneCountInString(text) >= n {
			break
		}
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return "", false
		}
	}
	return pyx.RuneHead(ColUniversalNewlines(string(buf[:good])), n), true
}

// ColUniversalNewlines is text-mode newline translation ("\r\n", "\r" -> "\n").
func ColUniversalNewlines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
