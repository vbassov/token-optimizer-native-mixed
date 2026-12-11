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
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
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
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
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
	doc, err := pyx.JsonLoads(raw)
	usage, isObj := doc.(pyx.JsonObj)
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
		sid := pyx.PtSanitizeSessionID(sessionID)
		matches, _ := filepath.Glob(filepath.Join(e.ClaudeDir, "projects", "*", sid+".jsonl"))
		// sorted() of WindowsPath compares case-folded parts.
		sort.Slice(matches, func(i, j int) bool {
			a, b := strings.ToLower(matches[i]), strings.ToLower(matches[j])
			if a != b {
				return a < b
			}
			return matches[i] < matches[j]
		})
		if len(matches) > 0 {
			if model := PtQDominantModel(matches[0]); model != "" {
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

// PtQDominantModel is tier 1: the most frequent normalized message.model of
// the transcript (first seen wins ties), "" when none or unreadable.
func PtQDominantModel(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	// Read as text with errors="replace" in universal-newline mode.
	text := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n")
	counts := map[string]int{}
	var order []string
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			continue
		}
		v, err := (&pyx.SurMasker{}).Loads(line)
		if err != nil {
			continue // not JSON, or a line this port cannot judge
		}
		d, ok := v.(pyx.JsonObj)
		if !ok {
			continue
		}
		msg, ok := pyx.PtQGet(d, "message", nil).(pyx.JsonObj)
		if !ok {
			continue
		}
		m := pyx.PtQGet(msg, "model", nil)
		if !pyx.PtQTruthy(m) {
			continue
		}
		if _, isStr := m.(string); !isStr {
			continue // _normalize_model_name(non-str) is None
		}
		n := PtQNormalizeModelName(m)
		if n == "" {
			continue
		}
		if counts[n] == 0 {
			order = append(order, n)
		}
		counts[n]++
	}
	best := ""
	for _, n := range order {
		if best == "" || counts[n] > counts[best] {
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
		redact.RdTrace(refusedWhy)
		return nil
	}
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate", store.TrendsAnyErr) {
		return nil
	}
	orig, comp := pyx.PtEstimateTokens(ev.OriginalText), pyx.PtEstimateTokens(ev.CompressedText)
	var ratio any = 0.0
	if orig > 0 {
		ratio = pyx.RoundN(pyx.Fl(1.0-float64(comp)/float64(orig)), 4).Value()
	}
	refused := false
	red := func(s string) string {
		r, ok := redact.RedactCredentials(s, false)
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
		redact.RdTrace(refusedWhy)
		return nil
	}
	if u := pyx.PtExtractSessionUUID(sid); u != "" {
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
		Vals: []any{pyx.PtPyNowISO(time.Now()), p.sessionID, p.sessionUUID, p.feature, cmd, p.original, p.compressed, p.ratio,
			int64(1), p.verified, p.detail, p.model, p.tier, platform.PtRunOrigin()}}
}
