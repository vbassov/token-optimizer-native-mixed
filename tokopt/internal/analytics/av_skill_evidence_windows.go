//go:build windows

package analytics

// av_skill_evidence_windows.go: what has to hold before a skill is offered for
// archiving: usage history old enough, no file that names it, for a
// "duplicate" the same content as the plugin's copy, and a digest of the
// content that was offered.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// avHistoryCovers: trends.db recorded a session from cutoff or before.
// Transcripts are no evidence: they may have been cleaned up.
func avHistoryCovers(db *platform.SQLDB, cutoff string) bool {
	return len(avQuery(db, "SELECT 1 FROM session_log WHERE date >= '2000' AND date <= ? LIMIT 1", cutoff)) > 0
}

const avSkillMaxFile = 2 << 20

// avReadBounded reads a regular file of at most avSkillMaxFile bytes.
func avReadBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > avSkillMaxFile {
		return nil, errors.New("not a file of a size this reads")
	}
	return io.ReadAll(io.LimitReader(f, avSkillMaxFile))
}

func avIsLinkMode(m fs.FileMode) bool { return m&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

// ---- duplicates ---------------------------------------------------------------

// AvSkillDuplicate reports whether the local skill folder only repeats one of
// the plugin folders: a link to it, or nothing but a SKILL.md equal to its
// (line endings aside). why says what keeps a copy that does not.
func AvSkillDuplicate(local string, pluginDirs []string) (dup bool, why string) {
	for _, p := range pluginDirs {
		same, w := avSameSkill(local, p)
		if same {
			return true, ""
		}
		if why == "" {
			why = w
		}
	}
	return false, why
}

func avSameSkill(local, plugin string) (bool, string) {
	st, err := os.Lstat(local)
	if err != nil {
		return false, "local copy could not be read"
	}
	a, errA := os.Stat(local)
	b, errB := os.Stat(plugin)
	if errA == nil && errB == nil && os.SameFile(a, b) {
		if avIsLinkMode(st.Mode()) {
			return true, ""
		}
		return false, "it is the plugin's own folder"
	}
	entries, err := os.ReadDir(local)
	if err != nil {
		return false, "local copy could not be listed"
	}
	var extra []string
	for _, e := range entries {
		if n := e.Name(); n != "SKILL.md" && !strings.HasPrefix(n, ".") {
			extra = append(extra, n)
		}
	}
	if len(extra) > 0 {
		sort.Slice(extra, func(i, j int) bool { return strings.ToUpper(extra[i]) < strings.ToUpper(extra[j]) })
		return false, "local copy has extra files (" + strings.Join(extra[:min(3, len(extra))], ", ") + ")"
	}
	mine, err1 := avReadBounded(filepath.Join(local, "SKILL.md"))
	theirs, err2 := avReadBounded(filepath.Join(plugin, "SKILL.md"))
	if err1 != nil || err2 != nil {
		return false, "SKILL.md could not be compared with the plugin's copy"
	}
	lf := func(b []byte) []byte {
		return bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("\r"), []byte("\n"))
	}
	if !bytes.Equal(lf(mine), lf(theirs)) {
		return false, "SKILL.md differs from the plugin's copy"
	}
	return true, ""
}

// avPluginSkillDirs is the skill folders of the enabled installed plugins, by
// folder name.
func avPluginSkillDirs(x *AvCtx) map[string][]string {
	read := func(path, key string) (pyx.Dict, bool) {
		f := platform.ReadJSONQuiet(path, false)
		o, _ := f.V.(pyx.Dict)
		v, has := pyx.DictGet(o, key)
		d, _ := v.(pyx.Dict)
		return d, f.State == platform.JsonFileOK && has && v != nil
	}
	enabled, haveEnabled := read(settings.SsSettingsPath(x.C), "enabledPlugins")
	plugins, _ := read(filepath.Join(x.C.Env.ClaudeDir, "plugins", "installed_plugins.json"), "plugins")
	out := map[string][]string{}
	for _, kv := range plugins {
		if haveEnabled && !pyx.PtQTruthy(pyx.DictGetOr(enabled, kv.K, false)) {
			continue
		}
		installs, _ := kv.V.([]any)
		for _, i := range installs {
			inst, _ := i.(pyx.Dict)
			path, _ := pyx.DictGetOr(inst, "installPath", nil).(string)
			if path == "" {
				continue
			}
			entries, err := os.ReadDir(filepath.Join(path, "skills"))
			if err != nil {
				continue
			}
			for _, e := range entries {
				dir := filepath.Join(path, "skills", e.Name())
				if platform.IsFileFollow(filepath.Join(dir, "SKILL.md")) {
					out[e.Name()] = append(out[e.Name()], dir)
				}
			}
		}
	}
	return out
}

// ---- content digest -----------------------------------------------------------

const (
	avDigestMaxFiles = 2000
	avDigestMaxBytes = 32 << 20
)

// AvSkillDigest identifies what a skill folder holds: names, file contents and
// link targets (a linked folder is followed at the top only). ok=false: it
// could not all be read.
func AvSkillDigest(dir string) (string, bool) {
	h := sha256.New()
	add := func(kind, name, value string) { _, _ = io.WriteString(h, kind+"\x00"+name+"\x00"+value+"\x00") }
	st, err := os.Lstat(dir)
	if err != nil {
		return "", false
	}
	if avIsLinkMode(st.Mode()) {
		target, _ := os.Readlink(dir)
		add("L", "", target)
	}
	files, total := 0, 0
	var walk func(d, rel string, depth int) bool
	walk = func(d, rel string, depth int) bool {
		entries, err := os.ReadDir(d) // sorted by name
		if err != nil || depth > 16 {
			return false
		}
		for _, e := range entries {
			if e.Name() == "__pycache__" {
				continue
			}
			p, r := filepath.Join(d, e.Name()), rel+"/"+e.Name()
			switch {
			case avIsLinkMode(e.Type()) && platform.IsDirFollow(p):
				target, _ := os.Readlink(p)
				add("L", r, target)
			case e.IsDir():
				add("D", r, "")
				if !walk(p, r, depth+1) {
					return false
				}
			default:
				data, err := avReadBounded(p)
				files, total = files+1, total+len(data)
				if err != nil || files > avDigestMaxFiles || total > avDigestMaxBytes {
					return false
				}
				sum := sha256.Sum256(data)
				add("F", r, hex.EncodeToString(sum[:]))
			}
		}
		return true
	}
	if !walk(dir, "", 0) {
		return "", false
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// ---- references ---------------------------------------------------------------

const avRefMaxFiles = 5000

var (
	avImportRe = pyx.LazyRe("(?m)(?:^|[ \\t])@([^ \\t\\r\\n`]+)")
	avRefExts  = map[string]bool{".md": true, ".txt": true, ".py": true, ".sh": true, ".ps1": true, ".js": true, ".ts": true,
		".mjs": true, ".cjs": true, ".json": true, ".yaml": true, ".yml": true, ".toml": true}
	avRefSkipDirs = map[string]bool{"node_modules": true, ".git": true, "__pycache__": true, "venv": true, ".venv": true}
)

type avRefScan struct {
	want    map[string][]string // skill folder -> the lower-case names it goes by
	found   map[string]bool
	seen    map[string]bool // instruction files read
	files   int
	problem string // a path that could not be checked
}

// avSkillReferences is the folders of want that the user's instructions,
// settings commands, commands, agents or another skill name. problem is a path
// that could not be checked: then nothing may be taken as unreferenced.
// Other projects and plugin files are not read.
func avSkillReferences(x *AvCtx, want map[string][]string) (found map[string]bool, problem string) {
	s := &avRefScan{want: want, found: map[string]bool{}, seen: map[string]bool{}}
	claude := x.C.Env.ClaudeDir
	roots := []string{claude}
	instructions := []string{filepath.Join(claude, "CLAUDE.md"), filepath.Join(claude, "CLAUDE.local.md")}
	if cwd := x.C.Env.Cwd; cwd != "" {
		instructions = append(instructions, filepath.Join(cwd, "CLAUDE.md"), filepath.Join(cwd, "CLAUDE.local.md"),
			filepath.Join(cwd, ".claude", "CLAUDE.md"))
		// from the home folder the project's .claude is the user's own
		a, errA := os.Stat(claude)
		b, errB := os.Stat(filepath.Join(cwd, ".claude"))
		if errA == nil && errB == nil && !os.SameFile(a, b) {
			roots = append(roots, filepath.Join(cwd, ".claude"))
		}
	}
	for _, p := range instructions {
		s.instructions(p, 0)
	}
	for i, root := range roots {
		for _, sub := range []string{"rules", "commands", "agents"} {
			s.tree(filepath.Join(root, sub), "", 0)
		}
		s.settings(filepath.Join(root, "settings.json"))
		s.settings(filepath.Join(root, "settings.local.json"))
		skills := filepath.Join(root, "skills")
		entries, err := os.ReadDir(skills)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.problem = skills
		}
		for _, e := range entries {
			if p := filepath.Join(skills, e.Name()); platform.IsDirFollow(p) {
				owner := ""
				if i == 0 {
					owner = e.Name() // its own files do not count
				}
				s.tree(p, owner, 0)
			}
		}
	}
	return s.found, s.problem
}

// file reads path and counts the names in it; "" when there is nothing.
func (s *avRefScan) file(path, owner string) string {
	if s.problem != "" {
		return ""
	}
	data, err := avReadBounded(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	s.files++
	if err != nil || s.files > avRefMaxFiles {
		s.problem = path
		return ""
	}
	s.text(string(data), owner)
	return string(data)
}

func (s *avRefScan) text(t, owner string) {
	t = strings.ToLower(t)
	for dir, names := range s.want {
		if dir == owner || s.found[dir] {
			continue
		}
		for _, n := range names {
			if avHasName(t, n) {
				s.found[dir] = true
				break
			}
		}
	}
}

// avHasName: name appears in text as a whole token.
func avHasName(text, name string) bool {
	part := func(r rune) bool { return r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }
	for from := 0; name != ""; {
		i := strings.Index(text[from:], name)
		if i < 0 {
			break
		}
		i += from
		before, _ := utf8.DecodeLastRuneInString(text[:i])
		after, _ := utf8.DecodeRuneInString(text[i+len(name):])
		if !part(before) && !part(after) {
			return true
		}
		from = i + 1
	}
	return false
}

// instructions reads a CLAUDE.md and the files it imports with @path.
func (s *avRefScan) instructions(path string, depth int) {
	key := strings.ToLower(filepath.Clean(path))
	if s.seen[key] {
		return
	}
	s.seen[key] = true
	text := s.file(path, "")
	if depth >= 5 {
		return
	}
	for _, m := range avImportRe().FindAllStringSubmatch(text, -1) {
		p := strings.TrimRight(m[1], `.,;:)]}"'`)
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, _ := platform.UserHome()
			p = filepath.Join(home, rest)
		} else if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(path), p)
		}
		if platform.IsFileFollow(p) {
			s.instructions(p, depth+1)
		}
	}
}

func (s *avRefScan) tree(dir, owner string, depth int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.problem = dir
		}
		return
	}
	for _, e := range entries {
		if s.problem != "" {
			return
		}
		p := filepath.Join(dir, e.Name())
		switch {
		case e.IsDir() || avIsLinkMode(e.Type()) && platform.IsDirFollow(p):
			if avRefSkipDirs[e.Name()] {
				continue
			}
			if depth >= 8 {
				s.problem = p
				return
			}
			s.tree(p, owner, depth+1)
		case avRefExts[strings.ToLower(filepath.Ext(p))]:
			s.file(p, owner)
		}
	}
}

// settings counts the names in the commands of a settings file (hooks and the
// status line), not in the rest of it.
func (s *avRefScan) settings(path string) {
	data, err := avReadBounded(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	v, jerr := pyx.Loads(string(bytes.TrimPrefix(data, []byte("\ufeff"))))
	o, isObj := v.(pyx.Dict)
	if err != nil || jerr != nil || !isObj {
		s.problem = path
		return
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			s.text(x, "")
		case []any:
			for _, e := range x {
				walk(e)
			}
		case pyx.Dict:
			for _, kv := range x {
				walk(kv.V)
			}
		}
	}
	walk(pyx.DictGetOr(o, "hooks", nil))
	walk(pyx.DictGetOr(o, "statusLine", nil))
}
