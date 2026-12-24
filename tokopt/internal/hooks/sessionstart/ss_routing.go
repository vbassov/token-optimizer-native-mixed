package sessionstart

// ss_routing.go: the SessionStart "routing-default" step
// (hooks/sessionstart_runner.py _sub_routing_default ->
// _measure/routing_default.session_start) in Go.
//
// It injects the byte-stable MODEL_ROUTING block into the global instruction
// file (<CLAUDE_DIR>/CLAUDE.md, injection.inject_managed_block with the stamp
// pinned to the first-injection date), stamps routing_injected_at once and
// appends routing_intervals.jsonl (record_injection), honours
// TOKEN_OPTIMIZER_ROUTING=0 and routing_removed_at, and offers the first-run
// audit once (once-audit-offer.json). Each notice is printed as
// {"systemMessage": notice}.
//
// The step is planned read-only first (ssRoutingPlanFor) and then committed,
// so every hand-off happens before this step writes anything. The steady state
// (block current, markers set) reads two markers and CLAUDE.md and writes
// nothing (the failure-marker unlink is skipped when the file is absent).

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const RoutingInjected = "routing_injected_at"

const RoutingRemoved = "routing_removed_at"

const ssRoutingAuditOffer = "once-audit-offer.json"

const ssRoutingFailure = "routing_injection_failure"

const ssRoutingHistory = "routing_intervals.jsonl"

const ssRoutingTrimsFile = "structural_trims.jsonl" // structural_ledger.TRIMS_FILE

const ssRoutingAuditText = "[Token Optimizer] Run /token-optimizer to find and apply setup trims."

// _INJECT_NOTICE.format(name=target.name); the target is always CLAUDE.md.
const ssRoutingNotice = "[Token Optimizer] Added model-routing guidance to CLAUDE.md. Opt out: TOKEN_OPTIMIZER_ROUTING=0."

const ssRoutingOpen = "<!-- TOKEN_OPTIMIZER:MODEL_ROUTING -->"

const ssRoutingClose = "<!-- /TOKEN_OPTIMIZER:MODEL_ROUTING -->"

func init() {
	ssStepRoutingDefault = ssRoutingDefault
}

// ssRoutingDefault is _sub_routing_default.
func ssRoutingDefault(c *settings.SsCtx) {
	p := ssRoutingPlanFor(c)
	if p == nil {
		return
	}
	for _, n := range p.commit(c) {
		c.Print(pyx.Dumps(pyx.Dict{{K: "systemMessage", V: n}}, true, false))
	}
}

// ssRoutingPlan is session_start() decided read-only.
type ssRoutingPlan struct {
	snap string

	inject      bool   // _inject_once reaches inject_managed_block
	target      string // global_instruction_file
	hasInjected bool   // routing_injected_at was set
	action      string // "inserted" | "replaced" | "unchanged" ("" with failure)
	failure     string // type(exc).__name__ written to routing_injection_failure
	content     string // the new file text (LF newlines; written with eol)
	fresh       bool   // the target did not exist: created exclusively

	block  string      // the block to have in the file
	writer string      // this plugin's version ("" unknown)
	seen   os.FileInfo // the target as planned from (nil: fresh)
	data   []byte      // and its bytes
	eol    string      // the target's dominant line ending

	auditMarker bool // _maybe_offer_audit writes the marker (once)
	auditNotice bool // ... and appends the offer
}

// ssRoutingPlanFor decides the step; nil = nothing to do (PYTEST_CURRENT_TEST).
// It may hand off (pyx.Fail) but never writes.
func ssRoutingPlanFor(c *settings.SsCtx) *ssRoutingPlan {
	if os.Getenv("PYTEST_CURRENT_TEST") != "" {
		return nil
	}
	p := &ssRoutingPlan{snap: c.Snap}
	if !analytics.SsRoutingEnvDisabled() {
		p.planInject(c)
	}
	// _maybe_offer_audit (nothing the injection writes is read here, so it is
	// decided before the injection commits).
	if _, has := analytics.SsReadMarker(c.Snap, ssRoutingAuditOffer); !has {
		p.auditMarker = true
		p.auditNotice = !ssRoutingTrimsRecorded(c.Snap)
	}
	return p
}

// planInject is _inject_once up to its writes.
func (p *ssRoutingPlan) planInject(c *settings.SsCtx) {
	if _, removed := analytics.SsReadMarker(c.Snap, RoutingRemoved); removed {
		return // uninstalled on purpose; never re-add
	}
	// managed_instruction_candidates evaluates Path.cwd(): a vanished cwd
	// raises there, and session_start swallows it (no injection, no marker).
	if _, err := os.Getwd(); err != nil {
		return
	}
	p.inject = true
	p.target = filepath.Join(c.Home, "CLAUDE.md")
	injected, has := analytics.SsReadMarker(c.Snap, RoutingInjected)
	p.hasInjected = has
	if !has {
		injected = RoutingToday()
	}
	p.writer = RoutingWriter(c.Plan.Root)
	block := ssRoutingOpen + "\n" + dbcore.SsRoutingText(c.Plan.Root) + "\n" + RoutingWriterLine(p.writer) +
		"<!-- updated " + injected + "T00:00 -->\n" + ssRoutingClose
	p.planBlock(block)
}

// The managed block names the plugin version that wrote it, on a line inside
// the markers (every release finds and removes the block by the markers alone).
// A block with a newer writer is not rewritten by an older version.
var (
	ssRoutingWriterRe  = pyx.LazyRe(`(?m)^<!-- writer (\S+) -->\n`)
	ssRoutingVersionRe = pyx.LazyRe(`^[0-9A-Za-z.+-]{1,64}$`)
)

// RoutingWriter is the version of the plugin at root, "" when unknown.
func RoutingWriter(root string) string {
	f := platform.ReadJSONQuiet(filepath.Join(root, ".claude-plugin", "plugin.json"), false)
	obj, ok := f.V.(pyx.Dict)
	if f.State != platform.JsonFileOK || !ok {
		return ""
	}
	v, _ := pyx.DictGet(obj, "version")
	s, _ := v.(string)
	s = pyx.StripSpace(s)
	if !ssRoutingVersionRe().MatchString(s) {
		return ""
	}
	return s
}

// RoutingWriterLine is the writer line of a block ("" for an unknown version).
func RoutingWriterLine(version string) string {
	if version == "" {
		return ""
	}
	return "<!-- writer " + version + " -->\n"
}

// RoutingKeepWriter returns the version that wrote old when this version
// (mine) must leave that block alone: a newer one, or any one that cannot be
// ordered against an unknown mine. "" means it may be rewritten.
func RoutingKeepWriter(old, mine string) string {
	m := ssRoutingWriterRe().FindStringSubmatch(old)
	if m == nil {
		return ""
	}
	if mine == "" {
		return m[1]
	}
	theirs, ok := ssParseSemver(m[1])
	ours, okOurs := ssParseSemver(mine)
	if ok && okOurs && ssSemverGreater(theirs, ours) {
		return m[1]
	}
	return ""
}

// ssRoutingSameBody: the two blocks differ at most in who wrote them. Such a
// block is left as it is, so two versions with the same text never take turns.
func ssRoutingSameBody(a, b string) bool {
	re := ssRoutingWriterRe()
	return re.ReplaceAllString(a, "") == re.ReplaceAllString(b, "")
}

// planBlock is injection.inject_managed_block(target, "MODEL_ROUTING", body,
// timestamp=stamp) up to its write. Failures Python records as an exception
// name are recorded the same way (UnicodeDecodeError, or the OSError class
// from platform.SsMisc2PyErrName); only a home dir that is not a directory hands off.
func (p *ssRoutingPlan) planBlock(block string) {
	p.block, p.action, p.failure, p.content = block, "", "", ""
	p.fresh, p.seen, p.data, p.eol = false, nil, nil, "\r\n"
	if dir := filepath.Dir(p.target); !platform.IsDirFollow(dir) {
		if _, err := os.Stat(dir); err == nil || !os.IsNotExist(err) {
			pyx.Fail("routing_target_dir") // mkdir(exist_ok=True) raises FileExistsError / OSError
		}
		// missing: created by commit (target.parent.mkdir(parents=True))
	}
	st, err := os.Stat(p.target)
	if err != nil {
		if !os.IsNotExist(err) {
			p.failure = platform.SsMisc2PyErrName(err) // Path.exists() re-raises it: the failure marker
			return
		}
		p.fresh = true
		p.action = "inserted"
		p.content = block + "\n"
		return
	}
	if st.IsDir() {
		p.failure = "PermissionError" // open() of a directory on Windows
		return
	}
	seen, data, err := ssRoutingRead(p.target)
	if err != nil {
		p.failure = platform.SsMisc2PyErrName(err) // a locked CLAUDE.md: PermissionError
		return
	}
	if !utf8.Valid(data) {
		p.failure = "UnicodeDecodeError"
		return
	}
	p.seen, p.data, p.eol = seen, data, ssRoutingEOL(data)
	original := analytics.SsPyText(data) // a BOM stays in the text, so it is kept
	if i := strings.Index(original, ssRoutingOpen); i >= 0 {
		rest := original[i+len(ssRoutingOpen):]
		if j := strings.Index(rest, ssRoutingClose); j >= 0 {
			end := i + len(ssRoutingOpen) + j + len(ssRoutingClose)
			// old_block.strip() == block.strip(): both start with "<" and end with ">".
			if old := original[i:end]; ssRoutingSameBody(old, block) || RoutingKeepWriter(old, p.writer) != "" {
				p.action = "unchanged"
				return
			}
			p.action = "replaced"
			p.content = original[:i] + block + original[end:]
			return
		}
	}
	p.action = "inserted"
	p.content = strings.TrimRight(original, "\n") + "\n\n" + block + "\n"
}

// ssRoutingRead reads path and the identity of the file the bytes came from
// (from the open handle: os.Stat on Windows looks the file id up only later,
// which would be the replacement's).
func ssRoutingRead(path string) (os.FileInfo, []byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, nil, err
	}
	return st, data, nil
}

// ssRoutingEOL is the line ending most lines of data have; CRLF on a tie and
// for a file without any.
func ssRoutingEOL(data []byte) string {
	crlf := bytes.Count(data, []byte("\r\n"))
	if bytes.Count(data, []byte("\n"))-crlf > crlf {
		return "\n"
	}
	return "\r\n"
}

// ssRoutingBeforeWrite is a test seam between a plan and its write.
var ssRoutingBeforeWrite = func() {}

// write puts p.content in the target while the target is still what p was
// planned from, else platform.ErrReplaceTargetChanged.
func (p *ssRoutingPlan) write() error {
	ssRoutingBeforeWrite()
	text := []byte(strings.ReplaceAll(p.content, "\n", p.eol))
	if p.fresh {
		f, err := os.OpenFile(p.target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if errors.Is(err, fs.ErrExist) {
			return platform.ErrReplaceTargetChanged
		}
		if err != nil {
			return err
		}
		_, werr := f.Write(text)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return werr
	}
	tmp := platform.AtomicTempName(p.target)
	err := os.WriteFile(tmp, text, 0o666)
	if err == nil {
		err = platform.ReplaceFileIf(tmp, p.target, func() bool {
			st, data, err := ssRoutingRead(p.target)
			return err == nil && os.SameFile(st, p.seen) && bytes.Equal(data, p.data)
		})
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// commit performs the writes and returns the notices, in session_start order.
func (p *ssRoutingPlan) commit(c *settings.SsCtx) []string {
	var notices []string
	if p.inject {
		notices = p.commitInject(notices)
	}
	if p.auditMarker {
		ssWriteMarkerOnce(p.snap, ssRoutingAuditOffer, RoutingToday())
		if p.auditNotice {
			notices = append(notices, ssRoutingAuditText)
		}
	}
	return notices
}

// commitInject is the rest of _inject_once.
func (p *ssRoutingPlan) commitInject(notices []string) []string {
	if p.failure == "" && p.action != "unchanged" {
		// An OSError anywhere here is recorded by name in the failure marker
		// (_inject_once's `except Exception`).
		if err := os.MkdirAll(filepath.Dir(p.target), 0o777); err != nil {
			p.failure = platform.SsMisc2PyErrName(err)
		}
		// Another program may save the file between the plan and the write:
		// plan once more from what it saved, and after a second change leave
		// it to the next session, with no failure marker.
		for attempt := 0; p.failure == "" && p.action != "unchanged"; attempt++ {
			err := p.write()
			if errors.Is(err, platform.ErrReplaceTargetChanged) {
				if attempt > 0 {
					return notices
				}
				p.planBlock(p.block)
				continue
			}
			if err != nil {
				p.failure = platform.SsMisc2PyErrName(err)
			}
			break
		}
	}
	if p.failure != "" {
		WriteMarker(p.snap, ssRoutingFailure, p.failure)
		return notices
	}
	// _marker_path(f, FAILURE_MARKER).unlink(missing_ok=True); OSError ignored
	// (a directory there raises, it is never removed).
	failure := filepath.Join(p.snap, ssRoutingFailure)
	if st, err := os.Lstat(failure); err == nil && !st.IsDir() {
		_ = os.Remove(failure)
	}
	if !p.hasInjected && !RoutingRecordInjection(p.snap) {
		return notices // record_injection raised: session_start swallows it, no notice
	}
	if p.action == "inserted" || p.action == "replaced" {
		notices = append(notices, ssRoutingNotice)
	}
	return notices
}

// RoutingRecordInjection is record_injection(f); false = it raised.
func RoutingRecordInjection(snap string) bool {
	today := RoutingToday()
	injected, hasI := analytics.SsReadMarker(snap, RoutingInjected)
	removed, hasR := analytics.SsReadMarker(snap, RoutingRemoved)
	if !hasI || hasR {
		var inj, rem *string
		if hasI {
			inj = &injected
		}
		if hasR {
			rem = &removed
		}
		if !RoutingAppendInterval(snap, pyx.Dict{{K: "injected_at", V: today}}, inj, rem) {
			return false
		}
	}
	if _, has := analytics.SsReadMarker(snap, RoutingRemoved); has {
		WriteMarker(snap, RoutingInjected, today)
	} else {
		ssWriteMarkerOnce(snap, RoutingInjected, today)
	}
	removedPath := filepath.Join(snap, RoutingRemoved)
	if st, err := os.Lstat(removedPath); err == nil && !st.IsDir() {
		_ = os.Remove(removedPath)
	}
	return true
}

// RoutingAppendInterval is _append_interval(directory, event, injected,
// removed) (text-mode appends: CRLF); false = it raised.
func RoutingAppendInterval(dir string, event pyx.Dict, injected, removed *string) bool {
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	path := filepath.Join(dir, ssRoutingHistory)
	var lines []string
	if _, err := os.Stat(path); err != nil {
		if !os.IsNotExist(err) {
			return false // Path.exists() re-raises anything but "missing"
		}
		if injected != nil {
			lines = append(lines, pyx.Dumps(pyx.Dict{{K: "injected_at", V: *injected}}, true, false))
			if removed != nil {
				lines = append(lines, pyx.Dumps(pyx.Dict{{K: "removed_at", V: *removed}}, true, false))
			}
		}
	}
	lines = append(lines, pyx.Dumps(event, true, false))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return false
	}
	_, werr := f.WriteString(strings.Join(lines, "\r\n") + "\r\n")
	cerr := f.Close()
	return werr == nil && cerr == nil
}

// ssRoutingTrimsRecorded is _trims_recorded(f): bool(load_trims(data_dir)),
// True when it raises. The port answers a ledger that is absent, unreadable,
// not UTF-8 (the decode error escapes: True) or holds no JSON line at all,
// and judges the records with ssMisc2TrimsAny.
func ssRoutingTrimsRecorded(snap string) bool {
	data, err := os.ReadFile(filepath.Join(snap, ssRoutingTrimsFile))
	if err != nil {
		return false // _read_jsonl: OSError -> no rows
	}
	if !utf8.Valid(data) {
		return true
	}
	var rows []any
	for _, line := range strings.Split(analytics.SsPyText(data), "\n") {
		line = pyx.StripSpace(line)
		if line == "" {
			continue
		}
		v, err := pyx.Loads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("routing_trim_ledger")
		}
		if err == nil {
			rows = append(rows, v)
		}
	}
	return ssMisc2TrimsAny(rows) // load_trims_from (ss_misc2_routing.go)
}

// RoutingToday is _utc_today().
func RoutingToday() string { return time.Now().UTC().Format("2006-01-02") }

// WriteMarker is _write_marker (overwrite; errors swallowed).
func WriteMarker(snap, name, value string) bool {
	if os.MkdirAll(snap, 0o777) != nil {
		return false
	}
	return os.WriteFile(filepath.Join(snap, name), []byte(quality.PtQCRLF(value)), 0o666) == nil
}

// ssWriteMarkerOnce is _write_marker_once (O_EXCL; true when this call created it).
func ssWriteMarkerOnce(snap, name, value string) bool {
	if os.MkdirAll(snap, 0o777) != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(snap, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	_, _ = f.WriteString(quality.PtQCRLF(value))
	_ = f.Close()
	return true
}
