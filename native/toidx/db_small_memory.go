package main

// db_small_memory.go: the memory_review card (unit "small-memory"): the
// lightweight memory health block of generate_standalone_dashboard
// (_measure/dashboard.py, the mr_data block) with audit._mr_parse_memory_index,
// audit._mr_scan_topic_files and measure._MR_MEMORY_LINE_LIMIT /
// _MR_LINK_RE. It reads components["memory_md"] of the snapshot unit.
// target is returned raw: dbSanitize applies _display_path.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

const dbMRLineLimit = 200

// dbMRLinkRe is measure._MR_LINK_RE (compiled on first use: a translation
// problem hands off instead of failing at start-up).
var dbMRLinkRe = sync.OnceValues(func() (*regexp2.Regexp, error) {
	return reCompile(`\[([^\]]*)\]\((?!https?://)([^)]+\.md)\)`, 0)
})

func init() {
	dbRegister(dbUnit{
		ID:    "small-memory",
		Keys:  []string{"memory_review"},
		Deps:  []string{"snapshot"},
		Build: dbSmallMemoryBuild,
	})
}

func dbSmallMemoryBuild(c *dbCtx) (jsonObj, error) {
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snapshot, _ := dbGet(res, "snapshot")
	components, _ := dbGet(snapshot, "components")
	return jsonObj{{"memory_review", dbSmallMemoryReview(components)}}, nil
}

// dbMRAbort is an exception the block's `except Exception: pass` swallows
// (memory_review stays None).
type dbMRAbort struct{}

// dbSmallMemoryReview is the mr_data block; nil is None.
func dbSmallMemoryReview(components any) (out any) {
	if _, aborted := catchAs[dbMRAbort](func() { out = dbSmallMemoryReviewRaw(components) }); aborted {
		return nil
	}
	return out
}

func dbSmallMemoryReviewRaw(components any) (out any) {
	comps, ok := components.(jsonObj)
	if !ok {
		panic(dbMRAbort{}) // components.get on a non-dict
	}
	mem := ptQGet(comps, "memory_md", jsonObj{})
	memObj, ok := mem.(jsonObj)
	if !ok {
		panic(dbMRAbort{})
	}
	if !dbTruthy(ptQGet(memObj, "exists", nil)) || !dbTruthy(ptQGet(memObj, "path", nil)) {
		return nil
	}
	raw, isStr := ptQGet(memObj, "path", nil).(string)
	if !isStr {
		panic(dbMRAbort{}) // Path(non-str): TypeError
	}
	memPath := dbMRPathStr(raw)
	totalLines, entries, targets := dbMRParseIndex(memPath)
	files := dbMRScanTopicFiles(filepath.Dir(memPath))
	filesSet := map[string]bool{}
	for _, f := range files {
		filesSet[f] = true
	}
	linked := map[string]bool{}
	broken := int64(0)
	for _, t := range targets {
		name := dbMRPathName(t)
		linked[name] = true
		if !filesSet[name] {
			broken++
		}
	}
	orphans, linkedFiles := int64(0), int64(0)
	for f := range filesSet {
		if linked[f] {
			linkedFiles++
		} else {
			orphans++
		}
	}
	over := max(0, totalLines-dbMRLineLimit)
	medium := int64(0)
	if totalLines > dbMRLineLimit {
		medium++
	}
	if broken > 0 {
		medium++
	}
	return jsonObj{
		{"target", memPath},
		{"total_lines", totalLines},
		{"entry_count", entries},
		{"topic_files_count", int64(len(files))},
		{"linked_files_count", linkedFiles},
		{"findings", []any{}},
		{"severity_counts", jsonObj{{"high", int64(0)}, {"medium", medium}, {"low", orphans}}},
		{"savings", jsonObj{{"total_tokens", over * 15}, {"by_category", jsonObj{}}}},
		{"truncated", totalLines > dbMRLineLimit},
		{"truncated_lines", over},
	}
}

// dbMRPathStr is str(Path(p)) on Windows for the spellings that need no more
// than "/" -> "\"; anything pathlib would rewrite further is refused.
func dbMRPathStr(p string) string {
	s := strings.ReplaceAll(p, "/", `\`)
	vol := filepath.VolumeName(s)
	rest := s[len(vol):]
	if strings.HasPrefix(vol, `\\`) || strings.Contains(rest, `\\`) || strings.Contains(rest+`\`, `\.\`) ||
		(len(rest) > 1 && strings.HasSuffix(rest, `\`)) || (vol != "" && !strings.HasPrefix(rest, `\`)) {
		ptQFail("db_small_memory_path_spelling")
	}
	return s
}

// dbMRPathName is Path(target).name on Windows: the last part after the
// drive, with "/" and "\" as separators, empty and "." parts dropped.
func dbMRPathName(t string) string {
	if strings.HasPrefix(t, "//") || strings.HasPrefix(t, `\\`) || strings.HasPrefix(t, `/\`) || strings.HasPrefix(t, `\/`) {
		ptQFail("db_small_memory_unc_link") // UNC drive parsing
	}
	s := strings.ReplaceAll(t, "/", `\`)
	s = s[len(filepath.VolumeName(s)):]
	name := ""
	for _, part := range strings.Split(s, `\`) {
		if part != "" && part != "." {
			name = part
		}
	}
	return name
}

// dbMRParseIndex is _mr_parse_memory_index(filepath) reduced to what the card
// reads: total_lines, len(entries) and every link target of links_all.
func dbMRParseIndex(path string) (totalLines, entries int64, targets []string) {
	if !ptQExists(path) {
		return 0, 0, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		panic(dbMRAbort{}) // open() raised
	}
	if !utf8.Valid(data) {
		ptQFail("db_small_memory_not_utf8") // errors="replace" substitution not reproduced
	}
	// Universal newlines: "\r\n" and "\r" read as "\n"; readlines splits after each "\n".
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	if text == "" {
		return 0, 0, nil
	}
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, line := range lines {
		stripped := strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(stripped, "## "):
			entries++
		case strings.HasPrefix(stripped, "# "):
		default:
			re, err := dbMRLinkRe()
			if err != nil {
				ptQFail("db_small_memory_regex")
			}
			ms, err := pyreFindAllRunes(re, []rune(stripped))
			if err != nil {
				ptQFail("db_small_memory_regex")
			}
			for _, m := range ms {
				targets = append(targets, m.GroupByNumber(2).String())
			}
		}
	}
	return int64(len(lines)), entries, targets
}

// dbMRScanTopicFiles is _mr_scan_topic_files(memory_dir): the names
// Path.glob("*.md") yields (case-insensitive on Windows, directories and
// dot names included) other than MEMORY.md, sorted as WindowsPath sorts
// (case-folded).
func dbMRScanTopicFiles(dir string) []string {
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil // scandir raised inside glob: no matches
	}
	var out []string
	for _, e := range ents {
		name := e.Name()
		if len(name) < 3 || !strings.EqualFold(name[len(name)-3:], ".md") {
			continue
		}
		// name.upper() != "MEMORY.MD": no non-ASCII letter upper-cases into these letters.
		if !(ptQASCII(name) && strings.ToUpper(name) == "MEMORY.MD") {
			out = append(out, name)
		}
	}
	// str.lower() in full (pyLower): U+0130 maps to two code points, a capital
	// sigma by the final-sigma rule.
	sort.SliceStable(out, func(i, j int) bool { return pyLower(out[i]) < pyLower(out[j]) })
	return out
}
