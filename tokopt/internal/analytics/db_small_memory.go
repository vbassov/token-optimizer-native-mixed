package analytics

// db_small_memory.go: the memory_review card (unit "small-memory"): the
// lightweight memory health block of generate_standalone_dashboard
// (_measure/dashboard.py, the mr_data block) with audit._mr_parse_memory_index,
// audit._mr_scan_topic_files and measure._MR_MEMORY_LINE_LIMIT /
// _MR_LINK_RE. It reads components["memory_md"] of the snapshot unit.
// target is returned raw: dbcore.DbSanitize applies _display_path.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

const dbMRLineLimit = 200

// dbMRLinkRe is measure._MR_LINK_RE (compiled on first use: a translation
// problem hands off instead of failing at start-up).
var dbMRLinkRe = sync.OnceValues(func() (*regexp2.Regexp, error) {
	return pyx.ReCompile(`\[([^\]]*)\]\((?!https?://)([^)]+\.md)\)`, 0)
})

func init() {
	dbcore.DbRegister(dbcore.DbUnit{
		ID:    "small-memory",
		Keys:  []string{"memory_review"},
		Deps:  []string{"snapshot"},
		Build: dbSmallMemoryBuild,
	})
}

func dbSmallMemoryBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snapshot, _ := dbcore.DbGet(res, "snapshot")
	components, _ := dbcore.DbGet(snapshot, "components")
	return pyx.JsonObj{{K: "memory_review", V: dbSmallMemoryReview(components)}}, nil
}

// dbMRAbort is an exception the block's `except Exception: pass` swallows
// (memory_review stays None).
type dbMRAbort struct{}

// dbSmallMemoryReview is the mr_data block; nil is None.
func dbSmallMemoryReview(components any) (out any) {
	if _, aborted := platform.CatchAs[dbMRAbort](func() { out = dbSmallMemoryReviewRaw(components) }); aborted {
		return nil
	}
	return out
}

func dbSmallMemoryReviewRaw(components any) (out any) {
	comps, ok := components.(pyx.JsonObj)
	if !ok {
		panic(dbMRAbort{}) // components.get on a non-dict
	}
	mem := pyx.PtQGet(comps, "memory_md", pyx.JsonObj{})
	memObj, ok := mem.(pyx.JsonObj)
	if !ok {
		panic(dbMRAbort{})
	}
	if !dbcore.DbTruthy(pyx.PtQGet(memObj, "exists", nil)) || !dbcore.DbTruthy(pyx.PtQGet(memObj, "path", nil)) {
		return nil
	}
	raw, isStr := pyx.PtQGet(memObj, "path", nil).(string)
	if !isStr {
		panic(dbMRAbort{}) // Path(non-str): TypeError
	}
	memPath := dbMRPathStr(raw)
	totalLines, entries, targets := dbMRParseIndex(memPath)
	files := DbMRScanTopicFiles(filepath.Dir(memPath))
	filesSet := map[string]bool{}
	for _, f := range files {
		filesSet[f] = true
	}
	linked := map[string]bool{}
	broken := int64(0)
	for _, t := range targets {
		name := DbMRPathName(t)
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
	return pyx.JsonObj{
		{K: "target", V: memPath},
		{K: "total_lines", V: totalLines},
		{K: "entry_count", V: entries},
		{K: "topic_files_count", V: int64(len(files))},
		{K: "linked_files_count", V: linkedFiles},
		{K: "findings", V: []any{}},
		{K: "severity_counts", V: pyx.JsonObj{{K: "high", V: int64(0)}, {K: "medium", V: medium}, {K: "low", V: orphans}}},
		{K: "savings", V: pyx.JsonObj{{K: "total_tokens", V: over * 15}, {K: "by_category", V: pyx.JsonObj{}}}},
		{K: "truncated", V: totalLines > dbMRLineLimit},
		{K: "truncated_lines", V: over},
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
		pyx.PtQFail("db_small_memory_path_spelling")
	}
	return s
}

// DbMRPathName is Path(target).name on Windows: the last part after the
// drive, with "/" and "\" as separators, empty and "." parts dropped.
func DbMRPathName(t string) string {
	if strings.HasPrefix(t, "//") || strings.HasPrefix(t, `\\`) || strings.HasPrefix(t, `/\`) || strings.HasPrefix(t, `\/`) {
		pyx.PtQFail("db_small_memory_unc_link") // UNC drive parsing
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
	if !quality.PtQExists(path) {
		return 0, 0, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		panic(dbMRAbort{}) // open() raised
	}
	// open(..., errors="replace"), then universal newlines: "\r\n" and "\r" read
	// as "\n"; readlines splits after each "\n".
	text := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n")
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
				pyx.PtQFail("db_small_memory_regex")
			}
			ms, err := pyx.PyreFindAllRunes(re, []rune(stripped))
			if err != nil {
				pyx.PtQFail("db_small_memory_regex")
			}
			for _, m := range ms {
				targets = append(targets, m.GroupByNumber(2).String())
			}
		}
	}
	return int64(len(lines)), entries, targets
}

// DbMRScanTopicFiles is _mr_scan_topic_files(memory_dir): the names
// Path.glob("*.md") yields (case-insensitive on Windows, directories and
// dot names included) other than MEMORY.md, sorted as WindowsPath sorts
// (case-folded).
func DbMRScanTopicFiles(dir string) []string {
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
		if !(pyx.PtQASCII(name) && strings.ToUpper(name) == "MEMORY.MD") {
			out = append(out, name)
		}
	}
	// str.lower() in full (pyx.Lower): U+0130 maps to two code points, a capital
	// sigma by the final-sigma rule.
	sort.SliceStable(out, func(i, j int) bool { return pyx.Lower(out[i]) < pyx.Lower(out[j]) })
	return out
}
