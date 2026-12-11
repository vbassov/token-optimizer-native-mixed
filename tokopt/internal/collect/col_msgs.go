package collect

// col_msgs.go: message counts that follow the replay rule (upstream 39aba75d,
// b58f17d9, 35c4e32c, 61d9f752).
//
// A resume, fork or teleport copy of a transcript repeats replies another
// session already billed. Netting gives such a request zero calls; its reply
// is then taken out of the day's message count too, so the copy adds neither
// dollars nor messages. Rows stored before that rule carry no
// messages_version stamp:
//
//   - current side (ColMessagesSQL): an unstamped collector row counts as having
//     no messages, because a replayed reply there makes today look cheaper per
//     message and would raise a saving;
//   - baseline side (ColBaselineMessagesSQL): the stored count stands, because
//     extra messages there make the past look cheaper and can only understate.
//
// Collect re-parses unstamped rows within its per-pass caps, and stamps at once
// the rows whose claims prove they share no request with another session
// (colStampUnsharedMessages).

import (
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colMessagesVersion changes when a stored row's message count changes meaning.
// 1: replayed replies netted at collection.
const colMessagesVersion = 1

var (
	ColMessagesSQL = "CASE WHEN usage_parser_version IS NOT NULL AND COALESCE(messages_version,0)<" +
		strconv.Itoa(colMessagesVersion) + " THEN 0 ELSE COALESCE(message_count,0) END"
	ColBaselineMessagesSQL = "COALESCE(message_count,0)"
)

// ColReplayedReplies is session_activity.replayed_replies(before, after): {day:
// replies} of requests another transcript already counted (their net usage has
// zero calls). before/after are the request maps around netting.
func ColReplayedReplies(before, after *colReqs) map[string]int64 {
	out := map[string]int64{}
	if before == nil || after == nil {
		return out
	}
	seen := map[string]bool{}
	for _, k := range before.keys {
		u := before.m[k]
		base, ok := colRequestBaseKey(k)
		if !ok || seen[base] || store.ColTruthy(ColGet(u, "advisor")) || !store.ColTruthy(ColGet(u, "day")) {
			continue
		}
		net, has := after.m[k]
		if !has {
			continue
		}
		if n := ColGetDef(net, "n", int64(1)); store.ColTruthy(n) && ColPyInt(n) > 0 {
			continue
		}
		seen[base] = true
		out[pyx.PtQStr(ColGet(u, "day"))]++
	}
	return out
}

// colNetReplayedMessages is session_activity.net_replayed_messages: a copy of
// per-day metrics without the replies a copy replayed.
func colNetReplayedMessages(metrics pyx.JsonObj, before, after *colReqs) pyx.JsonObj {
	replayed := ColReplayedReplies(before, after)
	if len(replayed) == 0 {
		return metrics
	}
	out := make(pyx.JsonObj, len(metrics))
	for i, kv := range metrics {
		out[i] = kv
		row, isDict := kv.V.(pyx.JsonObj)
		n, hit := replayed[kv.K]
		if !hit || !isDict {
			continue
		}
		have := int64(0)
		if v := ColGet(row, "message_count"); store.ColTruthy(v) {
			have = ColPyInt(v)
		}
		out[i].V = quality.JsonObjSet(ledger.ColCopyObj(row), "message_count", max(0, have-n))
	}
	return out
}

// colBilledDays is session_activity.billed_days(requests): days on which a
// request still bills tokens after deduplication.
func colBilledDays(reqs *colReqs) map[string]bool {
	out := map[string]bool{}
	if reqs == nil {
		return out
	}
	for _, k := range reqs.keys {
		u := reqs.m[k]
		if !store.ColTruthy(ColGet(u, "day")) {
			continue
		}
		var sum int64
		for _, f := range []string{"inp", "out", "cr", "cc"} {
			if v := ColGet(u, f); store.ColTruthy(v) {
				sum += ColPyInt(v)
			}
		}
		if sum > 0 {
			out[pyx.PtQStr(ColGet(u, "day"))] = true
		}
	}
	return out
}

// colWindowMessages is session_activity.window_messages(parsed, before, after,
// start, end): the messages on billed days inside [start, end], net of copies.
// An undated count is kept only when every billed request falls on one day;
// ok=false is a multiday one (missing, never the whole session).
func colWindowMessages(parsed pyx.JsonObj, before, after *colReqs, start, end string) (int64, bool) {
	billed := colBilledDays(after)
	daily, isDict := ColGet(parsed, "daily_metrics").(pyx.JsonObj)
	if !isDict || len(daily) == 0 {
		for d := range colBilledDays(ColReqsOf(ColGet(parsed, "request_usage"))) {
			billed[d] = true
		}
		if len(billed) > 1 {
			return 0, false
		}
		if v := ColGet(parsed, "message_count"); store.ColTruthy(v) {
			return ColPyInt(v), true
		}
		return 0, true
	}
	var sum int64
	for _, kv := range colNetReplayedMessages(daily, before, after) {
		if !billed[kv.K] || kv.K < start || kv.K > end {
			continue
		}
		if row, ok := kv.V.(pyx.JsonObj); ok {
			if v := ColGet(row, "message_count"); store.ColTruthy(v) {
				sum += ColPyInt(v)
			}
		}
	}
	return sum, true
}

// Bounds of one hook pass of colStampUnsharedMessages.
const (
	colMsgStampRows   = 500
	colMsgStampClaims = 20000
	colMsgStampDone   = "messages_unshared_v1"
	colMsgStampCursor = "messages_unshared_cursor"
)

// colSharesNothing is upgrade_drain_control._shares_nothing(conn, owner): whether
// the claims prove the owner shares no request (no claim proves nothing), and
// the claims read.
func colSharesNothing(db *platform.SqlDB, owner int64) (bool, int, error) {
	rows, err := db.Query("SELECT EXISTS(SELECT 1 FROM usage_request_claims b WHERE b.request_hash=a.request_hash "+
		"AND b.owner_hash<>a.owner_hash) FROM usage_request_claims a WHERE a.owner_hash=?", owner)
	if err != nil {
		return false, 0, err
	}
	for i, r := range rows {
		if store.ColTruthy(r[0]) {
			return false, i + 1, nil
		}
	}
	return len(rows) > 0, len(rows), nil
}

// colStampUnsharedMessages is upgrade_drain_control.stamp_unshared_messages: it
// stamps rows counted before the replay rule whose claims prove they share no
// request with another session (such a count already follows the rule,
// transcript or not). Newest row first, resuming at a stored row id, and only
// rows past the frozen baseline: the current side never reads the others. A
// hook pass reads at most colMsgStampRows rows and colMsgStampClaims claims;
// a drain runs to the end. The once marker is set only when no row is left.
// Returns the number stamped; a database error stops it quietly.
func colStampUnsharedMessages(e *store.ColEnv, db *platform.SqlDB) int {
	total := 0
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS schema_migrations (name TEXT PRIMARY KEY)"); err != nil {
		return 0
	}
	if row, err := db.QueryRow("SELECT 1 FROM schema_migrations WHERE name=?", colMsgStampDone); err != nil || row != nil {
		return 0
	}
	if _, err := db.Exec(colBfMetaTable); err != nil {
		return 0
	}
	_, windowEnd, hasWindow := ColTailPretoolWindow(e)
	bounded := e.Drain == ""
	for {
		cursor := int64(1) << 62
		if row, err := db.QueryRow("SELECT value FROM token_optimizer_meta WHERE key=?", colMsgStampCursor); err != nil {
			return total
		} else if row != nil {
			if n, err := strconv.ParseInt(pyx.PtQStr(row[0]), 10, 64); err == nil {
				cursor = n
			}
		}
		rows, err := db.Query("SELECT rowid, jsonl_path, usage_parser_version, messages_version, "+
			"COALESCE(last_activity_day, date) FROM session_log WHERE rowid < ? ORDER BY rowid DESC LIMIT ?",
			cursor, colMsgStampRows)
		if err != nil {
			return total
		}
		var ids [][]any
		claims, last, left := 0, int64(0), len(rows) == colMsgStampRows
		for _, r := range rows {
			if claims >= colMsgStampClaims {
				left = true
				break
			}
			last = ColPyInt(r[0])
			path, isStr := r[1].(string)
			parser, parsed := platform.SqlColInt(r[2])
			stamped, _ := platform.SqlColInt(r[3])
			day := pyx.PtQStr(r[4])
			if !isStr || path == "" || !parsed || parser < colUsageParserVersion || stamped >= colMessagesVersion ||
				(hasWindow && r[4] != nil && day != "" && pyx.RuneHead(day, 10) <= windowEnd) {
				continue
			}
			proven, read, err := colSharesNothing(db, ColStableHash63(colUsageOwnerID(path)))
			if err != nil {
				return total
			}
			claims += read
			if proven {
				ids = append(ids, []any{int64(colMessagesVersion), last})
			}
		}
		if len(ids) > 0 {
			if _, ok, err := colSW(db, "UPDATE session_log SET messages_version = ? WHERE rowid = ?", nil, ids); err != nil || !ok {
				return total
			}
		}
		if left {
			if _, err := db.Exec("INSERT OR REPLACE INTO token_optimizer_meta (key, value) VALUES (?, ?)",
				colMsgStampCursor, strconv.FormatInt(last, 10)); err != nil {
				return total
			}
		} else {
			if _, err := db.Exec("INSERT OR IGNORE INTO schema_migrations (name) VALUES (?)", colMsgStampDone); err != nil {
				return total
			}
			if _, err := db.Exec("DELETE FROM token_optimizer_meta WHERE key=?", colMsgStampCursor); err != nil {
				return total
			}
		}
		if db.Commit() != nil {
			return total
		}
		total += len(ids)
		if bounded || !left {
			return total
		}
	}
}
