//go:build windows

package advice

// av_detc_windows.go: `tokopt deterministic-candidates [--days N] [--json]
// [--budget SECONDS] [--max-sessions N] [--no-cache]`
// (_measure/audit.py _cmd_deterministic_candidates and
// _deterministic_candidates_data) and deterministic_candidates.py's
// orchestration: run, summary_line, the runtime support table, Throttle and
// the result cache (cache_key, cache_load, cache_store), which Python and this
// port read and write in the same format.
//
// The other parts of the module: av_detc_norm_windows.go (normalisation,
// inline scripts, check commands, tool-call keys), av_detc_scan_windows.go
// (transcript reader) and av_detc_detect_windows.go (detectors, pricing).
//
// Writes happen only once nothing can hand off any more: the redaction status
// file (Python writes it on the first redact_credentials call of the process)
// and the cache, both at the end of run. Progress lines and stderr output are
// buffered and written before stdout when the command ends (Python prints
// them while it runs).

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const (
	detcAlgoVersion        = 6 // ALGO_VERSION; 4 and 5 were written while the cuts came before the redactor
	detcBasis              = "measured on your transcripts"
	detcUsedNotSavedNote   = "Moving a step to code removes those turns; the saving is at most this much."
	detcProgressIntervalS  = 2.0   // PROGRESS_MIN_INTERVAL_S
	detcPartialCacheTTLS   = 600.0 // PARTIAL_CACHE_TTL_S
	detcCacheName          = "deterministic-candidates-cache.json"
	detcCacheMaxEntries    = 6
	detcCLIBudgetS         = 60.0 // _DETCAND_CLI_BUDGET_S
	detcCLIMaxSessions     = 300  // _DETCAND_CLI_MAX_SESSIONS
	detcErrorSummary       = "Deterministic candidates: unavailable (analysis error, coach output unaffected)"
	detcNotMeasurableWhy   = "this runtime does not keep ordered tool-call inputs in a transcript Token Optimizer reads"
	detcPartialSuffix      = " (partial: time budget reached)"
	detcTemplatedTokenNote = "launching turns only; subagent transcripts are not attributed"
)

var (
	detcT0     time.Time
	detcT0Once sync.Once
)

// detcMono is time.monotonic() (seconds from an arbitrary origin).
func detcMono() float64 {
	detcT0Once.Do(func() { detcT0 = time.Now() })
	return time.Since(detcT0).Seconds()
}

// detcExc is an exception Python's run() catches into a status "error" result.
type detcExc struct{ name, msg string }

func (e detcExc) Error() string { return e.name + ": " + e.msg }

// detcScan holds what one run shares: the context, the pricing tier, the
// redactor, the key maker and seen_ids.
type detcScan struct {
	x    *analytics.AvCtx
	tier string
	red  *detcRedactor
	keys *detcKeys
	seen map[string]bool
}

// detcThrottle is Throttle(fn): at most one call per PROGRESS_MIN_INTERVAL_S.
type detcThrottle struct {
	fn   func(string)
	last float64
	has  bool
}

func (t *detcThrottle) call(msg string) {
	now := detcMono()
	if t.has && now-t.last < detcProgressIntervalS {
		return
	}
	t.last, t.has = now, true
	t.fn(msg)
}

// ---- CLI ----------------------------------------------------------------------------

func RunDeterministicCandidates(args []string) int { return cmdmisc.AvRun(args, avDetcCLI) }

// avDetcCLI is _cmd_deterministic_candidates(args).
func avDetcCLI(x *analytics.AvCtx, args []string) int {
	asJSON := settings.ContainsStr(args, "--json")
	days := max(1, avDetcOptInt(args, "--days", 30))
	budget := avDetcOptFloat(args, "--budget", detcCLIBudgetS)
	if !(budget > 1.0) { // max(1.0, budget); NaN gives 1.0
		budget = 1.0
	}
	maxSessions := max(1, avDetcOptInt(args, "--max-sessions", detcCLIMaxSessions))
	var tty, ttyKnown bool
	progress := func(msg string) {
		// Quiet unless a person is watching: never in --json, never when stderr is piped.
		if asJSON {
			return
		}
		if !ttyKnown {
			tty, ttyKnown = avDetcStderrTTY(), true
		}
		if tty {
			x.C.Warn("  " + msg + "\n")
		}
	}
	data := avDetcData(x, days, budget, maxSessions, !settings.ContainsStr(args, "--no-cache"), progress)
	if asJSON {
		x.C.Print(quality.JsonDumpsIndent(data, true))
	} else {
		avDetcText(x, data)
	}
	// Nothing can hand off any more: stderr (progress) goes out before stdout,
	// in the order Python printed it.
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), x.C.Err.String())
	x.C.Err.Reset()
	return 0
}

// avDetcStderrTTY is sys.stderr.isatty(): a console handle.
func avDetcStderrTTY() bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(os.Stderr.Fd()), &mode) == nil
}

// avDetcOpt is the value after the first flag, when there is one.
func avDetcOpt(args []string, flag string) (string, bool) {
	for i, a := range args {
		if a == flag {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		}
	}
	return "", false
}

// avDetcOptInt is _opt(flag, int, def).
func avDetcOptInt(args []string, flag string, def int) int {
	s, ok := avDetcOpt(args, flag)
	if !ok {
		return def
	}
	v, valid, sure := pyx.IntStr(s)
	if !sure {
		pyx.PtQFail("deterministic-candidates: int() of an unusual " + flag + " value")
	}
	if !valid {
		return def
	}
	return int(v)
}

// avDetcOptFloat is _opt(flag, float, def).
func avDetcOptFloat(args []string, flag string, def float64) float64 {
	s, ok := avDetcOpt(args, flag)
	if !ok {
		return def
	}
	v, valid, sure := pyx.ParseFloatStr(s)
	if !sure {
		pyx.PtQFail("deterministic-candidates: float() of an unusual " + flag + " value")
	}
	if !valid {
		return def
	}
	return v
}

// avDetcText is the text output of _cmd_deterministic_candidates.
func avDetcText(x *analytics.AvCtx, data pyx.JsonObj) {
	p := x.C.Print
	p("")
	p("  " + ledger.ColStripANSI(avDetcSummary(data)))
	candsV := pyx.PtQGet(data, "candidates", nil)
	var cands []any
	if pyx.PtQTruthy(candsV) {
		l, ok := candsV.([]any)
		if !ok {
			pyx.PtQFail("deterministic-candidates: candidates that are not a list")
		}
		cands = l
	}
	for i, cv := range cands {
		c, ok := cv.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("deterministic-candidates: candidate that is not a dict")
		}
		tok, ok := analytics.DbCoachMust(c, "tokens").(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("deterministic-candidates: tokens that are not a dict")
		}
		must := func(o pyx.JsonObj, k string) string { return pyx.PtQStr(analytics.DbCoachMust(o, k)) }
		comma := func(k string) string {
			return analytics.DbCoachComma(analytics.DbCoachNum(analytics.DbCoachMust(tok, k), k))
		}
		p("\n  " + strconv.Itoa(i+1) + ". [" + must(c, "kind") + "] seen " + must(c, "times_seen") + "x in " +
			must(c, "sessions_seen") + " session(s)")
		p("     " + ledger.ColStripANSI(must(c, "example")))
		p("     the turns that ran them used " + comma("total_tokens") + " tokens (" + comma("input_tokens") +
			" in incl. " + comma("cache_read_tokens") + " cache read, " + comma("output_tokens") + " out), " +
			"~$" + analytics.DbCoachFixed(analytics.DbCoachNum(analytics.DbCoachMust(c, "cost_usd"), "cost_usd"), 2) + " API-equivalent, " + detcBasis)
		p("     -> " + must(c, "suggestion"))
	}
	if pyx.PtQTruthy(candsV) {
		p("\n  " + detcUsedNotSavedNote)
	}
	p("")
}

// ---- _deterministic_candidates_data ---------------------------------------------------

// avDetcData is _deterministic_candidates_data(days, budget_s, max_sessions,
// use_cache, progress); a nil progress is None. Where Python's own except
// would turn an unexpected failure into a status "error" dict, this port hands
// off instead (the failures it can name are reproduced).
func avDetcData(x *analytics.AvCtx, days int, budgetS float64, maxSessions int, useCache bool, progress func(string)) pyx.JsonObj {
	runtime := keepwarm.ColDetectRuntime(x.Sc.E)
	tier := dbcore.DbPricingTier(x.Db)
	var files []collect.ColFile
	for _, f := range collect.ColFindAllJSONLDays(x.Sc.E, days) {
		if ledger.ColSidechainPathReason(f.Path) == "" {
			files = append(files, f)
		}
	}
	return detcRun(x, runtime, files, tier, days, budgetS, maxSessions, useCache, progress)
}

// avDetcSummary is data.get("summary") or deterministic_candidates.summary_line(data), as str().
func avDetcSummary(data pyx.JsonObj) string {
	if v := pyx.PtQGet(data, "summary", nil); pyx.PtQTruthy(v) {
		return pyx.PtQStr(v)
	}
	return detcSummaryLine(data)
}

// detcSummaryLine is summary_line(result).
func detcSummaryLine(r pyx.JsonObj) string {
	switch pyx.PtQGet(r, "status", nil) {
	case "not_measurable":
		reason := pyx.PtQGet(r, "reason", nil)
		if !pyx.PtQTruthy(reason) {
			reason = "not measurable on this runtime"
		}
		return "Deterministic candidates: " + pyx.PtQStr(reason)
	case "error":
		return detcErrorSummary
	}
	window := "last " + pyx.PtQStr(pyx.PtQGet(r, "days", int64(30))) + "d, " + pyx.PtQStr(pyx.PtQGet(r, "sessions_scanned", int64(0))) + " sessions"
	candsV := pyx.PtQGet(r, "candidates", nil)
	suffix := ""
	if pyx.PtQTruthy(pyx.PtQGet(r, "partial", nil)) {
		suffix = detcPartialSuffix
	}
	if !pyx.PtQTruthy(candsV) {
		return "Deterministic candidates: none found (" + window + "; " + detcBasis + ")" + suffix
	}
	cands, ok := candsV.([]any)
	if !ok {
		pyx.PtQFail("deterministic candidates summary: candidates that are not a list")
	}
	var tot pyx.JsonObj
	if tv := pyx.PtQGet(r, "totals", nil); pyx.PtQTruthy(tv) {
		if tot, ok = tv.(pyx.JsonObj); !ok {
			pyx.PtQFail("deterministic candidates summary: totals that are not a dict")
		}
	}
	top, ok := cands[0].(pyx.JsonObj)
	if !ok {
		pyx.PtQFail("deterministic candidates summary: candidate that is not a dict")
	}
	example, ok := analytics.DbCoachMust(top, "example").(string)
	if !ok {
		pyx.PtQFail("deterministic candidates summary: example that is not a str")
	}
	return "Deterministic candidates: " + strconv.Itoa(len(cands)) + " workflow pattern(s) that could be plain code; " +
		"the turns that ran them used " + analytics.DbCoachComma(analytics.DbCoachNum(pyx.PtQGet(tot, "total_tokens", int64(0)), "total_tokens")) +
		" tokens (~$" + analytics.DbCoachFixed(analytics.DbCoachNum(pyx.PtQGet(tot, "cost_usd", int64(0)), "cost_usd"), 2) + " API-equivalent) (" +
		window + "; " + detcBasis + "). Top: " + pyx.PtQStr(analytics.DbCoachMust(top, "kind")) + " x" +
		pyx.PtQStr(analytics.DbCoachMust(top, "times_seen")) + ": " + pyx.RuneHead(example, 80) + suffix
}

// detcRuntimeSupportTable is runtime_support_table() (RUNTIME_SUPPORT holds
// only "claude", which is measurable).
func detcRuntimeSupportTable() []any {
	return []any{pyx.JsonObj{{K: "runtime", V: "claude"}, {K: "measurable", V: true}}}
}

// ---- run ----------------------------------------------------------------------------

// detcRun is deterministic_candidates.run(runtime, files, price, days=...,
// budget_s=..., max_sessions=..., cache_dir=SNAPSHOT_DIR, tier=..., use_cache=...,
// progress=..., split_usage=_billed_usage_parts).
func detcRun(x *analytics.AvCtx, runtime string, files []collect.ColFile, tier string, days int, budgetS float64,
	maxSessions int, useCache bool, progress func(string)) (base pyx.JsonObj) {
	started := detcMono()
	base = pyx.JsonObj{
		{K: "runtime", V: runtime}, {K: "days", V: int64(days)}, {K: "basis", V: detcBasis}, {K: "tokens_note", V: detcUsedNotSavedNote},
		{K: "partial", V: false}, {K: "candidates", V: []any{}}, {K: "runtime_support", V: detcRuntimeSupportTable()},
	}
	if runtime != "claude" {
		nm := pyx.JsonObj{{K: "runtime", V: runtime}, {K: "measurable", V: false},
			{K: "reason", V: "not measurable on " + runtime + ": " + detcNotMeasurableWhy}}
		base = quality.JsonObjSet(base, "status", "not_measurable")
		base = quality.JsonObjSet(base, "reason", nm[2].V)
		base = quality.JsonObjSet(base, "sessions_scanned", int64(0))
		base = quality.JsonObjSet(base, "not_measurable", []any{nm})
		base = quality.JsonObjSet(base, "summary", detcSummaryLine(base))
		return base
	}
	files = append([]collect.ColFile(nil), files...)
	sort.SliceStable(files, func(a, b int) bool { return files[a].Mtime > files[b].Mtime })
	considered := files[:min(len(files), max(1, maxSessions))]
	key := detcCacheKey(runtime, days, maxSessions, tier, considered)
	if useCache {
		if hit := detcCacheLoad(x.C.Snap, key, detcNow()); hit != nil {
			hit = append(pyx.JsonObj{}, hit...)
			return quality.JsonObjSet(hit, "cached", true)
		}
	}
	red := &detcRedactor{x: x}
	s := &detcScan{x: x, tier: tier, red: red, keys: &detcKeys{red: red, memo: map[string]detcCmdHit{}},
		seen: map[string]bool{}}
	var th *detcThrottle
	if progress != nil {
		th = &detcThrottle{fn: progress}
	}
	parseDeadline := started + budgetS*0.7
	totalDeadline := started + budgetS
	var traces []*detcTrace
	partial := false
	var scanned int64
	for i, f := range considered {
		// >=: a spent budget must stop even when the clock has not ticked.
		if detcMono() >= parseDeadline {
			partial = true
			break
		}
		if th != nil {
			th.call(fmt.Sprintf("deterministic-candidates: reading session %d/%d", i+1, len(considered)))
		}
		tr, res := s.extract(f.Path, parseDeadline)
		if res == detcExtractBudget {
			partial = true
			break
		}
		if res == detcExtractOSErr {
			continue
		}
		scanned++
		if tr != nil {
			traces = append(traces, tr)
		}
	}
	if len(files) > len(considered) {
		base = append(base, pyx.JsonKV{K: "sessions_not_scanned_cap", V: int64(len(files) - len(considered))})
	}
	cands, totals, aPartial := s.analyse(traces, totalDeadline)
	partial = partial || aPartial
	status := "no_data"
	if len(cands) > 0 {
		status = "ok"
	}
	base = quality.JsonObjSet(base, "status", status)
	base = quality.JsonObjSet(base, "candidates", cands)
	base = quality.JsonObjSet(base, "totals", totals)
	base = quality.JsonObjSet(base, "partial", partial)
	base = quality.JsonObjSet(base, "sessions_scanned", scanned)
	base = quality.JsonObjSet(base, "sessions_found", int64(len(files)))
	base = quality.JsonObjSet(base, "elapsed_s", pyx.RoundN(pyx.Fl(detcMono()-started), 2).F)
	base = quality.JsonObjSet(base, "cached", false)
	base = quality.JsonObjSet(base, "summary", detcSummaryLine(base))
	if red.used {
		detcRedactStatus(x, red.firstAt)
	}
	if useCache {
		if err := detcCacheStore(x.C.Snap, key, base, detcNow()); err != nil {
			// run()'s `except Exception as exc`: an error result
			exc := err.(detcExc)
			base = quality.JsonObjSet(base, "status", "error")
			base = quality.JsonObjSet(base, "error", exc.name+": "+pyx.RuneHead(exc.msg, 120))
			base = quality.JsonObjSet(base, "partial", true)
			base = quality.JsonObjSet(base, "sessions_scanned", int64(0))
			base = quality.JsonObjSet(base, "summary", detcErrorSummary)
		}
	}
	return base
}

// detcNow is time.time().
func detcNow() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// detcRedactStatus performs the side effects of the process's first
// redact_credentials call (the redaction status file, its stderr lines), now
// that nothing can hand off. The stderr lines go where Python printed them:
// after what was on stderr when the first redaction ran.
func detcRedactStatus(x *analytics.AvCtx, at int) {
	var buf strings.Builder
	prev := redact.RdWarnOut
	redact.RdWarnOut = &buf
	func() {
		defer func() { redact.RdWarnOut = prev }()
		ledger.ColRedactStatusOnce.Do(func() { redact.WriteRedactStatus(time.Now()) })
	}()
	if buf.Len() == 0 {
		return
	}
	s := x.C.Err.String()
	at = min(max(at, 0), len(s))
	x.C.Err.Reset()
	x.C.Err.WriteString(s[:at] + buf.String() + s[at:])
}

// ---- cache ----------------------------------------------------------------------------

// detcCacheKey is cache_key(runtime, days, cap, tier, files).
func detcCacheKey(runtime string, days, maxSessions int, tier string, files []collect.ColFile) string {
	var newest int64
	for _, f := range files {
		newest = max(newest, int64(f.Mtime*1e9))
	}
	raw := fmt.Sprintf("%d|%s|%d|%d|%s|%d|%d", detcAlgoVersion, runtime, days, maxSessions, tier, newest, len(files))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])[:24]
}

// detcReadCacheFile is json.loads(path.read_text(encoding="utf-8")); ok=false
// where Python raises OSError or ValueError.
func detcReadCacheFile(path string) (any, bool) {
	b, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(b) {
		return nil, false
	}
	v, jerr := pyx.JsonLoads(string(b))
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("deterministic-candidates cache: json.loads cannot be reproduced")
	}
	return v, jerr == nil
}

// detcCacheLoad is cache_load(cache_dir, key, now); nil is None.
func detcCacheLoad(dir, key string, now float64) pyx.JsonObj {
	v, ok := detcReadCacheFile(filepath.Join(dir, detcCacheName))
	if !ok {
		return nil
	}
	data, ok := v.(pyx.JsonObj)
	if !ok {
		return nil // AttributeError
	}
	entries, ok := pyx.PtQGet(data, "entries", pyx.JsonObj{}).(pyx.JsonObj)
	if !ok {
		return nil // AttributeError
	}
	entry, ok := pyx.PtQGet(entries, key, nil).(pyx.JsonObj)
	if !ok {
		return nil
	}
	result, ok := pyx.PtQGet(entry, "result", nil).(pyx.JsonObj)
	if !ok {
		return nil
	}
	if pyx.PtQTruthy(pyx.PtQGet(result, "partial", nil)) {
		saved, st := pyx.FloatAny(detcOr(pyx.PtQGet(entry, "saved_at", nil), int64(0)))
		if st != pyx.FloatOK || now-saved > detcPartialCacheTTLS {
			return nil
		}
	}
	return result
}

// detcTypeName is type(v).__name__ for a decoded JSON value.
func detcTypeName(v any) string {
	switch x := v.(type) {
	case nil:
		return "NoneType"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case pyx.JsonObj:
		return "dict"
	case json.Number:
		if pyx.NumberIsInt(x) {
			return "int"
		}
		return "float"
	case float64:
		return "float"
	case int64, int:
		return "int"
	}
	pyx.PtQFail("deterministic-candidates cache: value of an unexpected type")
	return ""
}

// detcCacheStore is cache_store(cache_dir, key, result, now) (its bool is
// unused). The error is the detcExc it lets escape.
func detcCacheStore(dir, key string, result pyx.JsonObj, now float64) error {
	if os.MkdirAll(dir, 0o777) != nil {
		return nil
	}
	path := filepath.Join(dir, detcCacheName)
	var entries pyx.JsonObj
	if v, ok := detcReadCacheFile(path); ok {
		if d, isDict := v.(pyx.JsonObj); isDict {
			entries, _ = pyx.PtQGet(d, "entries", nil).(pyx.JsonObj)
		}
	}
	if entries == nil {
		entries = pyx.JsonObj{}
	}
	entries = quality.JsonObjSet(entries, key, pyx.JsonObj{{K: "saved_at", V: now}, {K: "result", V: result}})
	if len(entries) > detcCacheMaxEntries {
		type aged struct {
			k string
			t float64
		}
		ages := make([]aged, 0, len(entries))
		for _, kv := range entries {
			d, ok := kv.V.(pyx.JsonObj)
			if !ok { // entries[k].get: AttributeError, which cache_store does not catch
				return detcExc{"AttributeError", "'" + detcTypeName(kv.V) + "' object has no attribute 'get'"}
			}
			t, st := pyx.FloatAny(detcOr(pyx.PtQGet(d, "saved_at", nil), int64(0)))
			if st != pyx.FloatOK {
				return nil // TypeError / ValueError: return False
			}
			if t != t {
				pyx.PtQFail("deterministic-candidates cache: NaN saved_at")
			}
			ages = append(ages, aged{kv.K, t})
		}
		sort.SliceStable(ages, func(a, b int) bool { return ages[a].t < ages[b].t })
		drop := map[string]bool{}
		for _, a := range ages[:len(entries)-detcCacheMaxEntries] {
			drop[a.k] = true
		}
		kept := pyx.JsonObj{}
		for _, kv := range entries {
			if !drop[kv.K] {
				kept = append(kept, kv)
			}
		}
		entries = kept
	}
	_ = platform.WriteStringAtomic(path, pyx.JsonDumps(pyx.JsonObj{{K: "entries", V: entries}}, true, false), 0o666)
	return nil
}
