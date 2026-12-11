package main

// pt_mcp.go: MCP results of 4096+ characters (archive_result's MCP branch):
// the archive tripwire (_measure.mcp_archive_tripwire.decide / record), the
// re-fetch fingerprint (refetch_fingerprint.tool_fingerprint), the built-in
// exemptions, and the updatedMCPToolOutput replacement (structured preview,
// footer, savings_events row, archive_verify verify/record).

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

var ptMCPDefaultExempt = []string{"mcp__context7__query-docs", "mcp__octocode__githubGetFileContent",
	"mcp__octocode__localGetFileContent", "mcp__github__get_file_contents", "mcp__deepwiki__read_wiki_contents"}

var ptLiveStatePatterns = []string{"mcp__*chrome*__*", "mcp__*playwright*__*", "mcp__*puppeteer*__*", "mcp__*browser*__*",
	"mcp__*browse*__*", "mcp__*chromium*__*", "mcp__*devtools*__*", "mcp__*computer?use*__*", "mcp__*computeruse*__*",
	"mcp__*__*chrome*", "mcp__*__*playwright*", "mcp__*__*puppeteer*", "mcp__*__*browser*", "mcp__*__*browse*",
	"mcp__*__*chromium*", "mcp__*__*devtools*", "mcp__*__*computer?use*", "mcp__*__*computeruse*",
	"mcp__*__*screenshot*", "mcp__*__*snapshot*", "mcp__*__*page_state*"}

// ptGlobClass matches r against the [seq] starting at p[j]; next is the index
// after the closing bracket, 0 when there is none ('[' is then a literal).
func ptGlobClass(p []rune, j int, r rune) (hit bool, next int) {
	k := j + 1
	if k < len(p) && p[k] == '!' {
		k++
	}
	if k < len(p) && p[k] == ']' {
		k++
	}
	for k < len(p) && p[k] != ']' {
		k++
	}
	if k >= len(p) {
		return false, 0
	}
	set := p[j+1 : k]
	negate := set[0] == '!'
	if negate {
		set = set[1:]
	}
	for i := 0; i < len(set); i++ {
		if i+2 < len(set) && set[i+1] == '-' {
			hit = hit || set[i] <= r && r <= set[i+2]
			i += 2
			continue
		}
		hit = hit || set[i] == r
	}
	return hit != negate, k + 1
}

// ptGlobMatch is fnmatch.fnmatchcase.
func ptGlobMatch(name, pat string) bool {
	n, p := []rune(name), []rune(pat)
	var match func(i, j int) bool
	match = func(i, j int) bool {
		for j < len(p) {
			switch p[j] {
			case '*':
				for k := i; k <= len(n); k++ {
					if match(k, j+1) {
						return true
					}
				}
				return false
			case '?':
				if i >= len(n) {
					return false
				}
			case '[':
				if i >= len(n) {
					return false
				}
				hit, next := ptGlobClass(p, j, n[i])
				if next > 0 {
					if !hit {
						return false
					}
					i, j = i+1, next
					continue
				}
				if n[i] != '[' {
					return false
				}
			default:
				if i >= len(n) || n[i] != p[j] {
					return false
				}
			}
			i++
			j++
		}
		return i == len(n)
	}
	return match(0, 0)
}

// ptFnmatch is fnmatch.fnmatch (normcase on both sides); ok is always true.
func ptFnmatch(name, pat string) (bool, bool) {
	return ptGlobMatch(platform.PtNormcase(name), platform.PtNormcase(pat)), true
}

// ptMCPExempt is _is_archive_exempt; ok=false when the case mapping is
// uncertain.
func ptMCPExempt(tool string) (bool, bool) {
	for _, p := range ptExemptPatterns() {
		m, ok := ptFnmatch(tool, p)
		if !ok {
			return false, false
		}
		if m {
			return true, true
		}
	}
	return false, true
}

// ptLiveState is refetch_fingerprint.is_live_state_tool; ok is always true.
func ptLiveState(tool string) (bool, bool) {
	name := pyx.Lower(tool)
	user := ptLiveStateUserPatterns()
	for _, p := range append(user, ptLiveStatePatterns...) {
		m, ok := ptFnmatch(name, p)
		if !ok {
			return false, false
		}
		if m {
			return true, true
		}
	}
	return false, true
}

// ptToolFingerprint is refetch_fingerprint.tool_fingerprint.
func ptToolFingerprint(tool string, toolInput any) string {
	args := pyx.JsonDumps(toolInput, false, true)
	sum := sha256.Sum256([]byte(tool + "\x00" + args))
	return hex.EncodeToString(sum[:])[:16]
}

var (
	ptMCPOnce                  sync.Once
	ptMCPHeadingRe, ptMCPKeyRe *regexp2.Regexp
)

func ptMCPRegex() bool {
	ptMCPOnce.Do(func() {
		ptMCPHeadingRe, _ = pyx.ReCompile(`^#{1,6}\s+\S`, 0)
		ptMCPKeyRe, _ = pyx.ReCompile(`^"([^"\\]{1,80})"\s*:`, 0)
	})
	return ptMCPHeadingRe != nil && ptMCPKeyRe != nil
}

// ptBreaksCluster is archive_result._breaks_cluster on runes.
func ptBreaksCluster(rs []rune, end int) bool {
	prev := rs[end-1]
	nxt, have := rune(0), end < len(rs)
	if have {
		nxt = rs[end]
	}
	if prev == 0x200D || (have && nxt == 0x200D) {
		return true
	}
	if ptIsExtend(nxt, have) {
		return true
	}
	if ptIsRI(prev) {
		run := 0
		for i := end - 1; i >= 0 && ptIsRI(rs[i]); i-- {
			run++
		}
		return run%2 == 1
	}
	return false
}

// ptStructuredPreview is mcp_archive_tripwire.structured_preview(text,
// breaks_cluster=_breaks_cluster).
func ptStructuredPreview(text string) string {
	const limit = 3500
	rs := []rune(text)
	if len(rs) <= limit {
		return text
	}
	var headings []string
	seen := map[string]bool{}
	for _, line := range pyx.SplitLines(string(rs[:min(131072, len(rs))])) {
		line = pyx.StripSpace(line)
		if pyx.ReMatch(ptMCPHeadingRe, line) != nil {
			h := pyx.RuneHead(line, 120)
			headings = append(headings, h)
			seen[h] = true
		} else if m := pyx.ReMatch(ptMCPKeyRe, line); m != nil {
			k, _, _, _ := pyx.PyreGroup(m, 1)
			if !seen[k] {
				headings = append(headings, k)
				seen[k] = true
			}
		}
	}
	outline := pyx.RuneHead(strings.Join(headings, "\n"), min(1000, limit/3))
	prefix := ""
	if outline != "" {
		prefix = "\n\n[Outline]\n" + outline
	}
	sep := "\n\n[... middle omitted ...]\n\n"
	remaining := max(0, limit-pyx.RuneLen(prefix)-pyx.RuneLen(sep))
	head := remaining * 2 / 3
	tail := remaining - head
	tailStart := len(rs) - tail
	for head > 0 && ptBreaksCluster(rs, head) {
		head--
	}
	for tailStart < len(rs) && ptBreaksCluster(rs, tailStart) {
		tailStart++
	}
	return string(rs[:head]) + prefix + sep + string(rs[tailStart:])
}

// ptDetectOutputType is archive_result._detect_output_type; ok=false when
// json.loads' verdict is not certain here.
func ptDetectOutputType(text string) (string, bool) {
	st := pyx.StripSpace(text)
	if strings.HasPrefix(st, "{") || strings.HasPrefix(st, "[") {
		_, err := pyx.JsonLoads(pyx.RuneHead(st, 100_000))
		if err == nil {
			return "json", true
		}
		if err == pyx.ErrPyJSONUnsure {
			return "", false
		}
	}
	lines := pyx.SplitLines(pyx.RuneHead(st, 16_384))
	lines = lines[:min(50, len(lines))]
	if len(lines) > 5 {
		paths := 0
		for _, ln := range lines {
			if strings.ContainsAny(ln, `/\`) {
				paths++
			}
		}
		if float64(paths) > float64(len(lines))*0.6 {
			return "paths", true
		}
		for _, ln := range lines {
			if s := pyx.StripSpace(ln); s != "" && strings.Trim(s, "-=| +") == "" {
				return "table", true
			}
		}
	}
	return "text", true
}

// ---- tripwire ----------------------------------------------------------------

var ptTripwireDDL = []string{
	"CREATE TABLE IF NOT EXISTS mcp_archive_net_observations " +
		"(tool TEXT NOT NULL, session TEXT NOT NULL, archive_id TEXT NOT NULL, " +
		"created REAL NOT NULL, saved INTEGER NOT NULL, PRIMARY KEY(session, archive_id))",
	"CREATE INDEX IF NOT EXISTS mcp_archive_net_observations_tool_time " +
		"ON mcp_archive_net_observations(tool, created DESC)",
	"CREATE TABLE IF NOT EXISTS mcp_archive_expand_calls " +
		"(session TEXT NOT NULL, archive_id TEXT NOT NULL, created REAL NOT NULL)",
	"CREATE INDEX IF NOT EXISTS mcp_archive_expand_calls_lookup " +
		"ON mcp_archive_expand_calls(session, archive_id, created)",
	"CREATE TABLE IF NOT EXISTS mcp_archive_net_demotions " +
		"(tool TEXT PRIMARY KEY, created REAL NOT NULL, samples INTEGER NOT NULL, " +
		"archived INTEGER NOT NULL, reexpanded INTEGER NOT NULL, overhead INTEGER NOT NULL)",
}

// ptPyFromTimestampISO is datetime.fromtimestamp(t).isoformat() (local time,
// microseconds rounded half to even).
func ptPyFromTimestampISO(t float64) string {
	sec, frac := math.Modf(t)
	us := math.RoundToEven(frac * 1e6)
	if us >= 1e6 {
		sec++
		us -= 1e6
	} else if us < 0 {
		sec--
		us += 1e6
	}
	return pyx.PtPyNowISO(time.Unix(int64(sec), int64(us)*1000))
}

func ptColFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	}
	return 0, false
}

type ptTripwireDemotion struct {
	created                                 float64
	samples, archived, reexpanded, overhead int64
}

// ptPlanTripwire is decide(): (demotion to insert or nil, demoted, ok).
func ptPlanTripwire(snap, tool string, now float64) (*ptTripwireDemotion, bool, bool) {
	db, exists := platform.SqlConnectRO(filepath.Join(snap, "trends.db"), 50*time.Millisecond)
	if !exists {
		if _, err := os.Lstat(filepath.Join(snap, "trends.db")); err == nil {
			return nil, false, false
		}
		return nil, false, true
	}
	defer db.Close()
	has := func(name string) (bool, bool) {
		row, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?", name)
		return row != nil, err == nil
	}
	hasDem, ok := has("mcp_archive_net_demotions")
	if !ok {
		return nil, false, false
	}
	if hasDem {
		row, err := db.QueryRow("SELECT 1 FROM mcp_archive_net_demotions WHERE tool=?", tool)
		if err != nil {
			return nil, false, false
		}
		if row != nil {
			return nil, true, true
		}
	}
	hasObs, ok := has("mcp_archive_net_observations")
	if !ok {
		return nil, false, false
	}
	if !hasObs {
		return nil, false, true
	}
	rows, err := db.Query("SELECT session, archive_id, created, saved FROM mcp_archive_net_observations "+
		"WHERE tool=? AND created<=? ORDER BY created DESC, rowid DESC LIMIT ?", tool, now-300, int64(20))
	if err != nil {
		return nil, false, false
	}
	if len(rows) == 0 {
		return nil, false, true
	}
	hasSav, ok := has("savings_events")
	if !ok {
		return nil, false, false
	}
	if !hasSav {
		return nil, false, true // sqlite3.Error inside decide: False, nothing inserted
	}
	var expanded, overhead, archived int64
	end := ptPyFromTimestampISO(now)
	for _, r := range rows {
		session, ok1 := r[0].(string)
		aid, ok2 := r[1].(string)
		created, ok3 := ptColFloat(r[2])
		saved, ok4 := r[3].(int64)
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return nil, false, false
		}
		matches, err := db.Query("SELECT detail,tokens_saved FROM savings_events WHERE event_type='tool_archive_reexpand' "+
			"AND session_id=? AND timestamp>=? AND timestamp<=?", session, ptPyFromTimestampISO(created), end)
		if err != nil {
			return nil, false, false
		}
		for _, m := range matches {
			d, _ := m[0].(string)
			first, _, _ := strings.Cut(d, " ")
			if first != aid || m[1] == nil {
				continue
			}
			n, ok := m[1].(int64)
			if !ok {
				return nil, false, false
			}
			expanded += n
		}
		hasCalls, ok := has("mcp_archive_expand_calls")
		if !ok {
			return nil, false, false
		}
		if hasCalls {
			c, err := db.QueryRow("SELECT COUNT(*) FROM mcp_archive_expand_calls WHERE session=? AND archive_id=? AND created>=? AND created<=?",
				session, aid, created, now)
			if err != nil {
				return nil, false, false
			}
			calls, _ := c[0].(int64)
			overhead += calls * int64(16+math.Ceil(float64(pyx.RuneLen("python3 measure.py expand "+aid))/3.3))
		}
		archived += saved
	}
	if len(rows) == 20 && expanded+overhead >= archived {
		return &ptTripwireDemotion{now, int64(len(rows)), archived, expanded, overhead}, true, true
	}
	return nil, false, true
}

// ptTripwireExec runs decide's or record's writes: the tables, then stmt.
func ptTripwireExec(snap, stmt string, args ...any) {
	db, err := platform.SqlConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		return
	}
	defer db.Close()
	for _, ddl := range ptTripwireDDL {
		if _, err := db.Exec(ddl); err != nil {
			return
		}
	}
	if stmt == "" {
		return
	}
	if _, err := db.Exec(stmt, args...); err != nil {
		_ = db.Rollback()
		return
	}
	_ = db.Commit()
}

// ---- the MCP job ---------------------------------------------------------------

type ptMCPJob struct {
	exempt      bool
	decide      bool // decide() runs (not exempt)
	demotion    *ptTripwireDemotion
	blocked     bool // decide returned True: nothing is archived
	argsHash    any
	replacement string // "" when no replacement is emitted
	tokensSaved int64
	detail      string
	cost        float64
	verdicts    []ptVerdict
	transcript  string
	rawTUID     string
	key         string
	tool        string
	sid         string
	origChars   int
}

// ptPlanMCPPre plans what happens before the archive write (decide, the
// fingerprint); ok=false hands off.
func ptPlanMCPPre(snap string, in map[string]any, tool, sid string) (*ptMCPJob, bool) {
	exempt, ok := ptMCPExempt(tool)
	if !ok {
		return nil, false
	}
	j := &ptMCPJob{exempt: exempt, tool: tool, sid: sid}
	if !exempt {
		j.decide = true
		dem, demoted, ok := ptPlanTripwire(snap, tool, platform.PtNow())
		if !ok {
			return nil, false
		}
		j.demotion = dem
		j.blocked = demoted && os.Getenv("TOKEN_OPTIMIZER_MCP_ARCHIVE_TRIPWIRE") == "active"
		live, ok := ptLiveState(tool)
		if !ok {
			return nil, false
		}
		if !live {
			ti, present := in["tool_input"]
			if !present {
				ti = map[string]any{}
			}
			j.argsHash = ptToolFingerprint(tool, ti)
		}
	}
	return j, true
}

// ptPlanMCPReplace plans the replacement after the archive (entry present).
func (j *ptMCPJob) planReplace(snap string, in map[string]any, key, rawTUID, safe string, charCount int) bool {
	j.key, j.rawTUID, j.origChars = key, rawTUID, charCount
	if j.exempt {
		return true
	}
	if !ptMCPRegex() {
		return false
	}
	outType, ok := ptDetectOutputType(safe)
	if !ok {
		return false
	}
	preview := ptStructuredPreview(safe)
	suffix := ""
	if outType != "text" {
		suffix = " (" + outType + ")"
	}
	expand, ok := ptExpandCommand(key)
	if !ok {
		return false
	}
	live, ok := ptLiveState(j.tool)
	if !ok {
		return false
	}
	instr := "Do NOT call " + j.tool + " again to get this data — read the saved copy by running this in Bash:\n    " + expand
	if live {
		instr = "This is a snapshot of that moment; call the tool again for current state. To re-read this snapshot, run in Bash:\n    " + expand
	}
	if charCount > ptArchiveMaxSize {
		suffix += ", truncated to 5MB"
	}
	j.replacement = fmt.Sprintf("%s\n\n[Full result archived (%s chars%s) — saved to disk, not lost.\n%s\n]", preview, pyx.PtThousands(charCount), suffix, instr)
	rep := pyx.RuneLen(j.replacement)
	j.tokensSaved = max(0, int64(float64(charCount)/ptCodeCharsPerTok)-int64(float64(rep)/ptCodeCharsPerTok))
	j.detail = fmt.Sprintf("replaced %s (%s chars -> %s chars)", j.tool, pyx.PtThousands(charCount), pyx.PtThousands(rep))
	if j.tokensSaved > 0 {
		cost, ok := ptSavingsCostPerMtok()
		if !ok {
			return false
		}
		j.cost = cost
		if tp, present := in["transcript_path"]; present && pyx.PyTruthy(tp) {
			s, ok := tp.(string)
			if !ok {
				return false
			}
			j.transcript = s
		}
	}
	verdicts, _, ok := ptPlanVerify(snap, j.sid)
	if !ok {
		return false
	}
	j.verdicts = verdicts
	return true
}

// runDecide performs decide()'s writes; it reports whether archiving stops.
func (j *ptMCPJob) runDecide(r *quality.PtRun) bool {
	if !j.decide {
		return false
	}
	if d := j.demotion; d != nil {
		ptTripwireExec(r.Snap, "INSERT OR IGNORE INTO mcp_archive_net_demotions VALUES (?,?,?,?,?,?)",
			j.tool, d.created, d.samples, d.archived, d.reexpanded, d.overhead)
	} else {
		ptTripwireExec(r.Snap, "")
	}
	return j.blocked
}

// run emits the replacement (after the archive landed and survived the
// retention pass).
func (j *ptMCPJob) run(r *quality.PtRun) string {
	if j.exempt || j.replacement == "" {
		return ""
	}
	rep := pyx.RuneLen(j.replacement)
	ptLogSavingsEvent(r.Snap, "tool_archive", j.tokensSaved, j.sid, j.detail, j.cost)
	ptRunVerify(r.Snap, j.sid, j.verdicts)
	if j.tokensSaved > 0 {
		ptRunVerifyRecord(r.Snap, j.sid, j.rawTUID, j.tool, j.origChars, rep, j.transcript, j.detail)
	}
	out := pyx.JsonDumps(pyx.JsonObj{{K: "hookSpecificOutput", V: pyx.JsonObj{{K: "hookEventName", V: "PostToolUse"}, {K: "updatedMCPToolOutput", V: j.replacement}}}}, true, false) + "\n"
	ptTripwireExec(r.Snap, "INSERT OR IGNORE INTO mcp_archive_net_observations VALUES (?,?,?,?,?)",
		j.tool, j.sid, j.key, platform.PtNow(), j.tokensSaved)
	return out
}
