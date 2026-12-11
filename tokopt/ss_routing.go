package main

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
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	ssRoutingEnvFlag    = "TOKEN_OPTIMIZER_ROUTING"
	ssRoutingInjected   = "routing_injected_at"
	ssRoutingRemoved    = "routing_removed_at"
	ssRoutingAuditOffer = "once-audit-offer.json"
	ssRoutingFailure    = "routing_injection_failure"
	ssRoutingHistory    = "routing_intervals.jsonl"
	ssRoutingTrimsFile  = "structural_trims.jsonl" // structural_ledger.TRIMS_FILE
	ssRoutingAuditText  = "[Token Optimizer] Run /token-optimizer to find and apply setup trims."
	// _INJECT_NOTICE.format(name=target.name); the target is always CLAUDE.md.
	ssRoutingNotice = "[Token Optimizer] Added model-routing guidance to CLAUDE.md. Opt out: TOKEN_OPTIMIZER_ROUTING=0."

	ssRoutingOpen  = "<!-- TOKEN_OPTIMIZER:MODEL_ROUTING -->"
	ssRoutingClose = "<!-- /TOKEN_OPTIMIZER:MODEL_ROUTING -->"
)

// ssRoutingBody is pricing.generate_model_routing_block(trends={}) for the
// only runtime there is (runtime_env.detect_runtime() == "claude"):
// routing_advisor.ROUTING_TABLES["claude"] and baseline() of each
// significance; trends={} adds no "last 30 days" line.
var ssRoutingBody = strings.Join([]string{
	"## Model & Effort Routing (by Token Optimizer)",
	"For each task pick both a model and an effort level. Effort (low to max) sets how much the model thinks and spends on the task.",
	"- Easy (typo, rename, format, grep, single-file): haiku at low effort.",
	"- Standard (a bounded feature or fix): sonnet at medium effort.",
	"- Hard (security, migrations, concurrency, architecture): opus at high effort.",
	"- The cheapest models (haiku) and the lowest efforts are for easy work only. Never route a significant task there.",
	"- For a specific task, run: `measure.py route --task \"...\"`.",
}, "\n")

// ssRoutingText is ssRoutingBody for the plugin at root. It goes into
// CLAUDE.md, so it names `tokopt` and not a versioned path.
func ssRoutingText(root string) string {
	if !rpScriptGone(root, "measure.py") {
		return ssRoutingBody
	}
	return strings.ReplaceAll(ssRoutingBody, "measure.py", "tokopt")
}

func init() {
	ssStepRoutingDefault = ssRoutingDefault
}

// ssRoutingDefault is _sub_routing_default.
func ssRoutingDefault(c *ssCtx) {
	p := ssRoutingPlanFor(c)
	if p == nil {
		return
	}
	for _, n := range p.commit(c) {
		c.Print(pyx.JsonDumps(pyx.JsonObj{{K: "systemMessage", V: n}}, true, false))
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
	content     string // the new file text (LF newlines; written in text mode)
	fresh       bool   // the target did not exist: plain write_text, not _write_atomic

	auditMarker bool // _maybe_offer_audit writes the marker (once)
	auditNotice bool // ... and appends the offer
}

// ssRoutingPlanFor decides the step; nil = nothing to do (PYTEST_CURRENT_TEST).
// It may hand off (pyx.PtQFail) but never writes.
func ssRoutingPlanFor(c *ssCtx) *ssRoutingPlan {
	if os.Getenv("PYTEST_CURRENT_TEST") != "" {
		return nil
	}
	p := &ssRoutingPlan{snap: c.snap}
	if !ssRoutingEnvDisabled() {
		p.planInject(c)
	}
	// _maybe_offer_audit (nothing the injection writes is read here, so it is
	// decided before the injection commits).
	if _, has := ssReadMarker(c.snap, ssRoutingAuditOffer); !has {
		p.auditMarker = true
		p.auditNotice = !ssRoutingTrimsRecorded(c.snap)
	}
	return p
}

// ssRoutingEnvDisabled is _env_disabled(os.environ).
func ssRoutingEnvDisabled() bool {
	switch strings.ToLower(pyx.StripSpace(os.Getenv(ssRoutingEnvFlag))) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// planInject is _inject_once up to its writes.
func (p *ssRoutingPlan) planInject(c *ssCtx) {
	if _, removed := ssReadMarker(c.snap, ssRoutingRemoved); removed {
		return // uninstalled on purpose; never re-add
	}
	// managed_instruction_candidates evaluates Path.cwd(): a vanished cwd
	// raises there, and session_start swallows it (no injection, no marker).
	if _, err := os.Getwd(); err != nil {
		return
	}
	p.inject = true
	p.target = filepath.Join(c.home, "CLAUDE.md")
	injected, has := ssReadMarker(c.snap, ssRoutingInjected)
	p.hasInjected = has
	if !has {
		injected = ssRoutingToday()
	}
	block := ssRoutingOpen + "\n" + ssRoutingText(c.plan.root) + "\n<!-- updated " + injected + "T00:00 -->\n" + ssRoutingClose
	p.planBlock(block)
}

// planBlock is injection.inject_managed_block(target, "MODEL_ROUTING", body,
// timestamp=stamp) up to its write. Failures Python records as an exception
// name are recorded the same way (UnicodeDecodeError, or the OSError class
// from platform.SsMisc2PyErrName); only a home dir that is not a directory hands off.
func (p *ssRoutingPlan) planBlock(block string) {
	if dir := filepath.Dir(p.target); !platform.IsDirFollow(dir) {
		if _, err := os.Stat(dir); err == nil || !os.IsNotExist(err) {
			pyx.PtQFail("routing_target_dir") // mkdir(exist_ok=True) raises FileExistsError / OSError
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
	data, err := os.ReadFile(p.target)
	if err != nil {
		p.failure = platform.SsMisc2PyErrName(err) // a locked CLAUDE.md: PermissionError
		return
	}
	if !utf8.Valid(data) {
		p.failure = "UnicodeDecodeError"
		return
	}
	original := ssPyText(data)
	if i := strings.Index(original, ssRoutingOpen); i >= 0 {
		rest := original[i+len(ssRoutingOpen):]
		if j := strings.Index(rest, ssRoutingClose); j >= 0 {
			end := i + len(ssRoutingOpen) + j + len(ssRoutingClose)
			// old_block.strip() == block.strip(): both start with "<" and end with ">".
			if original[i:end] == block {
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

// commit performs the writes and returns the notices, in session_start order.
func (p *ssRoutingPlan) commit(c *ssCtx) []string {
	var notices []string
	if p.inject {
		notices = p.commitInject(notices)
	}
	if p.auditMarker {
		ssWriteMarkerOnce(p.snap, ssRoutingAuditOffer, ssRoutingToday())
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
		// (_inject_once's `except Exception`); _write_atomic leaves its temp file,
		// platform.WriteFileAtomic does not.
		if err := os.MkdirAll(filepath.Dir(p.target), 0o777); err != nil {
			p.failure = platform.SsMisc2PyErrName(err)
		} else if p.fresh {
			if err := os.WriteFile(p.target, []byte(ptQCRLF(p.content)), 0o666); err != nil {
				p.failure = platform.SsMisc2PyErrName(err)
			}
		} else {
			// _write_atomic: a temp sibling then os.replace.
			if err := platform.WriteStringAtomic(p.target, ptQCRLF(p.content), 0o666); err != nil {
				p.failure = platform.SsMisc2PyErrName(err)
			}
		}
	}
	if p.failure != "" {
		ssWriteMarker(p.snap, ssRoutingFailure, p.failure)
		return notices
	}
	// _marker_path(f, FAILURE_MARKER).unlink(missing_ok=True); OSError ignored
	// (a directory there raises, it is never removed).
	failure := filepath.Join(p.snap, ssRoutingFailure)
	if st, err := os.Lstat(failure); err == nil && !st.IsDir() {
		_ = os.Remove(failure)
	}
	if !p.hasInjected && !ssRoutingRecordInjection(p.snap) {
		return notices // record_injection raised: session_start swallows it, no notice
	}
	if p.action == "inserted" || p.action == "replaced" {
		notices = append(notices, ssRoutingNotice)
	}
	return notices
}

// ssRoutingRecordInjection is record_injection(f); false = it raised.
func ssRoutingRecordInjection(snap string) bool {
	today := ssRoutingToday()
	injected, hasI := ssReadMarker(snap, ssRoutingInjected)
	removed, hasR := ssReadMarker(snap, ssRoutingRemoved)
	if !hasI || hasR {
		var inj, rem *string
		if hasI {
			inj = &injected
		}
		if hasR {
			rem = &removed
		}
		if !ssRoutingAppendInterval(snap, pyx.JsonObj{{K: "injected_at", V: today}}, inj, rem) {
			return false
		}
	}
	if _, has := ssReadMarker(snap, ssRoutingRemoved); has {
		ssWriteMarker(snap, ssRoutingInjected, today)
	} else {
		ssWriteMarkerOnce(snap, ssRoutingInjected, today)
	}
	removedPath := filepath.Join(snap, ssRoutingRemoved)
	if st, err := os.Lstat(removedPath); err == nil && !st.IsDir() {
		_ = os.Remove(removedPath)
	}
	return true
}

// ssRoutingAppendInterval is _append_interval(directory, event, injected,
// removed) (text-mode appends: CRLF); false = it raised.
func ssRoutingAppendInterval(dir string, event pyx.JsonObj, injected, removed *string) bool {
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
			lines = append(lines, pyx.JsonDumps(pyx.JsonObj{{K: "injected_at", V: *injected}}, true, false))
			if removed != nil {
				lines = append(lines, pyx.JsonDumps(pyx.JsonObj{{K: "removed_at", V: *removed}}, true, false))
			}
		}
	}
	lines = append(lines, pyx.JsonDumps(event, true, false))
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
	for _, line := range strings.Split(ssPyText(data), "\n") {
		line = pyx.StripSpace(line)
		if line == "" {
			continue
		}
		v, err := pyx.JsonLoads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("routing_trim_ledger")
		}
		if err == nil {
			rows = append(rows, v)
		}
	}
	return ssMisc2TrimsAny(rows) // load_trims_from (ss_misc2_routing.go)
}

// ssRoutingToday is _utc_today().
func ssRoutingToday() string { return time.Now().UTC().Format("2006-01-02") }

// ssPyText is bytes read by open(..., encoding="utf-8") in text mode:
// universal newlines ("\r\n" and "\r" become "\n").
func ssPyText(data []byte) string {
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// ssReadMarker is routing_default._read_marker: the stripped text, or
// (_, false) for None (missing, unreadable, not UTF-8, blank).
func ssReadMarker(snap, name string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(snap, name))
	if err != nil || !utf8.Valid(data) {
		return "", false
	}
	s := pyx.StripSpace(ssPyText(data))
	return s, s != ""
}

// ssWriteMarker is _write_marker (overwrite; errors swallowed).
func ssWriteMarker(snap, name, value string) bool {
	if os.MkdirAll(snap, 0o777) != nil {
		return false
	}
	return os.WriteFile(filepath.Join(snap, name), []byte(ptQCRLF(value)), 0o666) == nil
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
	_, _ = f.WriteString(ptQCRLF(value))
	_ = f.Close()
	return true
}
