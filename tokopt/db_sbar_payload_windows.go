//go:build windows

package main

// db_sbar_payload_windows.go: the `status-bar` subcommand (unit "statusbar-compute"):
// one JSON object for the desktop status band, and the detached `--sync` refresh child.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/dashboard._status_bar_cli                      runStatusBar
//	_measure/dashboard.status_bar_payload                   dbSbarPayload
//	_measure/dashboard._status_bar_transcript_state         dbSbarTranscriptState
//	_measure/dashboard._status_bar_compactions              dbSbarCompactions
//	_measure/dashboard._status_bar_quality_cache_dirs /
//	  _status_bar_freshest                                  dbSbarQualityDirs / dbSbarFreshest
//	_measure/dashboard._status_bar_checkpoint_epoch /
//	  _status_bar_cached_checkpoint_epoch                   dbSbarCheckpointEpoch
//	_measure/dashboard._status_bar_earlier_checkpoint       dbSbarEarlierCheckpoint
//	_measure/dashboard._status_bar_prompt_cache             dbSbarPromptCache
//	_measure/dashboard._status_bar_start_refresh            dbSbarStartRefresh
//	_measure/quality_archive._session_id_prefix_matches     dbSbarPrefixMatches
//	_measure/status_bar_refresh.sync / failed_payload       dbSbarSync / dbSbarFailedPayload
//	measure.STATUS_BAR_HELP                                 dbSbarHelp
//
// The cache files, the lock and for_session are db_statusbar.go; the savings object is
// db_sbar_savings_windows.go. Contract decision 3: the refresh child is this binary
// (`tokopt status-bar --session <sid> --sync --release-lock`).
//
// Python's `except Exception` blocks are dbSbarTry: a dbSbarRaise is an exception this
// port reproduces; ptQFail is one it does not (exit 75: the caller runs measure.py).

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	dbSbarCacheMaxAge   = 60.0
	dbSbarTokenEnv      = "TO_STATUS_BAR_LOCK_TOKEN"
	dbSbarChildBudget   = 90 * time.Second
	dbSbarTailChunk     = 1 << 20
	dbSbarTailMax       = 16 << 20
	dbSbarSidecarMaxAge = 600.0
	dbSbarCompactMark   = "compact_boundary"
)

// dbSbarHelp is measure.STATUS_BAR_HELP.
const dbSbarHelp = `measure.py status-bar --session <id> --json [--transcript PATH]

One JSON read for the desktop status band. Always exits 0 with a JSON object;
a missing or busy trends.db, or a missing transcript, gives nulls, not errors.

Fields:
  schema                 1
  session_id             the sanitized session id
  savings                null, or the object below
    unit                 "tokens": the band shows tokens saved
    session_tokens       this session's realized (metered) tokens saved
    session_usd          the same in USD
    daily                30 entries, oldest first, one per LOCAL day ending
                         today: {"date": "YYYY-MM-DD", "tokens": int, "usd": float};
                         zeros on days with no savings (metered only)
    total_30d_usd        exactly _get_merged_savings(days=30)["total_cost_usd"],
                         the realized metered figure (rolling 30 x 24 h)
    total_30d_tokens     the dashboard's Tokens Saved headline for the same
                         window: measured + estimated (_dashboard_saved_tokens);
                         0 when nothing was measured, as the dashboard hides it
    total_30d_measured_tokens  _get_merged_savings(days=30)["total_tokens"], the floor
    computed_at          epoch seconds the savings were computed
    The session figure and the daily entries are savings_events + realized
    compression_events rows, netted by the same helpers as the headline
    (model-mix reprice, estimated-tier relocations, tool_archive re-expand
    netting, v5 dedup). The 30-day headline also carries structural and
    estimated savings, which cannot be split by session or day, so the daily
    entries need not add up to it. The band shows total_30d_tokens.
  savings_state          "fresh" (cache <= 60 s old), "stale" (served from an
                         older cache while a refresh runs), "loading" (no cache
                         yet, refresh started), or "unavailable"
  savings_age_s          age of the served savings in seconds, or null
  savings_reason         one short reason when savings is null, else null
  refresh_started        true when this call started the one detached refresh
  last_request_epoch     epoch seconds of the last MAIN-thread assistant
                         request in the transcript (subagent rows ignored)
  cache_lifetime         "1h" | "5m" | null: the last measured cache-write
                         lifetime on the main thread (null = unmeasured).
                         Prefers the native prompt_cache object that
                         statusline.js bridges on Claude Code v2.1.251+; falls
                         back to transcript usage rows on older hosts
  cache_expires_at       epoch seconds the prompt cache expires, from the
                         bridged native prompt_cache object, else null
  cache_warm             native prompt_cache.warm when bridged, else null
  cache_source           "prompt_cache" | "transcript" | null: which source
                         cache_lifetime came from
  compactWindow          {"tokens": int|null, "source": str}: the resolver's
                         compact window for this session's model
                         (CLAUDE_CODE_AUTO_COMPACT_WINDOW > /autocompact
                         modelSettings > autoCompactWindow > model default).
                         null tokens = no override known, use what the host
                         reports
  last_checkpoint_epoch  this session's newest checkpoint (quality cache or
                         checkpoint file) across Token Optimizer's storage dirs
  compactions            compact_boundary rows in the transcript, or null
  earlier_checkpoint     {epoch, about} for the earlier session's checkpoint
                         flagged as resumable for this one at start, or null
  quality                this session's quality cache as the hooks wrote it:
                         the freshest quality-cache-<id>.json across the
                         storage dirs, else the one named after the transcript
                         when its transcript_hash names this transcript; null
                         when there is none

Options:
  --session ID     required: the Claude Code session id
  --json           accepted for convention; output is always JSON
  --transcript P   read this transcript instead of looking it up by id
  --sync           compute savings now and rewrite the cache (the refresh child)
  --no-savings     skip savings: no cache read, no background refresh; savings
                   stays null with savings_reason "savings not requested"
                   (the band's clock and quality refreshes)
`

// dbSbarNotRequested is savings_reason under --no-savings.
const dbSbarNotRequested = "savings not requested"

// ---- Python exceptions -----------------------------------------------------------------------

// dbSbarRaise is a Python exception on its way to one of status_bar_payload's
// `except Exception` blocks.
type dbSbarRaise struct{ what string }

// dbSbarTry runs fn; raised=true when a dbSbarRaise escaped it.
func dbSbarTry(fn func()) (raised bool) {
	_, raised = catchAs[dbSbarRaise](fn)
	return raised
}

// dbSbarInt is int(v): ok=false for TypeError/ValueError; OverflowError (never in an
// except tuple here) is raised.
func dbSbarInt(v any) (n int64, ok bool) {
	switch class := dkModTry(func() { n = dkModIntOf(v) }); class {
	case "":
		return n, true
	case "TypeError", "ValueError":
		return 0, false
	default:
		panic(dbSbarRaise{"int_" + class})
	}
}

// dbSbarAny is v as a JSON value: a nil dict is None.
func dbSbarAny(v jsonObj) any {
	if v == nil {
		return nil
	}
	return v
}

// ---- transcript state ------------------------------------------------------------------------

// dbSbarJSONLine is json.loads(raw) of one transcript line read as bytes; ok=false where
// Python's except (ValueError, UnicodeDecodeError) skips it.
func dbSbarJSONLine(raw []byte) (any, bool) {
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF || bytes.IndexByte(raw[:min(4, len(raw))], 0) >= 0 {
		ptQFail("db_sbar_json_bytes_encoding")
	}
	if !utf8.Valid(raw) {
		for i := 0; i+1 < len(raw); i++ {
			if raw[i] == 0xED && raw[i+1] >= 0xA0 && raw[i+1] <= 0xBF {
				ptQFail("db_sbar_json_surrogatepass")
			}
		}
		return nil, false // UnicodeDecodeError
	}
	v, err := jsonLoads(string(raw))
	if err == errPyJSONUnsure {
		ptQFail("db_sbar_json_unsure")
	}
	return v, err == nil
}

// dbSbarTranscriptState mirrors _status_bar_transcript_state(path): (last_request_epoch,
// cache_lifetime, model), each nil for None.
func dbSbarTranscriptState(c *dbCtx, path string) (any, any, any) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return nil, nil, nil // open() of a directory: PermissionError
	}
	var lastTS *float64
	lifetime, model := "", ""
	take := func(raw []byte) {
		raw = bytes.Trim(raw, " \t\n\r\x0b\x0c") // bytes.strip(): ASCII whitespace only
		if len(raw) == 0 || !bytes.Contains(raw, []byte(`"assistant"`)) {
			return
		}
		v, ok := dbSbarJSONLine(raw)
		rec, isD := v.(jsonObj)
		if !ok || !isD || !dkModStrIs(ptQGet(rec, "type", nil), "assistant") {
			return
		}
		if ptQGet(rec, "isSidechain", nil) == true || ptQTruthy(ptQGet(rec, "agentId", nil)) {
			return
		}
		msg, isD := ptQGet(rec, "message", nil).(jsonObj)
		if !isD || dkModStrIs(ptQGet(msg, "model", nil), "<synthetic>") {
			return
		}
		if model == "" {
			if m, isS := ptQGet(msg, "model", nil).(string); isS && m != "" {
				model = m
			}
		}
		u, isD := ptQGet(msg, "usage", nil).(jsonObj)
		if !isD || len(u) == 0 {
			return
		}
		if lastTS == nil {
			lastTS = keepwarmEpoch(c.Env, ptQGet(rec, "timestamp", nil))
		}
		if lifetime == "" {
			var kind string
			switch class := dkModTry(func() { kind = dkModTTL(u) }); class {
			case "":
			case "TypeError", "ValueError", "OverflowError":
				kind = "unknown" // one malformed row; the older rows still count
			default:
				panic(dbSbarRaise{"transcript_" + class})
			}
			if kind != "unknown" {
				lifetime = kind
			}
		}
	}
	result := func() (any, any, any) {
		var a, b, m any
		if lastTS != nil {
			a = *lastTS
		}
		if lifetime != "" {
			b = lifetime
		}
		if model != "" {
			m = model
		}
		return a, b, m
	}
	pos, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, nil, nil
	}
	var carry []byte
	scanned := int64(0)
	for pos > 0 && scanned < dbSbarTailMax {
		step := min(int64(dbSbarTailChunk), pos)
		pos -= step
		buf := make([]byte, step)
		if _, err := f.ReadAt(buf, pos); err != nil {
			return nil, nil, nil
		}
		buf = append(buf, carry...)
		scanned += step
		parts := bytes.Split(buf, []byte("\n"))
		carry = parts[0]
		for i := len(parts) - 1; i >= 1; i-- {
			take(parts[i])
			if lastTS != nil && lifetime != "" && model != "" {
				return result()
			}
		}
	}
	if pos == 0 && len(carry) > 0 {
		take(carry)
	}
	return result()
}

// ---- compactions -----------------------------------------------------------------------------

// dbSbarCompactMemo reads the resume point of the compactions memo: (start, count).
func dbSbarCompactMemo(memo, path string, size int64) (int64, int64) {
	v, ok := dbSBLoad(memo)
	if !ok {
		return 0, 0 // OSError / ValueError
	}
	m, isObj := v.(jsonObj)
	if !isObj {
		panic(dbSbarRaise{"compactions_memo_not_a_dict"}) // m.get: AttributeError escapes
	}
	if p, isStr := ptQGet(m, "path", nil).(string); !isStr || p != path {
		return 0, 0
	}
	n, ok := dbSbarInt(ptQGet(m, "size", int64(-1)))
	if !ok || n < 0 || n > size {
		return 0, 0
	}
	sv, _ := jsonObjGet(m, "size")
	start, ok1 := dbSbarInt(sv)
	cv, has := jsonObjGet(m, "count")
	if !has {
		return 0, 0 // KeyError
	}
	count, ok2 := dbSbarInt(cv)
	if !ok1 || !ok2 {
		return 0, 0
	}
	return start, count
}

// dbSbarCompactRow is 1 when a line holding the mark parses to a system compact_boundary row.
func dbSbarCompactRow(line []byte) int64 {
	v, ok := dbSbarJSONLine(line)
	row, isD := v.(jsonObj)
	if ok && isD && dkModStrIs(ptQGet(row, "type", nil), "system") && dkModStrIs(ptQGet(row, "subtype", nil), "compact_boundary") {
		return 1
	}
	return 0
}

// dbSbarCompactions mirrors _status_bar_compactions(path, session_id): compact_boundary rows
// in the transcript (nil for None), resumed from the memo beside the status cache.
func dbSbarCompactions(c *dbCtx, path, sid string) any {
	memo := ""
	if sid != "" {
		memo = filepath.Join(dbSBDir(c), "compactions-"+dbSBKey(ptSanitizeSessionID(sid))+".json")
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	size := st.Size()
	var start, count int64
	if memo != "" {
		start, count = dbSbarCompactMemo(memo, path, size)
	}
	if st.IsDir() {
		return nil // open() of a directory: PermissionError
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	end := start
	if start > 0 {
		// Resume only on a line boundary; anything else recounts from the top.
		b := make([]byte, 1)
		n, err := f.ReadAt(b, start-1)
		if err != nil && err != io.EOF {
			return nil
		}
		if n != 1 || b[0] != '\n' {
			start, count, end = 0, 0, 0
		}
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil
	}
	rd := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := rd.ReadBytes('\n')
		if err == io.EOF {
			break // a row still being written: the next call reads it whole
		}
		if err != nil {
			return nil
		}
		end += int64(len(line))
		if bytes.Contains(line, []byte(dbSbarCompactMark)) {
			count += dbSbarCompactRow(line)
		}
	}
	if memo != "" {
		// Never written backwards: a slower reader that ended earlier leaves a newer memo alone.
		newer := false
		if v, ok := dbSBLoad(memo); ok {
			cur, isObj := v.(jsonObj)
			if !isObj {
				panic(dbSbarRaise{"compactions_memo_not_a_dict"})
			}
			if p, isStr := ptQGet(cur, "path", nil).(string); isStr && p == path {
				n, ok := dbSbarInt(ptQGet(cur, "size", int64(-1)))
				newer = ok && n > end
			}
		}
		if !newer && os.MkdirAll(filepath.Dir(memo), 0o777) == nil {
			data := jsonDumps(jsonObj{{"path", path}, {"size", end}, {"count", count}}, true, false)
			_ = writeStringAtomic(memo, data, 0o666)
		}
	}
	return count
}

// ---- Token Optimizer's storage dirs ----------------------------------------------------------

// dbSbarQualityDirs mirrors _status_bar_quality_cache_dirs().
func dbSbarQualityDirs(c *dbCtx) []string {
	dirs := []string{c.Env.cacheDir, ssStructNtJoin(c.RuntimeDir, "token-optimizer")}
	if pd := stripSpace(c.Getenv("CLAUDE_PLUGIN_DATA")); pd != "" {
		dirs = append(dirs, ssStructNtJoin(ssStructPathlib(pd), "token-optimizer"))
	}
	data := ssStructNtJoin(c.RuntimeDir, "plugins", "data")
	entries, _ := os.ReadDir(data) // the entries listed before an error still count
	for _, e := range entries {
		if strings.Contains(e.Name(), "token-optimizer") {
			dirs = append(dirs, ssStructNtJoin(data, e.Name(), "token-optimizer"))
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// dbSbarFreshest mirrors _status_bar_freshest(name): "" is None.
func dbSbarFreshest(c *dbCtx, name string) string {
	best, bestMT := "", -1.0
	for _, d := range dbSbarQualityDirs(c) {
		f := ssStructNtJoin(d, name)
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		if mt := float64(st.ModTime().UnixNano()) / 1e9; mt > bestMT {
			best, bestMT = f, mt
		}
	}
	return best
}

// dbSbarCheckpointEpoch mirrors _status_bar_checkpoint_epoch(session_id).
func dbSbarCheckpointEpoch(c *dbCtx, sid string) any {
	var newest *int64
	pre := strings.ToLower(sid + "-")
	for _, d := range dbSbarQualityDirs(c) {
		dir := ssStructNtJoin(d, "checkpoints")
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := strings.ToLower(e.Name())
			if len(n) < len(pre)+3 || !strings.HasPrefix(n, pre) || !strings.HasSuffix(n, ".md") {
				continue
			}
			st, err := os.Stat(filepath.Join(dir, e.Name()))
			if err != nil {
				break // OSError: the next dir
			}
			if mt := st.ModTime().Unix(); newest == nil || mt > *newest {
				newest = &mt
			}
		}
	}
	cached := dbSbarCachedCheckpointEpoch(c, sid)
	switch {
	case cached == nil && newest == nil:
		return nil
	case cached == nil:
		return *newest
	case newest == nil:
		return cached
	}
	if pyLT(dbNum(cached), pyI(*newest)) {
		return *newest
	}
	return cached
}

// dbSbarCachedCheckpointEpoch mirrors _status_bar_cached_checkpoint_epoch(session_id).
func dbSbarCachedCheckpointEpoch(c *dbCtx, sid string) any {
	best := dbSbarFreshest(c, "quality-cache-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	cache, isObj := v.(jsonObj)
	if !ok || !isObj {
		return nil
	}
	val := ptQGet(cache, "last_checkpoint_epoch", nil)
	switch val.(type) {
	case int64, float64, json.Number:
	default:
		return nil
	}
	saved, isStr := ptQGet(cache, "last_checkpoint_path", nil).(string)
	if !isStr || saved == "" || !isFileFollow(saved) {
		return nil
	}
	return val
}

// dbSbarQualityStemRe is the transcript file name a quality cache may be named after.
var dbSbarQualityStemRe = lazyRe(`^[A-Za-z0-9_-]{6,128}$`)

// dbSbarQuality is the session's quality cache, the one lookup the desktop band
// uses (statusline.js keeps its own copy: a status line cannot wait on a
// process). The freshest quality-cache-<sid>.json across the storage dirs wins;
// when no dir has one, the cache named after the transcript counts, but only
// when its transcript_hash names this very transcript: two projects can hold
// transcripts of one name (#377). nil when there is none or it is not an object.
func dbSbarQuality(c *dbCtx, sid, transcript string) any {
	load := func(p string) jsonObj {
		v, ok := dbSBLoad(p)
		if o, isObj := v.(jsonObj); ok && isObj {
			return o
		}
		return nil
	}
	if best := dbSbarFreshest(c, "quality-cache-"+sid+".json"); best != "" {
		if o := load(best); o != nil {
			return o
		}
		return nil
	}
	stem := transcript
	if i := strings.LastIndexAny(stem, `\/`); i >= 0 {
		stem = stem[i+1:]
	}
	stem = strings.TrimSuffix(stem, ".jsonl")
	if stem == sid || !dbSbarQualityStemRe().MatchString(stem) {
		return nil
	}
	best := dbSbarFreshest(c, "quality-cache-"+stem+".json")
	if best == "" {
		return nil
	}
	o := load(best)
	if h, isStr := ptQGet(o, "transcript_hash", nil).(string); o == nil || !isStr || h != ptQTranscriptHash(transcript) {
		return nil
	}
	return o
}

// dbSbarSuffix is PurePath.suffix of a final component.
func dbSbarSuffix(name string) string {
	if i := strings.LastIndexByte(name, '.'); 0 < i && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// dbSbarEarlierCheckpoint mirrors _status_bar_earlier_checkpoint(session_id).
func dbSbarEarlierCheckpoint(c *dbCtx, sid string) any {
	best := dbSbarFreshest(c, "resumable-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	flag, isObj := v.(jsonObj)
	if !ok || !isObj || ptQGet(flag, "relevant", nil) != true {
		return nil
	}
	text := ""
	if raw := ptQGet(flag, "checkpoint", nil); ptQTruthy(raw) {
		text = ptQPyStr(raw)
	}
	cp := ssStructPathlib(text)
	homes := map[string]bool{}
	for _, d := range dbSbarQualityDirs(c) {
		homes[resolveLoose(ssStructNtJoin(d, "checkpoints"))] = true
	}
	name := ssStructBasename(cp)
	if dbSbarSuffix(name) != ".md" || !homes[ssStructDirname(resolveLoose(cp))] {
		return nil
	}
	st, err := os.Stat(cp)
	if err != nil {
		return nil
	}
	epoch := st.ModTime().Unix()
	if name == "" || strings.HasPrefix(name, sid) {
		return nil
	}
	var about any
	if s := ssDescriptor(c.Env, cp); s != "" {
		about = s
	}
	return jsonObj{{"epoch", epoch}, {"about", about}}
}

// dbSbarPromptCache mirrors _status_bar_prompt_cache(session_id): nil is None.
func dbSbarPromptCache(c *dbCtx, sid string) jsonObj {
	best := dbSbarFreshest(c, "prompt-cache-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	data, isObj := v.(jsonObj)
	if !ok || !isObj {
		return nil
	}
	ts, st := pyFloatAny(ptQGet(data, "timestamp", int64(0)))
	if st != pyFloatOK || dbEpoch(c.Now())-ts/1000 > dbSbarSidecarMaxAge {
		return nil
	}
	var ttl, expires, warm any
	if s, isStr := ptQGet(data, "ttl", nil).(string); isStr && (s == "5m" || s == "1h") {
		ttl = s
	}
	if e := ptQGet(data, "expires_at", nil); e != nil {
		if n, ok := dbSbarInt(e); ok {
			expires = n
		}
	}
	if b, isBool := ptQGet(data, "warm", nil).(bool); isBool {
		warm = b
	}
	return jsonObj{{"ttl", ttl}, {"expires_at", expires}, {"warm", warm}}
}

// ---- session lookup --------------------------------------------------------------------------

// dbSbarPrefix is re.sub(r"[^a-zA-Z0-9_-]", "", session_id).
func dbSbarPrefix(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '_' || ch == '-' {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// dbSbarFindTranscript is _find_session_jsonl_by_id(sid) for a sanitized id ("" = None).
func dbSbarFindTranscript(c *dbCtx, sid string) string {
	best := ""
	mcTranscripts(c.Env, func(dir string) {
		if p := filepath.Join(dir, sid+".jsonl"); best == "" && ptQExists(p) {
			best = p
		}
	})
	return best
}

// dbSbarPrefixMatches mirrors _session_id_prefix_matches(prefix).
func dbSbarPrefixMatches(c *dbCtx, prefix string) []string {
	base := filepath.Join(c.Env.claudeDir, "projects")
	if st, err := os.Stat(base); err != nil || !st.IsDir() {
		return nil
	}
	dirs, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	low := strings.ToLower(prefix)
	var out []string
	for _, d := range dirs {
		dir := filepath.Join(base, d.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() {
			continue
		}
		entries, _ := os.ReadDir(dir) // glob() skips what it cannot list
		for _, e := range entries {
			n := strings.ToLower(e.Name())
			if len(n) < len(low)+6 || !strings.HasPrefix(n, low) || !strings.HasSuffix(n, ".jsonl") {
				continue
			}
			if p := filepath.Join(dir, e.Name()); isFileFollow(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// ---- status_bar_payload ----------------------------------------------------------------------

// dbSbarPayload mirrors status_bar_payload(session_id, transcript, sync). transcript nil
// is None. noSavings (--no-savings) leaves out the savings block: nothing reads the
// savings cache or starts the detached refresh.
func dbSbarPayload(c *dbCtx, session string, transcript *string, sync, noSavings bool) jsonObj {
	sid := ptSanitizeSessionID(session)
	note := ""
	prefix := dbSbarPrefix(session)
	path, hasPath := "", false
	if transcript != nil && *transcript != "" {
		path, hasPath = ssStructPathlib(*transcript), true
	} else if sid != "unknown" {
		if p := dbSbarFindTranscript(c, sid); p != "" {
			path, hasPath = p, true
		}
	}
	if !hasPath && prefix != "" {
		matches := dbSbarPrefixMatches(c, prefix)
		switch {
		case len(matches) == 1:
			path, hasPath = matches[0], true
			name := filepath.Base(matches[0])
			sid = name[:len(name)-len(".jsonl")]
		case len(matches) > 1:
			note = fmt.Sprintf("session id prefix '%s' is ambiguous (%d sessions match)", prefix, len(matches))
		case sid == "unknown":
			note = fmt.Sprintf("no session id matches '%s'", prefix)
		}
	}
	out := jsonObj{
		{"schema", int64(dbSBSchema)},
		{"session_id", sid},
		{"savings", nil},
		{"savings_state", "unavailable"},
		{"savings_age_s", nil},
		{"savings_refresh_failed", false},
		{"savings_reason", nil},
		{"refresh_started", false},
		{"last_request_epoch", nil},
		{"cache_lifetime", nil},
		{"cache_expires_at", nil},
		{"cache_warm", nil},
		{"cache_source", nil},
		{"compactWindow", jsonObj{{"tokens", nil}, {"source", "unresolved"}}},
		{"last_checkpoint_epoch", nil},
		{"earlier_checkpoint", nil},
		{"compactions", nil},
		{"quality", nil},
	}
	if sid == "unknown" || note != "" {
		if note == "" {
			note = "no session id"
		}
		return jsonObjSet(out, "savings_reason", note)
	}

	dbSbarTry(func() {
		model := ""
		if hasPath {
			last, lifetime, m := dbSbarTranscriptState(c, path)
			out = jsonObjSet(out, "last_request_epoch", last)
			out = jsonObjSet(out, "cache_lifetime", lifetime)
			if s, isStr := m.(string); isStr {
				model = s
			}
			out = jsonObjSet(out, "cache_model", m)
			out = jsonObjSet(out, "compactions", dbSbarCompactions(c, path, sid))
		}
		// The native prompt_cache object is authoritative when statusline.js bridged it
		// recently; the transcript-derived lifetime stays as the fallback.
		if pc := dbSbarPromptCache(c, sid); pc != nil {
			if ttl := ptQGet(pc, "ttl", nil); ptQTruthy(ttl) {
				out = jsonObjSet(out, "cache_lifetime", ttl)
			}
			out = jsonObjSet(out, "cache_expires_at", ptQGet(pc, "expires_at", nil))
			out = jsonObjSet(out, "cache_warm", ptQGet(pc, "warm", nil))
			out = jsonObjSet(out, "cache_source", "prompt_cache")
		} else if ptQGet(out, "cache_lifetime", nil) != nil {
			out = jsonObjSet(out, "cache_source", "transcript")
		}
		if model == "" {
			model = c.Getenv("CLAUDE_MODEL")
		}
		if model == "" {
			model = c.Getenv("ANTHROPIC_MODEL")
		}
		var mp *string
		if model != "" {
			mp = &model
		}
		w := resolveCompactWindow(c.Env, mp)
		var tokens any
		if w.userOverride {
			tokens = w.tokens
		}
		out = jsonObjSet(out, "compactWindow", jsonObj{{"tokens", tokens}, {"source", w.source}})
	})
	dbSbarTry(func() { out = jsonObjSet(out, "last_checkpoint_epoch", dbSbarCheckpointEpoch(c, sid)) })
	dbSbarTry(func() { out = jsonObjSet(out, "earlier_checkpoint", dbSbarEarlierCheckpoint(c, sid)) })
	raw := path
	if transcript != nil && *transcript != "" {
		raw = *transcript // hashed as the host spelled it, as the hooks stored it
	}
	dbSbarTry(func() { out = jsonObjSet(out, "quality", dbSbarQuality(c, sid, raw)) })

	if noSavings {
		return jsonObjSet(out, "savings_reason", dbSbarNotRequested)
	}
	// Every key below exists already, so a raise half-way leaves the updates made so far
	// in out, as in Python.
	if dbSbarTry(func() { out = dbSbarSavingsBlock(c, sid, out, sync) }) {
		out = dbSbarFailedPayload(c, sid, out)
	}
	return out
}

// dbSbarSavingsBlock is the last try block of status_bar_payload.
func dbSbarSavingsBlock(c *dbCtx, sid string, out jsonObj, sync bool) jsonObj {
	if sync {
		return dbSbarSync(c, sid, out)
	}
	cached, have := dbStatusBarReadCache(c)
	if !have && !ptQExists(c.TrendsDB) {
		return jsonObjSet(out, "savings_reason", dbSbarNoSavings)
	}
	if !have {
		out = jsonObjSet(out, "savings_state", "loading")
		out = jsonObjSet(out, "savings_reason", "computing savings")
		return jsonObjSet(out, "refresh_started", dbSbarStartRefresh(c, sid))
	}
	stamp, _ := dbSBStamp(cached)
	age := max(0.0, float64(dbEpoch(c.Now())-stamp))
	savings := dbSbarForSession(c, sid, ptQGet(cached, "savings", nil))
	out = jsonObjSet(out, "savings", savings)
	var reason any
	if savings == nil {
		reason = ptQGet(cached, "reason", nil)
	}
	out = jsonObjSet(out, "savings_reason", reason)
	out = jsonObjSet(out, "savings_age_s", pyRoundN(pyFl(age), 1).f)
	out = jsonObjSet(out, "savings_refresh_failed", ptQTruthy(ptQGet(cached, "refresh_failed", ptQGet(cached, "stale", nil))))
	dbExists := ptQExists(c.TrendsDB)
	// The cached "no savings" reason only means the database was missing at that refresh;
	// decide on the database as it is now, or it sticks forever.
	noDB := dkModStrIs(ptQGet(cached, "reason", nil), dbSbarNoSavings)
	stale := ptQTruthy(ptQGet(cached, "stale", nil)) || age > dbSbarCacheMaxAge || !dbExists
	if savings == nil {
		state := "loading"
		if noDB && !dbExists {
			state = "unavailable"
		}
		out = jsonObjSet(out, "savings_state", state)
		if noDB && dbExists {
			out = jsonObjSet(out, "savings_reason", "computing savings")
		}
	} else {
		state := "fresh"
		if stale {
			state = "stale"
		}
		out = jsonObjSet(out, "savings_state", state)
	}
	start := dbExists
	if !noDB {
		start = false
		if stale {
			last, st := pyFloatAny(ptQGet(cached, "last_attempt", int64(0)))
			if st != pyFloatOK {
				panic(dbSbarRaise{"last_attempt"})
			}
			failures, ok := dbSbarInt(ptQGet(cached, "failures", int64(0)))
			if !ok {
				panic(dbSbarRaise{"failures"})
			}
			failures = min(max(failures, -100), 100) // retry_delay clamps the exponent to [0, 6]
			start = float64(dbEpoch(c.Now())-last) >= float64(dbSBRetryDelay(int(failures)))
		}
	}
	if start {
		out = jsonObjSet(out, "refresh_started", dbSbarStartRefresh(c, sid))
	}
	return out
}

// dbSbarForSession is status_bar_refresh.for_session(session_id, savings): nil is None.
func dbSbarForSession(c *dbCtx, sid string, savings any) any {
	if savings == nil {
		return nil
	}
	s, isObj := savings.(jsonObj)
	if !isObj {
		ptQFail("db_sbar_cached_savings_not_a_dict") // {**savings}: TypeError after the session write
	}
	if s == nil {
		s = jsonObj{}
	}
	return dbSbarAny(dbStatusBarForSession(c, sid, s, dbSbarSessionBucket(c, sid)))
}

// dbSbarSync mirrors status_bar_refresh.sync(facade, session_id, out).
func dbSbarSync(c *dbCtx, sid string, out jsonObj) jsonObj {
	savings, reason := dbSbarSavingsOrReason(c, sid)
	if savings == nil {
		colBfLogSpawnFailure(c.SnapshotDir, "status-bar savings refresh failed: "+reason)
	}
	_ = dbStatusBarWriteCache(c, dbSbarAny(savings), reason, dbSbarStatusExtras(c))
	var cached jsonObj
	have := false
	if savings == nil {
		cached, have = dbStatusBarReadCache(c)
		if cs := ptQGet(cached, "savings", nil); have && cs != nil {
			stamp, _ := dbSBStamp(cached)
			out = jsonObjSet(out, "savings", dbSbarForSession(c, sid, cs))
			out = jsonObjSet(out, "savings_state", "stale")
			out = jsonObjSet(out, "savings_reason", nil)
			out = jsonObjSet(out, "savings_age_s", pyRoundN(pyFl(max(0.0, float64(dbEpoch(c.Now())-stamp))), 1).f)
			return jsonObjSet(out, "savings_refresh_failed", ptQTruthy(ptQGet(cached, "refresh_failed", nil)))
		}
	}
	if savings != nil {
		dbSBSaveSession(dbSBSessionPath(c, sid), jsonObj{
			{"session_tokens", ptQGet(savings, "session_tokens", nil)},
			{"session_usd", ptQGet(savings, "session_usd", nil)},
		})
	}
	state, why := "fresh", any(nil)
	if savings == nil {
		state, why = "loading", "still counting savings"
		if reason == dbSbarNoSavings {
			state, why = "unavailable", dbSbarNoSavings
		}
	}
	out = jsonObjSet(out, "savings", dbSbarAny(savings))
	out = jsonObjSet(out, "savings_state", state)
	out = jsonObjSet(out, "savings_reason", why)
	out = jsonObjSet(out, "savings_age_s", 0.0)
	return jsonObjSet(out, "savings_refresh_failed", savings == nil && have && ptQTruthy(ptQGet(cached, "refresh_failed", nil)))
}

// dbSbarFailedPayload mirrors status_bar_refresh.failed_payload(facade, session_id, out).
func dbSbarFailedPayload(c *dbCtx, sid string, out jsonObj) jsonObj {
	savings := ptQGet(out, "savings", nil)
	if savings == nil {
		dbSbarTry(func() {
			if cached, ok := dbStatusBarReadCache(c); ok {
				savings = dbSbarForSession(c, sid, ptQGet(cached, "savings", nil))
			}
		})
	}
	state, reason := "loading", any("still counting savings")
	if savings != nil {
		state, reason = "stale", nil
	}
	out = jsonObjSet(out, "savings", savings)
	out = jsonObjSet(out, "savings_state", state)
	out = jsonObjSet(out, "savings_reason", reason)
	return jsonObjSet(out, "savings_refresh_failed", true)
}

// dbSbarStartRefresh mirrors _status_bar_start_refresh(session_id): ONE detached
// `status-bar --sync` child of this binary, holding the refresh lock's token.
func dbSbarStartRefresh(c *dbCtx, sid string) bool {
	token := dbStatusBarAcquire(c)
	if token == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil || !stSpawnDetached([]string{exe, "status-bar", "--session", sid, "--sync", "--release-lock"},
		dbSbarChildEnv(token), "") {
		colBfLogSpawnFailure(c.SnapshotDir, "status-bar refresh spawn failed")
		dbStatusBarRelease(c, token)
		return false
	}
	return true
}

// dbSbarChildEnv is {**os.environ, TO_STATUS_BAR_LOCK_TOKEN: token}.
func dbSbarChildEnv(token string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); k != "" && strings.EqualFold(k, dbSbarTokenEnv) {
			continue
		}
		env = append(env, kv)
	}
	return append(env, dbSbarTokenEnv+"="+token)
}

// ---- the subcommand --------------------------------------------------------------------------

// runStatusBar is `tokopt status-bar --session <id> [--json] [--transcript P] [--sync
// [--release-lock]] [--no-savings]`: one JSON object, exit 0 (2 on bad usage). Exit 75 (dbExitFallback)
// when this binary cannot handle the call.
func runStatusBar(args []string) int {
	stdout, stderr := ptTextStdout(os.Stdout), ptTextStdout(os.Stderr)
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		_, _ = io.WriteString(stdout, mcCmdText(exFindPluginRoot(), dbSbarHelp)+"\n")
		return 0
	}
	opt := func(name string) (string, bool) {
		// A following flag is not a value: `--session --json` has no session.
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") {
			return args[i+1], true
		}
		return "", false
	}
	session, _ := opt("--session")
	if session == "" {
		_, _ = io.WriteString(stderr, mcCmdText(exFindPluginRoot(), dbSbarHelp)+"\n")
		return 2
	}
	now, err := dbClock(os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "status-bar:", err)
		return 2
	}
	var c *dbCtx
	if err := dbRecover(func() (err error) {
		c, err = dbNewCtx(now)
		return err
	}); err != nil {
		fmt.Fprintln(stderr, "status-bar:", err)
		return dbExitFallback
	}
	defer c.close()
	ptPluginRoot = c.PluginRoot // the reused ports read it (prices.json)

	// --no-savings wins over --sync: a clock or quality read never computes savings.
	noSavings := slices.Contains(args, "--no-savings")
	sync := slices.Contains(args, "--sync") && !noSavings
	child := sync && slices.Contains(args, "--release-lock")
	sid := ptSanitizeSessionID(session)
	token := ""
	if child && !dbStatusBarAdopt(c, c.Getenv(dbSbarTokenEnv)) {
		sync = false
	} else if child {
		token = c.Getenv(dbSbarTokenEnv)
	}
	if sync && !child {
		// A direct --sync takes the same lock as the background refresh; when one is
		// already running, this answers from the cache instead of computing twice.
		if sid != "unknown" {
			token = dbStatusBarAcquire(c)
		}
		if token == "" {
			sync = false
		}
	}
	// The background child gets a hard wall-clock budget: a hung read never lingers.
	var budget *time.Timer
	if child {
		held := token
		budget = time.AfterFunc(dbSbarChildBudget, func() { dbSbarOutOfTime(now, sid, held, stderr) })
	}
	var payload jsonObj
	code := 0
	func() {
		defer func() {
			if r := recover(); r != nil {
				why := fmt.Sprint(r)
				if u, ok := r.(ptQUnsure); ok {
					why = u.why
				}
				fmt.Fprintln(stderr, "status-bar: native hand-off:", why)
				code = dbExitFallback
			}
		}()
		var transcript *string
		if t, ok := opt("--transcript"); ok {
			transcript = &t
		}
		payload = dbSbarPayload(c, session, transcript, sync, noSavings)
	}()
	if token != "" {
		dbStatusBarRelease(c, token)
	}
	if budget != nil {
		budget.Stop()
	}
	if code != 0 {
		return code
	}
	// Always one JSON object: JSON has no Infinity or NaN, so those read as null.
	_, _ = io.WriteString(stdout, jsonDumps(dbSBFinite(payload), true, false)+"\n")
	return 0
}

// dbSbarOutOfTime is the child's _out_of_time under _install_hook_budget: leave a reason for
// the band and free the lock (at most 1 s), then the deadline notice and os._exit(0).
func dbSbarOutOfTime(now func() time.Time, sid, token string, stderr io.Writer) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		c, err := dbNewCtx(now)
		if err != nil {
			return
		}
		defer c.close()
		_ = dbStatusBarWriteCache(c, nil, "still counting savings", dbSbarStatusExtras(c))
		dbStatusBarRelease(c, token)
		colBfLogSpawnFailure(c.SnapshotDir, "status-bar refresh child ran out of time")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	_, _ = io.WriteString(stderr, ptDeadlineNotice)
	os.Exit(0)
}
