//go:build windows

package analytics

// db_sbar_payload_windows.go: the `status-bar` subcommand (unit "statusbar-compute"):
// one JSON object for the desktop status band, and the detached `--sync` refresh child.
//
// Mirrors (skills/token-optimizer/scripts/):
//
//	_measure/dashboard._status_bar_cli                      RunStatusBar
//	_measure/dashboard.status_bar_payload                   DbSbarPayload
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
// port reproduces; pyx.Fail is one it does not (exit 75: the caller runs measure.py).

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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

// DbSbarNotRequested is savings_reason under --no-savings.
const DbSbarNotRequested = "savings not requested"

// ---- Python exceptions -----------------------------------------------------------------------

// dbSbarRaise is a Python exception on its way to one of status_bar_payload's
// `except Exception` blocks.
type dbSbarRaise struct{ what string }

// dbSbarTry runs fn; raised=true when a dbSbarRaise escaped it.
func dbSbarTry(fn func()) (raised bool) {
	_, raised = platform.CatchAs[dbSbarRaise](fn)
	return raised
}

// dbSbarInt is int(v): ok=false for TypeError/ValueError; OverflowError (never in an
// except tuple here) is raised.
func dbSbarInt(v any) (n int64, ok bool) {
	switch class := keepwarm.DkModTry(func() { n = keepwarm.DkModIntOf(v) }); class {
	case "":
		return n, true
	case "TypeError", "ValueError":
		return 0, false
	default:
		panic(dbSbarRaise{"int_" + class})
	}
}

// dbSbarAny is v as a JSON value: a nil dict is None.
func dbSbarAny(v pyx.Dict) any {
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
		pyx.Fail("db_sbar_json_bytes_encoding")
	}
	if !utf8.Valid(raw) {
		for i := 0; i+1 < len(raw); i++ {
			if raw[i] == 0xED && raw[i+1] >= 0xA0 && raw[i+1] <= 0xBF {
				pyx.Fail("db_sbar_json_surrogatepass")
			}
		}
		return nil, false // UnicodeDecodeError
	}
	v, err := pyx.Loads(string(raw))
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("db_sbar_json_unsure")
	}
	return v, err == nil
}

// dbSbarTranscriptState mirrors _status_bar_transcript_state(path): (last_request_epoch,
// cache_lifetime, model), each nil for None.
func dbSbarTranscriptState(c *dbcore.Ctx, path string) (any, any, any) {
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
		rec, isD := v.(pyx.Dict)
		if !ok || !isD || !keepwarm.DkModStrIs(pyx.DictGetOr(rec, "type", nil), "assistant") {
			return
		}
		if pyx.DictGetOr(rec, "isSidechain", nil) == true || pyx.PtQTruthy(pyx.DictGetOr(rec, "agentId", nil)) {
			return
		}
		msg, isD := pyx.DictGetOr(rec, "message", nil).(pyx.Dict)
		if !isD || keepwarm.DkModStrIs(pyx.DictGetOr(msg, "model", nil), "<synthetic>") {
			return
		}
		if model == "" {
			if m, isS := pyx.DictGetOr(msg, "model", nil).(string); isS && m != "" {
				model = m
			}
		}
		u, isD := pyx.DictGetOr(msg, "usage", nil).(pyx.Dict)
		if !isD || len(u) == 0 {
			return
		}
		if lastTS == nil {
			lastTS = quality.KeepwarmEpoch(c.Env, pyx.DictGetOr(rec, "timestamp", nil))
		}
		if lifetime == "" {
			var kind string
			switch class := keepwarm.DkModTry(func() { kind = keepwarm.DkModTTL(u) }); class {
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
	m, isObj := v.(pyx.Dict)
	if !isObj {
		panic(dbSbarRaise{"compactions_memo_not_a_dict"}) // m.get: AttributeError escapes
	}
	if p, isStr := pyx.DictGetOr(m, "path", nil).(string); !isStr || p != path {
		return 0, 0
	}
	n, ok := dbSbarInt(pyx.DictGetOr(m, "size", int64(-1)))
	if !ok || n < 0 || n > size {
		return 0, 0
	}
	sv, _ := pyx.DictGet(m, "size")
	start, ok1 := dbSbarInt(sv)
	cv, has := pyx.DictGet(m, "count")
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
	row, isD := v.(pyx.Dict)
	if ok && isD && keepwarm.DkModStrIs(pyx.DictGetOr(row, "type", nil), "system") && keepwarm.DkModStrIs(pyx.DictGetOr(row, "subtype", nil), "compact_boundary") {
		return 1
	}
	return 0
}

// dbSbarCompactions mirrors _status_bar_compactions(path, session_id): compact_boundary rows
// in the transcript (nil for None), resumed from the memo beside the status cache.
func dbSbarCompactions(c *dbcore.Ctx, path, sid string) any {
	memo := ""
	if sid != "" {
		memo = filepath.Join(dbSBDir(c), "compactions-"+dbSBKey(pyx.SanitizeSessionID(sid))+".json")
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
			cur, isObj := v.(pyx.Dict)
			if !isObj {
				panic(dbSbarRaise{"compactions_memo_not_a_dict"})
			}
			if p, isStr := pyx.DictGetOr(cur, "path", nil).(string); isStr && p == path {
				n, ok := dbSbarInt(pyx.DictGetOr(cur, "size", int64(-1)))
				newer = ok && n > end
			}
		}
		if !newer && os.MkdirAll(filepath.Dir(memo), 0o777) == nil {
			data := pyx.Dumps(pyx.Dict{{K: "path", V: path}, {K: "size", V: end}, {K: "count", V: count}}, true, false)
			_ = platform.WriteStringAtomic(memo, data, 0o666)
		}
	}
	return count
}

// ---- Token Optimizer's storage dirs ----------------------------------------------------------

// dbSbarQualityDirs mirrors _status_bar_quality_cache_dirs().
func dbSbarQualityDirs(c *dbcore.Ctx) []string {
	dirs := []string{c.Env.CacheDir, settings.SsStructNtJoin(c.RuntimeDir, "token-optimizer")}
	if pd := pyx.StripSpace(c.Getenv("CLAUDE_PLUGIN_DATA")); pd != "" {
		dirs = append(dirs, settings.SsStructNtJoin(settings.SsStructPathlib(pd), "token-optimizer"))
	}
	data := settings.SsStructNtJoin(c.RuntimeDir, "plugins", "data")
	entries, _ := os.ReadDir(data) // the entries listed before an error still count
	for _, e := range entries {
		if strings.Contains(e.Name(), "token-optimizer") {
			dirs = append(dirs, settings.SsStructNtJoin(data, e.Name(), "token-optimizer"))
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
func dbSbarFreshest(c *dbcore.Ctx, name string) string {
	best, bestMT := "", -1.0
	for _, d := range dbSbarQualityDirs(c) {
		f := settings.SsStructNtJoin(d, name)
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
func dbSbarCheckpointEpoch(c *dbcore.Ctx, sid string) any {
	var newest *int64
	pre := strings.ToLower(sid + "-")
	for _, d := range dbSbarQualityDirs(c) {
		dir := settings.SsStructNtJoin(d, "checkpoints")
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
	if pyx.LT(dbcore.Num(cached), pyx.I(*newest)) {
		return *newest
	}
	return cached
}

// dbSbarCachedCheckpointEpoch mirrors _status_bar_cached_checkpoint_epoch(session_id).
func dbSbarCachedCheckpointEpoch(c *dbcore.Ctx, sid string) any {
	best := dbSbarFreshest(c, "quality-cache-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	cache, isObj := v.(pyx.Dict)
	if !ok || !isObj {
		return nil
	}
	val := pyx.DictGetOr(cache, "last_checkpoint_epoch", nil)
	switch val.(type) {
	case int64, float64, json.Number:
	default:
		return nil
	}
	saved, isStr := pyx.DictGetOr(cache, "last_checkpoint_path", nil).(string)
	if !isStr || saved == "" || !platform.IsFileFollow(saved) {
		return nil
	}
	return val
}

// dbSbarQualityStemRe is the transcript file name a quality cache may be named after.
var dbSbarQualityStemRe = pyx.LazyRe(`^[A-Za-z0-9_-]{6,128}$`)

// dbSbarQuality is the session's quality cache, the one lookup the desktop band
// uses (statusline.js keeps its own copy: a status line cannot wait on a
// process). The freshest quality-cache-<sid>.json across the storage dirs wins;
// when no dir has one, the cache named after the transcript counts, but only
// when its transcript_hash names this very transcript: two projects can hold
// transcripts of one name (#377). nil when there is none or it is not an object.
func dbSbarQuality(c *dbcore.Ctx, sid, transcript string) any {
	load := func(p string) pyx.Dict {
		v, ok := dbSBLoad(p)
		if o, isObj := v.(pyx.Dict); ok && isObj {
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
	if h, isStr := pyx.DictGetOr(o, "transcript_hash", nil).(string); o == nil || !isStr || h != quality.PtQTranscriptHash(transcript) {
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
func dbSbarEarlierCheckpoint(c *dbcore.Ctx, sid string) any {
	best := dbSbarFreshest(c, "resumable-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	flag, isObj := v.(pyx.Dict)
	if !ok || !isObj || pyx.DictGetOr(flag, "relevant", nil) != true {
		return nil
	}
	text := ""
	if raw := pyx.DictGetOr(flag, "checkpoint", nil); pyx.PtQTruthy(raw) {
		text = quality.PtQPyStr(raw)
	}
	cp := settings.SsStructPathlib(text)
	homes := map[string]bool{}
	for _, d := range dbSbarQualityDirs(c) {
		homes[platform.ResolveLoose(settings.SsStructNtJoin(d, "checkpoints"))] = true
	}
	name := settings.SsStructBasename(cp)
	if dbSbarSuffix(name) != ".md" || !homes[settings.SsStructDirname(platform.ResolveLoose(cp))] {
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
	if s := checkpoint.SsDescriptor(c.Env, cp); s != "" {
		about = s
	}
	return pyx.Dict{{K: "epoch", V: epoch}, {K: "about", V: about}}
}

// dbSbarPromptCache mirrors _status_bar_prompt_cache(session_id): nil is None.
func dbSbarPromptCache(c *dbcore.Ctx, sid string) pyx.Dict {
	best := dbSbarFreshest(c, "prompt-cache-"+sid+".json")
	if best == "" {
		return nil
	}
	v, ok := dbSBLoad(best)
	data, isObj := v.(pyx.Dict)
	if !ok || !isObj {
		return nil
	}
	ts, st := pyx.FloatAny(pyx.DictGetOr(data, "timestamp", int64(0)))
	if st != pyx.FloatOK || dbcore.Epoch(c.Now())-ts/1000 > dbSbarSidecarMaxAge {
		return nil
	}
	var ttl, expires, warm any
	if s, isStr := pyx.DictGetOr(data, "ttl", nil).(string); isStr && (s == "5m" || s == "1h") {
		ttl = s
	}
	if e := pyx.DictGetOr(data, "expires_at", nil); e != nil {
		if n, ok := dbSbarInt(e); ok {
			expires = n
		}
	}
	if b, isBool := pyx.DictGetOr(data, "warm", nil).(bool); isBool {
		warm = b
	}
	return pyx.Dict{{K: "ttl", V: ttl}, {K: "expires_at", V: expires}, {K: "warm", V: warm}}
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
func dbSbarFindTranscript(c *dbcore.Ctx, sid string) string {
	best := ""
	McTranscripts(c.Env, func(dir string) {
		if p := filepath.Join(dir, sid+".jsonl"); best == "" && quality.PtQExists(p) {
			best = p
		}
	})
	return best
}

// dbSbarPrefixMatches mirrors _session_id_prefix_matches(prefix).
func dbSbarPrefixMatches(c *dbcore.Ctx, prefix string) []string {
	base := filepath.Join(c.Env.ClaudeDir, "projects")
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
			if p := filepath.Join(dir, e.Name()); platform.IsFileFollow(p) {
				out = append(out, p)
			}
		}
	}
	return out
}

// ---- status_bar_payload ----------------------------------------------------------------------

// DbSbarPayload mirrors status_bar_payload(session_id, transcript, sync). transcript nil
// is None. noSavings (--no-savings) leaves out the savings block: nothing reads the
// savings cache or starts the detached refresh.
func DbSbarPayload(c *dbcore.Ctx, session string, transcript *string, sync, noSavings bool) pyx.Dict {
	sid := pyx.SanitizeSessionID(session)
	note := ""
	prefix := dbSbarPrefix(session)
	path, hasPath := "", false
	if transcript != nil && *transcript != "" {
		path, hasPath = settings.SsStructPathlib(*transcript), true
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
	out := pyx.Dict{
		{K: "schema", V: int64(dbSBSchema)},
		{K: "session_id", V: sid},
		{K: "savings", V: nil},
		{K: "savings_state", V: "unavailable"},
		{K: "savings_age_s", V: nil},
		{K: "savings_refresh_failed", V: false},
		{K: "savings_reason", V: nil},
		{K: "counted_headline", V: nil}, // the since-install headline the desktop band reads
		{K: "refresh_started", V: false},
		{K: "last_request_epoch", V: nil},
		{K: "cache_lifetime", V: nil},
		{K: "cache_expires_at", V: nil},
		{K: "cache_warm", V: nil},
		{K: "cache_source", V: nil},
		{K: "compactWindow", V: pyx.Dict{{K: "tokens", V: nil}, {K: "source", V: "unresolved"}}},
		{K: "last_checkpoint_epoch", V: nil},
		{K: "earlier_checkpoint", V: nil},
		{K: "compactions", V: nil},
		{K: "quality", V: nil},
	}
	if sid == "unknown" || note != "" {
		if note == "" {
			note = "no session id"
		}
		return quality.JsonObjSet(out, "savings_reason", note)
	}

	dbSbarTry(func() {
		model := ""
		if hasPath {
			last, lifetime, m := dbSbarTranscriptState(c, path)
			out = quality.JsonObjSet(out, "last_request_epoch", last)
			out = quality.JsonObjSet(out, "cache_lifetime", lifetime)
			if s, isStr := m.(string); isStr {
				model = s
			}
			out = quality.JsonObjSet(out, "cache_model", m)
			out = quality.JsonObjSet(out, "compactions", dbSbarCompactions(c, path, sid))
		}
		// The native prompt_cache object is authoritative when statusline.js bridged it
		// recently; the transcript-derived lifetime stays as the fallback.
		if pc := dbSbarPromptCache(c, sid); pc != nil {
			if ttl := pyx.DictGetOr(pc, "ttl", nil); pyx.PtQTruthy(ttl) {
				out = quality.JsonObjSet(out, "cache_lifetime", ttl)
			}
			out = quality.JsonObjSet(out, "cache_expires_at", pyx.DictGetOr(pc, "expires_at", nil))
			out = quality.JsonObjSet(out, "cache_warm", pyx.DictGetOr(pc, "warm", nil))
			out = quality.JsonObjSet(out, "cache_source", "prompt_cache")
		} else if pyx.DictGetOr(out, "cache_lifetime", nil) != nil {
			out = quality.JsonObjSet(out, "cache_source", "transcript")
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
		w := quality.ResolveCompactWindow(c.Env, mp)
		var tokens, tuned any
		if w.UserOverride {
			tokens = w.Tokens
		} else if n := quality.TunedCompactWindow(c.Env, model, path, w); n > 0 {
			tuned = n
		}
		out = quality.JsonObjSet(out, "compactWindow", pyx.Dict{{K: "tokens", V: tokens}, {K: "source", V: w.Source}, {K: "tuned", V: tuned}})
	})
	dbSbarTry(func() { out = quality.JsonObjSet(out, "last_checkpoint_epoch", dbSbarCheckpointEpoch(c, sid)) })
	dbSbarTry(func() { out = quality.JsonObjSet(out, "earlier_checkpoint", dbSbarEarlierCheckpoint(c, sid)) })
	raw := path
	if transcript != nil && *transcript != "" {
		raw = *transcript // hashed as the host spelled it, as the hooks stored it
	}
	dbSbarTry(func() { out = quality.JsonObjSet(out, "quality", dbSbarQuality(c, sid, raw)) })

	if noSavings {
		return quality.JsonObjSet(out, "savings_reason", DbSbarNotRequested)
	}
	// Every key below exists already, so a raise half-way leaves the updates made so far
	// in out, as in Python.
	if dbSbarTry(func() { out = dbSbarSavingsBlock(c, sid, out, sync) }) {
		out = dbSbarFailedPayload(c, sid, out)
	}
	return out
}

// dbSbarSavingsBlock is the last try block of status_bar_payload.
func dbSbarSavingsBlock(c *dbcore.Ctx, sid string, out pyx.Dict, sync bool) pyx.Dict {
	if sync {
		return dbSbarSync(c, sid, out)
	}
	cached, have := dbStatusBarReadCache(c)
	if !have && !quality.PtQExists(c.TrendsDB) {
		return quality.JsonObjSet(out, "savings_reason", DbSbarNoSavings)
	}
	if !have {
		out = quality.JsonObjSet(out, "savings_state", "loading")
		out = quality.JsonObjSet(out, "savings_reason", "computing savings")
		return quality.JsonObjSet(out, "refresh_started", dbSbarStartRefresh(c, sid))
	}
	stamp, _ := dbSBStamp(cached)
	age := max(0.0, float64(dbcore.Epoch(c.Now())-stamp))
	savings := dbSbarForSession(c, sid, pyx.DictGetOr(cached, "savings", nil))
	out = quality.JsonObjSet(out, "counted_headline", pyx.DictGetOr(cached, "counted_headline", nil))
	out = quality.JsonObjSet(out, "savings", savings)
	var reason any
	if savings == nil {
		reason = pyx.DictGetOr(cached, "reason", nil)
	}
	out = quality.JsonObjSet(out, "savings_reason", reason)
	out = quality.JsonObjSet(out, "savings_age_s", pyx.RoundN(pyx.Fl(age), 1).F)
	out = quality.JsonObjSet(out, "savings_refresh_failed", pyx.PtQTruthy(pyx.DictGetOr(cached, "refresh_failed", pyx.DictGetOr(cached, "stale", nil))))
	dbExists := quality.PtQExists(c.TrendsDB)
	// The cached "no savings" reason only means the database was missing at that refresh;
	// decide on the database as it is now, or it sticks forever.
	noDB := keepwarm.DkModStrIs(pyx.DictGetOr(cached, "reason", nil), DbSbarNoSavings)
	stale := pyx.PtQTruthy(pyx.DictGetOr(cached, "stale", nil)) || age > dbSbarCacheMaxAge || !dbExists
	if savings == nil {
		state := "loading"
		if noDB && !dbExists {
			state = "unavailable"
		}
		out = quality.JsonObjSet(out, "savings_state", state)
		if noDB && dbExists {
			out = quality.JsonObjSet(out, "savings_reason", "computing savings")
		}
	} else {
		state := "fresh"
		if stale {
			state = "stale"
		}
		out = quality.JsonObjSet(out, "savings_state", state)
	}
	start := dbExists
	if !noDB {
		start = false
		if stale {
			last, st := pyx.FloatAny(pyx.DictGetOr(cached, "last_attempt", int64(0)))
			if st != pyx.FloatOK {
				panic(dbSbarRaise{"last_attempt"})
			}
			failures, ok := dbSbarInt(pyx.DictGetOr(cached, "failures", int64(0)))
			if !ok {
				panic(dbSbarRaise{"failures"})
			}
			failures = min(max(failures, -100), 100) // retry_delay clamps the exponent to [0, 6]
			start = float64(dbcore.Epoch(c.Now())-last) >= float64(dbSBRetryDelay(int(failures)))
		}
	}
	if start {
		out = quality.JsonObjSet(out, "refresh_started", dbSbarStartRefresh(c, sid))
	}
	return out
}

// dbSbarForSession is status_bar_refresh.for_session(session_id, savings): nil is None.
func dbSbarForSession(c *dbcore.Ctx, sid string, savings any) any {
	if savings == nil {
		return nil
	}
	s, isObj := savings.(pyx.Dict)
	if !isObj {
		pyx.Fail("db_sbar_cached_savings_not_a_dict") // {**savings}: TypeError after the session write
	}
	if s == nil {
		s = pyx.Dict{}
	}
	return dbSbarAny(dbStatusBarForSession(c, sid, s, dbSbarSessionBucket(c, sid)))
}

// dbSbarSync mirrors status_bar_refresh.sync(facade, session_id, out).
func dbSbarSync(c *dbcore.Ctx, sid string, out pyx.Dict) pyx.Dict {
	savings, reason := dbSbarSavingsOrReason(c, sid)
	if savings == nil {
		collect.BfLogSpawnFailure(c.SnapshotDir, "status-bar savings refresh failed: "+reason)
	}
	extras := dbSbarStatusExtras(c)
	_ = dbStatusBarWriteCache(c, dbSbarAny(savings), reason, extras)
	// The same headline the cache got, on every return path below.
	out = quality.JsonObjSet(out, "counted_headline", pyx.DictGetOr(extras, "counted_headline", nil))
	var cached pyx.Dict
	have := false
	if savings == nil {
		cached, have = dbStatusBarReadCache(c)
		if cs := pyx.DictGetOr(cached, "savings", nil); have && cs != nil {
			stamp, _ := dbSBStamp(cached)
			out = quality.JsonObjSet(out, "savings", dbSbarForSession(c, sid, cs))
			out = quality.JsonObjSet(out, "savings_state", "stale")
			out = quality.JsonObjSet(out, "savings_reason", nil)
			out = quality.JsonObjSet(out, "savings_age_s", pyx.RoundN(pyx.Fl(max(0.0, float64(dbcore.Epoch(c.Now())-stamp))), 1).F)
			return quality.JsonObjSet(out, "savings_refresh_failed", pyx.PtQTruthy(pyx.DictGetOr(cached, "refresh_failed", nil)))
		}
	}
	if savings != nil {
		dbSBSaveSession(dbSBSessionPath(c, sid), pyx.Dict{
			{K: "session_tokens", V: pyx.DictGetOr(savings, "session_tokens", nil)},
			{K: "session_usd", V: pyx.DictGetOr(savings, "session_usd", nil)},
		})
	}
	state, why := "fresh", any(nil)
	if savings == nil {
		state, why = "loading", "still counting savings"
		if reason == DbSbarNoSavings {
			state, why = "unavailable", DbSbarNoSavings
		}
	}
	out = quality.JsonObjSet(out, "savings", dbSbarAny(savings))
	out = quality.JsonObjSet(out, "savings_state", state)
	out = quality.JsonObjSet(out, "savings_reason", why)
	out = quality.JsonObjSet(out, "savings_age_s", 0.0)
	return quality.JsonObjSet(out, "savings_refresh_failed", savings == nil && have && pyx.PtQTruthy(pyx.DictGetOr(cached, "refresh_failed", nil)))
}

// dbSbarFailedPayload mirrors status_bar_refresh.failed_payload(facade, session_id, out).
func dbSbarFailedPayload(c *dbcore.Ctx, sid string, out pyx.Dict) pyx.Dict {
	savings := pyx.DictGetOr(out, "savings", nil)
	if savings == nil {
		dbSbarTry(func() {
			if cached, ok := dbStatusBarReadCache(c); ok {
				savings = dbSbarForSession(c, sid, pyx.DictGetOr(cached, "savings", nil))
				if pyx.DictGetOr(out, "counted_headline", nil) == nil {
					out = quality.JsonObjSet(out, "counted_headline", pyx.DictGetOr(cached, "counted_headline", nil))
				}
			}
		})
	}
	state, reason := "loading", any("still counting savings")
	if savings != nil {
		state, reason = "stale", nil
	}
	out = quality.JsonObjSet(out, "savings", savings)
	out = quality.JsonObjSet(out, "savings_state", state)
	out = quality.JsonObjSet(out, "savings_reason", reason)
	return quality.JsonObjSet(out, "savings_refresh_failed", true)
}

// dbSbarStartRefresh mirrors _status_bar_start_refresh(session_id): ONE detached
// `status-bar --sync` child of this binary, holding the refresh lock's token.
func dbSbarStartRefresh(c *dbcore.Ctx, sid string) bool {
	token := dbStatusBarAcquire(c)
	if token == "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil || !StSpawnDetached([]string{exe, "status-bar", "--session", sid, "--sync", "--release-lock"},
		dbSbarChildEnv(token), "") {
		collect.BfLogSpawnFailure(c.SnapshotDir, "status-bar refresh spawn failed")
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

// RunStatusBar is `tokopt status-bar --session <id> [--json] [--transcript P] [--sync
// [--release-lock]] [--no-savings]`: one JSON object, exit 0 (2 on bad usage). Exit 75 (dbExitFallback)
// when this binary cannot handle the call.
func RunStatusBar(args []string) int {
	stdout, stderr := platform.TextStdout(os.Stdout), platform.TextStdout(os.Stderr)
	if slices.Contains(args, "--help") || slices.Contains(args, "-h") {
		_, _ = io.WriteString(stdout, keepwarm.McCmdText(platform.ExFindPluginRoot(), dbSbarHelp)+"\n")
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
		_, _ = io.WriteString(stderr, keepwarm.McCmdText(platform.ExFindPluginRoot(), dbSbarHelp)+"\n")
		return 2
	}
	now, err := dbcore.Clock(os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "status-bar:", err)
		return 2
	}
	var c *dbcore.Ctx
	if err := DbRecover(func() (err error) {
		c, err = dbcore.NewCtx(now)
		return err
	}); err != nil {
		fmt.Fprintln(stderr, "status-bar:", err)
		return dbExitFallback
	}
	defer c.Close()
	platform.PluginRoot = c.PluginRoot // the reused ports read it (prices.json)

	// --no-savings wins over --sync: a clock or quality read never computes savings.
	noSavings := slices.Contains(args, "--no-savings")
	sync := slices.Contains(args, "--sync") && !noSavings
	child := sync && slices.Contains(args, "--release-lock")
	sid := pyx.SanitizeSessionID(session)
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
	var payload pyx.Dict
	code := 0
	func() {
		defer func() {
			if r := recover(); r != nil {
				why := fmt.Sprint(r)
				if u, ok := r.(pyx.Unsure); ok {
					why = u.Why
				}
				fmt.Fprintln(stderr, "status-bar: native hand-off:", why)
				code = dbExitFallback
			}
		}()
		var transcript *string
		if t, ok := opt("--transcript"); ok {
			transcript = &t
		}
		payload = DbSbarPayload(c, session, transcript, sync, noSavings)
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
	_, _ = io.WriteString(stdout, pyx.Dumps(dbSBFinite(payload), true, false)+"\n")
	return 0
}

// dbSbarOutOfTime is the child's _out_of_time under _install_hook_budget: leave a reason for
// the band and free the lock (at most 1 s), then the deadline notice and os._exit(0).
func dbSbarOutOfTime(now func() time.Time, sid, token string, stderr io.Writer) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		c, err := dbcore.NewCtx(now)
		if err != nil {
			return
		}
		defer c.Close()
		_ = dbStatusBarWriteCache(c, nil, "still counting savings", dbSbarStatusExtras(c))
		dbStatusBarRelease(c, token)
		collect.BfLogSpawnFailure(c.SnapshotDir, "status-bar refresh child ran out of time")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	_, _ = io.WriteString(stderr, checkpoint.PtDeadlineNotice)
	os.Exit(0)
}
