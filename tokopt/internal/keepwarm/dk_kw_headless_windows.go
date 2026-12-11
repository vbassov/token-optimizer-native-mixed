//go:build windows

package keepwarm

// dk_kw_headless_windows.go: `keepwarm-decide headless`, the port of
// keepwarm_safety.desktop_headless_main with fire_headless, _run_ping,
// _headless_decision / _cache_age, _track_proven_ping, same_pause,
// session_ended, keepwarm_rearm.publish_exclusive and cache_policy.
// _keepwarm_resolve_claude_bin / _keepwarm_extract_cwd /
// _keepwarm_cwd_is_contained / _keepwarm_valid_arg.
//
// The headless path spends real money: it runs `claude --resume <sid>
// --fork-session -p ...` once. Every hand-off (pyx.PtQFail) is settled before the
// latch is published; after that, a value this port cannot judge takes the
// conservative branch (the session counts as changed, a proven ping is not
// re-armed, an unreadable ping result counts as unproved).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dkKwStdinChars   = 8193 // sys.stdin.read(8193)
	dkKwPingTimeout  = 180  // _KEEPWARM_PING_TIMEOUT_SECONDS
	dkKwPingBudget   = 0.10 // _KEEPWARM_PING_BUDGET_USD
	dkKwPingPrompt   = "Reply with exactly: ok"
	dkKwPingSettings = `{"disableAllHooks": true, "permissions": {"ask": ["*"]}}`
	dkKwStatusChunk  = 1 << 20  // _STATUS_BAR_TAIL_CHUNK
	dkKwStatusMax    = 16 << 20 // _STATUS_BAR_TAIL_MAX_BYTES
)

var (
	dkKwArgRe  = pyx.LazyPy(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,127}$`, 0) // _KEEPWARM_ARG_RE
	dkKwRateRe = pyx.LazyPy(`\b(?:rate[ _-]limit(?:ed|[ _-]error)?|(?:http|api error:?)\s+429|too many requests)\b`, pyx.ReI)
)

func dkKwFail(reason string) pyx.JsonObj {
	return pyx.JsonObj{{K: "fired", V: false}, {K: "reason", V: reason}}
}

// dkKwOSFamily: the class is an OSError (or a subclass).
func dkKwOSFamily(class string) bool {
	switch class {
	case "OSError", "FileNotFoundError", "PermissionError", "FileExistsError", "NotADirectoryError",
		"IsADirectoryError", "TimeoutError":
		return true
	}
	return false
}

// DkKwCaught is desktop_headless_main's `except (OSError, ValueError,
// TypeError, KeyError)`.
func DkKwCaught(class string) bool {
	switch class {
	case "ValueError", "UnicodeDecodeError", "JSONDecodeError", "TypeError", "KeyError":
		return true
	}
	return dkKwOSFamily(class)
}

// dkKwSafeBool runs f once spending may be under way: a value this port
// cannot judge gives def instead of a hand-off. Python exceptions pass.
func dkKwSafeBool(f func() bool, def bool) bool { return dkKwSafe(f, def) }

func dkKwSafeStr(f func() string, def string) string { return dkKwSafe(f, def) }

func dkKwSafe[T any](f func() T, def T) T {
	if v, err := platform.SkipValue(f); err == nil {
		return v
	}
	return def
}

// ---- desktop_headless_main -------------------------------------------------------

// kwHeadlessMain is desktop_headless_main(facade, args): the JSON line to
// print (the exit code is 0).
func (c *DkModCtx) kwHeadlessMain(args []string) string {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4*dkKwStdinChars+4))
	if err != nil {
		pyx.PtQFail("stdin read error")
	}
	if !utf8.Valid(raw) {
		pyx.PtQFail("stdin bytes that are not UTF-8") // decoded with surrogateescape: not reproduced
	}
	text := DkModHead(DkModUniversal(string(raw)), dkKwStdinChars)
	return pyx.JsonDumps(c.kwHeadless(text, args), true, false) + "\n"
}

func (c *DkModCtx) kwHeadless(text string, args []string) (res pyx.JsonObj) {
	if dkModTryIf(func() { res = c.kwHeadlessRun(text, args) }, DkKwCaught) != "" {
		return dkKwFail("snapshot-unavailable")
	}
	return res
}

// kwHeadlessRun is desktop_headless_main's try block.
func (c *DkModCtx) kwHeadlessRun(text string, args []string) pyx.JsonObj {
	ev, jerr := pyx.JsonLoads(text)
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("stdin JSON this port cannot judge")
	}
	if jerr != nil {
		DkModRaise("JSONDecodeError")
	}
	v := dkKwParseArgs(args)
	sid := v.session
	now := platform.PtNow()
	event, isD := ev.(pyx.JsonObj)
	if !isD {
		DkModRaise("TypeError") // event['transcript_path'] on a non-dict
	}
	tp, isS := DkKwGet(event, "transcript_path").(string)
	if !isS {
		DkModRaise("TypeError") // Path(non-str)
	}
	if dkKwUNCTranscript(tp) {
		// resolve(strict=True) of \\server\share\... raises OSError or gives a
		// network path, whose parents never include the local projects dir:
		// ValueError either way (a symlink loop's RuntimeError hands off).
		if _, err := MtMRFinalPath(strings.ReplaceAll(tp, "/", `\`)); errors.Is(err, syscall.Errno(1921)) {
			pyx.PtQFail("resolve() of a UNC path in a symlink loop")
		}
		if projects := dkKwResolveStrict(filepath.Join(c.E.ClaudeDir, "projects")); strings.HasPrefix(projects, `\\`) {
			pyx.PtQFail("projects directory on a network path")
		}
		DkModRaise("ValueError") // unexpected transcript path
	}
	path := dkKwResolveStrict(tp)
	projects := dkKwResolveStrict(filepath.Join(c.E.ClaudeDir, "projects"))
	lp, lproj := settings.SsStructLower(path), strings.TrimSuffix(settings.SsStructLower(projects), `\`)+`\`
	if !strings.HasPrefix(lp, lproj) || len(lp) <= len(lproj) {
		DkModRaise("ValueError") // unexpected transcript path
	}
	snap := c.Snapshot(DkModSet(append(pyx.JsonObj(nil), event...), "auto", true), sid)
	if !DkModStrIs(pyx.PtQGet(snap, "model", nil), v.model) || !pyx.PtQTruthy(pyx.PtQGet(snap, "last_turn", nil)) {
		DkModRaise("ValueError") // stale model or transcript
	}
	size, mtime := DkKwGet(snap, "byte_size"), DkKwGet(snap, "mtime")
	var record pyx.JsonObj
	arms := c.LoadArms()
	for i := len(arms) - 1; i >= 0; i-- {
		r := arms[i]
		if DkModEq(pyx.PtQGet(r, "session_id", nil), sid) && DkModEq(pyx.PtQGet(r, "byte_size", nil), size) &&
			DkModEq(pyx.PtQGet(r, "transcript_mtime", nil), mtime) {
			record = r
			break
		}
	}
	if record == nil {
		record = pyx.JsonObj{{K: "session_id", V: sid}, {K: "ts", V: now}, {K: "owner", V: nil}, {K: "byte_size", V: size}, {K: "transcript_mtime", V: mtime},
			{K: "transcript_path", V: DkKwGet(snap, "path")}, {K: "prefix_proxy", V: DkKwGet(snap, "prefix")},
			{K: "model", V: DkKwGet(snap, "model")}, {K: "ttl_kind", V: DkKwGet(snap, "ttl")}, {K: "last_turn_ts", V: DkKwGet(snap, "last_turn")}}
	}
	live := func() bool {
		if !DkModStillUsable(snap) {
			return false
		}
		st, err := os.Stat(path)
		if err != nil {
			DkModRaiseOS(err, true)
		}
		if !DkModEq(st.Size(), size) {
			return false
		}
		return !c.kwEndedSince(sid, DkKwGet(record, "ts"))
	}
	return c.kwFireHeadless(record, live, v.five, v.week)
}

// dkKwUNCTranscript reports whether p is a UNC path (`\\server\share...`,
// not a device path) without a NUL.
func dkKwUNCTranscript(p string) bool {
	q := strings.ReplaceAll(p, "/", `\`)
	if !strings.HasPrefix(q, `\\`) || strings.ContainsRune(q, 0) {
		return false
	}
	_, _, ok := MtUNCDrive(q)
	return ok
}

// dkKwResolveStrict is str(Path(p).resolve(strict=True)) for a local path:
// ntpath.realpath folds "." and ".." lexically (normpath), joins a relative
// path to os.getcwd() (a rooted one to its drive, `C:x` to cwd when cwd is on
// C:), then opens the result. UNC and device paths, a path relative to
// another drive's cwd and a UNC cwd hand off.
func dkKwResolveStrict(p string) string {
	if strings.ContainsRune(p, 0) {
		DkModRaise("ValueError")
	}
	q := strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(q, `\\`) {
		pyx.PtQFail("resolve() of a UNC or device path")
	}
	if !filepath.IsAbs(q) {
		cwd, err := os.Getwd()
		if err != nil || len(cwd) < 3 || cwd[1] != ':' || cwd[2] != '\\' {
			pyx.PtQFail("resolve() of a relative path without a local cwd")
		}
		switch {
		case strings.HasPrefix(q, `\`):
			q = cwd[:2] + q
		case len(q) >= 2 && q[1] == ':':
			if !strings.EqualFold(q[:2], cwd[:2]) {
				pyx.PtQFail("resolve() relative to another drive's cwd")
			}
			q = q[:2] + `\` + cwd[3:] + `\` + q[2:] // ntpath.join keeps the argument's drive
		default:
			q = cwd + `\` + q
		}
	}
	q = filepath.Clean(q)
	if _, err := os.Stat(q); err != nil {
		DkModRaiseOS(err, true)
	}
	r, ok := platform.ResolveExisting(q)
	if !ok {
		pyx.PtQFail("resolve() this port cannot reproduce")
	}
	return r
}

// ---- fire_headless ---------------------------------------------------------------

// dkKwValidArg is _keepwarm_valid_arg(value).
func dkKwValidArg(v any) bool {
	s, ok := v.(string)
	return ok && pyx.ReMatch(dkKwArgRe(), s) != nil
}

// kwFireHeadless is fire_headless(facade, record, now=..., live=live,
// meters=(five, week)).
func (c *DkModCtx) kwFireHeadless(record pyx.JsonObj, live func() bool, five, week any) pyx.JsonObj {
	sidV, modelV := DkKwGet(record, "session_id"), DkKwGet(record, "model")
	ctxV := DkKwGet(record, "prefix_proxy")
	if !dkKwValidArg(sidV) || !dkKwValidArg(modelV) {
		return dkKwFail("bad-record")
	}
	sid, model := sidV.(string), modelV.(string)
	binary := c.kwResolveClaudeBin()
	cwd := c.kwExtractCwd(DkKwGet(record, "transcript_path"))
	if binary == "" || cwd == "" {
		return dkKwFail("launch-unavailable")
	}
	latch := c.KwLatchPath()
	var (
		now      float64
		actionID string
		fallback float64
		common   pyx.JsonObj
		command  []string
	)
	if res := func() pyx.JsonObj {
		w := c.WriterLock()
		defer w.Close()
		if !w.Ok {
			if w.none {
				return dkKwFail("accounting-unavailable")
			}
			return dkKwFail("ledger-locked")
		}
		now = platform.PtNow()
		rows, reason := c.ReadLedgerStrict()
		if reason != "" {
			return dkKwFail(reason)
		}
		d := c.KwHeadlessDecision(record, now, five, week, rows)
		if !DkModStrIs(pyx.PtQGet(d, "action", nil), "ping") {
			return dkKwFail(pyx.PtQGet(d, "reason", "").(string))
		}
		if DkModPendingAttempt(rows, sid, now) {
			return dkKwFail("attempt-in-progress")
		}
		if !live() {
			return dkKwFail("session-changed")
		}
		actionID = "headless-" + platform.PtTokenHex(16)
		pauseKey := DkModPauseKey(sid, DkKwGet(record, "ts"))
		ctx, isInt := DkModPyInt(ctxV)
		if !isInt {
			pyx.PtQFail("a ping context that is not an int")
		}
		fallback = c.Cost(model, 1000, 0, 0, ctx, ctx, 0)
		if fallback <= 0 {
			return dkKwFail("unpriced")
		}
		common = pyx.JsonObj{{K: "source", V: "keepwarm-headless"}, {K: "action", V: "warm"}, {K: "auto", V: true}, {K: "session_id", V: sid},
			{K: "action_id", V: actionID}, {K: "attempt_key", V: actionID}, {K: "pause_key", V: pauseKey}, {K: "model", V: model},
			{K: "prefix_proxy", V: ctxV}}
		budget := dkKwPingBudget
		if p := float64(2 * pyx.PtQGet(d, "ping_cost_usd", 0.0).(float64)); p > budget {
			budget = p
		}
		command = []string{binary, "--resume", sid, "--fork-session", "-p", dkKwPingPrompt,
			"--no-session-persistence", "--model", model, "--max-budget-usd", pyx.FloatStr(budget),
			"--output-format", "json", "--max-turns", "1", "--permission-mode", "default",
			"--permission-prompts", "none", "--settings", dkKwPingSettings, "--strict-mcp-config",
			"--mcp-config", `{"mcpServers":{}}`}
		c.LoadArms() // _track_proven_ping reads it after the ping: settle its hand-offs now
		if err := dkKwPublishExclusive(latch, "pending "+actionID+" "+strconv.Itoa(os.Getpid())); err != nil {
			if cls, _ := dkModOSClass(err); cls == "FileExistsError" {
				if r := dkKwSafeStr(c.kwLatchReason, ""); r != "" {
					return dkKwFail(r)
				}
				return dkKwFail("headless-busy")
			}
			return dkKwFail("accounting-unavailable")
		}
		return c.kwReserve(w, latch, common, now, fallback, live)
	}(); res != nil {
		return res
	}
	outcome := c.kwRunPing(command, cwd, c.kwChildEnv(binary), ctxV, fallback)
	recorded := false
	func() {
		defer c.kwSettleLatch(latch, actionID, outcome)
		for range 2 {
			if c.kwRecord(common, outcome, now) {
				recorded = true
				break
			}
		}
		if recorded && pyx.PtQGet(outcome, "proof", nil) == true {
			_ = platform.CatchSkip(func() { c.kwTrackProvenPing(record, now) })
		}
	}()
	if !recorded {
		outcome = DkModSet(outcome, "reason", "ledger-locked")
	}
	return append(pyx.JsonObj{{K: "fired", V: true}}, outcome...)
}

// kwReserve appends the firing row under the held writer lock, then cancels
// it when the preference or the session changed (fire_headless's try block).
func (c *DkModCtx) kwReserve(w *dkModWriter, latch string, common pyx.JsonObj, now, fallback float64, live func() bool) (res pyx.JsonObj) {
	if dkModTryIf(func() { res = c.kwReserveRows(w, latch, common, now, fallback, live) }, dkKwOSFamily) != "" {
		// except OSError: drop the latch (it may be gone already), no spend
		if err := os.Remove(latch); err != nil && !errors.Is(err, fs.ErrNotExist) {
			DkModRaiseOS(err, true)
		}
		return dkKwFail("accounting-unavailable")
	}
	return res
}

// kwReserveRows is kwReserve's try block.
func (c *DkModCtx) kwReserveRows(w *dkModWriter, latch string, common pyx.JsonObj, now, fallback float64, live func() bool) pyx.JsonObj {
	row := append(append(pyx.JsonObj(nil), common...), pyx.JsonKV{K: "status", V: "firing"}, pyx.JsonKV{K: "ts", V: now}, pyx.JsonKV{K: "est_cost_usd", V: fallback})
	DkModAppend(c.LedgerPath(), row)
	w.VerifySpend()
	reason := "session-changed"
	if dkKwSafeBool(live, false) {
		reason = dkKwSafeStr(c.kwPreferenceDisabled, "settings-disabled")
	}
	if reason != "" {
		DkModAppend(c.LedgerPath(), append(append(pyx.JsonObj(nil), common...), pyx.JsonKV{K: "status", V: "cancelled"}, pyx.JsonKV{K: "ts", V: now}))
		if err := os.Remove(latch); err != nil {
			DkModRaiseOS(err, true)
		}
		return dkKwFail(reason)
	}
	return nil
}

// kwRecord is one pass of the recording loop: false when the lock is not held.
func (c *DkModCtx) kwRecord(common, outcome pyx.JsonObj, now float64) bool {
	var w *dkModWriter
	if !dkKwSafeBool(func() bool { w = c.WriterLock(); return true }, false) {
		return false
	}
	defer w.Close()
	if !w.Ok {
		return false
	}
	row := append(append(pyx.JsonObj(nil), common...), outcome...)
	DkModAppend(c.LedgerPath(), append(row, pyx.JsonKV{K: "ts", V: max(now, platform.PtNow())}))
	return true
}

// kwSettleLatch is fire_headless's finally: a proven, timed-out or
// rate-limited ping clears the pending latch, anything else marks it failed.
func (c *DkModCtx) kwSettleLatch(latch, actionID string, outcome pyx.JsonObj) {
	reason, _ := pyx.PtQGet(outcome, "reason", "").(string)
	if pyx.PtQGet(outcome, "proof", nil) == true || reason == "timeout" || reason == "rate-limited" {
		if err := os.Remove(latch); err != nil && !errors.Is(err, fs.ErrNotExist) {
			DkModRaiseOS(err, true)
		}
		return
	}
	f, err := os.OpenFile(latch, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		DkModRaiseOS(err, true)
	}
	_, werr := f.WriteString("failed " + actionID)
	if cerr := f.Close(); werr != nil || cerr != nil {
		DkModRaise("OSError")
	}
}

// kwHeadlessDecision is _headless_decision(facade, record, now, env, meters, rows).
func (c *DkModCtx) KwHeadlessDecision(record pyx.JsonObj, now float64, five, week any, rows []pyx.JsonObj) pyx.JsonObj {
	last := DkKwGet(record, "last_turn_ts")
	sinceTurn := now - dkKwArith(last)
	sid := DkKwGet(record, "session_id")
	found, best := false, 0.0
	for _, r := range rows {
		if !DkModEq(pyx.PtQGet(r, "session_id", nil), sid) || !DkModStrIs(pyx.PtQGet(r, "action", nil), "warm") ||
			!DkModStrIs(pyx.PtQGet(r, "status", nil), "ok") || pyx.PtQGet(r, "proof", nil) == false {
			continue
		}
		ts := DkModFloat(DkKwGet(r, "ts"))
		if !dkKwLE(last, ts) || !(ts <= now) {
			continue
		}
		if !found || ts > best {
			found, best = true, ts
		}
	}
	lastPing := best
	if !found {
		lastPing = dkKwArith(last)
	}
	sinceCache := now - lastPing
	if sinceCache < float64(dkKwBuckets[0]) {
		return pyx.JsonObj{{K: "action", V: "stop"}, {K: "reason", V: "not-due"}}
	}
	if sinceCache >= DkKwLifetime-15 {
		return pyx.JsonObj{{K: "action", V: "stop"}, {K: "reason", V: "cache-expired"}}
	}
	ctx := DkKwGet(record, "prefix_proxy")
	model := DkKwGet(record, "model")
	var lifetime int64
	if DkModStrIs(DkKwGet(record, "ttl_kind"), "1h") {
		lifetime = DkKwLifetime
	}
	return c.KwDecide(DkKwIn{Sid: sid, Ctx: ctx, Idle: sinceTurn, Model: model, Lifetime: lifetime, Five: five,
		Week: week, Now: now, Headless: true, Rows: rows, HaveRows: true})
}

// ---- launch -----------------------------------------------------------------------

// kwResolveClaudeBin is _keepwarm_resolve_claude_bin() ("" = None).
func (c *DkModCtx) kwResolveClaudeBin() string {
	if p, ok := SsMisc2WhichPath(&settings.SsCtx{Env: c.E.Env}, "claude"); ok {
		return p
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.PtQFail("Path.home() this port does not resolve")
	}
	cands := []string{filepath.Join(home, ".claude", "local", "claude"), `\opt\homebrew\bin\claude`,
		`\usr\local\bin\claude`, filepath.Join(home, ".local", "bin", "claude")}
	own := filepath.Join(c.E.ClaudeDir, "local", "claude")
	in := false
	for _, p := range cands {
		if strings.EqualFold(filepath.Clean(p), filepath.Clean(own)) { // WindowsPath ==
			in = true
		}
	}
	if !in {
		cands = append(cands[:1], append([]string{own}, cands[1:]...)...)
	}
	for _, p := range cands {
		if platform.IsFileFollow(p) { // os.access(X_OK) is True for any existing file on Windows
			return p
		}
	}
	return ""
}

// kwExtractCwd is _keepwarm_extract_cwd(transcript_path) ("" = None).
func (c *DkModCtx) kwExtractCwd(tpV any) string {
	tp, ok := tpV.(string)
	if !ok {
		pyx.PtQFail("transcript_path of an unusual type")
	}
	data, err := os.ReadFile(tp)
	if err != nil {
		return ""
	}
	// open(..., encoding="utf-8", errors="replace"): one U+FFFD per maximal
	// ill-formed subpart, as CPython replaces them.
	lines := DkModTextLines(MtDecodeReplace(data))
	for i := len(lines) - 1; i >= 0; i-- {
		line := pyx.StripSpace(lines[i])
		if line == "" {
			continue
		}
		v, jerr := pyx.JsonLoads(line)
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("transcript JSON this port cannot judge")
		}
		rec, isD := v.(pyx.JsonObj)
		if jerr != nil || !isD {
			continue
		}
		cwd, isS := pyx.PtQGet(rec, "cwd", nil).(string)
		if !isS || pyx.StripSpace(cwd) == "" {
			continue
		}
		for _, part := range strings.FieldsFunc(cwd, func(r rune) bool { return r == '\\' || r == '/' }) {
			if part == ".." {
				return ""
			}
		}
		if strings.ContainsRune(cwd, 0) {
			DkModRaise("ValueError") // realpath: embedded null character (not caught there)
		}
		resolved := platform.ResolveLoose(cwd)
		if !platform.IsDirFollow(resolved) || !c.kwCwdContained(resolved) {
			return ""
		}
		return resolved
	}
	return ""
}

// kwCwdContained is _keepwarm_cwd_is_contained(resolved).
func (c *DkModCtx) kwCwdContained(resolved string) bool {
	rp := platform.ResolveLoose(resolved)
	home, ok := platform.UserHome()
	if !ok {
		pyx.PtQFail("Path.home() this port does not resolve")
	}
	roots := []string{platform.ResolveLoose(home)}
	if v, _ := c.Env("TMPDIR"); v != "" {
		roots = append(roots, platform.ResolveLoose(v))
	}
	for _, base := range []string{`\tmp`, `\private\tmp`, `\private\var\folders`, `\var\folders`} {
		roots = append(roots, platform.ResolveLoose(base))
	}
	for _, root := range roots {
		if root != "" && (rp == root || strings.HasPrefix(rp, root+`\`)) {
			return true
		}
	}
	return false
}

// dkKwNtDirname is ntpath.dirname(p).
func dkKwNtDirname(p string) string {
	d := ""
	if len(p) >= 2 && p[1] == ':' {
		d, p = p[:2], p[2:]
	}
	i := len(p)
	for i > 0 && p[i-1] != '\\' && p[i-1] != '/' {
		i--
	}
	head := p[:i]
	if t := strings.TrimRight(head, `\/`); t != "" {
		head = t
	}
	return d + head
}

// kwChildEnv is the ping's environment: dict(os.environ) (uppercase keys)
// without CLAUDECODE, with the ping marker and the binary's folder first on PATH.
func (c *DkModCtx) kwChildEnv(binary string) []string {
	var keys []string
	vals := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue // the "=C:" drive entries are not in os.environ
		}
		k = strings.ToUpper(k)
		if _, has := vals[k]; !has {
			keys = append(keys, k)
		}
		vals[k] = v
	}
	set := func(k, v string) {
		if _, has := vals[k]; !has {
			keys = append(keys, k)
		}
		vals[k] = v
	}
	delete(vals, "CLAUDECODE")
	set("TOKEN_OPTIMIZER_KEEPWARM_PING", "1")
	path, has := vals["PATH"]
	if !has {
		path = `.;C:\bin` // os.defpath
	}
	set("PATH", dkKwNtDirname(binary)+";"+path)
	var env []string
	for _, k := range keys {
		if v, has := vals[k]; has {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// dkKwPublishExclusive is keepwarm_rearm.publish_exclusive(path, content).
func dkKwPublishExclusive(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".keepwarm-publish-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() {
		for range 3 { // LeaseLock._retry_sharing_violation(unlink, attempts=3)
			err := os.Remove(name)
			var en syscall.Errno
			if err == nil || !errors.As(err, &en) || en != 32 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, werr := tmp.WriteString(content)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Link(name, path)
}

// ---- _run_ping ------------------------------------------------------------------

// dkKwExec is subprocess.run(command, cwd=cwd, env=env, timeout=..., stdin=DEVNULL,
// capture_output=True): CreateProcess with list2cmdline, the child killed on
// timeout (ErrSsMisc2Timeout).
func (c *DkModCtx) dkKwExec(argv []string, cwd string, env []string, timeout time.Duration) (SsMisc2Result, error) {
	prog, ok := SsMisc2CreateProcessPath(&settings.SsCtx{Env: c.E.Env}, argv[0])
	if !ok {
		return SsMisc2Result{}, fs.ErrNotExist
	}
	abs, err := filepath.Abs(prog)
	if err != nil {
		return SsMisc2Result{}, err
	}
	var so, se bytes.Buffer
	cmd := &exec.Cmd{Path: abs, Args: argv, Dir: cwd, Env: env, Stdout: &so, Stderr: &se,
		SysProcAttr: &syscall.SysProcAttr{CmdLine: settings.SsHHealList2Cmdline(argv...)}}
	if err := cmd.Start(); err != nil {
		return SsMisc2Result{}, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		rc := -1
		if cmd.ProcessState != nil {
			rc = cmd.ProcessState.ExitCode()
		}
		return SsMisc2Result{Stdout: so.Bytes(), Stderr: se.Bytes(), Rc: rc}, nil
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done // communicate() after kill
		return SsMisc2Result{}, ErrSsMisc2Timeout
	}
}

// dkKwDecodeReplace is bytes.decode('utf-8', errors='replace') (one U+FFFD
// per maximal invalid subpart) with universal newlines.
func dkKwDecodeReplace(b []byte) string {
	if utf8.Valid(b) {
		return DkModUniversal(string(b))
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r != utf8.RuneError || size > 1 {
			sb.WriteRune(r)
			b = b[size:]
			continue
		}
		sb.WriteRune(utf8.RuneError)
		b = b[dkKwInvalidLen(b):]
	}
	return DkModUniversal(sb.String())
}

// dkKwInvalidLen is the length of the maximal invalid UTF-8 subpart at b[0].
func dkKwInvalidLen(b []byte) int {
	lo, hi := byte(0x80), byte(0xBF)
	var n int
	switch c := b[0]; {
	case c >= 0xC2 && c <= 0xDF:
		n = 2
	case c == 0xE0:
		n, lo = 3, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		n = 3
	case c == 0xED:
		n, hi = 3, 0x9F
	case c == 0xF0:
		n, lo = 4, 0x90
	case c >= 0xF1 && c <= 0xF3:
		n = 4
	case c == 0xF4:
		n, hi = 4, 0x8F
	default:
		return 1
	}
	i := 1
	for ; i < n && i < len(b); i++ {
		x := b[i]
		if i == 1 && (x < lo || x > hi) || i > 1 && (x < 0x80 || x > 0xBF) {
			break
		}
	}
	return i
}

// dkKwBigInt is v when type(v) is int (bool excluded), exactly.
func dkKwBigInt(v any) (*big.Int, bool) {
	switch x := v.(type) {
	case int64:
		return big.NewInt(x), true
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return nil, false
		}
		n, ok := new(big.Int).SetString(string(x), 10)
		return n, ok
	}
	return nil, false
}

// dkKwProofOK is keepwarm_auto.proof_ok(usage, context_tokens), exact for any int.
func dkKwProofOK(usage, ctxV any) bool {
	u, isD := usage.(pyx.JsonObj)
	ctx, okC := dkKwBigInt(ctxV)
	if !isD || !okC || ctx.Sign() <= 0 {
		return false
	}
	read, okR := dkKwBigInt(pyx.PtQGet(u, "cache_read_input_tokens", nil))
	write, okW := dkKwBigInt(pyx.PtQGet(u, "cache_creation_input_tokens", nil))
	if !okR || !okW || write.Sign() < 0 {
		return false
	}
	mul := func(k int64, x *big.Int) *big.Int { return new(big.Int).Mul(big.NewInt(k), x) }
	return mul(100, read).Cmp(mul(90, ctx)) >= 0 && mul(100, write).Cmp(mul(5, ctx)) <= 0
}

// kwRunPing is _run_ping(facade, None, command, cwd, env, context, fallback_cost).
func (c *DkModCtx) kwRunPing(command []string, cwd string, env []string, ctxV any, fallback float64) pyx.JsonObj {
	row := pyx.JsonObj{{K: "status", V: "error"}, {K: "reason", V: "unproved-cache-read"}, {K: "proof", V: false}, {K: "cost_usd", V: fallback}}
	res, err := c.dkKwExec(command, cwd, env, dkKwPingTimeout*time.Second)
	if err == ErrSsMisc2Timeout {
		return DkModSet(DkModSet(row, "status", "timeout"), "reason", "timeout")
	}
	if err != nil {
		return row // OSError: the row stays as it is
	}
	data := pyx.JsonObj{}
	if v, jerr := pyx.JsonLoads(dkKwDecodeReplace(res.Stdout)); jerr == nil {
		if o, isD := v.(pyx.JsonObj); isD {
			data = o
		}
	} // pyx.ErrPyJSONUnsure reads as {} too: an unproved ping (fail closed)
	switch x := pyx.PtQGet(data, "total_cost_usd", nil).(type) {
	case float64:
		if DkModFinite64(x) && x > 0 {
			row = DkModSet(row, "cost_usd", x)
		}
	case json.Number:
		if !pyx.NumberIsInt(x) {
			if f := pyx.FloatOf(x); DkModFinite64(f) && f > 0 {
				row = DkModSet(row, "cost_usd", x)
			}
			break
		}
		if n, ok := new(big.Int).SetString(string(x), 10); ok {
			if f, _ := new(big.Float).SetInt(n).Float64(); math.IsInf(f, 0) {
				DkModRaise("OverflowError") // math.isfinite(int): not caught by _run_ping
			}
			if n.Sign() > 0 {
				row = DkModSet(row, "cost_usd", x)
			}
		}
	}
	usage := pyx.PtQGet(data, "usage", nil)
	isErr := pyx.PtQGet(data, "is_error", nil) == true
	proof := res.Rc == 0 && !isErr && dkKwProofOK(usage, ctxV)
	row = DkModSet(row, "proof", proof)
	if proof {
		u := usage.(pyx.JsonObj)
		row = DkModSet(DkModSet(row, "status", "ok"), "reason", "proved")
		return append(row, pyx.JsonKV{K: "cache_read", V: pyx.PtQGet(u, "cache_read_input_tokens", nil)},
			pyx.JsonKV{K: "cache_write", V: pyx.PtQGet(u, "cache_creation_input_tokens", nil)})
	}
	if res.Rc == 0 && !isErr {
		return row
	}
	if u, isD := usage.(pyx.JsonObj); isD {
		for _, k := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
			if n, isInt := dkKwBigInt(pyx.PtQGet(u, k, nil)); isInt && n.Sign() > 0 {
				return row // the cache was used: not a rate limit
			}
		}
	}
	fields := []any{pyx.PtQGet(data, "errors", nil), pyx.PtQGet(data, "result", nil), pyx.PtQGet(data, "error", nil),
		dkKwDecodeReplace(res.Stderr)}
	for _, f := range fields {
		if pyx.ReSearch(dkKwRateRe(), DkModHead(dkKwPyStr(f), 4096)) != nil {
			return DkModSet(row, "reason", "rate-limited")
		}
	}
	return row
}

// dkKwPyStr is str(v) for a decoded JSON value.
func dkKwPyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return dkKwRepr(v)
}

// dkKwRepr is repr(v) for a decoded JSON value (printability judged with
// unicode.IsPrint).
func dkKwRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case string:
		return dkKwReprStr(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return pyx.FloatStr(x)
	case json.Number:
		if pyx.NumberIsInt(x) {
			return pyx.IntRepr(x)
		}
		return pyx.FloatStr(pyx.FloatOf(x))
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = dkKwRepr(e)
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case pyx.JsonObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			parts[i] = dkKwReprStr(kv.K) + ": " + dkKwRepr(kv.V)
		}
		return "{" + strings.Join(parts, ", ") + "}"
	}
	return ""
}

// dkKwReprStr is repr(s).
func dkKwReprStr(s string) string {
	q := byte('\'')
	if strings.IndexByte(s, '\'') >= 0 && strings.IndexByte(s, '"') < 0 {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == rune(q) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + hex.EncodeToString([]byte{byte(r)}))
		case r < 0x80 || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			b.WriteString(`\x` + hex.EncodeToString([]byte{byte(r)}))
		case r < 0x10000:
			b.WriteString(`\u` + hex.EncodeToString([]byte{byte(r >> 8), byte(r)}))
		default:
			b.WriteString(`\U` + hex.EncodeToString([]byte{byte(r >> 24), byte(r >> 16), byte(r >> 8), byte(r)}))
		}
	}
	b.WriteByte(q)
	return b.String()
}

// ---- after a proven ping ------------------------------------------------------------

// kwTrackProvenPing is _track_proven_ping(facade, record, now).
func (c *DkModCtx) kwTrackProvenPing(record pyx.JsonObj, now float64) {
	f := c.StateLock()
	if f == nil {
		return
	}
	defer f.Close()
	arms := c.LoadArms()
	found := record
	for i := len(arms) - 1; i >= 0; i-- {
		r := arms[i]
		if dkKwSamePause(r, record) && DkModEq(DkKwGet(r, "session_id"), DkKwGet(record, "session_id")) {
			found = r
			break
		}
	}
	var fired []any
	if pf := pyx.PtQGet(found, "pings_fired", nil); pyx.PtQTruthy(pf) {
		fired = dkModSplat(pf)
	}
	row := DkModSet(append(pyx.JsonObj(nil), found...), "auto_warm", true)
	DkModAppend(c.SidecarPath(), DkModSet(row, "pings_fired", append(fired, now)))
}

// dkKwSamePause is keepwarm_safety.same_pause(existing, record).
func dkKwSamePause(existing, record pyx.JsonObj) (same bool) {
	et, hasE := pyx.JsonObjGet(existing, "terminal_turn")
	rt, hasR := pyx.JsonObjGet(record, "terminal_turn")
	if hasE && hasR {
		return DkModEq(et, rt)
	}
	// except (KeyError, TypeError, ValueError): False
	dkModTryOnly(func() {
		a := DkModFloat(DkModOr(pyx.PtQGet(existing, "transcript_mtime", nil), int64(0)))
		if !(math.Abs(a-dkKwArith(DkKwGet(record, "transcript_mtime"))) < 0.001) {
			return
		}
		same = DkModEq(DkModIntOf(DkKwGet(existing, "byte_size")), DkKwGet(record, "byte_size"))
	}, "KeyError", "TypeError", "ValueError")
	return same
}

// kwEndedSince is keepwarm_safety.ended_since(SNAPSHOT_DIR, sid, armed_at):
// session_ended(...) is not False.
func (c *DkModCtx) kwEndedSince(sid string, armedAt any) bool {
	sum := sha256.Sum256([]byte(sid))
	name := "kw2-ended-" + hex.EncodeToString(sum[:])
	markers := []string{filepath.Join(c.Snap, name), filepath.Join(c.Snap, "keepwarm-ended-"+hex.EncodeToString(sum[:]))}
	pending := filepath.Join(c.Snap, "kw2-ends")
	ents, err := os.ReadDir(pending)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true // None
	}
	for _, en := range ents {
		if strings.HasPrefix(en.Name(), name+".") {
			markers = append(markers, filepath.Join(pending, en.Name()))
		}
	}
	for _, m := range markers {
		if platform.IsSymlink(m) {
			return true
		}
		data, err := os.ReadFile(m)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return true
		}
		if !utf8.Valid(data) {
			return true // UnicodeDecodeError
		}
		stamp, valid, sure := pyx.ParseFloatStr(DkModUniversal(string(data)))
		if !sure {
			pyx.PtQFail("an end marker float() this port does not judge")
		}
		if !valid || !DkModFinite64(stamp) {
			return true
		}
		armed, st := pyx.FloatAny(armedAt)
		if st != pyx.FloatOK {
			return true
		}
		if stamp >= armed {
			return true
		}
	}
	return false
}

// ---- the snapshot's measured cache lifetime -----------------------------------------------

// kwStatusBarState is dashboard._status_bar_transcript_state(path): the
// cache lifetime and the model ("" = None).
func (c *DkModCtx) kwStatusBarState(path string) (lifetime, model string) {
	f, err := os.Open(path)
	if err != nil {
		return "", ""
	}
	defer f.Close()
	var lastTS *float64
	take := func(raw []byte) {
		raw = bytes.Trim(raw, " \t\n\r\x0b\x0c") // bytes.strip(): ASCII whitespace only
		if len(raw) == 0 || !bytes.Contains(raw, []byte(`"assistant"`)) {
			return
		}
		if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF || bytes.IndexByte(raw[:min(4, len(raw))], 0) >= 0 {
			pyx.PtQFail("json.loads(bytes) encoding detection")
		}
		if !utf8.Valid(raw) {
			for i := 0; i+1 < len(raw); i++ {
				if raw[i] == 0xED && raw[i+1] >= 0xA0 && raw[i+1] <= 0xBF {
					pyx.PtQFail("a surrogate that surrogatepass would decode")
				}
			}
			return // UnicodeDecodeError
		}
		v, jerr := pyx.JsonLoads(string(raw))
		if jerr == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("transcript JSON this port cannot judge")
		}
		rec, isD := v.(pyx.JsonObj)
		if jerr != nil || !isD || !DkModStrIs(pyx.PtQGet(rec, "type", nil), "assistant") {
			return
		}
		if pyx.PtQGet(rec, "isSidechain", nil) == true || pyx.PtQTruthy(pyx.PtQGet(rec, "agentId", nil)) {
			return
		}
		msg, isD := pyx.PtQGet(rec, "message", nil).(pyx.JsonObj)
		if !isD || DkModStrIs(pyx.PtQGet(msg, "model", nil), "<synthetic>") {
			return
		}
		if model == "" {
			if m, isS := pyx.PtQGet(msg, "model", nil).(string); isS && m != "" {
				model = m
			}
		}
		u, isD := pyx.PtQGet(msg, "usage", nil).(pyx.JsonObj)
		if !isD || len(u) == 0 {
			return
		}
		if lastTS == nil {
			lastTS = quality.KeepwarmEpoch(c.E.Env, pyx.PtQGet(rec, "timestamp", nil))
		}
		if lifetime == "" {
			kind := "unknown" // except (TypeError, ValueError, OverflowError)
			dkModTryOnly(func() { kind = DkModTTL(u) }, "TypeError", "ValueError", "OverflowError")
			if kind != "unknown" {
				lifetime = kind
			}
		}
	}
	pos, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return "", ""
	}
	var carry []byte
	scanned := int64(0)
	for pos > 0 && scanned < dkKwStatusMax {
		step := min(int64(dkKwStatusChunk), pos)
		pos -= step
		buf := make([]byte, step)
		if _, err := f.ReadAt(buf, pos); err != nil {
			return "", ""
		}
		buf = append(buf, carry...)
		scanned += step
		parts := bytes.Split(buf, []byte("\n"))
		carry = parts[0]
		for i := len(parts) - 1; i >= 1; i-- {
			take(parts[i])
			if lastTS != nil && lifetime != "" && model != "" {
				return lifetime, model
			}
		}
	}
	if pos == 0 && len(carry) > 0 {
		take(carry)
	}
	return lifetime, model
}
