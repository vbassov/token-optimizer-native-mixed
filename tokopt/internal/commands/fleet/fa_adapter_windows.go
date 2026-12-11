//go:build windows

package fleet

// fa_adapter_windows.go: the Claude Code adapter of the fleet auditor
// (fleet.py ClaudeCodeAdapter: detect, scan, _parse_session, parse_config,
// _estimate_skill_frontmatter_tokens, _with_measure_cli) and the shared.py
// helpers it uses (iter_jsonl, parse_timestamp, find_claude_jsonl_files,
// find_subagent_jsonl_files, clean_project_name, estimate_tokens_from_*).
// It is the only adapter in ADAPTER_REGISTRY.
//
// Directory listings keep the order Windows returns them in (Path.iterdir
// and Path.glob use os.scandir, so do we); "*.jsonl" / "*.md" match
// case-insensitively, as pathlib's glob does on Windows.
//
// Hand-offs (Python would raise and crash, or this port cannot judge): a
// session-log line that parses to something other than an object, a message
// or usage that is not an object, a truthy timestamp / request id / model /
// token count of an unexpected type, a timestamp shape ledger.ColTailISO does not
// reproduce, naive and aware timestamps in one log, a projects or skills
// path that cannot be listed.

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faRun is AgentRun with the fields the auditor stores or reads.
type faRun struct {
	system, sessionID, agentName, project string
	date                                  string // timestamp.strftime("%Y-%m-%d")
	tsUS                                  int64  // timestamp: wall time in microseconds (naive DB dates)
	duration                              float64
	tokens                                faTokens
	cost                                  pyx.Num
	model                                 string
	ctxWin                                int64
	runType, outcome                      string
	msgCount                              int64
	sourcePath                            string
}

// ---- directory listings ----------------------------------------------------------

// faIterDir is Path.iterdir(): the names in directory order; err when it raises.
func faIterDir(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(ents))
	for _, d := range ents {
		n := d.Name()
		if strings.ContainsRune(n, utf8.RuneError) {
			pyx.PtQFail("file name that is not valid UTF-16")
		}
		names = append(names, n)
	}
	return names, nil
}

// faMustIterDir is iterdir() where an error propagates in Python.
func faMustIterDir(dir string) []string {
	names, err := faIterDir(dir)
	if err != nil {
		pyx.PtQFail("iterdir() raised: " + dir)
	}
	return names
}

// faGlobSuffix is Path(dir).glob("*" + suffix): full paths, files and
// directories alike, case-insensitive; an unreadable directory yields nothing.
func faGlobSuffix(dir, suffix string) []string {
	names, err := faIterDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	sl := utf8.RuneCountInString(suffix)
	for _, n := range names {
		rs := []rune(n)
		if len(rs) >= sl && strings.EqualFold(string(rs[len(rs)-sl:]), suffix) {
			out = append(out, filepath.Join(dir, n))
		}
	}
	return out
}

// faStemOf is Path(p).stem.
func faStemOf(p string) string { return maint.MtStem(filepath.Base(p)) }

// faMtime is os.stat(p).st_mtime.
func faMtime(st os.FileInfo) float64 {
	t := st.ModTime()
	return float64(t.Unix()) + float64(float64(t.Nanosecond())*1e-9)
}

// ---- detect ------------------------------------------------------------------------

// detectClaude is ClaudeCodeAdapter.detect().
func (e *faEnv) detectClaude() (bool, float64, string) {
	projects := filepath.Join(e.claudeDir, "projects")
	if !settingspkg.SsStructExists(projects) {
		return false, 0.0, "~/.claude/projects/ not found"
	}
	count := 0
	for _, n := range faMustIterDir(projects) {
		pd := filepath.Join(projects, n)
		if platform.IsDirFollow(pd) {
			count += len(faGlobSuffix(pd, ".jsonl"))
		}
		if count > 5 {
			break
		}
	}
	if count == 0 {
		return true, 0.3, "~/.claude/projects/ exists but no session logs found"
	}
	return true, 1.0, "Found " + strconv.Itoa(count) + "+ session logs in ~/.claude/projects/"
}

// ---- scan ---------------------------------------------------------------------------

type faFile struct {
	path  string
	mtime float64
	proj  string
}

// findJSONL is shared.find_claude_jsonl_files(days).
func (e *faEnv) findJSONL(days int64) []faFile {
	base := filepath.Join(e.claudeDir, "projects")
	if !settingspkg.SsStructExists(base) {
		return nil
	}
	now := time.Now()
	cutoff := float64(float64(now.UnixNano())/1e9) - float64(days*86400)
	var out []faFile
	for _, n := range faMustIterDir(base) {
		pd := filepath.Join(base, n)
		if !platform.IsDirFollow(pd) {
			continue
		}
		for _, jf := range faGlobSuffix(pd, ".jsonl") {
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if mt := faMtime(st); mt >= cutoff {
				out = append(out, faFile{jf, mt, n})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].mtime > out[j].mtime })
	return out
}

// faSubagentFiles is shared.find_subagent_jsonl_files(path).
func faSubagentFiles(path string) []string {
	dir := filepath.Join(filepath.Dir(path), faStemOf(path), "subagents")
	if !platform.IsDirFollow(dir) {
		return nil
	}
	var out []string
	for _, jf := range faGlobSuffix(dir, ".jsonl") {
		st, err := os.Stat(jf)
		if err != nil {
			continue
		}
		if st.Size() > 0 {
			out = append(out, jf)
		}
	}
	return out
}

// faCollectedDB is the connection _is_run_collected asks (read-only here);
// nil db: no fleet.db or no fleet_runs table yet, so nothing is collected.
type faCollectedDB struct{ db *platform.SqlDB }

func (c faCollectedDB) has(system, source, sid string) bool {
	if c.db == nil {
		return false
	}
	row, err := c.db.QueryRow("SELECT 1 FROM fleet_runs WHERE system = ? AND source_path = ? AND session_id = ?",
		system, source, sid)
	if err != nil {
		pyx.PtQFail("fleet_runs lookup failed")
	}
	return row != nil
}

// scanClaude is ClaudeCodeAdapter.scan(since, conn) (errors is always empty).
func (e *faEnv) scanClaude(since time.Time, col faCollectedDB) []*faRun {
	// days = max(1, int((now - since).total_seconds() / 86400) + 1): now is
	// a moment later than since, so a window of N >= 0 days reads N + 1.
	secs := time.Since(since).Seconds()
	days := max(1, pyx.TruncInt(float64(secs/86400))+1)
	var runs []*faRun
	for _, f := range e.findJSONL(days) {
		sid := faStemOf(f.path)
		if col.has("claude", f.path, sid) {
			continue
		}
		if r := e.parseSession(f.path, f.proj, false, ""); r != nil {
			runs = append(runs, r)
		}
		for _, sub := range faSubagentFiles(f.path) {
			subID := sid + "/sub/" + faStemOf(sub)
			if col.has("claude", sub, subID) {
				continue
			}
			if r := e.parseSession(sub, f.proj, true, sid); r != nil {
				runs = append(runs, r)
			}
		}
	}
	return runs
}

// ---- _parse_session ---------------------------------------------------------------

// faUsage is one request's usage dict of _parse_session.
type faUsage struct {
	in, out, cr, cw, cw1h, cw5m pyx.Num
	model                       string // "" for a falsy model
}

// faTokVal is `v or 0` for a usage count, as later int()/max() see it.
func faTokVal(v any) pyx.Num {
	if !pyx.PtQTruthy(v) {
		return pyx.I(0)
	}
	switch x := v.(type) {
	case bool:
		return pyx.I(1)
	case json.Number, float64:
		n, _ := pyx.PtQNumOf(x)
		// NaN and infinities stay: max() may drop them; int() raises on them.
		if n.IsF && !math.IsNaN(n.F) && !math.IsInf(n.F, 0) && (n.F > pyx.ExactInt || n.F < -pyx.ExactInt) {
			pyx.PtQFail("usage count beyond 2**53")
		}
		if !n.IsF && (n.I > pyx.ExactInt || n.I < -pyx.ExactInt) {
			pyx.PtQFail("usage count beyond 2**53")
		}
		return n
	}
	pyx.PtQFail("usage count that is not a number")
	return pyx.Num{}
}

// faPyInt is int(n): a NaN or infinite count raises (scan exits 1).
func faPyInt(n pyx.Num) int64 {
	if n.IsF {
		switch {
		case math.IsNaN(n.F):
			ledger.McFail("cannot convert float NaN to integer (ValueError in _parse_session)")
		case math.IsInf(n.F, 0):
			ledger.McFail("cannot convert float infinity to integer (OverflowError in _parse_session)")
		}
		return pyx.TruncInt(n.F)
	}
	return n.I
}

// parseSession is ClaudeCodeAdapter._parse_session(path, project_dir_name,
// is_subagent, parent_session): nil is None.
func (e *faEnv) parseSession(path, projDir string, sub bool, parent string) *faRun {
	var totIn, totOut, totCR, totCW, tot1h, tot5m int64
	exact := 0.0
	var usageOrder []string
	usage := map[string]int64{}
	var msgCount int64
	var curKey string
	var cur *faUsage
	var first, last ledger.ColTailDT
	hasTS := false

	addUsage := func(u *faUsage) {
		in, out, cr, cw := faPyInt(u.in), faPyInt(u.out), faPyInt(u.cr), faPyInt(u.cw)
		c1h, c5m := faPyInt(u.cw1h), faPyInt(u.cw5m)
		totIn += in
		totOut += out
		totCR += cr
		totCW += cw
		tot1h += c1h
		tot5m += c5m
		model := u.model
		if model == "" {
			model = "unknown"
		}
		if _, seen := usage[model]; !seen {
			usageOrder = append(usageOrder, model)
		}
		usage[model] += in + cr + cw + out
		p := e.loadPricing()
		exact += p.calculateCost(faTokens{in, out, cr, cw}, p.pricingKey(model), c1h, c5m, true)
	}
	flush := func() {
		if cur != nil {
			addUsage(cur)
		}
		curKey, cur = "", nil
	}

	// iter_jsonl: text mode with errors="replace", one json.loads per line; a
	// JSONDecodeError skips the line, an OSError ends the file quietly, any
	// other exception ends the scan (exit 1).
	sm := &pyx.SurMasker{}
	toolKinds := map[string]bool{} // sorted(tools_used_set) compares str, numbers and None
	_ = maint.MtEachLine(path, func(_ int, text string, _ bool) {
		v, ok := maint.MtLoads(sm, text)
		if !ok {
			return
		}
		rec, ok := v.(pyx.JsonObj)
		if !ok {
			ledger.McFail(maint.MtNoGet(v) + " (session-log line in _parse_session)")
		}
		if tv := pyx.PtQGet(rec, "timestamp", nil); pyx.PtQTruthy(tv) {
			s, isStr := tv.(string)
			if !isStr {
				ledger.McFail("'" + maint.MtTypeName(tv) + "' object has no attribute 'replace' (parse_timestamp)")
			}
			// A lone surrogate makes fromisoformat raise ValueError: None.
			if !sm.Leaked(s) {
				if ts, ok := ledger.ColTailISO(strings.ReplaceAll(s, "Z", "+00:00")); ok {
					if !hasTS {
						first = ts
					}
					last, hasTS = ts, true
				}
			}
		}
		recType, _ := pyx.PtQGet(rec, "type", nil).(string)
		if recType == "user" || recType == "assistant" {
			msgCount++
		}
		if recType != "assistant" {
			return
		}
		msg := pyx.JsonObj{}
		if mv, present := pyx.JsonObjGet(rec, "message"); present {
			m, ok := mv.(pyx.JsonObj)
			if !ok {
				ledger.McFail(maint.MtNoGet(mv) + " (assistant message in _parse_session)")
			}
			msg = m
		}
		if content, ok := pyx.PtQGet(msg, "content", []any{}).([]any); ok {
			for _, b := range content {
				block, ok := b.(pyx.JsonObj)
				if !ok {
					continue
				}
				if t, _ := pyx.PtQGet(block, "type", nil).(string); t != "tool_use" {
					continue
				}
				// tools_used is never stored: only set.add and sorted() can raise.
				switch name := pyx.PtQGet(block, "name", "").(type) {
				case string:
					toolKinds["str"] = true
				case nil:
					toolKinds["NoneType"] = true
				case bool, json.Number, float64:
					toolKinds["number"] = true
				default:
					ledger.McFail("unhashable type: '" + maint.MtTypeName(name) + "' (tools_used_set.add)")
				}
			}
		}
		uv, present := pyx.JsonObjGet(msg, "usage")
		if !present || !pyx.PtQTruthy(uv) {
			return
		}
		u, ok := uv.(pyx.JsonObj)
		if !ok {
			ledger.McFail(maint.MtNoGet(uv) + " (message usage in _parse_session)")
		}
		cc, ok := pyx.PtQGet(u, "cache_creation", nil).(pyx.JsonObj)
		if !ok {
			cc = pyx.JsonObj{}
		}
		pick := func(k string) any {
			if v := pyx.PtQGet(cc, k, nil); pyx.PtQTruthy(v) {
				return v
			}
			return pyx.PtQGet(u, k, nil)
		}
		c := &faUsage{
			in:   faTokVal(pyx.PtQGet(u, "input_tokens", nil)),
			out:  faTokVal(pyx.PtQGet(u, "output_tokens", nil)),
			cr:   faTokVal(pyx.PtQGet(u, "cache_read_input_tokens", nil)),
			cw1h: faTokVal(pick("ephemeral_1h_input_tokens")),
			cw5m: faTokVal(pick("ephemeral_5m_input_tokens")),
		}
		if raw := pyx.PtQGet(u, "cache_creation_input_tokens", nil); pyx.PtQTruthy(raw) {
			c.cw = faTokVal(raw)
		} else {
			c.cw = pyx.AddN(c.cw1h, c.cw5m)
		}
		c.model = "unknown"
		if mv, present := pyx.JsonObjGet(msg, "model"); present {
			// str(model) once truthy; a lone surrogate would reach fleet.db.
			c.model = ""
			if pyx.PtQTruthy(mv) {
				if sm.LeakedValue(mv) {
					pyx.PtQFail("model with a lone surrogate (sqlite3 cannot encode it)")
				}
				c.model = maint.MtPyStr(mv, sm)
			}
		}
		req := pyx.PtQGet(rec, "requestId", nil)
		if !pyx.PtQTruthy(req) {
			req = pyx.PtQGet(msg, "id", nil)
		}
		// str(req_id) is only compared, so a stand-in is harmless there.
		key := ""
		if pyx.PtQTruthy(req) {
			key = maint.MtPyStr(req, sm)
		}
		if key == "" {
			flush()
			addUsage(c)
			return
		}
		if cur == nil || curKey != key {
			// current_req_key != key: a new request (cur is None only
			// before the first keyed chunk, when the key is None too).
			flush()
			curKey, cur = key, c
			return
		}
		cur.in = pyx.MaxN(cur.in, c.in)
		cur.out = pyx.MaxN(cur.out, c.out)
		cur.cr = pyx.MaxN(cur.cr, c.cr)
		cur.cw = pyx.MaxN(cur.cw, c.cw)
		cur.cw1h = pyx.MaxN(cur.cw1h, c.cw1h)
		cur.cw5m = pyx.MaxN(cur.cw5m, c.cw5m)
		if c.model != "" && c.model != "unknown" {
			cur.model = c.model
		}
	})
	if msgCount == 0 {
		return nil
	}
	flush()
	if len(toolKinds) > 1 {
		ledger.McFail("'<' not supported between the tool_use names (sorted(tools_used_set) raised TypeError)")
	}

	duration := 0.0
	if hasTS {
		if first.Aware != last.Aware {
			ledger.McFail("can't subtract offset-naive and offset-aware datetimes (_parse_session duration)")
		}
		a, b := first.WallUS, last.WallUS
		if first.Aware {
			a, b = first.UtcUS(), last.UtcUS()
		}
		duration = max(0.0, float64(float64(b-a)/1e6))
	}

	dominant := "unknown"
	best := int64(0)
	for i, k := range usageOrder {
		if i == 0 || usage[k] > best {
			dominant, best = k, usage[k]
		}
	}
	model := faNormOr(dominant)
	ctx := int64(200_000)
	if model == "fable" || model == "opus" || model == "sonnet" || strings.Contains(faLower(dominant), "1m") {
		ctx = 1_000_000
	}
	tokens := faTokens{totIn, totOut, totCR, totCW}
	totalCtx := totIn + totCR + totCW
	outcome := "success"
	if msgCount <= 2 && totOut < 200 {
		outcome = "abandoned"
	} else if totOut < 100 && totalCtx > 50_000 {
		outcome = "empty"
	}
	runType := "manual"
	if sub {
		runType = "delegate"
	}
	p := e.loadPricing()
	cost := p.calculateCost(tokens, p.pricingKey(dominant), tot1h, tot5m, false)
	if exact > 0 {
		cost = exact
	}
	date := faYMD(time.Now().UTC())
	if hasTS {
		date = faYMD(time.UnixMicro(first.WallUS).UTC())
	}
	sid, agent := faStemOf(path), "main"
	if sub {
		sid, agent = parent+"/sub/"+faStemOf(path), "subagent"
	}
	return &faRun{
		system:     "claude",
		sessionID:  sid,
		agentName:  agent,
		project:    faCleanProject(projDir),
		date:       date,
		duration:   duration,
		tokens:     tokens,
		cost:       pyx.Fl(cost),
		model:      model,
		ctxWin:     ctx,
		runType:    runType,
		outcome:    outcome,
		msgCount:   msgCount,
		sourcePath: path,
	}
}

// faCleanProject is shared.clean_project_name(raw).
func faCleanProject(raw string) string {
	if raw == "" {
		return "unknown"
	}
	cleaned := raw
	if strings.HasPrefix(raw, "-Users-") {
		rest := raw[len("-Users-"):]
		i := strings.IndexByte(rest, '-')
		if i == -1 {
			i = len(rest)
		}
		if i > 0 { // [^-]+ needs one character
			cleaned = strings.TrimPrefix(rest[i:], "-")
		}
	}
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

// ---- parse_config ------------------------------------------------------------------

type faSkill struct {
	name   string
	tokens int64
}

// faConfig is ClaudeCodeAdapter.parse_config()'s dict (commands is not read
// by any detector and is not built).
type faConfig struct {
	skills   []faSkill
	claudeMD int64
	memoryMD int64
	mcp      []string
	hooks    any // settings["hooks"]; pyx.JsonObj{} when absent
}

// faFileTokens is estimate_tokens_from_file(path).
func faFileTokens(path string) int64 {
	text, err := codemap.CmReadText(path)
	if err != nil {
		return 0
	}
	return int64(utf8.RuneCountInString(text)) / 4
}

// faSkillTokens is _estimate_skill_frontmatter_tokens(skill_md).
func faSkillTokens(path string) int64 {
	text, err := codemap.CmReadText(path)
	if err != nil {
		return 100
	}
	text = strings.TrimLeft(text, string(rune(0xFEFF))) // lstrip of a byte order mark
	if !strings.HasPrefix(text, "---") {
		return 100
	}
	rs := []rune(text)
	end := -1
	for i := 4; i+4 <= len(rs); i++ {
		if rs[i] == '\n' && rs[i+1] == '-' && rs[i+2] == '-' && rs[i+3] == '-' {
			end = i
			break
		}
	}
	if end == -1 {
		return 100
	}
	return max(int64(end+4)/4, 50) // SKILL_WRAPPER_OVERHEAD is 0
}

// parseConfig is ClaudeCodeAdapter.parse_config().
func (e *faEnv) parseConfig() *faConfig {
	c := &faConfig{hooks: pyx.JsonObj{}}
	skills := filepath.Join(e.claudeDir, "skills")
	if settingspkg.SsStructExists(skills) {
		for _, n := range faMustIterDir(skills) {
			sd := filepath.Join(skills, n)
			if !platform.IsDirFollow(sd) {
				continue
			}
			md := filepath.Join(sd, "SKILL.md")
			if settingspkg.SsStructExists(md) {
				c.skills = append(c.skills, faSkill{n, faSkillTokens(md)})
			}
		}
	}
	if md := filepath.Join(e.claudeDir, "CLAUDE.md"); settingspkg.SsStructExists(md) {
		c.claudeMD = faFileTokens(md)
	}
	projects := filepath.Join(e.claudeDir, "projects")
	if settingspkg.SsStructExists(projects) {
		for _, n := range faMustIterDir(projects) {
			mem := filepath.Join(projects, n, "memory", "MEMORY.md")
			if settingspkg.SsStructExists(mem) {
				c.memoryMD = max(c.memoryMD, faFileTokens(mem))
			}
		}
	}
	settings := filepath.Join(e.claudeDir, "settings.json")
	if settingspkg.SsStructExists(settings) {
		f := platform.PtQReadJSON(settings, false)
		switch f.State {
		// The raises below are not caught: audit exits 1 (fleet.db set up).
		case platform.JsonFileBadUTF8:
			ledger.McFail("'utf-8' codec can't decode " + settings + " (UnicodeDecodeError in parse_config)")
		case platform.JsonFileOK:
			s, ok := f.V.(pyx.JsonObj)
			if !ok {
				ledger.McFail(maint.MtNoGet(f.V) + " (settings.json in parse_config)")
			}
			if mv, present := pyx.JsonObjGet(s, "mcpServers"); present {
				m, ok := mv.(pyx.JsonObj)
				if !ok {
					ledger.McFail("'" + maint.MtTypeName(mv) + "' object has no attribute 'keys' (mcpServers in parse_config)")
				}
				for _, kv := range m {
					c.mcp = append(c.mcp, kv.K)
				}
			}
			if hv, present := pyx.JsonObjGet(s, "hooks"); present {
				c.hooks = hv
			}
		}
		// Not a regular file, unreadable or not JSON: PermissionError /
		// JSONDecodeError are caught and the defaults stay.
	}
	return c
}

// withMeasureCLI is _with_measure_cli(text): "python3 measure.py" becomes the
// resolved sibling measure.py (python + shell_path) when it exists. Once
// fleet.py is gone the skills directory is resolved instead, and once
// measure.py is gone the tokopt binary takes its place. Without a plugin root,
// or with fleet.py gone and no skills directory to resolve, there is no
// Python to name: the tokopt binary again.
func (e *faEnv) withMeasureCLI(text string) string {
	if e.hint == nil {
		var h string
		fleetRaw := filepath.Join(platform.PtPluginRoot, "skills", "fleet-auditor", "scripts", "fleet.py")
		switch {
		case platform.PtPluginRoot == "":
			h = settingspkg.PtShellPath(settingspkg.RpBinPath(""))
		default:
			var skills string
			if fleetPy, ok := platform.ResolveExisting(fleetRaw); ok {
				skills = filepath.Dir(filepath.Dir(filepath.Dir(fleetPy)))
			} else if s, ok := platform.ResolveExisting(filepath.Join(platform.PtPluginRoot, "skills")); ok && quality.RpGone(fleetRaw) {
				skills = s
			} else if quality.RpGone(fleetRaw) && quality.RpGone(filepath.Join(platform.PtPluginRoot, "skills")) {
				h = settingspkg.PtShellPath(settingspkg.RpBinPath(platform.PtPluginRoot))
				break
			} else {
				pyx.PtQFail("fleet.py location unresolved")
			}
			script := filepath.Join(skills, "token-optimizer", "scripts", "measure.py")
			if platform.IsFileFollow(script) {
				h = "python " + settingspkg.PtShellPath(script)
			} else if quality.RpGone(script) {
				h = settingspkg.PtShellPath(settingspkg.RpBinPath(platform.PtPluginRoot))
			}
		}
		e.hint = &h
	}
	if *e.hint == "" {
		return text
	}
	return strings.ReplaceAll(text, "python3 measure.py", *e.hint)
}
