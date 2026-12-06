package main

// ex_debit.go: what a recovery read writes to trends.db:
// quality_archive._log_reexpand_debit (with mcp_archive_tripwire.record_expand,
// trends._log_savings_event and limit_units.log_expand_round_trip) and
// savings_story.record_full_bash_fetch. Everything is read and priced first;
// the returned funcs only write, best effort, as the Python does.
//
// Runs only on a trends.db that _init_trends_db would leave unchanged
// (ptQEnv.trendsReady); otherwise the command goes to Python.

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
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

var exReexpandRangesRe = regexp.MustCompile(`\bchars ((?:[0-9]+-[0-9]+)(?:,[0-9]+-[0-9]+)*)\s*$`)

// exDetailRanges is _reexpand_detail_ranges; nil = the row covers everything
// (no ranges, or none left after clamping).
func exDetailRanges(detail string, total int) [][2]int {
	m := exReexpandRangesRe.FindStringSubmatch(detail)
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

// exTrends is the ready trends.db the writes go to.
func exTrends() (snap, dbPath string) {
	e, ok := ptQualityEnvLive(time.Now())
	if !ok {
		ptQFail("not a local Claude host")
	}
	dbPath, ok = e.trendsDB()
	if !ok || !e.trendsReady() {
		ptQFail("trends.db is not ready")
	}
	return filepath.Dir(dbPath), dbPath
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
	if total <= 0 || len(wanted) == 0 {
		return nil
	}
	sid := ptSanitizeSessionID(sdName)
	if strings.HasPrefix(sid, "rollout-") {
		ptQFail("rollout session uuid")
	}
	snap, dbPath := exTrends()
	var writes []func()
	if strings.Contains(toolName, "__") {
		writes = append(writes, func() {
			ptTripwireExec(snap, "INSERT INTO mcp_archive_expand_calls SELECT ?,?,? WHERE EXISTS "+
				"(SELECT 1 FROM mcp_archive_net_observations WHERE session=? AND archive_id=?)",
				sid, id, ptNow(), sid, id)
		})
	}
	db, ok := pyConnectRO(dbPath, 5*time.Second)
	if !ok {
		ptQFail("trends.db does not open")
	}
	defer db.close()
	n := len(id)
	rows, err := db.query("SELECT detail FROM savings_events WHERE event_type='tool_archive_reexpand' "+
		"AND (session_id = ? OR (? IS NULL AND session_id IS NULL)) "+
		"AND (detail = ? OR substr(detail, 1, ?) = ? OR substr(detail, 1, ?) = ?)",
		sid, sid, id, n+2, id+" (", n+1, id+" ")
	if err != nil {
		ptQFail("savings_events query")
	}
	var covered [][2]int
	for _, row := range rows {
		detail, isStr := row[0].(string)
		if !isStr || !ptASCII(detail) {
			ptQFail("prior debit detail")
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
	tokens := ptEstimateTokens(fresh.String())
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
	row, ok := prrPlanSavings("tool_archive_reexpand", tokens, sid, detail)
	if !ok {
		ptQFail("session model or price")
	}
	writes = append(writes, func() { row.write(snap) })
	if !exNextRequestOnRecord(db, sid) {
		feature := name
		if feature == "" {
			feature = "tool_archive"
		}
		marker, ok := prrPlanSavings("expand_round_trip", 1, sid, id+" ("+feature+") round_trip_unknown")
		if !ok {
			ptQFail("session model or price")
		}
		marker.tokens, marker.cost = 0, 0
		writes = append(writes, func() { marker.write(snap) })
	}
	// A next request on record logs nothing: log_expand_round_trip passes
	// _log_savings_event an argument it does not take and swallows the error.
	return writes
}

// exNextRequestOnRecord is _find_next_request_cache_read(facade, sid) != None.
func exNextRequestOnRecord(db *pyDB, sid string) bool {
	row, err := db.queryRow("SELECT jsonl_path FROM session_log WHERE session_id = ? AND jsonl_path IS NOT NULL LIMIT 1", sid)
	if err != nil {
		ptQFail("session_log query")
	}
	if row == nil {
		return false
	}
	path, isStr := row[0].(string)
	if !isStr {
		ptQFail("jsonl_path that is not text")
	}
	if path == "" || !isFileFollow(path) {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false // OSError
	}
	seen := map[string]bool{}
	for _, line := range exUniversalLines(strings.ToValidUTF8(string(data), "�")) {
		line = pyStrip(line)
		if line == "" {
			continue
		}
		v, err := pyJSONLoads(line)
		if err != nil {
			if errors.Is(err, errPyJSONUnsure) {
				ptQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		o, ok := v.(pyObj)
		if !ok {
			continue
		}
		msg, _ := ptQGet(o, "message", nil).(pyObj)
		usage, isDict := ptQGet(msg, "usage", nil).(pyObj)
		if !isDict {
			if usage, isDict = ptQGet(o, "usage", nil).(pyObj); !isDict {
				continue
			}
		}
		mid := ptQGet(msg, "id", nil)
		if !ptQTruthy(mid) {
			mid = ptQGet(o, "requestId", nil)
		}
		if ptQTruthy(mid) {
			s, isStr := mid.(string)
			if !isStr {
				ptQFail("request id that is not a str")
			}
			if seen[s] {
				continue
			}
			seen[s] = true
		}
		raw := ptQGet(usage, "cache_read_input_tokens", nil)
		if !ptQTruthy(raw) {
			raw = ptQGet(usage, "cache_read", nil)
		}
		if !ptQTruthy(raw) {
			continue // 0
		}
		cr, ok := exPyIntOf(raw)
		if !ok {
			ptQFail("int(cache_read) raises") // logs nothing at all
		}
		if cr.Sign() > 0 && (ptQTruthy(ptQGet(msg, "model", nil)) || ptQTruthy(ptQGet(o, "model", nil))) {
			return true
		}
	}
	return false
}

func exPlanFullFetch(sdName, id, response string) func() {
	_, dbPath := exTrends()
	tokens := ptEstimateTokens(response)
	return func() {
		db, err := pyConnect(dbPath, 5*time.Second, false)
		if err != nil {
			return
		}
		defer db.close()
		if _, err := db.exec("PRAGMA busy_timeout=5000"); err != nil {
			return
		}
		if _, err := db.exec("CREATE TABLE IF NOT EXISTS archive_full_fetches " +
			"(timestamp TEXT NOT NULL, session_id TEXT NOT NULL, " +
			"tool_use_id TEXT NOT NULL, tokens INTEGER NOT NULL)"); err != nil {
			return
		}
		if _, err := db.exec("INSERT INTO archive_full_fetches VALUES (?, ?, ?, ?)",
			ptPyNowISO(time.Now()), sdName, id, tokens); err != nil {
			_ = db.rollback()
			return
		}
		_ = db.commit()
	}
}
