package cmdmisc

// ex_search.go: quality_archive.expand_search and
// session_store.SessionStore.search_tool_outputs (FTS5, then LIKE).

import (
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	storepkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const exSearchLimit = 20

const exSearchFTS = `SELECT t.tool_use_id, t.tool_name, t.command_or_path,
       t.source_file_path, t.language, t.archived_from,
       t.output_hash, t.output_chars, t.timestamp, t.truncated,
       t.index_truncated,
       snippet(tool_outputs_fts, 6, '>>', '<<', '...', 16) AS snippet
FROM tool_outputs_fts f
JOIN tool_outputs t ON t.rowid = f.rowid
WHERE tool_outputs_fts MATCH ?
ORDER BY bm25(tool_outputs_fts)
LIMIT ?`

const exSearchLike = `SELECT tool_use_id, tool_name, command_or_path,
       source_file_path, language, archived_from,
       output_hash, output_chars, timestamp, truncated,
       index_truncated,
       substr(COALESCE(output_text, compressed_preview, ''), 1, 200) AS snippet
FROM tool_outputs
WHERE tool_name LIKE ? ESCAPE '\' OR command_or_path LIKE ? ESCAPE '\'
   OR source_file_path LIKE ? ESCAPE '\' OR language LIKE ? ESCAPE '\'
   OR archived_from LIKE ? ESCAPE '\' OR output_text LIKE ? ESCAPE '\'
   OR compressed_preview LIKE ? ESCAPE '\'
ORDER BY timestamp DESC
LIMIT ?`

// exCol is f"{value}" for a column value.
func exCol(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyx.FloatStr(x)
	}
	pyx.PtQFail("blob column")
	return ""
}

func exColTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case int64:
		return x != 0
	case float64:
		return x != 0
	}
	pyx.PtQFail("blob column")
	return false
}

// exColText is `value or ""` where Python then needs a str.
func exColText(v any) string {
	if !exColTruthy(v) {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		pyx.PtQFail("column that is not text")
	}
	return s
}

// exCaptured is datetime.fromtimestamp(float(ts), utc).strftime(...).
func exCaptured(v any) string {
	if !exColTruthy(v) {
		return ""
	}
	var f float64
	switch x := v.(type) {
	case int64:
		f = float64(x)
	case float64:
		f = x
	default:
		pyx.PtQFail("timestamp that is not a number")
	}
	if !(f >= 0 && f < 1<<35) {
		pyx.PtQFail("timestamp out of range")
	}
	sec, frac := math.Modf(f)
	us := math.RoundToEven(frac * 1e6)
	return time.Unix(int64(sec), int64(us)*1000).UTC().Format("2006-01-02 15:04") + " UTC"
}

// exRows is search_tool_outputs(query) on the session's store.
func exRows(query, sid string) [][]any {
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		pyx.PtQFail("snapshot dir does not resolve")
	}
	store := storepkg.NewPtStore(snap, sid)
	db, err := store.Connect()
	if err != nil {
		pyx.PtQFail("session store does not open") // Python prints "Search failed: ..."
	}
	defer store.Close()
	if storepkg.PtFTS5Available != nil && *storepkg.PtFTS5Available {
		rows, err := db.Query(exSearchFTS, query, exSearchLimit)
		if err == nil {
			return rows
		}
		if !platform.IsOperational(err) {
			pyx.PtQFail("search failed")
		}
	}
	pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(query) + "%"
	rows, err := db.Query(exSearchLike, pattern, pattern, pattern, pattern, pattern, pattern, pattern, exSearchLimit)
	if err != nil {
		if !platform.IsOperational(err) {
			pyx.PtQFail("search failed")
		}
		return nil
	}
	return rows
}

func exSearch(o *exOptions) *exResult {
	r := &exResult{}
	query := *o.searchQuery
	if pyx.StripSpace(query) == "" {
		return r.fail(true, "Usage: expand --search <query> [--session <session_id>]")
	}
	sid := ""
	if o.sid != nil {
		sid = *o.sid
	}
	if sid == "" {
		env, present := os.LookupEnv("CLAUDE_SESSION_ID")
		if !present {
			env = "unknown"
		}
		sid = env
	}
	if !storepkg.PtSessionIDOK(sid) {
		pyx.PtQFail("a random fallback store")
	}
	rows := exRows(query, sid)
	if len(rows) == 0 {
		r.print("[Search] No results found for: " + query)
		return r
	}
	r.print("[Search] " + strconv.Itoa(len(rows)) + " result(s) for: " + query + "\n")
	for _, row := range rows {
		// tool_use_id, tool_name, command_or_path, source_file_path, language,
		// archived_from, output_hash, output_chars, timestamp, truncated,
		// index_truncated, snippet
		cmd, src := exColText(row[2]), exColText(row[3])
		lang, origin := exColText(row[4]), exColText(row[5])
		snippet := pyx.RuneHead(strings.ReplaceAll(exColText(row[11]), "\n", " "), 120)
		captured := exCaptured(row[8])
		if captured == "" {
			captured = "?"
		}
		digest := "?"
		if exColTruthy(row[6]) {
			digest = pyx.RuneHead(exCol(row[6]), 16)
		}
		chars := "?"
		if row[7] != nil {
			chars = exCol(row[7])
		}
		truncated := "?"
		switch {
		case exColTruthy(row[9]):
			truncated = "yes"
		case row[9] == int64(0) || row[9] == float64(0):
			truncated = "no"
		}
		r.print("  " + exCol(row[0]))
		r.print("    tool: " + exCol(row[1]) + "  origin: " + origin + "  lang: " + lang)
		r.print("    captured: " + captured + "  hash: " + digest + "  chars: " + chars + "  stored_truncated: " + truncated)
		if cmd != "" {
			r.print("    cmd/path: " + pyx.RuneHead(cmd, 120))
		}
		if src != "" {
			r.print("    source: " + pyx.RuneHead(src, 120))
		}
		if snippet != "" {
			r.print("    snippet: " + snippet)
		}
		r.print("")
	}
	r.print("  Use 'expand <key>' for the full content, or a bounded window:")
	r.print("    expand <key> --lines A:B   expand <key> --start N --chars M   expand <key> --match TEXT [--context N]")
	return r
}
