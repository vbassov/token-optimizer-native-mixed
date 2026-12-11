package cmdmisc

// ex_debit.go: what a recovery read writes to trends.db:
// quality_archive._log_reexpand_debit (with mcp_archive_tripwire.record_expand,
// trends._log_savings_event and limit_units.log_expand_round_trip) and
// savings_story.record_full_bash_fetch. Everything is read and priced first;
// the returned funcs only write, best effort, as the Python does.
//
// Runs only on a trends.db that _init_trends_db would leave unchanged
// (platform.Env.trendsReady); otherwise the command goes to Python.

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// exMergeRanges is _merge_char_ranges.
func exMergeRanges(in [][2]int) [][2]int {
	if len(in) == 0 {
		return nil
	}
	rs := make([][2]int, len(in))
	for i, r := range in {
		rs[i] = [2]int{min(r[0], r[1]), max(r[0], r[1])}
	}
	sort.Slice(rs, func(i, j int) bool {
		return rs[i][0] < rs[j][0] || rs[i][0] == rs[j][0] && rs[i][1] < rs[j][1]
	})
	out := rs[:1]
	for _, r := range rs[1:] {
		if last := &out[len(out)-1]; r[0] <= last[1] {
			last[1] = max(last[1], r[1])
		} else {
			out = append(out, r)
		}
	}
	return out
}

// exSubtractRanges is _subtract_char_ranges; covered is already merged.
func exSubtractRanges(ranges, covered [][2]int) [][2]int {
	var out [][2]int
	for _, r := range exMergeRanges(ranges) {
		s, e := r[0], r[1]
		cur := s
		for _, c := range covered {
			if c[1] <= cur {
				continue
			}
			if c[0] >= e {
				break
			}
			if c[0] > cur {
				out = append(out, [2]int{cur, min(c[0], e)})
			}
			cur = max(cur, c[1])
			if cur >= e {
				break
			}
		}
		if cur < e {
			out = append(out, [2]int{cur, e})
		}
	}
	return exMergeRanges(out)
}

var exReexpandRangesRe = pyx.LazyRe(`\bchars ((?:[0-9]+-[0-9]+)(?:,[0-9]+-[0-9]+)*)\s*$`)

// exDetailRanges is _reexpand_detail_ranges; nil = the row covers everything
// (no ranges, or none left after clamping).
func exDetailRanges(detail string, total int) [][2]int {
	m := exReexpandRangesRe().FindStringSubmatch(detail)
	if m == nil {
		return nil
	}
	clamp := func(digits string) int {
		n, err := strconv.Atoi(digits)
		if err != nil { // more digits than an int holds
			return total
		}
		return max(0, min(n, total))
	}
	var out [][2]int
	for _, part := range strings.Split(m[1], ",") {
		a, b, _ := strings.Cut(part, "-")
		if s, e := clamp(a), clamp(b); e > s {
			out = append(out, [2]int{s, e})
		}
	}
	return exMergeRanges(out)
}

// exDebitName is re.sub(r"[^A-Za-z0-9_.:-]", "", tool_name)[:120].
func exDebitName(toolName string) string {
	name := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_.:-", r) {
			return r
		}
		return -1
	}, toolName)
	return name[:min(len(name), 120)]
}

// exTrends is the trends.db the writes go to, made ready as _init_trends_db
// leaves it. ready=false: _init_trends_db raises, which the caller's own
// `except Exception` swallows (nothing more is written).
func exTrends() (snap, dbPath string, ready bool) {
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		pyx.PtQFail("not a local Claude host")
	}
	dbPath, ok = e.TrendsDB()
	if !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	}
	ready = store.TrendsReadyOr(e, "trends.db is not ready", store.TrendsAnyErr)
	return filepath.Dir(dbPath), dbPath, ready
}

func exPlanDebit(sdName, id string, t *exText, toolName string, ranges [][2]int, bounded bool) []func() {
	total := len(t.runes)
	var wanted [][2]int
	if !bounded {
		wanted = [][2]int{{0, total}}
	} else {
		for _, r := range ranges {
			if s, e := max(0, min(r[0], total)), max(0, min(r[1], total)); e > s {
				wanted = append(wanted, [2]int{s, e})
			}
		}
	}
	wanted = exMergeRanges(wanted)
	// A cloud or Cowork VM has no local savings ledger: read, do not debit.
	if total <= 0 || len(wanted) == 0 || !platform.PtLocalHost() {
		return nil
	}
	sid := pyx.PtSanitizeSessionID(sdName)
	if strings.HasPrefix(sid, "rollout-") {
		pyx.PtQFail("rollout session uuid")
	}
	snap, dbPath, ready := exTrends()
	var writes []func()
	if strings.Contains(toolName, "__") {
		writes = append(writes, func() {
			posttool.PtTripwireExec(snap, "INSERT INTO mcp_archive_expand_calls SELECT ?,?,? WHERE EXISTS "+
				"(SELECT 1 FROM mcp_archive_net_observations WHERE session=? AND archive_id=?)",
				sid, id, platform.PtNow(), sid, id)
		})
	}
	// From here _record_expand_debit's `except Exception: pass` ends the call
	// on any error: _init_trends_db raising (here, or in _log_savings_event
	// for a database that did not exist), the database not opening, the
	// query failing. The expand result is still printed.
	if !ready {
		return writes
	}
	db, ok := platform.SqlConnectRO(dbPath, 5*time.Second)
	if !ok {
		return writes
	}
	defer db.Close()
	n := len(id)
	rows, err := db.Query("SELECT detail FROM savings_events WHERE event_type='tool_archive_reexpand' "+
		"AND (session_id = ? OR (? IS NULL AND session_id IS NULL)) "+
		"AND (detail = ? OR substr(detail, 1, ?) = ? OR substr(detail, 1, ?) = ?)",
		sid, sid, id, n+2, id+" (", n+1, id+" ")
	if err != nil {
		return writes
	}
	var covered [][2]int
	for _, row := range rows {
		detail, isStr := row[0].(string)
		if !isStr || !pyx.PtASCII(detail) {
			pyx.PtQFail("prior debit detail")
		}
		prior := exDetailRanges(detail, total)
		if prior == nil {
			covered = [][2]int{{0, total}}
			break
		}
		covered = append(covered, prior...)
	}
	debited := exSubtractRanges(wanted, exMergeRanges(covered))
	if len(debited) == 0 {
		return writes
	}
	var fresh strings.Builder
	var spec []string
	for _, r := range debited {
		fresh.WriteString(string(t.runes[r[0]:r[1]]))
		spec = append(spec, strconv.Itoa(r[0])+"-"+strconv.Itoa(r[1]))
	}
	tokens := pyx.PtEstimateTokens(fresh.String())
	if tokens <= 0 {
		return writes
	}
	name := exDebitName(toolName)
	detail := id
	if name != "" {
		detail = id + " (" + name + ")"
	}
	same := len(debited) == len(wanted)
	for i := 0; same && i < len(debited); i++ {
		same = debited[i] == wanted[i]
	}
	if bounded || !same {
		detail += " chars " + strings.Join(spec, ",")
	}
	row, ok := codemap.PrrPlanSavings("tool_archive_reexpand", tokens, sid, detail)
	if !ok {
		pyx.PtQFail("session model or price")
	}
	writes = append(writes, func() { codemap.Write(row, snap) })

	// log_expand_round_trip: its next-request lookup selects
	// session_log.session_id, a column the schema does not have, so it always
	// ends in the "unknown" marker.
	cols, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		pyx.PtQFail("session_log columns")
	}
	for _, c := range cols {
		if c[1] == "session_id" {
			pyx.PtQFail("session_log has a session_id column")
		}
	}
	feature := name
	if feature == "" {
		feature = "tool_archive"
	}
	marker, ok := codemap.PrrPlanSavings("expand_round_trip", 1, sid, id+" ("+feature+") round_trip_unknown")
	if !ok {
		pyx.PtQFail("session model or price")
	}
	marker.Tokens, marker.Cost = 0, 0
	return append(writes, func() { codemap.Write(marker, snap) })
}

func exPlanFullFetch(sdName, id, response string) func() {
	if !platform.PtLocalHost() {
		return func() {}
	}
	_, dbPath, ready := exTrends()
	if !ready {
		return func() {} // record_full_bash_fetch's except Exception: pass
	}
	tokens := pyx.PtEstimateTokens(response)
	return func() {
		db, err := platform.SqlConnect(dbPath, 5*time.Second, false)
		if err != nil {
			return
		}
		defer db.Close()
		if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
			return
		}
		if _, err := db.Exec("CREATE TABLE IF NOT EXISTS archive_full_fetches " +
			"(timestamp TEXT NOT NULL, session_id TEXT NOT NULL, " +
			"tool_use_id TEXT NOT NULL, tokens INTEGER NOT NULL)"); err != nil {
			return
		}
		if _, err := db.Exec("INSERT INTO archive_full_fetches VALUES (?, ?, ?, ?)",
			pyx.PtPyNowISO(time.Now()), sdName, id, tokens); err != nil {
			_ = db.Rollback()
			return
		}
		_ = db.Commit()
	}
}
