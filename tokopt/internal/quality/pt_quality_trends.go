package quality

// pt_quality_trends.go: trends._log_compression_event (trends.py 1516-1583)
// for the quality tick's events (loop detection, quality and fresh-session
// nudges), with what it reaches:
// _init_trends_db (trends.py 763-1183), pricing._resolve_session_model
// (pricing.py 306-) and sessions._normalize_model_name (sessions.py 1150).
//
// _init_trends_db creates and migrates the whole trends schema (measure._SCHEMA
// plus dozens of migrations, backfills and one-time repairs). This port runs
// only on a database those have already brought to the current shape (the
// state of every install where measure.py has run once): every table, index,
// column and one-time marker in place, WAL mode, and no per-call backfill that
// would change a row. On such a database _init_trends_db changes nothing, so
// the INSERT is the whole effect. Anything else hands the tick to Python.

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptQSonnetLegacyRe = pyx.LazyPy(`(?:^|[^0-9])(?:4[-._]?6|4[-._]?5|4[-._]?0|4|3[-._]?7|3[-._]?5|3)(?:[^0-9]|$)`, 0)

// PtQNormalizeModelName is sessions._normalize_model_name ("" for None).
func PtQNormalizeModelName(v any) string {
	m, ok := v.(string)
	if !ok || m == "" || strings.HasPrefix(m, "<") {
		return ""
	}
	l := pyx.PtQLower(m)
	switch {
	case strings.Contains(l, "fable"):
		return "fable"
	case strings.Contains(l, "opus"):
		return "opus"
	case strings.Contains(l, "sonnet"):
		if pyx.ReSearch(ptQSonnetLegacyRe(), l) != nil {
			return "sonnet_legacy"
		}
		return "sonnet"
	case strings.Contains(l, "haiku"):
		return "haiku"
	}
	return m
}

// ResolveSessionModel is pricing._resolve_session_model(session_id): the
// session transcript, CLAUDE_MODEL/ANTHROPIC_MODEL, the most recent day of the
// trends session_activity view, else "sonnet".
func ResolveSessionModel(e *platform.Env, sessionID string) string {
	if m, ok := ResolveSessionModelTier12(e, sessionID); ok {
		return m
	}
	switch m := trendsSessionModel(e); m {
	case "opus", "sonnet", "haiku":
		return m
	}
	return "sonnet"
}

// trendsSessionModel is that third tier; "" when it gives nothing, as on any
// database or JSON error.
func trendsSessionModel(e *platform.Env) string {
	path, ok := e.TrendsDB()
	if !ok || !PtQExists(path) {
		return ""
	}
	// except (sqlite3.Error, json.JSONDecodeError, OSError): pass
	if !store.TrendsReadyOr(e, "_resolve_session_model would run _init_trends_db on an unmigrated trends.db",
		store.TrendsSQLite|store.TrendsOSError) {
		return ""
	}
	db, ok := platform.SQLConnectRO(path, 5*time.Second)
	if !ok {
		return ""
	}
	defer db.Close()
	if store.ColEnsureActivityView(db) != nil { // a TEMP view: allowed on a read-only database
		return ""
	}
	row, err := db.QueryRow("SELECT model_usage_json FROM session_activity " +
		"WHERE model_usage_json IS NOT NULL AND model_usage_json != '' ORDER BY date DESC LIMIT 1")
	if err != nil || len(row) == 0 {
		return ""
	}
	raw, _ := row[0].(string)
	doc, err := pyx.Loads(raw)
	usage, isObj := doc.(pyx.Dict)
	if err != nil || !isObj {
		return ""
	}
	counts := map[string]int64{}
	var order []string
	for _, kv := range usage {
		name := PtQNormalizeModelName(kv.K)
		if name == "" {
			name = kv.K
		}
		var n int64
		switch v := kv.V.(type) { // int(v); what it rejects is skipped
		case string:
			i, ok := platform.PyParseIntStr(v)
			if !ok {
				continue
			}
			n = int64(i)
		default:
			f, st := pyx.FloatAny(v)
			if st != pyx.FloatOK || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			n = int64(f)
		}
		if _, seen := counts[name]; !seen {
			order = append(order, name)
		}
		counts[name] += n
	}
	best := ""
	for _, name := range order {
		if best == "" || counts[name] > counts[best] {
			best = name
		}
	}
	return best
}

// ResolveSessionModelTier12 is the first two tiers; ok=false when Python
// would go on to the trends view.
func ResolveSessionModelTier12(e *platform.Env, sessionID string) (string, bool) {
	if sessionID != "" {
		if first, ok := SessionTranscript(e.ClaudeDir, pyx.SanitizeSessionID(sessionID)); ok {
			if model := PtQDominantModel(first); model != "" {
				return model, true
			}
		}
	}
	envModel := store.EnvOr(e, "CLAUDE_MODEL")
	if envModel == "" {
		envModel = store.EnvOr(e, "ANTHROPIC_MODEL")
	}
	if envModel != "" {
		switch n := PtQNormalizeModelName(envModel); n {
		case "opus", "sonnet", "haiku":
			return n, true
		}
	}
	return "", false
}

// SessionTranscript is sorted((claude_dir / "projects").glob(f"*/{sid}.jsonl"))[0]
// (WindowsPath order compares case-folded parts); ok=false when there is
// none. A hook resolves the model several times, and the glob stats every
// project folder (10-30 ms): a match found is kept for a minute (a hook
// process lives far less; a long-running one globs again), while it exists.
func SessionTranscript(claudeDir, sid string) (string, bool) {
	key := claudeDir + "\x00" + sid
	sessionTranscriptMemo.mu.Lock()
	hit, found := sessionTranscriptMemo.m[key]
	sessionTranscriptMemo.mu.Unlock()
	if found && time.Since(hit.at) < sessionTranscriptKeep {
		if _, err := os.Lstat(hit.path); err == nil {
			return hit.path, true
		}
	}
	matches, _ := filepath.Glob(filepath.Join(claudeDir, "projects", "*", sid+".jsonl"))
	if len(matches) == 0 {
		return "", false
	}
	sort.Slice(matches, func(i, j int) bool {
		a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
		if a != b {
			return a < b
		}
		return matches[i] < matches[j]
	})
	sessionTranscriptMemo.mu.Lock()
	if sessionTranscriptMemo.m == nil {
		sessionTranscriptMemo.m = map[string]sessionTranscriptHit{}
	}
	sessionTranscriptMemo.m[key] = sessionTranscriptHit{matches[0], time.Now()}
	sessionTranscriptMemo.mu.Unlock()
	return matches[0], true
}

const sessionTranscriptKeep = time.Minute

type sessionTranscriptHit struct {
	path string
	at   time.Time
}

var sessionTranscriptMemo struct {
	mu sync.Mutex
	m  map[string]sessionTranscriptHit
}

// PtQDominantModel is tier 1: the most frequent normalized message.model of
// the transcript (first seen wins ties), "" when none or unreadable. The
// answer is a function of the file's bytes alone: it is counted from the
// state file of the last count (pt_quality_dominant_state.go), else memoized
// per process (pt_quality_dominant.go).
func PtQDominantModel(path string) string {
	if m, ok := ptQDominantIncremental(path); ok {
		return m
	}
	if m, hit := ptQDominantMemoMatchFile(path); hit {
		return m
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if m, hit := ptQDominantMemoGet(data); hit {
		return m
	}
	m := ptQDominantOf(data)
	ptQDominantMemoPut(data, m)
	return m
}

// ptQDominantOf is the dominant model of a transcript's bytes, read as text
// with errors="replace" in universal-newline mode.
func ptQDominantOf(data []byte) string {
	var dm ptQDominantCounter
	if bytes.IndexByte(data, '\r') >= 0 {
		text := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n")
		for line := range strings.SplitSeq(text, "\n") {
			if line != "" && ptQDominantMayCount(line) {
				dm.addLine(line)
			}
		}
		return dm.best()
	}
	// No "\r": the universal-newline lines are the "\n"-separated pieces, and
	// errors="replace" decodes each piece as it decodes the whole text (a
	// "\n" byte never belongs to a multi-byte sequence).
	for len(data) > 0 {
		raw := data
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			raw, data = data[:nl], data[nl+1:]
		} else {
			data = nil
		}
		dm.addRaw(raw)
	}
	return dm.best()
}

var ptQDominantKey, ptQDominantEsc = []byte(`"model"`), []byte(`\u006`)

// addRaw counts one "\n"-separated piece of a transcript without "\r".
// errors="replace" keeps every ASCII byte: the raw bytes answer
// ptQDominantMayCount for the decoded text.
func (c *ptQDominantCounter) addRaw(raw []byte) {
	if len(raw) > 0 && (bytes.Contains(raw, ptQDominantKey) || bytes.Contains(raw, ptQDominantEsc)) {
		c.addLine(pyx.CmDecodeUTF8Replace(raw))
	}
}

// ptQDominantMayCount: the line can decode to a record with a "model" key.
// JSON spells that key as the literal "model" token, or with a \u escape of
// one of its letters (code points 0x64, 0x65, 0x6C, 0x6D, 0x6F: every such
// escape starts \u006); no other escape gives an ASCII letter.
func ptQDominantMayCount(line string) bool {
	return strings.Contains(line, `"model"`) || strings.Contains(line, `\u006`)
}

// ptQDominantCounter counts message.model values as the lines spell them, in
// first-seen order; best normalizes them. The counts are kept raw so a
// count saved across processes (pt_quality_dominant_state.go) never depends
// on PtQNormalizeModelName as it was when it was saved.
type ptQDominantCounter struct {
	counts map[string]int    // raw name -> lines
	order  []string          // raw names, first seen first
	norm   map[string]string // raw name -> normalized, filled by best
}

// addLine counts one line as json.loads reads it (lone surrogates as
// stand-ins); a line that is not JSON, or one this port cannot judge, counts
// nothing. Plain JSON is read for message.model alone (pyx.JSONFastStrAt
// answers what the decoded value holds there); anything else is decoded,
// through the line memo the tail readers fill.
func (c *ptQDominantCounter) addLine(line string) {
	if m, found, decided := pyx.JSONFastStrAt(line, "message", "model"); decided {
		if found {
			c.addModel(m)
		}
		return
	}
	if v, ok := ptQLenientLoads(line, false); ok {
		c.addRecord(v)
	}
}

// addRecord counts one decoded line.
func (c *ptQDominantCounter) addRecord(v any) {
	d, ok := v.(pyx.Dict)
	if !ok {
		return
	}
	msg, ok := pyx.DictGetOr(d, "message", nil).(pyx.Dict)
	if !ok {
		return
	}
	s, isStr := pyx.DictGetOr(msg, "model", nil).(string)
	if !isStr {
		return // _normalize_model_name(non-str) is None
	}
	c.addModel(s)
}

// addModel counts one message.model str.
func (c *ptQDominantCounter) addModel(s string) {
	if s == "" {
		return // falsy
	}
	if c.counts == nil {
		c.counts = map[string]int{}
	}
	if c.counts[s] == 0 {
		c.order = append(c.order, s)
	}
	c.counts[s]++
}

// best is the most frequent normalized name, the first seen on a tie: the
// raw counts summed per normalized name, in the order the normalized names
// were first seen (that of the first raw name giving each).
func (c *ptQDominantCounter) best() string {
	if len(c.order) == 0 {
		return ""
	}
	if c.norm == nil {
		c.norm = make(map[string]string, len(c.order))
	}
	totals := make(map[string]int, len(c.order))
	var order []string
	for _, raw := range c.order {
		n, seen := c.norm[raw] // a pure function of the name: once per distinct name
		if !seen {
			n = PtQNormalizeModelName(raw)
			c.norm[raw] = n
		}
		if n == "" {
			continue
		}
		if totals[n] == 0 {
			order = append(order, n)
		}
		totals[n] += c.counts[raw]
	}
	best := ""
	for _, n := range order {
		if best == "" || totals[n] > totals[best] {
			best = n
		}
	}
	return best
}

// PtQCompressionEvent is one trends._log_compression_event call.
type PtQCompressionEvent struct {
	Feature                      string
	OriginalText, CompressedText string
	SessionID                    string // "" = None
	Detail                       string // "" = None
	Verified                     bool
	Tier                         string // "" = None
}

// PtQPlannedEvent is the row the call inserts (timestamp added at run time).
type PtQPlannedEvent struct {
	sessionID, sessionUUID, feature, detail, model, tier any
	original, compressed                                 int64
	ratio                                                any
	verified                                             int64
}

// PlanCompressionEvent resolves everything _log_compression_event computes
// before the INSERT (read-only). nil: _init_trends_db raises, which the
// function's own `except Exception` swallows (no row). nil too when the
// credential redactor cannot run or refuses a field: the row is not stored
// (fail closed), the hook goes on.
func PlanCompressionEvent(e *platform.Env, ev PtQCompressionEvent) *PtQPlannedEvent {
	const refusedWhy = "the credential redactor cannot vouch for a compression event; the row is not stored"
	if !PtCompressionLogSure() {
		redact.Trace(refusedWhy)
		return nil
	}
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate", store.TrendsAnyErr) {
		return nil
	}
	orig, comp := pyx.EstimateTokens(ev.OriginalText), pyx.EstimateTokens(ev.CompressedText)
	var ratio any = 0.0
	if orig > 0 {
		ratio = pyx.RoundN(pyx.Fl(1.0-float64(comp)/float64(orig)), 4).Value()
	}
	refused := false
	red := func(s string) string {
		r, ok := redact.Credentials(s, false)
		refused = refused || !ok
		return r
	}
	p := &PtQPlannedEvent{original: orig, compressed: comp, ratio: ratio}
	p.feature = red(ev.Feature)
	sid := ""
	if ev.SessionID != "" {
		sid = red(ev.SessionID)
		p.sessionID = sid
	}
	if ev.Detail != "" {
		p.detail = red(ev.Detail)
	}
	if refused {
		redact.Trace(refusedWhy)
		return nil
	}
	if u := pyx.ExtractSessionUUID(sid); u != "" {
		p.sessionUUID = u
	}
	p.model = ResolveSessionModel(e, sid)
	if ev.Verified {
		p.verified = 1
	}
	if ev.Tier != "" {
		p.tier = ev.Tier
	}
	return p
}

// RunCompressionEvent is the INSERT (errors are swallowed, as in Python). A
// trends.db that stays locked past a short wait queues the row for collect
// (trends_spool.go) instead of holding the hook up to 5 s.
func RunCompressionEvent(e *platform.Env, p *PtQPlannedEvent) {
	if p == nil {
		return
	}
	path, ok := e.TrendsDB()
	if !ok {
		return
	}
	store.TrendsWriteOrSpool(path, PtQCompressionRow(p, nil))
}

// PtQCompressionRow is the compression_events row of a planned event, with
// the command pattern cmd (nil = NULL), stamped now. quality_preserved is the
// facade's default, True.
func PtQCompressionRow(p *PtQPlannedEvent, cmd any) *store.TrendsRow {
	return &store.TrendsRow{Table: "compression_events",
		Cols: []string{"timestamp", "session_id", "session_uuid", "feature", "command_pattern", "original_tokens",
			"compressed_tokens", "compression_ratio", "quality_preserved", "verified", "detail", "model", "tier", "origin"},
		Vals: []any{pyx.PyNowISO(time.Now()), p.sessionID, p.sessionUUID, p.feature, cmd, p.original, p.compressed, p.ratio,
			int64(1), p.verified, p.detail, p.model, p.tier, platform.RunOrigin()}}
}
