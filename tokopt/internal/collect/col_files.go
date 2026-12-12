package collect

// col_files.go (P2): transcript discovery of `tokopt collect`. Ports of
// sessions.py: _find_all_jsonl_files (7-27), _find_subagent_jsonl_files
// (30-48), _extract_skills_and_agents_from_subagent (51-98),
// _clean_project_name (260-283), _sidechain_path_reason (392-398),
// _session_dir_index (1918-1950), _session_copy_files (1953-1966),
// _session_subagent_files (1969-1995), _canonical_session_uuid (1998-2004).
//
// Directory listings use the unsorted Windows enumeration order (what
// os.scandir / Path.iterdir / Path.glob see); pathlib's glob is
// case-insensitive on Windows, so "*.jsonl" also matches "X.JSONL".

import (
	"bufio"
	"bytes"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// FindAllJSONL is _find_all_jsonl_files(None): every transcript, newest first.
func FindAllJSONL(e *store.ColEnv) []ColFile { return FindJSONLSince(e, math.Inf(-1)) }

// FindAllJSONLDays is _find_all_jsonl_files(days).
func FindAllJSONLDays(e *store.ColEnv, days int) []ColFile {
	now := float64(e.Now.UnixNano()) / 1e9
	return FindJSONLSince(e, now-float64(days)*86400)
}

func FindJSONLSince(e *store.ColEnv, cutoff float64) []ColFile {
	base := filepath.Join(e.ClaudeDir, "projects")
	if _, err := os.Stat(base); err != nil {
		return nil
	}
	projects, err := quality.ColListDir(base)
	if err != nil {
		store.ColFail("projects_dir_unreadable") // Path.iterdir() raises out of collect_sessions
	}
	var out []ColFile
	for _, pe := range projects {
		pdir := filepath.Join(base, pe.Name())
		if !quality.ColIsDir(pdir) {
			continue
		}
		children, err := quality.ColListDir(pdir)
		if err != nil {
			continue // pathlib's glob ignores an unreadable directory
		}
		for _, c := range children {
			if !ledger.ColGlobJSONL(c.Name()) {
				continue
			}
			jf := filepath.Join(pdir, c.Name())
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if m := keepwarm.ColStatMtime(st); m >= cutoff {
				out = append(out, ColFile{Path: jf, Mtime: m, Project: pe.Name(), size: st.Size()})
			}
		}
	}
	// Newest first. Copies of one session can share an mtime (a copy that kept
	// it, or a coarse clock tick), and the first one collected bills their
	// shared requests, so a tie never falls to listing order: the larger copy
	// (a resumed one holds its parent's history) goes first, then the path
	// (descending, as upstream's reverse sort).
	sort.Slice(out, func(a, b int) bool {
		x, y := out[a], out[b]
		if x.Mtime != y.Mtime {
			return x.Mtime > y.Mtime
		}
		if x.size != y.size {
			return x.size > y.size
		}
		return x.Path > y.Path
	})
	return out
}

// colSubagentGlob is "<dir>/*.jsonl" files with st_size > 0.
func colSubagentGlob(subDir string) []string {
	if !quality.ColIsDir(subDir) {
		return nil
	}
	ents, err := quality.ColListDir(subDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, c := range ents {
		if !ledger.ColGlobJSONL(c.Name()) {
			continue
		}
		jf := filepath.Join(subDir, c.Name())
		if st, err := os.Stat(jf); err == nil && st.Size() > 0 {
			out = append(out, jf)
		}
	}
	return out
}

// FindSubagentJSONL is _find_subagent_jsonl_files(path).
func FindSubagentJSONL(path string) []string {
	return colSubagentGlob(filepath.Join(filepath.Dir(path), platform.PathStem(path), "subagents"))
}

// colCanonicalSessionUUID is _canonical_session_uuid(path) ("" = None).
func colCanonicalSessionUUID(path string) string {
	if path == "" {
		return ""
	}
	return pyx.ExtractSessionUUID(platform.PathStem(path))
}

// colSessionDirIdx is measure._SESSION_DIR_INDEX (one entry, 60 s).
var colSessionDirIdx struct {
	key string
	at  float64
	idx map[string][]string
	set bool
}

const colSessionDirIndexTTL = 60.0

// colSessionDirIndex is _session_dir_index(projects_dir).
func colSessionDirIndex(e *store.ColEnv, projectsDir string) map[string][]string {
	now := ledger.Monotonic(e)
	c := &colSessionDirIdx
	if c.set && c.key == projectsDir && now-c.at < colSessionDirIndexTTL {
		return c.idx
	}
	index := map[string][]string{}
	ents, _ := quality.ColListDir(projectsDir)
	for _, pe := range ents {
		proj := filepath.Join(projectsDir, pe.Name())
		if !quality.ColIsDir(proj) { // DirEntry.is_dir() follows symlinks
			continue
		}
		children, err := quality.ColListDir(proj)
		if err != nil {
			continue
		}
		found := map[string]bool{}
		for _, ch := range children {
			name := ch.Name()
			if strings.HasSuffix(name, ".jsonl") {
				name = name[:len(name)-6]
			}
			if !found[name] && colCanonicalSessionUUID(name) != "" {
				found[name] = true
				index[name] = append(index[name], proj)
			}
		}
	}
	c.key, c.at, c.idx, c.set = projectsDir, now, index, true
	return index
}

// colProjectsDirOf: (projects_dir, ok) where ok is
// `_canonical_session_uuid(path) and projects_dir.name == "projects"`.
func colProjectsDirOf(path string) (string, bool) {
	pd := filepath.Dir(filepath.Dir(path))
	return pd, colCanonicalSessionUUID(path) != "" && filepath.Base(pd) == "projects"
}

// colSessionCopyFiles is _session_copy_files(path).
func colSessionCopyFiles(e *store.ColEnv, path string) []string {
	pd, ok := colProjectsDirOf(path)
	if !ok {
		return nil
	}
	var copies []string
	parent, name := filepath.Dir(path), filepath.Base(path)
	for _, sib := range colSessionDirIndex(e, pd)[platform.PathStem(path)] {
		cp := filepath.Join(sib, name)
		if !quality.ColSamePath(sib, parent) && ledger.ColIsFile(cp) {
			copies = append(copies, cp)
		}
	}
	return copies
}

// colSessionSubagentFiles is _session_subagent_files(path).
func colSessionSubagentFiles(e *store.ColEnv, path string) []string {
	files := FindSubagentJSONL(path)
	seen := map[string]bool{}
	for _, f := range files {
		seen[filepath.Base(f)] = true
	}
	pd, ok := colProjectsDirOf(path)
	if !ok {
		return files
	}
	stem, parent := platform.PathStem(path), filepath.Dir(path)
	for _, sib := range colSessionDirIndex(e, pd)[stem] {
		if quality.ColSamePath(sib, parent) {
			continue
		}
		for _, jf := range colSubagentGlob(filepath.Join(sib, stem, "subagents")) {
			if n := filepath.Base(jf); !seen[n] {
				files = append(files, jf)
				seen[n] = true
			}
		}
	}
	return files
}

var colUsersPrefixRe = pyx.LazyRe(`^-Users-[^-]+-?`)

// CleanProjectName is _clean_project_name(raw).
func CleanProjectName(raw string) string {
	if raw == "" {
		return "unknown"
	}
	cleaned := colUsersPrefixRe().ReplaceAllString(raw, "")
	if cleaned == "" {
		return "home"
	}
	var parts []string
	for _, p := range strings.Split(cleaned, "-") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "home"
	}
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, "/")
}

// ---- _extract_skills_and_agents_from_subagent ---------------------------------

// EachRawLine is transcript_stream._raw_lines: lines split on "\n" only,
// a line longer than LINE_BYTES (newline included) skipped.
func EachRawLine(r io.Reader, yield func(line []byte)) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			big := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = br.ReadSlice('\n')
				big = append(big, line...)
			}
			line = big
		}
		if len(line) > 0 && len(line) <= transcript.LineBytes {
			yield(line)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// CountKey is d[k] = d.get(k, 0) + 1 on an ordered dict.
func CountKey(o pyx.Dict, k string) pyx.Dict {
	for i := range o {
		if o[i].K == k {
			o[i].V = o[i].V.(int64) + 1
			return o
		}
	}
	return append(o, pyx.DictItem{K: k, V: int64(1)})
}

// colExtractSkillsAndAgentsFromSubagent is
// _extract_skills_and_agents_from_subagent(path): {skill: n}, {agent type: n}.
func colExtractSkillsAndAgentsFromSubagent(e *store.ColEnv, path string) (skills, agents pyx.Dict) {
	if s, a, ok := colSkillsPrefetched(path); ok { // read ahead by collect's loop (col_prefetch.go)
		return s, a
	}
	return colExtractSkillsAndAgentsRead(e, path)
}

// colExtractSkillsAndAgentsRead reads what colExtractSkillsAndAgentsFromSubagent returns.
func colExtractSkillsAndAgentsRead(e *store.ColEnv, path string) (skills, agents pyx.Dict) {
	skills, agents = pyx.Dict{}, pyx.Dict{}
	st, err := os.Stat(path)
	if err != nil {
		return // open_transcript's stat raises OSError: caught
	}
	var f io.ReadCloser
	if st.Size() > transcript.LargeBytes {
		f, err = quality.ColTSOpenIndexed(path) // open_transcript reads the transcript index
	} else {
		f, err = os.Open(path)
	}
	if err != nil {
		return
	}
	defer f.Close()
	var sm pyx.SurMasker // a stand-in that becomes a skill or agent key hands off
	EachRawLine(f, func(line []byte) {
		// Only an assistant record with a tool_use block counts. Without a \u
		// escape both words can only be spelled literally.
		if !bytes.Contains(line, []byte(`\u`)) &&
			(!bytes.Contains(line, []byte("tool_use")) || !bytes.Contains(line, []byte("assistant"))) {
			return
		}
		if !utf8.Valid(line) {
			// decode(errors="replace") feeds U+FFFD into the names; not reproduced.
			store.ColFail("subagent_line_invalid_utf8")
		}
		if utf8.RuneCount(line) > transcript.MaxLineChars {
			return
		}
		v, err := sm.Loads(string(line))
		if err == pyx.ErrPyJSONUnsure {
			store.ColFail("subagent_json_unsure")
		}
		rec, ok := v.(pyx.Dict)
		if err != nil || !ok || pyx.DictGetOr(rec, "type", nil) != "assistant" {
			return
		}
		msg, ok := pyx.DictGetOr(rec, "message", pyx.Dict{}).(pyx.Dict)
		if !ok {
			return
		}
		content, ok := pyx.DictGetOr(msg, "content", []any{}).([]any)
		if !ok {
			return
		}
		for _, b := range content {
			block, ok := b.(pyx.Dict)
			if !ok || pyx.DictGetOr(block, "type", nil) != "tool_use" {
				continue
			}
			name := pyx.DictGetOr(block, "name", "")
			inp, ok := pyx.DictGetOr(block, "input", pyx.Dict{}).(pyx.Dict)
			if !ok {
				inp = pyx.Dict{}
			}
			switch {
			case name == "Skill":
				k, isStr := pyx.DictGetOr(inp, "skill", "unknown").(string)
				if !isStr {
					store.ColFail("subagent_skill_not_str") // a non-str dict key (or a TypeError)
				}
				if sm.Leaked(k) {
					store.ColFail("subagent_lone_surrogate")
				}
				skills = CountKey(skills, k)
			case name == "Task" || name == "Agent":
				k, isStr := pyx.DictGetOr(inp, "subagent_type", "unknown").(string)
				if !isStr {
					store.ColFail("subagent_agent_type_not_str")
				}
				if sm.Leaked(k) {
					store.ColFail("subagent_lone_surrogate")
				}
				agents = CountKey(agents, k)
			}
		}
	})
	return
}
