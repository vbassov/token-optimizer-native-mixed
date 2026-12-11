//go:build windows

package desktop

// dk_mod_fresh_windows.go: mod_fresh_booking.record (fresh): an
// estimated-only receipt for a Start fresh action. The transcript walk is
// col_counted_scan.go's ledger.ColCtdWalk (counted_subagents.walk); a transcript
// over LARGE_BYTES hands off there.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dkModCreateFresh = "CREATE TABLE IF NOT EXISTS mod_fresh_receipts " +
		"(action_id TEXT PRIMARY KEY, session_uuid TEXT NOT NULL UNIQUE, timestamp TEXT NOT NULL, " +
		"dropped_tokens INTEGER, prior_turns INTEGER, estimated_turns REAL, " +
		"estimated_usd REAL, cohort_size INTEGER NOT NULL, model TEXT, " +
		"detail TEXT NOT NULL)"
	dkModFreshPrevious = "SELECT action_id, session_uuid FROM mod_fresh_receipts " +
		"WHERE action_id=? OR session_uuid=?"
	dkModFreshCalls = "SELECT api_calls FROM session_log WHERE date >= ? AND date < ? AND session_uuid != ? " +
		"AND COALESCE(is_sidechain,0)=0 AND api_calls >= ? ORDER BY date DESC LIMIT 1000"
	dkModFreshInsert = "INSERT INTO mod_fresh_receipts(action_id,session_uuid,timestamp,dropped_tokens,prior_turns," +
		"estimated_turns,estimated_usd,cohort_size,model,detail) VALUES(?,?,?,?,?,?,?,?,?,?)"
	dkModFreshDetail = "from the Claude Code mod; estimated old context less handoff; persistent setup may remain; " +
		"continuation capped at 10 turns"
	dkModMinCohort = 5
	dkModMaxTurns  = 10
)

// globSession is list((CLAUDE_DIR / 'projects').glob('*/' + sid + '.jsonl'))
// as CPython 3.12's pathlib runs it: every segment is a _WildcardSelector, so
// each project directory is listed and its names matched with
// re.IGNORECASE; a match keeps its on-disk spelling (dkModGlobName).
func globSession(c *keepwarm.DkModCtx, sid string) []string {
	projects := filepath.Join(c.E.ClaudeDir, "projects")
	ents, err := os.ReadDir(projects)
	if err != nil {
		return nil
	}
	want := sid + ".jsonl"
	var out []string
	for _, en := range ents {
		dir := filepath.Join(projects, en.Name())
		if !platform.IsDirFollow(dir) {
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if dkModGlobName(f.Name(), want) {
				if strings.ContainsRune(f.Name(), utf8.RuneError) {
					pyx.PtQFail("session file name with U+FFFD (maybe a lone surrogate)")
				}
				out = append(out, filepath.Join(dir, f.Name()))
			}
		}
	}
	return out
}

// dkModGlobName is re.compile(fnmatch.translate(pat), re.IGNORECASE).match
// for a pat of [A-Za-z0-9._-] only (no wildcard): a letter matches every
// character whose simple lowercase is its lowercase (U+0130 for i, U+212A
// for k) plus sre's extra equivalences i / U+0131 and s / U+017F; the rest
// match exactly.
func dkModGlobName(name, pat string) bool {
	rs := []rune(name)
	if len(rs) != len(pat) {
		return false
	}
	for i, r := range rs {
		p := rune(pat[i])
		lp := unicode.ToLower(p)
		if lp == p && unicode.ToUpper(p) == p { // not cased: '.', '-', '_', digits
			if r != p {
				return false
			}
			continue
		}
		if unicode.ToLower(r) == lp || lp == 'i' && r == 0x131 || lp == 's' && r == 0x17F {
			continue
		}
		return false
	}
	return true
}

// dkModColInt is int(value) for a session_log.api_calls value.
func dkModColInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case float64:
		return keepwarm.DkModTruncFloat(x)
	case string:
		return keepwarm.DkModIntOf(x)
	}
	pyx.PtQFail("api_calls of an unusual type")
	return 0
}

// fresh is mod_fresh_booking.record(facade, event).
func fresh(c *keepwarm.DkModCtx, ev pyx.JsonObj) (res pyx.JsonObj) {
	defer dkModCatch(&res)
	sid, ok1 := dkModID(pyx.PtQGet(ev, "session_id", nil))
	ident, ok2 := dkModID(pyx.PtQGet(ev, "action_id", nil))
	if !ok1 || !ok2 {
		return dkModFail("invalid-identity")
	}
	uuid := pyx.PtExtractSessionUUID(sid)
	if uuid == "" {
		return dkModFail("session-unjoinable")
	}
	tv, has := pyx.JsonObjGet(ev, "timestamp")
	if !has {
		keepwarm.DkModRaise("KeyError")
	}
	stamp := keepwarm.DkModFloat(tv)
	tokV, hV := pyx.PtQGet(ev, "before_tokens", nil), pyx.PtQGet(ev, "handoff_tokens_estimate", nil)
	var tok, hand int64
	badTok, badHand := false, false
	if tokV != nil {
		n, isInt := keepwarm.DkModPyInt(tokV)
		tok, badTok = n, !isInt || n < 0
	}
	if hV != nil {
		n, isInt := keepwarm.DkModPyInt(hV)
		hand, badHand = n, !isInt || n < 0
	}
	if !keepwarm.DkModFinite64(stamp) || stamp <= 0 || badTok || badHand {
		return dkModFail("invalid-evidence")
	}
	var tokens *int64
	if tokV != nil && hV != nil {
		t := max(0, tok-hand)
		tokens = &t
	}

	hint := pyx.PtQGet(ev, "transcript_path", nil)
	pathStr, havePath := "", false
	if pyx.PtQTruthy(hint) {
		s, isS := hint.(string)
		if !isS {
			keepwarm.DkModRaise("TypeError") // Path(non-str)
		}
		pathStr, havePath = s, true
	} else if cands := globSession(c, sid); len(cands) == 1 {
		pathStr, havePath = cands[0], true
	}
	usable := false
	var p keepwarm.DkModPath
	if havePath {
		p = keepwarm.DkModTranscriptPath(pathStr)
		if p.Name == sid+".jsonl" && !platform.IsSymlink(p.Str) {
			st, err := os.Stat(p.Str)
			switch {
			case err == nil:
				usable = st.Mode().IsRegular() && st.Size() <= dkModMaxTranscript
			case !os.IsNotExist(err):
				pyx.PtQFail("is_file() of a path stat refuses") // 3.12 raises, 3.13 says False
			}
		}
	}
	var usage pyx.JsonObj
	var model any
	var turns []ledger.ColCtdTurn
	if usable {
		if u, m, _, found := c.LastUsage(p.Str); found {
			usage, model = u, m
		}
		turns = ledger.ColCtdWalk(p.Str, false).Turns
	}
	if stamp >= 253402300800 {
		pyx.PtQFail("fromtimestamp(utc) beyond year 9999")
	}
	sec, us := dkModSplitStamp(stamp)
	cutoff := time.Unix(sec, us*1000).UTC()
	cutoffUS := sec*1_000_000 + us
	var prior *int64
	if usable {
		n := int64(0)
		for _, t := range turns {
			if t.Us <= cutoffUS {
				n++
			}
		}
		prior = &n
	}
	var card map[string]float64
	if pyx.PtQTruthy(model) && tokens != nil && *tokens != 0 {
		ms, isS := model.(string)
		if !isS {
			pyx.PtQFail("model id of an unusual type")
		}
		t := c.AllPrices().Tier(c.TierName())
		card = dbcore.UpsExactCard(ms, dbcore.UpsPriceTables{Models: t.Models, Lc: t.Lc}, tokens)
	}
	switch model.(type) {
	case nil, string:
	default:
		pyx.PtQFail("a model value bound as a SQL parameter")
	}
	stampISO := dkModLocalISO(stamp)
	start := cutoff.Add(-90 * 24 * time.Hour).Format("2006-01-02")
	end := cutoff.Format("2006-01-02")

	db := connect(c)
	defer dkModGuard(db)
	dkModExec(db, dkModCreateFresh)
	keepwarm.DkModDB(db.Commit())
	keepwarm.DkModDB(db.Begin("BEGIN IMMEDIATE"))
	if prev := dkModQuery(db, dkModFreshPrevious, ident, uuid); len(prev) > 0 {
		keepwarm.DkModDB(db.Rollback())
		all := true
		for _, r := range prev {
			if !keepwarm.DkModStrIs(r[1], uuid) {
				all = false
			}
		}
		return pyx.JsonObj{{K: "ok", V: all}, {K: "duplicate", V: true}}
	}
	var calls []int64
	if prior != nil && *prior != 0 {
		for _, r := range dkModQuery(db, dkModFreshCalls, start, end, uuid, *prior) {
			if r[0] != nil {
				calls = append(calls, dkModColInt(r[0]))
			}
		}
	}
	_, hasRead := card["cache_read"]
	priced := len(usage) > 0 && tokens != nil && *tokens != 0 && len(card) > 0 && hasRead
	var estTurns, estimate any
	if priced && len(calls) >= dkModMinCohort {
		vals := make([]int64, len(calls))
		for i, n := range calls {
			vals[i] = max(0, n-*prior)
		}
		sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
		k := len(vals)
		var est float64
		if k%2 == 1 {
			if m := vals[k/2]; m < dkModMaxTurns {
				estTurns, est = m, float64(float64(*tokens*m)*card["cache_read"])
			} else {
				estTurns, est = int64(dkModMaxTurns), float64(float64(*tokens*dkModMaxTurns)*card["cache_read"])
			}
		} else {
			m := float64(vals[k/2-1]+vals[k/2]) / 2
			if m < dkModMaxTurns {
				estTurns, est = m, float64(float64(float64(*tokens)*m)*card["cache_read"])
			} else {
				estTurns, est = int64(dkModMaxTurns), float64(float64(*tokens*dkModMaxTurns)*card["cache_read"])
			}
		}
		estimate = est / 1e6
	}
	var tokBind, priorBind any
	if tokens != nil {
		tokBind = *tokens
	}
	if prior != nil {
		priorBind = *prior
	}
	if dkModExec(db, dkModFreshInsert, ident, uuid, stampISO, tokBind, priorBind, estTurns, estimate,
		len(calls), model, dkModFreshDetail) != 1 {
		keepwarm.DkModRaise("ValueError")
	}
	keepwarm.DkModDB(db.Commit())
	return pyx.JsonObj{{K: "ok", V: true}, {K: "duplicate", V: false}, {K: "estimated_usd", V: estimate}, {K: "estimated_turns", V: estTurns}}
}
